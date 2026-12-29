package main

import (
	"bytes"
	"compress/gzip"
	"crypto/subtle"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebChatRouteRoutingAndCompat(t *testing.T) {
	mux := http.NewServeMux()
	registerWebPageRoutes(mux, func(w http.ResponseWriter, r *http.Request) bool { return true })
	handler := withSecurityHeaders(mux)

	cases := []struct {
		name        string
		url         string
		wantCode    int
		wantContain string
		wantAbsent  string
	}{
		{
			name:        "root defaults to chat mode",
			url:         "http://127.0.0.1:7681/",
			wantCode:    http.StatusOK,
			wantContain: "/assets/web/app.js",
			wantAbsent:  "/assets/xterm/xterm.js",
		},
		{
			name:        "embed=1 preserves legacy terminal page for Android TerminalActivity",
			url:         "http://127.0.0.1:7681/?embed=1&pid=1234",
			wantCode:    http.StatusOK,
			wantContain: "window.wtMirrorSendInput",
			wantAbsent:  "/assets/web/app.js",
		},
		{
			name:        "mode=terminal opens terminal page",
			url:         "http://127.0.0.1:7681/?mode=terminal&pid=1234",
			wantCode:    http.StatusOK,
			wantContain: "/assets/xterm/xterm.js",
			wantAbsent:  "/assets/web/app.js",
		},
		{
			name:        "/terminal opens terminal page",
			url:         "http://127.0.0.1:7681/terminal?pid=1234",
			wantCode:    http.StatusOK,
			wantContain: "btnChatMode",
			wantAbsent:  "/assets/web/app.js",
		},
		{
			name:        "/chat alias opens chat mode",
			url:         "http://127.0.0.1:7681/chat?conv=abc",
			wantCode:    http.StatusOK,
			wantContain: "/assets/web/styles.css",
		},
		{
			name:     "unknown path returns 404",
			url:      "http://127.0.0.1:7681/not-a-route",
			wantCode: http.StatusNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, tc.url, nil)
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("GET %s: got status %d, want %d", tc.url, rec.Code, tc.wantCode)
			}
			body := rec.Body.String()
			if tc.wantContain != "" && !strings.Contains(body, tc.wantContain) {
				t.Fatalf("GET %s: response body missing %q", tc.url, tc.wantContain)
			}
			if tc.wantAbsent != "" && strings.Contains(body, tc.wantAbsent) {
				t.Fatalf("GET %s: response body unexpectedly contained %q", tc.url, tc.wantAbsent)
			}
			if tc.wantCode == http.StatusOK {
				csp := rec.Header().Get("Content-Security-Policy")
				if strings.Contains(tc.wantContain, "/assets/web/") {
					if csp != webChatCSP {
						t.Fatalf("GET %s: chat CSP=%q, want %q", tc.url, csp, webChatCSP)
					}
				} else {
					if csp != terminalPageCSP {
						t.Fatalf("GET %s: terminal CSP=%q, want %q", tc.url, csp, terminalPageCSP)
					}
				}
			}
		})
	}
}

