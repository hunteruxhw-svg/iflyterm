# iFlyTerm 使用指南

**iFlyTerm** 是一个开源的移动端 AI 终端与对话伴侣，让你在手机上以类似 ChatGPT 的原生对话体验，随时查看和继续电脑上正在运行的 **Claude Code / Codex / pi / Antigravity (`agy`)** 以及任意 Windows Terminal 终端会话，完全不改变你原有的电脑开发工作流。

- **开源仓库**：https://github.com/kegechen/iflyterm
- **最新版本下载**：https://github.com/kegechen/iflyterm/releases/latest
  - **Windows 电脑端**：`iFlyTerm-server-v*-windows-amd64.zip`
  - **macOS / Linux 电脑端**：`iFlyTerm-server-v*-{darwin,linux}-{arm64,amd64}.tar.gz`
  - **Android 手机端**：`iFlyTerm-v*-arm64-release.apk`（仅支持 `arm64-v8a`，Android 7.0+）

---

## 一、三步快速开始

### 第 1 步：Windows 电脑安装服务端

1. 从 Release 页面下载 `iFlyTerm-server-v*-windows-amd64.zip` 并解压到任意目录；
2. 在解压目录打开 PowerShell，运行一键安装脚本：

```powershell
.\scripts\install.ps1
```

脚本会自动完成：
- 安装 `iflyterm.exe` 并注册用户级开机自启后台服务 `iFlyTerm-Web`（不占用前台窗口）；
- 自动备份 Windows Terminal 的 `settings.json`，并将默认终端 Profile 配置为透明镜像包壳。

> **macOS / Linux 用户**：下载对应的 `.tar.gz` 解压后运行 `./scripts/install.sh`，脚本会自动安装 `iflyterm` 并注册 `launchd` / `systemd --user` 后台服务。

> **提示**：安装完成后，请**新开一个 Windows Terminal 标签页**（或重启一次 Windows Terminal），新开的终端会话即可实时同步到手机。

---

### 第 2 步：选择连接方式

iFlyTerm 支持 **3 种连接方式**，可根据网络条件任选其一：

| 连接方式 | 适用场景 | 是否需要公网服务器 | 是否需要系统 Tailscale App |
| --- | --- | --- | --- |
| **1. 局域网直连** | 手机与电脑在同一 Wi-Fi / 内网 | 不需要 | 不需要 |
| **2. 内置 Tailscale SDK** | 跨网远程使用（最省心） | 不需要 | **不需要**（App 已内置） |
| **3. 自建公网加密中转 (E2EE)** | 跨网高速稳定、低延迟 | 需要一台 VPS | 不需要 |

#### 方式 A：局域网直连（最快上手）

1. 查看电脑局域网 IP（如 `192.168.1.100`）；
2. 打开手机端 iFlyTerm → 点击「**连接设置**」→ 选择「**直连模式**」；
3. 填入 `http://<电脑局域网IP>:7681`，点击「**保存并重连**」。

> 注：若安装服务端时启用了默认 Token 鉴权，可在电脑运行 `iflyterm pair` 生成直连配对码一键导入；如仅在可信局域网使用也可通过 `.\scripts\install.ps1 -NoAuth` 安装。

#### 方式 B：内置 Tailscale（跨网免自建服务器）

