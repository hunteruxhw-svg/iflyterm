package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// AgyChatTool represents one tool call and its folded result inside a chat item.
type AgyChatTool struct {
	Name          string `json:"name"`
	Summary       string `json:"summary,omitempty"`
	ArgsPreview   string `json:"args_preview,omitempty"`
	OutputPreview string `json:"output_preview,omitempty"`
	ExitCode      *int   `json:"exit_code,omitempty"`
	Status        string `json:"status"` // "running" | "done" | "error"
}

// AgyQuestion represents one structured question inside an ask_question tool call.
type AgyQuestion struct {
	Question      string   `json:"question"`
	IsMultiSelect bool     `json:"is_multi_select"`
	Options       []string `json:"options"`
}

// AgyPendingQuestion represents an active ask_question waiting for user input.
type AgyPendingQuestion struct {
	Seq       int           `json:"seq"`
	ID        string        `json:"id"`
	Questions []AgyQuestion `json:"questions"`
}

// AgyChatItem is a normalized chat message rendered in the mobile/web Chat UI.
type AgyChatItem struct {
	Seq       int           `json:"seq"`
	ID        string        `json:"id"`
	Role      string        `json:"role"` // "user" | "assistant" | "tool" | "system"
	Content   string        `json:"content,omitempty"`
	Thinking  string        `json:"thinking,omitempty"`
	Status    string        `json:"status"` // "done" | "running" | "error"
	CreatedAt string        `json:"created_at,omitempty"`
	Model     string        `json:"model,omitempty"`
	Tools     []AgyChatTool `json:"tools,omitempty"`
	Questions []AgyQuestion `json:"questions,omitempty"`
}

// AgyTabSummary describes a live wt-mirror tab and its detected AI CLI child process.
type AgyTabSummary struct {
	WTPID          uint32 `json:"wt_pid"`
	AgyPID         uint32 `json:"agy_pid,omitempty"`
	HasAgy         bool   `json:"has_agy"`
	Provider       string `json:"provider,omitempty"` // "agy" | "claude" | "codex" | "pi"
	Title          string `json:"title"`
	Cwd            string `json:"cwd"`
	ConversationID string `json:"conversation_id,omitempty"`
	BindSource     string `json:"bind_source,omitempty"` // "hook" | "manual" | "cmdline" | "auto"
	RunState       string `json:"run_state"`             // "idle" | "running"
	Preview        string `json:"preview,omitempty"`
	UpdatedAt      string `json:"updated_at,omitempty"`
}

// AgyConversationSummary describes a conversation found across Agy / Claude / Codex / pi.
type AgyConversationSummary struct {
	ConversationID string `json:"conversation_id"`
	Provider       string `json:"provider,omitempty"` // "agy" | "claude" | "codex" | "pi"
	Title          string `json:"title"`
	Preview        string `json:"preview,omitempty"`
	UpdatedAt      string `json:"updated_at"`
	MessageCount   int    `json:"message_count"`
	BoundPID       uint32 `json:"bound_pid,omitempty"`
	RunState       string `json:"run_state"` // "idle" | "running"
}

