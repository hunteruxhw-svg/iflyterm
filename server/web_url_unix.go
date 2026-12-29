//go:build !windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

func openURLInDefaultBrowser(rawURL string) error {
	if err := validateExternalWebURL(rawURL); err != nil {
		return err
	}
	if runtime.GOOS == "darwin" {
		return exec.Command("open", rawURL).Start()
	}
	if strings.TrimSpace(os.Getenv("DISPLAY")) == "" && strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) == "" {
		return fmt.Errorf("当前为无头终端环境（未检测到 DISPLAY/WAYLAND_DISPLAY），请在本地浏览器手动打开")
	}
	opener, err := exec.LookPath("xdg-open")
	if err != nil {
		return fmt.Errorf("未找到 xdg-open，请在浏览器手动打开")
	}
	return exec.Command(opener, rawURL).Start()
}
