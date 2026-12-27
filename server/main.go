package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(0)
	}
	maybeApplyStagedUpdateAndReexec(os.Args)
	switch os.Args[1] {
	case "run":
		os.Exit(runMirror(os.Args[2:]))
	case "list", "ls":
		printSessionList(listLiveSessions())
	case "attach", "a":
		os.Exit(runAttach(os.Args[2:]))
	case "web":
		os.Exit(runWebServer(os.Args[2:]))
	case "web-daemon":
		os.Exit(runWebDaemon(os.Args[2:]))
	case "pair":
		os.Exit(runPairInfo(os.Args[2:]))
	case "devices":
		os.Exit(runDevicesCLI(os.Args[2:]))
	case "relay":
		os.Exit(runRelayCLI(os.Args[2:]))
	case "hook":
		os.Exit(runHookCLI(os.Args[2:]))
	case "upgrade", "update":
		os.Exit(runUpgradeCLI(os.Args[2:]))
	case "version", "-v", "--version":
		os.Exit(runVersionCLI())
	case "mcp", "mcp-diag":
		os.Exit(runMCPServer(os.Args[2:]))
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "未知命令: %s\n", os.Args[1])
		printUsage()
		os.Exit(2)
	}
}

func printUsage() {
	shellHint := "pwsh.exe"
	if runtime.GOOS != "windows" {
		shellHint = "$SHELL"
	}
	fmt.Printf(`iFlyTerm (tailterm) - 跨平台零入侵终端镜像服务端（支持 Windows / macOS / Linux）

用法:
  tailterm run [--headless] [--title <名>] [--cwd <目录>] [--] [命令...]  启动镜像 Shell（默认 %s）
  tailterm list                                                           列出当前活跃终端会话
  tailterm attach [编号|PID|关键字] [-r] [-s]                             附着到指定会话实时交互（Ctrl+] 后按 d 断开）
  tailterm web [--port 7681] [--bind <ip>] [--no-auth]                    前台启动 Web 与移动端服务
  tailterm web-daemon start|stop|status [--no-auth]                       后台启停 Web 与移动端守护服务
  tailterm pair [--port 7681] [--json]                                    输出 Tailscale / 直连配对链接
  tailterm pair --relay [--relay-url wss://...] [--wait]                  生成零信任 E2EE 公网中转一次性配对链接
  tailterm devices list|revoke <id>                                       查看或吊销已配对手机设备
  tailterm relay status|config                                            查看或配置公网中转服务端
  tailterm hook install|uninstall [--port 7681]                           安装或移除 CLI 生命周期 Hook
  tailterm upgrade [--check] [--stage-only] [--force] [--no-restart]      检查并升级服务端到最新正式版本
  tailterm version | --version | -v                                       查看当前服务端版本与待切换更新
`, shellHint)
}

