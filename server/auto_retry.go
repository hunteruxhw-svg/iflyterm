package main

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	autoRetryErrorPattern       = "agent executor error: generating and executing: request failed: post"
	defaultAutoRetryMaxAttempts = 5
	defaultAutoRetryBaseDelay   = 5 * time.Second
	defaultAutoRetryPrompt      = "继续"
	defaultPostSendCooldown     = 2500 * time.Millisecond
	defaultSuccessResetWindow   = 120 * time.Second
	defaultResizeGraceWindow    = 800 * time.Millisecond
	defaultEnterDelay           = 80 * time.Millisecond
)

// AutoRetryState represents the current auto-retry state for a mirrored terminal session.
type AutoRetryState struct {
	Status       string `json:"status"`        // "idle", "counting", "retrying", "exhausted"
	Attempt      int    `json:"attempt"`       // 1-based attempt number (1..MaxAttempts)
	MaxAttempts  int    `json:"max_attempts"`  // default 5
	DelaySec     int    `json:"delay_sec"`     // total delay seconds for current countdown
	RemainingSec int    `json:"remaining_sec"` // remaining countdown seconds
	Message      string `json:"message,omitempty"`
}

func (s AutoRetryState) Active() bool {
	return s.Status != "" && s.Status != "idle"
}

type autoRetryConfig struct {
	Enabled            bool
	MaxAttempts        int
	BaseDelay          time.Duration
	Prompt             string
	PostSendCooldown   time.Duration
	SuccessResetWindow time.Duration
	ResizeGraceWindow  time.Duration
	EnterDelay         time.Duration
	TickInterval       time.Duration
}

func defaultAutoRetryConfig() autoRetryConfig {
	enabled := true
	if v := strings.TrimSpace(strings.ToLower(os.Getenv("WT_MIRROR_AUTO_RETRY"))); v == "0" || v == "false" || v == "off" || v == "no" {
		enabled = false
	}
	prompt := strings.TrimSpace(os.Getenv("WT_MIRROR_AUTO_RETRY_PROMPT"))
	if prompt == "" {
		prompt = defaultAutoRetryPrompt
	}
	return autoRetryConfig{
		Enabled:            enabled,
		MaxAttempts:        defaultAutoRetryMaxAttempts,
		BaseDelay:          defaultAutoRetryBaseDelay,
		Prompt:             prompt,
		PostSendCooldown:   defaultPostSendCooldown,
		SuccessResetWindow: defaultSuccessResetWindow,
		ResizeGraceWindow:  defaultResizeGraceWindow,
		EnterDelay:         defaultEnterDelay,
		TickInterval:       time.Second,
	}
}

// autoRetryWatcher monitors a ConPTY VT output stream for agy's transient POST error
// and triggers a linear-backoff countdown auto-retry (5s, 10s, 15s, 20s, 25s).
type autoRetryWatcher struct {
	cfg            autoRetryConfig
	isTargetActive func() bool
	sendInput      func(data []byte) error
	atomicSendFn   func(prompt []byte, enterDelay time.Duration, enter []byte) error
	onStateChange  func(st AutoRetryState)

	mu                sync.Mutex
	screen            *vtTextScreen
	closed            bool
	state             AutoRetryState
	attempts          int // completed auto-retry sends in current failure streak (0..MaxAttempts)
	baselineCount     int
	baselineSig       string
	lastRetrySentAt   time.Time
	resizeGraceUntil  time.Time
	lastScanAt        time.Time
	gen               uint64
	stopCountdown     chan struct{}
	stopResetTimer    chan struct{}
	deferredScanTimer *time.Timer
	nowFunc           func() time.Time
}

func newAutoRetryWatcher(
	cols, rows int,
	cfg autoRetryConfig,
	isTargetActive func() bool,
	sendInput func(data []byte) error,
	onStateChange func(st AutoRetryState),
) *autoRetryWatcher {
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = defaultAutoRetryMaxAttempts
	}
	if cfg.BaseDelay <= 0 {
		cfg.BaseDelay = defaultAutoRetryBaseDelay
	}
	if cfg.Prompt == "" {
		cfg.Prompt = defaultAutoRetryPrompt
	}
	if cfg.TickInterval <= 0 {
		cfg.TickInterval = time.Second
	}
	return &autoRetryWatcher{
		cfg:            cfg,
		isTargetActive: isTargetActive,
		sendInput:      sendInput,
		onStateChange:  onStateChange,
		screen:         newVTTextScreen(cols, rows),
		state:          AutoRetryState{Status: "idle", MaxAttempts: cfg.MaxAttempts},
		nowFunc:        time.Now,
	}
}

func (w *autoRetryWatcher) now() time.Time {
	if w.nowFunc != nil {
		return w.nowFunc()
	}
	return time.Now()
}

// State returns a snapshot of the current auto-retry state.
func (w *autoRetryWatcher) State() AutoRetryState {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state
}

// Close stops all background timers and prevents further retries.
func (w *autoRetryWatcher) Close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	w.gen++
	w.stopTimersLocked()
	w.mu.Unlock()
}

