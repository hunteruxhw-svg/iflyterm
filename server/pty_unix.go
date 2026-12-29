//go:build darwin || linux

package main

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"
)

func defaultShellCmd() []string {
	if sh := strings.TrimSpace(os.Getenv("SHELL")); sh != "" && filepath.IsAbs(sh) {
		if fi, err := os.Stat(sh); err == nil && !fi.IsDir() {
			return []string{sh}
		}
	}
	for _, cand := range []string{"/bin/zsh", "/bin/bash", "/bin/sh"} {
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return []string{cand}
		}
	}
	return []string{"/bin/sh"}
}

func defaultHeadlessShellCmd() []string {
	sh := defaultShellCmd()
	base := strings.ToLower(filepath.Base(sh[0]))
	if base == "zsh" || base == "bash" {
		return []string{sh[0], "-l"}
	}
	return sh
}

type unixPTY struct {
	ptmx     *os.File
	cmd      *exec.Cmd
	pid      uint32
	waitDone chan struct{}
	exitCode int

	mu        sync.Mutex
	cols      uint16
	rows      uint16
	closed    bool
	closeOnce sync.Once
}

func startTerminalPTY(argv []string, cwd string, cols, rows uint16) (terminalPTY, error) {
	if len(argv) == 0 {
		argv = defaultShellCmd()
	}
	if cols == 0 {
		cols = 120
	}
	if rows == 0 {
		rows = 32
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	if cwd != "" {
		cmd.Dir = cwd
	}

	envOverrides := map[string]string{
		"WT_MIRROR_ACTIVE": "1",
		"TERM":             "xterm-256color",
		"COLORTERM":        "truecolor",
	}
	lang := strings.TrimSpace(os.Getenv("LANG"))
	lcAll := strings.TrimSpace(os.Getenv("LC_ALL"))
	if (lang == "" || lang == "C" || lang == "POSIX") && (lcAll == "" || lcAll == "C" || lcAll == "POSIX") {
		if runtime.GOOS == "darwin" {
			envOverrides["LANG"] = "en_US.UTF-8"
		} else {
			envOverrides["LANG"] = "C.UTF-8"
		}
	}
	for k, v := range askpassEnvOverrides() {
		envOverrides[k] = v
	}
	cmd.Env = setEnvDedup(os.Environ(), envOverrides, false)

	// Let creack/pty own SysProcAttr (Setsid/Setctty/Ctty) cleanly across Linux & macOS.
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{
		Cols: cols,
		Rows: rows,
	})
	if err != nil {
		return nil, fmt.Errorf("start unix pty: %w", err)
	}

	u := &unixPTY{
		ptmx:     ptmx,
		cmd:      cmd,
		pid:      uint32(cmd.Process.Pid),
		waitDone: make(chan struct{}),
		cols:     cols,
		rows:     rows,
	}

	// Single waiter goroutine reaps the child once and exposes WaitExit() cleanly.
	go func() {
		defer close(u.waitDone)
		werr := cmd.Wait()
		if werr == nil {
			u.exitCode = 0
			return
		}
		if ee, ok := werr.(*exec.ExitError); ok {
			code := ee.ExitCode()
			if code < 0 {
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					code = 128 + int(ws.Signal())
				} else {
					code = 1
				}
			}
			u.exitCode = code
			return
		}
		u.exitCode = 1
	}()

	return u, nil
}

func (p *unixPTY) Read(buf []byte) (int, error) {
	n, err := p.ptmx.Read(buf)
	if err != nil && errors.Is(err, syscall.EIO) {
		return n, io.EOF
	}
	return n, err
}

func (p *unixPTY) Write(buf []byte) (int, error) {
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return 0, io.ErrClosedPipe
	}
	return p.ptmx.Write(buf)
}

func (p *unixPTY) Resize(cols, rows uint16) error {
	if cols == 0 || rows == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	if err := pty.Setsize(p.ptmx, &pty.Winsize{Cols: cols, Rows: rows}); err != nil {
		return err
	}
	p.cols = cols
	p.rows = rows
	return nil
}

func (p *unixPTY) Size() (uint16, uint16) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cols, p.rows
}

func (p *unixPTY) ChildPID() uint32 {
	return p.pid
}

func (p *unixPTY) WaitExit() int {
	<-p.waitDone
	return p.exitCode
}

