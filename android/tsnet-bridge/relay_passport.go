package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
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
	"sync"
	"time"
)

const (
	relayDefaultOfficialURL = "wss://relay-term.ifly.qzz.io:18445/v1"
	relayDefaultAuthBaseURL = "https://auth.ifly.qzz.io"

	relayPassportPrefix    = "ift1."
	relayPassportSignPfx   = "iflyterm-passport-v1\x00"
	relayEdgeV2SignPfx     = "iflyterm-edge-v2"
	relayAuthV1SignPfx     = "iflyterm-auth-v1"
	relayDirectorySignPfx  = "iflyterm-directory-v1\x00"
	relayMaxCertHeaderLen  = 1536
	relayMaxPayloadLen     = 1024
	relayMaxFullTTLSec     = 180 * 86400
	relayMaxPairOnlyTTLSec = 600
	relayClockSkewSec      = 300
	relayMaxDirectoryBytes = 64 * 1024
	relayMaxDirectoryNodes = 32
)

var (
	reRelayKid     = regexp.MustCompile(`^[a-z0-9_-]{1,16}$`)
	reRelayNodeID  = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
	reRelaySub     = regexp.MustCompile(`^(gh:[0-9]{1,20}|inv:[0-9a-f]{16}|vip:[a-z0-9_-]{1,32})$`)
	reRelayB64U    = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	secretRedactRe = regexp.MustCompile(`(?i)(ift1(?:\.|%2e)[A-Za-z0-9_-]+(?:\.|%2e)[A-Za-z0-9_-]+(?:(?:\.|%2e)[A-Za-z0-9_-]+)?|tskey-auth-[A-Za-z0-9_-]+|(?:Bearer|Basic)\s+[A-Za-z0-9._+/=-]+|([?&#](?:code|state|rt|pt|exchange|passport|pair_ticket|transfer_code|nonce|mobile_nonce|local_token|id_token|refresh_token|access_token|token)=)[^&#\s"']+|(?:%3f|%26|%23)(?:code|state|id_token|refresh_token|access_token|token)%3d(?:%(?:0[0-9bce-f]|1[0-9a-f]|2[14589a-f]|[3-9a-f][0-9a-f])|[A-Za-z0-9._~-])+|(X-TailTerm-Local-Token:\s*[^\s]+)|(X-TT-Cert:\s*[^\s]+)|(X-TT-Sig:\s*[^\s]+)|\b(?:IFT|TR)-[0-9A-Za-z-]{8,}\b|(?:(?:[A-Za-z0-9_]*_)?(?:relay_token|relayToken|relay_passport|relayPassport|passport|pair_ticket|pairTicket|transfer_code|transferCode|exchange|device_code|deviceCode|access_token|accessToken|id_token|idToken|refresh_token|refreshToken|code_verifier|codeVerifier|mobile_nonce|mobileNonce|user_seed|userSeed|tt_local_token|localToken|admin_token|adminToken|wt_mirror_token|pair_code|pairCode|auth_key|authKey|callback_url|callbackUrl|passphrase|passcode|verification_code|verificationCode|auth_code|authCode|clientSecret|api[_-]?key|apiKey|password|secret|token)|(?:[A-Za-z0-9_]*_|\b)(?:pin|otp|totp|hotp|2fa|mfa|pat))\b"?\s*[:=]\s*(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s&"',}]+))`)

	// Offline dual-root public keys (public keys only; private keys are stored strictly offline).
	relayBuiltinRootKeys = map[string]ed25519.PublicKey{
		"primary": decodeRelayRootPubB64U("QPWP5FtbqzaiJAlUKdVs9tAQV4LwTtx5P1NQt2mwUqU"),
		"backup":  decodeRelayRootPubB64U("KrphJOGpeqRTfKbWY1rlhiztOiYH3S9kGBBbkyfo6-s"),
	}
)

func decodeRelayRootPubB64U(s string) ed25519.PublicKey {
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil
	}
	return ed25519.PublicKey(b)
}

func redactTsnetText(s string) string {
	return secretRedactRe.ReplaceAllStringFunc(s, func(m string) string {
		low := strings.ToLower(m)
		switch {
		case strings.HasPrefix(low, "ift1.") || strings.HasPrefix(low, "ift1%2e"):
			return "ift1.<redacted>"
		case strings.HasPrefix(low, "x-tt-cert:"):
			return "X-TT-Cert: ***"
		case strings.HasPrefix(low, "tskey-auth-"):
			return "tskey-auth-***"
		case strings.HasPrefix(low, "bearer "):
			return "Bearer ***"
		case strings.HasPrefix(low, "basic "):
			return "Basic ***"
		case strings.HasPrefix(low, "x-tailterm-local-token:"):
			return "X-TailTerm-Local-Token: ***"
		case strings.HasPrefix(low, "x-tt-sig:"):
			return "X-TT-Sig: ***"
		default:
			if strings.HasPrefix(low, "%3f") || strings.HasPrefix(low, "%26") || strings.HasPrefix(low, "%23") {
				if idx := strings.Index(low, "%3d"); idx > 0 {
					return m[:idx+3] + "***"
				}
			}
			colon := strings.IndexByte(m, ':')
			eq := strings.IndexByte(m, '=')
			if colon > 0 && (eq < 0 || colon < eq) {
				return m[:colon+1] + " ***"
			}
			if eq > 0 {
				return m[:eq+1] + "***"
			}
			return "***"
		}
	})
}

