package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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

const (
	maxHookStdinBytes      = 256 * 1024
	hookPeerQueryTimeout   = 300 * time.Millisecond
	collabStateMaxAge      = 24 * time.Hour
	agyHookEntryName       = "iflyterm"
)

var (
	hookConvIDCamelFallbackRe = regexp.MustCompile(`"conversationId"\s*:\s*"([^"\\]+)"`)
	hookConvIDFallbackRe      = regexp.MustCompile(`"conversation_id"\s*:\s*"([^"\\]+)"`)
	hookSessionIDFallbackRe   = regexp.MustCompile(`"session_id"\s*:\s*"([^"\\]+)"`)
)

// runHookCLI installs, removes, or triggers Antigravity / Claude CLI lifecycle hooks.
func runHookCLI(args []string) int {
	if len(args) == 0 {
		fmt.Println("用法: iflyterm hook install|uninstall|notify [--cli agy|claude] [--port 7681] [--event PreToolUse]")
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
	agyLegacyDir := filepath.Join(home, ".gemini", "antigravity-cli")
	agyLegacyHooksPath := filepath.Join(agyLegacyDir, "hooks.json")
	agyConfigDir := filepath.Join(home, ".gemini", "config")
	agyHooksPath := filepath.Join(agyConfigDir, "hooks.json")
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
	// Keep all trailing flags free of quotes/spaces for Windows cmd /c safety.
	buildCmdPrefix := func(cliKind string) string {
		if runtime.GOOS == "windows" {
			return fmt.Sprintf(`"%s" hook notify --cli %s --port %d --event `, exePath, cliKind, port)
		}
		return fmt.Sprintf("'%s' hook notify --cli %s --port %d --event ", escapePOSIXSingleQuote(exePath), cliKind, port)
	}

	isDir := func(p string) bool {
		fi, err := os.Stat(p)
		return err == nil && fi.IsDir()
	}

	switch sub {
	case "install":
		hasAgy := isDir(agyLegacyDir) || isDir(agyConfigDir)
		hasClaude := isDir(claudeDir)
		if !hasAgy && !hasClaude {
			fmt.Printf("未检测到 Antigravity CLI (%s / %s) 或 Claude Code (%s) 目录，跳过 Hook 安装。\n", agyConfigDir, agyLegacyDir, claudeDir)
			return 0
		}
		if hasAgy {
			if err := os.MkdirAll(agyConfigDir, 0700); err != nil {
				fmt.Fprintf(os.Stderr, "创建 Antigravity 配置目录 (%s) 失败: %v\n", agyConfigDir, err)
				return 1
			}
			if err := mergeAgyHooksJSON(agyHooksPath, buildCmdPrefix("agy"), true); err != nil {
				fmt.Fprintf(os.Stderr, "更新 Antigravity CLI (%s) 失败: %v\n", agyHooksPath, err)
				return 1
			}
			// Clean any legacy iFlyTerm hooks previously written under ~/.gemini/antigravity-cli/hooks.json.
			if _, err := os.Stat(agyLegacyHooksPath); err == nil {
				_ = mergeHooksJSON(agyLegacyHooksPath, "", false)
			}
			fmt.Printf("已为 Antigravity CLI 安装 Hook: %s\n", agyHooksPath)
		}
		if hasClaude {
			if err := mergeHooksJSON(claudeSettingsPath, buildCmdPrefix("claude"), true); err != nil {
				fmt.Fprintf(os.Stderr, "更新 Claude Code (%s) 失败: %v\n", claudeSettingsPath, err)
				return 1
			}
			fmt.Printf("已为 Claude Code 安装 Hook: %s\n", claudeSettingsPath)
		}
		for _, lp := range legacyScriptPaths {
			_ = os.Remove(lp)
		}
		return 0

	case "uninstall":
		if _, err := os.Stat(agyHooksPath); err == nil {
			if err := mergeAgyHooksJSON(agyHooksPath, "", false); err != nil {
				fmt.Fprintf(os.Stderr, "清理 Antigravity CLI (%s) 失败: %v\n", agyHooksPath, err)
				return 1
			}
		}
		if _, err := os.Stat(agyLegacyHooksPath); err == nil {
			_ = mergeHooksJSON(agyLegacyHooksPath, "", false)
		}
		if _, err := os.Stat(claudeSettingsPath); err == nil {
			if err := mergeHooksJSON(claudeSettingsPath, "", false); err != nil {
				fmt.Fprintf(os.Stderr, "清理 Claude Code (%s) 失败: %v\n", claudeSettingsPath, err)
				return 1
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

type hookStdinInfo struct {
	ConvID           string
	InvocationNum    int
	ParsedJSON       bool
	Cwd              string
	WorkspacePath    string
	DetectedCLI      string // "agy" | "claude" | ""
	NotificationType string // Claude Code Notification hook notification_type (e.g. "permission_prompt", "elicitation_dialog")
}

func resolveHookConvAndCLI(cliFlag, envAgyConvID string, info hookStdinInfo) (convID, cliKind string) {
	cliKind = strings.ToLower(strings.TrimSpace(cliFlag))
	if cliKind == "" {
		if info.DetectedCLI != "" {
			cliKind = info.DetectedCLI
		} else if strings.TrimSpace(envAgyConvID) != "" {
			cliKind = "agy"
		}
	}
	if cliKind == "claude" {
		// Never let an inherited ANTIGRAVITY_CONVERSATION_ID hijack a Claude Code subshell hook.
		return strings.TrimSpace(info.ConvID), cliKind
	}
	if cid := strings.TrimSpace(info.ConvID); cid != "" {
		return cid, cliKind
	}
	return strings.TrimSpace(envAgyConvID), cliKind
}

// runHookNotify reports the current CLI conversation lifecycle event to the local daemon
// in a single fast native Go process (~15ms), optionally emits dynamic collaboration context
// on SessionStart / PreInvocation(0) / UserPromptSubmit, and always exits 0 (fail-open).
func runHookNotify(args []string) int {
	event := "PreToolUse"
	cliFlag := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--port", "-p":
			// Accepted for backward compatibility with existing hook commands; live daemon port
			// is always resolved via discoverLocalWebPort() so stopped daemons never stall or leak tokens.
			if i+1 < len(args) {
				i++
			}
		case "--event", "-e":
			if i+1 < len(args) {
				if ev := strings.TrimSpace(args[i+1]); ev != "" {
					event = ev
				}
				i++
			}
		case "--cli":
			if i+1 < len(args) {
				cliFlag = strings.ToLower(strings.TrimSpace(args[i+1]))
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

	info := parseHookStdin(os.Stdin)
	convID, cliKind := resolveHookConvAndCLI(cliFlag, os.Getenv("ANTIGRAVITY_CONVERSATION_ID"), info)

	wtPID := parseEnvWTPID()
	notifyPort := discoverLocalWebPort()

	if isValidConvID(convID) && notifyPort > 0 {
		tokPath := filepath.Join(stateRootDirReadOnly(), "hook-token")
		hookTok := ""
		if raw, err := os.ReadFile(tokPath); err == nil {
			hookTok = strings.TrimSpace(string(raw))
		}
		_ = postHookNotificationWithMeta(
			fmt.Sprintf("http://127.0.0.1:%d/api/agy/hook", notifyPort),
			hookTok,
			wtPID,
			uint32(os.Getpid()),
			convID,
			event,
			info.NotificationType,
		)
	}

	maybeEmitHookCollabContext(os.Stdout, cliKind, event, wtPID, convID, info)
	return 0
}

func parseHookStdin(stdin *os.File) hookStdinInfo {
	if stdin == nil {
		return hookStdinInfo{}
	}
	fi, err := stdin.Stat()
	if err != nil || (fi.Mode()&os.ModeCharDevice) != 0 {
		return hookStdinInfo{}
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
		return hookStdinInfo{}
	}
	return parseHookStdinBytes(raw)
}

func parseHookStdinBytes(raw []byte) hookStdinInfo {
	if len(bytes.TrimSpace(raw)) == 0 {
		return hookStdinInfo{}
	}
	var payload struct {
		ConversationIDCamel string   `json:"conversationId"`
		ConversationIDSnake string   `json:"conversation_id"`
		SessionID           string   `json:"session_id"`
		InvocationNum       int      `json:"invocationNum"`
		Cwd                 string   `json:"cwd"`
		WorkspacePaths      []string `json:"workspacePaths"`
		NotificationType    string   `json:"notification_type"`
	}
	if err := json.Unmarshal(raw, &payload); err == nil {
		out := hookStdinInfo{
			ParsedJSON:       true,
			InvocationNum:    payload.InvocationNum,
			Cwd:              strings.TrimSpace(payload.Cwd),
			NotificationType: strings.TrimSpace(payload.NotificationType),
		}
		if len(payload.WorkspacePaths) > 0 {
			out.WorkspacePath = strings.TrimSpace(payload.WorkspacePaths[0])
		}
		switch {
		case strings.TrimSpace(payload.ConversationIDCamel) != "":
			out.ConvID = strings.TrimSpace(payload.ConversationIDCamel)
			out.DetectedCLI = "agy"
		case strings.TrimSpace(payload.ConversationIDSnake) != "":
			out.ConvID = strings.TrimSpace(payload.ConversationIDSnake)
		case strings.TrimSpace(payload.SessionID) != "":
			out.ConvID = "claude:" + strings.TrimSpace(payload.SessionID)
			out.DetectedCLI = "claude"
		}
		return out
	}

	// Fallback for massive PreToolUse payloads truncated at maxHookStdinBytes:
	// session_id / conversation_id / conversationId appear near the start of JSON stdin.
	// Restrict to the first 2KB and pick whichever valid field appears earliest so a nested
	// tool_input "conversation_id" cannot hijack the top-level identifier.
	scan := raw
	if len(scan) > 2048 {
		scan = scan[:2048]
	}
	type matchCand struct {
		pos int
		val string
		cli string
	}
	best := matchCand{pos: -1}
	consider := func(re *regexp.Regexp, prefix, cli string) {
		idx := re.FindSubmatchIndex(scan)
		if len(idx) != 4 {
			return
		}
		v := strings.TrimSpace(string(scan[idx[2]:idx[3]]))
		if v == "" {
			return
		}
		if best.pos < 0 || idx[0] < best.pos {
			best = matchCand{pos: idx[0], val: prefix + v, cli: cli}
		}
	}
	consider(hookConvIDCamelFallbackRe, "", "agy")
	consider(hookConvIDFallbackRe, "", "")
	consider(hookSessionIDFallbackRe, "claude:", "claude")
	if best.pos >= 0 {
		return hookStdinInfo{ConvID: best.val, DetectedCLI: best.cli}
	}
	return hookStdinInfo{}
}

// extractHookConvID keeps compatibility with existing unit tests and callers.
func extractHookConvID(envConvID string, stdin *os.File) string {
	if s := strings.TrimSpace(envConvID); s != "" {
		return s
	}
	return parseHookStdin(stdin).ConvID
}

func buildCollabSessionStartPrompt(wtPID uint32, shortCode string) string {
	selfDesc := fmt.Sprintf("wt_pid=%d", wtPID)
	if shortCode != "" {
		selfDesc += fmt.Sprintf(", short=#%s", shortCode)
	}
	return fmt.Sprintf(`[iFlyTerm Multi-Session Collaboration]
当前会话运行于 iFlyTerm 托管终端（%s），支持通过原生 CLI 与同机其他活跃会话协同：
- 查询同工作树并发会话：iflyterm peer list --same-repo
- 向指定会话发送消息：iflyterm peer send [--req <id> --kind req|ack|ping|done] <pid|short_id> "<内容>"
- 查询目标会话/请求状态：iflyterm peer status <pid|short_id> / iflyterm peer req status <req_id>

并发工作区隔离规范：
1. 若检测到当前 Git 工作区存在非本会话产生的未提交改动、文件变更或新提交，应立即暂停对重叠文件的写入，严禁覆盖他人改动或使用 git add -A。
2. 主动执行 iflyterm peer list --same-repo 定位并发会话，通过 iflyterm peer send 携带请求编号 [REQ-<4位短码>-<序号>] 协商文件所有权与分工；接收方须在回执与结论中原样保留该编号（[ACK REQ-...] / [DONE REQ-...]）。
3. 协商完成后仅修改各自负责的文件，提交时使用精确路径 git add <files>；追问前请先通过 iflyterm peer req status <req_id> 检查状态，终态 DONE 通知由服务端自动结单，无需回复自然语言二次确认。`, selfDesc)
}

func buildWorkspacePeerNotice(peers []AgyTabSummary) string {
	parts := make([]string, 0, len(peers))
	for _, p := range peers {
		code := peerShortCode(p.ConversationID)
		if code != "" {
			code = "#" + code
		} else {
			code = fmt.Sprintf("pid:%d", p.WTPID)
		}
		state := p.RunState
		if state == "" {
			state = "idle"
		}
		title := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(p.Title, "\r", " "), "\n", " "))
		if len([]rune(title)) > 36 {
			title = string([]rune(title)[:36]) + "…"
		}
		if title != "" {
			parts = append(parts, fmt.Sprintf("%s (wt_pid=%d, state=%s, title=%q)", code, p.WTPID, state, title))
		} else {
			parts = append(parts, fmt.Sprintf("%s (wt_pid=%d, state=%s)", code, p.WTPID, state))
		}
	}
	firstTarget := fmt.Sprintf("%d", peers[0].WTPID)
	return fmt.Sprintf("[iFlyTerm Workspace Notice] 检测到当前 Git 工作树存在并发活跃会话：%s。在修改共享文件或执行 git commit 前，请先通过 iflyterm peer send %s 确认文件边界。",
		strings.Join(parts, "；"), firstTarget)
}

func buildPeerSetSignature(peers []AgyTabSummary) string {
	if len(peers) == 0 {
		return ""
	}
	parts := make([]string, 0, len(peers))
	for _, p := range peers {
		parts = append(parts, fmt.Sprintf("%d:%s", p.WTPID, strings.TrimSpace(p.ConversationID)))
	}
	return strings.Join(parts, "|")
}

func collabStateFilePath(stateDir, convID string, wtPID uint32) string {
	key := strings.TrimSpace(convID)
	if key == "" {
		key = fmt.Sprintf("wt-%d", wtPID)
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(stateDir, "collab-state", hex.EncodeToString(sum[:12])+".json")
}

func loadAndPruneCollabSignature(stateDir, convID string, wtPID uint32, now time.Time) (string, string) {
	dir := filepath.Join(stateDir, "collab-state")
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > collabStateMaxAge {
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
	path := collabStateFilePath(stateDir, convID, wtPID)
	raw, err := os.ReadFile(path)
	if err != nil {
		return path, ""
	}
	var st struct {
		Signature string `json:"signature"`
	}
	if json.Unmarshal(raw, &st) != nil {
		return path, ""
	}
	return path, st.Signature
}

func saveCollabSignature(path, sig string, now time.Time) {
	if sig == "" {
		_ = os.Remove(path)
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return
	}
	raw, err := json.Marshal(map[string]any{
		"signature":  sig,
		"updated_at": now.Unix(),
	})
	if err != nil {
		return
	}
	_ = atomicWriteFile(path, raw)
}

func writeHookInjectJSON(w io.Writer, cliKind, event, msg string) {
	if w == nil || strings.TrimSpace(msg) == "" {
		return
	}
	switch cliKind {
	case "agy":
		out := map[string]any{
			"injectSteps": []any{
				map[string]any{
					"systemMessage": map[string]any{
						"systemMessage": msg,
					},
				},
			},
		}
		if b, err := json.Marshal(out); err == nil {
			_, _ = w.Write(append(b, '\n'))
		}
	case "claude":
		evName := event
		if strings.EqualFold(event, "sessionstart") {
			evName = "SessionStart"
		} else if strings.EqualFold(event, "userpromptsubmit") {
			evName = "UserPromptSubmit"
		}
		out := map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":     evName,
				"additionalContext": msg,
			},
		}
		if b, err := json.Marshal(out); err == nil {
			_, _ = w.Write(append(b, '\n'))
		}
	}
}

func maybeEmitHookCollabContext(w io.Writer, cliKind, event string, wtPID uint32, convID string, info hookStdinInfo) {
	if wtPID == 0 || (cliKind != "agy" && cliKind != "claude") {
		return
	}
	if strings.TrimSpace(os.Getenv("IFLYTERM_COLLAB_PROMPT")) == "0" {
		return
	}
	evLower := strings.ToLower(strings.TrimSpace(event))
	switch evLower {
	case "sessionstart", "session_start":
		// Pure local static context injection: zero network calls on startup.
		msg := buildCollabSessionStartPrompt(wtPID, peerShortCode(convID))
		writeHookInjectJSON(w, cliKind, "SessionStart", msg)
		return

	case "preinvocation":
		if cliKind != "agy" || !info.ParsedJSON || info.InvocationNum != 0 {
			return
		}
	case "userpromptsubmit":
		if cliKind != "claude" {
			return
		}
	default:
		// Never emit injectSteps on Stop / PreToolUse / unknown events.
		return
	}

	workDir := info.Cwd
	if workDir == "" {
		workDir = info.WorkspacePath
	}
	if workDir == "" {
		workDir, _ = os.Getwd()
	}
	worktreeRoot := findGitWorktreeRoot(workDir)
	if worktreeRoot == "" {
		return
	}
	webInfo, ok := discoverLocalWebInfo()
	if !ok {
		return
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", webInfo.Port)
	tabs, err := fetchPeerTabs(baseURL, webInfo.Token, true, hookPeerQueryTimeout)
	if err != nil {
		return
	}
	emitWorkspacePeerNoticeIfChanged(w, cliKind, event, stateRootDir(), worktreeRoot, wtPID, convID, tabs, time.Now())
}

func emitWorkspacePeerNoticeIfChanged(
	w io.Writer,
	cliKind, event, stateDir, worktreeRoot string,
	wtPID uint32,
	convID string,
	tabs []AgyTabSummary,
	now time.Time,
) {
	peers := filterSameWorktreePeers(tabs, worktreeRoot, wtPID, convID)
	sig := buildPeerSetSignature(peers)
	statePath, prevSig := loadAndPruneCollabSignature(stateDir, convID, wtPID, now)
	if len(peers) == 0 {
		if prevSig != "" {
			saveCollabSignature(statePath, "", now)
		}
		return
	}
	if sig == prevSig {
		return
	}
	saveCollabSignature(statePath, sig, now)
	writeHookInjectJSON(w, cliKind, event, buildWorkspacePeerNotice(peers))
}

func postHookNotification(endpoint, hookTok string, wtPID, agyPID uint32, convID, event string) error {
	return postHookNotificationWithMeta(endpoint, hookTok, wtPID, agyPID, convID, event, "")
}

func postHookNotificationWithMeta(endpoint, hookTok string, wtPID, agyPID uint32, convID, event, notificationType string) error {
	payload := map[string]any{
		"wt_pid":          wtPID,
		"agy_pid":         agyPID,
		"conversation_id": convID,
		"event":           event,
	}
	if nt := strings.TrimSpace(notificationType); nt != "" {
		payload["notification_type"] = nt
	}
	body, err := json.Marshal(payload)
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

// mergeAgyHooksJSON manages the named "iflyterm" entry inside Antigravity CLI's
// ~/.gemini/config/hooks.json (top-level named objects; SessionStart/PreInvocation/Stop
// use flat handler arrays, PreToolUse uses matcher+hooks groups).
func mergeAgyHooksJSON(hooksPath, cmdPrefix string, install bool) error {
	root := make(map[string]any)
	raw, err := os.ReadFile(hooksPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("读取现有 Antigravity hooks.json 失败: %w", err)
		}
	} else {
		raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
		if len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, &root); err != nil {
				return fmt.Errorf("解析现有 Antigravity hooks.json 失败: %w", err)
			}
			if root == nil {
				root = make(map[string]any)
			}
		}
	}
	if install {
		flatHandler := func(ev string) []any {
			return []any{
				map[string]any{
					"type":    "command",
					"command": cmdPrefix + ev,
					"timeout": 3,
				},
			}
		}
		root[agyHookEntryName] = map[string]any{
			"enabled":       true,
			"SessionStart":  flatHandler("SessionStart"),
			"PreInvocation": flatHandler("PreInvocation"),
			"PreToolUse": []any{
				map[string]any{
					"matcher": ".*",
					"hooks":   flatHandler("PreToolUse"),
				},
			},
			"Stop": flatHandler("Stop"),
		}
	} else {
		delete(root, agyHookEntryName)
	}

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(hooksPath, append(out, '\n'))
}

// mergeHooksJSON manages Claude Code (~/.claude/settings.json) and legacy hooks.json entries
// using the {"hooks": {"Event": [{"matcher": "", "hooks": [...]}]}} structure.
func mergeHooksJSON(hooksPath, cmdPrefix string, install bool) error {
	root := make(map[string]any)
	raw, err := os.ReadFile(hooksPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("读取现有 hooks.json 失败: %w", err)
		}
	} else {
		raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
		if len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, &root); err != nil {
				return fmt.Errorf("解析现有 hooks.json 失败: %w", err)
			}
			if root == nil {
				root = make(map[string]any)
			}
		}
	}
	hooksMap, ok := root["hooks"].(map[string]any)
	if !ok || hooksMap == nil {
		if !install {
			return nil
		}
		hooksMap = make(map[string]any)
		root["hooks"] = hooksMap
	}

	events := []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure", "PermissionRequest", "Notification", "Stop"}
	if !install {
		seen := make(map[string]bool, len(events)+len(hooksMap))
		for _, ev := range events {
			seen[ev] = true
		}
		for ev := range hooksMap {
			if !seen[ev] {
				events = append(events, ev)
				seen[ev] = true
			}
		}
	}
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
			innerHooks, hasInner := m["hooks"].([]any)
			if !hasInner {
				filtered = append(filtered, entry)
				continue
			}
			var keptInner []any
			for _, ih := range innerHooks {
				ihm, ok := ih.(map[string]any)
				if !ok {
					keptInner = append(keptInner, ih)
					continue
				}
				if c, _ := ihm["command"].(string); !isOurHookCommand(c) {
					keptInner = append(keptInner, ih)
				}
			}
			if len(keptInner) > 0 {
				cp := make(map[string]any, len(m))
				for k, v := range m {
					cp[k] = v
				}
				cp["hooks"] = keptInner
				filtered = append(filtered, cp)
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
