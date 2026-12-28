package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	authPromptDefaultTTL    = 180 * time.Second
	authMobileActiveWindow  = 45 * time.Second
	authPromptDebounce      = 350 * time.Millisecond
	authEventPostTimeout    = 350 * time.Millisecond
	authOAuthForwardCap     = 16 * 1024
	authOAuthSuppressTTL    = 60 * time.Second
	authCancelSuppressTTL   = 15 * time.Second
)

// PendingAuthField describes one structured input row inside a secure mobile auth form.
type PendingAuthField struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Kind        string `json:"kind"` // "text" | "password" | "otp" | "callback_url"
	Placeholder string `json:"placeholder,omitempty"`
	Required    bool   `json:"required"`
	Value       string `json:"value,omitempty"` // non-secret prefill only
}

// PendingAuthPrompt is an ephemeral, memory-only authentication prompt pushed to mobile.
// Secrets submitted in response NEVER touch disk, transcripts, drafts, queues, or logs.
type PendingAuthPrompt struct {
	PromptID     string             `json:"prompt_id"`
	WTPID        uint32             `json:"wt_pid"`
	Kind         string             `json:"kind"` // "askpass" | "pty_secret" | "oauth_handoff"
	Title        string             `json:"title"`
	SourceHint   string             `json:"source_hint"`
	ProcessName  string             `json:"process_name,omitempty"`
	Fields       []PendingAuthField `json:"fields,omitempty"`
	AuthorizeURL string             `json:"authorize_url,omitempty"`
	DeviceCode   string             `json:"device_code,omitempty"`
	CallbackHost string             `json:"callback_host,omitempty"`
	CallbackPort uint16             `json:"callback_port,omitempty"`
	CallbackPath string             `json:"callback_path,omitempty"`
	EchoState    string             `json:"echo_state"` // "disabled" | "enabled" | "unknown"
	CreatedAtMs  int64              `json:"created_at_ms"`
	ExpiresAtMs  int64              `json:"expires_at_ms"`
}

type askpassReply struct {
	secret []byte
	ok     bool
}

type activeAuthEntry struct {
	prompt      PendingAuthPrompt
	sig         string
	askpassCh   chan askpassReply // unbuffered, non-nil only for kind == "askpass"
	askpassDone chan struct{}     // closed by OpenAskpass when exiting
	cancelCh    chan struct{}     // closed under manager mu when entry is canceled/consumed
	submitting  bool
	consumed    bool
}

func (e *activeAuthEntry) closeCancelLocked() {
	if e != nil && e.cancelCh != nil {
		select {
		case <-e.cancelCh:
		default:
			close(e.cancelCh)
		}
	}
}

// authPromptManager tracks ephemeral in-memory authentication prompts per terminal tab.
// It never writes secrets or prompt payloads to disk.
type authPromptManager struct {
	mu               sync.Mutex
	byWT             map[uint32]*activeAuthEntry
	byID             map[string]*activeAuthEntry
	suppressed       map[uint32]map[string]int64 // wtPID -> sig -> expireAtMs
	listenPorts      map[uint16]bool
	lastMobileSeenAt time.Time
	onChange         func()
	nowFn            func() time.Time
}

func newAuthPromptManager(onChange func()) *authPromptManager {
	return &authPromptManager{
		byWT:        make(map[uint32]*activeAuthEntry),
		byID:        make(map[string]*activeAuthEntry),
		suppressed:  make(map[uint32]map[string]int64),
		listenPorts: make(map[uint16]bool),
		onChange:    onChange,
		nowFn:       time.Now,
	}
}

// SetListenPorts records the web server's actual listening TCP ports in memory so
// OAuth callback forwarding cannot SSRF back into the daemon even over Relay without web.json.
func (m *authPromptManager) SetListenPorts(ports []uint16) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listenPorts = make(map[uint16]bool, len(ports))
	for _, p := range ports {
		if p != 0 {
			m.listenPorts[p] = true
		}
	}
}

func (m *authPromptManager) isListenPort(port uint16) bool {
	if port == 0 {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.listenPorts[port]
}

func (m *authPromptManager) suppressSigLocked(wtPID uint32, sig string, ttl time.Duration, nowMs int64) {
	if wtPID == 0 || sig == "" || ttl <= 0 {
		return
	}
	if m.suppressed == nil {
		m.suppressed = make(map[uint32]map[string]int64)
	}
	perWT := m.suppressed[wtPID]
	if perWT == nil {
		perWT = make(map[string]int64)
		m.suppressed[wtPID] = perWT
	}
	perWT[sig] = nowMs + ttl.Milliseconds()
}

func (m *authPromptManager) isSuppressedLocked(wtPID uint32, sig string, nowMs int64) bool {
	perWT := m.suppressed[wtPID]
	if len(perWT) == 0 {
		return false
	}
	exp, ok := perWT[sig]
	if !ok {
		return false
	}
	if nowMs >= exp {
		delete(perWT, sig)
		if len(perWT) == 0 {
			delete(m.suppressed, wtPID)
		}
		return false
	}
	return true
}

func (m *authPromptManager) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

func (m *authPromptManager) notifyChange() {
	if m.onChange != nil {
		m.onChange()
	}
}

func (m *authPromptManager) TouchMobileActivity() {
	m.mu.Lock()
	m.lastMobileSeenAt = m.now()
	m.mu.Unlock()
}

func (m *authPromptManager) HasActiveMobile() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lastMobileSeenAt.IsZero() {
		return false
	}
	return m.now().Sub(m.lastMobileSeenAt) <= authMobileActiveWindow
}

func (e *activeAuthEntry) signalAskpassCancel() {
	if e == nil || e.askpassCh == nil {
		return
	}
	go func(ch chan askpassReply, done <-chan struct{}) {
		select {
		case ch <- askpassReply{ok: false}:
		case <-done:
		}
	}(e.askpassCh, e.askpassDone)
}

func (m *authPromptManager) pruneExpiredLocked(nowMs int64) bool {
	changed := false
	for id, e := range m.byID {
		if e.consumed || (e.prompt.ExpiresAtMs > 0 && nowMs >= e.prompt.ExpiresAtMs) {
			e.consumed = true
			e.closeCancelLocked()
			delete(m.byID, id)
			if cur, ok := m.byWT[e.prompt.WTPID]; ok && cur == e {
				delete(m.byWT, e.prompt.WTPID)
			}
			e.signalAskpassCancel()
			changed = true
		}
	}
	for pid, perWT := range m.suppressed {
		for sig, exp := range perWT {
			if nowMs >= exp {
				delete(perWT, sig)
			}
		}
		if len(perWT) == 0 {
			delete(m.suppressed, pid)
		}
	}
	return changed
}

func newAuthPromptID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "ap_" + hex.EncodeToString(b[:])
}

func cloneAuthPrompt(p PendingAuthPrompt) *PendingAuthPrompt {
	cp := p
	if len(p.Fields) > 0 {
		cp.Fields = make([]PendingAuthField, len(p.Fields))
		copy(cp.Fields, p.Fields)
	}
	return &cp
}

func authPromptSignature(p PendingAuthPrompt) string {
	return fmt.Sprintf("%s|%s|%s|%s|%d|%s|%s", p.Kind, p.SourceHint, p.AuthorizeURL, p.DeviceCode, p.CallbackPort, p.CallbackPath, p.EchoState)
}

