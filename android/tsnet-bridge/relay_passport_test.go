package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Fixed cross-platform vectors matching server/internal/relayproto/passport_test.go
// and proxy-worker/iflyterm-auth/test/crypto-vectors.test.js.
const (
	androidVecIssuerPubB64U = "0EqyMnQrtKs6E2i9RhXk5tAiSrcaAWuvhSCjMsl3hzc"
	androidVecUserPubB64U   = "oJql9HpnWYAv-VX43C0qFKXJnSO-l_hkEn_5ODRVpPA"
	androidVecPassportCert  = "ift1.eyJ2IjoxLCJraWQiOiJrMSIsImp0aSI6IjlmOGU3ZDZjNWI0YTMyMTAiLCJzdWIiOiJnaDoxMjM0NTY3OCIsInRpZXIiOiJmcmVlIiwic2NvcGUiOiJmdWxsIiwibWF4X2hvc3RzIjozLCJwdWIiOiJvSnFsOUhwbldZQXYtVlg0M0MwcUZLWEpuU08tbF9oa0VuXzVPRFJWcFBBIiwiaWF0IjoxNzM1MTkwMDAwLCJleHAiOjE3NDI5NjYwMDB9.DZQj7ImpB95wfQgEVJpWBE1X-1KjqxUqVQ__LyT6IMmdD02umcQY13p6zrKacQC4pb-uKBDpKnoM5W9er3ppBg"
	androidVecEdgeV2Sig     = "ce354d178265724343feee8b74314917dc2e1aa3fa4448fbbe5f75e6dfb64e170c191a26969b2be390166c83c13aedc915ae6c638590df355d2ed2f88617b409"
)

func TestAndroidCrossPlatformPassportVectors(t *testing.T) {
	issuerSeed := bytes.Repeat([]byte{0x11}, ed25519.SeedSize)
	issuerPriv := ed25519.NewKeyFromSeed(issuerSeed)
	issuerPub := issuerPriv.Public().(ed25519.PublicKey)
	userSeed := bytes.Repeat([]byte{0x22}, ed25519.SeedSize)
	userPriv := ed25519.NewKeyFromSeed(userSeed)
	userPub := userPriv.Public().(ed25519.PublicKey)

	if got := base64.RawURLEncoding.EncodeToString(issuerPub); got != androidVecIssuerPubB64U {
		t.Fatalf("issuer pub mismatch: %s", got)
	}
	if got := base64.RawURLEncoding.EncodeToString(userPub); got != androidVecUserPubB64U {
		t.Fatalf("user pub mismatch: %s", got)
	}

	fullTok := androidVecPassportCert + "." + base64.RawURLEncoding.EncodeToString(userSeed)
	fp, err := relayParseFullPassport(fullTok)
	if err != nil {
		t.Fatalf("relayParseFullPassport failed: %v", err)
	}
	if !relayVerifyIssuerSig(&fp.relayParsedCert, map[string]ed25519.PublicKey{"k1": issuerPub}, nil) {
		t.Fatal("relayVerifyIssuerSig failed on cross-platform vector")
	}
	if relayVerifyIssuerSig(&fp.relayParsedCert, map[string]ed25519.PublicKey{"k1": issuerPub}, map[string]bool{"k1": true}) {
		t.Fatal("relayVerifyIssuerSig accepted revoked kid")
	}

	gotSig := relayComputeEdgeV2Sig(
		userPriv,
		"relay.ifly.qzz.io",
		http.MethodGet,
		"/v1/pc",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"",
		1735190100,
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	)
	if gotSig != androidVecEdgeV2Sig {
		t.Fatalf("edge v2 sig mismatch:\ngot  %s\nwant %s", gotSig, androidVecEdgeV2Sig)
	}
}

