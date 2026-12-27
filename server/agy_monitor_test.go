package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDiscoverSessionFamilySubagentsAndBtw(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", tmp)
	t.Setenv("IFLYTERM_STATE_DIR", filepath.Join(tmp, "state"))

	rootID := "11111111-1111-4111-8111-111111111111"
	subKilledID := "22222222-2222-4222-8222-222222222222"
	subPostCompactID := "33333333-3333-4333-8333-333333333333"
	btwMatchID := "44444444-4444-4444-8444-444444444444"
	btwUnrelatedID := "55555555-5555-4555-8555-555555555555"

	writeTranscript := func(id string, lines []string, mod time.Time) {
		dir := filepath.Join(tmp, "brain", id, ".system_generated", "logs")
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatalf("mkdir %s: %v", id, err)
		}
		tp := filepath.Join(dir, "transcript.jsonl")
		if err := os.WriteFile(tp, []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
			t.Fatalf("write %s: %v", id, err)
		}
		_ = os.Chtimes(tp, mod, mod)
	}

	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-10 * time.Minute)
	t1 := now.Add(-8 * time.Minute)
	t2 := now.Add(-5 * time.Minute)
	t3 := now.Add(-2 * time.Minute)

	// Main conversation: spawns subKilledID, kills it, and reaches step 120.
	writeTranscript(rootID, []string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"` + t0.Format(time.RFC3339) + `","content":"<USER_REQUEST>\n帮我改造 3-Tab 监控面板\n</USER_REQUEST>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"` + t1.Format(time.RFC3339) + `","model":"gemini-4-neon-high","input_tokens":5000,"cache_read_tokens":45000,"output_tokens":300,"tool_calls":[{"name":"invoke_subagent","args":{"Role":"Code Reviewer","TypeName":"research","Prompt":"Review server changes"}},{"name":"read_file","args":{"Path":"a.go"}}]}`,
		`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"` + t1.Add(2*time.Second).Format(time.RFC3339) + `","content":"Created the following subagent:\n{\n  \"conversationId\":  \"` + subKilledID + `\"\n}"}`,
		`{"step_index":3,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"` + t2.Format(time.RFC3339) + `","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=` + t2.Format(time.RFC3339) + ` sender=` + subKilledID + ` priority=MESSAGE_PRIORITY_HIGH content=评审结论：LGTM\n</SYSTEM_MESSAGE>"}`,
		`{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"` + t2.Add(5*time.Second).Format(time.RFC3339) + `","model":"gemini-4-neon-high","tool_calls":[{"name":"manage_subagents","args":{"Action":"kill","ConversationIds":["` + subKilledID + `"]}}]}`,
		`{"step_index":120,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"` + t3.Format(time.RFC3339) + `","model":"gemini-4-neon-high","input_tokens":6000,"cache_read_tokens":54000,"output_tokens":400,"content":"主会话已完成"}`,
	}, t3)

	// Subagent 1: referenced & killed by parent.
	writeTranscript(subKilledID, []string{
		`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"` + t1.Format(time.RFC3339) + `","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=` + t1.Format(time.RFC3339) + ` sender=` + rootID + ` priority=MESSAGE_PRIORITY_HIGH content=Review server changes\n</SYSTEM_MESSAGE>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"` + t2.Format(time.RFC3339) + `","model":"gemini-4-neon-high","content":"评审结论：LGTM"}`,
	}, t2)

	// Subagent 2: NOT referenced in parent transcript (simulating post-compaction), linked via sender=<rootID>.
	writeTranscript(subPostCompactID, []string{
		`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"` + t3.Add(-30*time.Second).Format(time.RFC3339) + `","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=` + t3.Add(-30*time.Second).Format(time.RFC3339) + ` sender=` + rootID + ` priority=MESSAGE_PRIORITY_HIGH content=检查 Android 布局适配\n</SYSTEM_MESSAGE>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"RUNNING","created_at":"` + now.Add(-10*time.Second).Format(time.RFC3339) + `","model":"gemini-4-neon-high","tool_calls":[{"name":"read_file","args":{"Path":"MonitorSheetHelper.kt"}}]}`,
	}, now.Add(-5*time.Second))

	// /btw branch matching rootID around step 120.
	writeTranscript(btwMatchID, []string{
		`{"step_index":121,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"` + t3.Add(3*time.Second).Format(time.RFC3339) + `","content":"<USER_REQUEST>\n试试 btw 怎么显示的\n</USER_REQUEST>"}`,
		`{"step_index":122,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"` + t3.Add(5*time.Second).Format(time.RFC3339) + `","model":"gemini-4-neon-high","content":"这是旁路回复内容"}`,
	}, t3.Add(5*time.Second))

	// Unrelated /btw branch from another old conversation (far step & old time).
	oldTime := now.Add(-3 * time.Hour)
	writeTranscript(btwUnrelatedID, []string{
		`{"step_index":999,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"` + oldTime.Format(time.RFC3339) + `","content":"<USER_REQUEST>\n无关会话的 btw\n</USER_REQUEST>"}`,
		`{"step_index":1000,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"` + oldTime.Add(2*time.Second).Format(time.RFC3339) + `","content":"不应关联"}`,
	}, oldTime)

	mgr := newAgyManager()
	ts := newTelemetryStore()

	stats, _ := ts.getForConversation(rootID)
	if stats.ToolCallsCount != 3 {
		t.Fatalf("expected 3 tool calls in root, got %d", stats.ToolCallsCount)
	}

	entries, subCnt, btwCnt := ts.discoverSessionFamily(mgr, rootID, 0, nil)
	if subCnt != 2 || btwCnt != 1 {
		t.Fatalf("expected subCnt=2 btwCnt=1, got sub=%d btw=%d entries=%+v", subCnt, btwCnt, entries)
	}
	if len(entries) != 4 {
		t.Fatalf("expected 4 entries (main + 2 subagents + 1 btw), got %d", len(entries))
	}
	if entries[0].Kind != "main" || entries[0].ConversationID != rootID {
		t.Fatalf("first entry must be main session, got %+v", entries[0])
	}
	// Running subagent should be boosted right after main.
	if entries[1].ConversationID != subPostCompactID || entries[1].Status != "running" {
		t.Fatalf("expected running subagent second, got %+v", entries[1])
	}

	byID := map[string]AgySessionEntry{}
	for _, e := range entries {
		byID[e.ConversationID] = e
	}
	if e, ok := byID[subKilledID]; !ok || e.Title != "Code Reviewer" || e.Status != "killed" {
		t.Fatalf("unexpected killed subagent entry: %+v", e)
	}
	if e, ok := byID[btwMatchID]; !ok || e.Kind != "btw" || !strings.Contains(e.Title, "试试 btw") || !strings.Contains(e.Preview, "旁路回复") {
		t.Fatalf("unexpected btw entry: %+v", e)
	}
	if _, ok := byID[btwUnrelatedID]; ok {
		t.Fatalf("unrelated /btw should not be matched to root")
	}

	// Verify parent recovery from subagent ID.
	if gotParent := resolveParentConversationID(subPostCompactID); gotParent != rootID {
		t.Fatalf("expected parent %s, got %s", rootID, gotParent)
	}
	if gotParent := resolveParentConversationID(rootID); gotParent != "" {
		t.Fatalf("main session should not return a parent, got %s", gotParent)
	}
}