type relayPassportPayload struct {
	V        int    `json:"v"`
	Kid      string `json:"kid"`
	JTI      string `json:"jti"`
	Sub      string `json:"sub"`
	Tier     string `json:"tier"`
	Scope    string `json:"scope"`
	BindNode string `json:"bind_node,omitempty"`
	MaxHosts int    `json:"max_hosts"`
	Pub      string `json:"pub"`
	IAT      int64  `json:"iat"`
	EXP      int64  `json:"exp"`
}

type relayParsedCert struct {
	CertHeader string
	PayloadRaw []byte
	IssuerSig  []byte
	Payload    relayPassportPayload
	UserPub    ed25519.PublicKey
}

type relayParsedPassport struct {
	relayParsedCert
	Seed       []byte
	PrivateKey ed25519.PrivateKey
}

type relayDirectoryEnvelope struct {
	Kind    string `json:"kind"`
	Signer  string `json:"signer"`
	Payload string `json:"payload"`
	Sig     string `json:"sig"`
}

type relayDirectoryNode struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Region   string `json:"region"`
	URL      string `json:"url"`
	Status   string `json:"status"`
	Weight   int    `json:"weight"`
	Official bool   `json:"official"`
}

type relayDirectoryPayload struct {
	Version           int                  `json:"version"`
	Serial            uint64               `json:"serial"`
	IssuedAt          int64                `json:"issued_at"`
	ExpiresAt         int64                `json:"expires_at"`
	Policy            string               `json:"policy"`
	DefaultNode       string               `json:"default_node"`
	IssuerPubKeys     map[string]string    `json:"issuer_pubkeys"`
	RevocationPubKeys map[string]string    `json:"revocation_pubkeys"`
	RevokedKids       []string             `json:"revoked_kids"`
	Nodes             []relayDirectoryNode `json:"nodes"`
}

type relayVerifiedDirectory struct {
	PayloadRaw    []byte
	Payload       relayDirectoryPayload
	IssuerPubKeys map[string]ed25519.PublicKey
	RevokedKids   map[string]bool
}

func relayIsPassportToken(s string) bool {
	return strings.HasPrefix(strings.TrimSpace(s), relayPassportPrefix)
}

func relayDecodeB64UStrict(s string) ([]byte, error) {
	if s == "" || !reRelayB64U.MatchString(s) {
		return nil, errors.New("invalid base64url")
	}
	return base64.RawURLEncoding.Strict().DecodeString(s)
}

func relayDecodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

func relayCanonicalHost(hostport string) string {
	h := strings.ToLower(strings.TrimSpace(hostport))
	if h == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(h)
	if err == nil {
		if port == "443" || port == "" {
			if strings.Contains(host, ":") {
				return "[" + host + "]"
			}
			return host
		}
		return net.JoinHostPort(host, port)
	}
	return h
}

func relayCanonicalHostFromURL(rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid url: %q", rawURL)
	}
	return relayCanonicalHost(u.Host), nil
}

func relayValidatePassportPayload(p *relayPassportPayload) (ed25519.PublicKey, error) {
	if p.V != 1 {
		return nil, errors.New("unsupported passport version")
	}
	if !reRelayKid.MatchString(p.Kid) {
		return nil, errors.New("invalid kid")
	}
	if !relayIsLowerHex(p.JTI, 16) {
		return nil, errors.New("invalid jti")
	}
	if !reRelaySub.MatchString(p.Sub) {
		return nil, errors.New("invalid sub")
	}
	switch p.Tier {
	case "free":
		if p.MaxHosts < 1 || p.MaxHosts > 32 {
			return nil, errors.New("invalid free max_hosts")
		}
	case "vip":
		if p.MaxHosts != 0 {
			return nil, errors.New("invalid vip max_hosts")
		}
	default:
		return nil, errors.New("invalid tier")
	}
	switch p.Scope {
	case "full":
		if p.BindNode != "" {
			return nil, errors.New("full scope must not set bind_node")
		}
	case "pair_only":
		if !relayIsLowerHex(p.BindNode, 32) {
			return nil, errors.New("pair_only requires 32-hex bind_node")
		}
	default:
		return nil, errors.New("invalid scope")
	}
	if len(p.Pub) != 43 {
		return nil, errors.New("invalid pub length")
	}
	pubBytes, err := relayDecodeB64UStrict(p.Pub)
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		return nil, errors.New("invalid pub bytes")
	}
	if p.IAT <= 0 || p.EXP <= p.IAT {
		return nil, errors.New("invalid iat/exp")
	}
	lifeSec := p.EXP - p.IAT
	if p.Scope == "pair_only" {
		if lifeSec > relayMaxPairOnlyTTLSec {
			return nil, errors.New("pair_only ttl exceeds maximum")
		}
	} else {
		if lifeSec > relayMaxFullTTLSec {
			return nil, errors.New("full passport ttl exceeds maximum")
		}
	}
	return ed25519.PublicKey(pubBytes), nil
}

