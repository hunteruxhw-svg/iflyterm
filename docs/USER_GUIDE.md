# iFlyTerm 使用指南

**iFlyTerm** 是一个开源的移动端 AI 对话与终端伴侣，让你在手机上以原生对话体验，随时查看和继续电脑上正在运行的 **Antigravity (`agy`) / Claude Code (`claude`) / Codex (`codex`) / pi (`pi`)** 以及任意桌面终端会话，完全不改变你原有的电脑开发工作流。

- **开源仓库**：https://github.com/kegechen/iflyterm
- **产品官网**：https://term.ifly.qzz.io（Cloudflare 加速） / https://kegechen.github.io/iflyterm/
- **最新版本下载**：https://github.com/kegechen/iflyterm/releases/latest
  - **Windows 电脑端**：`iFlyTerm-server-v*-windows-amd64.zip`
  - **macOS / Linux 电脑端**：`iFlyTerm-server-v*-{darwin,linux}-{arm64,amd64}.tar.gz`
  - **Android 手机端**：`iFlyTerm-v*-arm64-release.apk`（仅支持 `arm64-v8a`，Android 7.0+）

---

## 一、三步快速开始

### 第 1 步：电脑安装服务端（免自建服务器、无需 Tailscale）

1. 从 Release 页面下载 `iFlyTerm-server-v*-windows-amd64.zip` 并解压到任意目录；
2. 在解压目录打开 PowerShell，运行一键安装并启动配对脚本：

```powershell
# 一键安装并立即进入官方公网加密中转配对向导（推荐）
.\scripts\install.ps1 -Pair

# 或先安装，稍后再运行 iflyterm pair --relay --wait
.\scripts\install.ps1
```

脚本会自动完成：
- 安装 `iflyterm.exe` 并加入用户 `PATH`、注册用户级开机自启后台服务 `iFlyTerm-Web`（不占用前台窗口）；
- 自动备份 Windows Terminal 的 `settings.json`，并将默认终端 Profile 配置为透明镜像包壳。

> **macOS / Linux 用户**：下载对应的 `.tar.gz` 解压后运行 `./scripts/install.sh --pair`（或 `./scripts/install.sh`），脚本会自动安装 `iflyterm`、配置 `PATH` 并注册 `launchd` / `systemd --user` 后台服务。

> **提示**：安装完成后，请**新开一个终端标签页**（或重启一次 Windows Terminal），新开的终端会话即可实时同步到手机。安装与配对流程不再强依赖 Tailscale 或自建服务器，官方公网加密中转与局域网直连均可开箱即用。

---

### 第 2 步：选择连接方式

iFlyTerm 支持 **3 种连接方式**，每台电脑可独立选用：

| 连接方式 | 适用场景 | 是否需要自建服务器 | 是否需要 Tailscale |
| --- | --- | --- | --- |
| **1. 官方公网加密中转 (E2EE，默认推荐)** | 跨网开箱即用、零运维，免费绑定 3 台主机 | **不需要**（也支持自建） | **不需要** |
| **2. 局域网 / 反代直连** | 手机与电脑在同一 Wi-Fi / 内网，或自有 HTTPS 反代 | 不需要 | **不需要** |
| **3. 内置 Tailscale SDK（可选）** | 已有 Tailscale 私网，跨网免自建服务器 | 不需要 | 电脑需登录，手机 App 已内置免开 VPN |

#### 方式 A：官方公网加密中转（E2EE 端到端加密，默认推荐）

无需自己买 VPS 或部署中继服务器，内置官方零信任公网中转节点：

1. **电脑端启动配对**（安装时已加 `-Pair` / `--pair` 可跳过此步）：
   ```powershell
   iflyterm pair --relay --wait
   ```
   > 如果你有邀请码，也可直接运行：`iflyterm pair --relay --invite <邀请码> --wait`。
2. **首次领取个人通行证（仅首次需要）**：
   - 终端会展示设备授权链接（`https://auth.ifly.qzz.io/authorize`）与一次性授权码；
   - **新用户**：在浏览器打开链接，登录 GitHub 并给 `kegechen/iflyterm` 点 Star（或输入邀请码），即可免费领取个人专属通行证（支持免费绑定 **3 台主机**）；
   - **已有账号（第 2 / 3 台电脑）**：直接用已登录的手机 App「扫一扫」批准即可秒领，免开浏览器。
