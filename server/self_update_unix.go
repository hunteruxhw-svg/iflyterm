//go:build darwin || linux

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func tryAcquireOSFileLock(lockPath string) (func(), bool) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, false
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		_ = f.Close()
		return nil, false
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, true
}

func reexecUpdatedBinary(targetExe string, args []string) (int, bool) {
	env := envWithSetVar(os.Environ(), updateReexecGuardEnv, "1")
	argv := make([]string, len(args))
	copy(argv, args)
	if len(argv) == 0 {
		argv = []string{targetExe}
	}
	if err := syscall.Exec(targetExe, argv, env); err != nil {
		fmt.Fprintf(os.Stderr, "[update] 切换到新版本进程失败: %v\n", err)
		return 1, false
	}
	return 0, true
}

func parseLaunchctlPID(output string) uint32 {
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "pid =") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "pid ="))
			if pid64, err := strconv.ParseUint(val, 10, 32); err == nil {
				return uint32(pid64)
			}
		}
	}
	return 0
}

func restartRunningManagedWebServiceDirect(oldPID uint32, targetExe string) (bool, string) {
	if oldPID == 0 {
		return false, ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	if runtime.GOOS == "darwin" {
		target := fmt.Sprintf("gui/%d/io.qzz.ifly.term", os.Getuid())
		out, err := exec.CommandContext(ctx, "launchctl", "print", target).Output()
		if err != nil {
			return false, ""
		}
		if parseLaunchctlPID(string(out)) != oldPID {
			return false, ""
		}
		if exec.CommandContext(ctx, "launchctl", "kickstart", "-k", target).Run() == nil {
			return true, "macOS LaunchAgent (io.qzz.ifly.term)"
		}
		return false, ""
	}

	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("systemctl"); err != nil {
			return false, ""
		}
		out, err := exec.CommandContext(ctx, "systemctl", "--user", "show", "-p", "MainPID", "--value", "iflyterm.service").Output()
		if err != nil {
			return false, ""
		}
		pid64, perr := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 32)
		if perr != nil || uint32(pid64) != oldPID {
			return false, ""
		}
		if exec.CommandContext(ctx, "systemctl", "--user", "restart", "iflyterm.service").Run() == nil {
			return true, "systemd --user (iflyterm.service)"
		}
	}
	_ = targetExe
	return false, ""
}

func startManagedWebServiceAfterStop(targetExe string) (bool, string) {
	// Managed Unix services are restarted directly via restartRunningManagedWebServiceDirect.
	_ = targetExe
	return false, ""
}

func spawnDetachedWebStart(targetExe string, startArgs []string) error {
	webArgs := []string{"web"}
	if len(startArgs) > 1 {
		webArgs = append(webArgs, startArgs[1:]...)
	}
	cmd := exec.Command(targetExe, webArgs...)
	cmd.Env = envWithSetVar(os.Environ(), updateReexecGuardEnv, "1")
	configureDetachedDaemonCmd(cmd)
	logFile, err := os.OpenFile(filepath.Join(stateRootDir(), "web.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err == nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	err = cmd.Start()
	if logFile != nil {
		_ = logFile.Close()
	}
	return err
}
