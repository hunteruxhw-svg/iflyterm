package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestCrossPlatformProtocolVectors verifies exact byte-for-byte parity with wt-mirror/internal/relayproto.
func TestCrossPlatformProtocolVectors(t *testing.T) {
	gotEdge := relayComputeEdgeSig(
		"0123456789abcdef0123456789abcdef",
		"GET",
		"/v1/pc",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"",
		1735190000,
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	)
	const wantEdge = "452ebf4c2caef8512caef2d310af42f6338f01ed09da39f785554033687c5b4f"
	if gotEdge != wantEdge {
		t.Fatalf("edge sig mismatch:\n got=%s\nwant=%s", gotEdge, wantEdge)
	}

	cb := bytes.Repeat([]byte{0x42}, 32)
	gotProof, err := relayComputePairProof(
		"00112233445566778899aabbccddeeff",
		cb,
		"1111111111111111111111111111111111111111111111111111111111111111",
		"2222222222222222222222222222222222222222222222222222222222222222",
	)
	if err != nil {
		t.Fatalf("relayComputePairProof: %v", err)
	}
	const wantProof = "e4b2edea138855dbfcc2749c46cac1049e377d64bca1cfc96b7ecfca9b9d61b1"
	if gotProof != wantProof {
		t.Fatalf("pair proof mismatch:\n got=%s\nwant=%s", gotProof, wantProof)
	}
}

func TestRelayBuildConnectURLRequiresWSS(t *testing.T) {
	if _, _, err := relayBuildConnectURL("ws://insecure.example.com/v1", "mux"); err == nil {
		t.Fatal("ws:// must be rejected on Android")
	}
	u, p, err := relayBuildConnectURL("wss://relay.example.com/v1", "pair")
	if err != nil || u != "wss://relay.example.com/v1/connect?purpose=pair" || p != "/v1/connect" {
		t.Fatalf("unexpected u=%q p=%q err=%v", u, p, err)
	}
}

func TestLocalAuthMiddlewareAndCookieStripping(t *testing.T) {
	tok := "0123456789abcdef0123456789abcdef"
	var seenCookie string
	var seenTokenHdr string
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate ReverseProxy.Rewrite cleanup
		r.Header.Del("Origin")
		r.Header.Del(localProxyTokenHeader)
		stripLocalTokenCookie(r.Header)
		seenCookie = r.Header.Get("Cookie")
		seenTokenHdr = r.Header.Get(localProxyTokenHeader)
		w.WriteHeader(http.StatusOK)
	})

	mw := newLocalAuthMiddleware(18999, tok, upstream)

	// 1. Evil cross-site Origin MUST be blocked with 403 even with valid token
	reqEvil := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18999/api/agy/new", nil)
	reqEvil.Header.Set("Origin", "https://evil.com")
	reqEvil.Header.Set(localProxyTokenHeader, tok)
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, reqEvil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("evil origin must return 403, got %d", rec.Code)
	}

	// 2. Missing token (local rogue app scanning 127.0.0.1) MUST return 401
	reqNoTok := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18999/api/sessions", nil)
	rec2 := httptest.NewRecorder()
	mw.ServeHTTP(rec2, reqNoTok)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("missing token must return 401, got %d", rec2.Code)
	}

	// 3. Valid X-TailTerm-Local-Token header (OkHttp API & DownloadTaskStore 206) -> 200 & header stripped
	reqAPI := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18999/api/agy/file", nil)
	reqAPI.Header.Set(localProxyTokenHeader, tok)
	reqAPI.Header.Set("Cookie", "wt_mirror_token=abc123; "+localProxyCookieName+"="+tok+"; foo=bar")
	rec3 := httptest.NewRecorder()
	mw.ServeHTTP(rec3, reqAPI)
	if rec3.Code != http.StatusOK {
		t.Fatalf("valid token header must return 200, got %d", rec3.Code)
	}
	if seenTokenHdr != "" {
		t.Fatalf("local token header leaked to upstream: %q", seenTokenHdr)
	}
	if strings.Contains(seenCookie, localProxyCookieName) || !strings.Contains(seenCookie, "wt_mirror_token=abc123") || !strings.Contains(seenCookie, "foo=bar") {
		t.Fatalf("cookie stripping broke upstream cookies: %q", seenCookie)
	}

	// 4. WebView GET /?embed=1&pid=42&local_token=<tok> -> 302 with HttpOnly SameSite=Strict Cookie & query stripped
	reqWV := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18999/?embed=1&pid=42&local_token="+tok, nil)
	rec4 := httptest.NewRecorder()
	mw.ServeHTTP(rec4, reqWV)
	if rec4.Code != http.StatusFound {
		t.Fatalf("expected 302 redirect for WebView bootstrap, got %d", rec4.Code)
	}
	loc := rec4.Header().Get("Location")
	if strings.Contains(loc, "local_token") || !strings.Contains(loc, "pid=42") {
		t.Fatalf("unexpected redirect location: %q", loc)
	}
	setCookie := rec4.Header().Get("Set-Cookie")
	if !strings.Contains(setCookie, localProxyCookieName+"="+tok) || !strings.Contains(setCookie, "HttpOnly") || !strings.Contains(setCookie, "SameSite=Strict") {
		t.Fatalf("missing HttpOnly SameSite=Strict cookie: %q", setCookie)
	}

	// 5. Follow-up XHR/WS from WebView with same-origin + Cookie -> 200
	reqWV2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18999/api/sessions", nil)
	reqWV2.Header.Set("Origin", "http://127.0.0.1:18999")
	reqWV2.Header.Set("Cookie", localProxyCookieName+"="+tok)
	rec5 := httptest.NewRecorder()
	mw.ServeHTTP(rec5, reqWV2)
	if rec5.Code != http.StatusOK {
		t.Fatalf("WebView cookie request should succeed, got %d", rec5.Code)
	}

	// 6. P1-3 regression: 2nd WebView open/reload WITH existing valid Cookie AND ?local_token= MUST still 302-strip local_token!
	reqWV3 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18999/?embed=1&pid=99&local_token="+tok, nil)
	reqWV3.Header.Set("Cookie", localProxyCookieName+"="+tok)
	rec6 := httptest.NewRecorder()
	mw.ServeHTTP(rec6, reqWV3)
	if rec6.Code != http.StatusFound || strings.Contains(rec6.Header().Get("Location"), "local_token") {
		t.Fatalf("2nd WebView load with cookie must still 302-strip local_token: code=%d loc=%q", rec6.Code, rec6.Header().Get("Location"))
	}
}