// GetForWT returns a copy of the active non-expired prompt for wtPID, or nil.
func (m *authPromptManager) GetForWT(wtPID uint32) *PendingAuthPrompt {
	if wtPID == 0 {
		return nil
	}
	nowMs := m.now().UnixMilli()
	m.mu.Lock()
	m.pruneExpiredLocked(nowMs)
	e := m.byWT[wtPID]
	var out *PendingAuthPrompt
	if e != nil && !e.consumed {
		out = cloneAuthPrompt(e.prompt)
	}
	m.mu.Unlock()
	return out
}

// OpenBrokerEvent registers a detected pty_secret or oauth_handoff prompt from a broker tab.
// An active askpass prompt takes precedence and is not overwritten by passive PTY heuristics.
func (m *authPromptManager) OpenBrokerEvent(wtPID uint32, p PendingAuthPrompt) *PendingAuthPrompt {
	if wtPID == 0 {
		return nil
	}
	if p.Kind != "pty_secret" && p.Kind != "oauth_handoff" {
		return nil
	}
	now := m.now()
	nowMs := now.UnixMilli()
	p.WTPID = wtPID
	if p.EchoState == "" {
		p.EchoState = "unknown"
	}
	sig := authPromptSignature(p)

	m.mu.Lock()
	m.pruneExpiredLocked(nowMs)
	if m.isSuppressedLocked(wtPID, sig, nowMs) {
		m.mu.Unlock()
		return nil
	}
	if existing := m.byWT[wtPID]; existing != nil && !existing.consumed {
		if existing.prompt.Kind == "askpass" {
			cp := cloneAuthPrompt(existing.prompt)
			m.mu.Unlock()
			return cp
		}
		if existing.sig == sig {
			existing.prompt.ExpiresAtMs = now.Add(authPromptDefaultTTL).UnixMilli()
			cp := cloneAuthPrompt(existing.prompt)
			m.mu.Unlock()
			return cp
		}
		existing.consumed = true
		existing.closeCancelLocked()
		delete(m.byID, existing.prompt.PromptID)
	}
	p.PromptID = newAuthPromptID()
	p.CreatedAtMs = nowMs
	p.ExpiresAtMs = now.Add(authPromptDefaultTTL).UnixMilli()
	entry := &activeAuthEntry{
		prompt:   p,
		sig:      sig,
		cancelCh: make(chan struct{}),
	}
	m.byWT[wtPID] = entry
	m.byID[p.PromptID] = entry
	cp := cloneAuthPrompt(p)
	m.mu.Unlock()
	m.notifyChange()
	return cp
}

// ClearBrokerEvent removes an active passive broker prompt (pty_secret / oauth_handoff) for wtPID.
// Active askpass prompts remain until explicitly answered, canceled, or timed out.
func (m *authPromptManager) ClearBrokerEvent(wtPID uint32) bool {
	if wtPID == 0 {
		return false
	}
	m.mu.Lock()
	existing := m.byWT[wtPID]
	if existing == nil || existing.prompt.Kind == "askpass" {
		m.mu.Unlock()
		return false
	}
	existing.consumed = true
	existing.closeCancelLocked()
	delete(m.byWT, wtPID)
	delete(m.byID, existing.prompt.PromptID)
	m.mu.Unlock()
	m.notifyChange()
	return true
}

// OpenAskpass registers an askpass prompt for wtPID and blocks until mobile submits, cancels,
// context cancels, or TTL expires. Returns (secretBytes, ok, error); caller MUST clear(secretBytes).
func (m *authPromptManager) OpenAskpass(ctx context.Context, wtPID uint32, promptText, procName string, force bool) ([]byte, bool, error) {
	if wtPID == 0 {
		return nil, false, errors.New("missing wt_pid")
	}
	now := m.now()
	nowMs := now.UnixMilli()

	m.mu.Lock()
	m.pruneExpiredLocked(nowMs)
	if !force {
		if m.lastMobileSeenAt.IsZero() || now.Sub(m.lastMobileSeenAt) > authMobileActiveWindow {
			m.mu.Unlock()
			return nil, false, errNoActiveMobileClient
		}
	}
	if prev := m.byWT[wtPID]; prev != nil {
		prev.consumed = true
		prev.closeCancelLocked()
		delete(m.byID, prev.prompt.PromptID)
		prev.signalAskpassCancel()
	}
	p := buildAskpassPrompt(wtPID, promptText, procName, now)
	entry := &activeAuthEntry{
		prompt:      p,
		sig:         authPromptSignature(p),
		askpassCh:   make(chan askpassReply),
		askpassDone: make(chan struct{}),
	}
	m.byWT[wtPID] = entry
	m.byID[p.PromptID] = entry
	m.mu.Unlock()
	m.notifyChange()

	defer func() {
		close(entry.askpassDone)
		changed := false
		m.mu.Lock()
		if cur := m.byID[p.PromptID]; cur == entry {
			delete(m.byID, p.PromptID)
			changed = true
		}
		if cur := m.byWT[wtPID]; cur == entry {
			delete(m.byWT, wtPID)
			changed = true
		}
		m.mu.Unlock()
		if changed {
			m.notifyChange()
		}
	}()

	timer := time.NewTimer(authPromptDefaultTTL)
	defer timer.Stop()

	select {
	case rep := <-entry.askpassCh:
		if !rep.ok {
			clear(rep.secret)
			return nil, false, nil
		}
		return rep.secret, true, nil
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case <-timer.C:
		return nil, false, errAuthPromptTimeout
	}
}

var (
	errNoActiveMobileClient = errors.New("no active mobile client")
	errAuthPromptTimeout    = errors.New("auth prompt timed out")
	errAuthPromptNotFound   = errors.New("auth prompt expired or not found")
	errAuthEchoConfirmReq   = errors.New("terminal echo is enabled; confirm before sending secret")
)

func buildAskpassPrompt(wtPID uint32, rawPrompt, procName string, now time.Time) PendingAuthPrompt {
	hint := sanitizeAuthHint(rawPrompt)
	if hint == "" {
		hint = "请输入认证密码"
	}
	lower := strings.ToLower(hint)
	title := "SSH / CLI 密钥认证"
	fieldKey := "password"
	fieldLabel := "密码 / 口令"
	fieldKind := "password"
	placeholder := "输入密码（不进入聊天记录）"
	if strings.Contains(lower, "continue connecting") || strings.Contains(lower, "(yes/no") {
		title = "SSH 主机指纹确认"
		fieldKey = "answer"
		fieldLabel = "确认输入"
		fieldKind = "text"
		placeholder = "输入 yes 或 no"
	} else if strings.Contains(lower, "passphrase") {
		title = "SSH 私钥口令"
		fieldLabel = "私钥口令"
	} else if strings.Contains(lower, "password") || strings.Contains(lower, "passcode") || strings.Contains(lower, "secret") {
		title = "SSH / CLI 密钥认证"
		fieldLabel = "密码 / 口令"
	} else if strings.Contains(lower, "token") {
		title = "访问令牌认证"
		fieldLabel = "Token"
	} else if strings.Contains(lower, "username") || strings.Contains(lower, "login") {
		title = "CLI 账号认证"
		fieldKey = "username"
		fieldLabel = "用户名"
		fieldKind = "text"
		placeholder = "输入用户名"
	}
	return PendingAuthPrompt{
		PromptID:    newAuthPromptID(),
		WTPID:       wtPID,
		Kind:        "askpass",
		Title:       title,
		SourceHint:  hint,
		ProcessName: strings.TrimSpace(procName),
		Fields: []PendingAuthField{{
			Key:         fieldKey,
			Label:       fieldLabel,
			Kind:        fieldKind,
			Placeholder: placeholder,
			Required:    true,
		}},
		EchoState:   "disabled",
		CreatedAtMs: now.UnixMilli(),
		ExpiresAtMs: now.Add(authPromptDefaultTTL).UnixMilli(),
	}
}