func relayParsePassportCertHeader(certHeader string) (*relayParsedCert, error) {
	if len(certHeader) == 0 || len(certHeader) > relayMaxCertHeaderLen {
		return nil, errors.New("invalid cert length")
	}
	parts := strings.Split(certHeader, ".")
	if len(parts) != 3 || parts[0] != "ift1" {
		return nil, errors.New("invalid cert format")
	}
	payloadRaw, err := relayDecodeB64UStrict(parts[1])
	if err != nil || len(payloadRaw) == 0 || len(payloadRaw) > relayMaxPayloadLen {
		return nil, errors.New("invalid payload encoding")
	}
	issuerSig, err := relayDecodeB64UStrict(parts[2])
	if err != nil || len(issuerSig) != ed25519.SignatureSize {
		return nil, errors.New("invalid signature encoding")
	}
	var payload relayPassportPayload
	if err := relayDecodeStrictJSON(payloadRaw, &payload); err != nil {
		return nil, errors.New("invalid payload json")
	}
	userPub, err := relayValidatePassportPayload(&payload)
	if err != nil {
		return nil, err
	}
	return &relayParsedCert{
		CertHeader: certHeader,
		PayloadRaw: payloadRaw,
		IssuerSig:  issuerSig,
		Payload:    payload,
		UserPub:    userPub,
	}, nil
}

func relayParseFullPassport(fullToken string) (*relayParsedPassport, error) {
	tok := strings.TrimSpace(fullToken)
	if len(tok) == 0 || len(tok) > relayMaxCertHeaderLen+64 {
		return nil, errors.New("invalid passport length")
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 4 || parts[0] != "ift1" {
		return nil, errors.New("invalid full passport format")
	}
	pc, err := relayParsePassportCertHeader(parts[0] + "." + parts[1] + "." + parts[2])
	if err != nil {
		return nil, err
	}
	seed, err := relayDecodeB64UStrict(parts[3])
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("invalid seed encoding")
	}
	priv := ed25519.NewKeyFromSeed(seed)
	if !bytes.Equal(priv.Public().(ed25519.PublicKey), pc.UserPub) {
		return nil, errors.New("passport seed does not match pubkey")
	}
	return &relayParsedPassport{
		relayParsedCert: *pc,
		Seed:            seed,
		PrivateKey:      priv,
	}, nil
}

func relayVerifyIssuerSig(pc *relayParsedCert, issuerPubs map[string]ed25519.PublicKey, revokedKids map[string]bool) bool {
	if pc == nil || len(issuerPubs) == 0 {
		return false
	}
	if revokedKids != nil && revokedKids[pc.Payload.Kid] {
		return false
	}
	pub, ok := issuerPubs[pc.Payload.Kid]
	if !ok || len(pub) != ed25519.PublicKeySize {
		return false
	}
	msg := append([]byte(relayPassportSignPfx), pc.PayloadRaw...)
	return ed25519.Verify(pub, msg, pc.IssuerSig)
}

func relayComputeEdgeV2Sig(userPriv ed25519.PrivateKey, canonicalHost, method, path, nodeID, actionParam string, ts int64, nonce string) string {
	canon := relayEdgeV2SignPfx + "\n" +
		relayCanonicalHost(canonicalHost) + "\n" +
		strings.ToUpper(method) + "\n" +
		path + "\n" +
		nodeID + "\n" +
		actionParam + "\n" +
		strconv.FormatInt(ts, 10) + "\n" +
		nonce
	return hex.EncodeToString(ed25519.Sign(userPriv, []byte(canon)))
}

func relaySignAuthHeaders(hdr http.Header, fullPassport, canonicalHost, method, path string, rawBody []byte, now time.Time) error {
	fp, err := relayParseFullPassport(fullPassport)
	if err != nil {
		return err
	}
	nonce, err := relayRandomHex(16)
	if err != nil {
		return err
	}
	ts := now.Unix()
	sum := sha256.Sum256(rawBody)
	canon := relayAuthV1SignPfx + "\n" +
		relayCanonicalHost(canonicalHost) + "\n" +
		strings.ToUpper(method) + "\n" +
		path + "\n" +
		hex.EncodeToString(sum[:]) + "\n" +
		strconv.FormatInt(ts, 10) + "\n" +
		nonce
	sig := ed25519.Sign(fp.PrivateKey, []byte(canon))
	hdr.Set(relayHeaderCert, fp.CertHeader)
	hdr.Set(relayHeaderTs, strconv.FormatInt(ts, 10))
	hdr.Set(relayHeaderNonce, nonce)
	hdr.Set(relayHeaderSig, hex.EncodeToString(sig))
	return nil
}

