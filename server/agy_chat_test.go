package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestCleanUserInputContent(t *testing.T) {
	raw := "<USER_REQUEST>\n帮我检查一下\n多行输入\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026\n</ADDITIONAL_METADATA>"
	got, isSummary := cleanUserInputContent(raw)
	if isSummary {
		t.Fatalf("expected normal user request, got summary")
	}
	want := "帮我检查一下\n多行输入"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	rawSum := "<CONTEXT_SUMMARY>\nlong summary\n</CONTEXT_SUMMARY>"
	gotSum, isSum := cleanUserInputContent(rawSum)
	if !isSum || gotSum == "" {
		t.Fatalf("expected summary marker, got (%q, %v)", gotSum, isSum)
	}
}

func TestExtractConvIDFromCmdLine(t *testing.T) {
	cases := []struct {
		cmd  string
		want string
	}{
		{`agy.exe --conversation=00000000-0000-4000-8000-000000000001`, "00000000-0000-4000-8000-000000000001"},
		{`agy.exe --resume 00000000-0000-4000-8000-000000000002`, "00000000-0000-4000-8000-000000000002"},
		{`agy.exe`, ""},
	}
	for _, tc := range cases {
		if got := extractConvIDFromCmdLine(tc.cmd); got != tc.want {
			t.Fatalf("extractConvIDFromCmdLine(%q) = %q, want %q", tc.cmd, got, tc.want)
		}
	}
}

