//go:build windows

package main

import (
	"os/exec"
	"strconv"
	"syscall"

	"golang.org/x/sys/windows"
)

func configureTitleAgentCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW,
	}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pid := cmd.Process.Pid
		if pid > 0 {
			// Terminate the entire process tree (e.g. cmd.exe -> node.exe / claude.exe) on timeout.
			tk := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid))
			tk.SysProcAttr = &syscall.SysProcAttr{
				HideWindow:    true,
				CreationFlags: windows.CREATE_NO_WINDOW,
			}
			_ = tk.Run()
		}
		return cmd.Process.Kill()
	}
}