// ============================================================================
// Offline Dual-Root Directory Verification, Sync Cache & Official URL Isolation
// ============================================================================

func relayIsCGNAT(ip netip.Addr) bool {
	if !ip.Is4() {
		return false
	}
	b := ip.As4()
	return b[0] == 100 && b[1] >= 64 && b[1] <= 127
}

// relayValidateOfficialURL mirrors server/internal/relaydir.ValidateOfficialRelayURL:
// enforces wss://, empty or /v1 path, valid port, no userinfo/query/fragment/rawpath,
// and rejects localhost, loopback, private, link-local, multicast, unspecified, and CGNAT IPs.
func relayValidateOfficialURL(rawURL string) error {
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
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || relayIsCGNAT(ip) {
			return fmt.Errorf("disallowed non-public relay ip: %q", host)
		}
	}
	return nil
}

func relayParsePubKeyMapStrict(in map[string]string) (map[string]ed25519.PublicKey, error) {
	out := make(map[string]ed25519.PublicKey, len(in))
	for k, v := range in {
		if !reRelayKid.MatchString(k) {
			return nil, fmt.Errorf("invalid kid %q", k)
		}
		b, err := relayDecodeB64UStrict(v)
		if err != nil || len(b) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("invalid pubkey for kid %q", k)
		}
		out[k] = ed25519.PublicKey(b)
	}
	return out, nil
}

func relayVerifyDirectory(raw []byte, roots map[string]ed25519.PublicKey, prevSerial uint64, prevPayloadRaw []byte, now time.Time, allowExpired bool) (*relayVerifiedDirectory, error) {
	if len(raw) == 0 || len(raw) > relayMaxDirectoryBytes {
		return nil, errors.New("directory size out of bounds")
	}
	var env relayDirectoryEnvelope
	if err := relayDecodeStrictJSON(raw, &env); err != nil {
		return nil, err
	}
	if env.Kind != "directory" || (env.Signer != "primary" && env.Signer != "backup") {
		return nil, errors.New("invalid directory envelope")
	}
	rootPub, ok := roots[env.Signer]
	if !ok || len(rootPub) != ed25519.PublicKeySize {
		return nil, errors.New("root key not configured")
	}
	payloadRaw, err := relayDecodeB64UStrict(env.Payload)
	if err != nil || len(payloadRaw) == 0 {
		return nil, errors.New("invalid directory payload")
	}
	sig, err := relayDecodeB64UStrict(env.Sig)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, errors.New("invalid directory sig")
	}
	msg := make([]byte, len(relayDirectorySignPfx)+len(payloadRaw))
	copy(msg, relayDirectorySignPfx)
	copy(msg[len(relayDirectorySignPfx):], payloadRaw)
	if !ed25519.Verify(rootPub, msg, sig) {
		return nil, errors.New("directory signature invalid")
	}
	var payload relayDirectoryPayload
	if err := relayDecodeStrictJSON(payloadRaw, &payload); err != nil {
		return nil, err
	}
	nowSec := now.Unix()
	if payload.Version != 1 || payload.Serial == 0 || payload.IssuedAt <= 0 || payload.IssuedAt > nowSec+relayClockSkewSec || payload.ExpiresAt <= payload.IssuedAt {
		return nil, errors.New("directory version or time window invalid")
	}
	if payload.ExpiresAt-payload.IssuedAt > 180*86400 {
		return nil, errors.New("directory lifetime exceeds 180d")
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
	if len(payload.Nodes) > relayMaxDirectoryNodes {
		return nil, errors.New("too many directory nodes")
	}
	seenIDs := make(map[string]bool, len(payload.Nodes))
	for _, n := range payload.Nodes {
		if !reRelayNodeID.MatchString(n.ID) || seenIDs[n.ID] {
			return nil, fmt.Errorf("invalid or duplicate directory node id: %q", n.ID)
		}
		seenIDs[n.ID] = true
		if err := relayValidateOfficialURL(n.URL); err != nil {
			return nil, err
		}
		switch n.Status {
		case "active", "draining", "disabled":
		default:
			return nil, fmt.Errorf("invalid node status: %q", n.Status)
		}
	}
	issuerKeys, err := relayParsePubKeyMapStrict(payload.IssuerPubKeys)
	if err != nil {
		return nil, fmt.Errorf("issuer_pubkeys: %w", err)
	}
	if _, err := relayParsePubKeyMapStrict(payload.RevocationPubKeys); err != nil {
		return nil, fmt.Errorf("revocation_pubkeys: %w", err)
	}
	revKids := make(map[string]bool, len(payload.RevokedKids))
	for _, rk := range payload.RevokedKids {
		if !reRelayKid.MatchString(rk) {
			return nil, fmt.Errorf("invalid revoked kid: %q", rk)
		}
		revKids[rk] = true
	}
	return &relayVerifiedDirectory{
		PayloadRaw:    payloadRaw,
		Payload:       payload,
		IssuerPubKeys: issuerKeys,
		RevokedKids:   revKids,
	}, nil
}

