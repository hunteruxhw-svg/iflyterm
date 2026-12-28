package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	peerMaxMessageBytes = 8 * 1024
	peerHTTPTimeout     = 2500 * time.Millisecond
	peerClientHeaderKey = "X-IFlyTerm-Client"
	peerClientHeaderVal = "cli"
)

type localWebInfo struct {
	PID   uint32 `json:"pid"`
	Port  int    `json:"port"`
	Token string `json:"token"`
}

func discoverLocalWebInfo() (localWebInfo, bool) {
	return discoverLocalWebInfoFromDir(stateRootDirReadOnly())
}

func discoverLocalWebInfoFromDir(dir string) (localWebInfo, bool) {
	if dir == "" {
		return localWebInfo{}, false
	}
	raw, err := os.ReadFile(filepath.Join(dir, "web.json"))
	if err != nil {
		return localWebInfo{}, false
	}
	var meta localWebInfo
	if err := json.Unmarshal(raw, &meta); err != nil {
		return localWebInfo{}, false
	}
	if meta.Port <= 0 || meta.Port >= 65536 || meta.PID == 0 || !isProcessAlive(meta.PID) {
		return localWebInfo{}, false
	}
	meta.Token = strings.TrimSpace(meta.Token)
	return meta, true
}

// findGitWorktreeRoot walks upward from dir to locate the active Git worktree root
// (the directory containing a `.git` directory or `.git` worktree pointer file).
// Distinct `git worktree` checkouts intentionally return distinct roots because their
// working trees do not share file edit conflict boundaries.
func findGitWorktreeRoot(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	cur := filepath.Clean(abs)
	if resolved, rerr := filepath.EvalSymlinks(cur); rerr == nil && resolved != "" {
		cur = filepath.Clean(resolved)
	}
	if fi, err := os.Stat(cur); err == nil && !fi.IsDir() {
		cur = filepath.Dir(cur)
	}
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return normalizeWorktreePath(cur)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

func normalizeWorktreePath(p string) string {
	p = filepath.Clean(strings.TrimSpace(p))
	if p == "" {
		return ""
	}
	if runtime.GOOS == "windows" {
		return strings.ToLower(p)
	}
	return p
}

// peerShortCode returns the 4-char lowercase short identifier after stripping any provider prefix.
func peerShortCode(convID string) string {
	_, raw := splitConvID(strings.TrimSpace(convID))
	raw = strings.ToLower(strings.TrimSpace(raw))
	if len(raw) >= 4 {
		return raw[:4]
	}
	return raw
}

func parseEnvWTPID() uint32 {
	s := strings.TrimSpace(os.Getenv("IFLYTERM_WT_PID"))
	if s == "" {
		return 0
	}
	v, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0
	}
	return uint32(v)
}

func sanitizePeerMessage(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\n' || r == '\t' {
			b.WriteRune(r)
			continue
		}
		if r == 0 || r == 0x1b || r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func fetchPeerTabs(baseURL, token string, tabsOnly bool, timeout time.Duration) ([]AgyTabSummary, error) {
	if timeout <= 0 {
		timeout = peerHTTPTimeout
	}
	endpoint := strings.TrimRight(baseURL, "/") + "/api/agy/conversations"
	if tabsOnly {
		endpoint += "?tabs_only=1"
	}
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set(peerClientHeaderKey, peerClientHeaderVal)
	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil,
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("无法连接本机 iFlyTerm 守护服务")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("查询会话列表失败: HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Tabs []AgyTabSummary `json:"tabs"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("解析会话列表失败: %w", err)
	}
	return payload.Tabs, nil
}

func sendPeerMessageHTTP(baseURL, token string, targetPID uint32, targetConvID, sourceConvID, text string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	bodyMap := map[string]any{
		"pid":             targetPID,
		"conversation_id": targetConvID,
		"text":            text,
	}
	if strings.TrimSpace(sourceConvID) != "" {
		bodyMap["source_conversation_id"] = strings.TrimSpace(sourceConvID)
	}
	body, err := json.Marshal(bodyMap)
	if err != nil {
		return err
	}
	endpoint := strings.TrimRight(baseURL, "/") + "/api/agy/send"
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set(peerClientHeaderKey, peerClientHeaderVal)
	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil,
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("无法连接本机 iFlyTerm 守护服务")
	}
	defer resp.Body.Close()
	respRaw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(respRaw))
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return fmt.Errorf("投递协同消息失败: %s", msg)
	}
	return nil
}

