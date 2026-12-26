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