func relayIsLoopbackHost(host string) bool {
	h := strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func relayNormalizeBaseURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" {
		scheme = "wss"
	}
	if scheme != "wss" {
		return ""
	}
	p := strings.TrimRight(u.Path, "/")
	if p != "" && p != "/v1" {
		return ""
	}
	if p == "" {
		p = "/v1"
	}
	return scheme + "://" + relayCanonicalHost(u.Host) + p
}

var (
	relayDirSyncMu     sync.Mutex
	relayDirCacheMu    sync.RWMutex
	relayDirCachePath  string
	relayDirCacheMtime time.Time
	relayDirCacheSize  int64
	relayDirCacheVal   *relayVerifiedDirectory
)

func relaySetCachedDirectory(cachePath string, fi os.FileInfo, vd *relayVerifiedDirectory) {
	if vd == nil {
		return
	}
	if fi == nil {
		if s, err := os.Stat(cachePath); err == nil {
			fi = s
		}
	}
	relayDirCacheMu.Lock()
	defer relayDirCacheMu.Unlock()
	// Prevent TOCTOU downgrade race: never overwrite a newer cached serial with an older read.
	if relayDirCacheVal != nil && relayDirCachePath == cachePath && relayDirCacheVal.Payload.Serial > vd.Payload.Serial {
		return
	}
	relayDirCachePath = cachePath
	if fi != nil {
		relayDirCacheMtime = fi.ModTime()
		relayDirCacheSize = fi.Size()
	} else {
		relayDirCacheMtime = time.Time{}
		relayDirCacheSize = 0
	}
	relayDirCacheVal = vd
}

func relayLoadVerifiedDirectory(stateDir string) *relayVerifiedDirectory {
	if stateDir == "" || len(relayBuiltinRootKeys) == 0 {
		return nil
	}
	cachePath := filepath.Join(stateDir, "directory.cache.json")
	fi, err := os.Stat(cachePath)
	if err != nil {
		return nil
	}
	now := time.Now()
	relayDirCacheMu.RLock()
	if relayDirCacheVal != nil &&
		relayDirCachePath == cachePath &&
		relayDirCacheMtime.Equal(fi.ModTime()) &&
		relayDirCacheSize == fi.Size() &&
		now.Unix() < relayDirCacheVal.Payload.ExpiresAt {
		vd := relayDirCacheVal
		relayDirCacheMu.RUnlock()
		return vd
	}
	relayDirCacheMu.RUnlock()

	raw, err := os.ReadFile(cachePath)
	if err != nil {
		return nil
	}
	vd, err := relayVerifyDirectory(raw, relayBuiltinRootKeys, 0, nil, now, false)
	if err != nil {
		return nil
	}
	relaySetCachedDirectory(cachePath, fi, vd)
	return vd
}

