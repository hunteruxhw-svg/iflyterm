//go:build windows

package main

import (
	"os"
	"strings"

	"golang.org/x/term"
)

// detectTerminalSizeFallback opens CONOUT$ directly so terminal dimensions can
// still be detected when stdout is piped (e.g. PowerShell `iflyterm pair | Out-Host`).
func detectTerminalSizeFallback() (int, int, bool) {
	f, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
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

// hasDesktopBrowserEnv returns true on a local Windows desktop session and false
// inside an inbound SSH session where launching a local browser would not be visible
// to the remote user.
func hasDesktopBrowserEnv() bool {
	if strings.TrimSpace(os.Getenv("SSH_CONNECTION")) != "" ||
		strings.TrimSpace(os.Getenv("SSH_TTY")) != "" ||
		strings.TrimSpace(os.Getenv("SSH_CLIENT")) != "" {
		return false
	}
	return true
}
