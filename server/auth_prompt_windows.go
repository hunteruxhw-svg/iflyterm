//go:build windows

package main

import "os"

// isSafePrivateAskpassDir verifies that binDir exists as a real directory (not a symlink/reparse point).
func isSafePrivateAskpassDir(binDir string) bool {
	info, err := os.Lstat(binDir)
	if err != nil {
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	return true
}
