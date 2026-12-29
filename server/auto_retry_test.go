package main

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func fastTestRetryConfig() autoRetryConfig {
	return autoRetryConfig{
		Enabled:            true,
		MaxAttempts:        5,
		BaseDelay:          5 * time.Second,
		Prompt:             "继续",
		PostSendCooldown:   30 * time.Millisecond,
		SuccessResetWindow: 200 * time.Millisecond,
		ResizeGraceWindow:  80 * time.Millisecond,
		EnterDelay:         5 * time.Millisecond,
		TickInterval:       8 * time.Millisecond,
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestAutoRetryLinearBackoffAndExhaustion(t *testing.T) {
	var mu sync.Mutex
	var sent []string
	var countingDelays []int
	var states []AutoRetryState

	w := newAutoRetryWatcher(
		120, 40,
		fastTestRetryConfig(),
		func() bool { return true },
		func(data []byte) error {
			mu.Lock()
			sent = append(sent, string(data))
			mu.Unlock()
			return nil
		},
		func(st AutoRetryState) {
			mu.Lock()
			states = append(states, st)
			if st.Status == "counting" && st.RemainingSec == st.DelaySec {
				countingDelays = append(countingDelays, st.DelaySec)
			}
			mu.Unlock()
		},
	)
	defer w.Close()

	// Trigger 5 failures -> expect 5 retries with linear delays 5, 10, 15, 20, 25s.
	for attempt := 1; attempt <= 5; attempt++ {
		w.Feed([]byte(fmt.Sprintf("turn %d\r\nagent executor error: generating and executing: request failed: Post \"https://example.invalid/v1\": EOF\r\n", attempt)))
		wantWrites := attempt * 2 // "继续" + "\r"
		waitForCondition(t, 2*time.Second, fmt.Sprintf("retry #%d sent", attempt), func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(sent) >= wantWrites
		})
		// Wait past PostSendCooldown before simulating next failure.
		time.Sleep(45 * time.Millisecond)
	}

	mu.Lock()
	gotDelays := append([]int(nil), countingDelays...)
	gotSent := append([]string(nil), sent...)
	mu.Unlock()

	wantDelays := []int{5, 10, 15, 20, 25}
	if len(gotDelays) != len(wantDelays) {
		t.Fatalf("expected delays %v, got %v", wantDelays, gotDelays)
	}
	for i := range wantDelays {
		if gotDelays[i] != wantDelays[i] {
			t.Fatalf("delay[%d] = %d, want %d (all=%v)", i, gotDelays[i], wantDelays[i], gotDelays)
		}
	}
	for i := 0; i < 5; i++ {
		if gotSent[i*2] != "继续" || gotSent[i*2+1] != "\r" {
			t.Fatalf("retry #%d writes = %q, %q; want \"继续\", \"\\r\"", i+1, gotSent[i*2], gotSent[i*2+1])
		}
	}

	// 6th failure after 5 retries -> must stop and enter exhausted state without sending 6th retry.
	w.Feed([]byte("turn 6\r\nagent executor error: generating and executing: request failed: Post \"https://example.invalid/v1\": EOF\r\n"))
	waitForCondition(t, 500*time.Millisecond, "exhausted state", func() bool {
		return w.State().Status == "exhausted"
	})
	time.Sleep(120 * time.Millisecond)
	mu.Lock()
	totalWrites := len(sent)
	mu.Unlock()
	if totalWrites != 10 {
		t.Fatalf("expected no 6th retry after exhaustion, got %d writes", totalWrites)
	}

	// User manually intervenes -> resets exhausted state so a future error can auto-retry from 5s again.
	w.OnUserInput([]byte("hello\r"))
	if st := w.State(); st.Status != "idle" {
		t.Fatalf("expected idle after user input, got %+v", st)
	}
	w.Feed([]byte("fresh turn\r\nagent executor error: generating and executing: request failed: Post \"https://example.invalid/v2\": timeout\r\n"))
	waitForCondition(t, 500*time.Millisecond, "fresh counting after reset", func() bool {
		st := w.State()
		return st.Status == "counting" && st.Attempt == 1 && st.DelaySec == 5
	})
}

func TestAutoRetryIgnoreRedrawAndSuccessReply(t *testing.T) {
	var mu sync.Mutex
	sendCount := 0

	w := newAutoRetryWatcher(
		120, 30,
		fastTestRetryConfig(),
		func() bool { return true },
		func(data []byte) error {
			mu.Lock()
			sendCount++
			mu.Unlock()
			return nil
		},
		nil,
	)
	defer w.Close()

	// Initial error at row 5.
	errFrame := "\x1b[5;1Hagent executor error: generating and executing: request failed: Post \"https://api.example/v1\": EOF"
	w.Feed([]byte(errFrame))
	waitForCondition(t, 500*time.Millisecond, "first retry sent", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return sendCount == 2
	})

	// Simulate post-retry ConPTY full-screen redraws containing the SAME old error + new reply below it.
	time.Sleep(45 * time.Millisecond)
	for i := 0; i < 5; i++ {
		w.Feed([]byte(errFrame + fmt.Sprintf("\x1b[%d;1H模型正在正常输出第 %d 行回复内容...", 7+i, i+1)))
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	got := sendCount
	mu.Unlock()
	if got != 2 {
		t.Fatalf("old error redraw + normal reply below should not re-trigger retry; got %d writes", got)
	}

	// Wait for SuccessResetWindow -> state returns to idle.
	waitForCondition(t, 600*time.Millisecond, "auto reset to idle", func() bool {
		return w.State().Status == "idle"
	})
}

func TestAutoRetryWrappedANSIAndBoxBorders(t *testing.T) {
	var mu sync.Mutex
	triggered := false

	w := newAutoRetryWatcher(
		38, 20,
		fastTestRetryConfig(),
		func() bool { return true },
		func(data []byte) error { return nil },
		func(st AutoRetryState) {
			if st.Status == "counting" {
				mu.Lock()
				triggered = true
				mu.Unlock()
			}
		},
	)
	defer w.Close()

	// Narrow terminal with box borders, ANSI color codes, mid-word hard wrap, and split chunks.
	chunks := []string{
		"│ \x1b[31magent executor err",
		"or:\x1b[0m │\r\n│ generating and exec",
		"uting: │\r\n│ request fai",
		"led: Po",
		"st \"https://x\" │\r\n",
	}
	for _, ch := range chunks {
		w.Feed([]byte(ch))
		time.Sleep(5 * time.Millisecond)
	}

	waitForCondition(t, 600*time.Millisecond, "wrapped ANSI box error detected", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return triggered
	})
}

