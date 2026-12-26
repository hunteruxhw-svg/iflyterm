# iFlyTerm 跨平台服务端（macOS / Linux）与 Android 多主机切换设计方案

> **版本**：v2.0（已吸收首轮双路独立架构评审全部 14 项 P0、11 项 P1、8 项 P2 修订意见）  
> **目标里程碑**：`v0.4.0`（Phase 1A：macOS/Linux 跨平台服务端；Phase 1B：Android 多主机切换；Phase 2：`tmux` 原生后端）  
> **核心原则**：Android/Server 业务协议零破坏性变更、存量 Windows 与单主机用户 100% 无缝升级、跨平台差异通过 Go Build Tags 隔离、多主机凭据与运行态在拦截器/原生层/存储层三重强隔离防串台。

---

## 一、背景与总体目标

1. **服务端跨平台（Windows + macOS + Linux）**：
   - `server/`（`tailterm` 主程序）原生支持 `windows/amd64`、`darwin/arm64`、`darwin/amd64`、`linux/amd64`、`linux/arm64`（纯 Go 无 CGO）；
   - 支持 **桌面交互镜像**（`tailterm run`）与 **无头后台终端会话**（`tailterm run --headless` + `tailterm attach`），覆盖 MacBook、Linux 桌面、WSL2 及无 GUI 云主机；
   - 完整复用 4 大 AI CLI 解析与历史扫描（`agy`、`claude`、`codex`、`pi`）与零信任 E2EE 中转协议；
   - 提供 macOS (`launchd`) 与 Linux (`systemd --user`) 一键安装/卸载脚本与内建 `tailterm hook install|uninstall`，并接入 GitHub Actions 全平台原生测试与构建矩阵。
2. **Android 端多主机管理与无缝切换**：
   - 一台手机同时管理多台 Windows / macOS / Linux 主机，每台主机独立维护连接模式（`E2EE 中转` / `内置 Tailscale` / `直连`）、`relay_token`、默认启动命令与工作目录；
   - 通过 `ProxyAuth(hostId, epoch, port, token)`、OkHttp `HostTag` 强拦截器、WebView 异步清 Cookie/存储、`DownloadTaskStore`/`ChatSessionStore`/`SessionNotifier`/`DiagSyncAgent` 全链路 `hostId + activeHostEpoch` 校验，彻底消除跨主机串台与凭据泄漏。

---

## 二、服务端跨平台架构设计（`server/`）

### 2.1 全量 Windows 耦合清单与 Build Tags 拆分矩阵

逐文件审计 `server/` 后，将全部 Windows 强耦合统一拆离如下（确保 `GOOS=linux` 与 `GOOS=darwin` 零 `x/sys/windows` 编译残留）：

| 能力域 | 原耦合文件与行号 | 跨平台拆分目标文件 |
| --- | --- | --- |
| 1. PTY、Console Raw 模式与 Shell 默认值 | `pty_windows.go`、`broker.go:48,73,234`、`main.go:16,67,148`、`attach.go` | `pty_iface.go` + `pty_windows.go` / `pty_unix.go` + `console_windows.go` / `console_unix.go` |
| 2. 进程树、命令行、CWD、存活与强杀 | `agy_chat.go:429,530-600`、`multi_cli.go:18,45`、`web.go:23,477`、`protocol.go`、`pty_windows.go:335-472`、`agy_monitor.go:383` | `proc_common.go` + `proc_windows.go` / `proc_linux.go` / `proc_darwin.go` |
| 3. 跨进程文件锁、原子写与状态目录 | `relay_identity.go:14,71-140`、`relay_admin.go:76`、`protocol.go:82` | `fs_windows.go` / `fs_unix.go`（统一 `atomicWriteFile`、`withRelayStoreLock`、`stateRootDir`） |
| 4. 远程新建会话、后台守护与外部构建脚本 | `web.go:193-290`、`main.go:255-380`、`agy_monitor.go:19,438-443` | `spawn_windows.go` / `spawn_unix.go` + `daemon_windows.go` / `daemon_unix.go` + `rbuild_windows.go` / `rbuild_unix.go` |
| 5. 路径校验、下载边界、OSC 7 与跨 OS 基名 | `agy_chat.go:744,1412,1605-1767,1934`、`protocol.go:383`、`web.go:168`、`agy_monitor.go:258`、`mcp_diag.go:489` | `agy_chat.go` / `protocol.go` / `web.go` / `agy_monitor.go` / `mcp_diag.go`（按 `runtime.GOOS` 分支 + `baseNameAnyOS`） |
| 6. 安装、卸载与内建 Hook 管理 | `scripts/install.ps1`、`scripts/uninstall.ps1` | 新增 `hook_cli.go`（`tailterm hook install|uninstall`）+ `scripts/install.sh` / `scripts/uninstall.sh` |
| 7. 跨平台单测隔离 | `relay_e2e_test.go:283`、`mirror_test.go:81`、`agy_chat_test.go:52,81`、`security_test.go:33` | 统一 `IFLYTERM_STATE_DIR` 隔离 + 按 `runtime.GOOS` 拆分 OS 专属测试并新增 Unix 安全与 PTY 测试 |