type agyBinding struct {
	WTPID          uint32    `json:"wt_pid"`
	AgyPID         uint32    `json:"agy_pid,omitempty"`
	AgentPID       uint32    `json:"agent_pid,omitempty"`
	ConversationID string    `json:"conversation_id"`
	Source         string    `json:"source"` // "hook" | "manual" | "cmdline" | "clear"
	RunState       string    `json:"run_state,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
	Cleared        bool      `json:"cleared,omitempty"`
	PrevConvID     string    `json:"prev_conversation_id,omitempty"`
	ClearedAt      time.Time `json:"cleared_at,omitempty"`
}

type cachedMeta struct {
	size    int64
	modNano int64
	summary AgyConversationSummary
}

type cachedTranscript struct {
	size     int64
	modNano  int64
	items    []AgyChatItem
	runState string
	lastSeq  int
	title    string
	accessed time.Time
}

type agyManager struct {
	mu              sync.RWMutex
	bindingsByWT    map[uint32]agyBinding // wt_pid -> binding
	liveTitleByWT   map[uint32]string     // wt_pid -> latest live OSC title
	cmdCache        map[uint32]string     // agy_pid -> cmdline
	cmdCacheAt      time.Time
	lastFreshScanAt map[uint32]time.Time
	metaCache       map[string]cachedMeta
	transcriptCache map[string]cachedTranscript
	subscribers     map[chan struct{}]struct{}
}

func newAgyManager() *agyManager {
	m := &agyManager{
		bindingsByWT:    make(map[uint32]agyBinding),
		liveTitleByWT:   make(map[uint32]string),
		cmdCache:        make(map[uint32]string),
		lastFreshScanAt: make(map[uint32]time.Time),
		metaCache:       make(map[string]cachedMeta),
		transcriptCache: make(map[string]cachedTranscript),
		subscribers:     make(map[chan struct{}]struct{}),
	}
	m.loadBindings()
	return m
}

func isRunningTitle(title string) bool {
	t := strings.TrimSpace(title)
	if t == "" {
		return false
	}
	for _, prefix := range []string{"⟳", "⏳", "🔄", "⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏", "◐", "◓", "◑", "◒"} {
		if strings.HasPrefix(t, prefix) {
			return true
		}
	}
	return false
}

func isIdleTitle(title string) bool {
	t := strings.TrimSpace(title)
	return strings.HasPrefix(t, "✦")
}

func (m *agyManager) liveTitle(wtPID uint32, getCachedTitle func(uint32) string) string {
	if wtPID == 0 {
		return ""
	}
	if getCachedTitle != nil {
		if t := strings.TrimSpace(getCachedTitle(wtPID)); t != "" {
			return t
		}
	}
	m.mu.RLock()
	t := m.liveTitleByWT[wtPID]
	m.mu.RUnlock()
	return t
}

func agyBrainDir() string {
	if envDir := strings.TrimSpace(os.Getenv("ANTIGRAVITY_APP_DATA_DIR")); envDir != "" {
		return filepath.Join(filepath.FromSlash(envDir), "brain")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".gemini", "antigravity-cli", "brain")
}

func agyTranscriptPath(convID string) string {
	return filepath.Join(agyBrainDir(), convID, ".system_generated", "logs", "transcript.jsonl")
}

var validConvIDRe = regexp.MustCompile(`^[a-fA-F0-9-]{8,64}$`)

func isValidConvID(id string) bool {
	return isValidMultiConvID(id)
}

func (m *agyManager) bindingsFile() string {
	return filepath.Join(stateRootDir(), "agy-bindings.json")
}

func (m *agyManager) loadBindings() {
	raw, err := os.ReadFile(m.bindingsFile())
	if err != nil {
		return
	}
	var list []agyBinding
	if json.Unmarshal(raw, &list) != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, b := range list {
		if b.WTPID != 0 && isValidConvID(b.ConversationID) {
			m.bindingsByWT[b.WTPID] = b
		}
	}
}

func (m *agyManager) saveBindingsLocked() {
	list := make([]agyBinding, 0, len(m.bindingsByWT))
	for _, b := range m.bindingsByWT {
		if b.Cleared || !isValidConvID(b.ConversationID) {
			continue
		}
		list = append(list, b)
	}
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(m.bindingsFile(), data, 0600)
}

func (m *agyManager) notify() {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for ch := range m.subscribers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (m *agyManager) subscribe() (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	m.mu.Lock()
	m.subscribers[ch] = struct{}{}
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		delete(m.subscribers, ch)
		m.mu.Unlock()
	}
}

func (m *agyManager) setBinding(b agyBinding) {
	if b.WTPID == 0 || !isValidConvID(b.ConversationID) {
		return
	}
	if b.UpdatedAt.IsZero() {
		b.UpdatedAt = time.Now()
	}
	m.mu.Lock()
	// Ensure one conversation isn't stale-bound to another dead/older WT tab if newly bound via hook/manual.
	for pid, existing := range m.bindingsByWT {
		if pid != b.WTPID && existing.ConversationID == b.ConversationID {
			delete(m.bindingsByWT, pid)
		}
	}
	if prev, ok := m.bindingsByWT[b.WTPID]; ok {
		if b.AgyPID == 0 {
			b.AgyPID = prev.AgyPID
		}
		if b.AgentPID == 0 && prev.ConversationID == b.ConversationID {
			b.AgentPID = prev.AgentPID
		}
		if b.RunState == "" && prev.ConversationID == b.ConversationID {
			b.RunState = prev.RunState
		}
	}
	m.bindingsByWT[b.WTPID] = b
	delete(m.lastFreshScanAt, b.WTPID)
	m.saveBindingsLocked()
	m.mu.Unlock()
	m.notify()
}

// bindIfStillCleared atomically binds a freshly discovered conversation only if the tab
// is still in the exact same cleared state and no other tab has claimed the conversation.
func (m *agyManager) bindIfStillCleared(wtPID uint32, expectedClearedAt time.Time, b agyBinding) bool {
	if wtPID == 0 || !isValidConvID(b.ConversationID) {
		return false
	}
	m.mu.Lock()
	cur, ok := m.bindingsByWT[wtPID]
	if !ok || !cur.Cleared || !cur.ClearedAt.Equal(expectedClearedAt) {
		m.mu.Unlock()
		return false
	}
	for pid, existing := range m.bindingsByWT {
		if pid != wtPID && !existing.Cleared && existing.ConversationID == b.ConversationID {
			m.mu.Unlock()
			return false
		}
	}
	b.WTPID = wtPID
	b.Cleared = false
	b.PrevConvID = ""
	b.ClearedAt = time.Time{}
	if b.AgyPID == 0 {
		b.AgyPID = cur.AgyPID
	}
	if b.AgentPID == 0 {
		b.AgentPID = cur.AgentPID
	}
	m.bindingsByWT[wtPID] = b
	delete(m.lastFreshScanAt, wtPID)
	m.saveBindingsLocked()
	m.mu.Unlock()
	m.notify()
	return true
}

// isResetConversationCommand reports whether a submitted CLI command starts a fresh conversation.
func isResetConversationCommand(line string) bool {
	s := strings.ToLower(strings.TrimSpace(line))
	return s == "/clear" || s == "/new" || s == "/reset"
}

// termResetSniffer inspects raw interactive terminal input bytes (handling ANSI CSI/OSC/SS3 sequences,
// bracketed paste boundaries, UTF-8 backspace, standalone ESC, and Ctrl+C/Ctrl+U) and detects
// submitted /clear, /new, /reset lines without false triggers on multi-line pastes.
type termResetSniffer struct {
	buf      []byte
	csiBuf   []byte
	inEsc    bool
	inCSI    bool
	inSS3    bool
	inOSC    bool
	oscEsc   bool
	inPaste  bool
	pasteNew bool
}

func newTermResetSniffer() *termResetSniffer {
	return &termResetSniffer{
		buf:    make([]byte, 0, 64),
		csiBuf: make([]byte, 0, 16),
	}
}

func (s *termResetSniffer) Feed(data []byte) bool {
	matched := false
	for i := 0; i < len(data); i++ {
		b := data[i]
		if s.inOSC {
			if s.oscEsc {
				s.oscEsc = false
				if b == '\\' {
					s.inOSC = false
				}
				continue
			}
			if b == 0x07 { // BEL terminates OSC
				s.inOSC = false
			} else if b == 0x1b {
				s.oscEsc = true
			}
			continue
		}
		if s.inCSI {
			if len(s.csiBuf) < 16 {
				s.csiBuf = append(s.csiBuf, b)
			}
			// CSI sequence ends at final byte 0x40..0x7E.
			if b >= 0x40 && b <= 0x7e {
				seq := string(s.csiBuf)
				if seq == "200~" {
					s.inPaste = true
					s.pasteNew = false
				} else if seq == "201~" {
					s.inPaste = false
					if s.pasteNew {
						// Multi-line paste is never a standalone slash reset command.
						s.buf = s.buf[:0]
					}
					s.pasteNew = false
				}
				s.csiBuf = s.csiBuf[:0]
				s.inCSI = false
			}
			continue
		}
		if s.inSS3 {
			s.inSS3 = false
			continue
		}
		if s.inEsc {
			s.inEsc = false
			switch b {
			case '[':
				s.inCSI = true
				s.csiBuf = s.csiBuf[:0]
				continue
			case ']':
				s.inOSC = true
				s.oscEsc = false
				continue
			case 'O':
				s.inSS3 = true
				continue
			default:
				// Treat Alt+<key> or unknown 2-byte escape as consumed.
				continue
			}
		}
		switch b {
		case 0x1b: // ESC
			if i == len(data)-1 {
				// Standalone ESC keypress frame (e.g. closing autocomplete popup): do not swallow next frame.
				continue
			}
			s.inEsc = true
		case '\r', '\n':
			if s.inPaste {
				s.pasteNew = true
				s.buf = s.buf[:0]
				continue
			}
			if isResetConversationCommand(string(s.buf)) {
				matched = true
			}
			s.buf = s.buf[:0]
		case 0x03, 0x15: // Ctrl+C, Ctrl+U
			s.buf = s.buf[:0]
		case 0x08, 0x7f: // Backspace / DEL (delete one full UTF-8 rune)
			if len(s.buf) > 0 {
				_, size := utf8.DecodeLastRune(s.buf)
				if size <= 0 || size > len(s.buf) {
					size = 1
				}
				s.buf = s.buf[:len(s.buf)-size]
			}
		case '\t':
			// Ignore Tab completion keystroke inside slash-command picker.
		default:
			if b >= 0x20 && len(s.buf) < 256 {
				s.buf = append(s.buf, b)
			}
		}
	}
	return matched
}

// markTabCleared detaches the active terminal tab from its previous conversation so chat views
// immediately reset to a fresh empty conversation until a new session transcript or hook arrives.
func (m *agyManager) markTabCleared(wtPID uint32) {
	if wtPID == 0 {
		return
	}
	now := time.Now()
	m.mu.Lock()
	prev := m.bindingsByWT[wtPID]
	prevConv := prev.ConversationID
	if prevConv == "" && prev.PrevConvID != "" {
		prevConv = prev.PrevConvID
	}
	m.bindingsByWT[wtPID] = agyBinding{
		WTPID:          wtPID,
		AgyPID:         prev.AgyPID,
		AgentPID:       prev.AgentPID,
		ConversationID: "",
		Source:         "clear",
		RunState:       "idle",
		UpdatedAt:      now,
		Cleared:        true,
		PrevConvID:     prevConv,
		ClearedAt:      now,
	}
	delete(m.lastFreshScanAt, wtPID)
	m.saveBindingsLocked()
	m.mu.Unlock()
	invalidateDiscoverCache()
	m.notify()
}

var (
	subagentCacheMu sync.RWMutex
	subagentCache   = make(map[string]struct {
		size    int64
		modNano int64
		isSub   bool
	})
)

// isSideThreadHead reports whether the leading bytes of an Antigravity transcript.jsonl
// belong to a non-main side thread:
//  1. A background subagent (starts with SYSTEM_MESSAGE and has no USER_INPUT), or
//  2. A /btw branched side-question (first step starts at step_index > 0).
func isSideThreadHead(head string) bool {
	if head == "" {
		return false
	}
	if !strings.Contains(head, `"type":"USER_INPUT"`) && !strings.Contains(head, `"source":"USER"`) {
		if strings.Contains(head, `"type":"SYSTEM_MESSAGE"`) || strings.Contains(head, `"source":"SYSTEM"`) {
			return true
		}
	}
	for _, rawLine := range strings.Split(head, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		var first struct {
			StepIndex int `json:"step_index"`
		}
		if json.Unmarshal([]byte(line), &first) == nil && first.StepIndex > 0 {
			return true
		}
		break
	}
	return false
}

// isSubagentTranscript reports whether an Antigravity conversation ID belongs to a
// background subagent or /btw side branch rather than a user-facing main conversation.
func isSubagentTranscript(convID string) bool {
	prov, rawID := splitConvID(convID)
	if prov != providerAgy || rawID == "" {
		return false
	}
	tp := agyTranscriptPath(rawID)
	fi, err := os.Stat(tp)
	if err != nil {
		return false
	}
	size := fi.Size()
	modNano := fi.ModTime().UnixNano()

	subagentCacheMu.RLock()
	if c, ok := subagentCache[rawID]; ok && c.size == size && c.modNano == modNano {
		subagentCacheMu.RUnlock()
		return c.isSub
	}
	subagentCacheMu.RUnlock()

	f, err := os.Open(tp)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 16*1024)
	n, _ := f.Read(buf)
	isSub := false
	if n > 0 {
		isSub = isSideThreadHead(string(buf[:n]))
	}

	subagentCacheMu.Lock()
	if len(subagentCache) > 1024 {
		subagentCache = make(map[string]struct {
			size    int64
			modNano int64
			isSub   bool
		})
	}
	subagentCache[rawID] = struct {
		size    int64
		modNano int64
		isSub   bool
	}{size: size, modNano: modNano, isSub: isSub}
	subagentCacheMu.Unlock()
	return isSub
}

func (m *agyManager) updateHookState(wtPID, agyPID uint32, convID, event string) {
	var agentPID uint32
	if agyPID != 0 {
		foundWT, foundAgent := findAncestorWTAndAgentPID(agyPID)
		if wtPID == 0 {
			wtPID = foundWT
		}
		agentPID = foundAgent
	}
	runState := ""
	switch strings.ToLower(strings.TrimSpace(event)) {
	case "pretooluse", "userpromptsubmit", "running":
		runState = "running"
	case "stop", "idle":
		runState = "idle"
	}
	// Never let a background subagent or /btw side branch overwrite the parent terminal tab's main binding.
	if isSubagentTranscript(convID) {
		return
	}
	if wtPID != 0 && isValidConvID(convID) {
		now := time.Now()
		m.mu.Lock()
		prev, hasPrev := m.bindingsByWT[wtPID]
		// Ignore a delayed Stop/idle hook from the old conversation right after /clear (atomic under write lock).
		if hasPrev && prev.Cleared && prev.PrevConvID != "" && convID == prev.PrevConvID &&
			runState == "idle" && now.Sub(prev.ClearedAt) < 15*time.Second {
			m.mu.Unlock()
			return
		}
		for pid, existing := range m.bindingsByWT {
			if pid != wtPID && existing.ConversationID == convID {
				delete(m.bindingsByWT, pid)
			}
		}
		nb := agyBinding{
			WTPID:          wtPID,
			AgyPID:         agyPID,
			AgentPID:       agentPID,
			ConversationID: convID,
			Source:         "hook",
			RunState:       runState,
			UpdatedAt:      now,
		}
		if hasPrev && prev.ConversationID == convID {
			if nb.AgyPID == 0 {
				nb.AgyPID = prev.AgyPID
			}
			if nb.AgentPID == 0 {
				nb.AgentPID = prev.AgentPID
			}
			if nb.RunState == "" {
				nb.RunState = prev.RunState
			}
		}
		m.bindingsByWT[wtPID] = nb
		delete(m.lastFreshScanAt, wtPID)
		m.saveBindingsLocked()
		m.mu.Unlock()
		m.notify()
		return
	}
	// Even if wtPID couldn't be resolved, update runState for any matching binding.
	if isValidConvID(convID) && runState != "" {
		m.mu.Lock()
		for pid, b := range m.bindingsByWT {
			if b.ConversationID == convID {
				b.RunState = runState
				b.UpdatedAt = time.Now()
				m.bindingsByWT[pid] = b
			}
		}
		m.mu.Unlock()
		m.notify()
	}
}

func findAncestorWTAndAgentPID(startPID uint32) (uint32, uint32) {
	if startPID == 0 {
		return 0, 0
	}
	procs := snapshotProcesses()
	liveSet := make(map[uint32]bool)
	for _, sf := range loadLiveSessionFiles() {
		liveSet[sf.PID] = true
	}
	var wtPID, agentPID uint32
	cur := startPID
	for i := 0; i < 16 && cur != 0; i++ {
		if liveSet[cur] {
			wtPID = cur
			break
		}
		p, ok := procs[cur]
		if !ok || p.PPID == cur {
			break
		}
		if agentPID == 0 {
			if isDirectAgentBinary(p.Name) {
				agentPID = cur
			} else if isAgentCandidateProc(p.Name) {
				if classifyAgentFromCmd(p.Name, queryProcessCommandLineNative(cur)) != "" {
					agentPID = cur
				}
			}
		}
		cur = p.PPID
	}
	return wtPID, agentPID
}

func findAncestorWTPID(startPID uint32) uint32 {
	wtPID, _ := findAncestorWTAndAgentPID(startPID)
	return wtPID
}

var convFlagRe = regexp.MustCompile(`(?:--conversation|--resume|-r)(?:=|\s+)([a-fA-F0-9-]{8,64})`)

func extractConvIDFromCmdLine(cmdLine string) string {
	m := convFlagRe.FindStringSubmatch(cmdLine)
	if len(m) >= 2 && isValidConvID(m[1]) {
		return m[1]
	}
	return ""
}

// Raw JSONL line format written by Antigravity CLI into transcript.jsonl.
type rawAgyStep struct {
	StepIndex int             `json:"step_index"`
	Source    string          `json:"source"`
	Type      string          `json:"type"`
	Status    string          `json:"status"`
	CreatedAt string          `json:"created_at"`
	Model     string          `json:"model"`
	Content   string          `json:"content"`
	Thinking  string          `json:"thinking"`
	ExitCode  *int            `json:"exit_code"`
	ToolCalls []rawAgyToolReq `json:"tool_calls"`
}

type rawAgyToolReq struct {
	Name string                 `json:"name"`
	Args map[string]interface{} `json:"args"`
}

var (
	userReqTagRe  = regexp.MustCompile(`(?s)<USER_REQUEST>\s*(.*?)\s*</USER_REQUEST>`)
	metaBlockRe   = regexp.MustCompile(`(?s)<(?:ADDITIONAL_METADATA|USER_SETTINGS_CHANGE)>.*?</(?:ADDITIONAL_METADATA|USER_SETTINGS_CHANGE)>`)
	ctxSummaryRe  = regexp.MustCompile(`(?s)<CONTEXT_SUMMARY>.*?</CONTEXT_SUMMARY>`)
	unquoteTrimRe = regexp.MustCompile(`^"(.*)"$`)
)

func cleanUserInputContent(raw string) (string, bool) {
	if m := userReqTagRe.FindStringSubmatch(raw); len(m) >= 2 {
		return strings.TrimSpace(m[1]), false
	}
	if strings.Contains(raw, "<CONTEXT_SUMMARY>") {
		cleaned := strings.TrimSpace(ctxSummaryRe.ReplaceAllString(raw, ""))
		if cleaned == "" {
			return "已自动压缩较早的上下文历史", true
		}
		return cleaned, false
	}
	cleaned := strings.TrimSpace(metaBlockRe.ReplaceAllString(raw, ""))
	return cleaned, false
}

func cleanArgString(v interface{}) string {
	s, ok := v.(string)
	if !ok {
		b, _ := json.Marshal(v)
		s = string(b)
	}
	// Transcript often double-encodes string args as "\"...\"".
	if unq, err := strconv.Unquote(s); err == nil {
		s = unq
	}
	return strings.TrimSpace(s)
}

func parseAskQuestionsFromToolCall(tc rawAgyToolReq) []AgyQuestion {
	if tc.Name != "ask_question" || len(tc.Args) == 0 {
		return nil
	}
	rawVal, ok := tc.Args["questions"]
	if !ok {
		return nil
	}
	var jsonBytes []byte
	switch v := rawVal.(type) {
	case string:
		s := strings.TrimSpace(v)
		if unq, err := strconv.Unquote(s); err == nil {
			s = unq
		}
		jsonBytes = []byte(s)
	default:
		jsonBytes, _ = json.Marshal(v)
	}
	var qs []AgyQuestion
	if err := json.Unmarshal(jsonBytes, &qs); err != nil {
		return nil
	}
	out := make([]AgyQuestion, 0, len(qs))
	for _, q := range qs {
		q.Question = strings.TrimSpace(q.Question)
		if q.Question == "" && len(q.Options) == 0 {
			continue
		}
		out = append(out, q)
	}
	return out
}

func findPendingQuestion(items []AgyChatItem) *AgyPendingQuestion {
	if len(items) == 0 {
		return nil
	}
	last := items[len(items)-1]
	if last.Role == "tool" && last.Status == "running" && len(last.Questions) > 0 {
		return &AgyPendingQuestion{
			Seq:       last.Seq,
			ID:        last.ID,
			Questions: last.Questions,
		}
	}
	return nil
}

func summarizeToolCall(tc rawAgyToolReq) AgyChatTool {
	t := AgyChatTool{
		Name:   tc.Name,
		Status: "done",
	}
	if len(tc.Args) == 0 {
		return t
	}
	if qs := parseAskQuestionsFromToolCall(tc); len(qs) > 0 {
		t.Summary = truncateRunes(qs[0].Question, 90)
		var lines []string
		for i, q := range qs {
			mode := "单选"
			if q.IsMultiSelect {
				mode = "多选"
			}
			lines = append(lines, fmt.Sprintf("%d. [%s] %s", i+1, mode, q.Question))
			for j, opt := range q.Options {
				lines = append(lines, fmt.Sprintf("   %d) %s", j+1, opt))
			}
		}
		t.ArgsPreview = truncateRunes(strings.Join(lines, "\n"), 900)
		return t
	}
	if tc.Name == "call_mcp_tool" {
		if srv := cleanArgString(tc.Args["ServerName"]); srv != "" {
			t.Name = "call " + srv
		}
		if tn := cleanArgString(tc.Args["ToolName"]); tn != "" {
			t.Summary = truncateRunes(tn, 90)
		}
	}
	// Pick a human-readable summary depending on tool name.
	if t.Summary == "" {
		for _, key := range []string{"toolSummary", "Path", "query", "CommandLine", "TaskId", "Action", "Description"} {
			if v, ok := tc.Args[key]; ok {
				s := cleanArgString(v)
				if s != "" {
					if key == "Path" {
						s = baseNameAnyOS(s)
					}
					t.Summary = truncateRunes(s, 90)
					break
				}
			}
		}
	}
	// Compact args preview.
	var parts []string
	for k, v := range tc.Args {
		s := cleanArgString(v)
		if s == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %s", k, truncateRunes(s, 180)))
	}
	sort.Strings(parts)
	t.ArgsPreview = truncateRunes(strings.Join(parts, "\n"), 500)
	return t
}

func cleanToolOutput(raw string) string {
	// Strip leading Created At / Completed At boilerplate lines for readability.
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	start := 0
	for start < len(lines) && start < 4 {
		l := strings.TrimSpace(lines[start])
		if strings.HasPrefix(l, "Created At:") || strings.HasPrefix(l, "Completed At:") || l == "" {
			start++
			continue
		}
		break
	}
	body := strings.TrimSpace(strings.Join(lines[start:], "\n"))
	return truncateRunes(body, 1800)
}

func truncateRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// parseAgyTranscript reads transcript.jsonl and returns normalized chat items, runState, and lastSeq.
func parseAgyTranscript(convID string, limit int) ([]AgyChatItem, string, int, error) {
	path := agyTranscriptPath(convID)
	f, err := os.Open(path)
	if err != nil {
		return nil, "idle", 0, err
	}
	defer f.Close()

	var items []AgyChatItem
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)

	lastSeq := 0
	runState := "idle"
	pendingToolIdx := -1
	pendingToolSlot := 0

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var st rawAgyStep
		if err := json.Unmarshal(line, &st); err != nil {
			continue
		}
		if st.StepIndex > lastSeq {
			lastSeq = st.StepIndex
		}

		switch {
		case st.Type == "USER_INPUT" && st.Source == "USER_EXPLICIT":
			text, isSummary := cleanUserInputContent(st.Content)
			if text == "" {
				continue
			}
			role := "user"
			if isSummary {
				role = "system"
			}
			items = append(items, AgyChatItem{
				Seq:       st.StepIndex,
				ID:        fmt.Sprintf("step-%d", st.StepIndex),
				Role:      role,
				Content:   text,
				Status:    "done",
				CreatedAt: st.CreatedAt,
			})
			pendingToolIdx = -1
			pendingToolSlot = 0
			if !isSummary {
				runState = "running"
			}

		case st.Type == "PLANNER_RESPONSE":
			status := "done"
			if strings.EqualFold(st.Status, "RUNNING") {
				status = "running"
			}
			if len(st.ToolCalls) > 0 {
				tools := make([]AgyChatTool, 0, len(st.ToolCalls))
				var askQs []AgyQuestion
				for _, tc := range st.ToolCalls {
					t := summarizeToolCall(tc)
					t.Status = "running"
					tools = append(tools, t)
					if qs := parseAskQuestionsFromToolCall(tc); len(qs) > 0 {
						askQs = append(askQs, qs...)
					}
				}
				items = append(items, AgyChatItem{
					Seq:       st.StepIndex,
					ID:        fmt.Sprintf("step-%d", st.StepIndex),
					Role:      "tool",
					Content:   strings.TrimSpace(st.Content),
					Thinking:  truncateRunes(st.Thinking, 1200),
					Status:    "running",
					CreatedAt: st.CreatedAt,
					Model:     st.Model,
					Tools:     tools,
					Questions: askQs,
				})
				pendingToolIdx = len(items) - 1
				pendingToolSlot = 0
				runState = "running"
			} else if strings.TrimSpace(st.Content) != "" {
				items = append(items, AgyChatItem{
					Seq:       st.StepIndex,
					ID:        fmt.Sprintf("step-%d", st.StepIndex),
					Role:      "assistant",
					Content:   strings.TrimSpace(st.Content),
					Thinking:  truncateRunes(st.Thinking, 1200),
					Status:    status,
					CreatedAt: st.CreatedAt,
					Model:     st.Model,
				})
				pendingToolIdx = -1
				pendingToolSlot = 0
				if status == "running" {
					runState = "running"
				} else {
					runState = "idle"
				}
			} else if strings.TrimSpace(st.Thinking) != "" || status == "running" {
				runState = "running"
			}

		case st.Type == "SYSTEM_MESSAGE":
			// Subagent / background task / timer wakeup starts a fresh thinking turn.
			runState = "running"

		case st.Type == "GENERIC" && st.Source == "MODEL":
			// Fold tool output into the preceding tool card.
			if pendingToolIdx >= 0 && pendingToolIdx < len(items) {
				card := &items[pendingToolIdx]
				slot := pendingToolSlot
				if slot >= len(card.Tools) {
					slot = len(card.Tools) - 1
				}
				if slot >= 0 {
					t := &card.Tools[slot]
					t.OutputPreview = cleanToolOutput(st.Content)
					t.ExitCode = st.ExitCode
					if strings.EqualFold(st.Status, "RUNNING") {
						t.Status = "running"
					} else if st.ExitCode != nil && *st.ExitCode != 0 {
						t.Status = "error"
					} else {
						t.Status = "done"
					}
					pendingToolSlot++
				}
				// Recompute overall card status.
				anyRunning := false
				anyError := false
				for _, t := range card.Tools {
					if t.Status == "running" {
						anyRunning = true
					}
					if t.Status == "error" {
						anyError = true
					}
				}
				switch {
				case anyRunning:
					card.Status = "running"
				case anyError:
					card.Status = "error"
				default:
					card.Status = "done"
				}
			}
			runState = "running"
		}
	}

	if err := scanner.Err(); err != nil {
		return items, runState, lastSeq, err
	}

	// Allow longer silence (up to 10 min) when a tool call is still active (e.g. remote builds);
	// otherwise mark stale running sessions idle after 3 minutes of inactivity.
	idleCutoff := 3 * time.Minute
	if len(items) > 0 && items[len(items)-1].Role == "tool" && items[len(items)-1].Status == "running" {
		idleCutoff = 10 * time.Minute
	}
	if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) > idleCutoff {
		if runState == "running" {
			runState = "idle"
		}
	}

	if limit > 0 && len(items) > limit {
		items = items[len(items)-limit:]
	}
	return items, runState, lastSeq, nil
}

func sliceChatItems(all []AgyChatItem, beforeSeq int, limit int) ([]AgyChatItem, bool) {
	if limit <= 0 {
		limit = 25
	}
	end := len(all)
	if beforeSeq > 0 {
		end = 0
		for end < len(all) && all[end].Seq < beforeSeq {
			end++
		}
	}
	start := end - limit
	if start < 0 {
		start = 0
	}
	hasMore := start > 0
	if start >= end {
		return []AgyChatItem{}, hasMore
	}
	out := make([]AgyChatItem, end-start)
	copy(out, all[start:end])
	return out, hasMore
}

func deriveTitleAndPreview(convID string, items []AgyChatItem) (string, string) {
	title := convID[:minInt(8, len(convID))]
	for _, it := range items {
		if it.Role == "user" && it.Content != "" {
			title = truncateRunes(strings.ReplaceAll(it.Content, "\n", " "), 44)
			break
		}
	}
	preview := ""
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		if (it.Role == "assistant" || it.Role == "user") && it.Content != "" {
			prefix := ""
			if it.Role == "user" {
				prefix = "我: "
			}
			preview = truncateRunes(prefix+strings.ReplaceAll(it.Content, "\n", " "), 72)
			break
		}
		if it.Role == "tool" && len(it.Tools) > 0 {
			preview = "正在执行: " + it.Tools[len(it.Tools)-1].Name
			break
		}
	}
	return title, preview
}

func (m *agyManager) getParsedTranscript(convID string) (cachedTranscript, error) {
	prov, tp := resolveSessionPath(convID)
	if tp == "" {
		return cachedTranscript{}, os.ErrNotExist
	}
	fi, err := os.Stat(tp)
	if err != nil {
		return cachedTranscript{}, err
	}
	size := fi.Size()
	modNano := fi.ModTime().UnixNano()

	m.mu.RLock()
	if c, ok := m.transcriptCache[convID]; ok && c.size == size && c.modNano == modNano {
		m.mu.RUnlock()
		return c, nil
	}
	m.mu.RUnlock()

	items, runState, lastSeq, err := parseTranscriptByConvID(convID, 0)
	if err != nil {
		return cachedTranscript{}, err
	}
	title, preview := deriveTitleAndPreview(convID, items)
	entry := cachedTranscript{
		size:     size,
		modNano:  modNano,
		items:    items,
		runState: runState,
		lastSeq:  lastSeq,
		title:    title,
		accessed: time.Now(),
	}
	meta := cachedMeta{
		size:    size,
		modNano: modNano,
		summary: AgyConversationSummary{
			ConversationID: convID,
			Provider:       prov,
			Title:          title,
			Preview:        preview,
			UpdatedAt:      fi.ModTime().UTC().Format(time.RFC3339),
			MessageCount:   len(items),
			RunState:       runState,
		},
	}

	m.mu.Lock()
	m.transcriptCache[convID] = entry
	m.metaCache[convID] = meta
	if len(m.transcriptCache) > 24 {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range m.transcriptCache {
			if k == convID {
				continue
			}
			if oldestKey == "" || v.accessed.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.accessed
			}
		}
		if oldestKey != "" {
			delete(m.transcriptCache, oldestKey)
		}
	}
	m.mu.Unlock()
	return entry, nil
}

func (m *agyManager) summarizeConversationMetaCached(convID string, fi os.FileInfo) AgyConversationSummary {
	size := fi.Size()
	modNano := fi.ModTime().UnixNano()

	m.mu.RLock()
	if c, ok := m.metaCache[convID]; ok && c.size == size && c.modNano == modNano {
		s := c.summary
		if s.RunState == "running" && time.Since(fi.ModTime()) > 2*time.Minute {
			s.RunState = "idle"
		}
		m.mu.RUnlock()
		return s
	}
	m.mu.RUnlock()

	s := summarizeConversationMetaFast(convID, fi)
	m.mu.Lock()
	if len(m.metaCache) > 256 {
		m.metaCache = make(map[string]cachedMeta)
	}
	m.metaCache[convID] = cachedMeta{size: size, modNano: modNano, summary: s}
	m.mu.Unlock()
	return s
}

// tryBindFreshAfterClear checks (throttled) whether a brand-new conversation transcript
// appeared on disk after a tab was cleared, and auto-binds the tab when found.
func (m *agyManager) tryBindFreshAfterClear(wtPID uint32, b agyBinding) (string, bool) {
	if wtPID == 0 || !b.Cleared || time.Since(b.ClearedAt) < 600*time.Millisecond {
		return "", false
	}
	now := time.Now()
	m.mu.Lock()
	if last, ok := m.lastFreshScanAt[wtPID]; ok && now.Sub(last) < 1500*time.Millisecond {
		m.mu.Unlock()
		return "", false
	}
	m.lastFreshScanAt[wtPID] = now
	usedConvs := make(map[string]bool, len(m.bindingsByWT))
	for pid, existing := range m.bindingsByWT {
		if pid != wtPID && isValidConvID(existing.ConversationID) {
			usedConvs[existing.ConversationID] = true
		}
	}
	m.mu.Unlock()

	if b.PrevConvID == "" && b.AgentPID == 0 {
		// Pure shell tab with no prior agent conversation should not steal unrelated new chats.
		return "", false
	}
	wantProv := ""
	if b.PrevConvID != "" {
		wantProv, _ = splitConvID(b.PrevConvID)
	}
	invalidateDiscoverCache()
	discovered := discoverAllSessions(40)
	for _, d := range discovered {
		if d.ConvID == b.PrevConvID || usedConvs[d.ConvID] || isSubagentTranscript(d.ConvID) {
			continue
		}
		if !d.Info.ModTime().After(b.ClearedAt) {
			continue
		}
		if wantProv != "" && d.Provider != "" && d.Provider != wantProv {
			continue
		}
		if m.bindIfStillCleared(wtPID, b.ClearedAt, agyBinding{
			WTPID:          wtPID,
			AgyPID:         b.AgyPID,
			AgentPID:       b.AgentPID,
			ConversationID: d.ConvID,
			Source:         "auto",
			RunState:       "idle",
			UpdatedAt:      time.Now(),
		}) {
			return d.ConvID, true
		}
		return "", false
	}
	return "", false
}

// resolveBindingFast resolves (conversation_id, bound_wt_pid) using in-memory bindings and live session files
// without scanning all 40 transcript files or spawning PowerShell CIM queries.
func (m *agyManager) resolveBindingFast(convID string, pidNum int, getCachedTitle func(uint32) string) (string, uint32, string) {
	livePIDs := make(map[uint32]bool)
	for _, sf := range loadLiveSessionFiles() {
		livePIDs[sf.PID] = true
	}

	m.mu.RLock()
	var resolvedConv = convID
	var boundPID uint32
	var hookRunState string
	var clearedBinding agyBinding
	var isClearedTab bool

	// When the caller targets a live terminal tab (pidNum > 0), that tab's latest live binding
	// (including a fresh /clear reset or a newly switched conversation) is authoritative over
	// any stale conversation_id the client held before switching to terminal mode.
	if pidNum > 0 && livePIDs[uint32(pidNum)] {
		if b, ok := m.bindingsByWT[uint32(pidNum)]; ok {
			if b.Cleared {
				isClearedTab = true
				clearedBinding = b
				resolvedConv = ""
				boundPID = uint32(pidNum)
				hookRunState = "idle"
			} else if isValidConvID(b.ConversationID) && !isSubagentTranscript(b.ConversationID) {
				resolvedConv = b.ConversationID
				boundPID = b.WTPID
				hookRunState = b.RunState
			}
		}
	} else if resolvedConv != "" {
		for pid, b := range m.bindingsByWT {
			if !b.Cleared && b.ConversationID == resolvedConv && livePIDs[pid] {
				boundPID = pid
				hookRunState = b.RunState
				break
			}
		}
	}
	m.mu.RUnlock()

	if isClearedTab {
		if freshID, ok := m.tryBindFreshAfterClear(uint32(pidNum), clearedBinding); ok {
			return freshID, uint32(pidNum), "idle"
		}
		return "", uint32(pidNum), "idle"
	}

	if boundPID == 0 && pidNum > 0 && livePIDs[uint32(pidNum)] {
		// Fallback to full tab match only when the tab wasn't bound yet.
		tabs, _ := m.listConversationsAndTabs(getCachedTitle)
		for _, t := range tabs {
			if int(t.WTPID) == pidNum {
				if t.BindSource == "clear" {
					return "", t.WTPID, "idle"
				}
				if t.ConversationID != "" {
					resolvedConv = t.ConversationID
				}
				boundPID = t.WTPID
				hookRunState = t.RunState
				break
			}
		}
	} else if boundPID == 0 && resolvedConv != "" {
		// Check if any cmdline-bound live agy tab matches this conversation without re-parsing transcripts.
		m.mu.RLock()
		for _, cl := range m.cmdCache {
			if extractConvIDFromCmdLine(cl) == resolvedConv {
				m.mu.RUnlock()
				tabs, _ := m.listConversationsAndTabs(getCachedTitle)
				for _, t := range tabs {
					if t.ConversationID == resolvedConv {
						return resolvedConv, t.WTPID, t.RunState
					}
				}
				return resolvedConv, 0, ""
			}
		}
		m.mu.RUnlock()
	}

	return resolvedConv, boundPID, hookRunState
}

// summarizeConversationMeta quickly extracts title, latest preview, and message count for list views.
func summarizeConversationMeta(convID string, modTime time.Time) AgyConversationSummary {
	prov, rawID := splitConvID(convID)
	s := AgyConversationSummary{
		ConversationID: convID,
		Provider:       prov,
		Title:          rawID[:minInt(8, len(rawID))],
		UpdatedAt:      modTime.UTC().Format(time.RFC3339),
		RunState:       "idle",
	}
	items, runState, _, err := parseTranscriptByConvID(convID, 0)
	if err != nil {
		return s
	}
	s.RunState = runState
	s.MessageCount = len(items)
	for _, it := range items {
		if it.Role == "user" && it.Content != "" {
			s.Title = truncateRunes(strings.ReplaceAll(it.Content, "\n", " "), 44)
			break
		}
	}
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		if (it.Role == "assistant" || it.Role == "user") && it.Content != "" {
			prefix := ""
			if it.Role == "user" {
				prefix = "我: "
			}
			s.Preview = truncateRunes(prefix+strings.ReplaceAll(it.Content, "\n", " "), 72)
			break
		}
		if it.Role == "tool" && len(it.Tools) > 0 {
			s.Preview = "正在执行: " + it.Tools[len(it.Tools)-1].Name
			break
		}
	}
	return s
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (m *agyManager) listConversationsAndTabs(getCachedTitle func(uint32) string) ([]AgyTabSummary, []AgyConversationSummary) {
	liveSessions := listLiveSessions()
	agentByWT := m.mapAgentPIDsToWT(liveSessions)

	// Scan recent conversations across all supported providers (agy, claude, codex, pi).
	discovered := discoverAllSessions(60)
	convs := make([]AgyConversationSummary, 0, len(discovered))
	convByID := make(map[string]*AgyConversationSummary, len(discovered))
	convModByID := make(map[string]time.Time, len(discovered))
	for _, d := range discovered {
		c := m.summarizeConversationMetaCached(d.ConvID, d.Info)
		c.Provider = d.Provider
		convs = append(convs, c)
		convModByID[d.ConvID] = d.Info.ModTime()
	}
	for i := range convs {
		convByID[convs[i].ConversationID] = &convs[i]
	}

	// Build tabs with explicit bindings (hook / manual / cmdline).
	usedConvs := make(map[string]bool)
	tabs := make([]AgyTabSummary, 0, len(liveSessions))

	m.mu.RLock()
	savedBindings := make(map[uint32]agyBinding, len(m.bindingsByWT))
	for k, v := range m.bindingsByWT {
		savedBindings[k] = v
	}
	m.mu.RUnlock()

	m.mu.Lock()
	m.liveTitleByWT = make(map[uint32]string, len(liveSessions))
	for _, ls := range liveSessions {
		if t := strings.TrimSpace(ls.Info.Title); t != "" {
			m.liveTitleByWT[ls.Info.PID] = t
		}
	}
	m.mu.Unlock()

	type clearedPending struct {
		tabIdx   int
		binding  agyBinding
		agentPID uint32
	}
	var clearedTabs []clearedPending

	// Pass 1: apply deterministic bindings (cmdline / hook / manual) and populate usedConvs first,
	// so cleared tabs in Pass 2 can never hijack an active conversation bound to a later tab.
	for _, ls := range liveSessions {
		info := ls.Info
		title := info.Title
		if title == "" || strings.EqualFold(title, info.Shell) {
			if cached := getCachedTitle(info.PID); cached != "" {
				title = cached
			}
		}
		ap := agentByWT[info.PID]
		tab := AgyTabSummary{
			WTPID:    info.PID,
			AgyPID:   ap.PID,
			HasAgy:   ap.PID != 0,
			Provider: ap.Provider,
			Title:    title,
			Cwd:      info.Cwd,
			RunState: "idle",
		}
		cmdCID := ""
		if ap.PID != 0 {
			if cid := extractProviderConvIDFromCmdLine(ap.Provider, ap.CmdLine); cid != "" && !isSubagentTranscript(cid) {
				cmdCID = cid
			}
		}
		b, hasSaved := savedBindings[info.PID]
		sameClearedProc := hasSaved && b.Cleared && (b.AgentPID == 0 || ap.PID == 0 || b.AgentPID == ap.PID)
		savedValid := hasSaved && !b.Cleared && isValidConvID(b.ConversationID) && !isSubagentTranscript(b.ConversationID)
		if savedValid && ap.PID != 0 && b.AgentPID != 0 && b.AgentPID != ap.PID {
			// Agent CLI process in this tab was restarted (e.g. user ran `agxy resume`); drop stale binding.
			savedValid = false
		}
		// If a live hook already reported a conversation for THIS exact agent process PID
		// (e.g. user ran /new or /resume inside the same CLI process), prefer the hook over the
		// immutable startup cmdline flag.
		sameProcHook := savedValid && b.Source == "hook" && b.AgentPID != 0 && ap.PID != 0 && b.AgentPID == ap.PID

		if sameClearedProc {
			tab.BindSource = "clear"
			if tab.Provider == "" && b.PrevConvID != "" {
				tab.Provider, _ = splitConvID(b.PrevConvID)
				tab.HasAgy = true
			}
			clearedTabs = append(clearedTabs, clearedPending{
				tabIdx:   len(tabs),
				binding:  b,
				agentPID: ap.PID,
			})
		} else if cmdCID != "" && !sameProcHook {
			tab.ConversationID = cmdCID
			if hasSaved && b.ConversationID == cmdCID && b.Source != "" {
				tab.BindSource = b.Source
			} else {
				tab.BindSource = "cmdline"
			}
			if hasSaved && b.ConversationID == cmdCID && b.RunState != "" {
				if b.RunState == "running" && time.Since(b.UpdatedAt) > 3*time.Minute {
					tab.RunState = "idle"
				} else {
					tab.RunState = b.RunState
				}
			}
			usedConvs[cmdCID] = true
			if !hasSaved || b.ConversationID != cmdCID || (ap.PID != 0 && b.AgentPID != ap.PID) {
				src := "cmdline"
				if hasSaved && b.ConversationID == cmdCID && b.Source != "" {
					src = b.Source
				}
				m.setBinding(agyBinding{
					WTPID:          info.PID,
					AgentPID:       ap.PID,
					ConversationID: cmdCID,
					Source:         src,
					UpdatedAt:      time.Now(),
				})
			}
		} else if savedValid {
			bProv, _ := splitConvID(b.ConversationID)
			if ap.Provider == "" || bProv == ap.Provider {
				tab.ConversationID = b.ConversationID
				tab.BindSource = b.Source
				if tab.Provider == "" {
					tab.Provider = bProv
					tab.HasAgy = true
				}
				if b.RunState != "" {
					// Avoid stale hook "running" stuck forever if Stop hook wasn't delivered.
					if b.RunState == "running" && time.Since(b.UpdatedAt) > 3*time.Minute {
						tab.RunState = "idle"
					} else {
						tab.RunState = b.RunState
					}
				}
				usedConvs[b.ConversationID] = true
			}
		}
		tabs = append(tabs, tab)
	}

	// Pass 2: for tabs in cleared state, bind only a genuinely newer unclaimed transcript
	// (ModTime > ClearedAt) via atomic bindIfStillCleared so newer hooks/clears are never overwritten.
	for _, ct := range clearedTabs {
		b := ct.binding
		tab := &tabs[ct.tabIdx]
		if ct.agentPID == 0 && b.PrevConvID == "" {
			// Pure shell tab without an active agent or previous conversation stays unbound.
			continue
		}
		wantProv := tab.Provider
		if wantProv == "" {
			wantProv = providerAgy
		}
		for _, c := range convs {
			cProv := c.Provider
			if cProv == "" {
				cProv = providerAgy
			}
			if c.ConversationID == b.PrevConvID || usedConvs[c.ConversationID] || isSubagentTranscript(c.ConversationID) {
				continue
			}
			if cProv != wantProv {
				continue
			}
			if mt, ok := convModByID[c.ConversationID]; ok && mt.After(b.ClearedAt) {
				if m.bindIfStillCleared(tab.WTPID, b.ClearedAt, agyBinding{
					WTPID:          tab.WTPID,
					AgyPID:         b.AgyPID,
					AgentPID:       ct.agentPID,
					ConversationID: c.ConversationID,
					Source:         "auto",
					UpdatedAt:      time.Now(),
				}) {
					tab.ConversationID = c.ConversationID
					tab.BindSource = "auto"
					usedConvs[c.ConversationID] = true
				}
				break
			}
		}
	}

	// Auto-match any remaining unbound agent tabs to the most recently active unbound conversation of the SAME provider.
	for i := range tabs {
		if !tabs[i].HasAgy || tabs[i].ConversationID != "" || tabs[i].BindSource == "clear" {
			continue
		}
		wantProv := tabs[i].Provider
		if wantProv == "" {
			wantProv = providerAgy
		}
		for _, c := range convs {
			cProv := c.Provider
			if cProv == "" {
				cProv = providerAgy
			}
			if cProv == wantProv && !usedConvs[c.ConversationID] && !isSubagentTranscript(c.ConversationID) {
				tabs[i].ConversationID = c.ConversationID
				tabs[i].BindSource = "auto"
				usedConvs[c.ConversationID] = true
				break
			}
		}
	}

	// Cross-populate title/preview/bound_pid between tabs and conversations.
	for i := range tabs {
		if cid := tabs[i].ConversationID; cid != "" {
			if c, ok := convByID[cid]; ok {
				c.BoundPID = tabs[i].WTPID
				// Priority: needs_review > error > running > idle.
				switch {
				case c.RunState == "needs_review" || tabs[i].RunState == "needs_review":
					tabs[i].RunState = "needs_review"
					c.RunState = "needs_review"
				case c.RunState == "error" || tabs[i].RunState == "error":
					tabs[i].RunState = "error"
					c.RunState = "error"
				case isRunningTitle(tabs[i].Title):
					tabs[i].RunState = "running"
					c.RunState = "running"
				case c.RunState == "running" || tabs[i].RunState == "running":
					// If OSC title explicitly shows ✦ (idle) and transcript is idle, trust idle over stale hook.
					if isIdleTitle(tabs[i].Title) && c.RunState == "idle" {
						tabs[i].RunState = "idle"
					} else {
						tabs[i].RunState = "running"
						c.RunState = "running"
					}
				default:
					tabs[i].RunState = "idle"
				}
				tabs[i].Preview = c.Preview
				tabs[i].UpdatedAt = c.UpdatedAt
				if isGenericShellTitle(tabs[i].Title) {
					tabs[i].Title = c.Title
				}
			}
		}
	}

	return tabs, convs
}

// sendToWTBroker injects bytes into a live wt-mirror session's ConPTY via its internal TCP broker.
func sendToWTBroker(wtPID uint32, chunks ...[]byte) error {
	var target *liveSession
	for _, s := range listLiveSessions() {
		if s.Info.PID == wtPID {
			cp := s
			target = &cp
			break
		}
	}
	if target == nil {
		return fmt.Errorf("未找到活跃终端会话 PID=%d", wtPID)
	}

	conn, err := net.DialTimeout("tcp", target.File.Addr, 2*time.Second)
	if err != nil {
		return fmt.Errorf("连接终端 broker 失败: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))

	authPayload, _ := json.Marshal(authRequest{
		Token:    target.File.Token,
		ReadOnly: false,
		NoSnap:   true,
		Client:   "agy-chat",
	})
	if err := writeFrame(conn, msgAuth, authPayload); err != nil {
		return err
	}
	ftyp, _, err := readFrame(conn)
	if err != nil || ftyp != msgAuthOK {
		return fmt.Errorf("终端 broker 认证失败")
	}

	for i, ch := range chunks {
		if len(ch) == 0 {
			continue
		}
		if err := writeFrame(conn, msgIn, ch); err != nil {
			return err
		}
		if i+1 < len(chunks) {
			time.Sleep(80 * time.Millisecond)
		}
	}
	return nil
}

// sanitizeBracketedPaste strips ESC / Bracketed Paste end markers and unsafe C0 control bytes
// so user text can never escape \x1b[200~...\x1b[201~ and inject raw terminal keystrokes.
func sanitizeBracketedPaste(text string) string {
	s := strings.ReplaceAll(text, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\x1b[200~", "")
	s = strings.ReplaceAll(s, "\x1b[201~", "")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\n' || r == '\t' {
			b.WriteRune(r)
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// sendAgyPrompt sends a chat message into an agy ConPTY tab using Bracketed Paste.
// When steer=true, submits with Alt+M (ESC + 'm') so agy treats it as an immediate mid-turn steer
// instead of queuing behind the active turn.
func sendAgyPrompt(wtPID uint32, text string, steer bool) error {
	normalized := strings.TrimRight(sanitizeBracketedPaste(text), "\n")
	if normalized == "" {
		return fmt.Errorf("消息内容为空")
	}
	pasted := append([]byte("\x1b[200~"), []byte(normalized)...)
	pasted = append(pasted, []byte("\x1b[201~")...)
	submit := []byte("\r")
	if steer {
		submit = []byte{0x1b, 'm'} // Alt+M
	}
	return sendToWTBroker(wtPID, pasted, submit)
}

type agyAnswerItem struct {
	SelectedIndices []int  `json:"selected_indices"`
	UseOther        bool   `json:"use_other"`
	OtherText       string `json:"other_text"`
}

// sendAgyQuestionAnswers translates structured single-select / multi-select / "Other" custom text answers
// into exact ConPTY keystrokes for agy CLI's interactive ask_question picker.
func sendAgyQuestionAnswers(wtPID uint32, questions []AgyQuestion, answers []agyAnswerItem) error {
	var chunks [][]byte
	downKey := []byte("\x1b[B")

	for qi, ans := range answers {
		var q AgyQuestion
		if qi < len(questions) {
			q = questions[qi]
		}
		optCount := len(q.Options)
		otherText := strings.TrimSpace(sanitizeBracketedPaste(ans.OtherText))
		useOther := ans.UseOther || otherText != ""

		if !q.IsMultiSelect {
			// Single-select: navigate down to chosen index (or optCount for "Other") and press Enter.
			targetIdx := 0
			if useOther {
				targetIdx = optCount
			} else if len(ans.SelectedIndices) > 0 && ans.SelectedIndices[0] >= 0 {
				targetIdx = ans.SelectedIndices[0]
			}
			for step := 0; step < targetIdx; step++ {
				chunks = append(chunks, downKey)
			}
			chunks = append(chunks, []byte("\r"))
			if useOther && otherText != "" {
				pasted := append([]byte("\x1b[200~"), []byte(otherText)...)
				pasted = append(pasted, []byte("\x1b[201~")...)
				chunks = append(chunks, pasted, []byte("\r"))
			}
		} else {
			// Multi-select: walk 0..optCount-1 toggling selected options with Space, then optional "Other", then Enter.
			selSet := make(map[int]bool, len(ans.SelectedIndices))
			for _, idx := range ans.SelectedIndices {
				selSet[idx] = true
			}
			cur := 0
			for idx := 0; idx < optCount; idx++ {
				if selSet[idx] {
					for cur < idx {
						chunks = append(chunks, downKey)
						cur++
					}
					chunks = append(chunks, []byte(" "))
				}
			}
			if useOther && otherText != "" {
				for cur < optCount {
					chunks = append(chunks, downKey)
					cur++
				}
				chunks = append(chunks, []byte(" "))
				pasted := append([]byte("\x1b[200~"), []byte(otherText)...)
				pasted = append(pasted, []byte("\x1b[201~")...)
				chunks = append(chunks, pasted, []byte("\r"))
			} else {
				chunks = append(chunks, []byte("\r"))
			}
		}
	}
	if len(questions) > 1 {
		// Multi-question pickers often show a final confirm screen; Enter submits it cleanly.
		chunks = append(chunks, []byte("\r"))
	}
	if len(chunks) == 0 {
		return fmt.Errorf("未选择任何选项")
	}
	return sendToWTBroker(wtPID, chunks...)
}

func sendAgyControl(wtPID uint32, control string) error {
	switch strings.ToLower(strings.TrimSpace(control)) {
	case "ctrl_c", "interrupt":
		return sendToWTBroker(wtPID, []byte{0x03})
	case "esc", "escape":
		return sendToWTBroker(wtPID, []byte{0x1b})
	case "enter":
		return sendToWTBroker(wtPID, []byte("\r"))
	case "yes":
		return sendToWTBroker(wtPID, []byte("y"), []byte("\r"))
	case "no":
		return sendToWTBroker(wtPID, []byte("n"), []byte("\r"))
	default:
		return fmt.Errorf("未知控制指令: %s", control)
	}
}

func isGenericShellTitle(title string) bool {
	t := strings.ToLower(strings.TrimSpace(title))
	if t == "" {
		return true
	}
	t = strings.TrimPrefix(t, "-")
	t = baseNameAnyOS(t)
	switch t {
	case "pwsh", "pwsh.exe", "powershell", "powershell.exe", "windows powershell",
		"cmd", "cmd.exe", "zsh", "bash", "sh", "fish", "dash", "ksh", "tcsh":
		return true
	}
	return false
}

func sanitizedHostName() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, r := range strings.TrimSpace(h) {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return truncateRunes(b.String(), 64)
}

func normalizeDownloadPath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("缺少文件路径")
	}
	// Strip optional #L10-L20 line fragment.
	if idx := strings.IndexByte(s, '#'); idx >= 0 {
		s = s[:idx]
	}
	if strings.HasPrefix(strings.ToLower(s), "file://") {
		u, err := url.Parse(s)
		if err != nil {
			return "", fmt.Errorf("无效的 file:// 链接: %w", err)
		}
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			return "", fmt.Errorf("禁止访问网络共享 (UNC) 路径")
		}
		// url.Parse already percent-unescaped u.Path once; do NOT unescape a second time.
		p := u.Path
		// Windows: file:///D:/foo/bar -> /D:/foo/bar -> D:/foo/bar
		if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
			p = p[1:]
		}
		s = p
	} else {
		if unesc, err := url.PathUnescape(s); err == nil {
			s = unesc
		}
	}
	s = strings.Trim(strings.TrimSpace(s), "\"'`")
	if strings.HasPrefix(s, `\\`) || strings.HasPrefix(s, "//") {
		return "", fmt.Errorf("禁止访问 UNC 或设备路径")
	}
	if strings.ContainsRune(s, 0) {
		return "", fmt.Errorf("路径包含非法字符")
	}
	if runtime.GOOS == "windows" {
		// Reject NTFS Alternate Data Streams (any ':' other than drive letter C:).
		if len(s) >= 2 && s[1] == ':' {
			if strings.ContainsRune(s[2:], ':') {
				return "", fmt.Errorf("禁止访问 NTFS 备用数据流")
			}
		} else if strings.ContainsRune(s, ':') {
			return "", fmt.Errorf("路径包含非法冒号")
		}
		s = filepath.FromSlash(s)
	}
	cleaned := filepath.Clean(s)
	if strings.HasPrefix(cleaned, `\\`) || !filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("仅支持本地磁盘绝对路径")
	}
	return cleaned, nil
}