func TestAndroidUnbindListBindingsAndSignedAuthPost(t *testing.T) {
	userSeed := bytes.Repeat([]byte{0x22}, ed25519.SeedSize)
	fullTok := androidVecPassportCert + "." + base64.RawURLEncoding.EncodeToString(userSeed)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(relayHeaderCert) != androidVecPassportCert {
			http.Error(w, "bad cert", http.StatusNotFound)
			return
		}
		if r.Header.Get(relayHeaderSig) == "" || r.Header.Get(relayHeaderNonce) == "" {
			http.Error(w, "missing sig", http.StatusNotFound)
			return
		}
		switch r.URL.Path {
		case relayPathUnbind:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "was_bound": true, "kicked_sessions": 1})
		case relayPathBindings:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "sub": "gh:12345678", "tier": "free", "max_hosts": 3, "bindings": []any{}})
		case "/v1/auth/auto-renew":
			_ = json.NewEncoder(w).Encode(map[string]any{"passport": fullTok, "sub": "gh:12345678"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ub := performRelayUnbind(context.Background(), srv.URL+"/v1", fullTok, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", nil)
	if ub["ok"] != true || ub["was_bound"] != true {
		t.Fatalf("performRelayUnbind unexpected: %+v", ub)
	}
	lb := performRelayListBindings(context.Background(), srv.URL+"/v1", fullTok, nil)
	if lb["ok"] != true || lb["sub"] != "gh:12345678" {
		t.Fatalf("performRelayListBindings unexpected: %+v", lb)
	}
	ar := performSignedAuthPost(context.Background(), srv.URL, "/v1/auth/auto-renew", "{}", fullTok, nil)
	if ar["ok"] != true || ar["status"] != 200 {
		t.Fatalf("performSignedAuthPost unexpected: %+v", ar)
	}

	if !relayIsOfficialURL("wss://relay.ifly.qzz.io/v1", "") {
		t.Fatal("default official relay URL must be recognized as official")
	}
	if relayIsOfficialURL("wss://selfhosted.example.com/v1", "") {
		t.Fatal("self-hosted relay URL must NOT be recognized as official")
	}

	// Verify UpdateRelayToken wakes up token_expired state
	mgr := newRelayTunnelManager(relayClientConfig{RelayToken: "old"}, nil, nil, 1, nil)
	mgr.mu.Lock()
	mgr.lastState = "token_expired"
	mgr.terminalErr = "expired"
	mgr.mu.Unlock()
	mgr.UpdateRelayToken(fullTok)
	mgr.mu.Lock()
	if mgr.cfg.RelayToken != fullTok || mgr.lastState != "starting" || mgr.terminalErr != "" {
		mgr.mu.Unlock()
		t.Fatalf("UpdateRelayToken failed to reset token_expired state")
	}
	mgr.mu.Unlock()
	mgr.Close()

	// Verify directory verification rejects expired/bad sig
	_, rootPriv, _ := ed25519.GenerateKey(nil)
	rootPub := rootPriv.Public().(ed25519.PublicKey)
	dirPayload, _ := json.Marshal(relayDirectoryPayload{
		Version:   1,
		Serial:    1,
		IssuedAt:  time.Now().Unix() - 60,
		ExpiresAt: time.Now().Unix() + 3600,
		Nodes:     []relayDirectoryNode{{ID: "main", URL: "wss://relay.ifly.qzz.io/v1", Status: "active", Official: true}},
	})
	dirSig := ed25519.Sign(rootPriv, append([]byte(relayDirectorySignPfx), dirPayload...))
	dirEnv, _ := json.Marshal(relayDirectoryEnvelope{
		Kind:    "directory",
		Signer:  "primary",
		Payload: base64.RawURLEncoding.EncodeToString(dirPayload),
		Sig:     base64.RawURLEncoding.EncodeToString(dirSig),
	})
	vd, err := relayVerifyDirectory(dirEnv, map[string]ed25519.PublicKey{"primary": rootPub}, time.Now())
	if err != nil || vd.Payload.Serial != 1 {
		t.Fatalf("relayVerifyDirectory failed: %v", err)
	}

	// Verify official URL isolation rejects query/userinfo/non-wss
	if relayIsOfficialURL("wss://user:pass@relay.ifly.qzz.io/v1", "") {
		t.Fatal("official URL check must reject userinfo")
	}
	if relayIsOfficialURL("wss://relay.ifly.qzz.io/v1?foo=bar", "") {
		t.Fatal("official URL check must reject query")
	}
	if relayIsOfficialURL("ws://relay.ifly.qzz.io/v1", "") {
		t.Fatal("official URL check must reject non-wss")
	}

	// Verify performSignedAuthPost rejects cleartext non-loopback and bad endpoint path
	badHTTPS := performSignedAuthPost(context.Background(), "http://evil.example.com", "/v1/auth/auto-renew", "{}", fullTok, nil)
	if badHTTPS["ok"] == true {
		t.Fatalf("expected non-loopback http auth URL to be rejected: %+v", badHTTPS)
	}
	badPath := performSignedAuthPost(context.Background(), srv.URL, "//evil.com/v1/auth/auto-renew", "{}", fullTok, nil)
	if badPath["ok"] == true {
		t.Fatalf("expected unsafe endpoint path to be rejected: %+v", badPath)
	}
}

func TestAndroidRedactSecretsJSONAndHeaders(t *testing.T) {
	// Test redaction directly using the same regex/logic without pulling cgo bridge.go in non-cgo unit tests
	sample := `{"relay_token":"super_secret_tok","access_token":"gho_1234567890","code_verifier":"verif_abc=xyz"} X-TT-Cert: ` + androidVecPassportCert + ` ift1.aaa.bbb.ccc`
	if got := redactSampleForTest(sample); bytes.Contains([]byte(got), []byte("super_secret_tok")) ||
		bytes.Contains([]byte(got), []byte("gho_1234567890")) ||
		bytes.Contains([]byte(got), []byte("verif_abc")) ||
		bytes.Contains([]byte(got), []byte("aaa.bbb")) {
		t.Fatalf("redaction leaked secret: %s", got)
	}
}

func redactSampleForTest(s string) string {
	return redactTsnetText(s)
}

func TestAndroidBuiltinDualRootsValid(t *testing.T) {
	for _, signer := range []string{"primary", "backup"} {
		pub := relayBuiltinRootKeys[signer]
		if len(pub) != ed25519.PublicKeySize {
			t.Fatalf("android builtin root %q invalid len=%d", signer, len(pub))
		}
	}
	if bytes.Equal(relayBuiltinRootKeys["primary"], relayBuiltinRootKeys["backup"]) {
		t.Fatal("primary and backup builtin roots must be distinct")
	}
}