1. 电脑端安装并登录 [Tailscale](https://tailscale.com/)；
2. 电脑端在终端运行：
   ```powershell
   iflyterm pair
   ```
   终端会打印配对二维码和配对链接；
3. 手机端点击首页「**扫码配对**」，扫码后按提示在浏览器完成一次 Tailscale 授权登录即可永久保持连接（无需打开系统 Tailscale VPN，也不占用手机 VPN 通道）。

#### 方式 C：自建零信任公网中转（E2EE 端到端加密）

适合希望跨网直连更快、且不想依赖 Tailscale 的用户：

1. 在公网 Linux / Windows 服务器部署 Release 中附带的 `iflyterm-relay`（详见仓库 [docs/relay-e2ee-design.md](https://github.com/kegechen/iflyterm/blob/main/docs/relay-e2ee-design.md)）；
2. 电脑端配置中转地址后运行：
   ```powershell
   iflyterm pair --relay --wait
   ```
   生成一次性配对二维码（含 64 位电脑证书 SHA-256 指纹）；
3. 手机端扫码并核对指纹一致后确认，双方即建立 **TLS 1.3 双向证书钉扎（mTLS）端到端加密隧道**，中转服务器无法解密任何终端与对话内容。

---

### 第 3 步：手机端配对并开始使用

1. 在手机安装 `iFlyTerm-v*-arm64-release.apk`；
2. 打开 App，在引导页点击「**扫码配对**」（或进「连接设置」点击「**粘贴链接**」）；
3. 核对电脑名称与公钥指纹后点击确认，首页即实时列出电脑上活跃的终端与历史对话。

---

## 二、核心功能介绍

### 1. 多 CLI 统一对话体验
- 自动识别并聚合 **Claude Code (`claude`)、Codex (`codex`)、pi (`pi`)、Antigravity (`agy`)** 的活跃会话与历史记录，按来源自动标注彩色标签；
- 历史对话可直接浏览，点击底部「**在电脑终端恢复并继续对话**」可自动在电脑新开标签并执行对应 CLI 的 `resume` 命令；
- 支持首页右上角 `+` 号选择预设命令或自定义参数、工作目录远程新建对话。

### 2. 高效移动端交互
- **待发送队列 & 立即引导**：AI 正在执行时发送消息会自动进入底部「待发送队列」（支持折叠/展开、上限滚动、随时编辑/删除），长按发送按钮或点击队列项旁的 `⚡` 可通过 `Alt+M` 立即插话引导；
- **连续工具两级合并折叠**：多轮连续工具调用自动收起为一张卡片，动态显示 `调用了 N 个工具 · 正在执行: <工具名>`，点击展开多排后再逐条展开看参数与输出；
- **代码高亮与自由选字**：支持 Markdown 渲染、按块拆分代码卡片、原生选字高亮及一键复制全部代码；
- **深浅外观主题**：支持跟随系统 / 浅色 / 深色模式切换；
- **状态提醒**：首页实时标识各会话状态（`运行中 / 空闲 / 待审核 / 出错`），并在任务完成、报错或需要审批时发送本地通知。

### 3. 一键切换实时终端视图
- 对话页右上角点击终端图标，即可在 App 内直接切入实时 ConPTY / xterm 原始终端；
- 终端内切换目录、执行任意命令或手动 `resume` 切换其他会话后，返回对话模式会自动同步到新会话。

### 4. 会话监控 & 文件预览分享
- **监控面板**：点击对话顶部标题栏可查看当前会话的 **Context Token 占用率、缓存命中率与后台任务列表**，点击任务可直达日志预览，返回原位回到任务列表；
- **文件预览与分享**：对话中提及的文档、代码、图片支持应用内直接预览（Markdown 渲染 / 语法高亮 / 缩放看图），支持后台断点下载到 `Download/iFlyTerm/`，也可点击右上角分享图标一键转发给微信、飞书、WPS 等其他应用。

### 5. 自动检测更新（手机端 + 电脑服务端）
- **Android 客户端**：内置 GitHub Release 版本检测（启动静默检查，或点击首页版本号 / 菜单「检查更新」手动触发），支持三级 HTTPS 代理自动降级与权威 `SHA256SUMS.txt` 校验；
- **电脑服务端**：后台每 6 小时静默检查并预下载校验新版本，下次启动自动无缝切换（不打断已打开终端），也可随时运行 `iflyterm --version`、`iflyterm upgrade --check` 或 `iflyterm upgrade` 手动立即升级。

---

## 三、常见问题

**Q1：卸载或重装手机 App 会丢对话记录吗？**
不会。所有历史对话和终端进程都在电脑本地保存，重装后重新配对连接即可恢复全部历史记录（但 App 本地未发出的待发送队列、草稿和连接配置会在卸载时清除；后续正常覆盖升级不会清除配置）。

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
