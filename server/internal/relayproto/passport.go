package relayproto

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	PassportPrefix       = "ift1."
	MaxFullPassportTTL   = 180 * 24 * time.Hour
	MaxPairOnlyTTL       = 10 * time.Minute
	PassportClockSkewSec = 300

	TierFree = "free"
	TierVIP  = "vip"

	ScopeFull     = "full"
	ScopePairOnly = "pair_only"

	CrockfordBase32Alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
)

var (
	reKid   = regexp.MustCompile(`^[a-z0-9_-]{1,16}$`)
	reSub   = regexp.MustCompile(`^(gh:[0-9]{1,20}|inv:[0-9a-f]{16}|vip:[a-z0-9_-]{1,32})$`)
	reB64U  = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

	reRedactPassport = regexp.MustCompile(`(?i)ift1(?:\.|%2e)[A-Za-z0-9_-]+(?:\.|%2e)[A-Za-z0-9_-]+(?:(?:\.|%2e)[A-Za-z0-9_-]+)?`)
	reRedactCertHdr  = regexp.MustCompile(`(?i)(X-TT-Cert\s*:\s*)[^\s\r\n]+`)
	reRedactQuerySec = regexp.MustCompile(`(?i)((?:[?&]|^)(?:pt|rt|code|exchange|passport|pair_ticket|transfer_code|local_token)=)[^&\s\r\n]+`)
	reRedactJSONSec  = regexp.MustCompile(`(?i)("(?:device_code|access_token|code_verifier|relay_token|relay_passport|passport|pair_ticket|transfer_code|exchange|token)"\s*:\s*")[^"]+(")`)
	reRedactCodes    = regexp.MustCompile(`(?i)\b(?:IFT|TR)-[0-9A-Za-z-]{8,}\b`)
)

