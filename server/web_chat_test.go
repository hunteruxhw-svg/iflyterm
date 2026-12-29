package main

import (
	"crypto/subtle"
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
