package relayproto

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestPassportIssueParseAndVerify(t *testing.T) {
	issuerSeed := bytes.Repeat([]byte{0x11}, ed25519.SeedSize)
	issuerPriv := ed25519.NewKeyFromSeed(issuerSeed)
	issuerPub := issuerPriv.Public().(ed25519.PublicKey)
	userSeed := bytes.Repeat([]byte{0x22}, ed25519.SeedSize)

	baseTS := int64(1735190000)
	fullTok, certHdr, err := IssuePassport(issuerPriv, PassportPayload{
		V:        1,
		Kid:      "k1",
		JTI:      "9f8e7d6c5b4a3210",
		Sub:      "gh:12345678",
		Tier:     TierFree,
		Scope:    ScopeFull,
		MaxHosts: 3,
		IAT:      baseTS,
		EXP:      baseTS + 90*86400,
	}, userSeed)
	if err != nil {
		t.Fatalf("IssuePassport failed: %v", err)
	}
	if !IsPassportToken(fullTok) {
		t.Fatalf("expected IsPassportToken=true")
	}
	if len(strings.Split(fullTok, ".")) != 4 {
		t.Fatalf("expected 4-part full passport")
	}
	if len(strings.Split(certHdr, ".")) != 3 {
		t.Fatalf("expected 3-part cert header")
	}

	// Reject 4-part token in X-TT-Cert
	if _, err := ParsePassportCertHeader(fullTok); err == nil {
		t.Fatal("ParsePassportCertHeader must reject 4-part token containing seed")
	}

	pc, err := ParsePassportCertHeader(certHdr)
	if err != nil {
		t.Fatalf("ParsePassportCertHeader failed: %v", err)
	}
	pubs := map[string]ed25519.PublicKey{"k1": issuerPub}
	if !VerifyIssuerSig(pc, pubs, nil) {
		t.Fatal("VerifyIssuerSig failed for valid cert")
	}
	if VerifyIssuerSig(pc, pubs, map[string]bool{"k1": true}) {
		t.Fatal("VerifyIssuerSig accepted revoked kid")
	}
	if err := CheckCertTimeWindow(&pc.Payload, time.Unix(baseTS+10, 0)); err != nil {
		t.Fatalf("CheckCertTimeWindow unexpected error: %v", err)
	}
	if err := CheckCertTimeWindow(&pc.Payload, time.Unix(baseTS+90*86400, 0)); err == nil {
		t.Fatal("CheckCertTimeWindow must reject expired cert (now == exp)")
	}
	if err := CheckCertTimeWindow(&pc.Payload, time.Unix(baseTS-301, 0)); err == nil {
		t.Fatal("CheckCertTimeWindow must reject future iat beyond skew")
	}

	// Parse full passport and verify edge v2 & auth v1 signatures
	fp, err := ParseFullPassport(fullTok)
	if err != nil {
		t.Fatalf("ParseFullPassport failed: %v", err)
	}
	hdr := make(http.Header)
	now := time.Unix(baseTS+100, 0)
	nodeID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if err := SignEdgeHeaders(hdr, fullTok, "Relay.Ifly.Qzz.IO:443", http.MethodGet, PathConnect, nodeID, "purpose=mux", now); err != nil {
		t.Fatalf("SignEdgeHeaders failed: %v", err)
	}
	if hdr.Get(HeaderCert) != certHdr {
		t.Fatalf("HeaderCert mismatch (must not leak seed)")
	}
	if !VerifyEdgeV2Sig(fp.UserPub, hdr.Get(HeaderSig), "relay.ifly.qzz.io", http.MethodGet, PathConnect, nodeID, "purpose=mux", now.Unix(), hdr.Get(HeaderNonce)) {
		t.Fatal("VerifyEdgeV2Sig failed")
	}
	if VerifyEdgeV2Sig(fp.UserPub, hdr.Get(HeaderSig), "relay-other.ifly.qzz.io", http.MethodGet, PathConnect, nodeID, "purpose=mux", now.Unix(), hdr.Get(HeaderNonce)) {
		t.Fatal("VerifyEdgeV2Sig accepted wrong host")
	}
	if VerifyEdgeV2Sig(fp.UserPub, hdr.Get(HeaderSig), "relay.ifly.qzz.io", http.MethodGet, PathConnect, nodeID, "purpose=pair", now.Unix(), hdr.Get(HeaderNonce)) {
		t.Fatal("VerifyEdgeV2Sig accepted tampered purpose")
	}

	// Auth v1 signing with body hash
	authHdr := make(http.Header)
	body := []byte(`{"node_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`)
	if err := SignAuthHeaders(authHdr, fullTok, "auth.ifly.qzz.io", http.MethodPost, "/v1/auth/pair-ticket", body, now); err != nil {
		t.Fatalf("SignAuthHeaders failed: %v", err)
	}
	if !VerifyAuthV1Sig(fp.UserPub, authHdr.Get(HeaderSig), "auth.ifly.qzz.io", http.MethodPost, "/v1/auth/pair-ticket", body, now.Unix(), authHdr.Get(HeaderNonce)) {
		t.Fatal("VerifyAuthV1Sig failed")
	}
	if VerifyAuthV1Sig(fp.UserPub, authHdr.Get(HeaderSig), "auth.ifly.qzz.io", http.MethodPost, "/v1/auth/pair-ticket", []byte(`{"node_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}`), now.Unix(), authHdr.Get(HeaderNonce)) {
		t.Fatal("VerifyAuthV1Sig accepted tampered body")
	}

	// Deterministic cross-platform vector logging (for Worker JS & Android tsnet-bridge tests)
	detSig := ComputeEdgeV2Sig(fp.PrivateKey, "relay.ifly.qzz.io", http.MethodGet, PathPC, nodeID, "", baseTS+100, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	t.Logf("VECTOR_ISSUER_PUB_B64U=%s", base64.RawURLEncoding.EncodeToString(issuerPub))
	t.Logf("VECTOR_USER_PUB_B64U=%s", fp.Payload.Pub)
	t.Logf("VECTOR_PASSPORT_CERT=%s", certHdr)
	t.Logf("VECTOR_EDGE_V2_SIG=%s", detSig)
}

func TestPassportValidationEdgeCases(t *testing.T) {
	issuerPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x33}, ed25519.SeedSize))
	userSeed := bytes.Repeat([]byte{0x44}, ed25519.SeedSize)
	baseTS := int64(1735190000)

	// Invalid cases
	badCases := []struct {
		name string
		p    PassportPayload
	}{
		{"free_zero_hosts", PassportPayload{V: 1, Kid: "k1", JTI: "0123456789abcdef", Sub: "gh:1", Tier: TierFree, Scope: ScopeFull, MaxHosts: 0, IAT: baseTS, EXP: baseTS + 3600}},
		{"vip_nonzero_hosts", PassportPayload{V: 1, Kid: "k1", JTI: "0123456789abcdef", Sub: "gh:1", Tier: TierVIP, Scope: ScopeFull, MaxHosts: 3, IAT: baseTS, EXP: baseTS + 3600}},
		{"exp_le_iat", PassportPayload{V: 1, Kid: "k1", JTI: "0123456789abcdef", Sub: "gh:1", Tier: TierFree, Scope: ScopeFull, MaxHosts: 3, IAT: baseTS, EXP: baseTS}},
		{"full_ttl_over_180d", PassportPayload{V: 1, Kid: "k1", JTI: "0123456789abcdef", Sub: "gh:1", Tier: TierFree, Scope: ScopeFull, MaxHosts: 3, IAT: baseTS, EXP: baseTS + 181*86400}},
		{"ttl_int64_duration_overflow", PassportPayload{V: 1, Kid: "k1", JTI: "0123456789abcdef", Sub: "gh:1", Tier: TierFree, Scope: ScopeFull, MaxHosts: 3, IAT: baseTS, EXP: baseTS + 9223372037}},
		{"pair_only_missing_bind", PassportPayload{V: 1, Kid: "k1", JTI: "0123456789abcdef", Sub: "gh:1", Tier: TierFree, Scope: ScopePairOnly, MaxHosts: 3, IAT: baseTS, EXP: baseTS + 300}},
		{"pair_only_ttl_over_10m", PassportPayload{V: 1, Kid: "k1", JTI: "0123456789abcdef", Sub: "gh:1", Tier: TierFree, Scope: ScopePairOnly, BindNode: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", MaxHosts: 3, IAT: baseTS, EXP: baseTS + 601}},
		{"full_with_bind_node", PassportPayload{V: 1, Kid: "k1", JTI: "0123456789abcdef", Sub: "gh:1", Tier: TierFree, Scope: ScopeFull, BindNode: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", MaxHosts: 3, IAT: baseTS, EXP: baseTS + 3600}},
		{"bad_sub", PassportPayload{V: 1, Kid: "k1", JTI: "0123456789abcdef", Sub: "gh:notdigits", Tier: TierFree, Scope: ScopeFull, MaxHosts: 3, IAT: baseTS, EXP: baseTS + 3600}},
	}
	for _, tc := range badCases {
		if _, _, err := IssuePassport(issuerPriv, tc.p, userSeed); err == nil {
			t.Fatalf("case %s: expected error, got nil", tc.name)
		}
	}

	// Valid invite sub + pair_only
	if _, _, err := IssuePassport(issuerPriv, PassportPayload{
		V: 1, Kid: "k1", JTI: "0123456789abcdef", Sub: "inv:0123456789abcdef",
		Tier: TierFree, Scope: ScopePairOnly, BindNode: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		MaxHosts: 3, IAT: baseTS, EXP: baseTS + 300,
	}, userSeed); err != nil {
		t.Fatalf("valid pair_only failed: %v", err)
	}

	// Strict JSON: reject unknown field & trailing bytes
	unknownJSON := []byte(`{"v":1,"kid":"k1","jti":"0123456789abcdef","sub":"gh:1","tier":"free","scope":"full","max_hosts":3,"pub":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","iat":1735190000,"exp":1735193600,"extra":1}`)
	badCert := "ift1." + base64.RawURLEncoding.EncodeToString(unknownJSON) + "." + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 64))
	if _, err := ParsePassportCertHeader(badCert); err == nil {
		t.Fatal("must reject unknown JSON field")
	}

	// RegV2 message format
	m2 := BuildRegSignMessageV2("Relay.Ifly.Qzz.IO:443", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", 1735190000, true)
	want := "tailterm-relay-reg-v2\nrelay.ifly.qzz.io\n/v1/pc\naaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\ncccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc\n1735190000\n1"
	if string(m2) != want {
		t.Fatalf("BuildRegSignMessageV2 = %q, want %q", string(m2), want)
	}
}

func TestCrockfordAndRedact(t *testing.T) {
	got, err := NormalizeCrockfordCode(" ift-o1il-2345-abcd-efgh ", "IFT")
	if err != nil {
		t.Fatalf("NormalizeCrockfordCode failed: %v", err)
	}
	if got != "IFT-01112345ABCDEFGH" {
		t.Fatalf("got %q, want IFT-01112345ABCDEFGH", got)
	}
	if _, err := NormalizeCrockfordCode("IFT-0123-4567-89AB-CDEU", "IFT"); err == nil {
		t.Fatal("expected invalid 'U' to be rejected")
	}

	sample := "pair?pt=ift1.aaa.bbb.ccc&code=1234 X-TT-Cert: ift1.xxx.yyy IFT-0123-4567-89AB-CDEF {\"device_code\":\"secret\"}"
	redacted := RedactSecrets(sample)
	for _, leak := range []string{"aaa.bbb.ccc", "xxx.yyy", "1234", "0123-4567", "secret"} {
		if strings.Contains(redacted, leak) {
			t.Fatalf("RedactSecrets leaked %q in %q", leak, redacted)
		}
	}
}