func performRelaySyncDirectory(ctx context.Context, stateDir, dirURL string, roots map[string]ed25519.PublicKey, outerTLS *tls.Config) map[string]any {
	relayDirSyncMu.Lock()
	defer relayDirSyncMu.Unlock()
	stateDir = strings.TrimSpace(stateDir)
	if stateDir == "" {
		return map[string]any{"ok": false, "status": 0, "error": "empty state_dir"}
	}
	if len(roots) == 0 {
		roots = relayBuiltinRootKeys
	}
	if len(roots) == 0 {
		return map[string]any{"ok": false, "status": 0, "error": "no embedded root keys"}
	}
	targetURL := strings.TrimSpace(dirURL)
	if targetURL == "" {
		targetURL = relayDefaultAuthBaseURL + "/v1/directory.json"
	}
	u, err := url.Parse(targetURL)
	if err != nil || u.Host == "" {
		return map[string]any{"ok": false, "status": 0, "error": "invalid directory url"}
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return map[string]any{"ok": false, "status": 0, "error": "directory url must not contain userinfo, query, or fragment"}
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && !(scheme == "http" && relayIsLoopbackHost(u.Hostname())) {
		return map[string]any{"ok": false, "status": 0, "error": "directory url must use https://"}
	}

	cachePath := filepath.Join(stateDir, "directory.cache.json")
	var prevSerial uint64
	var prevPayloadRaw []byte
	now := time.Now()
	if oldRaw, rerr := os.ReadFile(cachePath); rerr == nil && len(oldRaw) > 0 {
		if oldVD, verr := relayVerifyDirectory(oldRaw, roots, 0, nil, now, true); verr == nil {
			prevSerial = oldVD.Payload.Serial
			prevPayloadRaw = oldVD.PayloadRaw
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": redactTsnetText(err.Error())}
	}
	req.Header.Set("Accept", "application/json")
	cli := newRelayHTTPClient(10*time.Second, outerTLS)
	defer cli.CloseIdleConnections()
	resp, err := cli.Do(req)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": redactTsnetText(err.Error())}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return map[string]any{"ok": false, "status": resp.StatusCode, "error": fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, relayMaxDirectoryBytes+1))
	if err != nil {
		return map[string]any{"ok": false, "status": resp.StatusCode, "error": redactTsnetText(err.Error())}
	}
	vd, err := relayVerifyDirectory(raw, roots, prevSerial, prevPayloadRaw, time.Now(), false)
	if err != nil {
		return map[string]any{"ok": false, "status": resp.StatusCode, "error": redactTsnetText(err.Error())}
	}
	_ = os.MkdirAll(stateDir, 0o700)
	if werr := atomicWriteFile0600(cachePath, raw); werr != nil {
		return map[string]any{"ok": false, "status": resp.StatusCode, "error": redactTsnetText(werr.Error())}
	}
	fi, _ := os.Stat(cachePath)
	relaySetCachedDirectory(cachePath, fi, vd)
	return map[string]any{
		"ok":           true,
		"status":       resp.StatusCode,
		"serial":       vd.Payload.Serial,
		"expires_at":   vd.Payload.ExpiresAt,
		"issuer_count": len(vd.IssuerPubKeys),
		"node_count":   len(vd.Payload.Nodes),
	}
}

func shouldAcceptRelayTokenUpdate(curEpoch, reqEpoch int64, curMode, curNodeID, reqNodeID, curRelayURL, tok, stateDir string) bool {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return false
	}
	if curMode != "relay" {
		return false
	}
	if reqEpoch <= 0 || curEpoch != reqEpoch {
		return false
	}
	reqNodeID = strings.ToLower(strings.TrimSpace(reqNodeID))
	if reqNodeID == "" || !strings.EqualFold(curNodeID, reqNodeID) {
		return false
	}
	if relayIsPassportToken(tok) && !relayIsOfficialURL(curRelayURL, stateDir) {
		return false
	}
	return true
}

func relayIsOfficialURL(relayURL, stateDir string) bool {
	if err := relayValidateOfficialURL(relayURL); err != nil {
		return false
	}
	norm := relayNormalizeBaseURL(relayURL)
	if norm == "" {
		return false
	}
	if norm == relayNormalizeBaseURL(relayDefaultOfficialURL) {
		return true
	}
	vd := relayLoadVerifiedDirectory(stateDir)
	if vd == nil {
		nowSec := time.Now().Unix()
		relayDirCacheMu.RLock()
		if relayDirCacheVal != nil && nowSec < relayDirCacheVal.Payload.ExpiresAt {
			vd = relayDirCacheVal
		}
		relayDirCacheMu.RUnlock()
	}
	if vd != nil {
		for _, n := range vd.Payload.Nodes {
			if n.Official && n.Status != "disabled" && relayNormalizeBaseURL(n.URL) == norm {
				return true
			}
		}
	}
	return false
}

// relayAllowLoopbackForTest enables loopback targets for unit tests only; always false in production APK builds.
var relayAllowLoopbackForTest bool

func relayAllowPassportTarget(relayURL, stateDir string) bool {
	if relayIsOfficialURL(relayURL, stateDir) {
		return true
	}
	if !relayAllowLoopbackForTest {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(relayURL))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	return relayIsLoopbackHost(u.Hostname())
}

// ============================================================================
// Relay Management HTTP Calls (Unbind, ListBindings) & Signed Auth POST
// ============================================================================

func relayBuildHTTPURL(baseURL, endpointPath string) (string, string, string, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" {
		return "", "", "", fmt.Errorf("invalid relay URL: %q", baseURL)
	}
	switch strings.ToLower(u.Scheme) {
	case "wss", "https":
		u.Scheme = "https"
	case "ws", "http":
		// Allow plain ws/http only for true loopback hosts (unit tests)
		if !relayIsLoopbackHost(u.Hostname()) {
			return "", "", "", errors.New("relay URL must use wss://")
		}
		u.Scheme = "http"
	default:
		return "", "", "", errors.New("relay URL must use wss://")
	}
	p := strings.TrimRight(u.Path, "/")
	p = strings.TrimSuffix(p, "/v1")
	u.Path = p + endpointPath
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), u.Path, relayCanonicalHost(u.Host), nil
}