func (w *autoRetryWatcher) stopTimersLocked() {
	if w.stopCountdown != nil {
		close(w.stopCountdown)
		w.stopCountdown = nil
	}
	if w.stopResetTimer != nil {
		close(w.stopResetTimer)
		w.stopResetTimer = nil
	}
	if w.deferredScanTimer != nil {
		w.deferredScanTimer.Stop()
		w.deferredScanTimer = nil
	}
}

func (w *autoRetryWatcher) scheduleDeferredScanLocked(delay time.Duration) {
	if w.closed || delay <= 0 {
		return
	}
	if w.deferredScanTimer != nil {
		return
	}
	gen := w.gen
	w.deferredScanTimer = time.AfterFunc(delay, func() {
		w.mu.Lock()
		w.deferredScanTimer = nil
		if w.closed || w.gen != gen || w.state.Status == "counting" {
			w.mu.Unlock()
			return
		}
		w.mu.Unlock()
		w.evaluateScreen(true)
	})
}

// Seed feeds historical snapshot bytes (e.g. when attaching to an already running session)
// to establish baseline screen state without triggering an auto-retry.
func (w *autoRetryWatcher) Seed(raw []byte) {
	if len(raw) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.screen.Feed(raw)
	count, sig := w.screen.ScanError(autoRetryErrorPattern)
	w.baselineCount = count
	w.baselineSig = sig
}

// Resize notifies the virtual screen of terminal size changes and starts a short
// grace window so ConPTY reflow redraws never cause false-positive triggers.
func (w *autoRetryWatcher) Resize(cols, rows int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.screen.Resize(cols, rows)
	w.resizeGraceUntil = w.now().Add(w.cfg.ResizeGraceWindow)
}

// OnUserInput cancels any active countdown and resets streak/exhausted state when
// the user actually types on keyboard (ignoring focus/mouse/terminal-query responses).
func (w *autoRetryWatcher) OnUserInput(raw []byte) {
	if !isMeaningfulUserInput(raw) {
		return
	}
	w.cancelOrReset(true)
}

// Cancel explicitly cancels an active countdown or clears exhausted/retrying banner.
func (w *autoRetryWatcher) Cancel() {
	w.cancelOrReset(true)
}

func (w *autoRetryWatcher) cancelOrReset(resetStreak bool) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	changed := w.state.Status != "idle"
	w.gen++
	w.stopTimersLocked()
	// Snapshot current screen as baseline so the visible error does not re-trigger immediately.
	count, sig := w.screen.ScanError(autoRetryErrorPattern)
	w.baselineCount = count
	w.baselineSig = sig
	if resetStreak {
		w.attempts = 0
	}
	w.state = AutoRetryState{
		Status:      "idle",
		MaxAttempts: w.cfg.MaxAttempts,
	}
	st := w.state
	w.mu.Unlock()

	if changed && w.onStateChange != nil {
		w.onStateChange(st)
	}
}

// RetryNow immediately executes a retry (usable during countdown or after exhaustion).
func (w *autoRetryWatcher) RetryNow() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	if w.state.Status == "exhausted" {
		// Manual retry after exhaustion starts a fresh cycle from attempt 1.
		w.attempts = 0
	}
	w.gen++
	gen := w.gen
	w.stopTimersLocked()
	nextAttempt := w.attempts + 1
	if nextAttempt > w.cfg.MaxAttempts {
		nextAttempt = w.cfg.MaxAttempts
	}
	w.mu.Unlock()

	go w.executeRetry(gen, nextAttempt)
}

// Feed ingests raw ConPTY output bytes. Designed to be fast and non-blocking on the hot path.
func (w *autoRetryWatcher) Feed(raw []byte) {
	if len(raw) == 0 {
		return
	}

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	// Always keep the virtual text screen updated so SnapshotScreenLines() works even when
	// auto-retry triggering itself is disabled (e.g. WT_MIRROR_AUTO_RETRY=0).
	w.screen.Feed(raw)
	if !w.cfg.Enabled {
		w.mu.Unlock()
		return
	}

	// While a countdown is actively running, keep screen updated but do not re-trigger.
	if w.state.Status == "counting" {
		w.mu.Unlock()
		return
	}

	now := w.now()
	// Throttle full-screen scans unless the chunk contains a likely error keyword.
	// Schedule a tail scan so split chunks followed by silence are never missed.
	if !chunkMaybeHasErrorHint(raw) && now.Sub(w.lastScanAt) < 250*time.Millisecond {
		w.scheduleDeferredScanLocked(280 * time.Millisecond)
		w.mu.Unlock()
		return
	}
	w.mu.Unlock()

	w.evaluateScreen(false)
}

