package relaydir

import (
	"crypto/ed25519"
	"encoding/base64"
	"time"
)

const (
	DefaultOfficialRelayURL = "wss://relay-term.ifly.qzz.io:18445/v1"
	DefaultAuthBaseURL      = "https://auth.ifly.qzz.io"
	DefaultDirectoryURL     = "https://auth.ifly.qzz.io/v1/directory.json"
	DefaultRevocationsURL   = "https://auth.ifly.qzz.io/v1/revocations.json"

	SignerPrimary = "primary"
	SignerBackup  = "backup"

	KindDirectory   = "directory"
	KindRevocations = "revocations"

	StatusActive   = "active"
	StatusDraining = "draining"
	StatusDisabled = "disabled"

	PolicyPreferDefault = "prefer-default"
	PolicyFastest       = "fastest"

	MaxDirectoryRawSize    = 64 * 1024
	MaxDirectoryNodes      = 32
	MaxDirectoryLifetime   = 180 * 24 * time.Hour
	MaxRevocationsRawSize  = 1024 * 1024
	MaxRevocationsEntries  = 8000
	MaxRevocationsLifetime = 24 * time.Hour
	ClockSkewSec           = 300
)

// Roots holds the offline Ed25519 root public keys (primary + backup).
type Roots struct {
	Keys map[string]ed25519.PublicKey
}

// BuiltinRoots returns the compiled-in offline dual-root public keys (public keys only;
// private keys are stored strictly offline for signing directory.json).
var builtinRoots = Roots{
	Keys: map[string]ed25519.PublicKey{
		SignerPrimary: decodeRootPubB64U("QPWP5FtbqzaiJAlUKdVs9tAQV4LwTtx5P1NQt2mwUqU"),
		SignerBackup:  decodeRootPubB64U("KrphJOGpeqRTfKbWY1rlhiztOiYH3S9kGBBbkyfo6-s"),
	},
}

func BuiltinRoots() Roots {
	cp := make(map[string]ed25519.PublicKey, len(builtinRoots.Keys))
	for k, v := range builtinRoots.Keys {
		cp[k] = append(ed25519.PublicKey(nil), v...)
	}
	return Roots{Keys: cp}
}

func decodeRootPubB64U(s string) ed25519.PublicKey {
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil
	}
	return ed25519.PublicKey(b)
}

// DirectoryEnvelope is the signed outer wrapper for /v1/directory.json.
type DirectoryEnvelope struct {
	Kind    string `json:"kind"`
	Signer  string `json:"signer"`
	Payload string `json:"payload"` // strict base64url raw JSON bytes
	Sig     string `json:"sig"`     // strict base64url 64-byte Ed25519 sig
}

// RelayNodeEntry describes one relay node in the signed directory.
type RelayNodeEntry struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Region   string `json:"region"`
	URL      string `json:"url"`
	Status   string `json:"status"`
	Weight   int    `json:"weight"`
	Official bool   `json:"official"`
}

// DirectoryPayload is the signed trust bundle + multi-node directory payload.
type DirectoryPayload struct {
	Version           int               `json:"version"`
	Serial            uint64            `json:"serial"`
	IssuedAt          int64             `json:"issued_at"`
	ExpiresAt         int64             `json:"expires_at"`
	Policy            string            `json:"policy"`
	DefaultNode       string            `json:"default_node"`
	IssuerPubKeys     map[string]string `json:"issuer_pubkeys"`
	RevocationPubKeys map[string]string `json:"revocation_pubkeys"`
	RevokedKids       []string          `json:"revoked_kids"`
	Nodes             []RelayNodeEntry  `json:"nodes"`
}

// VerifiedDirectory holds a verified directory envelope plus decoded public keys.
type VerifiedDirectory struct {
	EnvelopeRaw       []byte
	PayloadRaw        []byte
	Payload           DirectoryPayload
	IssuerPubKeys     map[string]ed25519.PublicKey
	RevocationPubKeys map[string]ed25519.PublicKey
	RevokedKids       map[string]bool
}

// RevocationsEnvelope is the signed outer wrapper for /v1/revocations.json.
type RevocationsEnvelope struct {
	Kind    string `json:"kind"`
	Kid     string `json:"kid"`
	Payload string `json:"payload"` // strict base64url raw JSON bytes
	Sig     string `json:"sig"`     // strict base64url 64-byte Ed25519 sig
}

// RevocationsPayload lists revoked JTIs, banned subjects, and per-sub revocation timestamps.
type RevocationsPayload struct {
	Version          int              `json:"version"`
	Serial           uint64           `json:"serial"`
	IssuedAt         int64            `json:"issued_at"`
	ExpiresAt        int64            `json:"expires_at"`
	RevokedJTIs      []string         `json:"revoked_jtis"`
	RevokedSubs      []string         `json:"revoked_subs"`
	SubRevokedBefore map[string]int64 `json:"sub_revoked_before"`
}

// VerifiedRevocations holds a verified revocation list envelope and fast lookup maps.
type VerifiedRevocations struct {
	Kid              string
	EnvelopeRaw      []byte
	PayloadRaw       []byte
	Payload          RevocationsPayload
	RevokedJTIs      map[string]bool
	RevokedSubs      map[string]bool
	SubRevokedBefore map[string]int64
}

// IsExpired returns true if the revocation list has passed its hard expires_at deadline.
func (v *VerifiedRevocations) IsExpired(now time.Time) bool {
	if v == nil {
		return true
	}
	return now.Unix() >= v.Payload.ExpiresAt
}
