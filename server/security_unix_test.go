//go:build darwin || linux

package main

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

func TestSecurityUnixSymlinkAndCaseSensitivity(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("IFLYTERM_STATE_DIR", filepath.Join(tmp, "state"))
	t.Setenv("IFLYTERM_ALLOWED_FILE_ROOTS", "")
	t.Setenv("WT_MIRROR_ALLOWED_FILE_ROOTS", "")

	// 1. Symlink pointing into stateRootDir must be blocked.
	secretDir := stateRootDir()
	if err := os.MkdirAll(secretDir, 0700); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(secretDir, "notes.txt")
	if err := os.WriteFile(secretFile, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(tmp, "harmless.txt")
	if err := os.Symlink(secretFile, linkPath); err != nil {
		t.Fatal(err)
	}
	if !isBlockedDownloadFile(linkPath) {
		t.Fatalf("expected symlink %q -> %q to be blocked", linkPath, secretFile)
	}

	// 2. Allowlist works even when allowed root goes through a symlink (e.g. macOS /var -> /private/var).
	realDir := filepath.Join(tmp, "real-proj")
	if err := os.MkdirAll(realDir, 0755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(tmp, "link-proj")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	projFile := filepath.Join(realDir, "ok.txt")
	if err := os.WriteFile(projFile, []byte("ok"), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IFLYTERM_ALLOWED_FILE_ROOTS", linkDir)
	if isBlockedDownloadFile(projFile) {
		t.Fatalf("expected file inside symlinked allowlist root to be allowed")
	}
	// Symlink inside allowed root pointing OUTSIDE allowed root must be blocked.
	outsideFile := filepath.Join(tmp, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("outside"), 0644); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(realDir, "escape.txt")
	if err := os.Symlink(outsideFile, escapeLink); err != nil {
		t.Fatal(err)
	}
	if !isBlockedDownloadFile(escapeLink) {
		t.Fatalf("expected symlink escaping IFLYTERM_ALLOWED_FILE_ROOTS to be blocked")
	}

	// 3. Linux pathWithinDir must be case-sensitive.
	if runtime.GOOS == "linux" {
		if pathWithinDir("/tmp/Allowed/a.txt", "/tmp/allowed") {
			t.Fatalf("expected case-sensitive pathWithinDir on Linux")
		}
	}

	// 4. Named pipe (FIFO) is NOT a regular file.
	fifoPath := filepath.Join(tmp, "test.fifo")
	if err := syscall.Mkfifo(fifoPath, 0600); err == nil {
		fi, err := os.Stat(fifoPath)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().IsRegular() {
			t.Fatalf("FIFO must not report IsRegular()==true")
		}
	}
}