func (w *autoRetryWatcher) evaluateScreen(fromDeferred bool) {
	w.mu.Lock()
	if w.closed || w.state.Status == "counting" {
		w.mu.Unlock()
		return
	}
	now := w.now()
	w.lastScanAt = now

	count, sig := w.screen.ScanError(autoRetryErrorPattern)

	// If screen was cleared or old errors scrolled off, lower baseline accordingly.
	if count < w.baselineCount {
		w.baselineCount = count
		if count == 0 {
			w.baselineSig = ""
		} else {
			w.baselineSig = sig
		}
		w.mu.Unlock()
		return
	}

	// During resize reflow grace window, refresh baseline signature without triggering.
	if now.Before(w.resizeGraceUntil) {
		if count <= w.baselineCount {
			w.baselineSig = sig
			w.mu.Unlock()
			return
		}
		if !fromDeferred {
			w.scheduleDeferredScanLocked(w.resizeGraceUntil.Sub(now) + 50*time.Millisecond)
		}
		w.mu.Unlock()
		return
	}

	// Post-send cooldown prevents echo/redraw immediately after sending retry prompt from re-triggering.
	if !w.lastRetrySentAt.IsZero() && now.Sub(w.lastRetrySentAt) < w.cfg.PostSendCooldown {
		if count > w.baselineCount || (count > 0 && sig != "" && sig != w.baselineSig) {
			// Fast failure happened during cooldown: schedule a recheck right after cooldown ends.
			rem := w.cfg.PostSendCooldown - now.Sub(w.lastRetrySentAt) + 50*time.Millisecond
			w.scheduleDeferredScanLocked(rem)
		}
		w.mu.Unlock()
		return
	}

	isNewError := false
	if count > 0 {
		if count > w.baselineCount {
			isNewError = true
		} else if sig != "" && sig != w.baselineSig {
			isNewError = true
		}
	}
	if !isNewError {
		w.mu.Unlock()
		return
	}

	// Already exhausted 5 attempts: absorb new baseline and stay stopped until user intervenes.
	if w.state.Status == "exhausted" {
		w.baselineCount = count
		w.baselineSig = sig
		w.mu.Unlock()
		return
	}

	// Verify target process (agy.exe) outside lock before triggering.
	targetCheck := w.isTargetActive
	w.mu.Unlock()

	if targetCheck != nil && !targetCheck() {
		// Not agy.exe (e.g. pwsh cat/grep/git diff): absorb baseline so it won't keep re-checking.
		w.mu.Lock()
		if !w.closed && w.state.Status == "idle" {
			w.baselineCount = count
			w.baselineSig = sig
		}
		w.mu.Unlock()
		return
	}

	w.mu.Lock()
	if w.closed || w.state.Status == "counting" || w.state.Status == "exhausted" {
		w.mu.Unlock()
		return
	}
	// Re-verify after re-acquiring lock.
	count, sig = w.screen.ScanError(autoRetryErrorPattern)
	if count == 0 || (count <= w.baselineCount && sig == w.baselineSig) {
		w.mu.Unlock()
		return
	}

	w.baselineCount = count
	w.baselineSig = sig
	w.gen++
	gen := w.gen
	w.stopTimersLocked()

	if w.attempts >= w.cfg.MaxAttempts {
		w.state = AutoRetryState{
			Status:      "exhausted",
			Attempt:     w.attempts,
			MaxAttempts: w.cfg.MaxAttempts,
			Message:     fmt.Sprintf("agy 请求连续失败，已自动重试 %d/%d 次仍未恢复，已停止自动重试", w.attempts, w.cfg.MaxAttempts),
		}
		st := w.state
		w.mu.Unlock()
		if w.onStateChange != nil {
			w.onStateChange(st)
		}
		return
	}

	nextAttempt := w.attempts + 1
	delay := w.cfg.BaseDelay * time.Duration(nextAttempt) // Linear backoff: 5s, 10s, 15s, 20s, 25s
	delaySec := int(delay / time.Second)
	if delaySec < 1 {
		delaySec = 1
	}
	stopCh := make(chan struct{})
	w.stopCountdown = stopCh
	w.state = AutoRetryState{
		Status:       "counting",
		Attempt:      nextAttempt,
		MaxAttempts:  w.cfg.MaxAttempts,
		DelaySec:     delaySec,
		RemainingSec: delaySec,
		Message:      fmt.Sprintf("检测到 agy 请求失败，%ds 后自动重试（第 %d/%d 次，按键可取消）", delaySec, nextAttempt, w.cfg.MaxAttempts),
	}
	st := w.state
	w.mu.Unlock()

	if w.onStateChange != nil {
		w.onStateChange(st)
	}
	go w.runCountdown(gen, nextAttempt, delaySec, stopCh)
}

func (w *autoRetryWatcher) runCountdown(gen uint64, attempt int, totalSec int, stopCh <-chan struct{}) {
	ticker := time.NewTicker(w.cfg.TickInterval)
	defer ticker.Stop()

	rem := totalSec
	for rem > 0 {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			rem--
			if rem <= 0 {
				w.executeRetry(gen, attempt)
				return
			}
			w.mu.Lock()
			if w.closed || w.gen != gen || w.state.Status != "counting" {
				w.mu.Unlock()
				return
			}
			w.state.RemainingSec = rem
			w.state.Message = fmt.Sprintf("检测到 agy 请求失败，%ds 后自动重试（第 %d/%d 次，按键可取消）", rem, attempt, w.cfg.MaxAttempts)
			st := w.state
			w.mu.Unlock()

			if w.onStateChange != nil {
				w.onStateChange(st)
			}
		}
	}
}