func TestAutoRetryCancelOnKeyboardButIgnoreFocusAndMouse(t *testing.T) {
	var mu sync.Mutex
	sent := 0
	cfg := fastTestRetryConfig()
	cfg.TickInterval = 30 * time.Millisecond // 5 ticks = 150ms countdown

	w := newAutoRetryWatcher(
		100, 30,
		cfg,
		func() bool { return true },
		func(data []byte) error {
			mu.Lock()
			sent++
			mu.Unlock()
			return nil
		},
		nil,
	)
	defer w.Close()

	w.Feed([]byte("agent executor error: generating and executing: request failed: Post \"https://x\": EOF\r\n"))
	waitForCondition(t, 300*time.Millisecond, "countdown started", func() bool {
		return w.State().Status == "counting"
	})

	// Non-user terminal sequences MUST NOT cancel countdown.
	w.OnUserInput([]byte("\x1b[I"))          // FocusIn
	w.OnUserInput([]byte("\x1b[O"))          // FocusOut
	w.OnUserInput([]byte("\x1b[<64;10;10M")) // SGR mouse wheel
	w.OnUserInput([]byte("\x1b[12;5R"))      // DSR cursor reply
	w.OnUserInput([]byte("\x1b[?62;1c"))     // DA1 reply
	w.OnUserInput([]byte("\x1b]11;rgb:0000/0000/0000\x07"))
	if w.State().Status != "counting" {
		t.Fatalf("terminal noise canceled countdown unexpectedly: %+v", w.State())
	}

	// Real keyboard press (Esc) MUST cancel immediately.
	w.OnUserInput([]byte("\x1b"))
	if st := w.State(); st.Status != "idle" {
		t.Fatalf("expected idle after Esc key, got %+v", st)
	}

	time.Sleep(220 * time.Millisecond)
	mu.Lock()
	got := sent
	mu.Unlock()
	if got != 0 {
		t.Fatalf("expected 0 writes after cancel, got %d", got)
	}
}