func sanitizeSingleLineSecret(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\r' || r == '\n' || r == 0 || r == 0x1b || r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func sanitizeAuthHint(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	if len(s) > 180 {
		s = truncateUTF8Bytes(s, 180) + "…"
	}
	return s
}

// Submit consumes an active prompt (or handles manual_mode) and delivers the credentials
// via askpass pipe or atomic echo-checked PTY sideband write. Returns HTTP status code and error.
func (m *authPromptManager) Submit(
	promptID string,
	wtPID uint32,
	manualMode bool,
	confirmEchoOn bool,
	values map[string]string,
	ptyWriter func(uint32, []byte, bool) error,
) (int, error) {
	if wtPID == 0 {
		return http.StatusBadRequest, errors.New("missing wt_pid")
	}
	if len(values) == 0 {
		return http.StatusBadRequest, errors.New("missing values")
	}
	nowMs := m.now().UnixMilli()

	// Manual mode: user tapped the lock button directly without an active detected prompt.
	if manualMode && strings.TrimSpace(promptID) == "" {
		// Copy scalar fields inside lock to avoid any data race after Unlock.
		var (
			hasActive       bool
			activeConsumed  bool
			activeKind      string
			activeEchoState string
		)
		m.mu.Lock()
		m.pruneExpiredLocked(nowMs)
		if active := m.byWT[wtPID]; active != nil {
			hasActive = true
			activeConsumed = active.consumed
			activeKind = active.prompt.Kind
			activeEchoState = active.prompt.EchoState
		}
		m.mu.Unlock()

		if hasActive && !activeConsumed && activeKind == "askpass" {
			return http.StatusConflict, errors.New("当前终端存在等待确认的 askpass 认证卡片，请直接通过认证卡片提交")
		}
		if !confirmEchoOn && (!hasActive || activeEchoState != "disabled") {
			return http.StatusConflict, errAuthEchoConfirmReq
		}
		// Manual mode strictly accepts a single credential line per submission so we never
		// blindly sleep between username and password and risk plaintext password echo.
		var nonEmpty []string
		for _, key := range []string{"password", "secret", "username"} {
			if v := sanitizeSingleLineSecret(values[key]); v != "" {
				nonEmpty = append(nonEmpty, v)
			}
		}
		if len(nonEmpty) == 0 {
			return http.StatusBadRequest, errors.New("empty secret input")
		}
		if len(nonEmpty) > 1 {
			return http.StatusBadRequest, errors.New("手动安全输入仅支持单步提交单个凭据字段")
		}
		if ptyWriter == nil {
			return http.StatusInternalServerError, errors.New("pty writer unavailable")
		}
		line := append([]byte(nonEmpty[0]), '\r')
		defer clear(line)
		if err := ptyWriter(wtPID, line, confirmEchoOn); err != nil {
			if errors.Is(err, errAuthEchoConfirmReq) {
				return http.StatusConflict, errAuthEchoConfirmReq
			}
			return http.StatusBadGateway, err
		}
		if hasActive {
			m.ClearBrokerEvent(wtPID)
		}
		return http.StatusOK, nil
	}

	promptID = strings.TrimSpace(promptID)
	if promptID == "" {
		return http.StatusBadRequest, errors.New("missing prompt_id")
	}

	m.mu.Lock()
	m.pruneExpiredLocked(nowMs)
	entry := m.byID[promptID]
	if entry == nil || entry.consumed || entry.prompt.WTPID != wtPID {
		m.mu.Unlock()
		return http.StatusGone, errAuthPromptNotFound
	}
	if entry.submitting {
		m.mu.Unlock()
		return http.StatusConflict, errors.New("auth prompt submission already in progress")
	}
	if entry.prompt.Kind == "oauth_handoff" {
		m.mu.Unlock()
		return http.StatusBadRequest, errors.New("use oauth-callback endpoint for oauth_handoff")
	}

	if entry.prompt.Kind == "askpass" {
		// Validate value BEFORE marking consumed so empty input does not destroy a live prompt.
		val := ""
		if len(entry.prompt.Fields) > 0 {
			val = sanitizeSingleLineSecret(values[entry.prompt.Fields[0].Key])
		}
		if val == "" {
			val = sanitizeSingleLineSecret(values["password"])
		}
		if val == "" {
			val = sanitizeSingleLineSecret(values["secret"])
		}
		if val == "" {
			m.mu.Unlock()
			return http.StatusBadRequest, errors.New("empty secret value")
		}
		entry.consumed = true
		delete(m.byID, promptID)
		if cur := m.byWT[wtPID]; cur == entry {
			delete(m.byWT, wtPID)
		}
		askCh := entry.askpassCh
		askDone := entry.askpassDone
		m.mu.Unlock()
		m.notifyChange()

		secretBytes := []byte(val)
		if askCh == nil {
			clear(secretBytes)
			return http.StatusGone, errAuthPromptNotFound
		}
		select {
		case askCh <- askpassReply{secret: secretBytes, ok: true}:
			return http.StatusOK, nil
		case <-askDone:
			clear(secretBytes)
			return http.StatusGone, errAuthPromptNotFound
		}
	}

	// pty_secret: validate required fields and echo state BEFORE locking/consuming the prompt.
	var lines [][]byte
	defer func() {
		for _, ln := range lines {
			clear(ln)
		}
	}()
	hasSecretField := false
	for _, f := range entry.prompt.Fields {
		v := sanitizeSingleLineSecret(values[f.Key])
		if v == "" && f.Required {
			m.mu.Unlock()
			return http.StatusBadRequest, fmt.Errorf("missing required field: %s", f.Key)
		}
		if (f.Kind == "password" || f.Kind == "otp") && v != "" {
			hasSecretField = true
		}
		if v != "" || f.Required {
			lines = append(lines, append([]byte(v), '\r'))
		}
	}
	if len(lines) == 0 {
		m.mu.Unlock()
		return http.StatusBadRequest, errors.New("empty values")
	}
	if hasSecretField && entry.prompt.EchoState != "disabled" && !confirmEchoOn {
		m.mu.Unlock()
		return http.StatusConflict, errAuthEchoConfirmReq
	}
	if ptyWriter == nil {
		m.mu.Unlock()
		return http.StatusInternalServerError, errors.New("pty writer unavailable")
	}
	entry.submitting = true
	cancelCh := entry.cancelCh
	m.mu.Unlock()

	for i, ln := range lines {
		// Re-check consumed before each field write so concurrent Cancel never lets a later
		// password field be written into a shell that already received Ctrl+C.
		m.mu.Lock()
		if entry.consumed {
			entry.submitting = false
			m.mu.Unlock()
			return http.StatusGone, errAuthPromptNotFound
		}
		m.mu.Unlock()

		// Enforce live echo check at the broker for secret-bearing submissions; non-secret fields
		// (e.g. yes/no host-key confirmation or username) pass confirmEchoOn=true.
		stepConfirm := confirmEchoOn || !hasSecretField
		if err := ptyWriter(wtPID, ln, stepConfirm); err != nil {
			m.mu.Lock()
			entry.submitting = false
			if errors.Is(err, errAuthEchoConfirmReq) && !entry.consumed {
				entry.prompt.EchoState = "enabled"
			}
			m.mu.Unlock()
			if errors.Is(err, errAuthEchoConfirmReq) {
				m.notifyChange()
				return http.StatusConflict, errAuthEchoConfirmReq
			}
			return http.StatusBadGateway, err
		}
		if i+1 < len(lines) {
			timer := time.NewTimer(180 * time.Millisecond)
			if cancelCh != nil {
				select {
				case <-timer.C:
				case <-cancelCh:
					timer.Stop()
					m.mu.Lock()
					entry.submitting = false
					m.mu.Unlock()
					return http.StatusGone, errAuthPromptNotFound
				}
			} else {
				<-timer.C
			}
		}
	}

	m.mu.Lock()
	wasConsumed := entry.consumed
	entry.submitting = false
	entry.consumed = true
	entry.closeCancelLocked()
	delete(m.byID, promptID)
	if cur := m.byWT[wtPID]; cur == entry {
		delete(m.byWT, wtPID)
	}
	m.mu.Unlock()
	m.notifyChange()
	if wasConsumed {
		return http.StatusGone, errAuthPromptNotFound
	}
	return http.StatusOK, nil
}