func (p *unixPTY) EchoState() string {
	p.mu.Lock()
	if p.closed || p.ptmx == nil {
		p.mu.Unlock()
		return "unknown"
	}
	ptmx := p.ptmx
	p.mu.Unlock()

	sc, err := ptmx.SyscallConn()
	if err != nil {
		return "unknown"
	}
	state := "unknown"
	if cerr := sc.Control(func(fd uintptr) {
		state = queryUnixPTYEchoState(fd)
	}); cerr != nil {
		return "unknown"
	}
	return state
}

func (p *unixPTY) Close() error {
	var closeErr error
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		p.mu.Unlock()

		// Terminate child process group first so descendant slave FDs close cleanly,
		// unblocking any pending ptmx.Read() on macOS/Linux without deadlocking Close().
		// Interactive shells ignore SIGTERM and respond immediately to SIGHUP.
		if p.pid > 1 && p.pid <= math.MaxInt32 {
			select {
			case <-p.waitDone:
				// Child already reaped; do NOT signal a potentially recycled PID/PGID.
			default:
				_ = syscall.Kill(-int(p.pid), syscall.SIGHUP)
				select {
				case <-p.waitDone:
				case <-time.After(400 * time.Millisecond):
					_ = syscall.Kill(-int(p.pid), syscall.SIGTERM)
					select {
					case <-p.waitDone:
					case <-time.After(800 * time.Millisecond):
						_ = syscall.Kill(-int(p.pid), syscall.SIGKILL)
						select {
						case <-p.waitDone:
						case <-time.After(300 * time.Millisecond):
						}
					}
				}
			}
		}
		closeErr = p.ptmx.Close()
	})
	return closeErr
}

type rawConsoleController struct {
	isConsole  bool
	mu         sync.Mutex
	fd         int
	oldState   *term.State
	restored   bool
	tracker    vtMouseModeTracker
	writeOutFn func([]byte)
}

func enterRawConsole() *rawConsoleController {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return &rawConsoleController{}
	}
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return &rawConsoleController{}
	}
	return &rawConsoleController{
		isConsole: true,
		fd:        fd,
		oldState:  oldState,
	}
}

func (c *rawConsoleController) IsConsole() bool {
	return c != nil && c.isConsole
}

func (c *rawConsoleController) SetProcessRootPID(uint32) {}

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
	c.tracker.Feed(chunk)
	c.writeStdoutLocked(chunk)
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
	wasMouse := c.tracker.ExplicitMouse()
	wasAlt := c.tracker.AltScreen()
	c.restored = true
	if wasMouse {
		c.writeStdoutLocked([]byte("\x1b[?1000;1002;1003;1006l"))
	}
	if wasAlt {
		c.writeStdoutLocked([]byte("\x1b[?1049l"))
	}
	if c.oldState != nil {
		_ = term.Restore(c.fd, c.oldState)
	}
}

func getConsoleSize() (cols, rows uint16, ok bool) {
	fd := int(os.Stdout.Fd())
	if !term.IsTerminal(fd) {
		fd = int(os.Stdin.Fd())
	}
	w, h, err := term.GetSize(fd)
	if err != nil || w <= 0 || h <= 0 {
		return 120, 32, false
	}
	if w > 65535 {
		w = 65535
	}
	if h > 65535 {
		h = 65535
	}
	return uint16(w), uint16(h), true
}

func watchLocalResize(done <-chan struct{}, initialCols, initialRows uint16, onResize func(cols, rows uint16)) {
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGWINCH)
	defer signal.Stop(sigCh)

	lastCols, lastRows := initialCols, initialRows
	for {
		select {
		case <-done:
			return
		case <-sigCh:
			c, r, ok := getConsoleSize()
			if ok && (c != lastCols || r != lastRows) {
				lastCols, lastRows = c, r
				onResize(c, r)
			}
		}
	}
}

func notifyTerminateSignals(ch chan<- os.Signal) {
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
}

// hasMouseCapableTUIInTree returns false on Unix because native PTYs forward DECSET
// mouse modes (?1000/?1002/?1003/?1006) directly to xterm.js without ConPTY filtering.
func hasMouseCapableTUIInTree(rootPID uint32) bool {
	return false
}

func detectMouseCapablePIDs(rootPIDs []uint32) map[uint32]bool {
	return nil
}
