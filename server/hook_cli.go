package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const maxHookStdinBytes = 256 * 1024

var (
	hookConvIDFallbackRe    = regexp.MustCompile(`"conversation_id"\s*:\s*"([^"\\]+)"`)
	hookSessionIDFallbackRe = regexp.MustCompile(`"session_id"\s*:\s*"([^"\\]+)"`)
)

// runHookCLI installs, removes, or triggers Antigravity / Claude CLI lifecycle hooks.
func runHookCLI(args []string) int {
	if len(args) == 0 {
		fmt.Println("用法: iflyterm hook install|uninstall|notify [--port 7681] [--event PreToolUse]")
		return 1
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	if sub == "notify" {
		return runHookNotify(args[1:])
	}
	port := 7681
	for i := 1; i < len(args); i++ {
		if (args[i] == "--port" || args[i] == "-p") && i+1 < len(args) {
			if p, err := strconv.Atoi(args[i+1]); err == nil && p > 0 && p < 65536 {
				port = p
			}
			i++
		}
	}

	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		fmt.Fprintf(os.Stderr, "无法获取用户目录: %v\n", err)
		return 1
	}
	agyDir := filepath.Join(home, ".gemini", "antigravity-cli")
	agyHooksPath := filepath.Join(agyDir, "hooks.json")
	claudeDir := filepath.Join(home, ".claude")
	claudeSettingsPath := filepath.Join(claudeDir, "settings.json")

	exePath, exeErr := os.Executable()
	if exeErr != nil || strings.TrimSpace(exePath) == "" {
		exePath = "iflyterm"
	}
	var legacyScriptPaths []string
	if runtime.GOOS == "windows" {
		legacyScriptPaths = append(legacyScriptPaths, filepath.Join(stateRootDir(), "agy-wt-bridge.ps1"))
		if exeErr == nil && strings.TrimSpace(exePath) != "" {
			legacyScriptPaths = append(legacyScriptPaths, filepath.Join(filepath.Dir(exePath), "agy-wt-bridge.ps1"))
		}
	} else {
		legacyScriptPaths = append(legacyScriptPaths, filepath.Join(home, ".local", "bin", "iflyterm-hook.sh"))
	}
	// Use the native Go subcommand directly (~15ms cold start vs 1.5-2.5s for pwsh.exe)
	// so hooks never time out under load and never expose hook-token in process argv.
	var cmdTemplate string
	if runtime.GOOS == "windows" {
		cmdTemplate = fmt.Sprintf(`"%s" hook notify --port %d --event `, exePath, port)
	} else {
		cmdTemplate = fmt.Sprintf("'%s' hook notify --port %d --event ", escapePOSIXSingleQuote(exePath), port)
	}

	type hookTarget struct {
		name string
		dir  string
		file string
	}
	targets := []hookTarget{
		{name: "Antigravity CLI", dir: agyDir, file: agyHooksPath},
		{name: "Claude Code", dir: claudeDir, file: claudeSettingsPath},
	}

	switch sub {
	case "install":
		var active []hookTarget
		for _, t := range targets {
			if fi, err := os.Stat(t.dir); err == nil && fi.IsDir() {
				active = append(active, t)
			}
		}
		if len(active) == 0 {
			fmt.Printf("未检测到 Antigravity CLI (%s) 或 Claude Code (%s) 目录，跳过 Hook 安装。\n", agyDir, claudeDir)
			return 0
		}
		for _, t := range active {
			if err := mergeHooksJSON(t.file, cmdTemplate, true); err != nil {
				fmt.Fprintf(os.Stderr, "更新 %s (%s) 失败: %v\n", t.name, t.file, err)
				return 1
			}
			fmt.Printf("已为 %s 安装 Hook: %s\n", t.name, t.file)
		}
		for _, lp := range legacyScriptPaths {
			_ = os.Remove(lp)
		}
		return 0

	case "uninstall":
		for _, t := range targets {
			if _, err := os.Stat(t.file); err == nil {
				if err := mergeHooksJSON(t.file, cmdTemplate, false); err != nil {
					fmt.Fprintf(os.Stderr, "清理 %s (%s) 失败: %v\n", t.name, t.file, err)
					return 1
				}
			}
		}
		for _, lp := range legacyScriptPaths {
			_ = os.Remove(lp)
		}
		fmt.Println("已移除 iFlyTerm CLI Hook 配置。")
		return 0

	default:
		fmt.Fprintf(os.Stderr, "未知 hook 子命令: %s\n", sub)
		return 1
	}
}

// runHookNotify reports the current CLI conversation lifecycle event to the local daemon
// in a single fast native Go process (~15ms), always exiting 0 so it never blocks the CLI.
func runHookNotify(args []string) int {
	port := 7681
	event := "PreToolUse"
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--port", "-p":
			if i+1 < len(args) {
				if p, err := strconv.Atoi(args[i+1]); err == nil && p > 0 && p < 65536 {
					port = p
				}
				i++
			}
		case "--event", "-e":
			if i+1 < len(args) {
				if ev := strings.TrimSpace(args[i+1]); ev != "" {
					event = ev
				}
				i++
			}
		default:
			if !strings.HasPrefix(args[i], "-") && event == "PreToolUse" {
				if ev := strings.TrimSpace(args[i]); ev != "" {
					event = ev
				}
			}
		}
	}

	convID := extractHookConvID(os.Getenv("ANTIGRAVITY_CONVERSATION_ID"), os.Stdin)
	if !isValidConvID(convID) {
		return 0
	}

	tokPath := filepath.Join(stateRootDir(), "hook-token")
	hookTok := ""
	if raw, err := os.ReadFile(tokPath); err == nil {
		hookTok = strings.TrimSpace(string(raw))
	}

	_ = postHookNotification(
		fmt.Sprintf("http://127.0.0.1:%d/api/agy/hook", port),
		hookTok,
		uint32(os.Getpid()),
		convID,
		event,
	)
	return 0
}

