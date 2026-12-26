//go:build windows

package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	enableVirtualTerminalInput      = 0x0200
	enableVirtualTerminalProcessing = 0x0004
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

func (p *conPTY) Wait() int {
	_, _ = windows.WaitForSingleObject(p.process, windows.INFINITE)
	var code uint32
	_ = windows.GetExitCodeProcess(p.process, &code)
	return int(code)
}

func (p *conPTY) Close() {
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
}

// enterRawConsole configures the current console for transparent 1:1 VT passthrough
// without altering Windows Terminal's mouse selection, scrollback, or keybindings.
func enterRawConsole() (restore func(), isConsole bool) {
	inH := windows.Handle(os.Stdin.Fd())
	outH := windows.Handle(os.Stdout.Fd())

	var origIn, origOut uint32
	if err := windows.GetConsoleMode(inH, &origIn); err != nil {
		return func() {}, false
	}
	if err := windows.GetConsoleMode(outH, &origOut); err != nil {
		return func() {}, false
	}

	origInCP, _, _ := procGetConsoleCP.Call()
	origOutCP, _, _ := procGetConsoleOutCP.Call()

	// Disable line buffering, echo, and Ctrl+C signal translation; enable VT input.
	// Explicitly preserve QuickEdit and ExtendedFlags so WT mouse selection stays native.
	newIn := (origIn &^ (windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT | windows.ENABLE_PROCESSED_INPUT)) | enableVirtualTerminalInput
	newOut := origOut | enableVirtualTerminalProcessing

	_ = windows.SetConsoleMode(inH, newIn)
	_ = windows.SetConsoleMode(outH, newOut)
	procSetConsoleCP.Call(65001)
	procSetConsoleOutCP.Call(65001)

	return func() {
		_ = windows.SetConsoleMode(inH, origIn)
		_ = windows.SetConsoleMode(outH, origOut)
		if origInCP != 0 {
			procSetConsoleCP.Call(origInCP)
		}
		if origOutCP != 0 {
			procSetConsoleOutCP.Call(origOutCP)
		}
	}, true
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

func isProcessAlive(pid uint32) bool {
	if pid == 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	const stillActive = 259
	return code == stillActive
}

// findForegroundProcess walks the descendant tree of rootPID and returns the
// deepest active non-infrastructure executable name (e.g. "claude.exe", "agy.exe", "pwsh.exe").
func findForegroundProcess(rootPID uint32, fallback string) string {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return fallback
	}
	defer windows.CloseHandle(snap)

	type procNode struct {
		pid  uint32
		ppid uint32
		name string
	}
	children := make(map[uint32][]procNode)
	var rootName string

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err := windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		name := syscall.UTF16ToString(entry.ExeFile[:])
		if entry.ProcessID == rootPID {
			rootName = name
		}
		children[entry.ParentProcessID] = append(children[entry.ParentProcessID], procNode{
			pid:  entry.ProcessID,
			ppid: entry.ParentProcessID,
			name: name,
		})
	}

	ignored := map[string]bool{
		"conhost.exe":     true,
		"openconsole.exe": true,
		"git.exe":         true,
		"esbuild.exe":     true,
		"rg.exe":          true,
	}
	isHelperProc := func(lower string) bool {
		if ignored[lower] {
			return true
		}
		return strings.HasPrefix(lower, "wt-mirror") ||
			strings.HasPrefix(lower, "iflyterm") ||
			strings.HasPrefix(lower, "tailterm") ||
			strings.Contains(lower, "mcp")
	}

	bestName := rootName
	if bestName == "" {
		bestName = fallback
	}
	bestDepth := 0

	type qItem struct {
		pid   uint32
		depth int
	}
	queue := []qItem{{pid: rootPID, depth: 0}}
	visited := map[uint32]bool{rootPID: true}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, ch := range children[cur.pid] {
			if visited[ch.pid] {
				continue
			}
			visited[ch.pid] = true
			lower := strings.ToLower(ch.name)
			if isHelperProc(lower) {
				continue
			}
			d := cur.depth + 1
			if d >= bestDepth {
				bestDepth = d
				bestName = ch.name
			}
			queue = append(queue, qItem{pid: ch.pid, depth: d})
		}
	}
	return filepath.Base(bestName)
}

// hasProcessInTree reports whether rootPID or any of its live descendant processes
// matches one of targetNames (case-insensitive executable basename, e.g. "agy.exe").
func hasProcessInTree(rootPID uint32, targetNames ...string) bool {
	if rootPID == 0 || len(targetNames) == 0 {
		return false
	}
	want := make(map[string]bool, len(targetNames))
	for _, n := range targetNames {
		want[strings.ToLower(strings.TrimSpace(n))] = true
	}

	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(snap)

	type procNode struct {
		pid  uint32
		name string
	}
	children := make(map[uint32][]procNode)
	names := make(map[uint32]string)

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err := windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		name := strings.ToLower(filepath.Base(syscall.UTF16ToString(entry.ExeFile[:])))
		names[entry.ProcessID] = name
		children[entry.ParentProcessID] = append(children[entry.ParentProcessID], procNode{
			pid:  entry.ProcessID,
			name: name,
		})
	}

	queue := []uint32{rootPID}
	visited := map[uint32]bool{rootPID: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if want[names[cur]] {
			return true
		}
		for _, ch := range children[cur] {
			if visited[ch.pid] {
				continue
			}
			visited[ch.pid] = true
			if want[ch.name] {
				return true
			}
			queue = append(queue, ch.pid)
		}
	}
	return false
}
