//go:build darwin || linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func spawnNewTab(cwd string) (*SessionInfo, error) {
	cwd = resolveSpawnCwd(cwd)

	exe, err := os.Executable()
	if err != nil {
		exe = "tailterm"
	}
	shellCmd := defaultHeadlessShellCmd()

	hArgs := []string{"run", "--headless", "--cwd", cwd, "--"}
	hArgs = append(hArgs, shellCmd...)
	hCmd := exec.Command(exe, hArgs...)
	hCmd.Env = cleanEnvWithoutMirror()
	hCmd.Stdin = nil
	hCmd.Stdout = nil
	hCmd.Stderr = nil
	hCmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err := hCmd.Start(); err != nil {
		return nil, fmt.Errorf("启动无头终端会话失败: %w", err)
	}
	targetPID := uint32(hCmd.Process.Pid)

	// Reap the spawned child process asynchronously so exited tabs never become zombies.
	exitedCh := make(chan error, 1)
	go func() {
		exitedCh <- hCmd.Wait()
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case werr := <-exitedCh:
			if werr != nil {
				return nil, fmt.Errorf("新会话进程提前退出: %w", werr)
			}
			return nil, fmt.Errorf("新会话进程提前退出")
		case <-time.After(120 * time.Millisecond):
		}
		for _, s := range listLiveSessions() {
			if s.Info.PID == targetPID {
				info := s.Info
				return &info, nil
			}
		}
	}
	return nil, fmt.Errorf("新会话启动超时，请稍后刷新重试")
}
