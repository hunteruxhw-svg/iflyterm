//go:build !windows

package main

import (
	"os"
	"os/exec"
	"runtime"
	"strings"

	"golang.org/x/term"
)

// detectTerminalSizeFallback opens /dev/tty so terminal dimensions can still be
// detected when stdout is piped or redirected.
func detectTerminalSizeFallback() (int, int, bool) {
	f, err := os.Open("/dev/tty")
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	cols, rows, err := term.GetSize(int(f.Fd()))
	if err != nil || cols <= 0 || rows <= 0 {
		return 0, 0, false
	}
	return cols, rows, true
}

// hasDesktopBrowserEnv returns true when a local desktop browser can plausibly
// be opened and seen by the user.
func hasDesktopBrowserEnv() bool {
	if strings.TrimSpace(os.Getenv("SSH_CONNECTION")) != "" ||
		strings.TrimSpace(os.Getenv("SSH_TTY")) != "" ||
		strings.TrimSpace(os.Getenv("SSH_CLIENT")) != "" {
		return false
	}
	if runtime.GOOS == "darwin" {
		return true
	}
	if strings.TrimSpace(os.Getenv("DISPLAY")) == "" && strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) == "" {
		return false
	}
	_, err := exec.LookPath("xdg-open")
	return err == nil
}
