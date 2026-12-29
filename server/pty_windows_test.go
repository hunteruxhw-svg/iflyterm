//go:build windows

package main

import (
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestComputeConsoleOutputModeDisablesNewlineAutoReturn(t *testing.T) {
	// Typical Windows Terminal default output mode: ENABLE_PROCESSED_OUTPUT | ENABLE_WRAP_AT_EOL_OUTPUT | ENABLE_VIRTUAL_TERMINAL_PROCESSING (0x0007).
	orig := uint32(windows.ENABLE_PROCESSED_OUTPUT | windows.ENABLE_WRAP_AT_EOL_OUTPUT | enableVirtualTerminalProcessing)
	got := computeConsoleOutputMode(orig)
	if got&enableVirtualTerminalProcessing == 0 {
		t.Fatalf("expected ENABLE_VIRTUAL_TERMINAL_PROCESSING set, got 0x%x", got)
	}
	if got&disableNewlineAutoReturn == 0 {
		t.Fatalf("expected DISABLE_NEWLINE_AUTO_RETURN (0x0008) set so ConPTY bare LF preserves column, got 0x%x", got)
	}
	if got&windows.ENABLE_PROCESSED_OUTPUT == 0 {
		t.Fatalf("expected ENABLE_PROCESSED_OUTPUT set, got 0x%x", got)
	}
	if got&windows.ENABLE_WRAP_AT_EOL_OUTPUT == 0 {
		t.Fatalf("expected existing output bits preserved, got 0x%x", got)
	}
}

func TestVTMouseModeTrackerAltScreenAndConPTYSequences(t *testing.T) {
	var tr vtMouseModeTracker

	// Real inbox ConPTY forwards ?9001h/?1004h (pwsh/PSReadLine) and ?1049h/?1049l (alt-screen),
	// while consuming DECSET 1000/1002/1003/1006 internally without forwarding mouse-enable.
	tr.Feed([]byte("\x1b[?9001h\x1b[?1004h"))
	if tr.AltScreen() || tr.ExplicitMouse() {
		t.Fatalf("pwsh/conhost focus & win32-input must not activate alt-screen or mouse")
	}

	// Entering alt-screen via combined DECSET (?1049;2004h).
	tr.Feed([]byte("before\x1b[?1049;2004hafter"))
	if !tr.AltScreen() {
		t.Fatalf("expected altScreen=true after combined ?1049;2004h")
	}

	// DECSTR soft reset (\x1b[!p) must NOT clear alt-screen.
	tr.Feed([]byte("\x1b[!p"))
	if !tr.AltScreen() {
		t.Fatalf("DECSTR soft reset must not exit alt-screen")
	}

	// Exiting alt-screen split across arbitrary chunk boundaries (including ConPTY teardown).
	for _, ch := range [][]byte{
		[]byte("\x1b[?2026h\x1b[?1006l\x1b[?1000l\x1b"),
		[]byte("[?10"),
		[]byte("49;2026l"),
	} {
		tr.Feed(ch)
	}
	if tr.AltScreen() {
		t.Fatalf("expected altScreen=false after chunk-split ?1049;2026l")
	}

	// Legacy alt-screen modes (?47h/l and ?1047h/l).
	tr.Feed([]byte("\x1b[?1047h"))
	if !tr.AltScreen() {
		t.Fatalf("expected altScreen=true for ?1047h")
	}
	tr.Feed([]byte("\x1b[?1047l"))
	if tr.AltScreen() {
		t.Fatalf("expected altScreen=false for ?1047l")
	}
	tr.Feed([]byte("\x1b[?47h"))
	if !tr.AltScreen() {
		t.Fatalf("expected altScreen=true for ?47h")
	}
	// RIS (\x1bc) must reset both alt-screen and explicit mouse mode.
	tr.Feed([]byte("\x1b[?1000h\x1bc"))
	if tr.AltScreen() || tr.ExplicitMouse() {
		t.Fatalf("RIS must reset alt-screen and explicit mouse mode")
	}

	// Explicit mouse DECSET (if forwarded by a newer PTY) also activates ExplicitMouse.
	tr.Feed([]byte("\x1b[?1002;1006h"))
	if !tr.ExplicitMouse() {
		t.Fatalf("expected ExplicitMouse=true when ?1002h is forwarded")
	}
	tr.Feed([]byte("\x1b[?1000;1002;1003;1006l"))
	if tr.ExplicitMouse() {
		t.Fatalf("expected ExplicitMouse=false after DECRST")
	}
}

func TestVTMouseModeTrackerIgnoresNonDECSETAndOSC(t *testing.T) {
	var tr vtMouseModeTracker

	// OSC title containing literal DECSET-like text (without raw ESC) must be ignored (both BEL and ST terminated).
	tr.Feed([]byte("\x1b]0;title [?1049h\x07"))
	if tr.AltScreen() {
		t.Fatalf("OSC BEL-terminated payload must not activate alt-screen")
	}
	tr.Feed([]byte("\x1b]2;title [?1049h\x1b\\"))
	if tr.AltScreen() {
		t.Fatalf("OSC ST-terminated payload must not activate alt-screen")
	}
	// DCS / APC payloads without embedded ESC must be ignored until ST.
	tr.Feed([]byte("\x1bP1$r[?1049h\x1b\\\x1b_[?1000h\x1b\\"))
	if tr.AltScreen() || tr.ExplicitMouse() {
		t.Fatalf("DCS/APC payload must not activate alt-screen or mouse")
	}
	// Overlong CSI (>64 parameter bytes) must discard entire sequence until final byte.
	longParams := make([]byte, 80)
	for i := range longParams {
		longParams[i] = '0'
	}
	tr.Feed(append(append([]byte("\x1b[?"), longParams...), []byte(";1049h")...))
	if tr.AltScreen() {
		t.Fatalf("overlong CSI must be discarded cleanly")
	}
	// Standard CSI (no '?'), DECRQM query ($p), and malformed params must be ignored.
	tr.Feed([]byte("\x1b[1049h\x1b[?1049$p\x1b[?1049;>h\x1b[?1049m"))
	if tr.AltScreen() {
		t.Fatalf("non-DECSET / DECRQM sequences must not activate alt-screen")
	}
	// Recovery after malformed/ignored sequences still works.
	tr.Feed([]byte("\x1b[?1049h"))
	if !tr.AltScreen() {
		t.Fatalf("tracker must recover after ignored sequences")
	}
}

func TestMousePolicyAndAllowlist(t *testing.T) {
	cases := []struct {
		raw  string
		want mouseModePolicy
	}{
		{"", mousePolicyAuto},
		{"auto", mousePolicyAuto},
		{"ALLOWLIST", mousePolicyAuto},
		{"alt", mousePolicyAlt},
		{"alt-screen", mousePolicyAlt},
		{"always", mousePolicyAlways},
		{"1", mousePolicyAlways},
		{"off", mousePolicyOff},
		{"0", mousePolicyOff},
		{"false", mousePolicyOff},
		{"unknown-value", mousePolicyAuto},
	}
	for _, tc := range cases {
		if got := parseMouseModePolicy(tc.raw); got != tc.want {
			t.Fatalf("parseMouseModePolicy(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	allowed := []string{"pi", "pi.exe", "NODE.EXE", `C:\Program Files\nodejs\node.exe`, "bun.exe", "claude.exe", "codex.exe", "agy.exe", "opencode.exe"}
	for _, exe := range allowed {
		if !isMouseCapableTUIImage(exe) {
			t.Fatalf("expected %q to be in mouse-capable TUI allowlist", exe)
		}
	}
	denied := []string{"pwsh.exe", "powershell.exe", "cmd.exe", "less.exe", "man.exe", "vim.exe", "git.exe", "PixPin.exe", "notepad.exe", ""}
	for _, exe := range denied {
		if isMouseCapableTUIImage(exe) {
			t.Fatalf("expected %q NOT to be in mouse-capable TUI allowlist", exe)
		}
	}
}

func TestComputeConsoleInputModeAndWriteSyncPolicies(t *testing.T) {
	origIn := uint32(0x01f7) // ENABLE_PROCESSED|LINE|ECHO|WINDOW|MOUSE|INSERT|QUICK_EDIT|EXTENDED|AUTO_POS

	rawNormal := computeConsoleInputMode(origIn, false)
	if rawNormal&enableVirtualTerminalInput == 0 {
		t.Fatalf("normal raw mode must set ENABLE_VIRTUAL_TERMINAL_INPUT")
	}
	if rawNormal&(enableMouseInput|enableWindowInput) != 0 {
		t.Fatalf("normal raw mode must keep ENABLE_MOUSE_INPUT/ENABLE_WINDOW_INPUT off: 0x%x", rawNormal)
	}
	if rawNormal&enableQuickEditMode == 0 || rawNormal&enableExtendedFlags == 0 {
		t.Fatalf("normal raw mode must preserve QuickEdit + ENABLE_EXTENDED_FLAGS: 0x%x", rawNormal)
	}

	rawMouse := computeConsoleInputMode(origIn, true)
	if rawMouse&(enableVirtualTerminalInput|enableMouseInput|enableWindowInput|enableExtendedFlags) !=
		(enableVirtualTerminalInput | enableMouseInput | enableWindowInput | enableExtendedFlags) {
		t.Fatalf("mouse raw mode missing required flags: 0x%x", rawMouse)
	}
	if rawMouse&enableQuickEditMode != 0 {
		t.Fatalf("mouse raw mode must clear QuickEdit so OpenConsole emits WriteSGR1006: 0x%x", rawMouse)
	}

	// 1) Auto policy + allowlisted TUI (e.g. pi/node): enables before ?1049h write, disables after ?1049l write.
	var events []string
	var modes []uint32
	probes := 0
	tuiRunning := true
	now := time.Unix(1700000000, 0)
	ctrl := &rawConsoleController{
		isConsole:        true,
		origIn:           origIn,
		policy:           mousePolicyAuto,
		altProbeInterval: 500 * time.Millisecond,
		setModeFn: func(m uint32) {
			modes = append(modes, m)
			if m&enableMouseInput != 0 {
				events = append(events, "mode:on")
			} else if m == origIn {
				events = append(events, "mode:orig")
			} else {
				events = append(events, "mode:off")
			}
		},
		writeOutFn: func(b []byte) {
			events = append(events, "write:"+string(b))
		},
		allowAltMouseFn: func() bool {
			probes++
			return tuiRunning
		},
		nowFn: func() time.Time { return now },
	}

	// Normal pwsh output outside alt-screen must perform ZERO process probes.
	ctrl.WriteWithMouseSync([]byte("PS> "))
	if probes != 0 || len(modes) != 0 {
		t.Fatalf("expected zero probes/mode switches outside alt-screen, got probes=%d modes=%d", probes, len(modes))
	}

	// Entering alt-screen with allowlisted TUI running turns mouse ON before writing chunk.
	ctrl.WriteWithMouseSync([]byte("\x1b[?1049h"))
	// Rapid chunks within probeInterval reuse cached result (still 1 probe).
	now = now.Add(100 * time.Millisecond)
	ctrl.WriteWithMouseSync([]byte("frame1"))
	if probes != 1 {
		t.Fatalf("expected cached allowlist result within probe interval, got probes=%d", probes)
	}

	// Hard-kill recovery: if TUI dies without sending ?1049l, next chunk past probeInterval turns mouse OFF.
	tuiRunning = false
	now = now.Add(500 * time.Millisecond)
	ctrl.WriteWithMouseSync([]byte("PS> "))
	if ctrl.mouseOn {
		t.Fatalf("expected mouseOn=false after allowlisted TUI disappeared past probe interval")
	}
	if ctrl.tracker.AltScreen() {
		t.Fatalf("expected tracker.AltScreen() cleared after force-kill recovery")
	}
	// Starting an allowlisted process (e.g. normal node script) back in normal shell
	// must NOT re-enable mouse mode until a fresh ?1049h arrives.
	tuiRunning = true
	now = now.Add(600 * time.Millisecond)
	ctrl.WriteWithMouseSync([]byte("node script output\r\n"))
	if ctrl.mouseOn {
		t.Fatalf("normal shell node process must not re-trigger mouse mode after force-kill recovery")
	}

	// Re-enter cleanly and exit via ?1049l.
	ctrl.WriteWithMouseSync([]byte("\x1b[?1049h"))
	ctrl.WriteWithMouseSync([]byte("\x1b[?1049l"))

	wantEvents := []string{
		"write:PS> ",
		"mode:on",
		"write:\x1b[?1049h",
		"write:frame1",
		"write:PS> ",
		"mode:off",
		"write:node script output\r\n",
		"mode:on",
		"write:\x1b[?1049h",
		"write:\x1b[?1049l",
		"mode:off",
	}
	if len(events) != len(wantEvents) {
		t.Fatalf("unexpected auto-policy events:\ngot:  %#v\nwant: %#v", events, wantEvents)
	}
	for i := range wantEvents {
		if events[i] != wantEvents[i] {
			t.Fatalf("event[%d] = %q, want %q", i, events[i], wantEvents[i])
		}
	}

	// 2) Auto policy + non-allowlisted alt-screen app (e.g. less/man): NEVER enables outer mouse mode.
	lessModes := 0
	lessCtrl := &rawConsoleController{
		isConsole:        true,
		origIn:           origIn,
		policy:           mousePolicyAuto,
		altProbeInterval: 500 * time.Millisecond,
		setModeFn:        func(uint32) { lessModes++ },
		writeOutFn:       func([]byte) {},
		allowAltMouseFn:  func() bool { return false },
		nowFn:            func() time.Time { return now },
	}
	lessCtrl.WriteWithMouseSync([]byte("\x1b[?1049hless content"))
	lessCtrl.WriteWithMouseSync([]byte("\x1b[?1049l"))
	if lessModes != 0 || lessCtrl.mouseOn {
		t.Fatalf("non-allowlisted alt-screen app must not enable mouse mode (modes=%d)", lessModes)
	}

	// 3) Alt policy: enables on alt-screen even when allowlist returns false.
	altOn := 0
	altCtrl := &rawConsoleController{
		isConsole:       true,
		origIn:          origIn,
		policy:          mousePolicyAlt,
		setModeFn:       func(m uint32) { if m&enableMouseInput != 0 { altOn++ } },
		writeOutFn:      func([]byte) {},
		allowAltMouseFn: func() bool { return false },
	}
	altCtrl.WriteWithMouseSync([]byte("\x1b[?1049h"))
	if altOn != 1 || !altCtrl.mouseOn {
		t.Fatalf("alt policy must enable mouse mode on alt-screen regardless of allowlist")
	}

	// 4) Restore while mouse & alt-screen are active must emit mouse-reset + alt-screen exit,
	// restore origIn|enableExtendedFlags (when origIn has private bits), and block post-restore writes.
	var restoreEvents []string
	altCtrl.writeOutFn = func(b []byte) { restoreEvents = append(restoreEvents, "write:"+string(b)) }
	wantRestoreMode := origIn | enableExtendedFlags
	altCtrl.setModeFn = func(m uint32) {
		if m == wantRestoreMode {
			restoreEvents = append(restoreEvents, "mode:orig")
		}
	}
	altCtrl.Restore()
	altCtrl.WriteWithMouseSync([]byte("ignored-after-restore"))
	altCtrl.WriteStdout([]byte("also-ignored"))
	wantRestore := []string{"write:\x1b[?1000;1002;1003;1006l", "write:\x1b[?1049l", "mode:orig"}
	if len(restoreEvents) != len(wantRestore) || restoreEvents[0] != wantRestore[0] || restoreEvents[1] != wantRestore[1] || restoreEvents[2] != wantRestore[2] {
		t.Fatalf("unexpected restore events: got %#v, want %#v", restoreEvents, wantRestore)
	}

	// 5) Off policy: never toggles mouse mode even on alt-screen or explicit DECSET.
	offModes := 0
	offCtrl := &rawConsoleController{
		isConsole:  true,
		origIn:     origIn,
		policy:     mousePolicyOff,
		setModeFn:  func(uint32) { offModes++ },
		writeOutFn: func([]byte) {},
	}
	offCtrl.WriteWithMouseSync([]byte("\x1b[?1049h\x1b[?1000h"))
	if offModes != 0 || offCtrl.mouseOn {
		t.Fatalf("off policy must never toggle mouse mode")
	}
}