func extractHookConvID(envConvID string, stdin *os.File) string {
	if s := strings.TrimSpace(envConvID); s != "" {
		return s
	}
	if stdin == nil {
		return ""
	}
	fi, err := stdin.Stat()
	if err != nil || (fi.Mode()&os.ModeCharDevice) != 0 {
		return ""
	}
	dataCh := make(chan []byte, 1)
	go func() {
		buf, _ := io.ReadAll(io.LimitReader(stdin, maxHookStdinBytes))
		dataCh <- buf
	}()
	var raw []byte
	select {
	case raw = <-dataCh:
	case <-time.After(200 * time.Millisecond):
		return ""
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return ""
	}
	var payload struct {
		SessionID      string `json:"session_id"`
		ConversationID string `json:"conversation_id"`
	}
	if err := json.Unmarshal(raw, &payload); err == nil {
		if cid := strings.TrimSpace(payload.ConversationID); cid != "" {
			return cid
		}
		if sid := strings.TrimSpace(payload.SessionID); sid != "" {
			return "claude:" + sid
		}
		return ""
	}
	// Fallback for massive PreToolUse payloads truncated at maxHookStdinBytes:
	// session_id / conversation_id appear near the start of Claude Code JSON stdin.
	// Restrict to the first 2KB and pick whichever valid field appears earliest so a nested
	// tool_input "conversation_id" cannot hijack the top-level "session_id".
	scan := raw
	if len(scan) > 2048 {
		scan = scan[:2048]
	}
	convIdx := hookConvIDFallbackRe.FindSubmatchIndex(scan)
	sessIdx := hookSessionIDFallbackRe.FindSubmatchIndex(scan)
	convPos, convVal := -1, ""
	if len(convIdx) == 4 {
		if cid := strings.TrimSpace(string(scan[convIdx[2]:convIdx[3]])); cid != "" {
			convPos = convIdx[0]
			convVal = cid
		}
	}
	sessPos, sessVal := -1, ""
	if len(sessIdx) == 4 {
		if sid := strings.TrimSpace(string(scan[sessIdx[2]:sessIdx[3]])); sid != "" {
			sessPos = sessIdx[0]
			sessVal = "claude:" + sid
		}
	}
	if convPos >= 0 && (sessPos < 0 || convPos <= sessPos) {
		return convVal
	}
	if sessPos >= 0 {
		return sessVal
	}
	return ""
}

func postHookNotification(endpoint, hookTok string, agyPID uint32, convID, event string) error {
	body, err := json.Marshal(map[string]any{
		"wt_pid":          0,
		"agy_pid":         agyPID,
		"conversation_id": convID,
		"event":           event,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if hookTok != "" {
		req.Header.Set("X-Hook-Token", hookTok)
	}
	client := &http.Client{
		Timeout: 800 * time.Millisecond,
		Transport: &http.Transport{
			Proxy: nil,
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	_ = resp.Body.Close()
	return nil
}

func escapePOSIXSingleQuote(s string) string {
	return strings.ReplaceAll(s, "'", `'\''`)
}

func isOurHookCommand(cmd string) bool {
	l := strings.ToLower(cmd)
	if strings.Contains(l, "iflyterm-hook.sh") || strings.Contains(l, "agy-wt-bridge.ps1") {
		return true
	}
	return strings.Contains(l, "hook notify") &&
		(strings.Contains(l, "iflyterm") || strings.Contains(l, "wt-mirror") || strings.Contains(l, "tailterm") ||
			(strings.Contains(l, "--port") && strings.Contains(l, "--event")))
}

func mergeHooksJSON(hooksPath, cmdPrefix string, install bool) error {
	root := make(map[string]any)
	if raw, err := os.ReadFile(hooksPath); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &root); err != nil {
			return fmt.Errorf("解析现有 hooks.json 失败: %w", err)
		}
	}
	hooksMap, ok := root["hooks"].(map[string]any)
	if !ok || hooksMap == nil {
		hooksMap = make(map[string]any)
		root["hooks"] = hooksMap
	}

	events := []string{"SessionStart", "PreToolUse", "Stop"}
	for _, ev := range events {
		var list []any
		if rawList, ok := hooksMap[ev].([]any); ok {
			list = rawList
		}
		var filtered []any
		for _, entry := range list {
			m, ok := entry.(map[string]any)
			if !ok {
				filtered = append(filtered, entry)
				continue
			}
			innerHooks, _ := m["hooks"].([]any)
			matched := false
			for _, ih := range innerHooks {
				if ihm, ok := ih.(map[string]any); ok {
					if c, _ := ihm["command"].(string); isOurHookCommand(c) {
						matched = true
						break
					}
				}
			}
			if !matched {
				filtered = append(filtered, entry)
			}
		}
		if install {
			filtered = append(filtered, map[string]any{
				"matcher": "",
				"hooks": []any{
					map[string]any{
						"type":    "command",
						"command": cmdPrefix + ev,
						"timeout": 3,
					},
				},
			})
		}
		if len(filtered) > 0 {
			hooksMap[ev] = filtered
		} else {
			delete(hooksMap, ev)
		}
	}

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(hooksPath, append(out, '\n'))
}