func resolveSelfIdentity(tabs []AgyTabSummary, envWTPID uint32, envConvID string) (uint32, string) {
	selfPID := envWTPID
	selfConv := strings.TrimSpace(envConvID)
	if selfPID == 0 && selfConv != "" {
		for _, t := range tabs {
			if strings.EqualFold(strings.TrimSpace(t.ConversationID), selfConv) {
				selfPID = t.WTPID
				break
			}
		}
	}
	if selfConv == "" && selfPID != 0 {
		for _, t := range tabs {
			if t.WTPID == selfPID && strings.TrimSpace(t.ConversationID) != "" {
				selfConv = strings.TrimSpace(t.ConversationID)
				break
			}
		}
	}
	return selfPID, selfConv
}

func isSameSessionTab(t AgyTabSummary, selfPID uint32, selfConvID string) bool {
	if selfPID != 0 && t.WTPID == selfPID {
		return true
	}
	if selfConvID != "" && t.ConversationID != "" && strings.EqualFold(strings.TrimSpace(t.ConversationID), strings.TrimSpace(selfConvID)) {
		return true
	}
	return false
}

// matchPeerTarget resolves a target session by exact wt_pid, exact conversation_id,
// or unambiguous provider-stripped prefix (minimum 4 chars, optional leading '#').
func matchPeerTarget(tabs []AgyTabSummary, selector string) (*AgyTabSummary, []AgyTabSummary, error) {
	sel := strings.TrimSpace(selector)
	if sel == "" {
		return nil, nil, errors.New("缺少目标会话标识（wt_pid 或 conversation_id 短码）")
	}

	// 1. Exact numeric wt_pid match.
	if v, err := strconv.ParseUint(sel, 10, 32); err == nil && v > 0 {
		pid := uint32(v)
		for i := range tabs {
			if tabs[i].WTPID == pid {
				cp := tabs[i]
				return &cp, nil, nil
			}
		}
	}

	norm := strings.ToLower(strings.TrimPrefix(sel, "#"))
	if norm == "" {
		return nil, nil, errors.New("无效的目标会话标识")
	}

	// 2. Exact full conversation_id or exact raw UUID (provider-stripped) match.
	var exact []AgyTabSummary
	for _, t := range tabs {
		cid := strings.ToLower(strings.TrimSpace(t.ConversationID))
		if cid == "" {
			continue
		}
		_, raw := splitConvID(cid)
		if cid == norm || strings.ToLower(raw) == norm {
			exact = append(exact, t)
		}
	}
	if len(exact) == 1 {
		cp := exact[0]
		return &cp, nil, nil
	}
	if len(exact) > 1 {
		return nil, exact, fmt.Errorf("目标标识 %q 命中多个会话，请改用 wt_pid 精确指定", selector)
	}

	// 3. Prefix match on provider-stripped conversation ID (min 4 chars).
	if len(norm) < 4 {
		return nil, nil, fmt.Errorf("未找到匹配会话 %q（短码匹配至少需要 4 位字符，或请指定 wt_pid）", selector)
	}
	var prefixed []AgyTabSummary
	for _, t := range tabs {
		cid := strings.TrimSpace(t.ConversationID)
		if cid == "" {
			continue
		}
		_, raw := splitConvID(cid)
		if strings.HasPrefix(strings.ToLower(raw), norm) {
			prefixed = append(prefixed, t)
		}
	}
	if len(prefixed) == 1 {
		cp := prefixed[0]
		return &cp, nil, nil
	}
	if len(prefixed) > 1 {
		return nil, prefixed, fmt.Errorf("短码 %q 存在歧义（命中 %d 个会话），请改用 wt_pid 或更长前缀", selector, len(prefixed))
	}
	return nil, nil, fmt.Errorf("未找到活跃目标会话: %s", selector)
}

func filterSameWorktreePeers(tabs []AgyTabSummary, worktreeRoot string, selfPID uint32, selfConvID string) []AgyTabSummary {
	if worktreeRoot == "" {
		return nil
	}
	var out []AgyTabSummary
	for _, t := range tabs {
		if !t.HasAgy && strings.TrimSpace(t.ConversationID) == "" {
			continue
		}
		if isSameSessionTab(t, selfPID, selfConvID) {
			continue
		}
		if findGitWorktreeRoot(t.Cwd) == worktreeRoot {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].WTPID != out[j].WTPID {
			return out[i].WTPID < out[j].WTPID
		}
		return out[i].ConversationID < out[j].ConversationID
	})
	return out
}

func printPeerUsage() {
	fmt.Println(`用法:
  iflyterm peer list [--same-repo] [--json]                             列出活跃 Agent 会话（--same-repo 仅列同工作树并发会话）
  iflyterm peer send [--stdin] [--allow-self] <pid|short_id> "<消息>"   向指定会话发送协同消息（默认拒绝向自身发送）
  iflyterm peer status <pid|short_id> [--json]                          查询指定会话当前运行状态`)
}

