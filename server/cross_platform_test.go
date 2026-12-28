package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestClassifyAgentFromCmdCrossPlatform(t *testing.T) {
	cases := []struct {
		proc string
		cmd  string
		want string
	}{
		{"agy.exe", "agy.exe --conversation abc", providerAgy},
		{"agy", "/usr/local/bin/agy --resume xyz", providerAgy},
		{"claude.exe", "claude.exe", providerClaude},
		{"claude", "/opt/homebrew/bin/claude --resume 123", providerClaude},
		{"node", "node /usr/local/lib/node_modules/@anthropic-ai/claude-code/cli.js", providerClaude},
		{"node.exe", `node.exe C:\Users\dev\AppData\Roaming\npm\node_modules\@openai\codex\bin\codex.js`, providerCodex},
		{"codex", "/usr/local/bin/codex resume abc", providerCodex},
		{"bun", "bun /home/dev/.pi/agent/pi.js", providerPi},
		{"pi", "/usr/local/bin/pi --session 123", providerPi},
		{"bash", "/bin/bash -l", ""},
	}
	for _, tc := range cases {
		if got := classifyAgentFromCmd(tc.proc, tc.cmd); got != tc.want {
			t.Fatalf("classifyAgentFromCmd(%q, %q) = %q, want %q", tc.proc, tc.cmd, got, tc.want)
		}
	}
}

func TestBaseNameAnyOS(t *testing.T) {
	if got := baseNameAnyOS(`D:\src\iflyterm\server\main.go`); got != "main.go" {
		t.Fatalf("windows path base mismatch: %q", got)
	}
	if got := baseNameAnyOS(`/Users/dev/project/main.go`); got != "main.go" {
		t.Fatalf("unix path base mismatch: %q", got)
	}
	if got := baseNameAnyOS(`/Users/dev/project/`); got != "project" {
		t.Fatalf("trailing slash base mismatch: %q", got)
	}
}

func TestRelayStoreLockAndAtomicWrite(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("IFLYTERM_STATE_DIR", tmp)
	target := filepath.Join(tmp, "counter.txt")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				if err := withRelayStoreLock(func() error {
					return atomicWriteFile(target, []byte("ok"))
				}); err != nil {
					t.Errorf("withRelayStoreLock failed: %v", err)
				}
			}
		}()
	}
	wg.Wait()

	raw, err := os.ReadFile(target)
	if err != nil || string(raw) != "ok" {
		t.Fatalf("unexpected target content: %q err=%v", string(raw), err)
	}
}

func TestHookInstallAndUninstallIdempotent(t *testing.T) {
	tmpHome := t.TempDir()
	tmpState := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)
	t.Setenv("IFLYTERM_STATE_DIR", tmpState)

	// Pre-populate both ~/.gemini/antigravity-cli and ~/.claude/settings.json.
	agyDir := filepath.Join(tmpHome, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agyDir, 0700); err != nil {
		t.Fatal(err)
	}
	claudeDir := filepath.Join(tmpHome, ".claude")
	if err := os.MkdirAll(claudeDir, 0700); err != nil {
		t.Fatal(err)
	}
	claudeSettings := filepath.Join(claudeDir, "settings.json")
	initial := `{
  "theme": "dark",
  "hooks": {
    "Stop": [
      {
        "matcher": "",
        "hooks": [
          {"type": "command", "command": "echo keep-me"}
        ]
      }
    ]
  }
}`
	if err := os.WriteFile(claudeSettings, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}

	if code := runHookCLI([]string{"install"}); code != 0 {
		t.Fatalf("hook install failed with code %d", code)
	}
	// Idempotent second install must not duplicate entries.
	if code := runHookCLI([]string{"install"}); code != 0 {
		t.Fatalf("second hook install failed with code %d", code)
	}

	raw, err := os.ReadFile(claudeSettings)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	if root["theme"] != "dark" {
		t.Fatalf("existing theme key lost: %+v", root)
	}
	hooksMap := root["hooks"].(map[string]any)
	stopArr := hooksMap["Stop"].([]any)
	if len(stopArr) != 2 {
		t.Fatalf("expected 2 Stop hook groups (user + iflyterm), got %d: %s", len(stopArr), string(raw))
	}

	// Uninstall must remove only iflyterm hook and preserve user hook & theme.
	if code := runHookCLI([]string{"uninstall"}); code != 0 {
		t.Fatalf("hook uninstall failed with code %d", code)
	}
	raw2, err := os.ReadFile(claudeSettings)
	if err != nil {
		t.Fatal(err)
	}
	var root2 map[string]any
	if err := json.Unmarshal(raw2, &root2); err != nil {
		t.Fatal(err)
	}
	if root2["theme"] != "dark" {
		t.Fatalf("theme lost after uninstall")
	}
	stopArr2 := root2["hooks"].(map[string]any)["Stop"].([]any)
	if len(stopArr2) != 1 {
		t.Fatalf("expected only user Stop hook after uninstall, got %d: %s", len(stopArr2), string(raw2))
	}
}