func TestAutoRetryFastFailureDuringCooldown(t *testing.T) {
	var mu sync.Mutex
	delays := []int{}
	cfg := fastTestRetryConfig()
	cfg.PostSendCooldown = 80 * time.Millisecond

	w := newAutoRetryWatcher(
		120, 30,
		cfg,
		func() bool { return true },
		func(data []byte) error { return nil },
		func(st AutoRetryState) {
			if st.Status == "counting" && st.RemainingSec == st.DelaySec {
				mu.Lock()
				delays = append(delays, st.DelaySec)
				mu.Unlock()
			}
		},
	)
	defer w.Close()

	w.Feed([]byte("r1\r\nagent executor error: generating and executing: request failed: Post \"https://x\": EOF\r\n"))
	waitForCondition(t, 500*time.Millisecond, "first retry entered retrying", func() bool {
		return w.State().Status == "retrying"
	})

	// Immediately fail again DURING cooldown, then go completely silent.
	w.Feed([]byte("r2\r\nagent executor error: generating and executing: request failed: Post \"https://x\": refused\r\n"))

	// Deferred scan right after cooldown MUST catch it and start 10s countdown.
	waitForCondition(t, 600*time.Millisecond, "second retry triggered after cooldown", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(delays) >= 2 && delays[1] == 10
	})
}

func TestAutoRetrySkipNonAgyAndSeedAndResize(t *testing.T) {
	var mu sync.Mutex
	triggered := 0
	isAgy := false

	w := newAutoRetryWatcher(
		100, 30,
		fastTestRetryConfig(),
		func() bool { return isAgy },
		func(data []byte) error { return nil },
		func(st AutoRetryState) {
			if st.Status == "counting" {
				mu.Lock()
				triggered++
				mu.Unlock()
			}
		},
	)
	defer w.Close()

	// 1. Not agy -> never triggers.
	w.Feed([]byte("agent executor error: generating and executing: request failed: Post \"https://x\": EOF\r\n"))
	time.Sleep(60 * time.Millisecond)
	mu.Lock()
	if triggered != 0 {
		mu.Unlock()
		t.Fatalf("expected 0 triggers when agy is not running, got %d", triggered)
	}
	mu.Unlock()

	// 2. Seed historical snapshot -> never triggers.
	isAgy = true
	w2 := newAutoRetryWatcher(
		100, 30,
		fastTestRetryConfig(),
		func() bool { return true },
		func(data []byte) error { return nil },
		func(st AutoRetryState) {
			if st.Status == "counting" {
				mu.Lock()
				triggered++
				mu.Unlock()
			}
		},
	)
	defer w2.Close()

	hist := "old turn\r\nagent executor error: generating and executing: request failed: Post \"https://x\": EOF\r\n"
	w2.Seed([]byte(hist))
	// Resize + redraw of old error during resize grace window must not trigger.
	w2.Resize(60, 24)
	w2.Feed([]byte("\x1b[2J\x1b[H" + strings.ReplaceAll(hist, "request failed:", "\r\nrequest failed:")))
	time.Sleep(120 * time.Millisecond)

	mu.Lock()
	got := triggered
	mu.Unlock()
	if got != 0 {
		t.Fatalf("seed + resize reflow should not trigger retry, got %d", got)
	}
}