func newRelayHTTPClient(timeout time.Duration, outerTLS *tls.Config) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if outerTLS != nil {
		tr.TLSClientConfig = outerTLS.Clone()
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func performRelayUnbind(ctx context.Context, relayURL, relayToken, nodeID string, outerTLS *tls.Config) map[string]any {
	nodeID = strings.ToLower(strings.TrimSpace(nodeID))
	if !relayIsLowerHex(nodeID, 32) {
		return map[string]any{"ok": false, "status": 0, "error": "invalid node_id"}
	}
	if relayIsPassportToken(relayToken) {
		if !relayAllowPassportTarget(relayURL, "") {
			return map[string]any{"ok": false, "status": 0, "error": "refused: official passport cannot be sent to non-official relay"}
		}
		fp, perr := relayParseFullPassport(relayToken)
		if perr != nil || fp.Payload.Scope != "full" {
			return map[string]any{"ok": false, "status": 0, "error": "invalid passport scope"}
		}
	}
	httpURL, urlPath, canonHost, err := relayBuildHTTPURL(relayURL, relayPathUnbind)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": redactTsnetText(err.Error())}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpURL, nil)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": redactTsnetText(err.Error())}
	}
	if err := relaySignEdgeHeaders(req.Header, relayToken, canonHost, http.MethodPost, urlPath, nodeID, "", time.Now()); err != nil {
		return map[string]any{"ok": false, "status": 0, "error": redactTsnetText(err.Error())}
	}
	cli := newRelayHTTPClient(5*time.Second, outerTLS)
	defer cli.CloseIdleConnections()
	resp, err := cli.Do(req)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": redactTsnetText(err.Error())}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	if resp.StatusCode != http.StatusOK {
		return map[string]any{
			"ok":     false,
			"status": resp.StatusCode,
			"error":  fmt.Sprintf("HTTP %d", resp.StatusCode),
		}
	}
	var parsed map[string]any
	if json.Unmarshal(raw, &parsed) != nil {
		parsed = map[string]any{}
	}
	parsed["ok"] = true
	parsed["status"] = resp.StatusCode
	return parsed
}

func performRelayListBindings(ctx context.Context, relayURL, relayToken string, outerTLS *tls.Config) map[string]any {
	if relayIsPassportToken(relayToken) {
		if !relayAllowPassportTarget(relayURL, "") {
			return map[string]any{"ok": false, "status": 0, "error": "refused: official passport cannot be sent to non-official relay"}
		}
		fp, perr := relayParseFullPassport(relayToken)
		if perr != nil || fp.Payload.Scope != "full" {
			return map[string]any{"ok": false, "status": 0, "error": "invalid passport scope"}
		}
	}
	httpURL, urlPath, canonHost, err := relayBuildHTTPURL(relayURL, relayPathBindings)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": redactTsnetText(err.Error())}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpURL, nil)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": redactTsnetText(err.Error())}
	}
	if err := relaySignEdgeHeaders(req.Header, relayToken, canonHost, http.MethodGet, urlPath, relayZeroNodeID, "", time.Now()); err != nil {
		return map[string]any{"ok": false, "status": 0, "error": redactTsnetText(err.Error())}
	}
	cli := newRelayHTTPClient(8*time.Second, outerTLS)
	defer cli.CloseIdleConnections()
	resp, err := cli.Do(req)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": redactTsnetText(err.Error())}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if resp.StatusCode != http.StatusOK {
		return map[string]any{
			"ok":     false,
			"status": resp.StatusCode,
			"error":  fmt.Sprintf("HTTP %d", resp.StatusCode),
		}
	}
	var parsed map[string]any
	if json.Unmarshal(raw, &parsed) != nil {
		return map[string]any{"ok": false, "status": resp.StatusCode, "error": "invalid json"}
	}
	parsed["ok"] = true
	parsed["status"] = resp.StatusCode
	return parsed
}