func TestRunHookCLIAntigravityConfigAndLegacyCleanup(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)
	t.Setenv("IFLYTERM_STATE_DIR", filepath.Join(tmpHome, "state"))

	agyLegacyDir := filepath.Join(tmpHome, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agyLegacyDir, 0700); err != nil {
		t.Fatal(err)
	}
	legacyHooksPath := filepath.Join(agyLegacyDir, "hooks.json")
	legacyJSON := `{"hooks":{"Stop":[{"matcher":"","hooks":[{"type":"command","command":"\"C:\\bin\\iflyterm.exe\" hook notify --port 7681 --event Stop"},{"type":"command","command":"echo third-party"}]}]}}`
	if err := os.WriteFile(legacyHooksPath, []byte(legacyJSON), 0600); err != nil {
		t.Fatal(err)
	}

	agyConfigDir := filepath.Join(tmpHome, ".gemini", "config")
	if err := os.MkdirAll(agyConfigDir, 0700); err != nil {
		t.Fatal(err)
	}
	agyHooksPath := filepath.Join(agyConfigDir, "hooks.json")
	existingAgy := `{"user-guard":{"enabled":true,"Stop":[{"type":"command","command":"echo keep-user"}]}}`
	if err := os.WriteFile(agyHooksPath, []byte(existingAgy), 0600); err != nil {
		t.Fatal(err)
	}

	if code := runHookCLI([]string{"install", "--port", "7681"}); code != 0 {
		t.Fatalf("hook install failed with code %d", code)
	}

	raw, err := os.ReadFile(agyHooksPath)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	if _, ok := root["user-guard"]; !ok {
		t.Fatalf("existing user-guard entry lost: %s", string(raw))
	}
	entry, ok := root["iflyterm"].(map[string]any)
	if !ok {
		t.Fatalf("expected named top-level iflyterm entry, got: %s", string(raw))
	}
	for _, flatEv := range []string{"SessionStart", "PreInvocation", "Stop"} {
		arr, ok := entry[flatEv].([]any)
		if !ok || len(arr) != 1 {
			t.Fatalf("expected flat 1-item %s array, got: %s", flatEv, string(raw))
		}
		h := arr[0].(map[string]any)
		cmd, _ := h["command"].(string)
		if !strings.Contains(cmd, "--cli agy") || !strings.Contains(cmd, "--event "+flatEv) {
			t.Fatalf("unexpected command for %s: %q", flatEv, cmd)
		}
	}
	preTool, ok := entry["PreToolUse"].([]any)
	if !ok || len(preTool) != 1 {
		t.Fatalf("expected grouped PreToolUse entry, got: %s", string(raw))
	}
	if _, hasMatcher := preTool[0].(map[string]any)["matcher"]; !hasMatcher {
		t.Fatalf("PreToolUse must contain matcher group: %s", string(raw))
	}

	// Legacy file must have our hook cleaned while preserving third-party hook in the same matcher group.
	legacyAfter, err := os.ReadFile(legacyHooksPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(legacyAfter), "hook notify") {
		t.Fatalf("expected legacy iflyterm hook cleaned, got: %s", string(legacyAfter))
	}
	if !strings.Contains(string(legacyAfter), "echo third-party") {
		t.Fatalf("expected third-party hook in same matcher group preserved, got: %s", string(legacyAfter))
	}

	// Uninstall must remove only "iflyterm" and keep "user-guard".
	if code := runHookCLI([]string{"uninstall"}); code != 0 {
		t.Fatalf("hook uninstall failed with code %d", code)
	}
	raw2, err := os.ReadFile(agyHooksPath)
	if err != nil {
		t.Fatal(err)
	}
	var root2 map[string]any
	if err := json.Unmarshal(raw2, &root2); err != nil {
		t.Fatal(err)
	}
	if _, ok := root2["iflyterm"]; ok {
		t.Fatalf("expected iflyterm entry removed on uninstall: %s", string(raw2))
	}
	if _, ok := root2["user-guard"]; !ok {
		t.Fatalf("expected user-guard preserved on uninstall: %s", string(raw2))
	}
}