// PassportPayload is the JSON payload signed inside an ift1 passport.
type PassportPayload struct {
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

// ParsedCert holds a parsed (not yet cryptographically verified) 3-part X-TT-Cert header.
type ParsedCert struct {
	CertHeader string
	PayloadRaw []byte
	IssuerSig  []byte
	Payload    PassportPayload
	UserPub    ed25519.PublicKey
}

// ParsedPassport holds a parsed 4-part local ift1 passport including its private seed.
type ParsedPassport struct {
	ParsedCert
	Seed       []byte
	PrivateKey ed25519.PrivateKey
}

// IsPassportToken returns true if s has the ift1. prefix.
func IsPassportToken(s string) bool {
	return strings.HasPrefix(strings.TrimSpace(s), PassportPrefix)
}

func decodeBase64URLStrict(s string) ([]byte, error) {
	if s == "" || !reB64U.MatchString(s) {
		return nil, errors.New("invalid base64url characters")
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
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

// ValidatePassportPayload validates all structural and domain invariants of a passport payload.
func ValidatePassportPayload(p *PassportPayload) (ed25519.PublicKey, error) {
	if p.V != 1 {
		return nil, fmt.Errorf("unsupported passport version: %d", p.V)
	}
	if !reKid.MatchString(p.Kid) {
		return nil, errors.New("invalid kid")
	}
	if !IsLowerHex(p.JTI, 16) {
		return nil, errors.New("invalid jti")
	}
	if !reSub.MatchString(p.Sub) {
		return nil, errors.New("invalid sub")
	}
	switch p.Tier {
	case TierFree:
		if p.MaxHosts < 1 || p.MaxHosts > 32 {
			return nil, fmt.Errorf("invalid free max_hosts: %d", p.MaxHosts)
		}
	case TierVIP:
		if p.MaxHosts != 0 {
			return nil, fmt.Errorf("vip max_hosts must be 0, got %d", p.MaxHosts)
		}
	default:
		return nil, fmt.Errorf("invalid tier: %q", p.Tier)
	}
	switch p.Scope {
	case ScopeFull:
		if p.BindNode != "" {
			return nil, errors.New("full scope must not set bind_node")
		}
	case ScopePairOnly:
		if !IsLowerHex(p.BindNode, 32) {
			return nil, errors.New("pair_only scope requires 32-hex bind_node")
		}
	default:
		return nil, fmt.Errorf("invalid scope: %q", p.Scope)
	}
	if len(p.Pub) != 43 {
		return nil, errors.New("invalid pub length")
	}
	pubBytes, err := decodeBase64URLStrict(p.Pub)
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		return nil, errors.New("invalid pub bytes")
	}
	if p.IAT <= 0 || p.EXP <= p.IAT {
		return nil, errors.New("invalid iat/exp ordering")
	}
	lifeSec := p.EXP - p.IAT
	if p.Scope == ScopePairOnly {
		if lifeSec > int64(MaxPairOnlyTTL/time.Second) {
			return nil, errors.New("pair_only ttl exceeds maximum")
		}
	} else {
		if lifeSec > int64(MaxFullPassportTTL/time.Second) {
			return nil, errors.New("full passport ttl exceeds maximum")
		}
	}
	return ed25519.PublicKey(pubBytes), nil
}

// ParsePassportCertHeader parses and structurally validates a 3-part X-TT-Cert header
// WITHOUT performing Ed25519 signature verification (used for cheap pre-auth checks).
// Rejects 4-part tokens containing private seeds and NEVER echoes raw input in errors.
func ParsePassportCertHeader(certHeader string) (*ParsedCert, error) {
	if len(certHeader) == 0 || len(certHeader) > MaxCertHeaderLen {
		return nil, errors.New("invalid cert header length")
	}
	parts := strings.Split(certHeader, ".")
	if len(parts) != 3 || parts[0] != "ift1" {
		return nil, errors.New("invalid cert header format")
	}
	payloadRaw, err := decodeBase64URLStrict(parts[1])
	if err != nil || len(payloadRaw) == 0 || len(payloadRaw) > MaxPassportPayloadLen {
		return nil, errors.New("invalid cert payload encoding")
	}
	issuerSig, err := decodeBase64URLStrict(parts[2])
	if err != nil || len(issuerSig) != ed25519.SignatureSize {
		return nil, errors.New("invalid issuer signature encoding")
	}
	var payload PassportPayload
	if err := decodeStrictJSON(payloadRaw, &payload); err != nil {
		return nil, errors.New("invalid cert payload json")
	}
	userPub, err := ValidatePassportPayload(&payload)
	if err != nil {
		return nil, err
	}
	return &ParsedCert{
		CertHeader: certHeader,
		PayloadRaw: payloadRaw,
		IssuerSig:  issuerSig,
		Payload:    payload,
		UserPub:    userPub,
	}, nil
}

// ParseFullPassport parses a 4-part local ift1 passport and validates seed->pub consistency.
func ParseFullPassport(fullToken string) (*ParsedPassport, error) {
	tok := strings.TrimSpace(fullToken)
	if len(tok) == 0 || len(tok) > MaxCertHeaderLen+64 {
		return nil, errors.New("invalid passport length")
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 4 || parts[0] != "ift1" {
		return nil, errors.New("invalid full passport format")
	}
	certHeader := parts[0] + "." + parts[1] + "." + parts[2]
	pc, err := ParsePassportCertHeader(certHeader)
	if err != nil {
		return nil, err
	}
	seed, err := decodeBase64URLStrict(parts[3])
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("invalid passport seed encoding")
	}
	priv := ed25519.NewKeyFromSeed(seed)
	derivedPub := priv.Public().(ed25519.PublicKey)
	if !bytes.Equal(derivedPub, pc.UserPub) {
		return nil, errors.New("passport seed does not match payload pubkey")
	}
	return &ParsedPassport{
		ParsedCert: *pc,
		Seed:       seed,
		PrivateKey: priv,
	}, nil
}

// PassportIssuerSignMessage constructs the domain-separated message signed by Issuer Ed25519 key.
func PassportIssuerSignMessage(payloadRaw []byte) []byte {
	msg := make([]byte, len(PassportSignPrefix)+len(payloadRaw))
	copy(msg, PassportSignPrefix)
	copy(msg[len(PassportSignPrefix):], payloadRaw)
	return msg
}

// VerifyIssuerSig checks the Issuer Ed25519 signature over a parsed cert.
func VerifyIssuerSig(pc *ParsedCert, issuerPubs map[string]ed25519.PublicKey, revokedKids map[string]bool) bool {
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
	return ed25519.Verify(pub, PassportIssuerSignMessage(pc.PayloadRaw), pc.IssuerSig)
}

// CheckCertTimeWindow checks iat/exp bounds against now.
func CheckCertTimeWindow(p *PassportPayload, now time.Time) error {
	nowSec := now.Unix()
	if p.IAT > nowSec+PassportClockSkewSec {
		return errors.New("passport iat in future")
	}
	if nowSec >= p.EXP {
		return errors.New("passport expired")
	}
	return nil
}

// IssuePassport issues a signed 4-part ift1 passport. If userSeed is nil, a fresh 32-byte seed is generated.
func IssuePassport(issuerPriv ed25519.PrivateKey, payload PassportPayload, userSeed []byte) (fullToken string, certHeader string, err error) {
	if len(issuerPriv) != ed25519.PrivateKeySize {
		return "", "", errors.New("invalid issuer private key")
	}
	if len(userSeed) == 0 {
		userSeed = make([]byte, ed25519.SeedSize)
		if _, err := rand.Read(userSeed); err != nil {
			return "", "", err
		}
	} else if len(userSeed) != ed25519.SeedSize {
		return "", "", errors.New("invalid user seed length")
	}
	userPriv := ed25519.NewKeyFromSeed(userSeed)
	userPub := userPriv.Public().(ed25519.PublicKey)
	payload.Pub = base64.RawURLEncoding.EncodeToString(userPub)
	if _, err := ValidatePassportPayload(&payload); err != nil {
		return "", "", err
	}
	payloadRaw, err := json.Marshal(payload)
	if err != nil {
		return "", "", err
	}
	if len(payloadRaw) > MaxPassportPayloadLen {
		return "", "", errors.New("serialized payload exceeds max size")
	}
	issuerSig := ed25519.Sign(issuerPriv, PassportIssuerSignMessage(payloadRaw))
	b64Payload := base64.RawURLEncoding.EncodeToString(payloadRaw)
	b64Sig := base64.RawURLEncoding.EncodeToString(issuerSig)
	b64Seed := base64.RawURLEncoding.EncodeToString(userSeed)
	certHeader = "ift1." + b64Payload + "." + b64Sig
	fullToken = certHeader + "." + b64Seed
	return fullToken, certHeader, nil
}

// EdgeV2CanonicalString constructs the canonical string for Relay Mode 2 Ed25519 edge signatures.
func EdgeV2CanonicalString(canonicalHost, method, path, nodeID, actionParam string, ts int64, nonce string) string {
	return EdgeV2SignPrefix + "\n" +
		CanonicalHost(canonicalHost) + "\n" +
		strings.ToUpper(method) + "\n" +
		path + "\n" +
		nodeID + "\n" +
		actionParam + "\n" +
		strconv.FormatInt(ts, 10) + "\n" +
		nonce
}

// ComputeEdgeV2Sig computes the 128-char lowercase hex Ed25519 signature for Relay edge auth.
func ComputeEdgeV2Sig(userPriv ed25519.PrivateKey, canonicalHost, method, path, nodeID, actionParam string, ts int64, nonce string) string {
	canon := EdgeV2CanonicalString(canonicalHost, method, path, nodeID, actionParam, ts, nonce)
	sig := ed25519.Sign(userPriv, []byte(canon))
	return hex.EncodeToString(sig)
}

func isValidCanonicalHost(canonicalHost string) bool {
	h := CanonicalHost(canonicalHost)
	return h != "" && !strings.ContainsAny(h, "\r\n\x00 ")
}

// VerifyEdgeV2Sig verifies a 128-char lowercase hex Ed25519 signature for Relay edge auth.
func VerifyEdgeV2Sig(userPub ed25519.PublicKey, gotSigHex, canonicalHost, method, path, nodeID, actionParam string, ts int64, nonce string) bool {
	if len(userPub) != ed25519.PublicKeySize || !IsLowerHex(gotSigHex, 128) || !isValidCanonicalHost(canonicalHost) {
		return false
	}
	if strings.ContainsAny(method+path+nodeID+actionParam+nonce, "\r\n\x00") {
		return false
	}
	sigBytes, err := hex.DecodeString(gotSigHex)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return false
	}
	canon := EdgeV2CanonicalString(canonicalHost, method, path, nodeID, actionParam, ts, nonce)
	return ed25519.Verify(userPub, []byte(canon), sigBytes)
}

// AuthV1CanonicalString constructs the canonical string for auth.ifly.qzz.io Ed25519 requests.
func AuthV1CanonicalString(canonicalHost, method, path string, rawBody []byte, ts int64, nonce string) string {
	sum := sha256.Sum256(rawBody)
	return AuthV1SignPrefix + "\n" +
		CanonicalHost(canonicalHost) + "\n" +
		strings.ToUpper(method) + "\n" +
		path + "\n" +
		hex.EncodeToString(sum[:]) + "\n" +
		strconv.FormatInt(ts, 10) + "\n" +
		nonce
}

// SignAuthHeaders populates X-TT-Cert / X-TT-Ts / X-TT-Nonce / X-TT-Sig for auth.ifly.qzz.io endpoints.
func SignAuthHeaders(hdr http.Header, fullPassport, canonicalHost, method, path string, rawBody []byte, now time.Time) error {
	if !isValidCanonicalHost(canonicalHost) {
		return errors.New("invalid canonicalHost")
	}
	if strings.ContainsAny(method+path, "\r\n\x00") {
		return errors.New("invalid method or path")
	}
	p, err := ParseFullPassport(fullPassport)
	if err != nil {
		return err
	}
	nonce, err := RandomHex(16)
	if err != nil {
		return err
	}
	ts := now.Unix()
	canon := AuthV1CanonicalString(canonicalHost, method, path, rawBody, ts, nonce)
	sig := ed25519.Sign(p.PrivateKey, []byte(canon))
	hdr.Set(HeaderCert, p.CertHeader)
	hdr.Set(HeaderTs, strconv.FormatInt(ts, 10))
	hdr.Set(HeaderNonce, nonce)
	hdr.Set(HeaderSig, hex.EncodeToString(sig))
	return nil
}

// VerifyAuthV1Sig verifies a 128-char lowercase hex Ed25519 signature for auth.ifly.qzz.io endpoints.
func VerifyAuthV1Sig(userPub ed25519.PublicKey, gotSigHex, canonicalHost, method, path string, rawBody []byte, ts int64, nonce string) bool {
	if len(userPub) != ed25519.PublicKeySize || !IsLowerHex(gotSigHex, 128) || !isValidCanonicalHost(canonicalHost) {
		return false
	}
	if strings.ContainsAny(method+path+nonce, "\r\n\x00") {
		return false
	}
	sigBytes, err := hex.DecodeString(gotSigHex)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return false
	}
	canon := AuthV1CanonicalString(canonicalHost, method, path, rawBody, ts, nonce)
	return ed25519.Verify(userPub, []byte(canon), sigBytes)
}

