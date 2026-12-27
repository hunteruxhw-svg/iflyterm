//go:build darwin || linux

package main

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func stateRootDir() string {
	if envDir := strings.TrimSpace(os.Getenv("IFLYTERM_STATE_DIR")); envDir != "" {
		_ = os.MkdirAll(envDir, 0700)
		_ = os.Chmod(envDir, 0700)
		return envDir
	}
	if envDir := strings.TrimSpace(os.Getenv("WT_MIRROR_STATE_DIR")); envDir != "" {
		_ = os.MkdirAll(envDir, 0700)
		_ = os.Chmod(envDir, 0700)
		return envDir
	}
	home, _ := os.UserHomeDir()
	if strings.TrimSpace(home) == "" {
		if u, err := user.Current(); err == nil && strings.TrimSpace(u.HomeDir) != "" {
			home = u.HomeDir
		}
	}
	var base string
	if strings.TrimSpace(home) == "" {
		base = filepath.Join(os.TempDir(), fmt.Sprintf("iflyterm-%d", os.Geteuid()))
	} else if runtime.GOOS == "darwin" {
		base = filepath.Join(home, "Library", "Application Support", "iFlyTerm")
	} else {
		if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" && filepath.IsAbs(xdg) {
			base = filepath.Join(xdg, "iflyterm")
		} else {
			base = filepath.Join(home, ".local", "state", "iflyterm")
		}
	}
	_ = os.MkdirAll(base, 0700)
	_ = os.Chmod(base, 0700)
	return base
}

// openRegularFileReadOnly opens a file with O_NONBLOCK so concurrent replacement with a FIFO
// can never block an HTTP handler goroutine before fstat checks IsRegular().
func openRegularFileReadOnly(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

// withRelayStoreLock serializes disk reads/writes across goroutines and processes via flock(2) with EINTR retry.
func withRelayStoreLock(fn func() error) error {
	storeProcMu.Lock()
	defer storeProcMu.Unlock()

	lockPath := relayStoreLockPath()
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open store lock: %w", err)
	}
	defer f.Close()

	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return fmt.Errorf("lock store file: %w", err)
	}
	defer func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	}()

	return fn()
}

// atomicWriteFile writes data with 0600 mode, fsyncs, atomically renames over dst, and fsyncs the parent dir.
func atomicWriteFile(dst string, data []byte) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dir, ".tmp-relay-*")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(0600); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return fmt.Errorf("atomic replace %s: %w", dst, err)
	}
	cleanup = false
	if df, derr := os.Open(dir); derr == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}