func TestAutoRetryIgnoreVolatileSpinnerAndTimerAboveOldError(t *testing.T) {
	var mu sync.Mutex
	writes := 0

	w := newAutoRetryWatcher(
		120, 30,
		fastTestRetryConfig(),
		func() bool { return true },
		func(data []byte) error {
			mu.Lock()
			writes++
			mu.Unlock()
			return nil
		},
		nil,
	)
	defer w.Close()

	// Error appears below a status line with a spinner & timer.
	w.Feed([]byte("\x1b[3;1H⠋ Thinking 12s\r\n\x1b[4;1Hagent executor error: generating and executing: request failed: Post \"https://api.example/v1\": EOF"))
	waitForCondition(t, 600*time.Millisecond, "first retry sent", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return writes == 2
	})

	// Past cooldown, animate the spinner & timer above the SAME old error -> MUST NOT re-trigger.
	time.Sleep(45 * time.Millisecond)
	spinners := []string{"⠙", "⠹", "⠸", "⠼"}
	for i, sp := range spinners {
		w.Feed([]byte(fmt.Sprintf("\x1b[3;1H%s Thinking %ds   ", sp, 13+i)))
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)

	mu.Lock()
	got := writes
	mu.Unlock()
	if got != 2 {
		t.Fatalf("spinner/timer animation above old error must not re-trigger retry; got %d writes", got)
	}
}

func TestAutoRetryIgnoreClearAndRedrawOfSameOldError(t *testing.T) {
	var mu sync.Mutex
	writes := 0

	w := newAutoRetryWatcher(
		120, 30,
		fastTestRetryConfig(),
		func() bool { return true },
		func(data []byte) error {
			mu.Lock()
			writes++
			mu.Unlock()
			return nil
		},
		nil,
	)
	defer w.Close()

	hist := "turn old\r\nagent executor error: generating and executing: request failed: Post \"https://api.example/v1\": EOF\r\n"
	w.Seed([]byte(hist))

	// Simulate TUI full clear (count drops 1 -> 0) and immediate redraw of the exact same old error (0 -> 1).
	w.Feed([]byte("\x1b[2J\x1b[H"))
	time.Sleep(20 * time.Millisecond)
	w.Feed([]byte(hist))
	time.Sleep(120 * time.Millisecond)

	mu.Lock()
	got := writes
	mu.Unlock()
	if got != 0 {
		t.Fatalf("clear + redraw of already-seen error must not trigger retry; got %d writes", got)
	}
}

func TestAutoRetryIgnoreCodeLiteralMention(t *testing.T) {
	var mu sync.Mutex
	triggered := 0

	w := newAutoRetryWatcher(
		120, 30,
		fastTestRetryConfig(),
		func() bool { return true },
		func(data []byte) error { return nil },
		func(st AutoRetryState) {
			if st.Status == "counting" {
				mu.Lock()
				triggered++
				mu.Unlock()
			}
		},
	)
	defer w.Close()

	// Source code assignment / grep output quoting the error constant must not trigger auto-retry.
	w.Feed([]byte("const autoRetryErrorPattern = \"agent executor error: generating and executing: request failed: post\"\r\n"))
	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	got := triggered
	mu.Unlock()
	if got != 0 {
		t.Fatalf("code literal containing error pattern must not trigger retry, got %d", got)
	}
}

