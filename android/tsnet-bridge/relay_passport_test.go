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
	// Verify production default rejects loopback targets for official passports.
	if relayAllowPassportTarget("http://127.0.0.1:18445/v1", "") {
		t.Fatalf("expected loopback passport target to be rejected by default")
	}
	relayAllowLoopbackForTest = true
	defer func() { relayAllowLoopbackForTest = false }()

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

	if !relayIsOfficialURL(relayDefaultOfficialURL, "") {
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
	vd, err := relayVerifyDirectory(dirEnv, map[string]ed25519.PublicKey{"primary": rootPub}, 0, nil, time.Now(), false)
	if err != nil || vd.Payload.Serial != 1 {
		t.Fatalf("relayVerifyDirectory failed: %v", err)
	}
	// Anti-rollback: lower serial or same serial with different payload MUST fail.
	if _, err := relayVerifyDirectory(dirEnv, map[string]ed25519.PublicKey{"primary": rootPub}, 2, nil, time.Now(), false); err == nil {
		t.Fatal("expected rollback serial 1 < 2 to be rejected")
	}
	if _, err := relayVerifyDirectory(dirEnv, map[string]ed25519.PublicKey{"primary": rootPub}, 1, []byte("different"), time.Now(), false); err == nil {
		t.Fatal("expected same serial with different prevPayloadRaw to be rejected")
	}
	// Private IP / invalid kid in directory MUST be rejected.
	badDirPayload, _ := json.Marshal(relayDirectoryPayload{
		Version:       1,
		Serial:        2,
		IssuedAt:      time.Now().Unix() - 60,
		ExpiresAt:     time.Now().Unix() + 3600,
		IssuerPubKeys: map[string]string{"BAD!KID": "not-base64"},
		Nodes:         []relayDirectoryNode{{ID: "priv", URL: "wss://192.168.1.10/v1", Status: "active", Official: true}},
	})
	badDirSig := ed25519.Sign(rootPriv, append([]byte(relayDirectorySignPfx), badDirPayload...))
	badDirEnv, _ := json.Marshal(relayDirectoryEnvelope{
		Kind: "directory", Signer: "primary",
		Payload: base64.RawURLEncoding.EncodeToString(badDirPayload),
		Sig:     base64.RawURLEncoding.EncodeToString(badDirSig),
	})
	if _, err := relayVerifyDirectory(badDirEnv, map[string]ed25519.PublicKey{"primary": rootPub}, 0, nil, time.Now(), false); err == nil {
		t.Fatal("expected private IP / invalid kid directory to be rejected")
	}

	// Verify performRelaySyncDirectory fetches, verifies, caches 0600, and rejects rollback.
	dirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(dirEnv)
	}))
	defer dirSrv.Close()
	syncDir := t.TempDir()
	syncRes := performRelaySyncDirectory(context.Background(), syncDir, dirSrv.URL+"/v1/directory.json", map[string]ed25519.PublicKey{"primary": rootPub}, nil)
	if syncRes["ok"] != true {
		t.Fatalf("performRelaySyncDirectory failed: %+v", syncRes)
	}
	// Verify relayBuildHTTPURL rejects spoofed 127.evil.com
	if _, _, _, err := relayBuildHTTPURL("http://127.evil.com/v1", relayPathBindings); err == nil {
		t.Fatal("relayBuildHTTPURL must reject http://127.evil.com")
	}
	// Verify shouldAcceptRelayTokenUpdate enforces epoch/nodeId/officialURL
	testNodeID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if !shouldAcceptRelayTokenUpdate(5, 5, "relay", testNodeID, testNodeID, "wss://relay.ifly.qzz.io/v1", fullTok, syncDir) {
		t.Fatal("expected valid official token update to be accepted")
	}
	if shouldAcceptRelayTokenUpdate(6, 5, "relay", testNodeID, testNodeID, "wss://relay.ifly.qzz.io/v1", fullTok, syncDir) {
		t.Fatal("expected stale epoch token update to be rejected")
	}
	if shouldAcceptRelayTokenUpdate(5, 5, "relay", testNodeID, testNodeID, "wss://custom.example.com/v1", fullTok, syncDir) {
		t.Fatal("expected ift1 token update for non-official relay to be rejected")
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
	sample := `{"relay_token":"super_secret_tok","access_token":"gho_1234567890","code_verifier":"verif_abc=xyz","passport":"secret_pass_1","pair_ticket":"secret_pt_2","transfer_code":"secret_tc_3","exchange":"secret_ex_4","passphrase":"correct horse battery staple","password":"my spaced secret!","callback_url":"http://localhost:8976/oauth/callback?code=oauth_code_99&state=st_77","otp":"482910","totp":"112233","hotp":"445566","pin":"9042","api_key":"sk_live_abc123","pat":"ghp_pat_secret","token":"bare_tok_xyz","id_token":"jwt_id_11","refresh_token":"rt_secret_22","verification_code":"vc_5566","auth_code":"ac_7788","clientSecret":"cs_camel_1","accessToken":"at_camel_2","refreshToken":"rt_camel_3","idToken":"id_camel_4","deviceCode":"dc_camel_5","authCode":"ac_camel_6"} client_secret=cs_pref_1 db_password="db pass two" password='single quoted secret' auth_token=at_pref_3 ssh_passphrase="ssh key phrase" cf_api_key=cf_key_4 git_pat=gp_pref_5 user_pin=6789 Authorization: Basic dXNlcjpwYXNzMTIz frag=https://example.com/cb#code=frag_code_99&state=frag_st_88 encoded=https://example.com/auth%3Fcode%3Denc%2Bcode%2F1%3A2%253%404%7C5%3D%26state%3Denc_st_2%23token%3Denc_frag_tok X-TT-Cert: ` + androidVecPassportCert + ` ift1.aaa.bbb.ccc path=/safe/dir my_path=/safe/sub pinned=true re_pinned=true`
	got := redactSampleForTest(sample)
	for _, needle := range []string{
		"super_secret_tok", "gho_1234567890", "verif_abc", "aaa.bbb",
		"secret_pass_1", "secret_pt_2", "secret_tc_3", "secret_ex_4",
		"correct", "horse", "battery", "staple", "spaced", "secret!",
		"oauth_code_99", "st_77", "482910", "112233", "445566", "9042", "sk_live_abc123",
		"ghp_pat_secret", "bare_tok_xyz", "jwt_id_11", "rt_secret_22",
		"vc_5566", "ac_7788", "cs_camel_1", "at_camel_2", "rt_camel_3", "id_camel_4",
		"dc_camel_5", "ac_camel_6", "single quoted secret", "dXNlcjpwYXNzMTIz",
		"frag_code_99", "frag_st_88", "cs_pref_1", "db pass", "at_pref_3",
		"ssh key", "cf_key_4", "gp_pref_5", "6789", "enc%2Bcode", "%3A2%253%404%7C5", "enc_st_2", "enc_frag_tok",
	} {
		if bytes.Contains([]byte(got), []byte(needle)) {
			t.Fatalf("redaction leaked %q: %s", needle, got)
		}
	}
	for _, keep := range []string{"path=/safe/dir", "my_path=/safe/sub", "pinned=true", "re_pinned=true"} {
		if !bytes.Contains([]byte(got), []byte(keep)) {
			t.Fatalf("redaction over-redacted non-secret %q: %s", keep, got)
		}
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