// Cancel dismisses an active prompt; for askpass it unblocks the helper with exit 1.
func (m *authPromptManager) Cancel(promptID string, wtPID uint32, sendCtrlC bool, ptyWriter func(uint32, []byte) error) bool {
	nowMs := m.now().UnixMilli()
	m.mu.Lock()
	m.pruneExpiredLocked(nowMs)
	var entry *activeAuthEntry
	if strings.TrimSpace(promptID) != "" {
		entry = m.byID[strings.TrimSpace(promptID)]
		if entry != nil && wtPID != 0 && entry.prompt.WTPID != wtPID {
			entry = nil
		}
	} else if wtPID != 0 {
		entry = m.byWT[wtPID]
	}
	if entry == nil {
		m.mu.Unlock()
		return false
	}
	entry.consumed = true
	entry.closeCancelLocked()
	if entry.prompt.Kind == "oauth_handoff" {
		m.suppressSigLocked(entry.prompt.WTPID, entry.sig, authOAuthSuppressTTL, nowMs)
	} else if entry.prompt.Kind == "pty_secret" {
		m.suppressSigLocked(entry.prompt.WTPID, entry.sig, authCancelSuppressTTL, nowMs)
	}
	delete(m.byID, entry.prompt.PromptID)
	if cur := m.byWT[entry.prompt.WTPID]; cur == entry {
		delete(m.byWT, entry.prompt.WTPID)
	}
	targetPID := entry.prompt.WTPID
	kind := entry.prompt.Kind
	m.mu.Unlock()
	m.notifyChange()

	entry.signalAskpassCancel()
	if sendCtrlC && kind != "askpass" && targetPID != 0 && ptyWriter != nil {
		_ = ptyWriter(targetPID, []byte{0x03})
	}
	return true
}

func isSafeOAuthCallbackPath(u *url.URL) (string, bool) {
	rawPath := u.EscapedPath()
	if rawPath == "" {
		rawPath = "/"
	}
	decodedPath := u.Path
	if decodedPath == "" {
		decodedPath = "/"
	}
	for _, p := range []string{rawPath, decodedPath} {
		if !strings.HasPrefix(p, "/") {
			return "", false
		}
		if strings.Contains(p, "..") || strings.Contains(p, "//") || strings.Contains(p, "\\") {
			return "", false
		}
		for _, r := range p {
			if r < 0x20 || r == 0x7f {
				return "", false
			}
		}
	}
	return rawPath, true
}

func hasForbiddenURLCharsOrAuthorityAt(rawURL string) bool {
	if rawURL == "" || strings.Contains(rawURL, "\\") {
		return true
	}
	for _, r := range rawURL {
		if r <= 0x20 || r == 0x7f {
			return true
		}
	}
	schemeSep := strings.Index(rawURL, "://")
	if schemeSep < 0 {
		return true
	}
	rest := rawURL[schemeSep+3:]
	if idx := strings.IndexAny(rest, "/?#"); idx >= 0 {
		rest = rest[:idx]
	}
	if rest == "" || strings.Contains(rest, "@") {
		return true
	}
	return false
}

func parseSafeOAuthAuthorizeURL(rawURL string) (*url.URL, bool) {
	if hasForbiddenURLCharsOrAuthorityAt(rawURL) {
		return nil, false
	}
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Scheme, "https") {
		return nil, false
	}
	if u.User != nil || u.Opaque != "" || strings.TrimSpace(u.Hostname()) == "" {
		return nil, false
	}
	return u, true
}

// ForwardOAuthCallback validates and forwards a localhost OAuth callback URL once to the
// exact (CallbackPort, CallbackPath) extracted from the terminal's original OAuth prompt.
func (m *authPromptManager) ForwardOAuthCallback(
	promptID string,
	wtPID uint32,
	rawCallbackURL string,
	selfWebPort uint16,
	forbiddenPorts map[uint16]bool,
) (int, string, error) {
	promptID = strings.TrimSpace(promptID)
	rawCallbackURL = strings.TrimSpace(rawCallbackURL)
	if promptID == "" || wtPID == 0 || rawCallbackURL == "" {
		return http.StatusBadRequest, "", errors.New("missing prompt_id, wt_pid, or callback_url")
	}
	if hasForbiddenURLCharsOrAuthorityAt(rawCallbackURL) {
		return http.StatusBadRequest, "", errors.New("invalid callback_url")
	}
	u, err := url.Parse(rawCallbackURL)
	if err != nil {
		return http.StatusBadRequest, "", errors.New("invalid callback_url")
	}
	if !strings.EqualFold(u.Scheme, "http") {
		return http.StatusBadRequest, "", errors.New("callback_url must use http://localhost")
	}
	if u.User != nil || u.Fragment != "" {
		return http.StatusBadRequest, "", errors.New("callback_url must not contain userinfo or fragment")
	}
	hostLower := strings.ToLower(u.Hostname())
	if hostLower != "localhost" && hostLower != "127.0.0.1" && hostLower != "::1" {
		return http.StatusBadRequest, "", errors.New("callback_url host must be localhost or loopback")
	}
	portNum, err := strconv.Atoi(u.Port())
	if err != nil || portNum < 1024 || portNum > 65535 {
		return http.StatusBadRequest, "", errors.New("callback_url port must be in 1024..65535")
	}
	cbPort := uint16(portNum)
	rawPath, pathOK := isSafeOAuthCallbackPath(u)
	if !pathOK {
		return http.StatusBadRequest, "", errors.New("invalid callback_url path")
	}
	if (selfWebPort != 0 && cbPort == selfWebPort) || m.isListenPort(cbPort) {
		return http.StatusForbidden, "", errors.New("refused to forward callback to iflyterm web port")
	}
	if forbiddenPorts[cbPort] {
		return http.StatusForbidden, "", errors.New("refused to forward callback to internal service port")
	}

	nowMs := m.now().UnixMilli()
	m.mu.Lock()
	m.pruneExpiredLocked(nowMs)
	entry := m.byID[promptID]
	if entry == nil || entry.consumed || entry.prompt.WTPID != wtPID {
		m.mu.Unlock()
		return http.StatusGone, "", errAuthPromptNotFound
	}
	if entry.prompt.Kind != "oauth_handoff" || entry.prompt.CallbackPort == 0 {
		m.mu.Unlock()
		return http.StatusBadRequest, "", errors.New("prompt does not accept an oauth callback")
	}
	if cbPort != entry.prompt.CallbackPort {
		m.mu.Unlock()
		return http.StatusForbidden, "", fmt.Errorf("callback port mismatch (expected %d)", entry.prompt.CallbackPort)
	}
	expectedPath := entry.prompt.CallbackPath
	if expectedPath == "" {
		expectedPath = "/"
	}
	if rawPath != expectedPath {
		m.mu.Unlock()
		return http.StatusForbidden, "", errors.New("callback path mismatch")
	}
	forwardHost := hostLower
	if forwardHost == "" {
		forwardHost = strings.ToLower(entry.prompt.CallbackHost)
	}
	// Atomically consume before dialing so one-time OAuth code can never be replayed.
	entry.consumed = true
	entry.closeCancelLocked()
	m.suppressSigLocked(wtPID, entry.sig, authOAuthSuppressTTL, nowMs)
	delete(m.byID, promptID)
	if cur := m.byWT[wtPID]; cur == entry {
		delete(m.byWT, wtPID)
	}
	m.mu.Unlock()
	m.notifyChange()

	statusCode, summary, fwdErr := doLocalhostOAuthForward(forwardHost, cbPort, rawPath, u.RawQuery)
	if fwdErr != nil {
		return http.StatusBadGateway, "", fwdErr
	}
	return statusCode, summary, nil
}

