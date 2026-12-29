//go:build !windows

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

func openURLInDefaultBrowser(rawURL string) error {
	if err := validateExternalWebURL(rawURL); err != nil {
		return err
	}
	if runtime.GOOS == "darwin" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := exec.CommandContext(ctx, "open", rawURL).Run(); err != nil {
			return fmt.Errorf("open failed: %w", err)
		}
		return nil
	}
	if strings.TrimSpace(os.Getenv("DISPLAY")) == "" && strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) == "" {
		return fmt.Errorf("当前为无头终端环境（未检测到 DISPLAY/WAYLAND_DISPLAY），请在本地浏览器手动打开")
	}
	opener, err := exec.LookPath("xdg-open")
	if err != nil {
		return fmt.Errorf("未找到 xdg-open，请在浏览器手动打开")
	}
	return startAndProbeUnixOpener(opener, rawURL, 300*time.Millisecond)
}

func startAndProbeUnixOpener(opener, rawURL string, probeWindow time.Duration) error {
	cmd := exec.Command(opener, rawURL)
	if err := cmd.Start(); err != nil {
		return err
	}
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()
	timer := time.NewTimer(probeWindow)
	defer timer.Stop()
	select {
	case err := <-waitCh:
		return err
	case <-timer.C:
		return nil
	}
}
