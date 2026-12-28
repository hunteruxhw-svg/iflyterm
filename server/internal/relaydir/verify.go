package relaydir

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"wt-mirror/internal/relayproto"
)

var (
	reB64U   = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	reNodeID = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
	reKid    = regexp.MustCompile(`^[a-z0-9_-]{1,16}$`)
)

func decodeB64UStrict(s string) ([]byte, error) {
	if s == "" || !reB64U.MatchString(s) {
		return nil, errors.New("invalid base64url")
	}
	return base64.RawURLEncoding.Strict().DecodeString(s)
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}

func domainMsg(prefix string, payloadRaw []byte) []byte {
	out := make([]byte, len(prefix)+len(payloadRaw))
	copy(out, prefix)
	copy(out[len(prefix):], payloadRaw)
	return out
}

// ValidateOfficialRelayURL enforces wss://, no userinfo/query/fragment, empty or /v1 path,
// and rejects loopback / private / link-local / multicast / CGNAT IP literals.
func ValidateOfficialRelayURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid relay url: %q", rawURL)
	}
	if !strings.EqualFold(u.Scheme, "wss") {
		return fmt.Errorf("relay url must use wss://: %q", rawURL)
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return fmt.Errorf("relay url must not contain userinfo, query, rawpath, or fragment: %q", rawURL)
	}
	if u.Path != "" && u.Path != "/" && u.Path != "/v1" {
		return fmt.Errorf("relay url path must be empty or /v1: %q", u.Path)
	}
	if p := u.Port(); p != "" {
		pn, perr := strconv.Atoi(p)
		if perr != nil || pn < 1 || pn > 65535 {
			return fmt.Errorf("invalid relay port: %q", p)
		}
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return fmt.Errorf("disallowed relay host: %q", host)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || isCGNAT(ip) {
			return fmt.Errorf("disallowed non-public relay ip: %q", host)
		}
	}
	return nil
}

func isCGNAT(ip netip.Addr) bool {
	if !ip.Is4() {
		return false
	}
	b := ip.As4()
	return b[0] == 100 && b[1] >= 64 && b[1] <= 127
}

// SignDirectory signs a DirectoryPayload with an offline root private key.
func SignDirectory(rootPriv ed25519.PrivateKey, signer string, payload DirectoryPayload) ([]byte, error) {
	if signer != SignerPrimary && signer != SignerBackup {
		return nil, fmt.Errorf("invalid signer: %q", signer)
	}
	if len(rootPriv) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid root private key")
	}
	payloadRaw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	sig := ed25519.Sign(rootPriv, domainMsg(relayproto.DirectorySignPrefix, payloadRaw))
	env := DirectoryEnvelope{
		Kind:    KindDirectory,
		Signer:  signer,
		Payload: base64.RawURLEncoding.EncodeToString(payloadRaw),
		Sig:     base64.RawURLEncoding.EncodeToString(sig),
	}
	return json.Marshal(env)
}

