package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseSearchTokens(t *testing.T) {
	if _, ok := parseSearchTokens("   "); ok {
		t.Fatal("empty query should be rejected")
	}
	if _, ok := parseSearchTokens("a"); ok {
		t.Fatal("single ASCII char should be rejected")
	}
	toks, ok := parseSearchTokens("锁")
	if !ok || len(toks) != 1 || toks[0] != "锁" {
		t.Fatalf("single CJK char should be accepted, got %v %v", toks, ok)
	}
	toks, ok = parseSearchTokens("  FLAG_SECURE  dismiss flag_secure a b c d  ")
	if !ok || len(toks) != 5 {
		t.Fatalf("expected 5 deduplicated tokens capped at max 5, got %v", toks)
	}
	if toks[0] != "flag_secure" || toks[1] != "dismiss" {
		t.Fatalf("unexpected token normalization: %v", toks)
	}
}

func TestFileMayContainAllTokensPreFilter(t *testing.T) {
	dir := t.TempDir()
	// 1. ASCII case-insensitive + JSON backslash path + \uXXXX non-ASCII escape + cross-chunk boundary
	pad := strings.Repeat("x", agySearchChunkBytes-5)
	// Place a multi-byte UTF-8 Chinese phrase right across the 64KB chunk boundary
	content := pad + "会话定位搜索" + ` {"path":"C:\\work\\demo-app","tag":"\u003cFLAG_SECURE\u003e","cn":"\u4e2d\u6587"}`
	p := filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(p, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	cases := []struct {
		query string
		want  bool
	}{
		{"会话定位搜索", true},
		{`c:\work\demo-app`, true},
		{"<flag_secure>", true},
		{"中文", true},
		{"会话定位搜索 flag_secure", true},
		{"会话定位搜索 nonexistent_xyz", false},
	}
	for _, tc := range cases {
		toks, ok := parseSearchTokens(tc.query)
		if !ok {
			t.Fatalf("query %q rejected unexpectedly", tc.query)
		}
		vars, maxLen := buildTokenByteVariants(toks)
		got := fileMayContainAllTokens(ctx, p, vars, maxLen, agySearchMaxFileBytes)
		if got != tc.want {
			t.Errorf("query=%q got=%v want=%v", tc.query, got, tc.want)
		}
	}

	// Cancelled context must bail immediately
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	toks, _ := parseSearchTokens("会话定位搜索")
	vars, maxLen := buildTokenByteVariants(toks)
	if fileMayContainAllTokens(cctx, p, vars, maxLen, agySearchMaxFileBytes) {
		t.Fatal("cancelled context should return false")
	}
}

func TestMatchTranscriptItemsPriorityAndSingleItemAND(t *testing.T) {
	items := []AgyChatItem{
		{Seq: 1, Role: "user", Content: "first half only alpha"},
		{Seq: 2, Role: "assistant", Content: "second half only beta"},
		{Seq: 3, Role: "assistant", Thinking: "alpha beta in thinking"},
		{Seq: 4, Role: "tool", Tools: []AgyChatTool{{Name: "run_command", Summary: "alpha", OutputPreview: "beta output"}}},
		{Seq: 5, Role: "assistant", Content: "older alpha beta content"},
		{Seq: 6, Role: "assistant", Content: "newer alpha beta content"},
		{Seq: 7, Role: "tool", Tools: []AgyChatTool{{Name: "grep", ArgsPreview: "alpha beta"}}},
	}
	toks, _ := parseSearchTokens("alpha beta")
	m, ok := matchTranscriptItems(items, toks)
	if !ok {
		t.Fatal("expected match")
	}
	// Items 1 & 2 should NOT match (each has only 1 token); items 3,4,5,6,7 match = 5 items.
	if m.count != 5 {
		t.Fatalf("expected match_count=5, got %d", m.count)
	}
	// Content (tier 3) beats newer tool (seq 7, tier 2), and newest content is seq 6 over seq 5.
	if m.seq != 6 || m.field != "content" || m.role != "assistant" {
		t.Fatalf("expected best seq=6 content assistant, got seq=%d field=%s role=%s", m.seq, m.field, m.role)
	}

	// Base64 image & long encoded blobs must NOT produce false-positive matches.
	b64Items := []AgyChatItem{
		{Seq: 10, Role: "user", Content: "look: data:image/png;base64,AAAAalphaBBBBbetaCCCCddddEEEEffffGGGG"},
		{Seq: 11, Role: "assistant", Content: strings.Repeat("Z", 60) + "alphabeta" + strings.Repeat("Y", 60)},
	}
	if _, hit := matchTranscriptItems(b64Items, toks); hit {
		t.Fatal("base64 blobs must be stripped before matching to avoid false positives")
	}
}

func TestRedactSearchSnippet(t *testing.T) {
	raw := strings.Join([]string{
		"Authorization: Bearer eyJhbGciOi.secret123",
		`{"Authorization": "Token custom_auth_val", "password": "json_pwd_val", "X-Hook-Token": "json_hook_val", "Cookie": "json_sid=999"}`,
		"Basic dXNlcjpwYXNz==",
		"X-Hook-Token: hook_secret_999",
		"Cookie: sid=abc123",
		"passport=ift1.payload.sig_secret",
		"google=AIzaSyDummyKeyValue1234567890abcd",
		"openai=sk-1234567890abcdef",
		"gh=github_pat_11ABCDEF1234567890",
		"url=http://localhost:8080/cb?code=auth_code_xyz&state=st_123",
		"img=data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk",
		"key=-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA\n-----END RSA PRIVATE KEY-----",
	}, " | ")
	out := redactSearchSnippet(raw)
	for _, leaked := range []string{
		"eyJhbGciOi.secret123",
		"custom_auth_val",
		"json_pwd_val",
		"json_hook_val",
		"json_sid=999",
		"dXNlcjpwYXNz==",
		"hook_secret_999",
		"sid=abc123",
		"payload.sig_secret",
		"AIzaSyDummyKeyValue1234567890abcd",
		"sk-1234567890abcdef",
		"github_pat_11ABCDEF1234567890",
		"auth_code_xyz",
		"st_123",
		"iVBORw0KGgo",
		"MIIEpAIBAAKCAQEA",
	} {
		if strings.Contains(out, leaked) {
			t.Errorf("redacted snippet leaked %q: %s", leaked, out)
		}
	}
	if !strings.Contains(out, "[图片]") || !strings.Contains(out, "[PRIVATE KEY REDACTED]") {
		t.Errorf("expected placeholders in redacted snippet: %s", out)
	}
}

func TestSliceChatItemsWithIncludeSeq(t *testing.T) {
	all := make([]AgyChatItem, 400)
	for i := range all {
		all[i] = AgyChatItem{Seq: i + 1, Role: "assistant", Content: "msg"}
	}
	// 1. Target near tail: must NEVER shrink below limit=25
	got, hasMore := sliceChatItemsWithIncludeSeq(all, 0, 398, 25)
	if len(got) != 25 || got[0].Seq != 376 || got[len(got)-1].Seq != 400 || !hasMore {
		t.Fatalf("near tail should preserve limit=25, got len=%d first=%d last=%d hasMore=%v", len(got), got[0].Seq, got[len(got)-1].Seq, hasMore)
	}
	// 2. Target 100 items back: contiguous suffix from idx-8 (seq 292) to 400
	got, hasMore = sliceChatItemsWithIncludeSeq(all, 0, 300, 25)
	if len(got) != 109 || got[0].Seq != 292 || got[len(got)-1].Seq != 400 || !hasMore {
		t.Fatalf("mid history expected 292..400 (109), got len=%d first=%d last=%d hasMore=%v", len(got), got[0].Seq, got[len(got)-1].Seq, hasMore)
	}
	// 3. Target too far (>300 items back): falls back to tail limit=25 cleanly
	got, hasMore = sliceChatItemsWithIncludeSeq(all, 0, 20, 25)
	if len(got) != 25 || got[0].Seq != 376 || got[len(got)-1].Seq != 400 || !hasMore {
		t.Fatalf("far history should fallback to tail 25, got len=%d first=%d", len(got), got[0].Seq)
	}
	// 4. before_seq > 0 takes precedence over include_seq
	got, hasMore = sliceChatItemsWithIncludeSeq(all, 50, 300, 25)
	if len(got) != 25 || got[0].Seq != 25 || got[len(got)-1].Seq != 49 || !hasMore {
		t.Fatalf("before_seq must take precedence, got len=%d first=%d last=%d", len(got), got[0].Seq, got[len(got)-1].Seq)
	}
}

func TestSearchHTTPAuthMethodAndNoTouchMobile(t *testing.T) {
	mgr := newAgyManager()
	mux := http.NewServeMux()
	registerAgySearchRoute(mux, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("X-Test-Auth") != "ok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return false
		}
		return true
	}, mgr, func(uint32) string { return "" })

	// Unauthenticated -> 401
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/agy/search?q=hello", nil)
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	// POST -> 405
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/agy/search?q=hello", nil)
	req.Header.Set("X-Test-Auth", "ok")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rec.Code)
	}

	// Valid short query -> 200 JSON, Cache-Control: no-store, and HasActiveMobile stays false
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/agy/search?q=a", nil)
	req.Header.Set("X-Test-Auth", "ok")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", rec.Header().Get("Cache-Control"))
	}
	if mgr.authPrompts.HasActiveMobile() {
		t.Fatal("search endpoint must NOT call TouchMobileActivity()")
	}
	var out agySearchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if len(out.Hits) != 0 {
		t.Fatalf("expected 0 hits for 1-char ASCII query, got %d", len(out.Hits))
	}
}

func TestSearchDoesNotEvictTranscriptCacheLRU(t *testing.T) {
	mgr := newAgyManager()
	// Populate 24 active cache entries
	now := time.Now()
	for i := 0; i < 24; i++ {
		id := "active-conv-" + string(rune('a'+i))
		mgr.transcriptCache[id] = cachedTranscript{
			title:    id,
			accessed: now,
		}
	}
	// Run a read-only cache check for a missing conv -> cache length and entries must be untouched
	if _, ok := mgr.getCachedTranscriptReadOnly("nonexistent", providerAgy, "", nil); ok {
		t.Fatal("unexpected cache hit")
	}
	if len(mgr.transcriptCache) != 24 {
		t.Fatalf("expected 24 cache entries preserved, got %d", len(mgr.transcriptCache))
	}
}
