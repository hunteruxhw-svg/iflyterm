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
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	relayDefaultOfficialURL = "wss://relay.ifly.qzz.io/v1"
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
)

var (
	reRelayKid     = regexp.MustCompile(`^[a-z0-9_-]{1,16}$`)
	reRelaySub     = regexp.MustCompile(`^(gh:[0-9]{1,20}|inv:[0-9a-f]{16}|vip:[a-z0-9_-]{1,32})$`)
	reRelayB64U    = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	secretRedactRe = regexp.MustCompile(`(?i)(ift1(?:\.|%2e)[A-Za-z0-9_-]+(?:\.|%2e)[A-Za-z0-9_-]+(?:(?:\.|%2e)[A-Za-z0-9_-]+)?|tskey-auth-[A-Za-z0-9_-]+|Bearer\s+[A-Za-z0-9._-]+|([?&](?:code|rt|pt|exchange|nonce|mobile_nonce|local_token|token)=)[^&\s"]+|(X-TailTerm-Local-Token:\s*[^\s]+)|(X-TT-Cert:\s*[^\s]+)|(X-TT-Sig:\s*[^\s]+)|\b(?:IFT|TR)-[0-9A-Za-z-]{8,}\b|((?:relay_token|relay_passport|device_code|access_token|code_verifier|mobile_nonce|tt_local_token|admin_token|wt_mirror_token|pair_code|pairCode|auth_key|authKey|password|secret)"?\s*[:=]\s*"?[^\s&",}]+))`)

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
		case strings.HasPrefix(low, "x-tailterm-local-token:"):
			return "X-TailTerm-Local-Token: ***"
		case strings.HasPrefix(low, "x-tt-sig:"):
			return "X-TT-Sig: ***"
		default:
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
// Offline Dual-Root Directory Verification & Official URL Isolation
// ============================================================================

func relayVerifyDirectory(raw []byte, roots map[string]ed25519.PublicKey, now time.Time) (*relayVerifiedDirectory, error) {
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
	msg := append([]byte(relayDirectorySignPfx), payloadRaw...)
	if !ed25519.Verify(rootPub, msg, sig) {
		return nil, errors.New("directory signature invalid")
	}
	var payload relayDirectoryPayload
	if err := relayDecodeStrictJSON(payloadRaw, &payload); err != nil {
		return nil, err
	}
	nowSec := now.Unix()
	if payload.Version != 1 || payload.Serial == 0 || payload.IssuedAt <= 0 || payload.IssuedAt > nowSec+relayClockSkewSec || payload.ExpiresAt <= payload.IssuedAt || nowSec >= payload.ExpiresAt {
		return nil, errors.New("directory version or time window invalid")
	}
	if payload.ExpiresAt-payload.IssuedAt > 90*86400 {
		return nil, errors.New("directory lifetime exceeds 90d")
	}
	issuerKeys := make(map[string]ed25519.PublicKey, len(payload.IssuerPubKeys))
	for k, v := range payload.IssuerPubKeys {
		b, derr := relayDecodeB64UStrict(v)
		if derr == nil && len(b) == ed25519.PublicKeySize {
			issuerKeys[k] = ed25519.PublicKey(b)
		}
	}
	revKids := make(map[string]bool, len(payload.RevokedKids))
	for _, rk := range payload.RevokedKids {
		revKids[rk] = true
	}
	return &relayVerifiedDirectory{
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

func relayLoadVerifiedDirectory(stateDir string) *relayVerifiedDirectory {
	if stateDir == "" || len(relayBuiltinRootKeys) == 0 {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, "directory.cache.json"))
	if err != nil {
		return nil
	}
	vd, err := relayVerifyDirectory(raw, relayBuiltinRootKeys, time.Now())
	if err != nil {
		return nil
	}
	return vd
}

func relayIsOfficialURL(relayURL, stateDir string) bool {
	norm := relayNormalizeBaseURL(relayURL)
	if norm == "" {
		return false
	}
	if norm == relayNormalizeBaseURL(relayDefaultOfficialURL) {
		return true
	}
	if vd := relayLoadVerifiedDirectory(stateDir); vd != nil {
		for _, n := range vd.Payload.Nodes {
			if n.Official && relayNormalizeBaseURL(n.URL) == norm {
				return true
			}
		}
	}
	return false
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
		// Allow plain ws/http only for loopback unit tests
		if !strings.HasPrefix(strings.ToLower(u.Hostname()), "127.") && u.Hostname() != "::1" && u.Hostname() != "localhost" {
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
	httpURL, urlPath, canonHost, err := relayBuildHTTPURL(relayURL, relayPathUnbind)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpURL, nil)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": err.Error()}
	}
	if err := relaySignEdgeHeaders(req.Header, relayToken, canonHost, http.MethodPost, urlPath, nodeID, "", time.Now()); err != nil {
		return map[string]any{"ok": false, "status": 0, "error": err.Error()}
	}
	cli := newRelayHTTPClient(5*time.Second, outerTLS)
	defer cli.CloseIdleConnections()
	resp, err := cli.Do(req)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": err.Error()}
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
	httpURL, urlPath, canonHost, err := relayBuildHTTPURL(relayURL, relayPathBindings)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpURL, nil)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": err.Error()}
	}
	if err := relaySignEdgeHeaders(req.Header, relayToken, canonHost, http.MethodGet, urlPath, relayZeroNodeID, "", time.Now()); err != nil {
		return map[string]any{"ok": false, "status": 0, "error": err.Error()}
	}
	cli := newRelayHTTPClient(8*time.Second, outerTLS)
	defer cli.CloseIdleConnections()
	resp, err := cli.Do(req)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": err.Error()}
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
	scheme := strings.ToLower(baseU.Scheme)
	if scheme != "https" && !(scheme == "http" && relayIsLoopbackHost(baseU.Hostname())) {
		return map[string]any{"ok": false, "status": 0, "error": "auth url must use https://"}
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
		return map[string]any{"ok": false, "status": 0, "error": err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if err := relaySignAuthHeaders(req.Header, passport, relayCanonicalHost(u.Host), http.MethodPost, u.Path, rawBody, time.Now()); err != nil {
		return map[string]any{"ok": false, "status": 0, "error": err.Error()}
	}
	cli := newRelayHTTPClient(10*time.Second, outerTLS)
	defer cli.CloseIdleConnections()
	resp, err := cli.Do(req)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": err.Error()}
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
			out["error"] = e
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
			"error":       err.Error(),
		}
	}
	nowSec := time.Now().Unix()
	expired := nowSec >= fp.Payload.EXP
	sigVerified := false
	trustEnforced := false
	if vd := relayLoadVerifiedDirectory(stateDir); vd != nil && len(vd.IssuerPubKeys) > 0 {
		trustEnforced = true
		sigVerified = relayVerifyIssuerSig(&fp.relayParsedCert, vd.IssuerPubKeys, vd.RevokedKids)
	}
	if trustEnforced && !sigVerified {
		return map[string]any{
			"ok":          false,
			"is_passport": true,
			"is_official": official,
			"error":       "issuer signature verification failed",
		}
	}
	if expectedNodeID != "" && fp.Payload.Scope == "pair_only" && !strings.EqualFold(fp.Payload.BindNode, expectedNodeID) {
		return map[string]any{
			"ok":          false,
			"is_passport": true,
			"is_official": official,
			"error":       "pair_only bind_node mismatch",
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