func TestParseAgyTranscript(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", tmp)
	convID := "00000000-0000-4000-8000-000000000002"
	logDir := filepath.Join(tmp, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0755); err != nil {
		t.Fatal(err)
	}
	lines := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-25T10:00:00Z","content":"<USER_REQUEST>\n你好 agy\n</USER_REQUEST>"}
{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-25T10:00:01Z","thinking":"先查文件","tool_calls":[{"name":"read_file","args":{"Path":"\"C:\\\\workspace\\\\main.go\""}}]}
{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","exit_code":0,"created_at":"2026-12-25T10:00:02Z","content":"Created At: 2026\nCompleted At: 2026\npackage main"}
{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-25T10:00:03Z","content":"我已经看完了 ` + "`main.go`" + `。"}
`
	if err := os.WriteFile(filepath.Join(logDir, "transcript.jsonl"), []byte(lines), 0644); err != nil {
		t.Fatal(err)
	}

	items, runState, lastSeq, err := parseAgyTranscript(convID, 50)
	if err != nil {
		t.Fatalf("parseAgyTranscript failed: %v", err)
	}
	if runState != "idle" || lastSeq != 3 {
		t.Fatalf("unexpected state=%s lastSeq=%d", runState, lastSeq)
	}
	if len(items) != 3 {
		t.Fatalf("expected 3 items (user, tool, assistant), got %d: %+v", len(items), items)
	}
	if items[0].Role != "user" || items[0].Content != "你好 agy" {
		t.Fatalf("bad user item: %+v", items[0])
	}
	if items[1].Role != "tool" || len(items[1].Tools) != 1 || items[1].Tools[0].Summary != "main.go" || items[1].Tools[0].OutputPreview != "package main" {
		t.Fatalf("bad tool item: %+v", items[1])
	}
	if items[2].Role != "assistant" || items[2].Content != "我已经看完了 `main.go`。" {
		t.Fatalf("bad assistant item: %+v", items[2])
	}
}

func TestNormalizeDownloadPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		cases := []struct {
			in   string
			want string
		}{
			{"file:///C:/workspace/app/demo-v0.1.1.apk", `C:\workspace\app\demo-v0.1.1.apk`},
			{"file:///C:/workspace/wt-mirror/web.go#L10-L20", `C:\workspace\wt-mirror\web.go`},
			{`C:\workspace\wt-mirror\README.md`, `C:\workspace\wt-mirror\README.md`},
		}
		for _, tc := range cases {
			got, err := normalizeDownloadPath(tc.in)
			if err != nil || got != tc.want {
				t.Fatalf("normalizeDownloadPath(%q) = (%q, %v), want %q", tc.in, got, err, tc.want)
			}
		}
	} else {
		cases := []struct {
			in   string
			want string
		}{
			{"file:///home/dev/demo%20app/a.apk", "/home/dev/demo app/a.apk"},
			{"file:///Users/dev/project/web.go#L10-L20", "/Users/dev/project/web.go"},
			{"/tmp/2026-04-12T10:00:00.log", "/tmp/2026-04-12T10:00:00.log"},
		}
		for _, tc := range cases {
			got, err := normalizeDownloadPath(tc.in)
			if err != nil || got != tc.want {
				t.Fatalf("normalizeDownloadPath(%q) = (%q, %v), want %q", tc.in, got, err, tc.want)
			}
		}
	}
	if _, err := normalizeDownloadPath("relative/path.txt"); err == nil {
		t.Fatalf("expected error for relative path")
	}
}

func TestSliceChatItemsPagination(t *testing.T) {
	all := make([]AgyChatItem, 0, 10)
	for i := 1; i <= 10; i++ {
		all = append(all, AgyChatItem{Seq: i * 10, ID: "step"})
	}
	page1, more1 := sliceChatItems(all, 0, 4)
	if !more1 || len(page1) != 4 || page1[0].Seq != 70 || page1[3].Seq != 100 {
		t.Fatalf("bad page1: more=%v items=%+v", more1, page1)
	}
	page2, more2 := sliceChatItems(all, page1[0].Seq, 4)
	if !more2 || len(page2) != 4 || page2[0].Seq != 30 || page2[3].Seq != 60 {
		t.Fatalf("bad page2: more=%v items=%+v", more2, page2)
	}
	page3, more3 := sliceChatItems(all, page2[0].Seq, 4)
	if more3 || len(page3) != 2 || page3[0].Seq != 10 || page3[1].Seq != 20 {
		t.Fatalf("bad page3: more=%v items=%+v", more3, page3)
	}
}

func TestParseAskQuestionPending(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", tmp)
	convID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	logDir := filepath.Join(tmp, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0755); err != nil {
		t.Fatal(err)
	}
	line := `{"step_index":10,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-26T00:00:00Z","tool_calls":[{"name":"ask_question","args":{"questions":"[{\"question\":\"选哪个方案？\",\"is_multi_select\":true,\"options\":[\"(Recommended) 方案A\",\"方案B\"]}]"}}]}` + "\n"
	if err := os.WriteFile(filepath.Join(logDir, "transcript.jsonl"), []byte(line), 0644); err != nil {
		t.Fatal(err)
	}
	items, _, _, err := parseAgyTranscript(convID, 0)
	if err != nil {
		t.Fatal(err)
	}
	pq := findPendingQuestion(items)
	if pq == nil || len(pq.Questions) != 1 || !pq.Questions[0].IsMultiSelect || len(pq.Questions[0].Options) != 2 {
		t.Fatalf("unexpected pending question: %+v", pq)
	}
}

func TestParseTelemetryFromTranscript(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", tmp)
	convID := "00000000-0000-4000-8000-000000000003"
	logDir := filepath.Join(tmp, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0755); err != nil {
		t.Fatal(err)
	}
	tp := filepath.Join(logDir, "transcript.jsonl")
	lines := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-26T00:00:00Z","content":"<USER_REQUEST>\n构建 APK\n</USER_REQUEST>"}
{"step_index":1,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE","created_at":"2026-12-26T00:01:00Z","content":"# Resuming"}
{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-26T00:01:05Z","model":"gemini-2.5-pro","input_tokens":20000,"cache_read_tokens":80000,"output_tokens":500,"tool_calls":[{"name":"run_command","args":{"toolSummary":"\"Build APK v0.2.2\""}}]}
{"step_index":3,"source":"MODEL","type":"GENERIC","status":"RUNNING","created_at":"2026-12-26T00:01:06Z","content":"Created At: 2026\nTool is running as a background task with task id: 00000000-0000-4000-8000-000000000003/task-101\nTask Description: $ErrorActionPreference = 'Stop'\ngradle assembleDebug"}
{"step_index":4,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-26T00:02:10Z","content":"Task id \"00000000-0000-4000-8000-000000000003/task-101\" finished with result:\nDuration: 1m04s\nCommand exited with code 0."}
{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-26T00:02:12Z","model":"gemini-2.5-pro","input_tokens":10000,"cache_read_tokens":90000,"output_tokens":300,"tool_calls":[{"name":"run_command","args":{"toolSummary":"\"Run tests\""}}]}
{"step_index":6,"source":"MODEL","type":"GENERIC","status":"RUNNING","created_at":"2026-12-26T00:02:13Z","content":"Tool is running as a background task with task id: 00000000-0000-4000-8000-000000000003/task-102\nTask Description: go test ./..."}
`
	if err := os.WriteFile(tp, []byte(lines), 0644); err != nil {
		t.Fatal(err)
	}

	stats, tasks := parseTelemetryFromTranscript(convID, tp)
	if stats.Model != "gemini-2.5-pro" || stats.ContextUsed != 100000 || stats.ContextLimit != 1000000 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if stats.CompactCount != 1 || stats.UserTurns != 1 {
		t.Fatalf("unexpected turn/compact counts: %+v", stats)
	}
	if stats.CacheHitPercent < 89.9 || stats.CacheHitPercent > 90.1 {
		t.Fatalf("unexpected cache hit: %.2f", stats.CacheHitPercent)
	}
	if len(tasks) != 2 {
		t.Fatalf("expected 2 tasks, got %d: %+v", len(tasks), tasks)
	}
	// Running task must appear first
	if tasks[0].TaskID != "task-102" || tasks[0].Status != "running" || tasks[0].Description != "Run tests" {
		t.Fatalf("bad running task: %+v", tasks[0])
	}
	if tasks[1].TaskID != "task-101" || tasks[1].Status != "done" || tasks[1].Duration != "1m04s" || tasks[1].Description != "Build APK v0.2.2" {
		t.Fatalf("bad finished task: %+v", tasks[1])
	}
}