func TestWebChatAssetsAllowlistContentTypeAndAuth(t *testing.T) {
	const secretToken = "test-web-token-0123456789abcdef0123456789"
	mux := http.NewServeMux()
	checkAuth := func(w http.ResponseWriter, r *http.Request) bool {
		if !isSafeFetchMetadata(r) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return false
		}
		if c, err := r.Cookie("wt_mirror_token"); err == nil && subtle.ConstantTimeCompare([]byte(c.Value), []byte(secretToken)) == 1 {
			return true
		}
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return false
	}
	registerWebPageRoutes(mux, checkAuth)
	handler := withSecurityHeaders(mux)

	// 1. Unauthenticated asset probe must be rejected (401).
	recUnauth := httptest.NewRecorder()
	reqUnauth := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7681/assets/web/app.js", nil)
	handler.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated asset request: got %d, want 401", recUnauth.Code)
	}

	// 2. Allowlisted JS & CSS return exact Content-Type with nosniff header.
	authedReq := func(method, path string) *http.Request {
		r := httptest.NewRequest(method, "http://127.0.0.1:7681"+path, nil)
		r.AddCookie(&http.Cookie{Name: "wt_mirror_token", Value: secretToken})
		return r
	}
	for name, wantCT := range webChatAssetTypes {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authedReq(http.MethodGet, "/assets/web/"+name))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /assets/web/%s: got %d, want 200", name, rec.Code)
		}
		if gotCT := rec.Header().Get("Content-Type"); gotCT != wantCT {
			t.Fatalf("GET /assets/web/%s: Content-Type=%q, want %q", name, gotCT, wantCT)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("GET /assets/web/%s: missing X-Content-Type-Options=nosniff", name)
		}
		if rec.Body.Len() == 0 {
			t.Fatalf("GET /assets/web/%s: empty body", name)
		}
	}

	// 3. Directory listing, index.html direct access, unknown file, and subpaths must all 404.
	for _, bad := range []string{
		"/assets/web/",
		"/assets/web/index.html",
		"/assets/web/nonexistent.js",
		"/assets/web/sub/app.js",
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authedReq(http.MethodGet, bad))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: got %d, want 404", bad, rec.Code)
		}
	}
	// Direct traversal test against serveWebChatAsset (bypasses ServeMux CleanPath 307) must return 404.
	recTrav := httptest.NewRecorder()
	serveWebChatAsset(recTrav, authedReq(http.MethodGet, "/assets/web/../xterm/xterm.js"))
	if recTrav.Code != http.StatusNotFound {
		t.Fatalf("direct traversal to serveWebChatAsset: got %d, want 404", recTrav.Code)
	}

	// 4. Non-GET/HEAD method rejected with 405.
	recPost := httptest.NewRecorder()
	handler.ServeHTTP(recPost, authedReq(http.MethodPost, "/assets/web/app.js"))
	if recPost.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /assets/web/app.js: got %d, want 405", recPost.Code)
	}
}

func TestTokenStrippedRedirectSafeAndPreservesQuery(t *testing.T) {
	cases := []struct {
		method string
		url    string
		want   string
		wantOK bool
	}{
		{http.MethodGet, "http://127.0.0.1:7681/?token=abc", "/", true},
		{http.MethodGet, "http://127.0.0.1:7681/?token=abc&embed=1&pid=99", "/?embed=1&pid=99", true},
		{http.MethodGet, "http://127.0.0.1:7681/chat?token=abc&conv=1234", "/chat?conv=1234", true},
		{http.MethodGet, "http://127.0.0.1:7681/terminal?token=abc&pid=42", "/terminal?pid=42", true},
		{http.MethodPost, "http://127.0.0.1:7681/?token=abc", "", false},
		{http.MethodGet, "http://127.0.0.1:7681/api/sessions?token=abc", "", false},
		{http.MethodGet, "http://127.0.0.1:7681//evil.com?token=abc", "", false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.url, nil)
		got, ok := buildTokenStrippedRedirectTarget(req)
		if ok != tc.wantOK || got != tc.want {
			t.Fatalf("%s %s -> (%q, %v), want (%q, %v)", tc.method, tc.url, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestCrossSiteTokenCookieLaxAndNoStoreRedirect(t *testing.T) {
	const secretToken = "test-cross-site-token-0123456789abcdef0123456789"
	mux := http.NewServeMux()
	checkAuth := newWebCheckAuth(secretToken, false, false, nil, nil)
	registerWebPageRoutes(mux, checkAuth)
	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	handler := withSecurityHeaders(mux)

	// 1. Cross-site top-level GET with ?token= must 302 with Cache-Control: no-store and SameSite=Lax cookie.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7681/?token="+secretToken+"&pid=42", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("cross-site ?token= nav: got %d, want 302", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/?pid=42" {
		t.Fatalf("unexpected redirect location: %q", loc)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on token redirect, got %q", cc)
	}
	cookies := rec.Result().Cookies()
	var tokCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == "wt_mirror_token" {
			tokCookie = c
			break
		}
	}
	if tokCookie == nil {
		t.Fatal("expected wt_mirror_token Set-Cookie header")
	}
	if !tokCookie.HttpOnly {
		t.Fatal("wt_mirror_token must be HttpOnly")
	}
	if tokCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("expected SameSite=Lax on wt_mirror_token, got %v", tokCookie.SameSite)
	}

	// 2. Following the 302 redirect carrying the cookie succeeds (200 OK).
	req2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7681/?pid=42", nil)
	req2.RemoteAddr = "127.0.0.1:54321"
	req2.Header.Set("Sec-Fetch-Site", "cross-site")
	req2.Header.Set("Sec-Fetch-Dest", "document")
	req2.AddCookie(tokCookie)
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("redirect follow-up with Lax cookie: got %d, want 200", rec2.Code)
	}

	// 3. Cross-site API POST/GET even with the cookie must remain blocked (403).
	reqCrossAPI := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7681/api/ping", nil)
	reqCrossAPI.RemoteAddr = "127.0.0.1:54321"
	reqCrossAPI.Header.Set("Sec-Fetch-Site", "cross-site")
	reqCrossAPI.Header.Set("Origin", "https://evil.example.com")
	reqCrossAPI.AddCookie(tokCookie)
	recCrossAPI := httptest.NewRecorder()
	handler.ServeHTTP(recCrossAPI, reqCrossAPI)
	if recCrossAPI.Code != http.StatusForbidden {
		t.Fatalf("cross-site API POST with cookie must be 403, got %d", recCrossAPI.Code)
	}
}