> 同步清理：`agy_chat.go` 中已被 `multi_cli.go:mapAgentPIDsToWT` 取代的死代码 `getAgyCmdLines` 与 `mapAgyPIDsToWT` 一并移除，消除冗余的 `pwsh.exe` / `windows.SysProcAttr` 依赖。

### 2.2 PTY 抽象、无头会话与信号安全（`pty_iface.go` / `pty_unix.go` / `console_unix.go`）

1. **完整 `terminalPTY` 接口（`pty_iface.go`）**：
   ```go
   type terminalPTY interface {
       Read(p []byte) (int, error)
       Write(p []byte) (int, error)
       Resize(cols, rows uint16) error
       Size() (uint16, uint16)
       Close() error
       ChildPID() uint32
       WaitExit() int
   }
   ```
   - 统一入口函数 `startTerminalPTY(argv []string, cwd string, cols, rows uint16) (terminalPTY, error)`：Windows 侧在 `pty_windows.go` 内部使用 `windows.ComposeCommandLine(argv)` 组装命令行；Unix 侧直接 `exec.Command(argv[0], argv[1:]...)`（无二次 Shell 拼接）。
   - `broker.go` 将 `pty *conPTY` 替换为 `pty terminalPTY`，`b.childPID = p.ChildPID()`，`b.pty.Size()` 保持零改动；`broker.go:105` 与 `legacy_retry.go:157` 改为调用平台无关的 `hasProcessInTree(b.childPID, "agy")`（自动兼容 `agy` 与 `agy.exe`）。

2. **Unix PTY 关键生命周期与死锁防护（`pty_unix.go`，`//go:build darwin || linux`）**：
   - 使用纯 Go 依赖 `github.com/creack/pty` + `golang.org/x/term`（依赖现有 `golang.org/x/sys`，无 CGO）。
   - **严禁手工覆盖 `cmd.SysProcAttr`**：统一交由 `pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})` 设置 `Setsid`/`Setctty`/`Ctty`，确保 macOS 与 Linux 行为一致。
   - **环境变量去重与 UTF-8 兜底**：实现 `setEnvDedup(base []string, overrides map[string]string) []string`，先移除同名旧 Key 再追加新值（避免 POSIX `getenv` 命中旧 `TERM=dumb`），设置 `WT_MIRROR_ACTIVE=1`、`TERM=xterm-256color`、`COLORTERM=truecolor`；若 `LANG`/`LC_ALL` 为空或为 `C`/`POSIX`，自动注入 `LANG=en_US.UTF-8`（Linux 兜底 `C.UTF-8`）。
   - **`defaultShellCmd()` on Unix**：优先 `$SHELL`（校验绝对路径且可执行），回退 `/bin/zsh` → `/bin/bash` → `/bin/sh`；对 `zsh`/`bash` 在无头启动时默认追加 `-l`（Login Shell）以加载 `~/.zprofile`/`~/.bash_profile` 中的 `PATH`（含 `/opt/homebrew/bin`、`~/.local/bin`、`nvm` 等）。
   - **Linux `EIO` 映射**：`Read()` 捕获 `errors.Is(err, syscall.EIO)` 统一返回 `io.EOF`，与 Windows ConPTY 行为一致。
   - **单次 `cmd.Wait()` + 安全关闭防 macOS `ptmx.Read` 死锁**：
     - 启动后由唯一后台 goroutine 执行 `cmd.Wait()`，将退出码写入 `exitCode` 并关闭 `waitDone` 通道；`WaitExit()` 直接阻塞等待 `<-waitDone`。
     - `Close()` 通过 `sync.Once` 执行：先向子进程组 `-pgid` 发送 `SIGTERM`，等待 `<-waitDone` 最多 1.5s，超时发 `SIGKILL` 给 `-pgid` 确保所有孙进程释放 slave FD，再关闭 master `ptmx`（唤醒任何阻塞在 `Read()` 的线程且杜绝孤儿进程）。
   - **`runMirror`（`main.go`）信号处理**：监听 `SIGTERM`、`SIGHUP`（前台模式另含 `SIGWINCH`），收到退出信号时显式关闭 `broker` 与 `pty`、恢复本地终端 Raw 模式后退出。
   - **`attach.go` 非阻塞退出与数据竞争修复**：
     - 将 `os.Stdin.Read` 移入独立 goroutine，主循环 `select` 监听 `<-done`、退出信号与 stdin 数据，远端会话关闭时毫秒级退出并由 `sync.Once` 无条件恢复终端；
     - `syncSize` 改用 `atomic.Bool` 消除 `-race` 竞态；
     - 接管无头会话时默认提示或支持 `-s` 同步窗口尺寸。