func (w *autoRetryWatcher) SetAtomicSendHook(fn func(prompt []byte, enterDelay time.Duration, enter []byte) error) {
	w.mu.Lock()
	w.atomicSendFn = fn
	w.mu.Unlock()
}

func (w *autoRetryWatcher) executeRetry(gen uint64, attempt int) {
	if w.isTargetActive != nil && !w.isTargetActive() {
		w.cancelOrReset(true)
		return
	}

	w.mu.Lock()
	if w.closed || w.gen != gen {
		w.mu.Unlock()
		return
	}
	w.attempts = attempt
	w.lastRetrySentAt = w.now()
	count, sig := w.screen.ScanError(autoRetryErrorPattern)
	w.baselineCount = count
	w.baselineSig = sig

	w.stopTimersLocked()
	resetCh := make(chan struct{})
	w.stopResetTimer = resetCh

	w.state = AutoRetryState{
		Status:      "retrying",
		Attempt:     attempt,
		MaxAttempts: w.cfg.MaxAttempts,
		Message:     fmt.Sprintf("已发送第 %d/%d 次自动重试指令，等待响应...", attempt, w.cfg.MaxAttempts),
	}
	st := w.state
	prompt := w.cfg.Prompt
	enterDelay := w.cfg.EnterDelay
	sendFn := w.sendInput
	atomicSend := w.atomicSendFn
	resetWin := w.cfg.SuccessResetWindow
	w.mu.Unlock()

	if w.onStateChange != nil {
		w.onStateChange(st)
	}

	// Abort before writing if user input already cancelled this retry generation.
	select {
	case <-resetCh:
		return
	default:
	}

	// Send retry prompt text + CR as an atomic unit so user input cannot interleave or strand "继续".
	if atomicSend != nil {
		_ = atomicSend([]byte(prompt), enterDelay, []byte("\r"))
	} else if sendFn != nil {
		if err := sendFn([]byte(prompt)); err == nil {
			if enterDelay > 0 {
				select {
				case <-resetCh:
					// Prompt bytes were already written; submit CR immediately rather than leaving stray text.
				case <-time.After(enterDelay):
				}
			}
			_ = sendFn([]byte("\r"))
		}
	}

	// If no new error occurs within SuccessResetWindow, consider the retry recovered and reset streak.
	if resetWin > 0 {
		go func() {
			timer := time.NewTimer(resetWin)
			defer timer.Stop()
			select {
			case <-resetCh:
				return
			case <-timer.C:
				w.mu.Lock()
				if w.closed || w.gen != gen || w.state.Status != "retrying" {
					w.mu.Unlock()
					return
				}
				w.attempts = 0
				c, s := w.screen.ScanError(autoRetryErrorPattern)
				w.baselineCount = c
				w.baselineSig = s
				w.state = AutoRetryState{
					Status:      "idle",
					MaxAttempts: w.cfg.MaxAttempts,
				}
				idleSt := w.state
				w.mu.Unlock()
				if w.onStateChange != nil {
					w.onStateChange(idleSt)
				}
			}
		}()
	}
}

func chunkMaybeHasErrorHint(raw []byte) bool {
	// Fast ASCII case-insensitive hint check to trigger immediate scan on chunks containing key tokens.
	lower := bytes.ToLower(raw)
	return bytes.Contains(lower, []byte("post")) ||
		bytes.Contains(lower, []byte("failed")) ||
		bytes.Contains(lower, []byte("executor")) ||
		bytes.Contains(lower, []byte("generating"))
}