// NormalizeCrockfordCode normalizes an invite ("IFT") or transfer ("TR") code to
// "<PREFIX>-<16 Crockford Base32 chars>" (80-bit entropy) with O->0 and I/L->1 mapping.
func NormalizeCrockfordCode(raw, expectedPrefix string) (string, error) {
	pfx := strings.ToUpper(strings.TrimSpace(expectedPrefix))
	if pfx == "" {
		return "", errors.New("empty prefix")
	}
	var cleaned strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		if r == '-' || r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			continue
		}
		cleaned.WriteRune(r)
	}
	s := cleaned.String()
	if !strings.HasPrefix(s, pfx) {
		return "", fmt.Errorf("code must start with %s", pfx)
	}
	body := s[len(pfx):]
	if len(body) != 16 {
		return "", fmt.Errorf("code body must be 16 chars, got %d", len(body))
	}
	var norm strings.Builder
	norm.Grow(len(pfx) + 1 + 16)
	norm.WriteString(pfx)
	norm.WriteByte('-')
	for i := 0; i < len(body); i++ {
		c := body[i]
		switch c {
		case 'O':
			c = '0'
		case 'I', 'L':
			c = '1'
		}
		if strings.IndexByte(CrockfordBase32Alphabet, c) < 0 {
			return "", fmt.Errorf("invalid crockford base32 character: %q", c)
		}
		norm.WriteByte(c)
	}
	return norm.String(), nil
}

// RedactSecrets masks ift1 passports, X-TT-Cert headers, pair tickets, invite/transfer codes,
// and common OAuth/relay secret fields before logging or returning diagnostics.
func RedactSecrets(s string) string {
	if s == "" {
		return s
	}
	s = reRedactPassport.ReplaceAllString(s, "ift1.<redacted>")
	s = reRedactCertHdr.ReplaceAllString(s, "${1}<redacted>")
	s = reRedactQuerySec.ReplaceAllString(s, "${1}<redacted>")
	s = reRedactJSONSec.ReplaceAllString(s, "${1}<redacted>${2}")
	s = reRedactCodes.ReplaceAllString(s, "<redacted-code>")
	return s
}