### 2.3 进程树、CLI 探测、CWD 追踪与存活判别

1. **统一接口（`proc_common.go` + `proc_{windows,linux,darwin}.go`）**：
   - `snapshotProcesses() map[uint32]procEntry`（过滤僵尸 `Z`/`X` 态）
   - `queryProcessCommandLine(pid uint32) string`
   - `queryProcessCwd(pid uint32) string`
   - `isProcessAlive(pid uint32) bool`
   - `terminateSessionProcess(pid uint32) error`
   - `findForegroundProcess(rootPID uint32) string`、`hasProcessInTree(rootPID uint32, targetBaseName string) bool`（置于 `proc_common.go`，基于 `snapshotProcesses()` 且剥离 `.exe` 大小写无关比较）
   - `detectLocalBuildProcs() []LocalBuildProc`（剥离 `.exe`，兼顾 `go`/`cargo`/`rustc`/`clang`/`gcc`/`xcodebuild`/`make`/`ninja`/`gradle`/`java`/`msbuild`/`cl`）

2. **Linux（`proc_linux.go`）**：
   - `snapshotProcesses()` 读 `/proc/<pid>/stat`，从最右侧 `)` 切分 `comm` 与后续字段（字段 1 为 `state`，字段 2 为 `ppid`），**自动跳过 `Z` / `X` 僵尸进程**；
   - `isProcessAlive(pid)`：先校验 `pid > 0 && pid <= math.MaxInt32`，再调用 `syscall.Kill(int(pid), 0)`；若返回 `nil` 或 `EPERM`，再核查 `/proc/<pid>/stat` 排除 `Z`/`X` 状态；
   - `queryProcessCommandLine(pid)`：读 `/proc/<pid>/cmdline` 将 `\x00` 替换为空格；
   - `queryProcessCwd(pid)`：`os.Readlink("/proc/<pid>/cwd")`；
   - `terminateSessionProcess(pid)`：校验 `pid > 0 && pid <= math.MaxInt32`，先发 `SIGTERM`，等待存活检测最多 1.5s，仍存活再发 `SIGKILL`。

3. **macOS（`proc_darwin.go`）**：
   - `snapshotProcesses()`：单次执行 `ps -axww -o pid=,ppid=,state=,comm=`（2s 缓存），严格按顺序解析前 3 个空白字段（`pid`, `ppid`, `state`，过滤以 `Z` 开头僵尸），**整行剩余部分**作为完整 `comm`（彻底解决路径含空格如 `Visual Studio Code.app` 的解析错位），取 `filepath.Base`；
   - `queryProcessCommandLine(pid)`：按需或批量执行 `ps -ww -p <pids> -o pid=,args=`（`-ww` 防 80 列截断，`args=` 置末列无词法歧义，受 2s/30s 缓存保护）；
   - `isProcessAlive(pid)`：校验 `pid > 0 && pid <= math.MaxInt32`，`syscall.Kill(int(pid), 0)` 存活后再查 `ps -o state= -p <pid>` 排除 `Z` 态；
   - `queryProcessCwd(pid)`：仅对活跃会话根进程执行 `lsof -a -d cwd -Fn -p <pid>`（5s 缓存，提取 `n/` 行）。

4. **多 CLI 识别与 CWD / 标题增强**：
   - `multi_cli.go:mapAgentPIDsToWT` 改为**从每个活跃 `wtSet` PID 向下遍历其后代树**（仅十几个后代进程），对后代直接查命令行 + `classifyAgentFromCmd`，彻底规避 Linux `/proc/<pid>/stat` `comm` 15 字节截断或 `prctl(PR_SET_NAME)` 改名问题；
   - `classifyAgentFromCmd` 统一将路径中的 `\` 归一化为 `/` 后匹配，同时识别无 `.exe` 基名（`agy`/`claude`/`codex`/`pi`/`node`/`bun`/`deno`）及 `/codex/`、`/.pi/agent`、`/pi.js`、`bin/claude` 等 POSIX 路径；
   - `protocol.go:oscStateTracker` 新增 **`OSC 7;file://<host>/<path>`** 解析（含 `url.PathUnescape`）；`broker.go:SnapshotInfo()` 在 `dynCwd == ""` 时回退调用 `queryProcessCwd(b.childPID)`；
   - `agy_chat.go:1412` 默认壳标题回退扩展支持 `zsh`、`-zsh`、`bash`、`-bash`、`sh`、`fish`；`agy_chat.go:744` 与 `multi_cli.go:576` 使用 `baseNameAnyOS(p)`（同时按 `/` 与 `\` 取末段）；
   - `agy_monitor.go:258-260` 修复 `file:///` 正则在 Unix 下误吞前导 `/` 的问题（Windows 剥离 `/C:`，Unix 保留 `/home/...`）。

### 2.4 文件锁、原子写、状态目录与下载安全边界

