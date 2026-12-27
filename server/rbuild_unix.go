//go:build darwin || linux

package main

import (
	"context"
	"os"
	"os/exec"
)

func runExternalBuildCmd(ctx context.Context, exePath string, args ...string) ([]byte, error) {
	if fi, err := os.Stat(exePath); err == nil && fi.Mode()&0111 != 0 {
		return exec.CommandContext(ctx, exePath, args...).CombinedOutput()
	}
	fullArgs := append([]string{exePath}, args...)
	return exec.CommandContext(ctx, "/bin/sh", fullArgs...).CombinedOutput()
}

func runBuildStatusScript(ctx context.Context, scriptPath string) ([]byte, error) {
	return runExternalBuildCmd(ctx, scriptPath, "status")
}