func pathWithinDir(target, dir string) bool {
	if dir == "" {
		return false
	}
	t := filepath.Clean(target)
	d := filepath.Clean(dir)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t = strings.ToLower(t)
		d = strings.ToLower(d)
	}
	if t == d {
		return true
	}
	if !strings.HasSuffix(d, string(os.PathSeparator)) {
		d += string(os.PathSeparator)
	}
	return strings.HasPrefix(t, d)
}

func expandPathWithSymlinks(paths []string) []string {
	seen := make(map[string]bool, len(paths)*2)
	out := make([]string, 0, len(paths)*2)
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		cleaned := filepath.Clean(p)
		if !seen[cleaned] {
			seen[cleaned] = true
			out = append(out, cleaned)
		}
	}
	for _, p := range paths {
		add(p)
		if resolved, err := filepath.EvalSymlinks(p); err == nil && resolved != "" {
			add(resolved)
		}
	}
	return out
}

func isBlockedDownloadFile(absPath string) bool {
	// Resolve symlinks / junctions / 8.3 short paths when the file exists.
	candidates := expandPathWithSymlinks([]string{absPath})
	canonicalPath := filepath.Clean(absPath)
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil && resolved != "" {
		canonicalPath = filepath.Clean(resolved)
	}

	home, _ := os.UserHomeDir()
	appData := os.Getenv("APPDATA")
	localAppData := os.Getenv("LOCALAPPDATA")
	rawBlockedDirs := []string{
		stateRootDir(),
	}
	if home != "" {
		rawBlockedDirs = append(rawBlockedDirs,
			filepath.Join(home, ".wt-mirror"),
			filepath.Join(home, ".iflyterm"),
			filepath.Join(home, ".ssh"),
			filepath.Join(home, ".aws"),
			filepath.Join(home, ".kube"),
			filepath.Join(home, ".gnupg"),
			filepath.Join(home, ".docker"),
			filepath.Join(home, ".azure"),
			filepath.Join(home, ".config", "gcloud"),
			filepath.Join(home, ".config", "gh"),
			filepath.Join(home, ".config", "tailscale"),
			filepath.Join(home, ".config", "iflyterm"),
			filepath.Join(home, ".local", "state", "iflyterm"),
			filepath.Join(home, ".local", "share", "iflyterm"),
			filepath.Join(home, "Library", "Application Support", "iFlyTerm"),
			filepath.Join(home, "Library", "Application Support", "iflyterm"),
			filepath.Join(home, "Library", "Keychains"),
		)
	}
	if xdgState := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdgState != "" {
		rawBlockedDirs = append(rawBlockedDirs, filepath.Join(xdgState, "iflyterm"))
	}
	if appData != "" {
		rawBlockedDirs = append(rawBlockedDirs, filepath.Join(appData, "gcloud"))
	}
	if localAppData != "" {
		rawBlockedDirs = append(rawBlockedDirs,
			filepath.Join(localAppData, "wt-mirror"),
			filepath.Join(localAppData, "iFlyTerm"),
		)
	}
	if runtime.GOOS != "windows" {
		rawBlockedDirs = append(rawBlockedDirs,
			"/etc",
			"/proc",
			"/sys",
			"/dev",
			"/private/etc",
			"/private/var/db",
			"/var/run",
			"/run",
		)
	}
	blockedDirs := expandPathWithSymlinks(rawBlockedDirs)

	// Optional strict directory allowlist configured by user via env var.
	allowedRootsRaw := strings.TrimSpace(os.Getenv("IFLYTERM_ALLOWED_FILE_ROOTS"))
	if allowedRootsRaw == "" {
		allowedRootsRaw = strings.TrimSpace(os.Getenv("WT_MIRROR_ALLOWED_FILE_ROOTS"))
	}
	var rawAllowedRoots []string
	if allowedRootsRaw != "" {
		for _, r := range filepath.SplitList(allowedRootsRaw) {
			if rc := strings.TrimSpace(r); rc != "" {
				rawAllowedRoots = append(rawAllowedRoots, rc)
			}
		}
	}
	allowedRoots := expandPathWithSymlinks(rawAllowedRoots)

	// Allowlist check runs strictly on canonicalPath (after EvalSymlinks) so symlink escapes
	// are blocked while legitimate symlinks (including macOS /var -> /private/var) are allowed.
	// Uploaded chat images inside uploadsRootDir() are also permitted for thumbnail preview.
	if len(allowedRoots) > 0 && !isUploadedImageFile(canonicalPath) {
		okRoot := false
		for _, ar := range allowedRoots {
			if pathWithinDir(canonicalPath, ar) {
				okRoot = true
				break
			}
		}
		if !okRoot {
			return true
		}
	}

	// Denylist checks run with OR semantics across both original and resolved paths.
	for _, p := range candidates {
		if strings.HasPrefix(p, `\\`) {
			return true
		}
		for _, bd := range blockedDirs {
			if pathWithinDir(p, bd) {
				return true
			}
		}
		baseName := filepath.Base(p)
		if runtime.GOOS == "windows" {
			// Strip Windows trailing dots/spaces before checking filename/extension.
			baseName = strings.TrimRight(baseName, ". ")
		}
		base := strings.ToLower(baseName)
		switch base {
		case "web-token", "hook-token", "admin.json", "web.json",
			"relay-config.json", "authorized_devices.json",
			"relay-identity.key", "relay-identity.crt",
			"id_rsa", "id_ed25519", "id_ecdsa", "id_dsa",
			"authorized_keys", "known_hosts",
			"credentials", ".git-credentials", ".npmrc", ".netrc", ".pypirc",
			".pgpass", ".my.cnf", ".bash_history", ".zsh_history",
			"shadow", "sudoers",
			".env", ".env.local", ".env.production", ".env.development":
			return true
		}
		if strings.HasPrefix(base, ".env.") ||
			strings.HasPrefix(base, "id_rsa") ||
			strings.HasPrefix(base, "id_ed25519") ||
			strings.HasPrefix(base, "id_ecdsa") {
			return true
		}
		ext := strings.ToLower(filepath.Ext(base))
		switch ext {
		case ".key", ".pem", ".p12", ".pfx", ".jks", ".keystore", ".kdbx", ".ppk":
			return true
		}
	}
	return false
}

func sanitizeSingleLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\x00", "")
	return strings.TrimSpace(s)
}

func hasUnsafeShellMeta(s string) bool {
	for _, bad := range []string{";", "|", "&", "`", "$(", "<", ">"} {
		if strings.Contains(s, bad) {
			return true
		}
	}
	return false
}

func defaultAgyLaunchCommand() string {
	if envCmd := sanitizeSingleLine(os.Getenv("IFLYTERM_DEFAULT_CMD")); envCmd != "" && !hasUnsafeShellMeta(envCmd) {
		return envCmd
	}
	return "agy"
}

func buildAgyLaunchCommand(command, extraArgs, convID string) (string, error) {
	cmd := sanitizeSingleLine(command)
	args := sanitizeSingleLine(extraArgs)
	if hasUnsafeShellMeta(cmd) || hasUnsafeShellMeta(args) {
		return "", fmt.Errorf("命令或参数包含不允许的 Shell 元字符（; | & ` $() < >）")
	}

	if isValidConvID(convID) {
		prov, rawID := splitConvID(convID)
		lower := strings.ToLower(cmd)
		switch prov {
		case providerClaude:
			if cmd == "" || strings.HasPrefix(lower, "agy") || strings.HasPrefix(lower, "agx") {
				cmd = "claude"
			}
			if args != "" {
				cmd = cmd + " " + args
			}
			if !strings.Contains(strings.ToLower(cmd), "--resume") && !strings.Contains(strings.ToLower(cmd), " -r ") {
				cmd = fmt.Sprintf("%s --resume %s", cmd, rawID)
			}
			return cmd, nil
		case providerCodex:
			if cmd == "" || strings.HasPrefix(lower, "agy") || strings.HasPrefix(lower, "agx") {
				cmd = "codex"
			}
			if args != "" {
				cmd = cmd + " " + args
			}
			if !strings.Contains(strings.ToLower(cmd), "resume") {
				cmd = fmt.Sprintf("%s resume %s", cmd, rawID)
			}
			return cmd, nil
		case providerPi:
			if cmd == "" || strings.HasPrefix(lower, "agy") || strings.HasPrefix(lower, "agx") {
				cmd = "pi"
			}
			if args != "" {
				cmd = cmd + " " + args
			}
			if !strings.Contains(strings.ToLower(cmd), "--session") {
				cmd = fmt.Sprintf("%s --session %s", cmd, rawID)
			}
			return cmd, nil
		default:
			if cmd == "" {
				cmd = defaultAgyLaunchCommand()
			}
			if args != "" {
				cmd = cmd + " " + args
			}
			if !strings.Contains(strings.ToLower(cmd), "--conversation") && !strings.Contains(strings.ToLower(cmd), "--resume") && !strings.Contains(strings.ToLower(cmd), " -r ") {
				cmd = fmt.Sprintf("%s --conversation %s", cmd, rawID)
			}
			return cmd, nil
		}
	}

	if cmd == "" {
		cmd = defaultAgyLaunchCommand()
	}
	if args != "" {
		cmd = cmd + " " + args
	}
	return cmd, nil
}

