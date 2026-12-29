package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgyDesktopSplitAndValidation(t *testing.T) {
	rawID := "4079e0be-9a36-4c6a-a182-058d36d76b92"
	convID := formatConvID(providerAgyDesktop, rawID)
	if convID != "agy-desktop:"+rawID {
		t.Fatalf("expected agy-desktop prefix, got %q", convID)
	}
	prov, gotRaw := splitConvID(convID)
	if prov != providerAgyDesktop || gotRaw != rawID {
		t.Fatalf("splitConvID(%q) = (%q, %q), want (%q, %q)", convID, prov, gotRaw, providerAgyDesktop, rawID)
	}
	if !isValidMultiConvID(convID) {
		t.Fatalf("expected %q to be valid multi conv id", convID)
	}
	if !isAgyFamilyProvider(providerAgy) || !isAgyFamilyProvider(providerAgyDesktop) {
		t.Fatalf("expected both agy and agy-desktop to be in agy family")
	}
	if isAgyFamilyProvider(providerClaude) {
		t.Fatalf("claude should not be in agy family")
	}
}

func TestAgyDesktopDiscoverParseSearchAndFamily(t *testing.T) {
	tmpDir := t.TempDir()
	cliAppData := filepath.Join(tmpDir, "antigravity-cli")
	desktopAppData := filepath.Join(tmpDir, "antigravity")
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", cliAppData)
	t.Setenv("ANTIGRAVITY_DESKTOP_APP_DATA_DIR", desktopAppData)
	t.Setenv("IFLYTERM_AGY_DESKTOP_BRAIN_DIR", "")
	t.Setenv("CLAUDE_PROJECTS_DIR", filepath.Join(tmpDir, "claude"))
	t.Setenv("CODEX_SESSIONS_DIR", filepath.Join(tmpDir, "codex"))
	t.Setenv("PI_SESSIONS_DIR", filepath.Join(tmpDir, "pi"))
	invalidateDiscoverCache()
	t.Cleanup(invalidateDiscoverCache)

	mainRawID := "4079e0be-9a36-4c6a-a182-058d36d76b92"
	subRawID := "9999e0be-9a36-4c6a-a182-058d36d76b92"
	mainConvID := formatConvID(providerAgyDesktop, mainRawID)

	mainLogDir := filepath.Join(desktopAppData, "brain", mainRawID, ".system_generated", "logs")
	if err := os.MkdirAll(mainLogDir, 0755); err != nil {
		t.Fatal(err)
	}
	mainLines := strings.Join([]string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-21T06:47:37Z","content":"<USER_REQUEST>\n云同步异常修复排查\n</USER_REQUEST>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-21T06:47:40Z","model":"gemini-4-neon-medium","input_tokens":12000,"output_tokens":400,"content":"已定位到 Antigravity Desktop 同步日志差异。"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(mainLogDir, "transcript.jsonl"), []byte(mainLines), 0644); err != nil {
		t.Fatal(err)
	}

	// Subagent inside Desktop brain directory should be filtered out from main discovery,
	// but discovered by telemetryStore.discoverSessionFamily with agy-desktop: prefix.
	subLogDir := filepath.Join(desktopAppData, "brain", subRawID, ".system_generated", "logs")
	if err := os.MkdirAll(subLogDir, 0755); err != nil {
		t.Fatal(err)
	}
	subLines := strings.Join([]string{
		`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-21T06:47:41Z","content":"[Message] sender=` + mainRawID + ` content=check logs"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-21T06:47:42Z","content":"subagent done"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(subLogDir, "transcript.jsonl"), []byte(subLines), 0644); err != nil {
		t.Fatal(err)
	}

	found := discoverProviderSessions(providerAgyDesktop, 20)
	if len(found) != 1 {
		t.Fatalf("expected 1 desktop main session, got %d (%+v)", len(found), found)
	}
	if found[0].ConvID != mainConvID || found[0].Provider != providerAgyDesktop {
		t.Fatalf("unexpected discovered session: %+v", found[0])
	}

	items, runState, lastSeq, err := parseTranscriptByConvID(mainConvID, 0)
	if err != nil {
		t.Fatalf("parseTranscriptByConvID failed: %v", err)
	}
	if len(items) < 2 || lastSeq < 1 || runState != "idle" {
		t.Fatalf("unexpected parsed desktop transcript: len=%d lastSeq=%d runState=%s", len(items), lastSeq, runState)
	}

	if gotParent := resolveParentConversationID(formatConvID(providerAgyDesktop, subRawID)); gotParent != mainConvID {
		t.Fatalf("resolveParentConversationID = %q, want %q", gotParent, mainConvID)
	}

	mgr := newAgyManager()
	ts := newTelemetryStore()
	entries, subCount, _ := ts.discoverSessionFamily(mgr, mainConvID, 0, nil)
	if subCount != 1 || len(entries) != 2 {
		t.Fatalf("expected 1 subagent in desktop session family, got subCount=%d len=%d", subCount, len(entries))
	}
	if entries[1].ConversationID != formatConvID(providerAgyDesktop, subRawID) {
		t.Fatalf("expected subagent convID to preserve agy-desktop prefix, got %q", entries[1].ConversationID)
	}

	searchResp := mgr.searchConversations(context.Background(), "Desktop 同步日志", 10, nil)
	if len(searchResp.Hits) != 1 || searchResp.Hits[0].ConversationID != mainConvID {
		t.Fatalf("expected search hit for desktop conversation, got %+v", searchResp.Hits)
	}
}

func TestSyncAgyDesktopSessionToCLI(t *testing.T) {
	tmpDir := t.TempDir()
	cliAppData := filepath.Join(tmpDir, "antigravity-cli")
	desktopAppData := filepath.Join(tmpDir, "antigravity")
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", cliAppData)
	t.Setenv("ANTIGRAVITY_DESKTOP_APP_DATA_DIR", desktopAppData)
	t.Setenv("IFLYTERM_AGY_DESKTOP_BRAIN_DIR", "")
	t.Setenv("CLAUDE_PROJECTS_DIR", filepath.Join(tmpDir, "claude"))
	t.Setenv("CODEX_SESSIONS_DIR", filepath.Join(tmpDir, "codex"))
	t.Setenv("PI_SESSIONS_DIR", filepath.Join(tmpDir, "pi"))

	rawID := "4079e0be-9a36-4c6a-a182-058d36d76b92"
	srcDB := filepath.Join(desktopAppData, "conversations", rawID+".db")
	if err := os.MkdirAll(filepath.Dir(srcDB), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcDB, []byte("desktop-db-bytes"), 0644); err != nil {
		t.Fatal(err)
	}
	srcTP := filepath.Join(desktopAppData, "brain", rawID, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(srcTP), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcTP, []byte("desktop-transcript\n"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := syncAgyDesktopSessionToCLI(rawID); err != nil {
		t.Fatalf("syncAgyDesktopSessionToCLI failed: %v", err)
	}

	dstDB := filepath.Join(cliAppData, "conversations", rawID+".db")
	gotDB, err := os.ReadFile(dstDB)
	if err != nil || string(gotDB) != "desktop-db-bytes" {
		t.Fatalf("unexpected synced db: %q err=%v", string(gotDB), err)
	}
	dstTP := filepath.Join(cliAppData, "brain", rawID, ".system_generated", "logs", "transcript.jsonl")
	gotTP, err := os.ReadFile(dstTP)
	if err != nil || string(gotTP) != "desktop-transcript\n" {
		t.Fatalf("unexpected synced transcript: %q err=%v", string(gotTP), err)
	}

	// Verify idempotency: existing CLI files must not be overwritten.
	if err := os.WriteFile(dstDB, []byte("cli-newer-db"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := syncAgyDesktopSessionToCLI(rawID); err != nil {
		t.Fatalf("second syncAgyDesktopSessionToCLI failed: %v", err)
	}
	gotDB2, _ := os.ReadFile(dstDB)
	if string(gotDB2) != "cli-newer-db" {
		t.Fatalf("existing CLI db should not be overwritten, got %q", string(gotDB2))
	}

	launchCmd, err := buildAgyLaunchCommand("", "", formatConvID(providerAgyDesktop, rawID))
	if err != nil {
		t.Fatalf("buildAgyLaunchCommand failed: %v", err)
	}
	if !strings.Contains(launchCmd, "--conversation "+rawID) {
		t.Fatalf("expected --conversation %s in launch cmd, got %q", rawID, launchCmd)
	}
	wrapperCmd, err := buildAgyLaunchCommand("agxy", "--model neon", formatConvID(providerAgyDesktop, rawID))
	if err != nil {
		t.Fatalf("buildAgyLaunchCommand wrapper failed: %v", err)
	}
	if wrapperCmd != "agxy --model neon --conversation "+rawID {
		t.Fatalf("expected agxy wrapper and args preserved for agy-desktop, got %q", wrapperCmd)
	}
	foreignCmd, err := buildAgyLaunchCommand("claude", "--model sonnet", formatConvID(providerAgyDesktop, rawID))
	if err != nil {
		t.Fatalf("buildAgyLaunchCommand foreign failed: %v", err)
	}
	if foreignCmd != "agy --conversation "+rawID {
		t.Fatalf("expected foreign claude cmd/args sanitized for agy-desktop, got %q", foreignCmd)
	}
}