func runMirror(args []string) int {
	title := ""
	headless := false
	explicitCwd := ""
	var cmdArgs []string

	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			cmdArgs = args[i+1:]
			break
		}
		if args[i] == "--headless" {
			headless = true
			continue
		}
		if args[i] == "--title" && i+1 < len(args) {
			title = args[i+1]
			i++
			continue
		}
		if args[i] == "--cwd" && i+1 < len(args) {
			explicitCwd = args[i+1]
			i++
			continue
		}
		cmdArgs = args[i:]
		break
	}
	if len(cmdArgs) == 0 {
		cmdArgs = defaultShellCmd()
	}

	// Prevent accidental nested wt-mirror loops (except explicit --headless spawns).
	if !headless && os.Getenv("WT_MIRROR_ACTIVE") == "1" {
		c := exec.Command(cmdArgs[0], cmdArgs[1:]...)
		c.Stdin = os.Stdin
		c.Stdout = os.Stdout
		c.Stderr = os.Stderr
		if err := c.Run(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode()
			}
			return 1
		}
		return 0
	}

	cwd := explicitCwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	shellName := filepath.Base(cmdArgs[0])
	if title == "" {
		title = shellName
	}

	cols, rows := uint16(120), uint16(32)
	isConsole := false
	restoreConsole := func() {}
	if !headless {
		cols, rows, _ = getConsoleSize()
		restoreConsole, isConsole = enterRawConsole()
		defer restoreConsole()
		if isConsole {
			fmt.Fprintf(os.Stderr, "\x1b[90m[iFlyTerm %s]\x1b[0m\r\n", currentVersion())
		}
	}

	pty, err := startTerminalPTY(cmdArgs, cwd, cols, rows)
	if err != nil {
		restoreConsole()
		fmt.Fprintf(os.Stderr, "[iFlyTerm] 启动终端 PTY 失败: %v\n", err)
		return 1
	}
	defer func() { _ = pty.Close() }()

	broker, err := newSessionBroker(pty, title, shellName, cwd, cols, rows)
	if err != nil {
		restoreConsole()
		fmt.Fprintf(os.Stderr, "[iFlyTerm] 启动镜像服务失败: %v\n", err)
		return 1
	}
	defer broker.Close()

	done := make(chan struct{})
	sigCh := make(chan os.Signal, 2)
	notifyTerminateSignals(sigCh)
	defer signal.Stop(sigCh)
	go func() {
		select {
		case <-done:
			return
		case <-sigCh:
			broker.Close()
			_ = pty.Close()
		}
	}()
	var stdoutMu sync.Mutex
	if !headless {
		broker.SetLocalTitleHook(func(t string) {
			if t == "" {
				return
			}
			stdoutMu.Lock()
			_, _ = os.Stdout.WriteString("\x1b]0;" + t + "\x07")
			stdoutMu.Unlock()
		})
	}

	// 1. ConPTY stdout -> local stdout (1:1 raw, unless headless) + non-blocking remote mirror broadcast.
	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		buf := make([]byte, 32*1024)
		for {
			n, err := pty.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				if !headless {
					stdoutMu.Lock()
					_, _ = os.Stdout.Write(chunk)
					stdoutMu.Unlock()
				}
				broker.Broadcast(chunk)
			}
			if err != nil {
				return
			}
		}
	}()

	// 2. Local stdin -> ConPTY stdin (1:1 raw passthrough, zero key hijacking).
	if !headless {
		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := os.Stdin.Read(buf)
				if n > 0 {
					broker.OnLocalInput(buf[:n])
					if _, werr := pty.Write(buf[:n]); werr != nil {
						return
					}
				}
				if err != nil {
					if err != io.EOF {
						return
					}
					return
				}
			}
		}()
	}

	// 3. Local terminal viewport resize watcher (SIGWINCH on Unix, polling on Windows).
	if isConsole {
		go watchLocalResize(done, cols, rows, func(c, r uint16) {
			broker.OnLocalResize(c, r)
		})
	}

	exitCode := pty.WaitExit()
	close(done)
	_ = pty.Close()
	// Give output drainer a brief window to flush final bytes cleanly.
	select {
	case <-outDone:
	case <-time.After(300 * time.Millisecond):
	}
	return exitCode
}