3. **手机扫码完成 E2EE 配对**：
   - 通行证就绪后，终端自动输出一次性配对链接（`iflyterm://pair?...`，含 64 位电脑证书 SHA-256 指纹）；
   - 手机端点击首页右上角 `+` →「**扫码添加主机**」或「**主机管理与切换**」粘贴链接，核对指纹一致后确认，双方即建立 **TLS 1.3 双向证书钉扎（mTLS）端到端加密隧道**，中转服务器无法解密任何终端与对话内容。
4. **名额管理与自动续期**：
   - 通行证每周会在后台随机错峰自动续期，正常使用无需手动重新登录；
   - 随时可在手机 App「**中转名额管理**」或电脑端查看/解绑旧主机释放名额：
     ```powershell
     iflyterm relay hosts               # 查看当前账号已绑定的主机与在线状态
     iflyterm relay unbind <node_id>    # 主动解绑指定主机（或 unbind self 解绑本机）
     iflyterm relay transfer            # 生成 5 分钟转移码供另一台电脑快速登录
     ```

#### 方式 A-2：自建零信任公网中转（可选，不限主机数）

如果你希望使用自己的公网 VPS（无主机数配额限制），可部署 Release 中附带的 `iflyterm-relay`（详见 [docs/relay-e2ee-design.md](https://github.com/kegechen/iflyterm/blob/main/docs/relay-e2ee-design.md)），然后指定 `--relay-url` 配对：

```powershell
iflyterm pair --relay --relay-url wss://<你的中转域名>/v1 --relay-token-file <令牌文件路径> --wait
```

#### 方式 B：局域网 / 反代直连（最快上手）

1. 查看电脑局域网 IP（如 `192.168.1.100`），或准备好自建 `https://` 反向代理地址（也可在电脑运行 `iflyterm pair` 查看直连引导与地址提示）；
2. 手机端点击首页右上角 `+` →「**主机管理与切换**」→ 选择「**直连模式**」，填入 `http://<电脑局域网IP>:7681`（或自有 `https://` 反代地址）并保存重连；
3. 如仅在可信局域网使用也可通过 `.\scripts\install.ps1 -NoAuth` 安装。

#### 方式 C：内置 Tailscale（可选，跨网免自建服务器）

1. 若你本来就在使用 [Tailscale](https://tailscale.com/)，确保电脑端已登录 Tailscale；
2. 电脑端运行 `iflyterm pair` 获取本机 Tailscale 配对信息或直接查看本机 `100.x.y.z` / `*.ts.net` 地址；
3. 手机端点击 `+` →「**主机管理与切换**」导入或添加 Tailscale 主机，按提示完成一次授权即可永久保持连接（App 内置 `tsnet`，不占用系统 VPN 通道）。

---

### 第 3 步：手机端配对并开始使用

1. 在手机安装 `iFlyTerm-v*-arm64-release.apk`；
2. 打开 App，在引导页或首页右上角 `+` 菜单选择「**扫码添加主机**」或「**主机管理与切换**」（支持粘贴配对链接）；
3. 核对电脑名称与公钥指纹后点击确认，首页即实时列出电脑上活跃的终端与历史对话。

---

## 二、核心功能介绍

### 1. 多 CLI 统一对话体验与快捷补全
- **多 CLI 聚合**：自动识别 **Antigravity (`agy`)、Claude Code (`claude`)、Codex (`codex`)、pi (`pi`)** 的活跃会话与历史记录，按来源标注彩色标签；
- **实时 `/` 斜杠与参数补全**：在输入框键入 `/` 或点击底部 `/` 按钮，自动拉取当前 Agent 支持的命令、技能（Skills）与子参数推荐（如 MCP 操作等），并完整支持 `/resume` 等交互式 TUI 命令接管；
- **`@` 跨会话短码引用**：每个会话自动分配 4 位短码（如 `#c6ac`，活跃与历史会话均支持在列表或更多菜单中一键复制短码），输入框底部提供 `@` 快捷入口，实时补全所有 Agent CLI 的活跃会话；
- **会话级电脑端草稿持久化**：每个会话未发送的草稿自动持久化保存在电脑服务端（`agy-drafts.json`），切换会话或重开 App 都不丢失。

### 2. 高效移动端交互与首页整理
- **首页精简交互**：顶部栏统一收敛为信号强度与通道图标（默认 E2EE 极简信号格，`TS` / `LAN` 角标及重连/异常态，点击查看详情）和统一 `+` 菜单（新建对话 / 打开实时终端 / 扫码添加主机 / 主机管理与切换）；
- **历史对话右滑归档**：右滑历史会话可标记「✓ 完成」将其收拢到底部「更多历史对话」（不再自动回填旧记录，真正实现列表精简），随时可展开或右滑「↩ 恢复」；
- **待发送队列 & 立即引导**：AI 运行中发送消息自动进入底部待发送队列，长按发送或点击 `⚡` 可通过 `Alt+M` 立即插话引导；
- **消息时间、代码卡片与宽表格**：气泡与下载记录均显示时间；连续工具调用两级合并折叠；宽表格支持横滑、卡片视图与全屏浏览；
- **自动渐隐悬浮按钮**：聊天与终端模式均配备回到底部悬浮按钮，静止自动半透明渐隐不遮挡内容，滑动时自动显现。

### 3. 语音提醒与任务脉冲监控
- **独立语音提醒（OpenPeon）**：支持在**完成 / 需审核 / 出错 / 下载完成**等关键事件时播放前后台语音提示——既可自动复用电脑端语音 Hook，也可直接在 Android 端按需下载内置 OpenPeon 语音包（不依赖电脑配置），随时可一键开关；
- **子 Agent / 后台任务统一状态与脉冲监控**：只要主会话、子 Agent 或后台构建任务仍在运行，状态统一保持「运行中」，顶栏任务监控图标带脉冲动画与深浅色适配角标；点击可切 Tab 查看会话（含子 Agent）、后台任务日志与 Context Token 用量。

### 4. 一键切换顺滑终端 & 单击直开文件预览
- **内置 xterm.js 终端**：对话页右上角一键切入原始交互终端，优化移动端触控滑动、输入法弹起自适应与底部快捷按键条；
- **图片/文件单击直开预览与断点下载**：对话中的图片、代码、Markdown、文本支持**单击直接打开应用内预览**，远端文件在预览页顶栏即可一键下载；下载任务支持 HTTP `Range` 断点续传、文件大小展示、完成提示与系统分享转发。

### 5. 强校验自动更新（手机端 + 电脑服务端）
- **Android 客户端**：内置 GitHub Release 自动检测，支持 Cloudflare 优先三级 HTTPS 加速（禁止 HTTPS→HTTP 降级跳转）、`SHA256SUMS.txt` 强校验与 Android 官方 APK 签名一致性校验；
- **电脑服务端**：后台静默检查并预下载新版本，对更新清单执行 **Ed25519 签名（`SHA256SUMS.txt.sig`）Fail-Closed 验签 + `SHA256SUMS.txt` 强校验**，下次启动自动无缝切换（不打断已打开终端），也可随时运行 `iflyterm --version`、`iflyterm upgrade --check` 或 `iflyterm upgrade` 手动升级。

---

## 三、常见问题

**Q1：卸载或重装手机 App 会丢对话记录或草稿吗？**
不会丢失对话记录和已同步的会话草稿——所有历史对话、终端进程以及会话级草稿均保存在电脑端，重装后重新配对即可恢复（仅本地连接配置和未发出的本地待发送队列会在卸载时清除；正常覆盖升级不会清除任何配置）。

**Q2：如果手机丢了，怎么撤销授权？**
使用公网加密中转模式时，在电脑端运行以下命令即可毫秒级吊销指定手机设备的访问权限：

```powershell
iflyterm devices list
iflyterm devices revoke <device-id>
```

**Q3：如何彻底卸载电脑端并还原 Windows Terminal？**
在解压目录运行一键卸载脚本即可无痕恢复 Windows Terminal 原始配置并清理开机自启计划任务：

```powershell
.\scripts\uninstall.ps1

# 如需连同本地密钥、授权设备列表和配置一并清除：
.\scripts\uninstall.ps1 -PurgeState
```

**Q4：官方中转 3 台主机名额满了，或者在手机端踢掉旧主机后想重新绑定怎么办？**
- **释放名额**：在手机 App「主机管理与切换 → 中转名额管理」中点击解绑旧主机（即使旧电脑已重装系统或离线也能立即释放名额），或在任意电脑执行 `iflyterm relay hosts` 与 `iflyterm relay unbind <node_id>`；
- **重新绑定**：被解绑的主机再次需要接入时，只需在该电脑上运行一次 `iflyterm pair --relay --wait`，系统会自动重新占用名额并开启配对，手机扫码确认即可。

**Q5：官方中转通行证会过期吗？需要定期手动登录吗？**
普通使用完全无需人工干预。单张通行证有效期为 90 天，电脑端与手机端会每周在后台按随机抖动时间自动向 `https://auth.ifly.qzz.io` 静默续期；若电脑长期关机超过 90 天，下次执行 `iflyterm relay refresh` 或重新登录即可恢复。