func parsePeerSendArgs(args []string) (selector, msg string, useStdin, allowSelf, showHelp bool, err error) {
	i := 0
	// Parse flags strictly BEFORE positional <selector> (or until "--").
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		switch a {
		case "--stdin":
			useStdin = true
			i++
		case "--allow-self":
			allowSelf = true
			i++
		case "-h", "--help":
			return "", "", false, false, true, nil
		default:
			if strings.HasPrefix(a, "-") {
				return "", "", false, false, false, fmt.Errorf("未知参数: %s", a)
			}
			goto positional
		}
	}
positional:
	if i >= len(args) {
		return "", "", false, false, false, errors.New("用法: iflyterm peer send [--stdin] [--allow-self] <pid|short_id> \"<消息>\"")
	}
	selector = args[i]
	rest := args[i+1:]
	// Also allow "--stdin" / "--allow-self" right after <selector> when no message follows,
	// or "--" before a message starting with "-".
	for len(rest) > 0 && !useStdin {
		if rest[0] == "--" {
			rest = rest[1:]
			break
		}
		if rest[0] == "--stdin" && len(rest) == 1 {
			useStdin = true
			rest = nil
			break
		}
		if rest[0] == "--allow-self" && len(rest) >= 2 {
			allowSelf = true
			rest = rest[1:]
			continue
		}
		break
	}
	if !useStdin {
		if len(rest) == 0 {
			return "", "", false, false, false, errors.New("缺少消息内容（或请使用 --stdin 从标准输入读取）")
		}
		msg = strings.Join(rest, " ")
	}
	return selector, msg, useStdin, allowSelf, false, nil
}