1. **状态目录与锁（`fs_windows.go` / `fs_unix.go`）**：
   - `stateRootDir()` 全平台优先支持 `IFLYTERM_STATE_DIR`（其次 `WT_MIRROR_STATE_DIR`），单测通过 `t.Setenv("IFLYTERM_STATE_DIR", tmpDir)` 彻底隔离，绝不污染宿主机真实状态目录！
   - 默认路径：Windows `%LOCALAPPDATA%\wt-mirror`；macOS `~/Library/Application Support/iFlyTerm`；Linux `$XDG_STATE_HOME/iflyterm`（默认 `~/.local/state/iflyterm`），统一 `0700`。
   - `withRelayStoreLock` on Unix：使用 `golang.org/x/sys/unix.Flock(int(f.Fd()), unix.LOCK_EX)`，**必须包裹 `syscall.EINTR` 重试循环**。
   - 统一 `atomicWriteFile(dst, data)`（替换 `relay_identity.go` 与 `relay_admin.go` 中的 `atomicWriteFileWindows`）：Unix 采用同目录 `os.CreateTemp` → `Chmod(0600)` → `Write` → `Sync` → `Close` → `os.Rename` → 父目录 `Sync`。

2. **跨平台文件下载安全边界（`agy_chat.go`）**：
   - `normalizeDownloadPath`：
     - 解析 `file://` URI 时不再对 `u.Path` 重复调用 `url.PathUnescape`（避免双重解码）；
     - 盘符剥离（`/D:` → `D:`）与 NTFS ADS 冒号禁用**仅在 `runtime.GOOS == "windows"` 启用**（Unix 允许合法的含 `:` 时间戳日志名）；
     - 要求 `filepath.IsAbs(cleaned)`，禁止空字节与 UNC `\\`。
   - `isBlockedDownloadFile`：
     - **对 `blockedDirs` 和 `allowedRoots` 每一项均同时加入原路径与 `filepath.EvalSymlinks` 结果**（彻底解决 macOS `/etc -> /private/etc` 绕过与 `/var/folders -> /private/var/folders` 白名单误杀）；
     - `pathWithinDir` 在 Linux 下严格区分大小写，在 Windows/macOS 下大小写无关；
     - Unix `blockedDirs` 完整覆盖：`stateRootDir()`、`~/.wt-mirror`、`~/.iflyterm`、`~/.local/state/iflyterm`、`~/Library/Application Support/iFlyTerm`、`~/Library/Keychains`、`~/Library/Cookies`、`~/.ssh`、`~/.aws`、`~/.kube`、`~/.gnupg`、`~/.docker`、`~/.azure`、`~/.config/gcloud`、`~/.config/gh`、`/etc/shadow`、`/etc/gshadow`、`/etc/master.passwd`、`/private/etc/master.passwd`、`/etc/sudoers`、`/etc/sudoers.d`、`/private/var/db/dslocal`、`/run/secrets`、`/var/run/secrets`、`/proc`、`/sys`、`/dev`；
   - **`/api/agy/file` 防 FIFO/设备文件挂死 DoS 与 TOCTOU**：
     - `os.Stat` 后必须校验 `if !fi.Mode().IsRegular()` 拒绝；打开文件 `f` 后再次 `f.Stat()` 复核 `IsRegular()`，杜绝打开命名管道导致协程永久阻塞。
   - **`sanitizeTabCwd`（`web.go`）**：保持禁止控制字符与 `;`，补充校验 `filepath.IsAbs(cleaned)`；优先读取 `IFLYTERM_DEFAULT_CWD`，回退 `WT_MIRROR_DEFAULT_CWD`。

### 2.5 远程新建会话、后台守护、Hook 与安装脚本

1. **`spawn_unix.go`（无头会话 + 僵尸回收）**：
   - `cmd := exec.Command(exe, "run", "--headless", "--cwd", cwd, "--", defaultShell...)`，设置 `SysProcAttr{Setsid: true}`，`Stdin/Stdout/Stderr = nil`（`/dev/null`）；
   - `cmd.Start()` 成功后**立即启动 `go func() { err := cmd.Wait(); exitedCh <- err }()` 回收僵尸进程**，并按精确子进程 PID `uint32(cmd.Process.Pid)` 轮询 `sessions/<pid>.json` 落地（若 `exitedCh` 先返回则立即报错早退，不盲等 5s）。
2. **`daemon_unix.go`（统一 `web.json` 与 `web.log`）**：
   - 与 Windows 对齐：以 `web.json` 作为主状态文件、`admin.json` 作为优雅关停与中转查询辅助、日志统一写 `<stateRootDir>/web.log`。
