//go:build windows

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func defaultShellCmd() []string {
	if p, err := exec.LookPath("pwsh.exe"); err == nil {
		return []string{p}
	}
	candidates := []string{
		`C:\Program Files\PowerShell\7\pwsh.exe`,
		`D:\Program Files\PowerShell\7\pwsh.exe`,
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return []string{c}
		}
	}
	return []string{"powershell.exe"}
}

func startTerminalPTY(argv []string, cwd string, cols, rows uint16) (terminalPTY, error) {
	if len(argv) == 0 {
		argv = defaultShellCmd()
	}
	cmdline := windows.ComposeCommandLine(argv)
	return startConPTY(cmdline, cwd, cols, rows)
}

const (
	enableWindowInput               = 0x0008
	enableMouseInput                = 0x0010
	enableInsertMode                = 0x0020
	enableQuickEditMode             = 0x0040
	enableExtendedFlags             = 0x0080
	enableAutoPosition              = 0x0100
	enableVirtualTerminalInput      = 0x0200
	enableVirtualTerminalProcessing = 0x0004
	consolePrivateInputModes        = enableInsertMode | enableQuickEditMode | enableExtendedFlags | enableAutoPosition
)

var (
	modKernel32          = windows.NewLazySystemDLL("kernel32.dll")
	procSetConsoleCP     = modKernel32.NewProc("SetConsoleCP")
	procSetConsoleOutCP  = modKernel32.NewProc("SetConsoleOutputCP")
	procGetConsoleCP     = modKernel32.NewProc("GetConsoleCP")
	procGetConsoleOutCP  = modKernel32.NewProc("GetConsoleOutputCP")
	procSetCtrlHandler   = modKernel32.NewProc("SetConsoleCtrlHandler")
)

type conPTY struct {
	hpc     windows.Handle
	inW     windows.Handle
	outR    windows.Handle
	process windows.Handle
	job     windows.Handle
	pid     uint32

	mu        sync.Mutex
	cols      uint16
	rows      uint16
	closed    bool
	closeOnce sync.Once
}

