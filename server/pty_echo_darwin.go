//go:build darwin

package main

import "golang.org/x/sys/unix"

func queryUnixPTYEchoState(fd uintptr) string {
	ts, err := unix.IoctlGetTermios(int(fd), unix.TIOCGETA)
	if err != nil {
		return "unknown"
	}
	if ts.Lflag&unix.ECHO != 0 {
		return "enabled"
	}
	// Raw-mode TUIs (vim, less, claude, agy, codex) disable both ECHO and ICANON.
	// Only treat ECHO=0 as a strong password-prompt signal while canonical mode (ICANON) is active.
	if ts.Lflag&unix.ICANON == 0 {
		return "unknown"
	}
	return "disabled"
}