3. **内建 `tailterm hook install|uninstall`（`hook_cli.go`）**：
   - 用纯 Go 原子读写 `~/.gemini/antigravity-cli/hooks.json`（零 `jq` 外部依赖）；
   - 生成的 `~/.local/bin/iflyterm-hook.sh` 严格采用：
     - 双引号包裹所有含空格路径（适配 macOS `~/Library/Application Support/iFlyTerm`）；
     - 同步短超时调用 `curl -sS --max-time 0.5 --connect-timeout 0.3 --noproxy '*'`（防止 `HTTP_PROXY` 劫持 `127.0.0.1`）；
     - **严禁后台 `&` 运行**，上报 `agy_pid: $PPID`（保证 `findAncestorWTAndAgentPID` 可追溯完整祖先链）。
4. **`scripts/install.sh` & `scripts/uninstall.sh`**：
   - **macOS `launchd`**：重复安装先 `launchctl bootout gui/$(id -u)/io.qzz.ifly.term 2>/dev/null || true` 再 `bootstrap`；plist 配置 `<key>ProcessType</key><string>Interactive</string>`、标准 `PATH`（含 `/opt/homebrew/bin`）与 `LANG=en_US.UTF-8`；README 注明 Gatekeeper `xattr -d com.apple.quarantine` 提示。
   - **Linux `systemd --user`**：通过 `systemctl --user status >/dev/null 2>&1` 实测可用性；Unit 强制配置 **`KillMode=process`**（重启/升级服务绝不误杀已运行的无头终端会话！）、`Environment=LANG=C.UTF-8`、执行 `daemon-reload` + `enable --now` + 尝试 `loginctl enable-linger "$USER"`（无 systemd 环境自动降级指引 `tailterm web-daemon start`）。
5. **节点元信息与工具链细节**：
   - `/api/agy/conversations` 新增只读可选字段 `host_os`（`runtime.GOOS`）与 `host_name`（经 `relayproto.SanitizeMetadata(host, 64)` 消毒）；
   - `mcp_diag.go:findADBPath` 补充 `$ANDROID_HOME/platform-tools/adb`、macOS `~/Library/Android/sdk/platform-tools/adb`、Linux `~/Android/Sdk/platform-tools/adb`；
   - `main.go` / `pair.go` / `relay_cli.go` 提示文案按 `runtime.GOOS` 适配（非 Windows 不再提示 `winget` / `pwsh.exe`）。

### 2.6 GitHub Actions 全平台矩阵（`.github/workflows/release.yml`）

- 拆分为 3 个独立 Server Job（各自使用独立 artifact 名，彻底避免 `actions/upload-artifact@v4` 同名冲突与 `merge-multiple` 产物覆盖）：
  - `server-windows` (`windows-latest`)：`go test -count=1 ./...` → 上传 `iflyterm-server-windows`（`iFlyTerm-server-<ver>-windows-amd64.zip` + `tailterm-relay-windows-amd64.exe`，**移除原 Linux relay 交叉编译避免重复**）
  - `server-linux` (`ubuntu-latest`)：`go test -race -count=1 ./...` → 上传 `iflyterm-server-linux`（`iFlyTerm-server-<ver>-linux-{amd64,arm64}.tar.gz` + `tailterm-relay-linux-{amd64,arm64}`）
  - `server-macos` (`macos-latest`)：`go test -race -count=1 ./...` + `COPYFILE_DISABLE=1 tar` → 上传 `iflyterm-server-macos`（`iFlyTerm-server-<ver>-darwin-{arm64,amd64}.tar.gz` + `tailterm-relay-darwin-{arm64,amd64}`）
- `release` Job `needs: [server-windows, server-linux, server-macos, android-build]` 汇总全部产物生成统一 `SHA256SUMS.txt` 并发布 Release。

---

## 三、Android 多主机管理与切换架构设计（`android/`）

### 3.1 存储模型、路径规范与安全边界（`HostStore.kt`）

```kotlin
data class HostProfile(
    val id: String,              // UUID，严格校验 ^[A-Za-z0-9_-]{8,64}$
    val name: String,            // 展示名（最多 64 字符控制字符消毒）
    val osHint: String = "",     // "windows" | "darwin" | "linux" | ""
    val mode: ConnectionMode,    // RELAY | TSNET | DIRECT
    // RELAY
    val relayUrl: String = "",
    val relayNodeId: String = "",
    val relayPcFp: String = "",
    val relayDeviceId: String = "",
    // TSNET
    val tsTargetAddr: String = "",
    val tsTargetHost: String = "",
    val tsHostname: String = "iflyterm-android",
    // DIRECT
    val directUrl: String = "",
    // 每主机独立默认启动参数（不含一次性 tsAuthKey）
    val launchCmd: String = "agy",
    val launchArgs: String = "",
    val launchCwd: String = "",
    val lastUsedAt: Long = 0L
)
```

**凭据与状态隔离矩阵（已修正全部路径与生命周期不变量）**：