func startConPTY(cmdline string, cwd string, cols, rows uint16) (*conPTY, error) {
	if cols < 20 {
		cols = 80
	}
	if rows < 5 {
		rows = 24
	}
	// Restore default Ctrl+C inheritance for child processes.
	procSetCtrlHandler.Call(0, 0)

	var inR, inW, outR, outW windows.Handle
	if err := windows.CreatePipe(&inR, &inW, nil, 0); err != nil {
		return nil, fmt.Errorf("create input pipe: %w", err)
	}
	if err := windows.CreatePipe(&outR, &outW, nil, 0); err != nil {
		windows.CloseHandle(inR)
		windows.CloseHandle(inW)
		return nil, fmt.Errorf("create output pipe: %w", err)
	}

	var hpc windows.Handle
	sz := windows.Coord{X: int16(cols), Y: int16(rows)}
	if err := windows.CreatePseudoConsole(sz, inR, outW, 0, &hpc); err != nil {
		windows.CloseHandle(inR)
		windows.CloseHandle(inW)
		windows.CloseHandle(outR)
		windows.CloseHandle(outW)
		return nil, fmt.Errorf("CreatePseudoConsole: %w", err)
	}
	// ConPTY holds its own references to inR/outW.
	windows.CloseHandle(inR)
	windows.CloseHandle(outW)

	fail := func(err error) (*conPTY, error) {
		windows.ClosePseudoConsole(hpc)
		windows.CloseHandle(inW)
		windows.CloseHandle(outR)
		return nil, err
	}

	attrs, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return fail(fmt.Errorf("NewProcThreadAttributeList: %w", err))
	}
	defer attrs.Delete()

	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, *(*unsafe.Pointer)(unsafe.Pointer(&hpc)), unsafe.Sizeof(hpc)); err != nil {
		return fail(fmt.Errorf("UpdateProcThreadAttribute: %w", err))
	}

	cmdlineW, err := windows.UTF16PtrFromString(cmdline)
	if err != nil {
		return fail(fmt.Errorf("cmdline utf16: %w", err))
	}
	var cwdW *uint16
	if cwd != "" {
		cwdW, err = windows.UTF16PtrFromString(cwd)
		if err != nil {
			return fail(fmt.Errorf("cwd utf16: %w", err))
		}
	}

	// Mark environment so child processes can optionally detect mirror wrapper without side effects.
	env := os.Environ()
	env = append(env, "WT_MIRROR_ACTIVE=1")
	envBlock := make([]uint16, 0, 4096)
	for _, kv := range env {
		u, uerr := windows.UTF16FromString(kv)
		if uerr != nil {
			continue
		}
		envBlock = append(envBlock, u...)
	}
	envBlock = append(envBlock, 0)

	var si windows.StartupInfoEx
	si.StartupInfo.Cb = uint32(unsafe.Sizeof(si))
	si.StartupInfo.Flags = windows.STARTF_USESTDHANDLES
	si.ProcThreadAttributeList = attrs.List()

	var pi windows.ProcessInformation
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_SUSPENDED)
	if err := windows.CreateProcess(nil, cmdlineW, nil, nil, false, flags, &envBlock[0], cwdW, &si.StartupInfo, &pi); err != nil {
		return fail(fmt.Errorf("CreateProcess(%s): %w", cmdline, err))
	}

	job, jerr := windows.CreateJobObject(nil, nil)
	if jerr == nil {
		var limit windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		limit.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		if _, serr := windows.SetInformationJobObject(
			job,
			windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&limit)),
			uint32(unsafe.Sizeof(limit)),
		); serr == nil {
			_ = windows.AssignProcessToJobObject(job, pi.Process)
		}
	}

	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		if job != 0 {
			windows.CloseHandle(job)
		}
		windows.TerminateProcess(pi.Process, 1)
		windows.CloseHandle(pi.Process)
		windows.CloseHandle(pi.Thread)
		return fail(fmt.Errorf("ResumeThread: %w", err))
	}
	windows.CloseHandle(pi.Thread)

	return &conPTY{
		hpc:     hpc,
		inW:     inW,
		outR:    outR,
		process: pi.Process,
		job:     job,
		pid:     pi.ProcessId,
		cols:    cols,
		rows:    rows,
	}, nil
}

func (p *conPTY) Read(buf []byte) (int, error) {
	var n uint32
	err := windows.ReadFile(p.outR, buf, &n, nil)
	if err != nil {
		if err == windows.ERROR_BROKEN_PIPE || err == windows.ERROR_HANDLE_EOF {
			return int(n), io.EOF
		}
		return int(n), err
	}
	if n == 0 {
		return 0, io.EOF
	}
	return int(n), nil
}

func (p *conPTY) Write(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0, io.ErrClosedPipe
	}
	total := 0
	for total < len(data) {
		var n uint32
		if err := windows.WriteFile(p.inW, data[total:], &n, nil); err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
		total += int(n)
	}
	return total, nil
}

func (p *conPTY) Resize(cols, rows uint16) error {
	if cols < 20 {
		cols = 20
	}
	if rows < 5 {
		rows = 5
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	if p.cols == cols && p.rows == rows {
		return nil
	}
	if err := windows.ResizePseudoConsole(p.hpc, windows.Coord{X: int16(cols), Y: int16(rows)}); err != nil {
		return err
	}
	p.cols = cols
	p.rows = rows
	return nil
}

func (p *conPTY) Size() (uint16, uint16) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cols, p.rows
}

func (p *conPTY) ChildPID() uint32 {
	return p.pid
}

func (p *conPTY) WaitExit() int {
	return p.Wait()
}

func (p *conPTY) Wait() int {
	_, _ = windows.WaitForSingleObject(p.process, windows.INFINITE)
	var code uint32
	_ = windows.GetExitCodeProcess(p.process, &code)
	return int(code)
}

