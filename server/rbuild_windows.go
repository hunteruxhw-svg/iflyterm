//go:build windows

package main

import (
	"context"
	"os/exec"

	"golang.org/x/sys/windows"
)

func runBuildStatusScript(ctx context.Context, scriptPath string) ([]byte, error) {
	psExe := "pwsh.exe"
	if _, err := exec.LookPath(psExe); err != nil {
		psExe = "powershell.exe"
	}
	cmd := exec.CommandContext(ctx, psExe, "-NoProfile", "-NonInteractive", "-File", scriptPath, "status")
	cmd.SysProcAttr = &windows.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd.CombinedOutput()
}
