//go:build linux

package main

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func parseLinuxProcStat(raw []byte) (comm string, state byte, ppid uint32, ok bool) {
	s := strings.TrimSpace(string(raw))
	openIdx := strings.IndexByte(s, '(')
	closeIdx := strings.LastIndexByte(s, ')')
	if openIdx < 0 || closeIdx <= openIdx || closeIdx+2 >= len(s) {
		return "", 0, 0, false
	}
	comm = s[openIdx+1 : closeIdx]
	rest := strings.Fields(s[closeIdx+1:])
	if len(rest) < 2 || len(rest[0]) == 0 {
		return "", 0, 0, false
	}
	state = rest[0][0]
	pp, err := strconv.ParseUint(rest[1], 10, 32)
	if err != nil {
		return "", 0, 0, false
	}
	return comm, state, uint32(pp), true
}

func snapshotProcesses() map[uint32]procEntry {
	out := make(map[uint32]procEntry)
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return out
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid64, err := strconv.ParseUint(e.Name(), 10, 32)
		if err != nil || pid64 == 0 {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if err != nil {
			continue
		}
		comm, state, ppid, ok := parseLinuxProcStat(raw)
		if !ok || state == 'Z' || state == 'X' || state == 'x' {
			continue
		}
		out[uint32(pid64)] = procEntry{
			PID:  uint32(pid64),
			PPID: ppid,
			Name: strings.ToLower(comm),
		}
	}
	return out
}

func queryProcessCommandArgsNative(pid uint32) ([]string, bool) {
	if pid == 0 {
		return nil, true
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil || len(raw) == 0 {
		return nil, true
	}
	parts := bytes.Split(raw, []byte{0})
	var args []string
	for _, p := range parts {
		if len(p) > 0 {
			args = append(args, string(p))
		}
	}
	return args, true
}

func queryProcessCommandLineNative(pid uint32) string {
	args, _ := queryProcessCommandArgsNative(pid)
	return strings.Join(args, " ")
}

func queryProcessNameNative(pid uint32) string {
	if pid == 0 {
		return ""
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return ""
	}
	comm, _, _, ok := parseLinuxProcStat(raw)
	if !ok {
		return ""
	}
	return strings.ToLower(comm)
}

func queryProcessCwd(pid uint32) string {
	if pid == 0 {
		return ""
	}
	target, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.TrimSuffix(target, " (deleted)"))
}

func queryProcessStartTime(pid uint32) time.Time {
	if pid == 0 || pid > math.MaxInt32 {
		return time.Time{}
	}
	fi, err := os.Stat(fmt.Sprintf("/proc/%d", pid))
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

func isProcessAlive(pid uint32) bool {
	if pid == 0 || pid > math.MaxInt32 {
		return false
	}
	err := syscall.Kill(int(pid), 0)
	if err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	// Exclude zombie/dead processes for which kill(pid, 0) still returns 0.
	if raw, rerr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); rerr == nil {
		if _, state, _, ok := parseLinuxProcStat(raw); ok && (state == 'Z' || state == 'X' || state == 'x') {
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
