//go:build darwin || linux

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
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

func configureSmokeTestCmd(_ *exec.Cmd) {}

func verifySecureDirSingle(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("目录异常（非普通目录）: %s", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		if int(st.Uid) != os.Geteuid() {
			return fmt.Errorf("目录属主不匹配 (uid=%d, euid=%d): %s", st.Uid, os.Geteuid(), dir)
		}
	}
	if fi.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("目录权限过于宽松 (%#o): %s", fi.Mode().Perm(), dir)
	}
	return nil
}

func verifySecureUpdatesDir(dir string) error {
	if err := verifySecureDirSingle(dir); err != nil {
		return fmt.Errorf("更新%w", err)
	}
	parent := filepath.Dir(filepath.Clean(dir))
	if parent != "" && parent != "." && parent != "/" && parent != filepath.Clean(dir) {
		if err := verifySecureDirSingle(parent); err != nil {
			return fmt.Errorf("状态父%w", err)
		}
	}
	return nil
}

func reexecUpdatedBinary(targetExe string, args []string) (int, bool) {
	return reexecBinaryWithGuard(targetExe, args, updateReexecGuardEnv)
}

func reexecBinaryWithGuard(targetExe string, args []string, guardEnvKey string) (int, bool) {
	env := envWithSetVar(os.Environ(), guardEnvKey, "1")
	argv := make([]string, len(args))
	copy(argv, args)
	if len(argv) == 0 {
		argv = []string{targetExe}
	}
	if err := syscall.Exec(targetExe, argv, env); err != nil {
		fmt.Fprintf(os.Stderr, "[update] 切换进程失败: %v\n", err)
		return 1, false
	}
	return 0, true
}

// reexecSupervisedChild keeps the known-good parent process alive during an upgrade trial
// on Unix too, so if the newly swapped binary crashes on startup (missing lib, SIGSEGV, etc.),
// the parent immediately rolls back and seamlessly takes over the session.
func reexecSupervisedChild(targetExe string, args []string, guardEnvKey string, onStart func(pid uint32)) (exitCode int, childPID uint32, started bool) {
	var subArgs []string
	if len(args) > 1 {
		subArgs = args[1:]
	}
	cmd := exec.Command(targetExe, subArgs...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = envWithSetVar(os.Environ(), guardEnvKey, "1")

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "[update] 切换进程失败: %v\n", err)
		return 1, 0, false
	}
	if cmd.Process != nil {
		childPID = uint32(cmd.Process.Pid)
		if onStart != nil {
			onStart(childPID)
		}
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case sig := <-sigCh:
				// Ignore SIGINT (foreground TTY group delivers it directly to child); forward SIGTERM.
				if sig == syscall.SIGTERM && cmd.Process != nil {
					_ = cmd.Process.Signal(syscall.SIGTERM)
				}
			}
		}
	}()

	if err := cmd.Wait(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code := exitErr.ExitCode()
			if code < 0 {
				if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					return 128 + int(ws.Signal()), childPID, true
				}
				return 1, childPID, true
			}
			return code, childPID, true
		}
		return 1, childPID, true
	}
	return 0, childPID, true
}

func execRawShellPassthroughPlatform(cmdArgs []string, cwd string) int {
	if cwd != "" {
		_ = os.Chdir(cwd)
	}
	binPath, err := exec.LookPath(cmdArgs[0])
	if err == nil {
		// Replace current process image cleanly so no stale goroutines contend for stdin/TTY.
		_ = syscall.Exec(binPath, cmdArgs, os.Environ())
	}
	c := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	if cwd != "" {
		c.Dir = cwd
	}
	c.Stdin = os.Stdin
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)

	if err := c.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code := ee.ExitCode()
			if code < 0 {
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					return 128 + int(ws.Signal())
				}
				return 1
			}
			return code
		}
		fmt.Fprintf(os.Stderr, "[iFlyTerm] 降级启动原始终端失败: %v\n", err)
		return 1
	}
	return 0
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
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	if runtime.GOOS == "darwin" {
		target := fmt.Sprintf("gui/%d/io.qzz.ifly.term", os.Getuid())
		if exec.CommandContext(ctx, "launchctl", "print", target).Run() == nil {
			if exec.CommandContext(ctx, "launchctl", "kickstart", "-k", target).Run() == nil {
				return true, "macOS LaunchAgent (io.qzz.ifly.term)"
			}
		}
		return false, ""
	}
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("systemctl"); err == nil {
			if exec.CommandContext(ctx, "systemctl", "--user", "cat", "iflyterm.service").Run() == nil {
				if exec.CommandContext(ctx, "systemctl", "--user", "restart", "iflyterm.service").Run() == nil {
					return true, "systemd --user (iflyterm.service)"
				}
			}
		}
	}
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