func TestAutoRetryCancelsCountdownOnActiveStreamingOutput(t *testing.T) {
	var mu sync.Mutex
	writes := 0
	cfg := fastTestRetryConfig()
	cfg.TickInterval = 35 * time.Millisecond // ~175ms countdown
	cfg.QuietActivityRunes = 40

	w := newAutoRetryWatcher(
		120, 30,
		cfg,
		func() bool { return true },
		func(data []byte) error {
			mu.Lock()
			writes++
			mu.Unlock()
			return nil
		},
		nil,
	)
	defer w.Close()

	w.Feed([]byte("agent executor error: generating and executing: request failed: Post \"https://api.example/v1\": EOF\r\n"))
	waitForCondition(t, 300*time.Millisecond, "countdown started", func() bool {
		return w.State().Status == "counting"
	})

	// Repeated identical static TUI footer redraws MUST NOT cancel countdown.
	for i := 0; i < 6; i++ {
		w.Feed([]byte("\x1b[29;1H底部提示栏：按 Ctrl+C 取消操作，或输入消息继续对话"))
		time.Sleep(5 * time.Millisecond)
	}
	if st := w.State(); st.Status != "counting" {
		t.Fatalf("static footer redraw should not cancel countdown, got %+v", st)
	}

	// Agent starts streaming substantial normal output during countdown -> countdown must auto-cancel.
	w.Feed([]byte("\r\n正在继续分析代码仓库中的并发状态机逻辑，当前已经定位到三个核心模块的调用关系，下面开始逐一输出修改方案与验证步骤...\r\n"))
	waitForCondition(t, 300*time.Millisecond, "countdown auto-canceled on active output", func() bool {
		return w.State().Status == "idle"
	})
	time.Sleep(240 * time.Millisecond)

	mu.Lock()
	got := writes
	mu.Unlock()
	if got != 0 {
		t.Fatalf("expected 0 retry writes when session resumed active output, got %d", got)
	}
}

func TestVTTextScreenMalformedHugeCSIParamsNoPanic(t *testing.T) {
	s := newVTTextScreen(40, 10)
	s.Feed([]byte("\x1b[1;5Hhello"))
	s.Feed([]byte("\x1b[9223372036854775807P"))
	s.Feed([]byte("\x1b[9223372036854775807@"))
	s.Feed([]byte("\x1b[9223372036854775807X"))
	lines, _, _ := s.SnapshotScreenLines()
	if len(lines) != 10 {
		t.Fatalf("expected 10 lines after malformed CSI, got %d", len(lines))
	}
}

func TestAutoRetryCorruptConfigFallsBackToDefault(t *testing.T) {
	tmpDir := t.TempDir()
	cfgFile := tmpDir + "/auto-retry-config.json"
	autoRetryConfigPathMu.Lock()
	prevPath := autoRetryConfigPathOverride
	autoRetryConfigPathOverride = cfgFile
	autoRetryConfigPathMu.Unlock()
	defer func() {
		autoRetryConfigPathMu.Lock()
		autoRetryConfigPathOverride = prevPath
		autoRetryConfigPathMu.Unlock()
	}()

	if err := atomicWriteFile(cfgFile, []byte(`{"enabled":true,"max_attempts":999,"base_delay_sec":-5,"cooldown_sec":-1,"prompt":"ok"}`)); err != nil {
		t.Fatalf("write corrupt config failed: %v", err)
	}
	loaded := loadAutoRetryPersistentConfigCached(true)
	if loaded.MaxAttempts != defaultAutoRetryMaxAttempts || loaded.BaseDelaySec != int(defaultAutoRetryBaseDelay/time.Second) {
		t.Fatalf("expected safe defaults on out-of-range config, got %+v", loaded)
	}
}