func TestParseSubagentTranscriptRendersInterAgentMessages(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", tmp)

	subID := "66666666-6666-4666-8666-666666666666"
	dir := filepath.Join(tmp, "brain", subID, ".system_generated", "logs")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-27T01:27:11Z","content":"The following is a <SYSTEM_MESSAGE>...\n\n<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-27T01:27:10Z sender=11111111-1111-4111-8111-111111111111 priority=MESSAGE_PRIORITY_HIGH content=请独立评审包含 <SYSTEM_MESSAGE> 标签的改动\n</SYSTEM_MESSAGE>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-27T01:27:20Z","model":"gemini-4-neon-high","content":"已完成评审，结论 LGTM。"}`,
	}
	if err := os.WriteFile(filepath.Join(dir, "transcript.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	items, runState, _, err := parseAgyTranscript(subID, 0)
	if err != nil {
		t.Fatalf("parseAgyTranscript error: %v", err)
	}
	if runState != "idle" {
		t.Fatalf("expected idle runState, got %s", runState)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items (prompt + reply), got %d: %+v", len(items), items)
	}
	if items[0].Role != "user" || items[0].Content != "请独立评审包含 <SYSTEM_MESSAGE> 标签的改动" {
		t.Fatalf("unexpected subagent prompt item: %+v", items[0])
	}
	if items[1].Role != "assistant" || !strings.Contains(items[1].Content, "LGTM") {
		t.Fatalf("unexpected subagent reply item: %+v", items[1])
	}
}

func TestResolveParentConversationIDLargeFirstLineAndStaleCache(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", tmp)

	rootID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	subID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	dir := filepath.Join(tmp, "brain", subID, ".system_generated", "logs")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	bigPadding := strings.Repeat("评审上下文数据", 2000) // > 20KB, exceeds 8KB
	line0 := `{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-27T01:00:00Z","content":"The following is a <SYSTEM_MESSAGE>...\n\n<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-27T01:00:00Z sender=` + rootID + ` priority=MESSAGE_PRIORITY_HIGH content=` + bigPadding + `\n</SYSTEM_MESSAGE>"}`
	line1 := `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"RUNNING","created_at":"2026-12-27T01:00:02Z","tool_calls":[{"name":"read_file","args":{"Path":"a.go"}}]}`
	tp := filepath.Join(dir, "transcript.jsonl")
	if err := os.WriteFile(tp, []byte(line0+"\n"+line1+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	if got := resolveParentConversationID(subID); got != rootID {
		t.Fatalf("expected parent %s even for >8KB first line, got %q", rootID, got)
	}

	// Verify cached running state decays to idle once file mtime is older than 3 minutes.
	ts := newTelemetryStore()
	fiNow, err := os.Stat(tp)
	if err != nil {
		t.Fatal(err)
	}
	m1 := ts.inspectSideThreadMeta(subID, fiNow)
	if m1.runState != "running" {
		t.Fatalf("expected initial running state, got %s", m1.runState)
	}
	oldMod := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(tp, oldMod, oldMod)
	// Force same size/modNano cache hit by injecting an entry with oldMod and running state.
	fiOld, err := os.Stat(tp)
	if err != nil {
		t.Fatal(err)
	}
	ts.mu.Lock()
	ts.sideByConv[subID] = cachedSideThreadMeta{
		size:     fiOld.Size(),
		modNano:  fiOld.ModTime().UnixNano(),
		kind:     "subagent",
		runState: "running",
	}
	ts.mu.Unlock()
	m2 := ts.inspectSideThreadMeta(subID, fiOld)
	if m2.runState != "idle" {
		t.Fatalf("expected cached stale running state to decay to idle, got %s", m2.runState)
	}
}

func TestClassifyExternalBuildStatusMixedHosts(t *testing.T) {
	mixed := "=== [v25] (在线) ===\n空闲\n=== [kylin] (离线) ==="
	if got := classifyExternalBuildStatus(mixed, nil, nil); got != "ok" {
		t.Fatalf("mixed online+offline pool should be ok, got %s", got)
	}
	allOffline := "状态: 离线 / 不可达"
	if got := classifyExternalBuildStatus(allOffline, nil, nil); got != "offline" {
		t.Fatalf("all-offline tool should be offline, got %s", got)
	}
}

func TestUpdateHookStateBlocksUnwrittenSubagentHijack(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", tmp)
	t.Setenv("IFLYTERM_STATE_DIR", filepath.Join(tmp, "state"))

	mainID := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	subUnwrittenID := "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	mainDir := filepath.Join(tmp, "brain", mainID, ".system_generated", "logs")
	if err := os.MkdirAll(mainDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, "transcript.jsonl"), []byte(
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nhi\n</USER_REQUEST>"}`+"\n",
	), 0644); err != nil {
		t.Fatal(err)
	}

	mgr := newAgyManager()
	mgr.bindingsByWT[49588] = agyBinding{
		WTPID:          49588,
		Provider:       providerAgy,
		ConversationID: mainID,
		Source:         "hook",
		RunState:       "running",
		UpdatedAt:      time.Now(),
	}

	// Simulate subagent firing SessionStart/PreToolUse BEFORE its transcript.jsonl is written.
	mgr.updateHookState(49588, 0, subUnwrittenID, "PreToolUse")

	mgr.mu.RLock()
	got := mgr.bindingsByWT[49588].ConversationID
	mgr.mu.RUnlock()
	if got != mainID {
		t.Fatalf("unwritten subagent hijacked tab binding: expected %s, got %s", mainID, got)
	}

	// Verify isSideThreadHead ignores quoted "type":"USER_INPUT" inside a subagent's later diff lines.
	headWithDiff := `{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"prompt"}` + "\n" +
		`{"step_index":2,"source":"MODEL","type":"GENERIC","content":"diff containing \"type\":\"USER_INPUT\""}`
	if !isSideThreadHead(headWithDiff) {
		t.Fatalf("expected isSideThreadHead=true even when later tool output mentions USER_INPUT")
	}
}
