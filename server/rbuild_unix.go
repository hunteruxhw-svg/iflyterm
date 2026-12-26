//go:build darwin || linux

package main

import (
	"context"
	"os"
	"os/exec"
)

func runBuildStatusScript(ctx context.Context, scriptPath string) ([]byte, error) {
	if fi, err := os.Stat(scriptPath); err == nil && fi.Mode()&0111 != 0 {
		return exec.CommandContext(ctx, scriptPath, "status").CombinedOutput()
	}
	return exec.CommandContext(ctx, "/bin/sh", scriptPath, "status").CombinedOutput()
}
