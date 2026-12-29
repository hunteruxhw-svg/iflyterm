package main

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBuildTitleSummaryPrompt(t *testing.T) {
	items := []AgyChatItem{
		{Role: "user", Content: "/clear"},
		{Role: "user", Content: "/api/agy/title 接口偶发超时怎么排查"},
		{Role: "user", Content: "[附图路径: /tmp/a.png]\n终端触屏滚动在打开 Agent 后一卡一卡的"},
		{Role: "assistant", Content: "已定位是 DomRenderer 掉帧问题：\n```go:server/web.go\nfor i := 0; i < 100; i++ {}\n```\n准备引入 [WebGL](https://example.com) 渲染器。"},
		{Role: "assistant", Content: "```ts title=\"unclosed\"\nconst leaked = 12345;\n// truncated stream without closing fence", Tools: []AgyChatTool{{Name: "edit_file", Summary: "更新 web.go 渲染器"}}},
		{Role: "user", Content: "再试一下"},
	}

	prompt := buildTitleSummaryPrompt(items, "旧标题参考")
	if prompt == "" {
		t.Fatalf("expected non-empty prompt")
	}
	if strings.Contains(prompt, "/clear") {
		t.Fatalf("slash command should be excluded from prompt")
	}
	if !strings.Contains(prompt, "/api/agy/title 接口偶发超时") {
		t.Fatalf("path-prefixed user question must NOT be filtered as slash command")
	}
	if strings.Contains(prompt, "[附图路径:") {
		t.Fatalf("attachment path markers should be stripped")
	}
	if strings.Contains(prompt, "for i := 0") || strings.Contains(prompt, "const leaked") || !strings.Contains(prompt, "[代码块]") {
		t.Fatalf("closed, info-string, and unclosed code fences should all be collapsed, got:\n%s", prompt)
	}
	if !strings.Contains(prompt, "更新 web.go 渲染器") {
		t.Fatalf("code-only assistant message should fall back to tool summary hint")
	}
	if strings.Contains(prompt, "https://example.com") || !strings.Contains(prompt, "WebGL") {
		t.Fatalf("markdown link URL should be stripped while preserving label")
	}
	if !strings.Contains(prompt, "<conversation>") || !strings.Contains(prompt, "</conversation>") {
		t.Fatalf("expected <conversation> delimiter around turns")
	}
	if !strings.Contains(prompt, "旧标题参考") {
		t.Fatalf("expected current title hint in prompt")
	}
	idxPath := strings.Index(prompt, "/api/agy/title")
	idxScroll := strings.Index(prompt, "终端触屏滚动")
	idxReply := strings.Index(prompt, "已定位是 DomRenderer")
	idxLast := strings.Index(prompt, "再试一下")
	if !(idxPath > 0 && idxScroll > idxPath && idxReply > idxScroll && idxLast > idxReply) {
		t.Fatalf("expected chronological turn order in prompt, got indices %d, %d, %d, %d", idxPath, idxScroll, idxReply, idxLast)
	}

	// Empty or slash-only transcript returns empty prompt.
	if p := buildTitleSummaryPrompt([]AgyChatItem{{Role: "user", Content: "/compact"}}, ""); p != "" {
		t.Fatalf("expected empty prompt for slash-only items, got %q", p)
	}
}