func doLocalhostOAuthForward(callbackHost string, port uint16, path, rawQuery string) (int, string, error) {
	tr := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	headerHost := strings.ToLower(strings.TrimSpace(callbackHost))
	if headerHost != "localhost" && headerHost != "127.0.0.1" && headerHost != "::1" {
		headerHost = "localhost"
	}
	reqHostHeader := net.JoinHostPort(headerHost, strconv.Itoa(int(port)))
	buildReq := func(addrHost string) (*http.Request, error) {
		target := fmt.Sprintf("http://%s:%d%s", addrHost, port, path)
		if rawQuery != "" {
			target += "?" + rawQuery
		}
		req, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		req.Host = reqHostHeader
		return req, nil
	}

	firstAddr, secondAddr := "127.0.0.1", "[::1]"
	if headerHost == "::1" {
		firstAddr, secondAddr = "[::1]", "127.0.0.1"
	}
	req1, err := buildReq(firstAddr)
	if err != nil {
		return 0, "", errors.New("failed to build loopback callback request")
	}
	resp, err := client.Do(req1)
	if err != nil {
		var opErr *net.OpError
		if errors.As(err, &opErr) && opErr.Op == "dial" {
			// Node.js (e.g. wrangler) may bind only IPv4 or only IPv6 loopback on some setups.
			req2, r2err := buildReq(secondAddr)
			if r2err == nil {
				resp, err = client.Do(req2)
			}
		}
	}
	if err != nil {
		return 0, "", errors.New("本地回调端口未响应，请确认电脑端登录命令仍在等待授权")
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, authOAuthForwardCap))
	summary := fmt.Sprintf("HTTP %d", resp.StatusCode)
	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		summary = "本地 OAuth 回调已成功送达"
	} else if len(bodyBytes) > 0 {
		summary = fmt.Sprintf("本地回调返回 HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, summary, nil
}

func collectForbiddenOAuthPorts() map[uint16]bool {
	out := make(map[uint16]bool)
	for _, sf := range loadLiveSessionFiles() {
		if _, pStr, err := net.SplitHostPort(sf.Addr); err == nil {
			if p, perr := strconv.Atoi(pStr); perr == nil && p > 0 && p < 65536 {
				out[uint16(p)] = true
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(stateRootDirReadOnly(), "relay-admin.json")); err == nil {
		var adm struct {
			Addr string `json:"addr"`
		}
		if json.Unmarshal(raw, &adm) == nil {
			if _, pStr, err := net.SplitHostPort(adm.Addr); err == nil {
				if p, perr := strconv.Atoi(pStr); perr == nil && p > 0 && p < 65536 {
					out[uint16(p)] = true
				}
			}
		}
	}
	return out
}

// ---------- Terminal Prompt & OAuth Detection ----------

var (
	authShellPromptRe   = regexp.MustCompile(`(?i)^(PS\s+[A-Z]:\\|[^@\s]+@[^:\s]+:[^\s]*[\$#]\s*$|\$\s*$|#\s*$|>\s*$)`)
	authPasswordLineRe  = regexp.MustCompile(`(?i)(?:^|\s|\]|\b)(?:(?:password|passphrase|passcode|pin|secret|token|pat|api[_ -]?key)\b|密码|口令)(?:[^:：]|https?://|[A-Za-z]:\\){0,120}[:：]\s*$`)
	authUsernameLineRe  = regexp.MustCompile(`(?i)(?:^|\s|\b)(?:(?:username|user\s*name|login|account|email)\b|用户名|账号)(?:[^:：]|https?://|[A-Za-z]:\\){0,120}[:：]\s*$`)
	authOTPLineRe       = regexp.MustCompile(`(?i)(?:^|\s|\b)(?:(?:otp|2fa|mfa|verification\s*code|auth(?:entication)?\s*code)\b|验证码|动态口令)(?:[^:：]|https?://|[A-Za-z]:\\){0,80}[:：]\s*$`)
	authHostKeyLineRe   = regexp.MustCompile(`(?i)are you sure you want to continue connecting\s*\(yes/no`)
	authHTTPSURLRe      = regexp.MustCompile(`https://[^\s"'<>\]\)]+`)
	authDeviceCodeRe    = regexp.MustCompile(`\b([A-Z0-9]{4}-[A-Z0-9]{4})\b`)
	authDeviceContextRe = regexp.MustCompile(`(?i)(one-time code|device code|enter the code|verification|authorize|login/device|activate)`)
)

// parseTerminalAuthPrompt inspects visible vtTextScreen lines around the cursor and returns
// an ephemeral PendingAuthPrompt if an interactive credential or OAuth login prompt is waiting.
func parseTerminalAuthPrompt(lines []string, cursorRow, cols int, echoState, fgProc string) *PendingAuthPrompt {
	if len(lines) == 0 {
		return nil
	}
	if echoState == "" {
		echoState = "unknown"
	}
	if cursorRow < 0 || cursorRow >= len(lines) {
		cursorRow = len(lines) - 1
	}

	// 1. Inspect cursor line first; if the terminal has already returned to an interactive shell
	// prompt (e.g. after OAuth finished or `cat` printed old logs containing OAuth URLs), bail out
	// immediately instead of re-triggering stale OAuth handoff prompts from scrollback.
	promptLine := strings.TrimSpace(lines[cursorRow])
	if promptLine == "" && cursorRow > 0 {
		prev := strings.TrimSpace(lines[cursorRow-1])
		if prev != "" {
			promptLine = prev
		}
	}
	if promptLine != "" && authShellPromptRe.MatchString(promptLine) {
		return nil
	}

	// 2. Check for OAuth handoff (wrangler / gh / az / gcloud / feishu-login) in the last 24 lines.
	if oauth := detectOAuthHandoffPrompt(lines, cursorRow, cols, fgProc); oauth != nil {
		return oauth
	}

	if promptLine == "" {
		return nil
	}

	if authHostKeyLineRe.MatchString(promptLine) {
		return &PendingAuthPrompt{
			Kind:        "pty_secret",
			Title:       "SSH 主机指纹确认",
			SourceHint:  sanitizeAuthHint(promptLine),
			ProcessName: fgProc,
			Fields: []PendingAuthField{{
				Key:         "answer",
				Label:       "确认输入",
				Kind:        "text",
				Placeholder: "输入 yes 或 no",
				Required:    true,
			}},
			EchoState: echoState,
		}
	}

	if authOTPLineRe.MatchString(promptLine) {
		return &PendingAuthPrompt{
			Kind:        "pty_secret",
			Title:       "二次验证码输入",
			SourceHint:  sanitizeAuthHint(promptLine),
			ProcessName: fgProc,
			Fields: []PendingAuthField{{
				Key:         "otp",
				Label:       "验证码 / OTP",
				Kind:        "otp",
				Placeholder: "输入一次性验证码",
				Required:    true,
			}},
			EchoState: echoState,
		}
	}

	if authPasswordLineRe.MatchString(promptLine) {
		title := "终端安全密码输入"
		lower := strings.ToLower(promptLine + " " + fgProc)
		switch {
		case strings.Contains(lower, "ssh") || strings.Contains(lower, "passphrase"):
			title = "SSH 密码 / 口令认证"
		case strings.Contains(lower, "sudo"):
			title = "sudo 管理员密码"
		case strings.Contains(lower, "devops"):
			title = "DevOps 登录认证"
		case strings.Contains(lower, "git"):
			title = "Git 凭据认证"
		case strings.Contains(lower, "docker"):
			title = "Docker 登录密码"
		}
		return &PendingAuthPrompt{
			Kind:        "pty_secret",
			Title:       title,
			SourceHint:  sanitizeAuthHint(promptLine),
			ProcessName: fgProc,
			Fields: []PendingAuthField{{
				Key:         "password",
				Label:       "密码 / 口令",
				Kind:        "password",
				Placeholder: "输入密码（不进入聊天记录）",
				Required:    true,
			}},
			EchoState: echoState,
		}
	}

	if authUsernameLineRe.MatchString(promptLine) {
		return &PendingAuthPrompt{
			Kind:        "pty_secret",
			Title:       "终端账号输入",
			SourceHint:  sanitizeAuthHint(promptLine),
			ProcessName: fgProc,
			Fields: []PendingAuthField{{
				Key:         "username",
				Label:       "用户名 / 账号",
				Kind:        "text",
				Placeholder: "输入用户名",
				Required:    true,
			}},
			EchoState: echoState,
		}
	}

	// Strong Unix kernel signal: ECHO is explicitly disabled (with ICANON=1) and a non-shell line ends with ':' or '?'.
	if echoState == "disabled" && (strings.HasSuffix(promptLine, ":") || strings.HasSuffix(promptLine, "：") || strings.HasSuffix(promptLine, "?")) {
		return &PendingAuthPrompt{
			Kind:        "pty_secret",
			Title:       "终端安全密文输入",
			SourceHint:  sanitizeAuthHint(promptLine),
			ProcessName: fgProc,
			Fields: []PendingAuthField{{
				Key:         "password",
				Label:       "密文输入",
				Kind:        "password",
				Placeholder: "输入密码或口令（不留存）",
				Required:    true,
			}},
			EchoState: "disabled",
		}
	}

	return nil
}

// joinWrappedTerminalLines stitches URLs that soft-wrapped across 80-120 column vtTextScreen rows.
func joinWrappedTerminalLines(lines []string, cols int) string {
	if cols < 40 {
		cols = 80
	}
	var b strings.Builder
	inURL := false
	for i, raw := range lines {
		trimmedRight := strings.TrimRight(raw, " \t")
		trimmed := strings.TrimSpace(trimmedRight)
		if trimmed == "" {
			inURL = false
			b.WriteByte('\n')
			continue
		}
		if i > 0 && inURL && !strings.HasPrefix(raw, " ") && !strings.HasPrefix(raw, "\t") &&
			!strings.Contains(trimmed, " ") && !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
			// Continuation fragment of a wrapped URL.
			b.WriteString(trimmed)
		} else {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(trimmed)
		}
		lastSeg := trimmed
		if idx := strings.LastIndexAny(lastSeg, " \t"); idx >= 0 {
			lastSeg = lastSeg[idx+1:]
		}
		trimmedSeg := strings.TrimLeft(lastSeg, "\"'(<[")
		if strings.HasPrefix(trimmedSeg, "https://") && len([]rune(trimmedRight)) >= cols-4 {
			inURL = true
		} else if inURL && len([]rune(trimmedRight)) >= cols-4 && !strings.Contains(trimmed, " ") {
			inURL = true
		} else {
			inURL = false
		}
	}
	return b.String()
}

func detectOAuthHandoffPrompt(lines []string, cursorRow, cols int, fgProc string) *PendingAuthPrompt {
	start := cursorRow - 20
	if start < 0 {
		start = 0
	}
	end := cursorRow + 1
	if end > len(lines) {
		end = len(lines)
	}
	window := lines[start:end]
	joined := joinWrappedTerminalLines(window, cols)
	urls := authHTTPSURLRe.FindAllString(joined, -1)
	if len(urls) == 0 {
		return nil
	}

	// 1. Localhost OAuth callback (e.g. wrangler login / gcloud / feishu-login).
	for i := len(urls) - 1; i >= 0; i-- {
		rawURL := strings.TrimRight(urls[i], ".,;)")
		parsed, ok := parseSafeOAuthAuthorizeURL(rawURL)
		if !ok {
			continue
		}
		redir := parsed.Query().Get("redirect_uri")
		if redir == "" || hasForbiddenURLCharsOrAuthorityAt(redir) {
			continue
		}
		ru, rerr := url.Parse(redir)
		if rerr != nil || !strings.EqualFold(ru.Scheme, "http") || ru.User != nil {
			continue
		}
		rHost := strings.ToLower(ru.Hostname())
		if rHost != "localhost" && rHost != "127.0.0.1" && rHost != "::1" {
			continue
		}
		portNum, perr := strconv.Atoi(ru.Port())
		if perr != nil || portNum < 1024 || portNum > 65535 {
			continue
		}
		cbPath, pathOK := isSafeOAuthCallbackPath(ru)
		if !pathOK {
			continue
		}
		title := "远程浏览器 OAuth 登录"
		lowerHost := strings.ToLower(parsed.Hostname())
		switch {
		case strings.Contains(lowerHost, "cloudflare"):
			title = "Wrangler / Cloudflare 浏览器登录"
		case strings.Contains(lowerHost, "github"):
			title = "GitHub 浏览器登录"
		case strings.Contains(lowerHost, "feishu") || strings.Contains(lowerHost, "lark"):
			title = "飞书 OAuth 浏览器登录"
		case strings.Contains(lowerHost, "google"):
			title = "Google 浏览器登录"
		}
		return &PendingAuthPrompt{
			Kind:         "oauth_handoff",
			Title:        title,
			SourceHint:   fmt.Sprintf("授权页：%s · 本地回调端口 %d", parsed.Hostname(), portNum),
			ProcessName:  fgProc,
			AuthorizeURL: rawURL,
			CallbackHost: rHost,
			CallbackPort: uint16(portNum),
			CallbackPath: cbPath,
			Fields: []PendingAuthField{{
				Key:         "callback_url",
				Label:       "回调地址",
				Kind:        "callback_url",
				Placeholder: fmt.Sprintf("授权后粘贴 http://%s%s?...", net.JoinHostPort(rHost, strconv.Itoa(portNum)), cbPath),
				Required:    true,
			}},
			EchoState: "unknown",
		}
	}

	// 2. Device Code login (e.g. gh auth login / az login / iflyterm relay login).
	if authDeviceContextRe.MatchString(joined) {
		if m := authDeviceCodeRe.FindStringSubmatch(joined); len(m) == 2 {
			for i := len(urls) - 1; i >= 0; i-- {
				authURL := strings.TrimRight(urls[i], ".,;)")
				parsed, ok := parseSafeOAuthAuthorizeURL(authURL)
				if !ok {
					continue
				}
				// Avoid hijacking iFlyTerm's own relay authorize URL which already has dedicated QR handling.
				if strings.EqualFold(parsed.Hostname(), "auth.ifly.qzz.io") {
					return nil
				}
				return &PendingAuthPrompt{
					Kind:         "oauth_handoff",
					Title:        "远程设备码授权登录",
					SourceHint:   fmt.Sprintf("打开授权页并输入设备码 %s", m[1]),
					ProcessName:  fgProc,
					AuthorizeURL: authURL,
					DeviceCode:   m[1],
					EchoState:    "unknown",
				}
			}
		}
	}
	return nil
}

// ---------- Broker-Side Watcher & Loopback Reporter ----------

type authWatcherEvent struct {
	action string
	prompt *PendingAuthPrompt
}

type authPromptWatcher struct {
	wtPID      uint32
	snapFn     func() ([]string, int, int)
	echoFn     func() string
	fgProcFn   func() string
	portFn     func() int
	tokenFn    func() string
	httpClient *http.Client

	mu           sync.Mutex
	closed       bool
	gen          uint64
	timer        *time.Timer
	lastSentSig  string
	hasActiveEvt bool
	evCh         chan authWatcherEvent
	workerDone   chan struct{}
}

func newAuthPromptWatcher(
	wtPID uint32,
	snapFn func() ([]string, int, int),
	echoFn func() string,
	fgProcFn func() string,
) *authPromptWatcher {
	w := &authPromptWatcher{
		wtPID:    wtPID,
		snapFn:   snapFn,
		echoFn:   echoFn,
		fgProcFn: fgProcFn,
		portFn:   discoverLocalWebPort,
		tokenFn:  readLocalHookToken,
		httpClient: &http.Client{
			Timeout: authEventPostTimeout,
			Transport: &http.Transport{
				Proxy: nil,
			},
		},
		evCh:       make(chan authWatcherEvent, 8),
		workerDone: make(chan struct{}),
	}
	go w.eventLoop()
	return w
}

func (w *authPromptWatcher) eventLoop() {
	defer close(w.workerDone)
	for ev := range w.evCh {
		w.postEvent(ev.action, ev.prompt)
	}
}

func (w *authPromptWatcher) enqueueEventLocked(ev authWatcherEvent) {
	// Keep the latest state if the small buffer is full so clear never drops behind stale open.
	select {
	case w.evCh <- ev:
	default:
		select {
		case <-w.evCh:
		default:
		}
		select {
		case w.evCh <- ev:
		default:
		}
	}
}

func (w *authPromptWatcher) HasActivePrompt() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.closed && w.hasActiveEvt
}

func (w *authPromptWatcher) Close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	wasActive := w.hasActiveEvt
	w.hasActiveEvt = false
	w.lastSentSig = ""
	if wasActive {
		w.enqueueEventLocked(authWatcherEvent{action: "clear"})
	}
	close(w.evCh)
	w.mu.Unlock()

	select {
	case <-w.workerDone:
	case <-time.After(150 * time.Millisecond):
	}
}