func TestLocalAuthMiddlewareStaticAssetCachePolicy(t *testing.T) {
	tok := "0123456789abcdef0123456789abcdef"
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/assets/xterm/xterm.js":
			w.Header().Set("Cache-Control", "public, max-age=86400")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("// xterm"))
		case "/assets/xterm/xterm.css":
			// Simulate proxy error (502) on an otherwise cacheable static asset path.
			http.Error(w, "relay proxy error", http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusOK)
		}
	})
	mw := newLocalAuthMiddleware(18999, tok, upstream)

	// 1. Whitelisted xterm asset returning 200 preserves upstream Cache-Control without no-store.
	reqOK := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18999/assets/xterm/xterm.js", nil)
	reqOK.Header.Set("Cookie", localProxyCookieName+"="+tok)
	recOK := httptest.NewRecorder()
	mw.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 for xterm.js, got %d", recOK.Code)
	}
	if cc := recOK.Header().Get("Cache-Control"); cc != "public, max-age=86400" {
		t.Fatalf("expected upstream Cache-Control preserved, got %q", cc)
	}

	// 2. Whitelisted xterm asset returning 502 MUST force Cache-Control: no-store.
	reqErr := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18999/assets/xterm/xterm.css", nil)
	reqErr.Header.Set("Cookie", localProxyCookieName+"="+tok)
	recErr := httptest.NewRecorder()
	mw.ServeHTTP(recErr, reqErr)
	if recErr.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 for failing asset, got %d", recErr.Code)
	}
	if cc := recErr.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected no-store on 502 static asset error, got %q", cc)
	}

	// 3. Path traversal under /assets/xterm/.. MUST force Cache-Control: no-store.
	reqTrav := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18999/assets/xterm/../../api/sessions", nil)
	reqTrav.Header.Set("Cookie", localProxyCookieName+"="+tok)
	recTrav := httptest.NewRecorder()
	mw.ServeHTTP(recTrav, reqTrav)
	if cc := recTrav.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected no-store on traversal path, got %q", cc)
	}

	// 4. Unauthorized request to whitelisted asset MUST return 401 with no-store.
	reqUnauth := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18999/assets/xterm/xterm.js", nil)
	recUnauth := httptest.NewRecorder()
	mw.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized || recUnauth.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected 401 + no-store for unauth asset, got code=%d cc=%q", recUnauth.Code, recUnauth.Header().Get("Cache-Control"))
	}
}