| 数据项 | 隔离粒度 | 真实存储位置 | 安全与并发不变量 |
| --- | --- | --- | --- |
| `HostProfile` 列表 + `activeHostId` | 每主机一条 | `SharedPreferences("agy_chat_prefs")`（`KEY_HOSTS_V1`） | 仅存非敏感元数据；反序列化单条容错不整表崩坏；**`tsAuthKey` 永不落盘**（仅一次性登录参数传递） |
| `relay_token` | **按 `hostId` 强隔离** | `noBackupFilesDir/hosts/<hostId>/secret.json` (`0600` 原子写) | 删除主机时正则 + `canonicalPath` 断言后彻底擦除目录 |
| 手机 E2EE Ed25519 密钥对 | 设备全局共享 | **`noBackupFilesDir/relay-state/device-identity.{key,crt}`** (`0600`) | **严格保持既有文件名**，与 `tsnet-bridge/relay_proto.go:124` 完全一致，存量升级零失效 |
| 内置 Tailscale 节点状态 | 设备全局共享 | `noBackupFilesDir/tsnet-state/` (`0700`) | 一次 Tailscale 登录访问所有 Tailnet 主机 |
| 会话缓存与草稿（`ChatSessionStore`） | **按 `hostId` 强隔离** | 内存 `sessions["$hostId::$convKey"]` + `cachedConversations[hostId]` + `draftPrefs["$hostId::$convKey"]` | 所有 map 访问统一加锁；杜绝不同主机同 PID 串台 |
| 后台下载任务（`DownloadTaskStore`） | **按 `hostId` 绑定** | `DownloadTask.hostId` + `hostName` | 切主机立即暂停其他主机在途/排队下载；OkHttp 拦截器强制拦截错主机请求 |

### 3.2 严格幂等的单主机 → 多主机迁移流程

在 `AgyChatApp.onCreate()` 的 `migrateLegacyDefaults()` 之后同步执行一次：
1. 若 `prefs.contains(KEY_HOSTS_V1)` -> 直接加载，跳过迁移。
2. 若无任何旧连接配置（`relay_url` / `target_addr` / `direct_url` 全空）：
   - 同步 `prefs.edit().putString(KEY_HOSTS_V1, "[]").commit()` 标记已迁移。
3. 若存在旧配置：
   - 完整拷贝三组连接字段（`relay_*`、`target_*`、`direct_url`、`hostname`、`launch_*`、`relay_device_id`）构造首条 `HostProfile(id = legacyId, ...)`；
   - 若 `relay-state/relay-secret.json` 存在：先以 `0600` 原子写入 `hosts/<legacyId>/secret.json`（**失败则中止本次迁移，留待下次重启重试**）；
   - 使用 **`prefs.edit()...putString(KEY_HOSTS_V1, ...)...putString(KEY_ACTIVE_HOST_ID, legacyId)...putString(KEY_MIGRATED_LEGACY_HOST_ID, legacyId).commit()`** 同步落盘；
   - **仅在 `commit() == true` 后**删除旧 `relay-state/relay-secret.json`；
   - `DownloadTaskStore` 迁移：将所有 `hostId.isBlank()` 且未完成的旧任务回填为 `legacyId`；
   - `ChatSessionStore.getDraftFor(hostId, convId, pid)`：仅当 `hostId == migratedLegacyHostId` 时兜底读取旧键，读到后立即回写新键并 `remove` 旧键；`saveDraft(..., "")` 清空时同步 `remove` 对应旧键，彻底杜绝已删草稿复活。

### 3.3 零串台热切换状态机与全链路强拦截（核心修复）

引入全局单调递增 **`activeHostEpoch = AtomicLong(1L)`** 与强绑定快照 **`ProxyAuth(val hostId: String = "", val epoch: Long = 0L, val port: Int = 0, val token: String = "")`**：

1. **封堵切换窗口期 Fallback 穿透（解决 P0-1）**：
   - `AgyChatApp.resolveBaseUrl()` 与 `localProxyAuthInterceptor` **彻底删除**对 `TsnetBridge.getStatus().proxyPort` 和 `TsnetBridge.getLocalProxyToken()` 的无校验 fallback；
   - 仅当 `snap.port > 0 && snap.token.isNotEmpty() && snap.epoch == activeHostEpoch.get() && snap.hostId == activeHostId` 时才允许通过回环代理，否则抛 `HostSwitchingException`；
   - 删除 `getLocalProxyToken()` 的写回副作用，统一只读原子 `proxyAuth`；
   - 新增 `getActiveTunnelStatus()`：若当前 `usesLocalTunnel()` 且 `proxyAuth.epoch != activeHostEpoch.get()`（同时 Go 侧 `statusSnapshot` 增加 `epoch` 字段），一律返回 `TsnetStatus(state = "starting")`，杜绝把旧主机 `running` 状态误展示成新主机在线。

