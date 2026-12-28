//go:build !windows

package main

import (
	"os"
	"syscall"
)

// isSafePrivateAskpassDir verifies that binDir exists as a real directory (not a symlink),
// is owned by the current effective UID, and has no group/other permission bits (mode & 0077 == 0).
// Fail-closed: prevents pre-created /tmp directory or symlink hijacking on multi-user Unix hosts.
func isSafePrivateAskpassDir(binDir string) bool {
	info, err := os.Lstat(binDir)
	if err != nil {
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	if info.Mode().Perm()&0o077 != 0 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Geteuid()) {
		return false
	}
	return true
}