func TestAutoRetryApplyConfigDisableCancelsCountdownAndPersists(t *testing.T) {
	tmpDir := t.TempDir()
	cfgFile := tmpDir + "/auto-retry-config.json"
	autoRetryConfigPathMu.Lock()
	prevPath := autoRetryConfigPathOverride
	autoRetryConfigPathOverride = cfgFile
	autoRetryConfigPathMu.Unlock()
	defer func() {
		autoRetryConfigPathMu.Lock()
		autoRetryConfigPathOverride = prevPath
		autoRetryConfigPathMu.Unlock()
	}()

	saved, err := saveAutoRetryPersistentConfig(AutoRetryPersistentConfig{
		Enabled:      false,
		MaxAttempts:  2,
		BaseDelaySec: 15,
		CooldownSec:  20,
		Prompt:       "继续处理",
	})
	if err != nil {
		t.Fatalf("saveAutoRetryPersistentConfig failed: %v", err)
	}
	if saved.Enabled || saved.MaxAttempts != 2 || saved.BaseDelaySec != 15 || saved.CooldownSec != 20 || saved.Prompt != "继续处理" {
		t.Fatalf("unexpected saved config: %+v", saved)
	}
	loaded := loadAutoRetryPersistentConfigCached(true)
	if loaded.Enabled || loaded.MaxAttempts != 2 || loaded.BaseDelaySec != 15 || loaded.CooldownSec != 20 || loaded.Prompt != "继续处理" {
		t.Fatalf("unexpected loaded config: %+v", loaded)
	}
	if _, err := saveAutoRetryPersistentConfig(AutoRetryPersistentConfig{Enabled: true, MaxAttempts: 99, BaseDelaySec: 10, CooldownSec: 15, Prompt: "继续"}); err == nil {
		t.Fatalf("expected validation error for max_attempts=99")
	}

	// Verify ApplyConfig(Enabled=false) cancels an active countdown immediately without sending.
	var mu sync.Mutex
	writes := 0
	cfg := fastTestRetryConfig()
	cfg.TickInterval = 40 * time.Millisecond
	w := newAutoRetryWatcher(
		120, 30,
		cfg,
		func() bool { return true },
		func(data []byte) error {
			mu.Lock()
			writes++
			mu.Unlock()
			return nil
		},
		nil,
	)
	defer w.Close()

	w.Feed([]byte("agent executor error: generating and executing: request failed: Post \"https://api.example/v1\": EOF\r\n"))
	waitForCondition(t, 300*time.Millisecond, "countdown started", func() bool {
		return w.State().Status == "counting"
	})
	disabledCfg := cfg
	disabledCfg.Enabled = false
	w.ApplyConfig(disabledCfg)
	if st := w.State(); st.Status != "idle" {
		t.Fatalf("expected idle immediately after disabling, got %+v", st)
	}
	time.Sleep(240 * time.Millisecond)
	mu.Lock()
	got := writes
	mu.Unlock()
	if got != 0 {
		t.Fatalf("expected 0 writes after ApplyConfig(Enabled=false), got %d", got)
	}
}

func TestVTTextScreenWideCharsAndScrollRegion(t *testing.T) {
	s := newVTTextScreen(20, 6)
	// Row 1 fixed header, rows 2..5 scroll region, row 6 fixed footer.
	s.Feed([]byte("\x1b[1;1H顶部固定栏"))
	s.Feed([]byte("\x1b[6;1H底部固定栏"))
	s.Feed([]byte("\x1b[2;5r"))
	s.Feed([]byte("\x1b[2;1HlineA\r\nlineB\r\nlineC\r\nlineD\r\nlineE"))

	lines, _, _ := s.SnapshotScreenLines()
	if lines[0] != "顶部固定栏" {
		t.Fatalf("fixed header corrupted by scroll region: %q", lines[0])
	}
	if lines[5] != "底部固定栏" {
		t.Fatalf("fixed footer corrupted by scroll region: %q", lines[5])
	}
	if lines[1] != "lineB" || lines[4] != "lineE" {
		t.Fatalf("unexpected scroll region lines: %#v", lines)
	}

	// Verify CJK wide char takes 2 columns so column-5 cursor positioning aligns accurately.
	s2 := newVTTextScreen(20, 4)
	s2.Feed([]byte("\x1b[1;1H中文OK\x1b[1;5HXX"))
	lines2, _, _ := s2.SnapshotScreenLines()
	if lines2[0] != "中文XX" {
		t.Fatalf("wide char column alignment failed: got %q, want %q", lines2[0], "中文XX")
	}
}