// VerifyDirectory verifies a signed directory envelope with rollback protection.
// If allowExpired is true (e.g. loading cached state to recover serial watermark), expiry is not rejected.
func VerifyDirectory(raw []byte, roots Roots, prevSerial uint64, prevPayloadRaw []byte, now time.Time, allowExpired bool) (*VerifiedDirectory, error) {
	if len(raw) == 0 || len(raw) > MaxDirectoryRawSize {
		return nil, errors.New("directory size out of bounds")
	}
	var env DirectoryEnvelope
	if err := decodeStrictJSON(raw, &env); err != nil {
		return nil, fmt.Errorf("decode directory envelope: %w", err)
	}
	if env.Kind != KindDirectory {
		return nil, fmt.Errorf("unexpected directory kind: %q", env.Kind)
	}
	if env.Signer != SignerPrimary && env.Signer != SignerBackup {
		return nil, fmt.Errorf("unexpected directory signer: %q", env.Signer)
	}
	rootPub, ok := roots.Keys[env.Signer]
	if !ok || len(rootPub) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("no root key configured for signer %q", env.Signer)
	}
	payloadRaw, err := decodeB64UStrict(env.Payload)
	if err != nil || len(payloadRaw) == 0 {
		return nil, errors.New("invalid directory payload encoding")
	}
	sig, err := decodeB64UStrict(env.Sig)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, errors.New("invalid directory signature encoding")
	}
	if !ed25519.Verify(rootPub, domainMsg(relayproto.DirectorySignPrefix, payloadRaw), sig) {
		return nil, errors.New("directory signature invalid")
	}
	var payload DirectoryPayload
	if err := decodeStrictJSON(payloadRaw, &payload); err != nil {
		return nil, fmt.Errorf("decode directory payload: %w", err)
	}
	if payload.Version != 1 {
		return nil, fmt.Errorf("unsupported directory version: %d", payload.Version)
	}
	if payload.Serial == 0 {
		return nil, errors.New("directory serial must be positive")
	}
	nowSec := now.Unix()
	if payload.IssuedAt <= 0 || payload.IssuedAt > nowSec+ClockSkewSec {
		return nil, errors.New("directory issued_at invalid or in future")
	}
	if payload.ExpiresAt <= payload.IssuedAt || payload.ExpiresAt-payload.IssuedAt > int64(MaxDirectoryLifetime/time.Second) {
		return nil, errors.New("directory lifetime out of bounds")
	}
	if !allowExpired && nowSec >= payload.ExpiresAt {
		return nil, errors.New("directory expired")
	}
	if prevSerial > 0 {
		if payload.Serial < prevSerial {
			return nil, fmt.Errorf("directory rollback rejected: %d < %d", payload.Serial, prevSerial)
		}
		if payload.Serial == prevSerial && !bytes.Equal(payloadRaw, prevPayloadRaw) {
			return nil, errors.New("directory same serial with different or missing prev payload rejected")
		}
	}
	if len(payload.Nodes) > MaxDirectoryNodes {
		return nil, errors.New("too many directory nodes")
	}
	seenIDs := make(map[string]bool, len(payload.Nodes))
	for _, n := range payload.Nodes {
		if !reNodeID.MatchString(n.ID) || seenIDs[n.ID] {
			return nil, fmt.Errorf("invalid or duplicate directory node id: %q", n.ID)
		}
		seenIDs[n.ID] = true
		if err := ValidateOfficialRelayURL(n.URL); err != nil {
			return nil, err
		}
		switch n.Status {
		case StatusActive, StatusDraining, StatusDisabled:
		default:
			return nil, fmt.Errorf("invalid node status: %q", n.Status)
		}
	}
	issuerPubs, err := parsePubKeyMap(payload.IssuerPubKeys)
	if err != nil {
		return nil, fmt.Errorf("issuer_pubkeys: %w", err)
	}
	revPubs, err := parsePubKeyMap(payload.RevocationPubKeys)
	if err != nil {
		return nil, fmt.Errorf("revocation_pubkeys: %w", err)
	}
	revKids := make(map[string]bool, len(payload.RevokedKids))
	for _, k := range payload.RevokedKids {
		if !reKid.MatchString(k) {
			return nil, fmt.Errorf("invalid revoked kid: %q", k)
		}
		revKids[k] = true
	}
	return &VerifiedDirectory{
		EnvelopeRaw:       append([]byte(nil), raw...),
		PayloadRaw:        payloadRaw,
		Payload:           payload,
		IssuerPubKeys:     issuerPubs,
		RevocationPubKeys: revPubs,
		RevokedKids:       revKids,
	}, nil
}

func parsePubKeyMap(in map[string]string) (map[string]ed25519.PublicKey, error) {
	out := make(map[string]ed25519.PublicKey, len(in))
	for k, v := range in {
		if !reKid.MatchString(k) {
			return nil, fmt.Errorf("invalid kid %q", k)
		}
		b, err := decodeB64UStrict(v)
		if err != nil || len(b) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("invalid pubkey for kid %q", k)
		}
		out[k] = ed25519.PublicKey(b)
	}
	return out, nil
}

// SignRevocations signs a RevocationsPayload with the independent revocation private key.
func SignRevocations(revPriv ed25519.PrivateKey, kid string, payload RevocationsPayload) ([]byte, error) {
	if !reKid.MatchString(kid) {
		return nil, fmt.Errorf("invalid revocation kid: %q", kid)
	}
	if len(revPriv) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid revocation private key")
	}
	payloadRaw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	sig := ed25519.Sign(revPriv, domainMsg(relayproto.RevocationsSignPrefix, payloadRaw))
	env := RevocationsEnvelope{
		Kind:    KindRevocations,
		Kid:     kid,
		Payload: base64.RawURLEncoding.EncodeToString(payloadRaw),
		Sig:     base64.RawURLEncoding.EncodeToString(sig),
	}
	return json.Marshal(env)
}