func TestXtermAssetsAuthMethodAndGzipNegotiation(t *testing.T) {
	const secretToken = "test-xterm-token-0123456789abcdef0123456789"
	mux := http.NewServeMux()
	checkAuth := newWebCheckAuth(secretToken, false, false, nil, nil)
	registerXtermAssetRoutes(mux, checkAuth)
	handler := withSecurityHeaders(mux)

	routes := []string{
		"/assets/xterm/xterm.js",
		"/assets/xterm/addon-fit.js",
		"/assets/xterm/addon-webgl.js",
		"/assets/xterm/xterm.css",
	}

	for _, route := range routes {
		// 1. Unauthenticated must return 401.
		reqNoAuth := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7681"+route, nil)
		reqNoAuth.RemoteAddr = "127.0.0.1:54321"
		recNoAuth := httptest.NewRecorder()
		handler.ServeHTTP(recNoAuth, reqNoAuth)
		if recNoAuth.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s: got %d, want 401", route, recNoAuth.Code)
		}

		// 2. Authenticated POST must return 405.
		reqPost := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7681"+route, nil)
		reqPost.RemoteAddr = "127.0.0.1:54321"
		reqPost.AddCookie(&http.Cookie{Name: "wt_mirror_token", Value: secretToken})
		recPost := httptest.NewRecorder()
		handler.ServeHTTP(recPost, reqPost)
		if recPost.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST %s: got %d, want 405", route, recPost.Code)
		}

		// 3. Authenticated GET with Accept-Encoding: gzip returns gzipped bytes + Vary.
		reqGz := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7681"+route, nil)
		reqGz.RemoteAddr = "127.0.0.1:54321"
		reqGz.Header.Set("Accept-Encoding", "gzip, deflate")
		reqGz.AddCookie(&http.Cookie{Name: "wt_mirror_token", Value: secretToken})
		recGz := httptest.NewRecorder()
		handler.ServeHTTP(recGz, reqGz)
		if recGz.Code != http.StatusOK {
			t.Fatalf("GET(gzip) %s: got %d, want 200", route, recGz.Code)
		}
		if recGz.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("GET(gzip) %s: expected Content-Encoding=gzip, got %q", route, recGz.Header().Get("Content-Encoding"))
		}
		if !strings.Contains(recGz.Header().Get("Vary"), "Accept-Encoding") {
			t.Fatalf("GET(gzip) %s: missing Vary: Accept-Encoding", route)
		}
		zr, err := gzip.NewReader(bytes.NewReader(recGz.Body.Bytes()))
		if err != nil {
			t.Fatalf("GET(gzip) %s: invalid gzip payload: %v", route, err)
		}
		decoded, err := io.ReadAll(zr)
		_ = zr.Close()
		if err != nil || len(decoded) == 0 {
			t.Fatalf("GET(gzip) %s: gunzip failed: len=%d err=%v", route, len(decoded), err)
		}

		// 4. Authenticated GET without gzip (or gzip;q=0) returns uncompressed body matching gunzip output.
		reqPlain := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7681"+route, nil)
		reqPlain.RemoteAddr = "127.0.0.1:54321"
		reqPlain.Header.Set("Accept-Encoding", "gzip;q=0, identity")
		reqPlain.AddCookie(&http.Cookie{Name: "wt_mirror_token", Value: secretToken})
		recPlain := httptest.NewRecorder()
		handler.ServeHTTP(recPlain, reqPlain)
		if recPlain.Code != http.StatusOK {
			t.Fatalf("GET(plain) %s: got %d, want 200", route, recPlain.Code)
		}
		if ce := recPlain.Header().Get("Content-Encoding"); ce != "" {
			t.Fatalf("GET(plain) %s: expected empty Content-Encoding, got %q", route, ce)
		}
		if !strings.Contains(recPlain.Header().Get("Vary"), "Accept-Encoding") {
			t.Fatalf("GET(plain) %s: missing Vary: Accept-Encoding", route)
		}
		if !bytes.Equal(recPlain.Body.Bytes(), decoded) {
			t.Fatalf("GET(plain) %s: uncompressed body (%dB) != gunzipped body (%dB)", route, recPlain.Body.Len(), len(decoded))
		}
	}
}