func (w *authPromptWatcher) OnOutput() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	if w.timer == nil {
		w.timer = time.AfterFunc(authPromptDebounce, w.scanNow)
	} else {
		w.timer.Reset(authPromptDebounce)
	}
	w.mu.Unlock()
}

func (w *authPromptWatcher) OnInput() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	// Always bump generation so any in-flight scanNow() captured before this input is discarded.
	w.gen++
	if w.timer != nil {
		w.timer.Stop()
	}
	if !w.hasActiveEvt {
		w.mu.Unlock()
		return
	}
	w.hasActiveEvt = false
	w.lastSentSig = ""
	w.enqueueEventLocked(authWatcherEvent{action: "clear"})
	w.mu.Unlock()
}

func (w *authPromptWatcher) scanNow() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	myGen := w.gen
	w.mu.Unlock()

	if w.snapFn == nil {
		return
	}
	lines, curRow, cols := w.snapFn()
	echoState := "unknown"
	if w.echoFn != nil {
		echoState = w.echoFn()
	}
	fgProc := ""
	if w.fgProcFn != nil {
		fgProc = w.fgProcFn()
	}
	detected := parseTerminalAuthPrompt(lines, curRow, cols, echoState, fgProc)

	w.mu.Lock()
	if w.closed || w.gen != myGen {
		w.mu.Unlock()
		return
	}
	if detected == nil {
		if !w.hasActiveEvt {
			w.mu.Unlock()
			return
		}
		w.hasActiveEvt = false
		w.lastSentSig = ""
		w.enqueueEventLocked(authWatcherEvent{action: "clear"})
		w.mu.Unlock()
		return
	}
	sig := authPromptSignature(*detected)
	if w.hasActiveEvt && w.lastSentSig == sig {
		w.mu.Unlock()
		return
	}
	w.hasActiveEvt = true
	w.lastSentSig = sig
	w.enqueueEventLocked(authWatcherEvent{action: "open", prompt: detected})
	w.mu.Unlock()
}

