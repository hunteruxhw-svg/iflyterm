package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
	"wt-mirror/internal/relayproto"
)

// RelayConfig is persisted at <stateRootDir>/relay-config.json.
type RelayConfig struct {
	Enabled    bool   `json:"enabled"`
	RelayURL   string `json:"relay_url"`
	RelayToken string `json:"relay_token,omitempty"`
}

// AuthorizedDevice represents a paired mobile device keyed uniquely by DeviceFP.
type AuthorizedDevice struct {
	DeviceID    string    `json:"device_id"`
	DeviceFP    string    `json:"device_fp"`
	DeviceName  string    `json:"device_name"`
	DeviceModel string    `json:"device_model,omitempty"`
	AppVersion  string    `json:"app_version,omitempty"`
	PairedAt    time.Time `json:"paired_at"`
	LastSeen    time.Time `json:"last_seen,omitempty"`
	Revoked     bool      `json:"revoked"`
	RevokedAt   time.Time `json:"revoked_at,omitempty"`
}

type authorizedDevicesFile struct {
	Version int                 `json:"version"`
	Devices []*AuthorizedDevice `json:"devices"`
}

var storeProcMu sync.Mutex

func relayIdentityKeyPath() string {
	return filepath.Join(stateRootDir(), "relay-identity.key")
}

func relayIdentityCertPath() string {
	return filepath.Join(stateRootDir(), "relay-identity.crt")
}

func relayConfigPath() string {
	return filepath.Join(stateRootDir(), "relay-config.json")
}

func authorizedDevicesPath() string {
	return filepath.Join(stateRootDir(), "authorized_devices.json")
}

func relayStoreLockPath() string {
	return filepath.Join(stateRootDir(), "relay-store.lock")
}

func relayAdminInfoPath() string {
	return filepath.Join(stateRootDir(), "admin.json")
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

// atomicWriteFileWindows writes to a temp file in the same directory, fsyncs, closes, and atomically
// replaces dst using MoveFileExW(MOVEFILE_REPLACE_EXISTING|MOVEFILE_WRITE_THROUGH) with transient-share retry.
func atomicWriteFileWindows(dst string, data []byte) error {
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
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		return err
	}
	return lastErr
}

func loadOrCreatePCIdentity() (*relayproto.Identity, error) {
	var id *relayproto.Identity
	err := withRelayStoreLock(func() error {
		var lerr error
		id, lerr = relayproto.LoadOrCreateIdentity(relayIdentityKeyPath(), relayIdentityCertPath(), "tailterm-pc")
		return lerr
	})
	return id, err
}

func loadRelayConfig() (RelayConfig, error) {
	var cfg RelayConfig
	err := withRelayStoreLock(func() error {
		raw, rerr := os.ReadFile(relayConfigPath())
		if rerr != nil {
			if os.IsNotExist(rerr) {
				return nil
			}
			return rerr
		}
		return json.Unmarshal(raw, &cfg)
	})
	return cfg, err
}

func saveRelayConfig(cfg RelayConfig) error {
	cfg.RelayURL = strings.TrimSpace(cfg.RelayURL)
	cfg.RelayToken = strings.TrimSpace(cfg.RelayToken)
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return withRelayStoreLock(func() error {
		return atomicWriteFileWindows(relayConfigPath(), append(raw, '\n'))
	})
}

func loadAuthorizedDevicesMapLocked() (map[string]*AuthorizedDevice, error) {
	out := make(map[string]*AuthorizedDevice)
	raw, err := os.ReadFile(authorizedDevicesPath())
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, err
	}
	var f authorizedDevicesFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	for _, d := range f.Devices {
		if d == nil || !relayproto.IsLowerHex(d.DeviceFP, 64) {
			continue
		}
		cp := *d
		out[cp.DeviceFP] = &cp
	}
	return out, nil
}

func saveAuthorizedDevicesMapLocked(m map[string]*AuthorizedDevice) error {
	list := make([]*AuthorizedDevice, 0, len(m))
	for _, d := range m {
		cp := *d
		list = append(list, &cp)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].PairedAt.Before(list[j].PairedAt)
	})
	raw, err := json.MarshalIndent(authorizedDevicesFile{
		Version: 1,
		Devices: list,
	}, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFileWindows(authorizedDevicesPath(), append(raw, '\n'))
}

func loadAuthorizedDevices() ([]*AuthorizedDevice, error) {
	var list []*AuthorizedDevice
	err := withRelayStoreLock(func() error {
		m, lerr := loadAuthorizedDevicesMapLocked()
		if lerr != nil {
			return lerr
		}
		for _, d := range m {
			cp := *d
			list = append(list, &cp)
		}
		sort.Slice(list, func(i, j int) bool {
			return list[i].PairedAt.Before(list[j].PairedAt)
		})
		return nil
	})
	return list, err
}

// revokeDeviceOffline is only used by CLI when wt-mirror web daemon is NOT running.
func revokeDeviceOffline(idOrFP string) (*AuthorizedDevice, error) {
	q := strings.ToLower(strings.TrimSpace(idOrFP))
	if q == "" {
		return nil, errors.New("empty device id")
	}
	var target *AuthorizedDevice
	err := withRelayStoreLock(func() error {
		m, lerr := loadAuthorizedDevicesMapLocked()
		if lerr != nil {
			return lerr
		}
		for _, d := range m {
			if strings.EqualFold(d.DeviceID, q) || d.DeviceFP == q || (len(q) >= 8 && strings.HasPrefix(d.DeviceFP, q)) {
				d.Revoked = true
				d.RevokedAt = time.Now().UTC()
				cp := *d
				target = &cp
				break
			}
		}
		if target == nil {
			return fmt.Errorf("device not found: %s", idOrFP)
		}
		return saveAuthorizedDevicesMapLocked(m)
	})
	return target, err
}