func TestIsAgySessionBusyOrReviewing(t *testing.T) {
	tmpDir := t.TempDir()
	bFile := tmpDir + "/agy-bindings.json"
	now := time.Now()
	data := fmt.Sprintf(`[
		{"wt_pid": 1001, "provider": "agy", "run_state": "running", "updated_at": %q},
		{"wt_pid": 1002, "provider": "agy", "run_state": "needs_review", "updated_at": %q},
		{"wt_pid": 1003, "provider": "agy", "run_state": "idle", "updated_at": %q},
		{"wt_pid": 1004, "provider": "agy", "run_state": "running", "updated_at": %q}
	]`, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), now.Add(-15*time.Minute).Format(time.RFC3339Nano))

	if err := atomicWriteFile(bFile, []byte(data)); err != nil {
		t.Fatalf("write bindings failed: %v", err)
	}
	agyBindingStateCacheMu.Lock()
	prevPath := agyBindingsPathOverride
	agyBindingsPathOverride = bFile
	agyBindingStateCacheChecked = time.Time{}
	agyBindingStateCacheMap = nil
	agyBindingStateCacheMu.Unlock()
	defer func() {
		agyBindingStateCacheMu.Lock()
		agyBindingsPathOverride = prevPath
		agyBindingStateCacheChecked = time.Time{}
		agyBindingStateCacheMap = nil
		agyBindingStateCacheMu.Unlock()
	}()

	if !isAgySessionBusyOrReviewing(1001) {
		t.Fatalf("expected running session 1001 to be busy")
	}
	if !isAgySessionBusyOrReviewing(1002) {
		t.Fatalf("expected needs_review session 1002 to be busy")
	}
	if isAgySessionBusyOrReviewing(1003) {
		t.Fatalf("expected idle session 1003 not to be busy")
	}
	if isAgySessionBusyOrReviewing(1004) {
		t.Fatalf("expected stale running session 1004 not to be busy")
	}
	if isAgySessionBusyOrReviewing(9999) {
		t.Fatalf("expected unknown pid 9999 not to be busy")
	}
}

func TestAutoRetryBusyDeferTransitionsToIdleAndAbsorbsSustainedBusy(t *testing.T) {
	var mu sync.Mutex
	busy := true
	writes := 0

	cfg := fastTestRetryConfig()
	cfg.BusyDeferInterval = 30 * time.Millisecond
	w := newAutoRetryWatcher(
		120, 30,
		cfg,
		func() bool { return true },
		func(data []byte) error {
			mu.Lock()
			writes++
			mu.Unlock()
			return nil
		},
		nil,
	)
	defer w.Close()
	w.SetSessionBusyHook(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return busy
	})

	// Send error in burst chunks while hook still reports busy -> must not burn defer quota immediately.
	burst := []string{
		"agent executor ",
		"error: generating ",
		"and executing: ",
		"request failed: Post \"https://api.example/v1\": EOF\r\n",
	}
	for _, ch := range burst {
		w.Feed([]byte(ch))
		time.Sleep(2 * time.Millisecond)
	}
	if st := w.State(); st.Status != "idle" {
		t.Fatalf("expected idle while session is still busy, got %+v", st)
	}

	// Hook transitions to idle before 3 defer checks expire -> deferred scan MUST trigger retry.
	time.Sleep(40 * time.Millisecond)
	mu.Lock()
	busy = false
	mu.Unlock()

	waitForCondition(t, 600*time.Millisecond, "retry triggered after busy->idle transition", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return writes == 2
	})

	// Second failure while state is "retrying" and hook stays continuously busy -> must absorb without triggering.
	time.Sleep(45 * time.Millisecond)
	mu.Lock()
	busy = true
	mu.Unlock()
	w.Feed([]byte("turn 2\r\nagent executor error: generating and executing: request failed: Post \"https://api.example/v2\": EOF\r\n"))
	time.Sleep(220 * time.Millisecond)

	mu.Lock()
	got := writes
	mu.Unlock()
	if got != 2 {
		t.Fatalf("sustained busy session must absorb error without re-triggering, got %d writes", got)
	}
}
