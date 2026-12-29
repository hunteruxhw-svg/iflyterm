package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLookupClaudePIDSessionAndPIDReuseGuard(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("CLAUDE_SESSIONS_DIR", tmp)

	now := time.Now().Truncate(time.Second)
	sessJSON := `{"pid":41234,"sessionId":"8e69bda0-93a0-46ff-8e75-187cdff36059","cwd":"D:\\workspace\\demo","startedAt":` +
		jsonInt64(now.UnixMilli()) + `,"name":"Demo Task","status":"idle"}`
	if err := os.WriteFile(filepath.Join(tmp, "41234.json"), []byte(sessJSON), 0644); err != nil {
		t.Fatal(err)
	}

	convID, cwd, ok := lookupClaudePIDSession(41234, now.Add(-2*time.Second))
	if !ok || convID != "claude:8e69bda0-93a0-46ff-8e75-187cdff36059" || cwd != `D:\workspace\demo` {
		t.Fatalf("expected valid Claude PID session match, got ok=%v conv=%q cwd=%q", ok, convID, cwd)
	}

	// PID reuse guard: if agentStart differs by >2m from startedAt, must reject.
	if _, _, okReuse := lookupClaudePIDSession(41234, now.Add(10*time.Minute)); okReuse {
		t.Fatal("expected stale PID session file to be rejected when agentStart differs by >2m")
	}

	// Missing PID file returns false cleanly.
	if _, _, okMiss := lookupClaudePIDSession(99999, now); okMiss {
		t.Fatal("expected missing PID session file to return false")
	}
}

func jsonInt64(v int64) string {
	// Small helper avoiding extra imports in test.
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func TestIsClaudeHookInstalled(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("HOME", tmp)

	if isClaudeHookInstalled() {
		t.Fatal("expected false when ~/.claude/settings.json does not exist")
	}

	claudeDir := filepath.Join(tmp, ".claude")
	if err := os.MkdirAll(claudeDir, 0755); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(claudeDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"peon.ps1"}]}]}}`), 0644); err != nil {
		t.Fatal(err)
	}
	if isClaudeHookInstalled() {
		t.Fatal("expected false when only third-party hooks exist")
	}

	if err := os.WriteFile(settingsPath, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"iflyterm hook notify --cli claude --event Stop"}]}]}}`), 0644); err != nil {
		t.Fatal(err)
	}
	if !isClaudeHookInstalled() {
		t.Fatal("expected true when iflyterm hook notify is configured")
	}
}

func TestIsResumeWithoutIDCmdLine(t *testing.T) {
	yes := []struct {
		prov string
		cmd  string
	}{
		{providerClaude, `"C:\bin\claude.exe" --dangerously-skip-permissions --resume`},
		{providerClaude, `claude -r`},
		{providerClaude, `claude --continue`},
		{providerPi, `"C:\node.exe" C:\pi\cli.js --resume`},
		{providerPi, `pi -c`},
		{providerCodex, `codex resume`},
	}
	for _, tc := range yes {
		if !isResumeWithoutIDCmdLine(tc.prov, tc.cmd) {
			t.Fatalf("expected isResumeWithoutIDCmdLine(%q, %q) == true", tc.prov, tc.cmd)
		}
	}

	no := []struct {
		prov string
		cmd  string
	}{
		{providerClaude, `claude --resume 8e69bda0-93a0-46ff-8e75-187cdff36059`},
		{providerClaude, `claude --dangerously-skip-permissions`},
		{providerPi, `pi --session 01a29bf9-c8d8-7371-8984-d50df357991d`},
		{providerPi, `pi`},
	}
	for _, tc := range no {
		if isResumeWithoutIDCmdLine(tc.prov, tc.cmd) {
			t.Fatalf("expected isResumeWithoutIDCmdLine(%q, %q) == false", tc.prov, tc.cmd)
		}
	}
}

func TestExtractScreenAnchorsAndMatchPiResumedTranscript(t *testing.T) {
	tmp := t.TempDir()
	piRoot := filepath.Join(tmp, "pi-sessions")
	projDir := filepath.Join(piRoot, "--D--workspace-demo_app--")
	if err := os.MkdirAll(projDir, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_SESSIONS_DIR", piRoot)

	// Two historical pi sessions from days ago (neither modified recently).
	old1 := filepath.Join(projDir, "2026-12-10T05-00-00-000Z_01a28000-1111-4111-8111-111111111111.jsonl")
	old2 := filepath.Join(projDir, "2026-12-17T05-53-43-601Z_01a28200-2222-4222-8222-222222222222.jsonl")
	if err := os.WriteFile(old1, []byte(`{"type":"message","message":{"role":"assistant","content":[{"type":"text","text":"完全无关的历史构建记录与日志分析结果"}]}}`+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old2, []byte(`{"type":"message","message":{"role":"assistant","content":[{"type":"text","text":"### 顺带确认了修复的双重正确性\n现在 develop 已是最新，后续云端打包会自带这次验证码修复。"}]}}`+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	rawVT := []byte("\x1b[?1049h\x1b[2J\x1b[H" +
		"### 顺带确认了修复的双重正确性\r\n" +
		"现在 develop 已是最新，后续云端打包会自带这次验证码修复。\r\n" +
		"────────────────────────────────────────────\r\n" +
		"Update Available\r\n")

	uuidHint, anchors := extractScreenAnchors(rawVT)
	if uuidHint != "" {
		t.Fatalf("unexpected uuid hint: %q", uuidHint)
	}
	if len(anchors) < 2 {
		t.Fatalf("expected >=2 extracted anchors, got %v", anchors)
	}

	cands := listResumeScreenCandidates(providerPi, "π - demo_app", `D:\workspace`, 10)
	if len(cands) != 2 {
		t.Fatalf("expected 2 hinted candidates, got %d", len(cands))
	}

	matched, ok := matchAnchorsAgainstCandidates(anchors, cands, map[string]bool{})
	if !ok || matched.ConvID != "pi:01a28200-2222-4222-8222-222222222222" {
		t.Fatalf("expected match on old2, got ok=%v matched=%+v", ok, matched)
	}

	// Verify explicit session:<uuid> status-bar extraction works too.
	hint, _ := extractScreenAnchors([]byte("\x1b[2msession:8e69bda0-93a0-46ff-8e75-187cdff36059\x1b[22m"))
	if hint != "8e69bda0-93a0-46ff-8e75-187cdff36059" {
		t.Fatalf("expected session uuid hint, got %q", hint)
	}

	// Picker screen guard: interactive --resume selection list must yield empty anchors.
	pickerVT := []byte("Resume Session\r\n" +
		"> 1. 现在 develop 已是最新，后续云端打包会自带这次验证码修复。\r\n" +
		"  2. 完全无关的历史构建记录与日志分析结果\r\n" +
		"Press Enter to resume, Esc to cancel\r\n")
	if pHint, pAnchors := extractScreenAnchors(pickerVT); pHint != "" || len(pAnchors) != 0 {
		t.Fatalf("expected picker screen to suppress anchors, got hint=%q anchors=%v", pHint, pAnchors)
	}

	// Ambiguous single-long-anchor guard: if two candidates both hit anchors (even if one has a long hit),
	// single-hit match must be rejected.
	ambigAnchors := []string{
		"现在 develop 已是最新，后续云端打包会自带这次验证码修复。",
		"完全无关的历史构建记录与日志分析结果",
	}
	if _, ambigOK := matchAnchorsAgainstCandidates(ambigAnchors, cands, map[string]bool{}); ambigOK {
		t.Fatal("expected ambiguous multi-candidate single hits to be rejected")
	}
}