func (p *conPTY) Close() error {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		p.mu.Unlock()

		windows.ClosePseudoConsole(p.hpc)
		windows.CloseHandle(p.inW)
		windows.CloseHandle(p.outR)
		if p.job != 0 {
			windows.CloseHandle(p.job)
		}
		windows.CloseHandle(p.process)
	})
	return nil
}

// mouseModePolicy controls when rawConsoleController enables outer ENABLE_MOUSE_INPUT
// (clearing QuickEdit so OpenConsole emits WriteSGR1006 to Windows Terminal).
//
// Windows inbox ConPTY (conhost.exe) consumes DECSET 1000/1002/1003/1006 internally
// and never forwards mouse-enable sequences to its output pipe; it DOES reliably forward
// alternate screen transitions (?1049h/?1049l). Therefore the default "auto" policy
// enables outer mouse mode when entering alternate screen AND the session process tree
// contains a known mouse-aware TUI (or if explicit mouse DECSET is forwarded).
type mouseModePolicy int

const (
	mousePolicyAuto mouseModePolicy = iota // default: alt-screen + mouse-capable TUI allowlist (or explicit mouse DECSET)
	mousePolicyAlt                         // any alt-screen app (or explicit mouse DECSET)
	mousePolicyAlways                      // always keep outer mouse input enabled while mirrored
	mousePolicyOff                         // never enable outer mouse input (preserve legacy QuickEdit)
)

const defaultAltMouseProbeInterval = 500 * time.Millisecond

func parseMouseModePolicy(raw string) mouseModePolicy {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto", "allowlist":
		return mousePolicyAuto
	case "alt", "altscreen", "alt-screen":
		return mousePolicyAlt
	case "always", "on", "1", "true":
		return mousePolicyAlways
	case "off", "0", "false", "none":
		return mousePolicyOff
	default:
		return mousePolicyAuto
	}
}

func resolveMouseModePolicy() mouseModePolicy {
	if v, ok := os.LookupEnv("WT_MIRROR_MOUSE"); ok && strings.TrimSpace(v) != "" {
		return parseMouseModePolicy(v)
	}
	if v, ok := os.LookupEnv("IFLYTERM_MOUSE"); ok && strings.TrimSpace(v) != "" {
		return parseMouseModePolicy(v)
	}
	return mousePolicyAuto
}

