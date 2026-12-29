//go:build windows

package main

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

var (
	modShell32         = syscall.NewLazyDLL("shell32.dll")
	procShellExecuteW  = modShell32.NewProc("ShellExecuteW")
	modOle32           = syscall.NewLazyDLL("ole32.dll")
	procCoInitializeEx = modOle32.NewProc("CoInitializeEx")
	procCoUninitialize = modOle32.NewProc("CoUninitialize")
)

const (
	swShowNormal            = 1
	coinitApartmentThreaded = 0x2
	coinitDisableOLE1DDE    = 0x4
	hresultOK               = 0x00000000
	hresultFalse            = 0x00000001
)

func openURLInDefaultBrowser(rawURL string) error {
	if err := validateExternalWebURL(rawURL); err != nil {
		return err
	}
	verbPtr, err := syscall.UTF16PtrFromString("open")
	if err != nil {
		return err
	}
	urlPtr, err := syscall.UTF16PtrFromString(rawURL)
	if err != nil {
		return err
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if procCoInitializeEx.Find() == nil {
		hr, _, _ := procCoInitializeEx.Call(0, uintptr(coinitApartmentThreaded|coinitDisableOLE1DDE))
		if uint32(hr) == hresultOK || uint32(hr) == hresultFalse {
			defer procCoUninitialize.Call()
		}
	}

	r1, _, callErr := procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(verbPtr)),
		uintptr(unsafe.Pointer(urlPtr)),
		0,
		0,
		uintptr(swShowNormal),
	)
	if r1 <= 32 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return fmt.Errorf("ShellExecuteW failed (code=%d): %w", r1, callErr)
		}
		return fmt.Errorf("ShellExecuteW failed (code=%d)", r1)
	}
	return nil
}