2. **协议层统一 `HostTag` 拦截器（解决 P1-1）**：
   - 为 `AgyApiClient` 与 `DownloadTaskStore` 的每次请求附加 OkHttp `Request.Builder.tag(HostTag::class.java, HostTag(expectedHostId, expectedEpoch))`；
   - `localProxyAuthInterceptor` 在 `chain.proceed` 前强制核验 `tag.hostId == activeHostId && tag.epoch == activeHostEpoch.get()`，任何延迟/在途的旧主机写操作（`sendPrompt`/`sendControl`/`closeTab`/`createNewSession`/`resumeConversation`/下载重试）在发包前即被原子拦截。

3. **Native `tsnet-bridge/bridge.go` 安全热切换（解决 P0-5）**：
   - **从 `tsnet_stop()` 移除 `cancelActivePair()`**，新增独立 JNI `nativeCancelPair()`（仅在用户取消配对或 `resetRelayIdentity` 时调用），确保切主机绝不误杀后台并发配对；
   - 切换目标为 `RELAY` 或 `TSNET` 时，**不先调 `nativeStop()`**，而是直接调用 `nativeStartRelay(..., epoch)` / `nativeStart(..., epoch)`（内部已先 `net.Listen("tcp", "127.0.0.1:0")` 占新端口、新 Token，再关旧引擎，天然避免同端口复用）；仅切换到 `DIRECT` 或无主机时调用 `nativeStop()`；
   - `ErrorHandler` 中的 `pokeNetworkInternal` 绑定 `gen == bridgeGen` 校验，旧代错误不再干扰新隧道；
   - `TSNET A -> TSNET B`：若 `tsnet.Server` 正在运行且 `tsHostname` 未变，在 Go 侧保留 `tsnet.Server` 仅热更目标地址、分配新回环端口与新 `localTok`（切换耗时从 ~5s 降至 <50ms，且无 `tsnet-state/` 目录并发读写竞争）；仅在 `tsHostname` 或 `authKey` 变更时等待旧 `srv` 完全退出后再重建。

4. **完整 `switchActiveHost(targetHostId)` 执行序列（主线程同步清理 + 单线程 `tunnelExecutor`）**：
   - **Step 1（主线程同步）**：`val epoch = activeHostEpoch.incrementAndGet()`，更新 `activeHostId = targetHostId`、`proxyAuth = ProxyAuth()`（立刻关闭旧隧道入口）；
   - **Step 2（主线程同步清理全部子系统）**：
     - `ChatSessionStore.onHostSwitched(targetHostId)`：关闭旧主机全部 WS、取消延迟 `Runnable`、重置 `dispatchingQueue`（在途 `sendExecutor` 任务由 `HostTag` 拦截并标为 `failed("已切换主机")`）；`WarmSession.onFailure` 先检查 `@Volatile wsGeneration` 再决定是否 `pokeNetwork`/`recordFailureSnapshot`；
     - `DownloadTaskStore.onHostSwitched(targetHostId)`：暂停/取消所有 `hostId != targetHostId` 的运行中与排队下载、清理进度通知、驱逐连接池；
     - `AgyApiClient.onHostSwitched()`：取消非配对在途 Call 并异步 `connectionPool.evictAll()`；
     - `DiagSyncAgent.onHostSwitched(targetHostId, epoch)`：重置 WS 并在 `worker` 与 `reconnectRunnable` 全程校验 `(hostId, hostEpoch, wsGen)`；`DiagLogStore` 按 `hostId` 隔离 `hasPendingOfflineErrors` 自动上报标志；
     - `SessionNotifier.onHostSwitched(targetHostId, epoch)`：加锁重置轮询基线并记录新 `(hostId, epoch)`；
     - 异步清理 WebView 跨主机状态：`CookieManager.getInstance().removeAllCookies(null)` + `WebStorage.getInstance().deleteAllData()`；
   - **Step 3（主线程广播）**：通过 `CopyOnWriteArraySet<HostSwitchListener>` 通知界面：
     - `MainActivity` 取消 `fetchJob`、重置 `lastLoadedOk`/`lastFetchError`/`latestPayload`/`visibleHistoryLimit`/`currentAuthUrl`，立即渲染 `cachedConversations[targetHostId]` 或连接卡片；
     - 已打开的 `TerminalActivity`、`MonitorSheetHelper`、`FilePreviewActivity`（远端模式）收到通知即刻 `finish()` / `dismiss()`。
   - **Step 4（`tunnelExecutor` 串行切换）**：
     - 若 `epoch != activeHostEpoch.get()` 直接跳过；
     - 按新主机 `mode` 启动新隧道（`RELAY` / `TSNET`）或停旧隧道（`DIRECT`）；
     - 仅当 `epoch == activeHostEpoch.get()` 时写入 `proxyAuth = ProxyAuth(targetHostId, epoch, port, tok)`；否则立即停掉过期隧道。