// isMouseCapableTUIImage reports whether a Windows process image name belongs to
// a known full-screen TUI runtime that handles SGR mouse sequences when in alt-screen.
// Non-mouse alt-screen apps (less, man, unconfigured vim) are intentionally excluded
// in default "auto" mode so SGR mouse sequences do not leak into their input.
func isMouseCapableTUIImage(exe string) bool {
	name := strings.ToLower(strings.TrimSpace(exe))
	if idx := strings.LastIndexAny(name, `/\`); idx >= 0 {
		name = name[idx+1:]
	}
	name = strings.TrimSuffix(name, ".exe")
	switch name {
	case "pi", "node", "bun", "deno", "claude", "codex", "agy", "antigravity", "gemini", "opencode":
		return true
	default:
		return false
	}
}

// hasMouseCapableTUIInTree checks rootPID and all of its active descendants for
// any process matching isMouseCapableTUIImage.
func hasMouseCapableTUIInTree(rootPID uint32) bool {
	if rootPID == 0 {
		return false
	}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(snap)

	children := make(map[uint32][]uint32)
	names := make(map[uint32]string)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err := windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		pid := entry.ProcessID
		names[pid] = windows.UTF16ToString(entry.ExeFile[:])
		children[entry.ParentProcessID] = append(children[entry.ParentProcessID], pid)
	}

	visited := map[uint32]bool{rootPID: true}
	queue := []uint32{rootPID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if name, ok := names[cur]; ok && isMouseCapableTUIImage(name) {
			return true
		}
		for _, child := range children[cur] {
			if !visited[child] {
				visited[child] = true
				queue = append(queue, child)
			}
		}
	}
	return false
}

// rawConsoleController manages the outer Windows console mode during a mirrored session.
// By default it preserves Windows Terminal's native QuickEdit mouse selection and scrollback,
// and dynamically enables ENABLE_MOUSE_INPUT|ENABLE_WINDOW_INPUT (temporarily suspending
// QuickEdit so OpenConsole emits WriteSGR1006) only when an inner mouse-capable TUI enters
// alternate screen (or explicit mouse DECSET is forwarded).
type rawConsoleController struct {
	isConsole         bool
	mu                sync.Mutex
	inH               windows.Handle
	outH              windows.Handle
	origIn            uint32
	origOut           uint32
	origInCP          uintptr
	origOutCP         uintptr
	policy            mouseModePolicy
	rootPID           uint32
	mouseOn           bool
	restored          bool
	altAllowCached    bool
	altAllowCheckedAt time.Time
	altProbeInterval  time.Duration
	tracker           vtMouseModeTracker
	setModeFn         func(uint32)
	writeOutFn        func([]byte)
	allowAltMouseFn   func() bool
	nowFn             func() time.Time
}

func computeConsoleInputMode(origIn uint32, mouseEnabled bool) uint32 {
	// Disable line buffering, echo, and Ctrl+C signal translation; enable VT input.
	// Explicitly clear mouse/window input when mouse mode is off so normal shells
	// keep Windows Terminal's native QuickEdit selection and scrollback intact.
	baseRawIn := (origIn &^ (windows.ENABLE_ECHO_INPUT |
		windows.ENABLE_LINE_INPUT |
		windows.ENABLE_PROCESSED_INPUT |
		enableMouseInput |
		enableWindowInput)) | enableVirtualTerminalInput
	if mouseEnabled {
		// In conhost/OpenConsole (SetConsoleInputModeImpl), ENABLE_MOUSE_INPUT is ignored
		// while CONSOLE_QUICK_EDIT_MODE is set, and private flags only take effect when
		// at least one private-mode bit (ENABLE_EXTENDED_FLAGS) is present.
		return (baseRawIn &^ enableQuickEditMode) | enableExtendedFlags | enableMouseInput | enableWindowInput
	}
	if (origIn & consolePrivateInputModes) != 0 {
		return baseRawIn | enableExtendedFlags
	}
	return baseRawIn
}

// enterRawConsole configures the current console for transparent 1:1 VT passthrough
// without altering Windows Terminal's mouse selection, scrollback, or keybindings
// (unless WT_MIRROR_MOUSE=always).
func enterRawConsole() *rawConsoleController {
	inH := windows.Handle(os.Stdin.Fd())
	outH := windows.Handle(os.Stdout.Fd())

	var origIn, origOut uint32
	if err := windows.GetConsoleMode(inH, &origIn); err != nil {
		return &rawConsoleController{}
	}
	if err := windows.GetConsoleMode(outH, &origOut); err != nil {
		return &rawConsoleController{}
	}

	origInCP, _, _ := procGetConsoleCP.Call()
	origOutCP, _, _ := procGetConsoleOutCP.Call()

	policy := resolveMouseModePolicy()
	initialMouse := policy == mousePolicyAlways
	newIn := computeConsoleInputMode(origIn, initialMouse)
	newOut := origOut | enableVirtualTerminalProcessing

	_ = windows.SetConsoleMode(inH, newIn)
	_ = windows.SetConsoleMode(outH, newOut)
	procSetConsoleCP.Call(65001)
	procSetConsoleOutCP.Call(65001)

	return &rawConsoleController{
		isConsole:        true,
		inH:              inH,
		outH:             outH,
		origIn:           origIn,
		origOut:          origOut,
		origInCP:         origInCP,
		origOutCP:        origOutCP,
		policy:           policy,
		mouseOn:          initialMouse,
		altProbeInterval: defaultAltMouseProbeInterval,
	}
}

func (c *rawConsoleController) IsConsole() bool {
	return c != nil && c.isConsole
}

// SetProcessRootPID binds the mirrored session's shell/root PID so auto mouse mode
// can verify whether an allowlisted mouse-capable TUI is running inside alt-screen.
func (c *rawConsoleController) SetProcessRootPID(pid uint32) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.rootPID = pid
	c.altAllowCheckedAt = time.Time{}
	c.mu.Unlock()
}

func (c *rawConsoleController) applyInputModeLocked(mode uint32) {
	if c.setModeFn != nil {
		c.setModeFn(mode)
		return
	}
	_ = windows.SetConsoleMode(c.inH, mode)
}

func (c *rawConsoleController) writeStdoutLocked(b []byte) {
	if len(b) == 0 {
		return
	}
	if c.writeOutFn != nil {
		c.writeOutFn(b)
		return
	}
	_, _ = os.Stdout.Write(b)
}

func (c *rawConsoleController) setMouseModeLocked(enabled bool) {
	if c.restored || c.mouseOn == enabled {
		return
	}
	c.applyInputModeLocked(computeConsoleInputMode(c.origIn, enabled))
	c.mouseOn = enabled
}

func (c *rawConsoleController) nowLocked() time.Time {
	if c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

func (c *rawConsoleController) probeIntervalLocked() time.Duration {
	if c.altProbeInterval > 0 {
		return c.altProbeInterval
	}
	return defaultAltMouseProbeInterval
}

func (c *rawConsoleController) checkAltMouseAllowedLocked() bool {
	if c.allowAltMouseFn != nil {
		return c.allowAltMouseFn()
	}
	return hasMouseCapableTUIInTree(c.rootPID)
}

// WriteStdout writes raw bytes to stdout serialized with mouse-mode transitions and Restore(),
// preventing interleaved VT/OSC sequences or post-Restore writes from background goroutines.
func (c *rawConsoleController) WriteStdout(b []byte) {
	if len(b) == 0 {
		return
	}
	if c == nil {
		_, _ = os.Stdout.Write(b)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.restored {
		return
	}
	c.writeStdoutLocked(b)
}

// WriteWithMouseSync scans chunk for ConPTY-forwarded alternate-screen (?1049h/l, ?1047h/l,
// ?47h/l) and explicit mouse DECSET transitions, then updates the outer console input mode
// around the stdout write (enabling before write, disabling after write) under a single lock
// shared with Restore().
func (c *rawConsoleController) WriteWithMouseSync(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	if c == nil {
		_, _ = os.Stdout.Write(chunk)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.restored {
		return
	}
	if !c.isConsole || c.policy == mousePolicyOff {
		c.writeStdoutLocked(chunk)
		return
	}
	if c.policy == mousePolicyAlways {
		if !c.mouseOn {
			c.setMouseModeLocked(true)
		}
		c.writeStdoutLocked(chunk)
		return
	}

	prevAlt := c.tracker.AltScreen()
	c.tracker.Feed(chunk)
	nextAlt := c.tracker.AltScreen()
	nextExplicit := c.tracker.ExplicitMouse()

	var wantMouse bool
	switch {
	case nextExplicit:
		wantMouse = true
	case !nextAlt:
		wantMouse = false
		c.altAllowCached = false
		c.altAllowCheckedAt = time.Time{}
	case c.policy == mousePolicyAlt:
		wantMouse = true
	default: // mousePolicyAuto
		now := c.nowLocked()
		if !prevAlt || c.altAllowCheckedAt.IsZero() || now.Sub(c.altAllowCheckedAt) >= c.probeIntervalLocked() {
			c.altAllowCached = c.checkAltMouseAllowedLocked()
			c.altAllowCheckedAt = now
		}
		wantMouse = c.altAllowCached
	}

	if !c.mouseOn && wantMouse {
		c.setMouseModeLocked(true)
	}
	c.writeStdoutLocked(chunk)
	if c.mouseOn && !wantMouse {
		c.setMouseModeLocked(false)
	}
}

func (c *rawConsoleController) Restore() {
	if c == nil || !c.isConsole {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.restored {
		return
	}
	wasMouseOn := c.mouseOn
	c.mouseOn = false
	c.restored = true
	if wasMouseOn {
		// Clear DECSET mouse reporting on the outer terminal before restoring console modes
		// so an abruptly terminated TUI never leaves mouse sequences leaking into the parent shell.
		c.writeStdoutLocked([]byte("\x1b[?1000;1002;1003;1006l"))
	}
	c.applyInputModeLocked(c.origIn)
	if c.setModeFn == nil {
		_ = windows.SetConsoleMode(c.outH, c.origOut)
		if c.origInCP != 0 {
			procSetConsoleCP.Call(c.origInCP)
		}
		if c.origOutCP != 0 {
			procSetConsoleOutCP.Call(c.origOutCP)
		}
	}
}

// vtMouseModeTracker incrementally scans a ConPTY VT output stream across arbitrary chunk
// boundaries to track alternate screen buffer (?1049/?1047/?47), explicit DECSET/DECRST
// mouse tracking (1000/1002/1003, if forwarded by a newer PTY), and hard terminal reset
// (RIS \x1bc).
//
// Note: Windows inbox ConPTY (conhost.exe) consumes DECSET 1000/1002/1003/1006 internally
// and never forwards them to its output pipe, so AltScreen() is the primary runtime signal
// on Windows.
type vtMouseModeTracker struct {
	state        int // 0=normal, 1=ESC, 2=CSI, 3=OSC, 4=OSC_ESC, 5=DCS/APC/PM/SOS, 6=DCS_ESC
	csiBuf       []byte
	csiOverflow  bool
	skipLen      int
	altScreen    bool // ?1049 / ?1047 / ?47 alternate screen buffer active
	trackingMode int  // 0 (off) | 1000 | 1002 | 1003 (if explicitly forwarded by PTY)
}

func (t *vtMouseModeTracker) AltScreen() bool {
	return t.altScreen
}

func (t *vtMouseModeTracker) ExplicitMouse() bool {
	return t.trackingMode != 0
}

func (t *vtMouseModeTracker) Reset() {
	t.state = 0
	t.csiBuf = t.csiBuf[:0]
	t.csiOverflow = false
	t.skipLen = 0
	t.altScreen = false
	t.trackingMode = 0
}

func (t *vtMouseModeTracker) handleEscDispatch(b byte) {
	switch b {
	case '[':
		t.state = 2
		t.csiBuf = t.csiBuf[:0]
		t.csiOverflow = false
	case 'c':
		// RIS (Full Reset) exits alternate screen and clears mouse tracking modes.
		t.altScreen = false
		t.trackingMode = 0
		t.state = 0
	case ']':
		t.state = 3
		t.skipLen = 0
	case 'P', 'X', '^', '_':
		// DCS, SOS, PM, APC string sequences: ignore payload until ST.
		t.state = 5
		t.skipLen = 0
	case 0x1b:
		t.state = 1
	default:
		t.state = 0
	}
}

func (t *vtMouseModeTracker) Feed(p []byte) {
	if len(p) == 0 {
		return
	}
	if t.state == 0 && bytes.IndexByte(p, 0x1b) < 0 {
		return
	}
	for _, b := range p {
		switch t.state {
		case 0: // normal
			if b == 0x1b {
				t.state = 1
			}
		case 1: // saw ESC
			t.handleEscDispatch(b)
		case 2: // inside CSI
			switch {
			case b >= 0x20 && b <= 0x3F:
				if !t.csiOverflow {
					if len(t.csiBuf) < 64 {
						t.csiBuf = append(t.csiBuf, b)
					} else {
						t.csiOverflow = true
						t.csiBuf = t.csiBuf[:0]
					}
				}
			case b >= 0x40 && b <= 0x7E:
				if !t.csiOverflow {
					t.handleCSI(t.csiBuf, b)
				}
				t.csiBuf = t.csiBuf[:0]
				t.csiOverflow = false
				t.state = 0
			case b == 0x1b:
				t.csiBuf = t.csiBuf[:0]
				t.csiOverflow = false
				t.state = 1
			case b == 0x18 || b == 0x1a:
				t.csiBuf = t.csiBuf[:0]
				t.csiOverflow = false
				t.state = 0
			case b < 0x20:
				// Per ECMA-48, C0 controls execute without aborting CSI.
			default:
				t.csiBuf = t.csiBuf[:0]
				t.csiOverflow = false
				t.state = 0
			}
		case 3: // inside OSC
			if b == 0x07 || b == 0x18 || b == 0x1a {
				t.state = 0
				t.skipLen = 0
			} else if b == 0x1b {
				t.state = 4
			} else {
				t.skipLen++
				if t.skipLen > 4096 {
					t.state = 0
					t.skipLen = 0
				}
			}
		case 4: // saw ESC inside OSC
			t.skipLen = 0
			if b == '\\' {
				t.state = 0
			} else {
				t.handleEscDispatch(b)
			}
		case 5: // inside DCS/SOS/PM/APC
			if b == 0x18 || b == 0x1a {
				t.state = 0
				t.skipLen = 0
			} else if b == 0x1b {
				t.state = 6
			} else {
				t.skipLen++
				if t.skipLen > 4096 {
					t.state = 0
					t.skipLen = 0
				}
			}
		case 6: // saw ESC inside DCS/SOS/PM/APC
			t.skipLen = 0
			if b == '\\' {
				t.state = 0
			} else {
				t.handleEscDispatch(b)
			}
		}
	}
}

func (t *vtMouseModeTracker) handleCSI(params []byte, final byte) {
	if (final != 'h' && final != 'l') || len(params) < 2 || params[0] != '?' {
		return
	}
	enable := final == 'h'
	// Validate DEC private mode parameter list: only digits and ';' allowed after '?'.
	for i := 1; i < len(params); i++ {
		c := params[i]
		if (c < '0' || c > '9') && c != ';' {
			return
		}
	}
	val := 0
	hasDigit := false
	applyParam := func(p int) {
		switch p {
		case 47, 1047, 1049:
			t.altScreen = enable
		case 1000, 1002, 1003:
			// Matches Windows Terminal TerminalInput::SetInputMode: tracking modes are
			// mutually exclusive, and resetting any clears active tracking.
			if enable {
				t.trackingMode = p
			} else {
				t.trackingMode = 0
			}
		}
	}
	for i := 1; i < len(params); i++ {
		c := params[i]
		if c == ';' {
			if hasDigit {
				applyParam(val)
				val = 0
				hasDigit = false
			}
			continue
		}
		hasDigit = true
		if val < 100000 {
			val = val*10 + int(c-'0')
		}
	}
	if hasDigit {
		applyParam(val)
	}
}

func getConsoleSize() (cols, rows uint16, ok bool) {
	outH := windows.Handle(os.Stdout.Fd())
	var info windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(outH, &info); err != nil {
		return 120, 30, false
	}
	w := info.Window.Right - info.Window.Left + 1
	h := info.Window.Bottom - info.Window.Top + 1
	if w <= 0 {
		w = 120
	}
	if h <= 0 {
		h = 30
	}
	return uint16(w), uint16(h), true
}

func watchLocalResize(done <-chan struct{}, initialCols, initialRows uint16, onResize func(cols, rows uint16)) {
	lastCols, lastRows := initialCols, initialRows
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			c, r, ok := getConsoleSize()
			if ok && (c != lastCols || r != lastRows) {
				lastCols, lastRows = c, r
				onResize(c, r)
			}
		}
	}
}

func notifyTerminateSignals(ch chan<- os.Signal) {
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
}
