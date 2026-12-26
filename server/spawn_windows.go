//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

func spawnNewTab(cwd string) (*SessionInfo, error) {
	cwd = resolveSpawnCwd(cwd)

	existing := make(map[uint32]bool)
	for _, s := range listLiveSessions() {
		existing[s.Info.PID] = true
	}

	exe, err := os.Executable()
	if err != nil {
		exe = "wt-mirror.exe"
	}
	shellCmd := defaultShellCmd()

	waitForNew := func(timeout time.Duration) *SessionInfo {
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			time.Sleep(150 * time.Millisecond)
			for _, s := range listLiveSessions() {
				if !existing[s.Info.PID] {
					info := s.Info
					return &info
				}
			}
		}
		return nil
	}

	// Primary: open a real visible tab inside the local Windows Terminal window (-w 0).
	if wtExe, err := exec.LookPath("wt.exe"); err == nil {
		wtArgs := []string{"-w", "0", "new-tab", "-d", cwd, "--", exe, "run", "--"}
		wtArgs = append(wtArgs, shellCmd...)
		cmd := exec.Command(wtExe, wtArgs...)
		cmd.Env = cleanEnvWithoutMirror()
		if err := cmd.Start(); err == nil {
			go func() { _ = cmd.Wait() }()
			if info := waitForNew(3200 * time.Millisecond); info != nil {
				return info, nil
			}
		}
	}

	// Fallback: spawn a headless wt-mirror session so remote users can always open a new tab
	// even if Windows Terminal is not currently running on the desktop.
	hArgs := []string{"run", "--headless", "--cwd", cwd, "--"}
	hArgs = append(hArgs, shellCmd...)
	hCmd := exec.Command(exe, hArgs...)
	hCmd.Env = cleanEnvWithoutMirror()
	hCmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NO_WINDOW | windows.DETACHED_PROCESS,
	}
	if err := hCmd.Start(); err != nil {
		return nil, fmt.Errorf("启动新标签失败: %w", err)
	}
	go func() { _ = hCmd.Wait() }()
	if info := waitForNew(3500 * time.Millisecond); info != nil {
		return info, nil
	}
	return nil, fmt.Errorf("新标签启动超时，请稍后刷新重试")
}
