package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// runHookCLI installs or removes Antigravity CLI lifecycle hooks using pure Go JSON
// merging (no jq dependency required on macOS/Linux).
func runHookCLI(args []string) int {
	if len(args) == 0 {
		fmt.Println("用法: iflyterm hook install|uninstall [--port 7681]")
		return 1
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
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

	var scriptPath, cmdTemplate string
	if runtime.GOOS == "windows" {
		scriptPath = filepath.Join(stateRootDir(), "agy-wt-bridge.ps1")
		cmdTemplate = fmt.Sprintf(`pwsh -NoProfile -NonInteractive -File "%s" -Event `, scriptPath)
	} else {
		binDir := filepath.Join(home, ".local", "bin")
		_ = os.MkdirAll(binDir, 0755)
		scriptPath = filepath.Join(binDir, "iflyterm-hook.sh")
		cmdTemplate = fmt.Sprintf(`sh "%s" `, scriptPath)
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
		if err := writeHookBridgeScript(scriptPath, port); err != nil {
			fmt.Fprintf(os.Stderr, "写入 Hook 脚本失败: %v\n", err)
			return 1
		}
		for _, t := range active {
			if err := mergeHooksJSON(t.file, cmdTemplate, true); err != nil {
				fmt.Fprintf(os.Stderr, "更新 %s (%s) 失败: %v\n", t.name, t.file, err)
				return 1
			}
			fmt.Printf("已为 %s 安装 Hook: %s\n", t.name, t.file)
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
		_ = os.Remove(scriptPath)
		fmt.Println("已移除 iFlyTerm CLI Hook 配置。")
		return 0

	default:
		fmt.Fprintf(os.Stderr, "未知 hook 子命令: %s\n", sub)
		return 1
	}
}

func escapePowerShellSingleQuote(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

func escapePOSIXSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func writeHookBridgeScript(scriptPath string, port int) error {
	tokPath := filepath.Join(stateRootDir(), "hook-token")
	if runtime.GOOS == "windows" {
		body := fmt.Sprintf(`param([string]$Event = 'PreToolUse')
$ErrorActionPreference = 'SilentlyContinue'
$convId = $env:ANTIGRAVITY_CONVERSATION_ID
if (-not $convId -and [Console]::IsInputRedirected) {
    try {
        $rawIn = [Console]::In.ReadToEnd()
        if ($rawIn) {
            $parsed = $rawIn | ConvertFrom-Json
            if ($parsed.session_id) { $convId = "claude:$($parsed.session_id)" }
        }
    } catch {}
}
if (-not $convId) { exit 0 }
$tokFile = '%s'
$hookTok = if (Test-Path $tokFile) { (Get-Content $tokFile -Raw).Trim() } else { '' }
$payload = @{ wt_pid = 0; agy_pid = $PID; conversation_id = $convId; event = $Event } | ConvertTo-Json -Compress
try {
    $req = [System.Net.HttpWebRequest]::Create('http://127.0.0.1:%d/api/agy/hook')
    $req.Method = 'POST'; $req.ContentType = 'application/json'
    if ($hookTok) { $req.Headers.Add('X-Hook-Token', $hookTok) }
    $req.Timeout = 500; $req.ReadWriteTimeout = 500; $req.Proxy = $null
    $bytes = [System.Text.Encoding]::UTF8.GetBytes($payload)
    $req.ContentLength = $bytes.Length
    $s = $req.GetRequestStream(); $s.Write($bytes, 0, $bytes.Length); $s.Close()
    $resp = $req.GetResponse(); $resp.Close()
} catch {}
exit 0
`, escapePowerShellSingleQuote(tokPath), port)
		return atomicWriteFile(scriptPath, []byte(body))
	}

	body := fmt.Sprintf(`#!/bin/sh
# iFlyTerm CLI -> local daemon lifecycle hook (synchronous short timeout, zero proxy hijack,
# token passed via stdin curl --config to avoid exposing secrets in process cmdline).
EVENT="${1:-PreToolUse}"
CONV_ID="${ANTIGRAVITY_CONVERSATION_ID:-}"
if [ -z "$CONV_ID" ] && [ ! -t 0 ]; then
  STDIN_JSON="$(dd bs=8192 count=1 2>/dev/null || true)"
  SID="$(printf '%%s' "$STDIN_JSON" | sed -n 's/.*"session_id"[[:space:]]*:[[:space:]]*"\([A-Za-z0-9_-]\{6,96\}\)".*/\1/p' | head -n 1)"
  [ -n "$SID" ] && CONV_ID="claude:${SID}"
fi
[ -z "$CONV_ID" ] && exit 0
case "$CONV_ID" in
  *[!A-Za-z0-9_:-]*) exit 0 ;;
esac
case "$EVENT" in
  *[!A-Za-z0-9_-]*) exit 0 ;;
esac
TOK_FILE=%s
HOOK_TOK=""
[ -r "$TOK_FILE" ] && HOOK_TOK="$(tr -d '\r\n"' < "$TOK_FILE")"
PAYLOAD="{\"wt_pid\":0,\"agy_pid\":${PPID},\"conversation_id\":\"${CONV_ID}\",\"event\":\"${EVENT}\"}"
if [ -n "$HOOK_TOK" ]; then
  printf 'header = "X-Hook-Token: %%s"\n' "$HOOK_TOK" | curl -sS --max-time 0.5 --connect-timeout 0.3 --noproxy '*' \
    --config - \
    -X POST "http://127.0.0.1:%d/api/agy/hook" \
    -H "Content-Type: application/json" \
    --data "$PAYLOAD" >/dev/null 2>&1 || true
else
  curl -sS --max-time 0.5 --connect-timeout 0.3 --noproxy '*' \
    -X POST "http://127.0.0.1:%d/api/agy/hook" \
    -H "Content-Type: application/json" \
    --data "$PAYLOAD" >/dev/null 2>&1 || true
fi
exit 0
`, escapePOSIXSingleQuote(tokPath), port, port)
	if err := atomicWriteFile(scriptPath, []byte(body)); err != nil {
		return err
	}
	return os.Chmod(scriptPath, 0700)
}

func isOurHookCommand(cmd string) bool {
	l := strings.ToLower(cmd)
	return strings.Contains(l, "iflyterm-hook.sh") || strings.Contains(l, "agy-wt-bridge.ps1")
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