func loadOrCreateHookToken() string {
	p := filepath.Join(stateRootDir(), "hook-token")
	if b, err := os.ReadFile(p); err == nil {
		if s := strings.TrimSpace(string(b)); len(s) >= 16 {
			return s
		}
	}
	var rb [24]byte
	_, _ = rand.Read(rb[:])
	tok := hex.EncodeToString(rb[:])
	_ = os.WriteFile(p, []byte(tok+"\n"), 0600)
	return tok
}

func registerAgyChatRoutes(
	rootCtx context.Context,
	mux *http.ServeMux,
	checkAuth func(http.ResponseWriter, *http.Request) bool,
	getCachedTitle func(uint32) string,
) *agyManager {
	mgr := newAgyManager()
	telemetry := newTelemetryStore()
	diag := newDiagHub()
	hookToken := loadOrCreateHookToken()
	diag.registerRoutes(mux, checkAuth)
	diag.startSessionEventWatcher(rootCtx, mgr, getCachedTitle)

	// Session context, background tasks, and local/remote build monitor endpoint.
	mux.HandleFunc("/api/agy/monitor", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		convID := strings.TrimSpace(r.URL.Query().Get("conversation_id"))
		pidNum, _ := strconv.Atoi(r.URL.Query().Get("pid"))
		includeRbuild := r.URL.Query().Get("include_rbuild") == "1"

		cid, bpid, _ := mgr.resolveBindingFast(convID, pidNum, getCachedTitle)
		ctxStats, bgTasks := telemetry.getForConversation(cid)
		localBuilds := detectLocalBuildProcs()
		rbuildText := ""
		if includeRbuild {
			rbuildText = telemetry.getRbuildStatus()
		}

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"conversation_id": cid,
			"bound_pid":       bpid,
			"context":         ctxStats,
			"tasks":           bgTasks,
			"local_builds":    localBuilds,
			"rbuild_status":   rbuildText,
			"server_time":     time.Now().UTC().Format(time.RFC3339),
		})
	})

	// Download a file referenced in an agy conversation (Tailscale/loopback only via checkAuth).
	mux.HandleFunc("/api/agy/file", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "GET/HEAD only", http.StatusMethodNotAllowed)
			return
		}
		absPath, err := normalizeDownloadPath(r.URL.Query().Get("path"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		openPath := absPath
		if resolved, rerr := filepath.EvalSymlinks(absPath); rerr == nil && resolved != "" {
			openPath = resolved
		}
		if isBlockedDownloadFile(absPath) || isBlockedDownloadFile(openPath) {
			http.Error(w, "禁止下载敏感凭证文件", http.StatusForbidden)
			return
		}
		fi, err := os.Lstat(openPath)
		if err != nil {
			http.Error(w, "文件不存在: "+filepath.Base(absPath), http.StatusNotFound)
			return
		}
		if fi.IsDir() {
			http.Error(w, "不支持直接下载目录", http.StatusBadRequest)
			return
		}
		if !fi.Mode().IsRegular() {
			http.Error(w, "仅支持下载普通文件", http.StatusBadRequest)
			return
		}
		f, err := openRegularFileReadOnly(openPath)
		if err != nil {
			http.Error(w, "打开文件失败: "+err.Error(), http.StatusForbidden)
			return
		}
		defer f.Close()
		fstat, err := f.Stat()
		if err != nil || !fstat.Mode().IsRegular() || !os.SameFile(fi, fstat) {
			http.Error(w, "文件状态已变更或非普通文件", http.StatusForbidden)
			return
		}

		baseName := filepath.Base(absPath)
		ext := strings.ToLower(filepath.Ext(baseName))
		ct := mime.TypeByExtension(ext)
		if ext == ".apk" {
			ct = "application/vnd.android.package-archive"
		} else if ct == "" {
			ct = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename*=UTF-8''%s", url.PathEscape(baseName)))
		http.ServeContent(w, r, baseName, fi.ModTime(), f)
	})

	// Upload a mobile chat image (PNG/JPEG/WEBP/GIF) to the host's isolated uploads directory.
	mux.HandleFunc("/api/agy/upload", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		handleAgyUpload(w, r)
	})

	// Loopback-only hook receiver called by local CLI hooks (SessionStart / PreToolUse / Stop).
	mux.HandleFunc("/api/agy/hook", func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			http.Error(w, "loopback only", http.StatusForbidden)
			return
		}
		// Reject browser CORS/CSRF requests and reverse-proxied (e.g. Tailscale Serve) requests.
		if r.Header.Get("Origin") != "" ||
			r.Header.Get("X-Forwarded-For") != "" ||
			r.Header.Get("X-Forwarded-Host") != "" ||
			r.Header.Get("Tailscale-User-Login") != "" {
			http.Error(w, "direct loopback hook only", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		gotTok := strings.TrimSpace(r.Header.Get("X-Hook-Token"))
		if subtle.ConstantTimeCompare([]byte(gotTok), []byte(hookToken)) != 1 {
			http.Error(w, "unauthorized hook token", http.StatusUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
		var req struct {
			WTPID          uint32 `json:"wt_pid"`
			AgyPID         uint32 `json:"agy_pid"`
			ConversationID string `json:"conversation_id"`
			Event          string `json:"event"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		mgr.updateHookState(req.WTPID, req.AgyPID, req.ConversationID, req.Event)
		w.WriteHeader(http.StatusNoContent)
	})

	// List all active tabs and recent agy conversations.
	mux.HandleFunc("/api/agy/conversations", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		tabs, convs := mgr.listConversationsAndTabs(getCachedTitle)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tabs":          tabs,
			"conversations": convs,
			"host_os":       runtime.GOOS,
			"host_name":     sanitizedHostName(),
			"server_time":   time.Now().UTC().Format(time.RFC3339),
		})
	})

	// Fetch chat messages for a conversation with backward pagination (before_seq + limit).
	mux.HandleFunc("/api/agy/chat", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		convID := strings.TrimSpace(r.URL.Query().Get("conversation_id"))
		pidNum, _ := strconv.Atoi(r.URL.Query().Get("pid"))
		beforeSeq, _ := strconv.Atoi(r.URL.Query().Get("before_seq"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 || limit > 200 {
			limit = 25
		}

		convID, boundPID, hookRunState := mgr.resolveBindingFast(convID, pidNum, getCachedTitle)
		if !isValidConvID(convID) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"type":            "snapshot",
				"conversation_id": "",
				"title":           "新对话",
				"bound_pid":       boundPID,
				"run_state":       "idle",
				"items":           []AgyChatItem{},
				"last_seq":        0,
				"total_count":     0,
				"has_more":        false,
			})
			return
		}

		parsed, err := mgr.getParsedTranscript(convID)
		if err != nil {
			// A freshly created or /clear'd live session may not have written transcript.jsonl yet.
			if boundPID != 0 && errors.Is(err, os.ErrNotExist) {
				prov, _ := splitConvID(convID)
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("Cache-Control", "no-store")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"type":                "snapshot",
					"conversation_id":     convID,
					"provider":            prov,
					"title":               "新对话",
					"bound_pid":           boundPID,
					"run_state":           "idle",
					"items":               []AgyChatItem{},
					"last_seq":            0,
					"total_count":         0,
					"has_more":            false,
					"running_tasks_count": 0,
				})
				return
			}
			http.Error(w, "读取对话日志失败: "+err.Error(), http.StatusNotFound)
			return
		}
		runState := parsed.runState
		if hookRunState == "running" {
			runState = "running"
		}
		pageItems, hasMore := sliceChatItems(parsed.items, beforeSeq, limit)
		respType := "snapshot"
		if beforeSeq > 0 {
			respType = "page"
		}
		pendingQ := findPendingQuestion(parsed.items)
		ctxStats, bgTasks := telemetry.getForConversation(convID)
		prov, _ := splitConvID(convID)

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"type":                respType,
			"conversation_id":     convID,
			"provider":            prov,
			"title":               parsed.title,
			"bound_pid":           boundPID,
			"run_state":           runState,
			"items":               pageItems,
			"last_seq":            parsed.lastSeq,
			"total_count":         len(parsed.items),
			"has_more":            hasMore,
			"pending_question":    pendingQ,
			"context":             ctxStats,
			"running_tasks_count": countRunningTasks(bgTasks),
		})
	})

	// Answer an interactive ask_question prompt (single-select, multi-select, or "Other" custom text).
	mux.HandleFunc("/api/agy/answer", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 256*1024)
		var req struct {
			PID            uint32          `json:"pid"`
			ConversationID string          `json:"conversation_id"`
			Answers        []agyAnswerItem `json:"answers"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		cid, bpid, _ := mgr.resolveBindingFast(req.ConversationID, int(req.PID), getCachedTitle)
		if bpid == 0 {
			bpid = req.PID
		}
		if bpid == 0 {
			http.Error(w, "该对话未绑定活跃终端标签", http.StatusConflict)
			return
		}
		var questions []AgyQuestion
		if isValidConvID(cid) {
			if parsed, err := mgr.getParsedTranscript(cid); err == nil {
				if pq := findPendingQuestion(parsed.items); pq != nil {
					questions = pq.Questions
				}
			}
		}
		if err := sendAgyQuestionAnswers(bpid, questions, req.Answers); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		mgr.notify()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "pid": bpid})
	})

	// Send chat message or control key into the bound wt-mirror tab.
	mux.HandleFunc("/api/agy/send", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1024*1024)
		var req struct {
			PID            uint32 `json:"pid"`
			ConversationID string `json:"conversation_id"`
			Text           string `json:"text"`
			Control        string `json:"control"`
			Mode           string `json:"mode"` // "" | "steer"
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		targetPID := req.PID
		if targetPID == 0 && isValidConvID(req.ConversationID) {
			_, bpid, _ := mgr.resolveBindingFast(req.ConversationID, 0, getCachedTitle)
			targetPID = bpid
		}
		if targetPID == 0 {
			http.Error(w, "该对话未绑定活跃终端标签，请先点击「恢复到终端」", http.StatusConflict)
			return
		}

		var err error
		if req.Control != "" {
			err = sendAgyControl(targetPID, req.Control)
		} else {
			steer := strings.EqualFold(strings.TrimSpace(req.Mode), "steer")
			err = sendAgyPrompt(targetPID, req.Text, steer)
			if err == nil && isResetConversationCommand(req.Text) {
				mgr.markTabCleared(targetPID)
			}
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		mgr.notify()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "pid": targetPID})
	})

	// Manually bind a wt_pid to an agy conversation_id.
	mux.HandleFunc("/api/agy/bind", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
		var req struct {
			PID            uint32 `json:"pid"`
			ConversationID string `json:"conversation_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.PID == 0 || !isValidConvID(req.ConversationID) {
			http.Error(w, "invalid pid or conversation_id", http.StatusBadRequest)
			return
		}
		mgr.setBinding(agyBinding{
			WTPID:          req.PID,
			ConversationID: req.ConversationID,
			Source:         "manual",
			UpdatedAt:      time.Now(),
		})
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})

	// Start a brand-new agy (or wrapper like agxy) session inside a new Windows Terminal tab.
	mux.HandleFunc("/api/agy/new", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
		var req struct {
			Cwd     string `json:"cwd"`
			Command string `json:"command"`
			Args    string `json:"args"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		launchCmd, lerr := buildAgyLaunchCommand(req.Command, req.Args, "")
		if lerr != nil {
			http.Error(w, lerr.Error(), http.StatusBadRequest)
			return
		}
		info, err := spawnNewTab(req.Cwd)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// Wait briefly for pwsh prompt to initialize before launching CLI.
		time.Sleep(1100 * time.Millisecond)
		_ = sendToWTBroker(info.PID, []byte(launchCmd+"\r"))
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":         true,
			"wt_pid":     info.PID,
			"cwd":        info.Cwd,
			"launch_cmd": launchCmd,
		})
	})

	// Resume an existing historical agy conversation in a new Windows Terminal tab.
	mux.HandleFunc("/api/agy/resume", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
		var req struct {
			ConversationID string `json:"conversation_id"`
			Cwd            string `json:"cwd"`
			Command        string `json:"command"`
			Args           string `json:"args"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !isValidConvID(req.ConversationID) {
			http.Error(w, "invalid conversation_id", http.StatusBadRequest)
			return
		}
		launchCmd, lerr := buildAgyLaunchCommand(req.Command, req.Args, req.ConversationID)
		if lerr != nil {
			http.Error(w, lerr.Error(), http.StatusBadRequest)
			return
		}
		// If already bound to a live tab, just return it.
		tabs, _ := mgr.listConversationsAndTabs(getCachedTitle)
		for _, t := range tabs {
			if t.ConversationID == req.ConversationID && t.HasAgy {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok":              true,
					"wt_pid":          t.WTPID,
					"conversation_id": req.ConversationID,
					"reused":          true,
				})
				return
			}
		}

		info, err := spawnNewTab(req.Cwd)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		mgr.setBinding(agyBinding{
			WTPID:          info.PID,
			ConversationID: req.ConversationID,
			Source:         "manual",
			UpdatedAt:      time.Now(),
		})
		time.Sleep(1100 * time.Millisecond)
		_ = sendToWTBroker(info.PID, []byte(launchCmd+"\r"))

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":              true,
			"wt_pid":          info.PID,
			"conversation_id": req.ConversationID,
			"reused":          false,
			"launch_cmd":      launchCmd,
		})
	})

	// Real-time WebSocket stream for a single agy conversation (initial tail + lightweight delta updates).
	mux.HandleFunc("/ws/agy/chat", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		convID := strings.TrimSpace(r.URL.Query().Get("conversation_id"))
		pidNum, _ := strconv.Atoi(r.URL.Query().Get("pid"))
		initLimit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if initLimit <= 0 || initLimit > 100 {
			initLimit = 25
		}

		resolveTarget := func() (string, uint32, string) {
			return mgr.resolveBindingFast(convID, pidNum, getCachedTitle)
		}

		ws, err := upgradeWebSocket(w, r)
		if err != nil {
			return
		}
		defer ws.Close()
		ws.SetReadIdleTimeout(70 * time.Second)

		done := make(chan struct{})
		var once sync.Once
		stop := func() {
			once.Do(func() {
				close(done)
				_ = ws.Close()
			})
		}

		// Read loop: allow sending chat messages/controls over WS too, and detect client close.
		go func() {
			defer stop()
			for {
				op, data, err := ws.ReadFrame()
				if err != nil {
					return
				}
				if op == wsOpText && len(data) > 0 {
					var msg struct {
						Type    string `json:"type"`
						Text    string `json:"text"`
						Control string `json:"control"`
						Mode    string `json:"mode"`
					}
					if json.Unmarshal(data, &msg) == nil && msg.Type == "send" {
						_, bpid, _ := resolveTarget()
						if bpid != 0 {
							if msg.Control != "" {
								_ = sendAgyControl(bpid, msg.Control)
							} else if msg.Text != "" {
								if err := sendAgyPrompt(bpid, msg.Text, strings.EqualFold(msg.Mode, "steer")); err == nil && isResetConversationCommand(msg.Text) {
									mgr.markTabCleared(bpid)
								}
							}
						}
					}
				}
			}
		}()

		notifyCh, unsub := mgr.subscribe()
		defer unsub()

		var lastSig string
		var lastSentConvID string
		var lastSentEmpty bool
		var lastSentBound uint32
		var lastSentRun string
		var lastTailHash string
		var sentInitial bool
		var lastTotalCount int

		sendEmptySnapshot := func(cid, prov string, bpid uint32) bool {
			lastSig = ""
			lastSentConvID = cid
			lastSentEmpty = true
			lastSentBound = bpid
			lastSentRun = "idle"
			lastTailHash = ""
			lastTotalCount = 0
			sentInitial = true
			payload, _ := json.Marshal(map[string]any{
				"type":                "snapshot",
				"conversation_id":     cid,
				"provider":            prov,
				"title":               "新对话",
				"bound_pid":           bpid,
				"run_state":           "idle",
				"items":               []AgyChatItem{},
				"has_more":            false,
				"total_count":         0,
				"running_tasks_count": 0,
			})
			return ws.WriteFrame(wsOpText, payload) == nil
		}

		pushUpdate := func(force bool) bool {
			cid, bpid, hookRun := resolveTarget()
			if !isValidConvID(cid) {
				if force || !sentInitial || !lastSentEmpty || lastSentConvID != "" || bpid != lastSentBound {
					return sendEmptySnapshot("", "", bpid)
				}
				return true
			}
			prov, tp := resolveSessionPath(cid)
			if tp == "" {
				if bpid != 0 && (force || !sentInitial || !lastSentEmpty || lastSentConvID != cid || bpid != lastSentBound) {
					return sendEmptySnapshot(cid, prov, bpid)
				}
				return true
			}
			fi, err := os.Stat(tp)
			if err != nil {
				if bpid != 0 && os.IsNotExist(err) && (force || !sentInitial || !lastSentEmpty || lastSentConvID != cid || bpid != lastSentBound) {
					return sendEmptySnapshot(cid, prov, bpid)
				}
				return true
			}
			liveTitle := mgr.liveTitle(bpid, getCachedTitle)
			titleHint := ""
			if isRunningTitle(liveTitle) {
				titleHint = "R"
			} else if isIdleTitle(liveTitle) {
				titleHint = "I"
			}
			convSwitched := sentInitial && (cid != lastSentConvID || lastSentEmpty)
			sig := fmt.Sprintf("%s:%d:%d:%s", cid, fi.Size(), fi.ModTime().UnixNano(), titleHint)
			if !force && !convSwitched && sig == lastSig && bpid == lastSentBound && (hookRun == "" || hookRun == lastSentRun) {
				return true
			}
			parsed, err := mgr.getParsedTranscript(cid)
			if err != nil {
				return true
			}
			runState := parsed.runState
			if hookRun == "running" || titleHint == "R" {
				runState = "running"
			} else if titleHint == "I" && parsed.runState == "idle" {
				runState = "idle"
			}

			var outItems []AgyChatItem
			var hasMore bool
			msgType := "snapshot"
			if !sentInitial || force || convSwitched {
				outItems, hasMore = sliceChatItems(parsed.items, 0, initLimit)
				msgType = "snapshot"
			} else {
				// Send only newly appended items plus the last 4 items (in case the latest tool card updated).
				deltaCount := len(parsed.items) - lastTotalCount + 4
				if deltaCount < 4 {
					deltaCount = 4
				}
				if deltaCount > initLimit {
					deltaCount = initLimit
				}
				outItems, hasMore = sliceChatItems(parsed.items, 0, deltaCount)
				msgType = "tail"
			}

			rawItems, _ := json.Marshal(outItems)
			sum := sha256.Sum256(rawItems)
			curHash := fmt.Sprintf("%s|%d|%s|%d|%x", cid, bpid, runState, len(parsed.items), sum)
			if !force && !convSwitched && sentInitial && curHash == lastTailHash && runState == lastSentRun && bpid == lastSentBound {
				lastSig = sig
				return true
			}
			lastSig = sig
			lastSentConvID = cid
			lastSentEmpty = false
			lastSentBound = bpid
			lastSentRun = runState
			lastTailHash = curHash
			lastTotalCount = len(parsed.items)
			sentInitial = true

			ctxStats, bgTasks := telemetry.getForConversation(cid)
			payload, _ := json.Marshal(map[string]any{
				"type":                msgType,
				"conversation_id":     cid,
				"provider":            prov,
				"title":               parsed.title,
				"bound_pid":           bpid,
				"run_state":           runState,
				"last_seq":            parsed.lastSeq,
				"total_count":         len(parsed.items),
				"has_more":            hasMore,
				"items":               outItems,
				"pending_question":    findPendingQuestion(parsed.items),
				"context":             ctxStats,
				"running_tasks_count": countRunningTasks(bgTasks),
			})
			return ws.WriteFrame(wsOpText, payload) == nil
		}

		if !pushUpdate(true) {
			return
		}

		pollTick := time.NewTicker(500 * time.Millisecond)
		defer pollTick.Stop()
		pingTick := time.NewTicker(20 * time.Second)
		defer pingTick.Stop()

		for {
			select {
			case <-done:
				return
			case <-notifyCh:
				if !pushUpdate(false) {
					return
				}
			case <-pollTick.C:
				if !pushUpdate(false) {
					return
				}
			case <-pingTick.C:
				if err := ws.WriteFrame(wsOpPing, []byte("ka")); err != nil {
					return
				}
			}
		}
	})
	return mgr
}