func runWebDaemon(args []string) int {
	if len(args) == 0 {
		fmt.Println("用法: wt-mirror web-daemon start|stop|status [--port 7681]")
		return 1
	}
	webJSONPath := filepath.Join(stateRootDir(), "web.json")
	readWebInfo := func() (pid uint32, addrs []string, token string, noAuth bool, ver string, alive bool) {
		raw, err := os.ReadFile(webJSONPath)
		if err != nil {
			return 0, nil, "", false, "", false
		}
		var info struct {
			PID     uint32   `json:"pid"`
			Addrs   []string `json:"addrs"`
			Token   string   `json:"token"`
			NoAuth  bool     `json:"no_auth"`
			Version string   `json:"version"`
		}
		if json.Unmarshal(raw, &info) != nil {
			return 0, nil, "", false, "", false
		}
		if !isProcessAlive(info.PID) {
			_ = os.Remove(webJSONPath)
			return 0, nil, "", false, "", false
		}
		return info.PID, info.Addrs, info.Token, info.NoAuth, info.Version, true
	}

	printAddrs := func(addrs []string, token string, noAuth bool) {
		for _, a := range addrs {
			if noAuth || token == "" {
				fmt.Printf("  访问地址: http://%s/ (免 Token，仅限 Tailscale/本机)\n", a)
			} else {
				fmt.Printf("  访问地址: http://%s/?token=%s\n", a, token)
			}
		}
	}

	switch args[0] {
	case "status":
		pid, addrs, token, noAuth, ver, alive := readWebInfo()
		if !alive {
			fmt.Println("wt-mirror web 守护进程未运行。")
			return 1
		}
		if ver == "" {
			ver = currentVersion()
		}
		fmt.Printf("iFlyTerm (wt-mirror) %s web 守护进程运行中 (PID=%d)\n", ver, pid)
		printAddrs(addrs, token, noAuth)
		return 0

	case "stop":
		pid, _, _, _, _, alive := readWebInfo()
		if !alive {
			fmt.Println("wt-mirror web 守护进程未运行。")
			return 0
		}
		// Prefer graceful shutdown via local admin server so Relay receives WS Close cleanly.
		if _, err := callRelayAdmin("POST", "/admin/shutdown", nil, nil, 2*time.Second); err == nil {
			for i := 0; i < 20; i++ {
				if !isProcessAlive(pid) {
					_ = os.Remove(webJSONPath)
					_ = os.Remove(relayAdminInfoPath())
					fmt.Printf("已优雅停止 wt-mirror web 守护进程 (PID=%d)。\n", pid)
					return 0
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
		if err := terminateSessionProcess(pid); err != nil {
			fmt.Fprintf(os.Stderr, "无法结束进程 %d: %v\n", pid, err)
			return 1
		}
		_ = os.Remove(webJSONPath)
		_ = os.Remove(relayAdminInfoPath())
		fmt.Printf("已停止 web 守护进程 (PID=%d)。\n", pid)
		return 0

	case "start":
		if pid, addrs, token, noAuth, ver, alive := readWebInfo(); alive {
			if ver == "" {
				ver = currentVersion()
			}
			fmt.Printf("iFlyTerm (wt-mirror) %s web 守护进程已在运行 (PID=%d)\n", ver, pid)
			printAddrs(addrs, token, noAuth)
			return 0
		}
		exe, err := os.Executable()
		if err != nil {
			fmt.Fprintf(os.Stderr, "无法定位可执行文件: %v\n", err)
			return 1
		}
		subArgs := append([]string{"web"}, args[1:]...)
		cmd := exec.Command(exe, subArgs...)
		configureDetachedDaemonCmd(cmd)
		logFile, err := os.OpenFile(filepath.Join(stateRootDir(), "web.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err == nil {
			cmd.Stdout = logFile
			cmd.Stderr = logFile
		}
		if err := cmd.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "后台启动失败: %v\n", err)
			return 1
		}
		if logFile != nil {
			_ = logFile.Close()
		}
		// Wait briefly for web.json to appear.
		for i := 0; i < 30; i++ {
			time.Sleep(100 * time.Millisecond)
			if pid, addrs, token, noAuth, ver, alive := readWebInfo(); alive {
				if ver == "" {
					ver = currentVersion()
				}
				fmt.Printf("已后台启动 iFlyTerm (wt-mirror) %s web 守护进程 (PID=%d)\n", ver, pid)
				printAddrs(addrs, token, noAuth)
				return 0
			}
		}
		fmt.Printf("进程已启动 (PID=%d)，请稍后执行 wt-mirror web-daemon status 查看地址。\n", cmd.Process.Pid)
		return 0

	default:
		// Support optional numeric check etc.
		if _, err := strconv.Atoi(strings.TrimSpace(args[0])); err == nil {
			fmt.Println("用法: wt-mirror web-daemon start|stop|status [--port 7681]")
		} else {
			fmt.Fprintf(os.Stderr, "未知子命令: %s\n", args[0])
		}
		return 1
	}
}