// isMeaningfulUserInput returns true if raw contains actual keyboard input from the user,
// filtering out terminal focus events (ESC[I / ESC[O), mouse reports, DSR/DA responses, and OSC replies.
func isMeaningfulUserInput(raw []byte) bool {
	i := 0
	n := len(raw)
	for i < n {
		if raw[i] != 0x1b {
			return true
		}
		if i+1 >= n {
			// Standalone ESC key pressed by user.
			return true
		}
		next := raw[i+1]
		if next == '[' {
			if i+2 < n && (raw[i+2] == 'I' || raw[i+2] == 'O') {
				// FocusIn / FocusOut
				i += 3
				continue
			}
			if i+2 < n && raw[i+2] == 'M' && i+5 < n {
				// X10 mouse report: ESC [ M Cb Cx Cy
				i += 6
				continue
			}
			// Scan CSI sequence
			j := i + 2
			for j < n && raw[j] >= 0x30 && raw[j] <= 0x3F {
				j++
			}
			paramEnd := j
			for j < n && raw[j] >= 0x20 && raw[j] <= 0x2F {
				j++
			}
			if j < n && raw[j] >= 0x40 && raw[j] <= 0x7E {
				final := raw[j]
				params := raw[i+2 : paramEnd]
				// SGR mouse: ESC [ < ... M/m
				if (final == 'M' || final == 'm') && len(params) > 0 && params[0] == '<' {
					i = j + 1
					continue
				}
				// DSR cursor position response: ESC [ digits ; digits R
				if final == 'R' && isDigitsAndSemicolon(params) {
					i = j + 1
					continue
				}
				// DA1 / DA2 response: ESC [ ? ... c or ESC [ > ... c
				if final == 'c' && len(params) > 0 && (params[0] == '?' || params[0] == '>') {
					i = j + 1
					continue
				}
			}
			// Any other CSI (arrow keys, Home/End, PageUp/Down, etc.) is real user input.
			return true
		}
		if next == ']' {
			// OSC reply (e.g. color report ESC ] 10;rgb:... BEL/ST)
			j := i + 2
			for j < n {
				if raw[j] == 0x07 {
					j++
					break
				}
				if raw[j] == 0x1b && j+1 < n && raw[j+1] == '\\' {
					j += 2
					break
				}
				j++
			}
			if bytes.HasPrefix(raw[i+2:], []byte("10;")) ||
				bytes.HasPrefix(raw[i+2:], []byte("11;")) ||
				bytes.HasPrefix(raw[i+2:], []byte("12;")) {
				i = j
				continue
			}
			return true
		}
		// Alt+<key> or other ESC sequence pressed by user.
		return true
	}
	return false
}