5. **WebView、通知、二级页与配对安全细节（解决 P0-2, P0-7, P0-8, P0-9, P1-3, P1-4）**：
   - **`TerminalActivity` WebView 串行清 Cookie**：`loadTerminalPage()` 每次进入先 `webView.clearCache(true)`、`clearHistory()`、`LOAD_NO_CACHE`，调用 `CookieManager.getInstance().removeAllCookies { ... }`，**在回调内部**再按需 `setCookie(base, "tt_local_token=...")` → `flush()` → `loadUrl(url)`；
   - **`SessionNotifier` 全键空间纳入 `hostId`**：`activeChat`、`dedupKey`、`reqCode`、`notifId` 全部拼入 `hostId`，标题前缀 `[主机名]`；`PendingIntent` 携带 `EXTRA_HOST_ID` 路由至 `MainActivity`，点击历史通知时若目标主机仍存在但非当前主机，自动切换过去再进入目标 `ChatActivity`（已删除则提示并停留在 `MainActivity`）；
   - **二级页双校验**：`ChatActivity`、`TerminalActivity`、`FilePreviewActivity`（远端模式）全部携带 `EXTRA_HOST_ID`，在 `onCreate` 与 `onStart` 同时校验 `intentHostId == activeHostId && hostEpoch == activeHostEpoch`（防 `recreate()` 漏检）；`MainActivity` 的 `confirmCloseTab`、`createNewSession` 与 `DiagLogActivity` 上传均绑定 `(reqHostId, reqEpoch)`；
   - **配对安全与解耦（`pairAndStartRelayAsync`）**：
     - `effectiveToken` 仅在匹配到**同一已有主机（`nodeId` 与 `pcFp` 均一致）且 `relayUrl` 完全同源同路径**时复用该主机自有 token；新主机绝不静默复用其他主机 token；
     - 配对全程不调用 `DiagSyncAgent.reset()`、不阻塞当前主机轮询；用 `pairSeq = AtomicLong` 守卫状态；捕获 `pairStartEpoch`，配对成功入库 `HostStore`，仅当 `pairStartEpoch == activeHostEpoch.get()` 时自动切换，否则弹提示条让用户决定是否切换；
   - **全局重置移出单主机表单**：`resetRelayIdentityAsync`（清空所有 Relay 主机的 `relayDeviceId` + 递增 epoch + `nativeCancelPair`）与 `logoutAndRestartTsnetAsync` 移入「全局安全设置」并增加强二次确认（列出受影响的全部主机数量与名称）。

### 3.4 UI / UX 交互与跨 OS 适配

1. **首页顶部主机切换器**：左上角点击 `💻 <当前主机名> ▾` 弹出主机管理 BottomSheet（显示 OS 徽标 `Win / Mac / Linux`、连接模式、编辑/删除图标，底部固定「📷 扫码添加新主机」+「＋ 手动添加主机」+「⚙ 全局安全设置」）。
2. **扫码智能去重与指纹变更防护**：
   - Relay 模式：若 `nodeId` 与已有主机相同但 **`pcFp` 发生变化**，强制弹出高危指纹变更警告（二次确认），绝不静默覆盖；
   - TSNET / Direct 模式：去重前先规范化 URL（小写 scheme/host、补全默认端口、去末尾 `/`）。
3. **跨平台 OS 体验适配**：
   - 首页收到 `/api/agy/conversations` 的 `host_os` 自动静默更新当前 `HostProfile.osHint`；
   - 新建对话弹窗按 `osHint` 显示对应 Shell 预设（Windows：`pwsh`；macOS/Linux：`zsh` / `bash`），`isPlainShell` 兼容 `zsh`/`bash`/`sh`/`fish`；
   - `ChatActivity.formatDisplayPath` 按路径形态区分 Windows 盘符路径（保留 `\`）与 POSIX `/...` 路径（**不再**把 `/` 替换成 `\`）。
4. **`pokeNetworkAsync()` 节流**：切主机刚启动新隧道期间不触发无效 poke，仅在当前 `epoch` 匹配且隧道已初始化后执行。

---

## 四、分阶段实施与验收清单

- **Phase 1A（服务端跨平台）**：按第二章抽离全部 `*_windows.go` / `*_unix.go` / `*_linux.go` / `*_darwin.go` 与 `hook_cli.go`、`install.sh`/`uninstall.sh`，通过 `Mike-PC`（Windows）+ `kylin`（Linux arm64 真机实测 `--headless` 与 `attach`）+ GitHub Actions `macos-latest` 三平台 `go test -race` 全绿验收。
- **Phase 1B（Android 多主机切换）**：按第三章落地 `tsnet-bridge` 热切与 `epoch` 支持、`HostStore`、迁移、全链路 `HostTag` + `activeHostEpoch` 隔离与多主机 UI，通过 `kylin` Release R8 编译验收、代码评审 LGTM 与 GitHub Actions `v0.4.0` 正式发布。
- **Phase 2（后续迭代）**：Unix `tmux` 原生后端适配 + 多主机状态预探测。