func TestCleanGeneratedTitle(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"<think>分析最近对话...</think>\n标题：「终端 WebGL 滚动优化」。", "终端 WebGL 滚动优化"},
		{"<thinking>reasoning</thinking>\nTitle: \"Fix Mobile Alt-Screen Scroll!\"\nExtra explanation line", "Fix Mobile Alt-Screen Scroll"},
		{"\x1b[32mWarning: no stdin data received\x1b[0m\n**修复自动标题摘要逻辑**", "修复自动标题摘要逻辑"},
		{"```text\n终端备用屏滚轮适配\n```", "终端备用屏滚轮适配"},
		{"标题：\n自动摘要标题优化", "自动摘要标题优化"},
		{"1. 优化备用屏滚轮支持：", "优化备用屏滚轮支持"},
		// Legitimate troubleshooting titles containing HTTP/error words must NOT be rejected.
		{"修复 401 Unauthorized 认证失败", "修复 401 Unauthorized 认证失败"},
		{"排查 502 Bad Gateway 与 Rate Limit", "排查 502 Bad Gateway 与 Rate Limit"},
		{"Fix ENOENT on Windows", "Fix ENOENT on Windows"},
		// Balanced interior wrappers must NOT be corrupted.
		{"**WebGL** 对比 **DOM** 渲染", "**WebGL** 对比 **DOM** 渲染"},
		{"「WebGL」与「Canvas」对比", "「WebGL」与「Canvas」对比"},
		{"[Android] 接入 [WebGL] 终端", "[Android] 接入 [WebGL] 终端"},
		// Raw CLI/API error lines must be rejected.
		{"API Error: 502 Bad Gateway", ""},
		{"HTTP 502 Bad Gateway", ""},
		{`{"error":"rate_limit_exceeded"}`, ""},
		{"<think>unclosed reasoning only", ""},
		{"。", ""},
	}
	for _, tc := range cases {
		if got := cleanGeneratedTitle(tc.raw); got != tc.want {
			t.Fatalf("cleanGeneratedTitle(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestResolveTitleAgentOrder(t *testing.T) {
	s := newTitleSummarizer()
	s.envFn = func(string) string { return "" }

	check := func(convProv string, want []string) {
		t.Helper()
		got := s.resolveAgentOrder(convProv)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("resolveAgentOrder(%q) = %v, want %v", convProv, got, want)
		}
	}
	check(providerAgy, []string{providerPi, providerClaude, providerCodex})
	check(providerPi, []string{providerPi, providerClaude, providerCodex})
	check(providerClaude, []string{providerClaude, providerPi, providerCodex})
	check(providerCodex, []string{providerCodex, providerPi, providerClaude})

	s.envFn = func(k string) string {
		if k == "IFLYTERM_TITLE_AGENT" {
			return "codex, pi, codex, unknown"
		}
		return ""
	}
	check(providerAgy, []string{providerCodex, providerPi})

	s.envFn = func(k string) string {
		if k == "IFLYTERM_TITLE_AGENT" {
			return "off"
		}
		return ""
	}
	check(providerAgy, nil)
}

func TestTitleSummarizerFallbackCooldownAndSingleFlight(t *testing.T) {
	now := time.Date(2026, 12, 29, 7, 0, 0, 0, time.UTC)
	items := []AgyChatItem{
		{Role: "user", Content: "优化移动端终端触屏滚动卡顿"},
		{Role: "assistant", Content: "已完成 WebGL 与亚像素平移改造"},
		{Role: "user", Content: "再试一下"},
	}

	// 1. Primary fails with runtime error -> cooled down; secondary succeeds -> returned.
	var tried []string
	s := newTitleSummarizer()
	s.nowFn = func() time.Time { return now }
	s.envFn = func(string) string { return "" }
	s.runner = func(_ context.Context, agent, _ string) (string, error) {
		tried = append(tried, agent)
		if agent == providerPi {
			return "", errors.New("proxy timeout")
		}
		if agent == providerClaude {
			return "「移动端终端触屏滚动优化」", nil
		}
		return "", exec.ErrNotFound
	}

	title, src := s.Summarize(context.Background(), "00000000-0000-4000-8000-000000000001", items, "")
	if title != "移动端终端触屏滚动优化" || src != "agent:claude" {
		t.Fatalf("got (%q, %q), want (移动端终端触屏滚动优化, agent:claude)", title, src)
	}
	if len(tried) != 2 || tried[0] != providerPi || tried[1] != providerClaude {
		t.Fatalf("unexpected try order: %v", tried)
	}

	// Second call within cooldown skips pi and hits claude directly.
	tried = nil
	title, src = s.Summarize(context.Background(), "00000000-0000-4000-8000-000000000002", items, "")
	if title != "移动端终端触屏滚动优化" || src != "agent:claude" || len(tried) != 1 || tried[0] != providerClaude {
		t.Fatalf("expected pi skipped during cooldown, got title=%q src=%q tried=%v", title, src, tried)
	}

	// After cooldown expires, pi is eligible again.
	now = now.Add(titleSummaryFailCooldown + time.Second)
	tried = nil
	s.runner = func(_ context.Context, agent, _ string) (string, error) {
		tried = append(tried, agent)
		return "触屏滚动与备用屏适配", nil
	}
	title, src = s.Summarize(context.Background(), "00000000-0000-4000-8000-000000000003", items, "")
	if title != "触屏滚动与备用屏适配" || src != "agent:pi" || len(tried) != 1 || tried[0] != providerPi {
		t.Fatalf("expected pi recovered after cooldown, got title=%q src=%q tried=%v", title, src, tried)
	}

	// 2. IFLYTERM_TITLE_AGENT=off skips CLI and uses improved heuristic fallback (skipping "再试一下").
	s.envFn = func(k string) string {
		if k == "IFLYTERM_TITLE_AGENT" {
			return "off"
		}
		return ""
	}
	title, src = s.Summarize(context.Background(), "00000000-0000-4000-8000-000000000004", items, "")
	if title != "优化移动端终端触屏滚动卡顿" || src != "fallback" {
		t.Fatalf("expected heuristic fallback skipping trivial follow-up, got (%q, %q)", title, src)
	}

	// 3. Single-flight deduplication AND caller-A cancellation isolation:
	// Caller A cancels mid-flight; caller B sharing the in-flight execution must still receive the Agent result
	// and the healthy agent must NOT be cooled down.
	s.envFn = func(string) string { return "pi" }
	var calls int32
	started := make(chan struct{})
	release := make(chan struct{})
	s.runner = func(ctx context.Context, _ string, _ string) (string, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			close(started)
		}
		select {
		case <-release:
			return "并发单飞标题摘要", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	ctxA, cancelA := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var titleA, srcA, titleB, srcB string

	wg.Add(1)
	go func() {
		defer wg.Done()
		titleA, srcA = s.Summarize(ctxA, "pi:same-session", items, "")
	}()
	<-started

	wg.Add(1)
	go func() {
		defer wg.Done()
		titleB, srcB = s.Summarize(context.Background(), "pi:same-session", items, "")
	}()
	// Give caller B a brief moment to join s.inFlight, then cancel caller A and release runner.
	time.Sleep(15 * time.Millisecond)
	cancelA()
	close(release)
	wg.Wait()

	if gotCalls := atomic.LoadInt32(&calls); gotCalls != 1 {
		t.Fatalf("expected single-flight to invoke runner once, got %d", gotCalls)
	}
	if srcA != "canceled" || titleA != "" {
		t.Fatalf("canceled caller A got (%q, %q), want (\"\", \"canceled\")", titleA, srcA)
	}
	if titleB != "并发单飞标题摘要" || srcB != "agent:pi" {
		t.Fatalf("waiter B should still receive agent title, got (%q, %q)", titleB, srcB)
	}
	if s.isCoolingDown(providerPi) {
		t.Fatalf("caller cancellation must NOT cool down healthy agent")
	}
}