func (w *authPromptWatcher) postEvent(action string, prompt *PendingAuthPrompt) {
	port := 0
	if w.portFn != nil {
		port = w.portFn()
	}
	tok := ""
	if w.tokenFn != nil {
		tok = w.tokenFn()
	}
	if port <= 0 || port > 65535 || tok == "" {
		return
	}
	payload := map[string]any{
		"wt_pid": w.wtPID,
		"action": action,
	}
	if prompt != nil {
		payload["prompt"] = prompt
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/api/agy/internal/auth-event", port), bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Hook-Token", tok)
	resp, err := w.httpClient.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
	_ = resp.Body.Close()
}

// ---------- Busybox Askpass Helper & Env Injection ----------

func isAskpassInvocation(argv0 string) bool {
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(argv0), ".exe"))
	return base == "iflyterm-askpass" || base == "wt-mirror-askpass"
}

func discoverLocalWebPort() int {
	return discoverLocalWebPortFromDir(stateRootDirReadOnly())
}

func discoverLocalWebPortFromDir(dir string) int {
	if dir != "" {
		if raw, err := os.ReadFile(filepath.Join(dir, "web.json")); err == nil {
			var meta struct {
				PID  uint32 `json:"pid"`
				Port int    `json:"port"`
			}
			if json.Unmarshal(raw, &meta) == nil && meta.Port > 0 && meta.Port < 65536 && meta.PID > 0 && isProcessAlive(meta.PID) {
				return meta.Port
			}
		}
	}
	if s := strings.TrimSpace(os.Getenv("IFLYTERM_WEB_PORT")); s != "" {
		if p, err := strconv.Atoi(s); err == nil && p > 0 && p < 65536 {
			return p
		}
	}
	// Do NOT blindly fall back to 7681 when web.json is absent or stale; avoid leaking hook token to an unrelated local port.
	return 0
}

