//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

func stateRootDir() string {
	if envDir := strings.TrimSpace(os.Getenv("IFLYTERM_STATE_DIR")); envDir != "" {
		_ = os.MkdirAll(envDir, 0700)
		return envDir
	}
	if envDir := strings.TrimSpace(os.Getenv("WT_MIRROR_STATE_DIR")); envDir != "" {
		_ = os.MkdirAll(envDir, 0700)
		return envDir
	}
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".wt-mirror")
	} else {
		base = filepath.Join(base, "wt-mirror")
	}
	_ = os.MkdirAll(base, 0700)
	return base
}

func openRegularFileReadOnly(path string) (*os.File, error) {
	return os.Open(path)
}

// withRelayStoreLock serializes all disk reads/writes of relay-config.json and authorized_devices.json
// across both in-process goroutines and separate CLI/web processes using Windows LockFileEx.
func withRelayStoreLock(fn func() error) error {
	storeProcMu.Lock()
	defer storeProcMu.Unlock()

	lockPath := relayStoreLockPath()
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open store lock: %w", err)
	}
	defer f.Close()

	var ol windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &ol); err != nil {
		return fmt.Errorf("lock store file: %w", err)
	}
	defer func() {
		var uol windows.Overlapped
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &uol)
	}()

	return fn()
}

// atomicWriteFile writes to a temp file in the same directory, fsyncs, closes, and atomically
// replaces dst using MoveFileExW(MOVEFILE_REPLACE_EXISTING|MOVEFILE_WRITE_THROUGH) with transient-share retry.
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

	srcUTF16, err := windows.UTF16PtrFromString(tmpPath)
	if err != nil {
		return err
	}
	dstUTF16, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}

	flags := uint32(windows.MOVEFILE_REPLACE_EXISTING | windows.MOVEFILE_WRITE_THROUGH)
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		err = windows.MoveFileEx(srcUTF16, dstUTF16, flags)
		if err == nil {
			cleanup = false
			return nil
		}
		lastErr = err
		if err == windows.ERROR_SHARING_VIOLATION || err == windows.ERROR_ACCESS_DENIED {
			time.Sleep(time.Duration(10*(attempt+1)) * time.Millisecond)
			continue
		}
		break
	}
	return fmt.Errorf("atomic replace %s: %w", dst, lastErr)
}