// VerifyRevocations verifies a signed revocation list envelope with strict serial rollback guard.
func VerifyRevocations(raw []byte, revPubs map[string]ed25519.PublicKey, revokedKids map[string]bool, prevSerial uint64, prevPayloadRaw []byte, now time.Time, allowExpired bool) (*VerifiedRevocations, error) {
	if len(raw) == 0 || len(raw) > MaxRevocationsRawSize {
		return nil, errors.New("revocations size out of bounds")
	}
	var env RevocationsEnvelope
	if err := decodeStrictJSON(raw, &env); err != nil {
		return nil, fmt.Errorf("decode revocations envelope: %w", err)
	}
	if env.Kind != KindRevocations {
		return nil, fmt.Errorf("unexpected revocations kind: %q", env.Kind)
	}
	if !reKid.MatchString(env.Kid) {
		return nil, errors.New("invalid revocations kid")
	}
	if revokedKids != nil && revokedKids[env.Kid] {
		return nil, fmt.Errorf("revocations kid %q is revoked", env.Kid)
	}
	pub, ok := revPubs[env.Kid]
	if !ok || len(pub) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("unknown revocations kid %q", env.Kid)
	}
	payloadRaw, err := decodeB64UStrict(env.Payload)
	if err != nil || len(payloadRaw) == 0 {
		return nil, errors.New("invalid revocations payload encoding")
	}
	sig, err := decodeB64UStrict(env.Sig)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, errors.New("invalid revocations signature encoding")
	}
	if !ed25519.Verify(pub, domainMsg(relayproto.RevocationsSignPrefix, payloadRaw), sig) {
		return nil, errors.New("revocations signature invalid")
	}
	var payload RevocationsPayload
	if err := decodeStrictJSON(payloadRaw, &payload); err != nil {
		return nil, fmt.Errorf("decode revocations payload: %w", err)
	}
	if payload.Version != 1 {
		return nil, fmt.Errorf("unsupported revocations version: %d", payload.Version)
	}
	if payload.Serial == 0 {
		return nil, errors.New("revocations serial must be positive")
	}
	nowSec := now.Unix()
	if payload.IssuedAt <= 0 || payload.IssuedAt > nowSec+ClockSkewSec {
		return nil, errors.New("revocations issued_at invalid or in future")
	}
	if payload.ExpiresAt <= payload.IssuedAt || payload.ExpiresAt-payload.IssuedAt > int64(MaxRevocationsLifetime/time.Second) {
		return nil, errors.New("revocations lifetime out of bounds")
	}
	if !allowExpired && nowSec >= payload.ExpiresAt {
		return nil, errors.New("revocations expired")
	}
	if prevSerial > 0 {
		if payload.Serial < prevSerial {
			return nil, fmt.Errorf("revocations rollback rejected: %d < %d", payload.Serial, prevSerial)
		}
		if payload.Serial == prevSerial && !bytes.Equal(payloadRaw, prevPayloadRaw) {
			return nil, errors.New("revocations same serial with different or missing prev payload rejected")
		}
	}
	totalEntries := len(payload.RevokedJTIs) + len(payload.RevokedSubs) + len(payload.SubRevokedBefore)
	if totalEntries > MaxRevocationsEntries {
		return nil, fmt.Errorf("revocations entries %d exceeds max %d", totalEntries, MaxRevocationsEntries)
	}

	jtiMap := make(map[string]bool, len(payload.RevokedJTIs))
	for _, j := range payload.RevokedJTIs {
		if relayproto.IsLowerHex(j, 16) {
			jtiMap[j] = true
		}
	}
	subMap := make(map[string]bool, len(payload.RevokedSubs))
	for _, s := range payload.RevokedSubs {
		if s = strings.TrimSpace(s); s != "" {
			subMap[s] = true
		}
	}
	beforeMap := make(map[string]int64, len(payload.SubRevokedBefore))
	for s, ts := range payload.SubRevokedBefore {
		if s = strings.TrimSpace(s); s != "" && ts > 0 {
			beforeMap[s] = ts
		}
	}
	return &VerifiedRevocations{
		Kid:              env.Kid,
		EnvelopeRaw:      append([]byte(nil), raw...),
		PayloadRaw:       payloadRaw,
		Payload:          payload,
		RevokedJTIs:      jtiMap,
		RevokedSubs:      subMap,
		SubRevokedBefore: beforeMap,
	}, nil
}

// IsOfficialRelayURL checks whether rawURL matches either an official node in dir
// or the built-in default official relay URL.
func IsOfficialRelayURL(rawURL string, dir *VerifiedDirectory) bool {
	got, err := normalizeRelayURL(rawURL)
	if err != nil {
		return false
	}
	if def, err := normalizeRelayURL(DefaultOfficialRelayURL); err == nil && got == def {
		return true
	}
	if dir != nil {
		for _, n := range dir.Payload.Nodes {
			if !n.Official || n.Status == "disabled" {
				continue
			}
			if nu, err := normalizeRelayURL(n.URL); err == nil && got == nu {
				return true
			}
		}
	}
	return false
}

func normalizeRelayURL(rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return "", errors.New("invalid url")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("disallowed url components")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" {
		scheme = "wss"
	}
	if scheme != "wss" {
		return "", errors.New("non-wss")
	}
	p := strings.TrimRight(u.Path, "/")
	p = strings.TrimSuffix(p, "/v1")
	return scheme + "://" + relayproto.CanonicalHost(u.Host) + p, nil
}

// FetchHTTPSNoRedirect fetches a signed directory or revocations document over HTTPS
// (loopback http allowed for unit tests), disabling redirects and enforcing maxBytes.
func FetchHTTPSNoRedirect(ctx context.Context, client *http.Client, rawURL string, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, errors.New("maxBytes must be positive")
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid fetch url: %q", rawURL)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" {
		if !(scheme == "http" && isLoopbackHost(u.Hostname())) {
			return nil, fmt.Errorf("https required for remote fetch: %q", rawURL)
		}
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	c := *client
	if c.Timeout <= 0 {
		c.Timeout = 5 * time.Second
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("response exceeds max bytes (%d)", maxBytes)
	}
	return raw, nil
}

func isLoopbackHost(host string) bool {
	h := strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// SaveEnvelopeAtomic writes raw signed envelope bytes atomically with 0600 permissions.
func SaveEnvelopeAtomic(path string, raw []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".tmp.*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_ = f.Chmod(0600)
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