func TestBuildAgyLaunchCommand(t *testing.T) {
	cid := "00000000-0000-4000-8000-000000000003"
	cases := []struct {
		cmd    string
		args   string
		convID string
		want   string
	}{
		{"", "", "", "agy"},
		{"my-agy", "", "", "my-agy"},
		{"my-agy", "--model demo-model-pro", "", "my-agy --model demo-model-pro"},
		{"my-agy", "", cid, "my-agy --conversation " + cid},
		{"my-agy", "--foo bar", cid, "my-agy --foo bar --conversation " + cid},
		{"my-agy\r\necho pwn", "--a\nb", "", "my-agy  echo pwn --a b"},
		{"my-agy --resume " + cid, "", cid, "my-agy --resume " + cid},
		{"agy", "", "claude:" + cid, "claude --resume " + cid},
		{"agy", "", "codex:" + cid, "codex resume " + cid},
		{"agy", "", "pi:" + cid, "pi --session " + cid},
	}
	for _, tc := range cases {
		got, err := buildAgyLaunchCommand(tc.cmd, tc.args, tc.convID)
		if err != nil || got != tc.want {
			t.Fatalf("buildAgyLaunchCommand(%q, %q, %q) = (%q, %v), want %q", tc.cmd, tc.args, tc.convID, got, err, tc.want)
		}
	}
}