func readLocalHookToken() string {
	raw, err := os.ReadFile(filepath.Join(stateRootDirReadOnly(), "hook-token"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

var askpassBinMu sync.Mutex

// ensureAskpassBinaryPath provisions a single-file, space-free executable path for SSH_ASKPASS /
// GIT_ASKPASS using symlink (Unix) or same-volume hardlink / copy fallback (Windows).
func ensureAskpassBinaryPath() string {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("IFLYTERM_ASKPASS")))
	if mode == "0" || mode == "off" || mode == "false" {
		return ""
	}
	exePath, err := os.Executable()
	if err != nil || strings.TrimSpace(exePath) == "" {
		return ""
	}
	askpassBinMu.Lock()
	defer askpassBinMu.Unlock()

	binDir := filepath.Join(stateRootDir(), "bin")
	if runtime.GOOS != "windows" {
		// On macOS stateRootDir() lives under "Application Support" (contains spaces), which breaks
		// tools that split SSH_ASKPASS / GIT_ASKPASS on whitespace. Prefer a space-free dir.
		if home, herr := os.UserHomeDir(); herr == nil && home != "" && !strings.ContainsAny(home, " \t") {
			binDir = filepath.Join(home, ".iflyterm", "bin")
		} else if strings.ContainsAny(binDir, " \t") {
			binDir = filepath.Join(os.TempDir(), fmt.Sprintf("iflyterm-bin-%d", os.Getuid()))
		}
	}
	if _, lerr := os.Lstat(binDir); lerr == nil {
		if !isSafePrivateAskpassDir(binDir) {
			return ""
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return ""
	}
	if err := os.MkdirAll(binDir, 0700); err != nil {
		return ""
	}
	if !isSafePrivateAskpassDir(binDir) {
		return ""
	}
	name := "iflyterm-askpass"
	if runtime.GOOS == "windows" {
		name = "iflyterm-askpass.exe"
	}
	target := filepath.Join(binDir, name)
	if runtime.GOOS != "windows" {
		if cur, err := os.Readlink(target); err == nil && cur == exePath {
			return target
		}
		var rb [6]byte
		_, _ = rand.Read(rb[:])
		tmpLink := filepath.Join(binDir, fmt.Sprintf(".%s.%s.tmp", name, hex.EncodeToString(rb[:])))
		if err := os.Symlink(exePath, tmpLink); err != nil {
			return ""
		}
		if err := os.Rename(tmpLink, target); err != nil {
			_ = os.Remove(tmpLink)
			return ""
		}
		return target
	}
	// Windows: prefer zero-overhead NTFS hardlink; fall back to unique temp-file atomic copy.
	// If target is currently locked by a running iflyterm-askpass.exe, reuse the existing file.
	reuseExistingTarget := func() string {
		if st, serr := os.Stat(target); serr == nil && !st.IsDir() {
			return target
		}
		return ""
	}
	srcInfo, err := os.Stat(exePath)
	if err != nil {
		return reuseExistingTarget()
	}
	if dstInfo, derr := os.Stat(target); derr == nil {
		if os.SameFile(srcInfo, dstInfo) || (dstInfo.Size() == srcInfo.Size() && dstInfo.ModTime().Equal(srcInfo.ModTime())) {
			return target
		}
		_ = os.Remove(target)
	}
	if err := os.Link(exePath, target); err == nil {
		return target
	}
	srcF, err := os.Open(exePath)
	if err != nil {
		return reuseExistingTarget()
	}
	defer srcF.Close()
	dstF, err := os.CreateTemp(binDir, "iflyterm-askpass-*.tmp")
	if err != nil {
		return reuseExistingTarget()
	}
	tmp := dstF.Name()
	_, cerr := io.Copy(dstF, srcF)
	_ = dstF.Close()
	if cerr != nil {
		_ = os.Remove(tmp)
		return reuseExistingTarget()
	}
	_ = os.Chtimes(tmp, srcInfo.ModTime(), srcInfo.ModTime())
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return reuseExistingTarget()
	}
	return target
}

func askpassEnvOverrides() map[string]string {
	out := map[string]string{
		"IFLYTERM_WT_PID": strconv.Itoa(os.Getpid()),
	}
	ap := ensureAskpassBinaryPath()
	if ap == "" {
		return out
	}
	if strings.TrimSpace(os.Getenv("SSH_ASKPASS")) == "" {
		out["SSH_ASKPASS"] = ap
	}
	if strings.TrimSpace(os.Getenv("GIT_ASKPASS")) == "" {
		out["GIT_ASKPASS"] = ap
	}
	return out
}

// runAskpassCLI implements `iflyterm askpass [prompt]` / busybox `iflyterm-askpass [prompt]`.
// It forwards the prompt to the local daemon, prints the submitted secret to stdout on success,
// clears memory immediately, and exits 1 fast when no mobile client is active or on cancel.
func runAskpassCLI(args []string) int {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("IFLYTERM_ASKPASS")))
	if mode == "0" || mode == "off" || mode == "false" {
		return 1
	}
	force := mode == "always" || mode == "force"
	wtPID := uint32(0)
	if s := strings.TrimSpace(os.Getenv("IFLYTERM_WT_PID")); s != "" {
		if v, err := strconv.ParseUint(s, 10, 32); err == nil {
			wtPID = uint32(v)
		}
	}
	if wtPID == 0 {
		foundWT, _ := findAncestorWTAndAgentPID(uint32(os.Getpid()))
		wtPID = foundWT
	}
	if wtPID == 0 {
		return 1
	}
	promptText := strings.TrimSpace(strings.Join(args, " "))
	port := discoverLocalWebPort()
	tok := readLocalHookToken()
	if port <= 0 || port > 65535 || tok == "" {
		return 1
	}

	reqBody, err := json.Marshal(map[string]any{
		"wt_pid":       wtPID,
		"prompt":       promptText,
		"process_name": "askpass",
		"force":        force,
	})
	if err != nil {
		return 1
	}
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/api/agy/internal/askpass", port), bytes.NewReader(reqBody))
	if err != nil {
		return 1
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Hook-Token", tok)

	client := &http.Client{
		Timeout: authPromptDefaultTTL + 5*time.Second,
		Transport: &http.Transport{
			Proxy: nil,
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		return 1
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if err != nil || len(raw) == 0 {
		clear(raw)
		return 1
	}
	defer clear(raw)
	_, _ = os.Stdout.Write(raw)
	if !bytes.HasSuffix(raw, []byte("\n")) {
		_, _ = os.Stdout.Write([]byte("\n"))
	}
	return 0
}
