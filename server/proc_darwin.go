//go:build darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	darwinProcMu    sync.Mutex
	darwinProcAt    time.Time
	darwinProcCache map[uint32]procEntry

	darwinCwdMu    sync.Mutex
	darwinCwdCache = make(map[uint32]struct {
		cwd string
		at  time.Time
	})

	darwinStartMu    sync.Mutex
	darwinStartCache = make(map[uint32]struct {
		started time.Time
		at      time.Time
	})
)

func parseDarwinPSLine(line string) (pid, ppid uint32, state, comm string, ok bool) {
	s := strings.TrimSpace(line)
	if s == "" {
		return 0, 0, "", "", false
	}
	// Extract exactly 3 leading whitespace-separated tokens (pid, ppid, state);
	// everything remaining on the line is the full comm path (which may contain spaces).
	var fields [3]string
	rem := s
	for i := 0; i < 3; i++ {
		rem = strings.TrimLeft(rem, " \t")
		idx := strings.IndexAny(rem, " \t")
		if idx <= 0 {
			return 0, 0, "", "", false
		}
		fields[i] = rem[:idx]
		rem = rem[idx:]
	}
	comm = strings.TrimSpace(rem)
	if comm == "" {
		return 0, 0, "", "", false
	}
	p64, err1 := strconv.ParseUint(fields[0], 10, 32)
	pp64, err2 := strconv.ParseUint(fields[1], 10, 32)
	if err1 != nil || err2 != nil || p64 == 0 {
		return 0, 0, "", "", false
	}
	return uint32(p64), uint32(pp64), fields[2], comm, true
}

func snapshotProcesses() map[uint32]procEntry {
	darwinProcMu.Lock()
	if len(darwinProcCache) > 0 && time.Since(darwinProcAt) < 2*time.Second {
		cp := make(map[uint32]procEntry, len(darwinProcCache))
		for k, v := range darwinProcCache {
			cp[k] = v
		}
		darwinProcMu.Unlock()
		return cp
	}
	darwinProcMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	outBytes, err := exec.CommandContext(ctx, "ps", "-axww", "-o", "pid=,ppid=,state=,comm=").Output()
	fresh := make(map[uint32]procEntry)
	if err == nil {
		for _, line := range strings.Split(string(outBytes), "\n") {
			pid, ppid, state, comm, ok := parseDarwinPSLine(line)
			if !ok {
				continue
			}
			if strings.HasPrefix(strings.ToUpper(state), "Z") {
				continue
			}
			fresh[pid] = procEntry{
				PID:  pid,
				PPID: ppid,
				Name: strings.ToLower(filepath.Base(comm)),
			}
		}
	}

	darwinProcMu.Lock()
	darwinProcCache = fresh
	darwinProcAt = time.Now()
	cp := make(map[uint32]procEntry, len(fresh))
	for k, v := range fresh {
		cp[k] = v
	}
	darwinProcMu.Unlock()
	return cp
}

func queryProcessCommandLineNative(pid uint32) string {
	if pid == 0 || pid > math.MaxInt32 {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-ww", "-p", strconv.FormatUint(uint64(pid), 10), "-o", "args=").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func queryProcessCommandArgsNative(pid uint32) ([]string, bool) {
	cl := queryProcessCommandLineNative(pid)
	if cl == "" {
		return nil, false
	}
	// macOS `ps -o args=` joins argv with spaces and drops quotes; never treat apostrophes in prompts
	// as opening shell quotes, and keep the executable path intact when comm contains spaces.
	if name := queryProcessNameNative(pid); name != "" {
		lowerCL := strings.ToLower(cl)
		needle := "/" + name
		if idx := strings.Index(lowerCL, needle); idx >= 0 {
			end := idx + len(needle)
			if end == len(cl) || cl[end] == ' ' || cl[end] == '\t' {
				rest := strings.Fields(strings.TrimSpace(cl[end:]))
				out := make([]string, 0, 1+len(rest))
				out = append(out, strings.TrimSpace(cl[:end]))
				out = append(out, rest...)
				return out, false
			}
		}
	}
	return strings.Fields(cl), false
}

func queryProcessNameNative(pid uint32) string {
	if pid == 0 || pid > math.MaxInt32 {
		return ""
	}
	if p, ok := snapshotProcesses()[pid]; ok && p.Name != "" {
		return p.Name
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-ww", "-p", strconv.FormatUint(uint64(pid), 10), "-o", "comm=").Output()
	if err != nil {
		return ""
	}
	comm := strings.TrimSpace(string(out))
	if comm == "" {
		return ""
	}
	return strings.ToLower(filepath.Base(comm))
}

func queryProcessCwd(pid uint32) string {
	if pid == 0 || pid > math.MaxInt32 {
		return ""
	}
	darwinCwdMu.Lock()
	if c, ok := darwinCwdCache[pid]; ok && time.Since(c.at) < 5*time.Second {
		darwinCwdMu.Unlock()
		return c.cwd
	}
	darwinCwdMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "lsof", "-n", "-P", "-a", "-d", "cwd", "-Fn", "-p", strconv.FormatUint(uint64(pid), 10)).Output()
	cwd := ""
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "n/") {
				cwd = strings.TrimSpace(line[1:])
				break
			}
		}
	}

	darwinCwdMu.Lock()
	if len(darwinCwdCache) > 256 {
		darwinCwdCache = make(map[uint32]struct {
			cwd string
			at  time.Time
		})
	}
	darwinCwdCache[pid] = struct {
		cwd string
		at  time.Time
	}{cwd: cwd, at: time.Now()}
	darwinCwdMu.Unlock()
	return cwd
}

func queryProcessStartTime(pid uint32) time.Time {
	if pid == 0 || pid > math.MaxInt32 {
		return time.Time{}
	}
	darwinStartMu.Lock()
	if c, ok := darwinStartCache[pid]; ok && time.Since(c.at) < 10*time.Second {
		darwinStartMu.Unlock()
		return c.started
	}
	darwinStartMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", "-o", "lstart=", "-p", strconv.FormatUint(uint64(pid), 10))
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	var started time.Time
	if err == nil {
		raw := strings.Join(strings.Fields(strings.TrimSpace(string(out))), " ")
		if t, perr := time.ParseInLocation("Mon Jan 2 15:04:05 2006", raw, time.Local); perr == nil {
			started = t
		}
	}

	darwinStartMu.Lock()
	if len(darwinStartCache) > 256 {
		darwinStartCache = make(map[uint32]struct {
			started time.Time
			at      time.Time
		})
	}
	darwinStartCache[pid] = struct {
		started time.Time
		at      time.Time
	}{started: started, at: time.Now()}
	darwinStartMu.Unlock()
	return started
}

func isProcessAlive(pid uint32) bool {
	if pid == 0 || pid > math.MaxInt32 {
		return false
	}
	err := syscall.Kill(int(pid), 0)
	if err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if out, perr := exec.CommandContext(ctx, "ps", "-o", "state=", "-p", strconv.FormatUint(uint64(pid), 10)).Output(); perr == nil {
		st := strings.ToUpper(strings.TrimSpace(string(out)))
		if st == "" || strings.HasPrefix(st, "Z") {
			return false
		}
	}
	return true
}

func terminateSessionProcess(pid uint32) error {
	if pid == 0 || pid > math.MaxInt32 {
		return fmt.Errorf("invalid pid %d", pid)
	}
	if err := syscall.Kill(int(pid), syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	for i := 0; i < 15; i++ {
		if !isProcessAlive(pid) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	err := syscall.Kill(int(pid), syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