func TestParseClaudePiCodexJSONL(t *testing.T) {
	tmp := t.TempDir()

	// 1. Claude Code JSONL
	clPath := filepath.Join(tmp, "claude.jsonl")
	clData := `{"type":"user","timestamp":"2026-12-26T00:00:00Z","message":{"role":"user","content":"检查代码"}}
{"type":"assistant","timestamp":"2026-12-26T00:00:01Z","message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"thinking","thinking":"先看看目录"},{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"ls"}}],"usage":{"input_tokens":1000,"cache_read_input_tokens":9000,"output_tokens":50}}}
{"type":"user","timestamp":"2026-12-26T00:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"main.go"}]}}
{"type":"assistant","timestamp":"2026-12-26T00:00:03Z","message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"目录里有 main.go"}],"usage":{"input_tokens":1200,"cache_read_input_tokens":9000,"output_tokens":80}}}
`
	if err := os.WriteFile(clPath, []byte(clData), 0644); err != nil {
		t.Fatal(err)
	}
	clItems, clState, _, clStats, err := parseClaudeJSONL(clPath, 0)
	if err != nil || clState != "idle" || len(clItems) != 3 {
		t.Fatalf("claude parse failed: err=%v state=%s len=%d", err, clState, len(clItems))
	}
	if clItems[1].Role != "tool" || clItems[1].Tools[0].OutputPreview != "main.go" || clStats.ContextUsed != 10200 {
		t.Fatalf("claude bad tool/stats: tool=%+v stats=%+v", clItems[1], clStats)
	}

	// 2. pi Agent JSONL
	piPath := filepath.Join(tmp, "pi.jsonl")
	piData := `{"type":"model_change","modelId":"provider/model-a","timestamp":"2026-12-26T04:00:00Z"}
{"type":"message","timestamp":"2026-12-26T04:00:01Z","message":{"role":"user","content":[{"type":"text","text":"当前是什么模型？"}]}}
{"type":"message","timestamp":"2026-12-26T04:00:02Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"查一下环境"},{"type":"toolCall","id":"c1","name":"bash","arguments":{"command":"env"}}],"usage":{"input":500,"cacheRead":9500,"output":40}}}
{"type":"message","timestamp":"2026-12-26T04:00:03Z","message":{"role":"toolResult","toolCallId":"c1","toolName":"bash","content":[{"type":"text","text":"PI_MODEL=provider/model-a"}]}}
{"type":"message","timestamp":"2026-12-26T04:00:04Z","message":{"role":"assistant","model":"provider/model-a","content":[{"type":"text","text":"当前模型是 provider/model-a"}],"usage":{"input":300,"cacheRead":12000,"output":60}}}
`
	if err := os.WriteFile(piPath, []byte(piData), 0644); err != nil {
		t.Fatal(err)
	}
	piItems, piState, _, piStats, err := parsePiJSONL(piPath, 0)
	if err != nil || piState != "idle" || len(piItems) != 3 {
		t.Fatalf("pi parse failed: err=%v state=%s len=%d", err, piState, len(piItems))
	}
	if piItems[1].Role != "tool" || piItems[1].Tools[0].OutputPreview != "PI_MODEL=provider/model-a" || piStats.ContextUsed != 12300 {
		t.Fatalf("pi bad tool/stats: tool=%+v stats=%+v", piItems[1], piStats)
	}

	// 3. Codex JSONL
	cxPath := filepath.Join(tmp, "codex.jsonl")
	cxData := `{"timestamp":"2026-12-26T01:00:00Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"gpt-5-codex"}}}
{"timestamp":"2026-12-26T01:00:01Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"帮我评审 diff"}]}}}
{"timestamp":"2026-12-26T01:00:02Z","type":"response_item","payload":{"type":"function_call","name":"shell","call_id":"fc1","arguments":"{\"command\":\"git diff\"}"}}
{"timestamp":"2026-12-26T01:00:03Z","type":"response_item","payload":{"type":"function_call_output","call_id":"fc1","output":"diff --git a/a.go"}}
{"timestamp":"2026-12-26T01:00:04Z","type":"event_msg","payload":{"type":"agent_message","message":"评审完成，未发现阻塞问题。"}}
`
	if err := os.WriteFile(cxPath, []byte(cxData), 0644); err != nil {
		t.Fatal(err)
	}
	cxItems, cxState, _, cxStats, err := parseCodexJSONL(cxPath, 0)
	if err != nil || cxState != "idle" || len(cxItems) != 3 {
		t.Fatalf("codex parse failed: err=%v state=%s len=%d", err, cxState, len(cxItems))
	}
	if cxItems[1].Role != "tool" || cxItems[1].Tools[0].OutputPreview != "diff --git a/a.go" || cxStats.Model != "gpt-5-codex" {
		t.Fatalf("codex bad tool/stats: tool=%+v stats=%+v", cxItems[1], cxStats)
	}
}

func TestTermResetSniffer(t *testing.T) {
	s := newTermResetSniffer()
	if s.Feed([]byte("hello world\r")) {
		t.Fatalf("normal prompt should not trigger reset")
	}
	if !s.Feed([]byte("/clear\r")) {
		t.Fatalf("/clear should trigger reset")
	}
	// Bracketed paste + arrow navigation + backspace typo correction.
	if !s.Feed([]byte("\x1b[200~/cleax\x7fr\x1b[201~\x1b[B\r")) {
		t.Fatalf("bracketed paste with backspace and arrow should trigger reset")
	}
	if !s.Feed([]byte("  /NEW \n")) {
		t.Fatalf("/NEW with whitespace should trigger reset")
	}
	if s.Feed([]byte("/clear\x03\r")) {
		t.Fatalf("Ctrl+C before Enter must cancel reset line")
	}
	if s.Feed([]byte("/clear something\r")) {
		t.Fatalf("/clear with trailing args should not trigger reset")
	}
	// Standalone ESC keypress frame followed by /clear must not swallow '/'.
	if s.Feed([]byte{0x1b}) {
		t.Fatalf("standalone ESC should not trigger reset")
	}
	if !s.Feed([]byte("/clear\r")) {
		t.Fatalf("/clear after standalone ESC keypress should trigger reset")
	}
	// Multi-byte UTF-8 backspace must remove full rune instead of single byte.
	if !s.Feed([]byte("中\x7f/clear\r")) {
		t.Fatalf("UTF-8 backspace before /clear should trigger reset")
	}
	// Multi-line bracketed paste containing a /clear line must NOT trigger reset.
	if s.Feed([]byte("\x1b[200~hello\n/clear\nworld\x1b[201~\r")) {
		t.Fatalf("multi-line bracketed paste must not falsely trigger reset")
	}
	// OSC sequence before /clear must be ignored cleanly.
	if !s.Feed([]byte("\x1b]0;title\x07/clear\r")) {
		t.Fatalf("OSC sequence before /clear should not pollute line buffer")
	}
}