func TestWebChatAssetsETag304AndGzip(t *testing.T) {
	mux := http.NewServeMux()
	registerWebPageRoutes(mux, func(w http.ResponseWriter, r *http.Request) bool { return true })
	handler := withSecurityHeaders(mux)

	// 1. Plain GET returns ETag, Vary: Accept-Encoding, and raw bytes.
	reqPlain := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7681/assets/web/app.js", nil)
	recPlain := httptest.NewRecorder()
	handler.ServeHTTP(recPlain, reqPlain)
	if recPlain.Code != http.StatusOK {
		t.Fatalf("GET app.js plain: got %d, want 200", recPlain.Code)
	}
	etag := recPlain.Header().Get("ETag")
	if etag == "" {
		t.Fatal("expected non-empty ETag on /assets/web/app.js")
	}
	if !strings.Contains(recPlain.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("expected Vary: Accept-Encoding, got %q", recPlain.Header().Get("Vary"))
	}
	if ce := recPlain.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("plain request should not set Content-Encoding, got %q", ce)
	}

	// 2. Conditional GET with matching If-None-Match returns 304 Not Modified and empty body.
	req304 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7681/assets/web/app.js", nil)
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	handler.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("conditional GET with matching ETag: got %d, want 304", rec304.Code)
	}
	if rec304.Body.Len() != 0 {
		t.Fatalf("304 response must have empty body, got %d bytes", rec304.Body.Len())
	}
	if rec304.Header().Get("ETag") != etag {
		t.Fatalf("304 response must preserve ETag=%q, got %q", etag, rec304.Header().Get("ETag"))
	}

	// 3. GET with Accept-Encoding: gzip returns valid gzip stream decompressing to exact raw bytes.
	reqGz := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7681/assets/web/app.js", nil)
	reqGz.Header.Set("Accept-Encoding", "br, gzip")
	recGz := httptest.NewRecorder()
	handler.ServeHTTP(recGz, reqGz)
	if recGz.Code != http.StatusOK {
		t.Fatalf("GET app.js gzip: got %d, want 200", recGz.Code)
	}
	if recGz.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected Content-Encoding=gzip, got %q", recGz.Header().Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(bytes.NewReader(recGz.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip.NewReader failed: %v", err)
	}
	gunzipped, err := io.ReadAll(zr)
	_ = zr.Close()
	if err != nil {
		t.Fatalf("gunzip read failed: %v", err)
	}
	if !bytes.Equal(gunzipped, recPlain.Body.Bytes()) {
		t.Fatalf("gunzipped body (%dB) != plain body (%dB)", len(gunzipped), recPlain.Body.Len())
	}
}