func runPeerCLI(args []string) int {
	if len(args) == 0 {
		printPeerUsage()
		return 1
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	if sub == "-h" || sub == "--help" || sub == "help" {
		printPeerUsage()
		return 0
	}

	webInfo, ok := discoverLocalWebInfo()
	if !ok {
		fmt.Fprintln(os.Stderr, "未检测到运行中的本机 iFlyTerm 守护服务（web.json 不存在或对应进程已退出）。")
		return 1
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", webInfo.Port)
	envWTPID := parseEnvWTPID()
	envConvID := strings.TrimSpace(os.Getenv("ANTIGRAVITY_CONVERSATION_ID"))

	switch sub {
	case "list", "ls":
		sameRepo := false
		asJSON := false
		for _, a := range args[1:] {
			switch a {
			case "--same-repo":
				sameRepo = true
			case "--json":
				asJSON = true
			case "-h", "--help":
				printPeerUsage()
				return 0
			default:
				fmt.Fprintf(os.Stderr, "未知参数: %s\n", a)
				return 2
			}
		}
		tabs, err := fetchPeerTabs(baseURL, webInfo.Token, false, peerHTTPTimeout)
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		selfPID, selfConv := resolveSelfIdentity(tabs, envWTPID, envConvID)

		var filtered []AgyTabSummary
		if sameRepo {
			cwd, _ := os.Getwd()
			root := findGitWorktreeRoot(cwd)
			if root == "" {
				if asJSON {
					fmt.Println("[]")
				} else {
					fmt.Println("当前目录不在 Git 工作树内，无同仓库并发会话。")
				}
				return 0
			}
			filtered = filterSameWorktreePeers(tabs, root, selfPID, selfConv)
		} else {
			for _, t := range tabs {
				if !t.HasAgy && strings.TrimSpace(t.ConversationID) == "" {
					continue
				}
				filtered = append(filtered, t)
			}
			sort.Slice(filtered, func(i, j int) bool {
				return filtered[i].WTPID < filtered[j].WTPID
			})
		}

		type peerItem struct {
			WTPID          uint32 `json:"wt_pid"`
			ShortID        string `json:"short_id"`
			ConversationID string `json:"conversation_id"`
			RunState       string `json:"run_state"`
			Cwd            string `json:"cwd"`
			Title          string `json:"title"`
			IsSelf         bool   `json:"is_self"`
		}
		items := make([]peerItem, 0, len(filtered))
		for _, t := range filtered {
			items = append(items, peerItem{
				WTPID:          t.WTPID,
				ShortID:        peerShortCode(t.ConversationID),
				ConversationID: t.ConversationID,
				RunState:       t.RunState,
				Cwd:            t.Cwd,
				Title:          t.Title,
				IsSelf:         isSameSessionTab(t, selfPID, selfConv),
			})
		}
		if asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(items)
			return 0
		}
		if len(items) == 0 {
			if sameRepo {
				fmt.Println("当前 Git 工作树未检测到其他并发活跃会话。")
			} else {
				fmt.Println("未检测到活跃 Agent 会话。")
			}
			return 0
		}
		for _, it := range items {
			selfTag := ""
			if it.IsSelf {
				selfTag = " [self]"
			}
			code := it.ShortID
			if code != "" {
				code = "#" + code
			} else {
				code = "-"
			}
			fmt.Printf("wt_pid=%d  short=%s  state=%s  cwd=%s  title=%q%s\n",
				it.WTPID, code, it.RunState, it.Cwd, it.Title, selfTag)
		}
		return 0

	case "status":
		asJSON := false
		selector := ""
		for _, a := range args[1:] {
			switch a {
			case "--json":
				asJSON = true
			case "-h", "--help":
				printPeerUsage()
				return 0
			default:
				if strings.HasPrefix(a, "-") {
					fmt.Fprintf(os.Stderr, "未知参数: %s\n", a)
					return 2
				}
				if selector == "" {
					selector = a
				}
			}
		}
		if selector == "" {
			fmt.Fprintln(os.Stderr, "用法: iflyterm peer status <pid|short_id> [--json]")
			return 2
		}
		tabs, err := fetchPeerTabs(baseURL, webInfo.Token, false, peerHTTPTimeout)
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		target, cands, merr := matchPeerTarget(tabs, selector)
		if merr != nil {
			fmt.Fprintln(os.Stderr, merr.Error())
			printPeerCandidates(os.Stderr, cands)
			return 1
		}
		out := map[string]any{
			"wt_pid":          target.WTPID,
			"short_id":        peerShortCode(target.ConversationID),
			"conversation_id": target.ConversationID,
			"run_state":       target.RunState,
			"cwd":             target.Cwd,
			"title":           target.Title,
		}
		if asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(out)
			return 0
		}
		fmt.Printf("wt_pid=%d  short=#%s  state=%s  cwd=%s  title=%q\n",
			target.WTPID, peerShortCode(target.ConversationID), target.RunState, target.Cwd, target.Title)
		return 0

	case "send":
		selector, rawMsg, useStdin, allowSelf, showHelp, perr := parsePeerSendArgs(args[1:])
		if showHelp {
			printPeerUsage()
			return 0
		}
		if perr != nil {
			fmt.Fprintln(os.Stderr, perr.Error())
			return 2
		}
		if useStdin {
			buf, err := io.ReadAll(io.LimitReader(os.Stdin, peerMaxMessageBytes+1))
			if err != nil {
				fmt.Fprintf(os.Stderr, "读取标准输入失败: %v\n", err)
				return 1
			}
			if len(buf) > peerMaxMessageBytes {
				fmt.Fprintf(os.Stderr, "消息超过单次发送上限 (%d bytes)\n", peerMaxMessageBytes)
				return 1
			}
			rawMsg = string(buf)
		} else if len(rawMsg) > peerMaxMessageBytes {
			fmt.Fprintf(os.Stderr, "消息超过单次发送上限 (%d bytes)\n", peerMaxMessageBytes)
			return 1
		}
		cleanMsg := sanitizePeerMessage(rawMsg)
		if cleanMsg == "" {
			fmt.Fprintln(os.Stderr, "消息内容为空（控制字符已过滤）")
			return 1
		}

		tabs, err := fetchPeerTabs(baseURL, webInfo.Token, false, peerHTTPTimeout)
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		selfPID, selfConv := resolveSelfIdentity(tabs, envWTPID, envConvID)
		target, cands, merr := matchPeerTarget(tabs, selector)
		if merr != nil {
			fmt.Fprintln(os.Stderr, merr.Error())
			printPeerCandidates(os.Stderr, cands)
			return 1
		}
		if !allowSelf && isSameSessionTab(*target, selfPID, selfConv) {
			fmt.Fprintln(os.Stderr, "已拒绝向当前自身会话发送协同消息（如需强制发送请加 --allow-self）。")
			return 1
		}
		if err := sendPeerMessageHTTP(baseURL, webInfo.Token, target.WTPID, target.ConversationID, selfConv, cleanMsg, 10*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		fmt.Printf("ok wt_pid=%d short=#%s\n", target.WTPID, peerShortCode(target.ConversationID))
		return 0

	default:
		fmt.Fprintf(os.Stderr, "未知 peer 子命令: %s\n", sub)
		printPeerUsage()
		return 2
	}
}

func printPeerCandidates(w io.Writer, cands []AgyTabSummary) {
	for _, c := range cands {
		fmt.Fprintf(w, "  候选: wt_pid=%d  short=#%s  state=%s  title=%q\n",
			c.WTPID, peerShortCode(c.ConversationID), c.RunState, c.Title)
	}
}