func TestBindIfStillClearedAtomicity(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("LOCALAPPDATA", tmp)
	t.Setenv("XDG_STATE_HOME", tmp)

	tabA := uint32(1001)
	tabB := uint32(1002)
	convOld := "11111111-1111-4111-8111-111111111111"
	convB := "22222222-2222-4222-8222-222222222222"
	convHook := "33333333-3333-4333-8333-333333333333"
	convAuto := "44444444-4444-4444-8444-444444444444"

	mgr := newAgyManager()
	mgr.setBinding(agyBinding{WTPID: tabA, ConversationID: convOld, Source: "hook", UpdatedAt: time.Now()})
	mgr.setBinding(agyBinding{WTPID: tabB, ConversationID: convB, Source: "hook", UpdatedAt: time.Now()})
	mgr.markTabCleared(tabA)

	mgr.mu.RLock()
	clearedAt := mgr.bindingsByWT[tabA].ClearedAt
	mgr.mu.RUnlock()

	// Must refuse to hijack a conversation already bound to another active tab.
	if mgr.bindIfStillCleared(tabA, clearedAt, agyBinding{ConversationID: convB, Source: "auto", UpdatedAt: time.Now()}) {
		t.Fatalf("bindIfStillCleared must not steal convB from tabB")
	}
	// If a live hook already bound tabA, stale auto-bind with old clearedAt must be rejected.
	mgr.updateHookState(tabA, 0, convHook, "PreToolUse")
	if mgr.bindIfStillCleared(tabA, clearedAt, agyBinding{ConversationID: convAuto, Source: "auto", UpdatedAt: time.Now()}) {
		t.Fatalf("bindIfStillCleared must not overwrite a newer hook binding")
	}
	mgr.mu.RLock()
	got := mgr.bindingsByWT[tabA]
	mgr.mu.RUnlock()
	if got.ConversationID != convHook || got.Source != "hook" {
		t.Fatalf("expected hook binding preserved, got %+v", got)
	}
}

func TestMarkTabClearedAndFreshBinding(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", tmp)
	t.Setenv("LOCALAPPDATA", tmp)
	t.Setenv("XDG_STATE_HOME", tmp)

	oldConv := "11111111-1111-4111-8111-111111111111"
	newConv := "22222222-2222-4222-8222-222222222222"
	mgr := newAgyManager()
	mgr.setBinding(agyBinding{
		WTPID:          12345,
		AgentPID:       54321,
		ConversationID: oldConv,
		Source:         "hook",
		RunState:       "idle",
		UpdatedAt:      time.Now(),
	})

	mgr.markTabCleared(12345)
	mgr.mu.RLock()
	b := mgr.bindingsByWT[12345]
	mgr.mu.RUnlock()
	if !b.Cleared || b.ConversationID != "" || b.PrevConvID != oldConv || b.Source != "clear" {
		t.Fatalf("unexpected cleared binding: %+v", b)
	}

	// Delayed Stop hook from the previous conversation right after /clear must be ignored.
	mgr.updateHookState(12345, 0, oldConv, "Stop")
	mgr.mu.RLock()
	b = mgr.bindingsByWT[12345]
	mgr.mu.RUnlock()
	if !b.Cleared || b.ConversationID != "" {
		t.Fatalf("delayed old Stop hook overwrote cleared state: %+v", b)
	}

	// A genuine new conversation hook must replace the cleared state immediately.
	mgr.updateHookState(12345, 0, newConv, "SessionStart")
	mgr.mu.RLock()
	b = mgr.bindingsByWT[12345]
	mgr.mu.RUnlock()
	if b.Cleared || b.ConversationID != newConv || b.Source != "hook" {
		t.Fatalf("new SessionStart hook did not bind new conversation: %+v", b)
	}
}