func isDigitsAndSemicolon(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	hasSemi := false
	for _, c := range b {
		if c == ';' {
			hasSemi = true
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	return hasSemi
}

// vtTextScreen is a lightweight 2D character grid tracker for ConPTY VT streams.
// It resolves cursor positioning, line wraps, clears, and alt-screen switches so error
// detection works reliably on full-screen TUIs without false positives from redraws.
type vtTextScreen struct {
	cols, rows int
	curRow     int
	curCol     int
	savedRow   int
	savedCol   int

	lines      [][]rune
	scrollback []string

	altActive    bool
	mainLines    [][]rune
	mainRow      int
	mainCol      int
	mainScrollbk []string

	// VT parser state: 0=ground, 1=ESC, 2=CSI, 3=OSC, 4=OSC_ESC, 5=DCS/APC/PM, 6=DCS_ESC
	pState  int
	csiBuf  []byte
	utf8Buf [4]byte
	utf8Len int
}

const maxScreenScrollback = 32

func newVTTextScreen(cols, rows int) *vtTextScreen {
	if cols < minTerminalCols {
		cols = 120
	} else if cols > maxTerminalCols {
		cols = maxTerminalCols
	}
	if rows < minTerminalRows {
		rows = 40
	} else if rows > maxTerminalRows {
		rows = maxTerminalRows
	}
	s := &vtTextScreen{
		cols: cols,
		rows: rows,
	}
	s.lines = makeScreenGrid(rows, cols)
	return s
}

func makeScreenGrid(rows, cols int) [][]rune {
	g := make([][]rune, rows)
	for i := range g {
		g[i] = make([]rune, cols)
		for j := range g[i] {
			g[i][j] = ' '
		}
	}
	return g
}

func (s *vtTextScreen) Resize(cols, rows int) {
	cols, rows = clampTerminalSize(cols, rows)
	if cols == s.cols && rows == s.rows {
		return
	}
	resizeGrid := func(old [][]rune) [][]rune {
		g := makeScreenGrid(rows, cols)
		minR := len(old)
		if rows < minR {
			minR = rows
		}
		for r := 0; r < minR; r++ {
			minC := len(old[r])
			if cols < minC {
				minC = cols
			}
			copy(g[r][:minC], old[r][:minC])
		}
		return g
	}
	s.lines = resizeGrid(s.lines)
	if s.mainLines != nil {
		s.mainLines = resizeGrid(s.mainLines)
	}
	s.cols = cols
	s.rows = rows
	if s.curRow >= rows {
		s.curRow = rows - 1
	}
	if s.curCol >= cols {
		s.curCol = cols - 1
	}
}

func (s *vtTextScreen) Feed(raw []byte) {
	for _, b := range raw {
		switch s.pState {
		case 0: // ground
			if b == 0x1b {
				s.utf8Len = 0
				s.pState = 1
				continue
			}
			s.handleGroundByte(b)
		case 1: // saw ESC
			switch b {
			case '[':
				s.csiBuf = s.csiBuf[:0]
				s.pState = 2
			case ']':
				s.pState = 3
			case 'P', '^', '_':
				s.pState = 5
			case 'c': // RIS full reset
				s.lines = makeScreenGrid(s.rows, s.cols)
				s.scrollback = nil
				s.curRow, s.curCol = 0, 0
				s.altActive = false
				s.mainLines = nil
				s.pState = 0
			case '7': // DECSC
				s.savedRow, s.savedCol = s.curRow, s.curCol
				s.pState = 0
			case '8': // DECRC
				s.curRow, s.curCol = clampInt(s.savedRow, 0, s.rows-1), clampInt(s.savedCol, 0, s.cols-1)
				s.pState = 0
			case 'M': // Reverse index
				if s.curRow > 0 {
					s.curRow--
				} else {
					s.scrollDown(1)
				}
				s.pState = 0
			case '(', ')', '*', '+':
				// 3-byte charset designation; ignore next byte by staying simple via state 7
				s.pState = 7
			default:
				s.pState = 0
			}
		case 2: // CSI
			if b >= 0x40 && b <= 0x7E {
				s.handleCSI(s.csiBuf, b)
				s.csiBuf = s.csiBuf[:0]
				s.pState = 0
			} else if len(s.csiBuf) < 128 {
				s.csiBuf = append(s.csiBuf, b)
			} else {
				s.csiBuf = s.csiBuf[:0]
				s.pState = 0
			}
		case 3: // OSC
			if b == 0x07 {
				s.pState = 0
			} else if b == 0x1b {
				s.pState = 4
			}
		case 4: // OSC saw ESC
			if b == '\\' {
				s.pState = 0
			} else if b != 0x1b {
				s.pState = 3
			}
		case 5: // DCS/APC/PM
			if b == 0x1b {
				s.pState = 6
			}
		case 6: // DCS saw ESC
			if b == '\\' {
				s.pState = 0
			} else if b != 0x1b {
				s.pState = 5
			}
		case 7: // single trailing byte after ESC ( ) * +
			s.pState = 0
		}
	}
}

func (s *vtTextScreen) handleGroundByte(b byte) {
	if b < 0x20 {
		s.utf8Len = 0
		switch b {
		case '\r':
			s.curCol = 0
		case '\n', 0x0b, 0x0c:
			s.lineFeed()
		case '\b':
			if s.curCol > 0 {
				s.curCol--
			}
		case '\t':
			nextTab := ((s.curCol / 8) + 1) * 8
			if nextTab >= s.cols {
				nextTab = s.cols - 1
			}
			s.curCol = nextTab
		}
		return
	}
	if b == 0x7f {
		s.utf8Len = 0
		return
	}
	if b < 0x80 {
		s.utf8Len = 0
		s.putRune(rune(b))
		return
	}
	// Multi-byte UTF-8 assembly across chunk boundaries
	if (b & 0xC0) != 0x80 {
		// Leading byte
		s.utf8Buf[0] = b
		s.utf8Len = 1
		return
	}
	if s.utf8Len == 0 || s.utf8Len >= 4 {
		s.utf8Len = 0
		return
	}
	s.utf8Buf[s.utf8Len] = b
	s.utf8Len++
	if utf8.FullRune(s.utf8Buf[:s.utf8Len]) {
		r, _ := utf8.DecodeRune(s.utf8Buf[:s.utf8Len])
		s.utf8Len = 0
		if r != utf8.RuneError {
			s.putRune(r)
		}
	}
}

func (s *vtTextScreen) putRune(r rune) {
	if s.curRow < 0 {
		s.curRow = 0
	}
	if s.curRow >= s.rows {
		s.curRow = s.rows - 1
	}
	if s.curCol >= s.cols {
		s.curCol = 0
		s.lineFeed()
	}
	s.lines[s.curRow][s.curCol] = r
	s.curCol++
}

func (s *vtTextScreen) lineFeed() {
	if s.curRow+1 < s.rows {
		s.curRow++
		return
	}
	s.scrollUp(1)
}

func (s *vtTextScreen) scrollUp(n int) {
	if n <= 0 {
		return
	}
	if n > s.rows {
		n = s.rows
	}
	for i := 0; i < n; i++ {
		if !s.altActive {
			lineStr := strings.TrimRight(string(s.lines[i]), " ")
			if lineStr != "" {
				s.scrollback = append(s.scrollback, lineStr)
				if len(s.scrollback) > maxScreenScrollback {
					s.scrollback = s.scrollback[len(s.scrollback)-maxScreenScrollback:]
				}
			}
		}
	}
	copy(s.lines, s.lines[n:])
	for i := s.rows - n; i < s.rows; i++ {
		s.lines[i] = make([]rune, s.cols)
		for j := range s.lines[i] {
			s.lines[i][j] = ' '
		}
	}
}

func (s *vtTextScreen) scrollDown(n int) {
	if n <= 0 {
		return
	}
	if n > s.rows {
		n = s.rows
	}
	copy(s.lines[n:], s.lines[:s.rows-n])
	for i := 0; i < n; i++ {
		s.lines[i] = make([]rune, s.cols)
		for j := range s.lines[i] {
			s.lines[i][j] = ' '
		}
	}
}

func (s *vtTextScreen) enterAltScreen() {
	if s.altActive {
		return
	}
	s.mainLines = s.lines
	s.mainRow = s.curRow
	s.mainCol = s.curCol
	s.mainScrollbk = s.scrollback
	s.altActive = true
	s.lines = makeScreenGrid(s.rows, s.cols)
	s.scrollback = nil
	s.curRow, s.curCol = 0, 0
}

func (s *vtTextScreen) exitAltScreen() {
	if !s.altActive {
		return
	}
	s.altActive = false
	if s.mainLines != nil {
		s.lines = s.mainLines
		s.curRow = clampInt(s.mainRow, 0, s.rows-1)
		s.curCol = clampInt(s.mainCol, 0, s.cols-1)
		s.scrollback = s.mainScrollbk
		s.mainLines = nil
		s.mainScrollbk = nil
	} else {
		s.lines = makeScreenGrid(s.rows, s.cols)
		s.curRow, s.curCol = 0, 0
	}
}

func (s *vtTextScreen) handleCSI(params []byte, final byte) {
	pStr := string(params)
	// Private mode set/reset (Alt screen)
	if strings.HasPrefix(pStr, "?") && (final == 'h' || final == 'l') {
		parts := strings.Split(pStr[1:], ";")
		for _, p := range parts {
			if p == "1049" || p == "47" || p == "1047" {
				if final == 'h' {
					s.enterAltScreen()
				} else {
					s.exitAltScreen()
				}
			}
		}
		return
	}
	// Ignore other private/intermediate CSI sequences
	if len(pStr) > 0 && (pStr[0] == '?' || pStr[0] == '>' || pStr[0] == '!' || pStr[0] == '=') {
		return
	}

	arg := func(idx, def int) int {
		if pStr == "" {
			return def
		}
		parts := strings.Split(pStr, ";")
		if idx >= len(parts) || parts[idx] == "" {
			return def
		}
		v, err := strconv.Atoi(parts[idx])
		if err != nil || v <= 0 {
			return def
		}
		return v
	}
	argZero := func(idx int) int {
		if pStr == "" {
			return 0
		}
		parts := strings.Split(pStr, ";")
		if idx >= len(parts) || parts[idx] == "" {
			return 0
		}
		v, err := strconv.Atoi(parts[idx])
		if err != nil || v < 0 {
			return 0
		}
		return v
	}

	switch final {
	case 'H', 'f': // CUP
		r := arg(0, 1) - 1
		c := arg(1, 1) - 1
		s.curRow = clampInt(r, 0, s.rows-1)
		s.curCol = clampInt(c, 0, s.cols-1)
	case 'A': // CUU
		s.curRow = clampInt(s.curRow-arg(0, 1), 0, s.rows-1)
	case 'B': // CUD
		s.curRow = clampInt(s.curRow+arg(0, 1), 0, s.rows-1)
	case 'C': // CUF
		s.curCol = clampInt(s.curCol+arg(0, 1), 0, s.cols-1)
	case 'D': // CUB
		s.curCol = clampInt(s.curCol-arg(0, 1), 0, s.cols-1)
	case 'E': // CNL
		s.curRow = clampInt(s.curRow+arg(0, 1), 0, s.rows-1)
		s.curCol = 0
	case 'F': // CPL
		s.curRow = clampInt(s.curRow-arg(0, 1), 0, s.rows-1)
		s.curCol = 0
	case 'G', '`': // CHA
		s.curCol = clampInt(arg(0, 1)-1, 0, s.cols-1)
	case 'd': // VPA
		s.curRow = clampInt(arg(0, 1)-1, 0, s.rows-1)
	case 'J': // ED
		mode := argZero(0)
		switch mode {
		case 0:
			for c := s.curCol; c < s.cols; c++ {
				s.lines[s.curRow][c] = ' '
			}
			for r := s.curRow + 1; r < s.rows; r++ {
				for c := 0; c < s.cols; c++ {
					s.lines[r][c] = ' '
				}
			}
		case 1:
			for r := 0; r < s.curRow; r++ {
				for c := 0; c < s.cols; c++ {
					s.lines[r][c] = ' '
				}
			}
			for c := 0; c <= s.curCol && c < s.cols; c++ {
				s.lines[s.curRow][c] = ' '
			}
		case 2, 3:
			s.lines = makeScreenGrid(s.rows, s.cols)
			if mode == 3 {
				s.scrollback = nil
			}
		}
	case 'K': // EL
		mode := argZero(0)
		switch mode {
		case 0:
			for c := s.curCol; c < s.cols; c++ {
				s.lines[s.curRow][c] = ' '
			}
		case 1:
			for c := 0; c <= s.curCol && c < s.cols; c++ {
				s.lines[s.curRow][c] = ' '
			}
		case 2:
			for c := 0; c < s.cols; c++ {
				s.lines[s.curRow][c] = ' '
			}
		}
	case 'X': // ECH
		n := arg(0, 1)
		for c := s.curCol; c < s.cols && c < s.curCol+n; c++ {
			s.lines[s.curRow][c] = ' '
		}
	case 'S': // SU
		s.scrollUp(arg(0, 1))
	case 'T': // SD
		s.scrollDown(arg(0, 1))
	case 'P': // DCH
		n := arg(0, 1)
		row := s.lines[s.curRow]
		if s.curCol+n < s.cols {
			copy(row[s.curCol:], row[s.curCol+n:])
			for c := s.cols - n; c < s.cols; c++ {
				row[c] = ' '
			}
		} else {
			for c := s.curCol; c < s.cols; c++ {
				row[c] = ' '
			}
		}
	case '@': // ICH
		n := arg(0, 1)
		row := s.lines[s.curRow]
		if s.curCol+n < s.cols {
			copy(row[s.curCol+n:], row[s.curCol:s.cols-n])
			for c := s.curCol; c < s.curCol+n; c++ {
				row[c] = ' '
			}
		} else {
			for c := s.curCol; c < s.cols; c++ {
				row[c] = ' '
			}
		}
	case 's': // SCOSC
		s.savedRow, s.savedCol = s.curRow, s.curCol
	case 'u': // SCORC
		s.curRow, s.curCol = clampInt(s.savedRow, 0, s.rows-1), clampInt(s.savedCol, 0, s.cols-1)
	}
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func cleanLineForMatch(line string) string {
	// Trim outer box-drawing borders and collapse whitespace.
	trimmed := strings.TrimFunc(line, func(r rune) bool {
		if unicode.IsSpace(r) {
			return true
		}
		switch r {
		case '│', '┃', '┆', '┇', '┊', '┋', '║', '╭', '╮', '╯', '╰', '┌', '┐', '└', '┘', '─', '━', '═', '├', '┤', '┬', '┴', '┼':
			return true
		}
		return false
	})
	if trimmed == "" {
		return ""
	}
	fields := strings.Fields(trimmed)
	return strings.Join(fields, " ")
}

// ScanError inspects the virtual screen (plus recent scrollback) for occurrences of pattern
// (assumed lowercase). It handles wrapped lines across narrow terminals and returns:
//   - count: number of distinct non-overlapping occurrences currently visible/recent
//   - latestSig: stable signature of the most recent occurrence based on preceding context + error line
func (s *vtTextScreen) ScanError(pattern string) (count int, latestSig string) {
	rawLines := make([]string, 0, len(s.scrollback)+len(s.lines))
	rawLines = append(rawLines, s.scrollback...)
	for _, r := range s.lines {
		rawLines = append(rawLines, string(r))
	}

	type lineSpan struct {
		lower        string
		compactStart int
		compactEnd   int
	}
	spans := make([]lineSpan, 0, len(rawLines))
	var compact strings.Builder
	for _, rl := range rawLines {
		cl := cleanLineForMatch(rl)
		if cl == "" {
			continue
		}
		lo := strings.ToLower(cl)
		cStart := compact.Len()
		for i := 0; i < len(lo); i++ {
			if lo[i] != ' ' && lo[i] != '\t' {
				compact.WriteByte(lo[i])
			}
		}
		cEnd := compact.Len()
		spans = append(spans, lineSpan{
			lower:        lo,
			compactStart: cStart,
			compactEnd:   cEnd,
		})
	}
	if len(spans) == 0 {
		return 0, ""
	}

	// Match on whitespace-stripped lowercase stream so both normal lines and narrow-terminal
	// mid-word wraps are counted uniformly under one consistent coordinate space.
	compactPat := strings.ReplaceAll(pattern, " ", "")
	compactFull := compact.String()
	offset := 0
	lastStartPos := -1
	for {
		idx := strings.Index(compactFull[offset:], compactPat)
		if idx < 0 {
			break
		}
		pos := offset + idx
		count++
		lastStartPos = pos
		offset = pos + len(compactPat)
	}
	if count == 0 {
		return 0, ""
	}

	// Locate the first line containing lastStartPos.
	lineIdx := 0
	for i, sp := range spans {
		if lastStartPos >= sp.compactStart && lastStartPos < sp.compactEnd {
			lineIdx = i
			break
		}
		if lastStartPos < sp.compactStart {
			lineIdx = i
			break
		}
	}

	// Build stable signature from up to 2 preceding non-empty lines + the error starting line itself.
	// Crucially, do NOT include lines *below* the error, because normal replies after a successful
	// retry appear below the old error and must not alter its signature.
	var prevParts []string
	for i := lineIdx - 2; i < lineIdx; i++ {
		if i >= 0 {
			p := spans[i].lower
			if len(p) > 64 {
				p = p[:64]
			}
			prevParts = append(prevParts, p)
		}
	}
	errLine := spans[lineIdx].lower
	if len(errLine) > 120 {
		errLine = errLine[:120]
	}
	latestSig = strings.Join(prevParts, " | ") + " || " + errLine
	return count, latestSig
}

// SnapshotScreenLines returns visible lines (preserving trailing spaces trimmed per row),
// the 0-based cursor row index, and terminal column width.
func (s *vtTextScreen) SnapshotScreenLines() ([]string, int, int) {
	out := make([]string, len(s.lines))
	for i, row := range s.lines {
		out[i] = strings.TrimRight(string(row), " ")
	}
	return out, s.curRow, s.cols
}

// SnapshotScreenLines safely snapshots the live VT screen lines for auth prompt detection.
func (w *autoRetryWatcher) SnapshotScreenLines() ([]string, int, int) {
	if w == nil {
		return nil, 0, 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.screen == nil {
		return nil, 0, 0
	}
	return w.screen.SnapshotScreenLines()
}
