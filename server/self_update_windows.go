//go:build windows

package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

func tryAcquireOSFileLock(lockPath string) (func(), bool) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, false
	}
	var ol windows.Overlapped
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	if err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &ol); err != nil {
		_ = f.Close()
		return nil, false
	}
	return func() {
		var uol windows.Overlapped
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &uol)
		_ = f.Close()
	}, true
}

func configureSmokeTestCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW,
	}
}

func verifySecureUpdatesDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("更新目录异常（非普通目录）: %s", dir)
	}
	return nil
}

func reexecUpdatedBinary(targetExe string, args []string) (int, bool) {
	return reexecBinaryWithGuard(targetExe, args, updateReexecGuardEnv)
}

func reexecBinaryWithGuard(targetExe string, args []string, guardEnvKey string) (int, bool) {
	code, _, ok := reexecSupervisedChild(targetExe, args, guardEnvKey, nil)
	return code, ok
}

// reexecSupervisedChild spawns targetExe with stdio attached, notifies onStart(childPID)
// immediately after Start() succeeds so trial tracking covers even pre-main crashes,
// and waits for completion while ignoring Ctrl+C in the wrapper parent.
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

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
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
	if err := cmd.Wait(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), childPID, true
		}
		return 1, childPID, true
	}
	return 0, childPID, true
}

func execRawShellPassthroughPlatform(cmdArgs []string, cwd string) int {
	c := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	if cwd != "" {
		c.Dir = cwd
	}
	c.Stdin = os.Stdin
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr

	// Ignore Ctrl+C in the passthrough parent so interrupting a child command does not kill the tab.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)

	if err := c.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "[iFlyTerm] 降级启动原始终端失败: %v\n", err)
		return 1
	}
	return 0
}

func restartRunningManagedWebServiceDirect(oldPID uint32, targetExe string) (bool, string) {
	// Windows ScheduledTasks registered with MultipleInstances=IgnoreNew require the old process
	// to exit first before `schtasks /Run` will spawn the replacement.
	_ = oldPID
	_ = targetExe
	return false, ""
}

type schtaskXML struct {
	Actions struct {
		Exec []struct {
			Command   string `xml:"Command"`
			Arguments string `xml:"Arguments"`
		} `xml:"Exec"`
	} `xml:"Actions"`
}

func scheduledTaskMatchesExe(xmlBytes []byte, targetExe string) bool {
	// Strip UTF-16 BOM/encoding quirks if schtasks emits UTF-16 XML; otherwise parse UTF-8 XML.
	raw := xmlBytes
	if len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xFE {
		u16 := make([]uint16, 0, (len(raw)-2)/2)
		for i := 2; i+1 < len(raw); i += 2 {
			u16 = append(u16, uint16(raw[i])|uint16(raw[i+1])<<8)
		}
		raw = []byte(windows.UTF16ToString(u16))
	}
	// Go's encoding/xml rejects encoding="UTF-16" header once converted to UTF-8.
	s := strings.Replace(string(raw), `encoding="UTF-16"`, `encoding="UTF-8"`, 1)
	s = strings.Replace(s, `encoding="utf-16"`, `encoding="UTF-8"`, 1)

	var doc schtaskXML
	if err := xml.Unmarshal([]byte(s), &doc); err != nil {
		return false
	}
	cleanTarget := filepath.Clean(targetExe)
	for _, ex := range doc.Actions.Exec {
		cmdClean := strings.Trim(strings.TrimSpace(ex.Command), "\"'")
		if sameCleanDir(cmdClean, cleanTarget) {
			return true
		}
		// Some tasks invoke powershell.exe / pwsh.exe with targetExe inside Arguments.
		if strings.Contains(strings.ToLower(ex.Arguments), strings.ToLower(cleanTarget)) {
			return true
		}
	}
	return false
}

func startManagedWebServiceAfterStop(targetExe string) (bool, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	candidates := []string{"iFlyTerm-Web", "TailTerm-Web", "wt-mirror-web"}
	for _, taskName := range candidates {
		out, err := exec.CommandContext(ctx, "schtasks", "/Query", "/TN", taskName, "/XML").Output()
		if err != nil {
			continue
		}
		if !scheduledTaskMatchesExe(out, targetExe) {
			continue
		}
		// Brief delay for Task Scheduler to transition from Running -> Ready after process exit.
		for attempt := 0; attempt < 3; attempt++ {
			if exec.CommandContext(ctx, "schtasks", "/Run", "/TN", taskName).Run() == nil {
				return true, fmt.Sprintf("Windows 计划任务 (%s)", taskName)
			}
			time.Sleep(400 * time.Millisecond)
		}
	}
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

func spawnDetachedUpgrade(targetExe string) (uint32, error) {
	baseEnv := envWithSetVar(os.Environ(), updateReexecGuardEnv, "1")
	baseEnv = envWithSetVar(baseEnv, remoteUpgradeTriggerEnv, "1")

	logPath := filepath.Join(stateRootDir(), "upgrade.log")
	tryStart := func(flags uint32) (uint32, error) {
		cmd := exec.Command(targetExe, "upgrade")
		cmd.Env = baseEnv
		cmd.SysProcAttr = &syscall.SysProcAttr{
			HideWindow:    true,
			CreationFlags: flags,
		}
		logFile, lerr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if lerr == nil {
			cmd.Stdout = logFile
			cmd.Stderr = logFile
		}
		err := cmd.Start()
		if logFile != nil {
			_ = logFile.Close()
		}
		if err != nil {
			return 0, err
		}
		var pid uint32
		if cmd.Process != nil {
			pid = uint32(cmd.Process.Pid)
			_ = cmd.Process.Release()
		}
		return pid, nil
	}

	baseFlags := uint32(windows.CREATE_NO_WINDOW | windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP)
	if pid, err := tryStart(baseFlags | windows.CREATE_BREAKAWAY_FROM_JOB); err == nil {
		return pid, nil
	}
	return tryStart(baseFlags)
}