func performSignedAuthPost(ctx context.Context, authBaseURL, endpointPath, bodyJSON, passport string, outerTLS *tls.Config) map[string]any {
	if !strings.HasPrefix(endpointPath, "/v1/") || strings.Contains(endpointPath, "//") || strings.ContainsAny(endpointPath, " \t\r\n?#@") {
		return map[string]any{"ok": false, "status": 0, "error": "invalid auth endpoint path"}
	}
	base := strings.TrimRight(strings.TrimSpace(authBaseURL), "/")
	if base == "" {
		base = relayDefaultAuthBaseURL
	}
	baseU, err := url.Parse(base)
	if err != nil || baseU.Host == "" {
		return map[string]any{"ok": false, "status": 0, "error": "invalid auth url"}
	}
	if baseU.User != nil || baseU.Fragment != "" || baseU.RawQuery != "" || baseU.ForceQuery {
		return map[string]any{"ok": false, "status": 0, "error": "auth url must not contain userinfo, query, or fragment"}
	}
	if baseU.Path != "" && baseU.Path != "/" {
		return map[string]any{"ok": false, "status": 0, "error": "auth url must not contain custom path"}
	}
	scheme := strings.ToLower(baseU.Scheme)
	isAllowedLoopback := relayAllowLoopbackForTest && relayIsLoopbackHost(baseU.Hostname())
	if scheme != "https" && !(scheme == "http" && isAllowedLoopback) {
		return map[string]any{"ok": false, "status": 0, "error": "auth url must use https://"}
	}
	if !isAllowedLoopback {
		defU, derr := url.Parse(relayDefaultAuthBaseURL)
		if derr != nil || relayCanonicalHost(baseU.Host) != relayCanonicalHost(defU.Host) {
			return map[string]any{"ok": false, "status": 0, "error": "refused: non-official auth host"}
		}
	}
	if fp, perr := relayParseFullPassport(passport); perr != nil || fp.Payload.Scope != "full" {
		return map[string]any{"ok": false, "status": 0, "error": "invalid or non-full passport"}
	}
	u, err := url.Parse(strings.TrimRight(baseU.String(), "/") + endpointPath)
	if err != nil || u.Host == "" {
		return map[string]any{"ok": false, "status": 0, "error": "invalid auth url"}
	}
	rawBody := []byte(bodyJSON)
	if len(rawBody) == 0 {
		rawBody = []byte("{}")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(rawBody))
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": redactTsnetText(err.Error())}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if err := relaySignAuthHeaders(req.Header, passport, relayCanonicalHost(u.Host), http.MethodPost, u.Path, rawBody, time.Now()); err != nil {
		return map[string]any{"ok": false, "status": 0, "error": redactTsnetText(err.Error())}
	}
	cli := newRelayHTTPClient(10*time.Second, outerTLS)
	defer cli.CloseIdleConnections()
	resp, err := cli.Do(req)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": redactTsnetText(err.Error())}
	}
	defer resp.Body.Close()
	respRaw, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	var parsed map[string]any
	_ = json.Unmarshal(respRaw, &parsed)
	out := map[string]any{
		"ok":     resp.StatusCode >= 200 && resp.StatusCode < 300,
		"status": resp.StatusCode,
		"body":   string(respRaw),
	}
	if parsed != nil {
		if c, ok := parsed["code"].(string); ok {
			out["code"] = c
		}
		if e, ok := parsed["error"].(string); ok {
			out["error"] = redactTsnetText(e)
		}
	}
	return out
}

func inspectPassportForAndroid(token, stateDir, relayURL, expectedNodeID string) map[string]any {
	tok := strings.TrimSpace(token)
	official := relayURL != "" && relayIsOfficialURL(relayURL, stateDir)
	if !relayIsPassportToken(tok) {
		return map[string]any{
			"ok":          false,
			"is_passport": false,
			"is_official": official,
			"error":       "not an ift1 passport",
		}
	}
	fp, err := relayParseFullPassport(tok)
	if err != nil {
		return map[string]any{
			"ok":          false,
			"is_passport": true,
			"is_official": official,
			"error":       redactTsnetText(err.Error()),
		}
	}
	nowSec := time.Now().Unix()
	if fp.Payload.IAT <= 0 || fp.Payload.IAT > nowSec+relayClockSkewSec {
		return map[string]any{
			"ok":          false,
			"is_passport": true,
			"is_official": official,
			"error":       "passport issued_at invalid or in future",
		}
	}
	expired := nowSec >= fp.Payload.EXP
	sigVerified := false
	trustEnforced := false
	if vd := relayLoadVerifiedDirectory(stateDir); vd != nil && len(vd.IssuerPubKeys) > 0 {
		trustEnforced = true
		sigVerified = relayVerifyIssuerSig(&fp.relayParsedCert, vd.IssuerPubKeys, vd.RevokedKids)
	}
	if trustEnforced && !sigVerified {
		return map[string]any{
			"ok":             false,
			"is_passport":    true,
			"is_official":    official,
			"sig_verified":   false,
			"trust_enforced": true,
			"error":          "issuer signature verification failed",
		}
	}
	if expectedNodeID != "" && fp.Payload.Scope == "pair_only" && !strings.EqualFold(fp.Payload.BindNode, expectedNodeID) {
		return map[string]any{
			"ok":             false,
			"is_passport":    true,
			"is_official":    official,
			"sig_verified":   sigVerified,
			"trust_enforced": trustEnforced,
			"error":          "pair_only bind_node mismatch",
		}
	}
	return map[string]any{
		"ok":             true,
		"is_passport":    true,
		"is_official":    official,
		"sub":            fp.Payload.Sub,
		"tier":           fp.Payload.Tier,
		"scope":          fp.Payload.Scope,
		"bind_node":      fp.Payload.BindNode,
		"max_hosts":      fp.Payload.MaxHosts,
		"iat":            fp.Payload.IAT,
		"exp":            fp.Payload.EXP,
		"jti":            fp.Payload.JTI,
		"expired":        expired,
		"sig_verified":   sigVerified,
		"trust_enforced": trustEnforced,
	}
}
