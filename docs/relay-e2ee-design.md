# TailTerm 方案 A：零信任端到端加密公网中转（Relay E2EE）架构与详细设计

> 版本：v1.2（已定稿）  
> 状态：第 3 轮独立安全与系统架构终审通过（LGTM，0 个未解决 P0/P1/P2 问题）  
> 适用仓库：`server/`（PC 端 + Relay 服务端）、`android/`（Android 端 + `tsnet-bridge`）

---

## 1. 背景与核心目标

### 1.1 问题背景
TailTerm 当前支持两种传输方式：
1. **内置 Tailscale SDK（`tsnet`）**：依赖 Tailscale 账号/控制面、UDP 打洞与 DERP 中继，在受限企业网、校园网或未配置 Tailscale 的设备上存在上手门槛与网络波动问题。
2. **直连模式（Direct）**：仅适用于局域网或已有公网可达地址。

为彻底解除对 Tailscale 的强绑定，使 Tailscale 回归为「传输方式之一」，本方案引入第三种传输方式——**公网加密中转（Relay E2EE）**，与 **内置 Tailscale SDK**、**直连模式** 三者并列。

### 1.2 核心设计目标
1. **零信任端到端加密（Zero-Trust E2EE）**：
   - 外层走标准 HTTPS/WSS（TCP 443），强穿透企业代理与运营商网络，不依赖 UDP/STUN/DERP。
   - 内层在 PC 与手机之间直接建立 **强制 TLS 1.3 双向公钥钉扎（mTLS，禁用 Session Tickets）+ yamux 多路复用**。
   - 中转服务器（Relay）仅作为不可信字节管道（Dumb Pipe），无法解密任何终端输入输出、对话、诊断日志或文件，也无法伪造 PC 或手机身份。
2. **一次配对绑定公钥 + 一键吊销**：
   - PC 端运行 `wt-mirror pair --relay`（别名 `tailterm pair --relay`）生成短效一次性配对链接 `tailterm://pair?v=1&mode=relay&...`。
   - 手机粘贴或深链唤起后必须经**用户模态弹窗二次确认**，校验 PC 公钥指纹建立加密信道并绑定 TLS 导出密钥，再提交 HMAC 证明与手机公钥证书；PC 校验通过后单写者原子落盘授权设备并立即销毁配对码。
   - 支持 `wt-mirror devices list` / `wt-mirror devices revoke <id>`，吊销后不仅原子更新白名单，还**毫秒级踢断**该设备当前所有活跃隧道（含已升级的 WebSocket 终端与进行中下载）。
3. **复用现有业务能力并加固本机边界**：
   - 将 Relay 客户端（WSS + 内层 mTLS + yamux + 本地回环反代 `127.0.0.1:<port>`）直接实现于 Android `tsnet-bridge`（Go），并对本地回环反代增加**进程内动态 `local_proxy_token` + 严格 `Origin` 校验**，消除跨站浏览器与同机恶意 App 的本机提权面。
   - Android 现有对话流、WebView 终端、HTTP 206 断点下载、`/ws/diag/agent` MCP 诊断通道全部沿用统一 `127.0.0.1:<port>` 代理架构自动复用。
4. **轻量无状态中转服务端**：
   - 独立 Go 单文件二进制 `tailterm-relay`（位于 `server/cmd/tailterm-relay`），无数据库、无用户账号体系，严格受控的 TCP/TLS/内存硬上限（适配 512 MiB~1 GiB 小内存 VPS），同时支持开源自建。

---

## 2. 总体架构与网络拓扑

### 2.1 系统架构图

```mermaid
flowchart LR
    subgraph Android["Android App (TailTerm v0.2.11, allowBackup=false)"]
        UI["Kotlin UI / OkHttp / WebView / DiagSyncAgent"]
        AUTH_L["本地鉴权中间件: 校验 Origin & local_proxy_token"]
        RP["本地回环反代 127.0.0.1:<port> (Host=tailterm.relay.local)"]
        YM_A["yamux Client Session (single-flight 重连)"]
        MTLS_A["内层 TLS 1.3 mTLS (禁用Tickets, 钉扎 pc_fp, 携带 device_cert)"]
        WSS_A["外层 WSS Client (TLS 1.3 over 443, 禁用压缩)"]
        UI -->|"HTTP/1.1 + WS + X-TailTerm-Local-Token / HttpOnly Cookie"| AUTH_L
        AUTH_L --> RP
        RP -->|"DialContext -> OpenStream()"| YM_A
        YM_A --> MTLS_A
        MTLS_A --> WSS_A
    end

    subgraph Relay["公网中转 tailterm-relay (不可信 / 零明文 / 701Mi安全护栏)"]
        TCP_L["TCP层限流: 全局/单IP连接上限 + MaxHeaderBytes=8KiB"]
        EDGE["边缘防护: 静默404+Connection:close / IP令牌桶 / HMAC+Nonce Fail-Closed"]
        CTRL["控制面 Registry (单写者通道 + Ed25519域绑定注册)"]
        BRIDGE["数据面 1:1 流式桥接 (16KiB Pool + Watchdog空闲超时)"]
        TCP_L --> EDGE
        EDGE --> CTRL
        EDGE --> BRIDGE
    end

    subgraph PC["Windows PC (wt-mirror web)"]
        WSS_P["外层 WSS Client (1条控制WSS + 限并发数据WSS)"]
        MTLS_P["内层 TLS 1.3 mTLS (禁用Tickets, ALPN严格隔离)"]
        YM_P["yamux Server Session (authMu原子复检 + 按device_fp追踪)"]
        MUX["现有 HTTP/WS ServeMux (对话/终端/文件/诊断)"]
        ADMIN["独立本机管理面 127.0.0.1:<admin_port> (强制每次启动新admin-token)"]
        CLI["wt-mirror pair / devices / relay CLI"]
        WSS_P --> MTLS_P
        MTLS_P --> YM_P
        YM_P -->|"chanListener (已鉴权 ConnContext)"| MUX
        CLI -->|"Loopback + Bearer admin-token (在线单写者)"| ADMIN
    end

    WSS_A <-->|"WSS 443 (数据通道)"| TCP_L
    BRIDGE <-->|"WSS 443 (按需数据通道)"| WSS_P
    CTRL <-->|"WSS 443 (常驻控制通道)"| WSS_P
```

### 2.2 核心架构决策：控制面 + 按需 1:1 数据面桥接（Rendezvous 模式）
采用 **1 条常驻控制 WSS + 按需 1:1 数据 WSS 桥接** 模式，原因如下：
1. **消除跨会话队头阻塞（HOL Blocking）**：大文件下载与多设备并发互不影响，控制心跳独立于数据流量。
2. **零自研加密隧道协议**：数据面桥接就绪后，两端直接将流式 `websocket.NetConn` 交给 Go 标准库 `crypto/tls`（TLS 1.3）与 `hashicorp/yamux`，协议分层清晰、可审计性最高。
3. **切网秒级恢复**：手机从 Wi-Fi 切到 5G 时直接发起新 `session_id`，PC 立即拉起新数据面通道，无需等待旧半开 TCP 超时。
4. **配对与业务彻底物理分离**：配对通道（ALPN `tailterm-pair/1`）与业务通道（ALPN `tailterm-mux/1`）各自走独立数据会话，配对结束立即断开，零状态污染。

---

## 3. 密码学设计与完整威胁模型

### 3.1 密钥与身份派生规范

| 角色 | 密钥算法 | 证书规范 | 身份标识 / 指纹 | 存储位置与权限 |
|---|---|---|---|---|
| **PC (`wt-mirror`)** | Ed25519（RFC 8032） | 自签名 X.509 v3：`NotBefore = now - 24h`（时钟偏差容错），`NotAfter = now + 10y`，128-bit CSPRNG `SerialNumber`，CN=`tailterm-pc` | `pc_fp = hex(SHA-256(RawSubjectPublicKeyInfo))`（64 位小写 hex）<br>`node_id = hex(SHA-256(Ed25519PubKey32)[:16])`（32 位小写 hex，128-bit） | `<stateRootDir>/relay-identity.key`<br>`<stateRootDir>/relay-identity.crt` |
| **Android (`tsnet-bridge`)** | Ed25519（RFC 8032） | 自签名 X.509 v3：`NotBefore = now - 24h`，`NotAfter = now + 10y`，128-bit CSPRNG `SerialNumber`，CN=`tailterm-mobile` | `device_fp = hex(SHA-256(RawSubjectPublicKeyInfo))`（64 位小写 hex） | `<context.noBackupFilesDir>/relay-state/device-identity.key`<br>`<context.noBackupFilesDir>/relay-state/device-identity.crt`（目录 `0700`、文件 `0600`） |

> **存储与权限说明**：
> - **PC 端**：`stateRootDir()` 保持与 `wt-mirror` 现有逻辑一致（Windows 为 `%LOCALAPPDATA%\wt-mirror\`，Linux/macOS 为 `~/.wt-mirror/`）；所有 CLI 均输出真实绝对路径。注：Unix 下由 `0600` 保护；Windows 下 Go 的 `0600` 不产生 NTFS DACL 隔离，安全边界依赖 `%LOCALAPPDATA%` 所属当前用户配置目录的默认 NTFS 用户独占 ACL。
> - **Android 端**：`AndroidManifest.xml` 显式设为 **`android:allowBackup="false"`**，同时将 `relay-state/`（含私钥、`device-identity.crt` 与 `relay-secret.json` 存放的 `relay_token`）全部落在 **`context.noBackupFilesDir`** 下，彻底杜绝 Android Auto Backup 或 `adb backup` 窃取私钥与 `relay_token`；`relay_token` 绝不写入 `agy_chat_prefs.xml` SharedPreferences。
> - **SPKI 钉扎**：指纹均基于 `cert.RawSubjectPublicKeyInfo` 的 SHA-256 计算，便于证书到期续签（复用同一密钥对）时不破坏已配对设备绑定。

### 3.2 内层 TLS 1.3 mTLS 强安全配置

PC（TLS Server）与 Android（TLS Client）在桥接就绪的数据 WSS 上运行内层 TLS 1.3：
- **强制协议版本与禁用会话恢复**：
  - 双方强制 `MinVersion: tls.VersionTLS13`, `MaxVersion: tls.VersionTLS13`（强制 ECDHE 前向保密 + AEAD 加密）。
  - PC 服务端强制 **`SessionTicketsDisabled: true`**，Android 客户端强制 **`ClientSessionCache: nil`**，确保每次数据会话均完整执行 `CertificateVerify` 实时私钥签名验证，禁止会话恢复绕过新鲜认证与吊销边界。
- **Android 客户端 `VerifyConnection(cs tls.ConnectionState) error`**：
  1. 断言 `cs.Version == tls.VersionTLS13` 且 **`!cs.DidResume`**。
  2. 断言 `len(cs.PeerCertificates) >= 1`，且叶子证书公钥为 `ed25519.PublicKey`。
  3. 计算 `gotFP := sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)`，使用 `subtle.ConstantTimeCompare(gotFP[:], expectedPcFP[:]) == 1` 严格比对。
  4. 断言 `cs.NegotiatedProtocol` 严格等于本次预期 ALPN（`tailterm-mux/1` 或 `tailterm-pair/1`）。
- **PC 服务端 `ClientAuth: tls.RequireAnyClientCert` + `VerifyConnection(cs tls.ConnectionState) error`**：
  1. 断言 `cs.Version == tls.VersionTLS13` 且 **`!cs.DidResume`**。
  2. 断言 `len(cs.PeerCertificates) >= 1`，且叶子证书公钥为 `ed25519.PublicKey`。
  3. 根据 `cs.NegotiatedProtocol` 严格分流：
     - `tailterm-mux/1`：计算 `device_fp`，在 `authMu` 保护下检查该 `device_fp` 是否存在于白名单且 `revoked == false`；未授权或已吊销则**直接在 TLS 握手层返回错误终止连接**。
     - `tailterm-pair/1`：仅当 PC 当前存在**活跃、未过期、未消费、未达失败上限**的配对会话且当前并发配对连接数 `< 2` 时放行握手；否则在 TLS 握手层直接拒绝。
     - 其他/空 ALPN：直接拒绝。
- **所有权数学保证**：Go `crypto/tls` 在调用 `VerifyConnection` 之前已完成 TLS 1.3 `CertificateVerify` 验签，保证对端实时持有 `PeerCertificates[0]` 对应私钥且签名覆盖完整握手 transcript。

### 3.3 首次配对协议与防 MITM / 重放 / 暴破 / 深链钓鱼

#### 配对 URI 格式
`wt-mirror pair --relay` 输出一次性配对 URI（同时支持 `--json`）：
```text
iflyterm://pair?v=1&mode=relay&relay=wss%3A%2F%2Frelay.example.com%2Fv1&node=<32hex>&fp=<64hex>&code=<32hex>[&rt=<relay_token>][&name=<pc_hostname>]
```
严格校验规则：
- `relay`：Android 端强制校验 scheme 必须为 **`wss://`**，拒绝明文 `ws://` 及禁止任何通过 URI 开启降级的参数。
- `node`：严格 32 位小写 hex。
- `fp`：严格 64 位小写 hex（`pc_fp`）。
- `code`：严格 32 位小写 hex（128-bit CSPRNG，熵值 $2^{128}$，**严禁使用短数字 PIN**）。
- `name`：仅作展示用途，接收端强制剔除 `< 0x20` / `0x7F` 控制字符并截断至 ≤ 64 字符。

#### 深链（BROWSABLE）防钓鱼确认机制
- 收到 `tailterm://pair` 深链时，**严禁静默覆盖当前配置或自动发起连接/配对**。
- `MainActivity.handlePairIntent()` 在读取 URI 后**立即执行 `intent.data = null`**（并记录本次已消费标记防 Activity 重建重放），随后弹出模态 `AlertDialog`：
  - 清晰展示：连接模式、Relay 域名、`node_id`、PC 名称、`pc_fp` 指纹摘要（前 12 位 + 后 12 位，可展开完整指纹核对）。
  - 若当前已配对其他电脑，醒目红色提示「确认后将替换当前已配对的电脑」。
  - 仅在用户主动点击「确认配对」后，才写入配置并执行配对流程。

#### 首次配对时序（与 4.3A 严格一致）
```mermaid
sequenceDiagram
    participant U as 用户 (可信带外通道)
    participant PC as PC (wt-mirror web)
    participant R as Relay (不可信)
    participant M as Android (tsnet-bridge)

    U->>PC: 运行 wt-mirror pair --relay
    PC->>PC: 若Relay未运行则动态拉起并等注册就绪<br/>生成 128-bit pair_code (TTL=5min, max_attempts=5)
    PC-->>U: 输出 tailterm://pair?v=1&mode=relay&...&fp=<pc_fp>&code=<pair_code>
    U->>M: 粘贴配对链接 / 点击深链 -> 模态确认框核对信息并点「确认配对」
    M->>M: 在 noBackupFilesDir 加载/生成 Ed25519 设备身份 (device_fp)
    M->>R: WSS /v1/connect?purpose=pair (HMAC鉴权, X-TT-Node=node_id)
    R->>PC: 控制WSS下发 incoming(session_id, purpose=pair)
    PC->>R: WSS /v1/data?session=<session_id> (HMAC鉴权, X-TT-Node=node_id)
    R-->>M: {"type":"ready","session_id":"..."} (切入1:1流式桥接)
    R-->>PC: {"type":"ready","session_id":"..."} (切入1:1流式桥接)
    M<-->PC: 内层 TLS 1.3 mTLS 握手 (ALPN=tailterm-pair/1, 禁用Tickets)<br/>M 钉扎校验 pc_fp; PC 校验存在活跃配对会话并验证 M 的 CertificateVerify
    M->>M: 导出 cb = ExportKeyingMaterial("tailterm-pair-cb-v1", nil, 32)<br/>计算 proof = HMAC-SHA256(raw16(code), "tailterm-pair-proof-v1\0"||cb||raw32(pc_fp)||raw32(device_fp))
    M->>PC: (TLS加密内) PairReq{version:1, proof, device_name, device_model, app_version}
    PC->>PC: 导出同会话 cb -> 重算 expectedProof -> 恒定时间比对<br/>立即销毁 pair_code -> authMu内以 device_fp 为主键原子 Upsert authorized_devices.json
    PC->>M: (TLS加密内) PairResp{ok:true, device_id, pc_name, device_fp}
    PC->>M: 关闭配对连接
    M->>M: 内存清除 pair_code (永不落盘), 保存配置(rt写入noBackupFilesDir), 立即以 ALPN=tailterm-mux/1 建立正式业务隧道
```

#### 信道绑定 Proof 精确规范
双方在 `tailterm-pair/1` 的 TLS 1.3 握手完成后调用：
```go
cb, err := tlsConn.ExportKeyingMaterial("tailterm-pair-cb-v1", nil, 32)
```
Proof 输入严格按**原始字节**拼接（消除 hex/字节编码歧义）：
- `key`：`raw16(pair_code)`（将 32 位小写 hex 解码为 16 字节原始字节）。
- `msg`：`[]byte("tailterm-pair-proof-v1\x00")` + `cb`（32 字节）+ `raw32(pc_fp)`（32 字节）+ `raw32(device_fp)`（32 字节），共 `23 + 32 + 32 + 32 = 119` 字节。
- `proof`：`hex(HMAC-SHA256(key, msg))`（64 位小写 hex）。
- PC 端使用 `hmac.Equal(gotProofBytes, expectedProofBytes)` 常量时间比较；全程网络中**永不传输明文 `pair_code`**！

### 3.4 本机回环反代防跨站 / 同机恶意 App 提权（Android 边界加固）
由于 PC 侧对经 mTLS 认证的 Relay 请求豁免 `web-token`，Android 本机回环端口 `127.0.0.1:<proxyPort>` 必须严格加固（同时覆盖 `RELAY` 与 `TSNET` 两种本地隧道模式）：
1. **每次启动生成随机回环密钥**：`tsnet-bridge` 每次启动引擎时通过 CSPRNG 生成 128-bit `local_proxy_token`（32 位 hex），**仅驻留内存、永不落盘、永不写入诊断日志、且绝不放入 `statusSnapshot` / `TsnetStatus`**（杜绝任何 `st.toString()` 意外泄露），仅通过独立 JNI 方法 `nativeLocalProxyToken()` 获取并保存在 `AgyChatApp` 内存字段。
2. **强制鉴权中间件（执行于 `ReverseProxy` 之前）**：
   - **步骤 1（严防浏览器 CSWSH/CSRF）**：若请求携带非空 `Origin` 头，解析其 `Host`，必须严格等于 `127.0.0.1:<proxyPort>`，否则直接返回 `403 Forbidden` + `Connection: close`。
   - **步骤 2（凭证常量时间校验）**：接受以下三种合法方式之一（全部使用 `subtle.ConstantTimeCompare`）：
     - 请求头 `X-TailTerm-Local-Token: <token>`：由公共 `LocalProxyAuthInterceptor` 同时挂载至 `AgyApiClient.client`、`AgyApiClient.downloadClient` 与 **`DownloadTaskStore.client`**，且**仅当 `usesLocalTunnel() && url.host == "127.0.0.1" && url.port == currentProxyPort` 时**注入（绝不向 `DIRECT` 模式或本机其他端口泄露令牌）；
     - Cookie `tt_local_token=<token>`（WebView 内 xterm.js 后续 XHR 与 WebSocket 请求自动携带）；
     - 仅限 `GET /` 携带 query 参数 `local_token=<token>`（`TerminalActivity` 仅当 `usesLocalTunnel()` 且访问 `127.0.0.1:<currentProxyPort>` 时附加）：校验通过后下发 `Set-Cookie: tt_local_token=<token>; Path=/; HttpOnly; SameSite=Strict`，并 `302 Found` 重定向到剥离了 `local_token` 的目标路径（保留 `pid` 等参数），避免 token 留在 WebView 历史记录或 `location.href`。
   - 鉴权未通过一律返回 `401 Unauthorized` + `Connection: close`。
   - **步骤 3（精细清理内部头）**：仅在步骤 1、2 全部通过后，`ReverseProxy.Rewrite` 才剥离 `Origin`、`X-TailTerm-Local-Token`，并**逐项解析 `Cookie` 头仅移除名为 `tt_local_token` 的条目**（原样保留 `wt_mirror_token` 等其他上游业务 Cookie），同时将 `RELAY` 模式上游 `r.Out.Host` 规范设为 `tailterm.relay.local`。

### 3.5 完整威胁模型与安全证明

| 威胁场景 | 攻击者能力 | 防护机制与安全证明 |
|---|---|---|
| **T1: 恶意/被入侵 Relay 窃听或篡改数据** | 完全控制 Relay 进程、内存、外层 TLS 私钥 | 业务与配对全部封装在内层 TLS 1.3 mTLS（禁用 Tickets），强制 ECDHE + AEAD，Relay 仅见密文，无法解密或篡改。 |
| **T2: 恶意 Relay 在首次配对时发动 MITM** | 拦截配对连接、伪造 PC 证书或替换手机证书 | 1) 手机钉扎带外 `pc_fp`，Relay 无法伪造 PC 私钥通过 `CertificateVerify`；<br>2) 手机证书由 `CertificateVerify` 绑定握手，且 `proof` 通过 TLS 1.3 `ExportKeyingMaterial` 强绑定 `cb + pc_fp + device_fp`，防跨信道转发与替换。 |
| **T3: 跨 Relay 反射劫持或抢注 `node_id`** | 控制恶意 Relay R1 或知道受害者 `node_id` | 1) `node_id = SHA256(pc_pubkey)[:16]`；<br>2) 注册签名严格绑定 `canonicalHost` + `/v1/pc` + `node_id` + `nonce(64hex)` + `server_ts(±300s)`；<br>3) Relay 强制 `register.node_id == X-TT-Node`，杜绝反射与越权注册。 |
| **T4: 暴破 `pair_code` / 重放 / 窗口期锁死 DoS** | 在配对窗口内并发尝试 | 128-bit `pair_code`（仅传 HMAC proof）+ TTL 5 分钟 + 失败 5 次即销毁 + 每尝试 1 秒限速 + 并发配对连接上限 2 + 重新 `pair` 原子替换会话 + 锁定时立即通知 `--wait` CLI。 |
| **T5: 手机丢失 / 被盗 / 备份提取** | 获取丢失手机、云备份或试图利用 `relay_token` DoS | 1) `allowBackup=false` + `noBackupFilesDir` 防云备份与 ADB 备份导出私钥/`relay_token`；<br>2) PC 执行 `devices revoke <id>` 在 `authMu` 内原子标 `revoked=true` 并毫秒级切断 `device_fp` 全部活跃会话（消除 TOCTOU）；<br>3) Relay 支持 `--max-pending-per-ip 2`、`--pending-timeout 6s` 及多行 `--token-file` + `SIGHUP` 热轮换，怀疑 `relay_token` 泄露时可无缝平滑轮换。 |
| **T6: 手机浏览器跨站 / 同机恶意 App 借本地代理实现 PC RCE** | 手机 Chrome 访问恶意页或同机普通 App 扫描 `127.0.0.1` | 见 3.4：动态内存 `local_proxy_token` + 严格 `Origin` 校验 + `HttpOnly; SameSite=Strict` Cookie，阻断全部未授权本机与跨站访问。 |
| **T7: 恶意深链钓鱼覆盖配置** | 网页/消息/二维码诱导点击 `tailterm://pair?...` | 见 3.3：深链强制弹窗核对 Relay 域名与 `pc_fp` 并由用户显式确认；消费后清空 `intent.data`；拒绝非 `wss://`。 |
| **T8: 已授权手机或 XSS 越权调用 PC 本地管理接口** | 通过业务隧道发送任意 HTTP 请求 | 管理面独立监听于 `127.0.0.1:<admin_port>`（不挂载于业务 `mux`），且强制每次启动新生成的 `admin-token`（独立存于 `admin.json`），隧道在拓扑上完全不可达。 |
| **T9: 公网扫描 / Pre-Auth 内存耗尽 / 慢速连接 DoS** | 大量恶意 TCP/TLS 握手、超大 Header、垃圾 Nonce/IP 洪水 | TCP 层全局/单 IP 限流 + `MaxHeaderBytes=8KiB` + 先验签后入 Nonce 表且满表 Fail-Closed + IP 表不驱逐封禁项 + 静默 `404` + `Connection: close` + `GOMEMLIMIT=96MiB`。 |
| **T10: 敏感凭证泄露至日志 / CLI 历史 / 终端注入** | 读取诊断日志、PowerShell 历史或构造恶意设备名 | 诊断与日志脱敏覆盖 `code=`、`rt=`、`local_token=`、`relay_token`、`X-TT-Sig`、`admin-token`、`tskey-auth-`、`Bearer`；CLI 支持 `--relay-token-file` / 环境变量 `TAILTERM_RELAY_TOKEN`；所有展示型元数据清洗 `<0x20`/`0x7F` 防 ANSI 注入。 |

---

## 4. 协议规范与连接生命周期

### 4.1 边缘接入鉴权（Relay HTTP/WSS 握手）

当 Relay 启用 `relay_token`（自建默认启用；支持 `--token-file` 多行活跃 token 并存以平滑轮换；仅开源公共模式显式传 `--allow-anonymous` 启动期不可变标志可关闭）时，进入 `/v1/*` 的请求必须按以下**严格顺序**校验：
1. **路径与 Host 精确匹配**：仅 `/v1/pc`、`/v1/connect`、`/v1/data` 允许进入；且当配置了 `--public-host`（非回环监听强制要求）时，校验规范化后的 `r.Host == canonical(--public-host)`，任一不匹配直接静默 `404` + `Connection: close`（同时阻断按 IP 直扫与 Host 伪造）。
2. **字段格式强校验**：
   - `X-TT-Ts`：合法十进制整数，且 `|serverNow - ts| <= 60`（秒）。
   - `X-TT-Nonce`：严格 32 位小写 hex（`^[0-9a-f]{32}$`）。
   - `X-TT-Node`：严格 32 位小写 hex（`^[0-9a-f]{32}$`）。
   - `X-TT-Sig`：严格 64 位小写 hex（`^[0-9a-f]{64}$`）。
   - `/v1/data` 时 query `session`：严格 32 位小写 hex（`^[0-9a-f]{32}$`）；其他路径 `session_id = ""`。
3. **HMAC-SHA256 常量时间验签（先验签后入 Nonce 表！）**：
   ```text
   canonical = METHOD + "\n" + URL_PATH + "\n" + node_id + "\n" + session_id + "\n" + ts + "\n" + nonce
   ```
   遍历当前所有活跃 token，使用 `hmac.Equal(gotSigBytes, expectedSigBytes)` 校验，任一匹配即通过。
4. **Nonce 防重放表（120 秒滑动窗口，硬上限 10,000 条，满表 Fail-Closed）**：
   - 仅在步骤 3 验签通过后，查询并写入 Nonce 表；若已存在则判定重放，拒绝。
   - 若表容量达到 10,000 条：先清理已过期（`> 120s`）条目；若清理后仍满 10,000 条，执行 **Fail-Closed 直接返回 404**，绝不提前淘汰未过期 Nonce！
5. **统一静默响应**：任何一步失败，记源 IP 一次鉴权失败（连续 10 次触发 60 秒封禁），并返回：
   ```http
   HTTP/1.1 404 Not Found
   Connection: close
   Content-Length: 0
   ```

### 4.2 Relay 控制面与数据面协议

> **全端 WebSocket 铁律**：Relay、PC、Android 三端全部显式配置 **`CompressionMode: websocket.CompressionDisabled`**（禁止 `permessage-deflate` 对高熵 TLS 密文做无效压缩导致内存/CPU 放大）。

#### 1) PC 控制通道：`WSS /v1/pc`
1. **握手**：PC 带边缘鉴权 Header（`X-TT-Node: <node_id>`）发起 WSS 升级；控制面 `SetReadLimit(4096)`。
2. **域绑定挑战-响应注册（5 秒超时）**：
   - Relay 接受 WS 后立即发送：
     ```json
     {"type":"challenge","nonce":"<64hex>","server_ts":1735190000}
     ```
   - PC 校验 `nonce` 为严格 64 位小写 hex 且 `|localNow - server_ts| <= 300s`，随后构造**域绑定签名消息**：
     ```text
     msg = "tailterm-relay-reg-v1\n" + canonicalHost + "\n/v1/pc\n" + node_id + "\n" + nonce + "\n" + strconv.FormatInt(server_ts, 10)
     ```
     其中 `canonicalHost` 为连接目标 URL 的小写 host（默认 443 端口去 `:443`，非标准端口保留 `host:port`）。
     - **防 `Host` 伪造强约束**：生产/非回环地址监听时，Relay **启动期强制要求配置 `--public-host`**（未配置直接拒绝启动），并在边缘层校验 `canonical(r.Host) == canonical(--public-host)`，注册验签严格使用 `canonical(--public-host)`（永不信任攻击者伪造的 `r.Host`）；仅当 Relay 监听回环地址（如本地单元测试）且未配置 `--public-host` 时允许回退取规范化后的 `r.Host`。
   - PC 回复：
     ```json
     {"type":"register","node_id":"<32hex>","pub_key":"<base64_raw_32b>","sig":"<base64_64b>"}
     ```
   - Relay 严格校验：
     - `register.node_id == header_X_TT_Node`；
     - `len(pub_key) == 32` 且 `hex(SHA256(pub_key)[:16]) == node_id`；
     - `ed25519.Verify(pub_key, msg, sig) == true`。
   - **安全替换与防误删**：
     - 注册表加锁替换时，若存在旧控制连接 `oldConn`，向 `oldConn` 发送 Close `4001`（`replaced`）并关闭；
     - 任何控制连接退出时的 `defer unregister(nodeID, self)` **必须校验指针相等 `registry[nodeID] == self`** 才允许删除，杜绝误删新连接！
     - 若 PC 收到 Close `4001 replaced`，**不归零退避**，强制进入 `10s..30s` 退避并记录严重告警（防同私钥双 PC 互踢风暴）。
   - 注册成功回复：
     ```json
     {"type":"registered","node_id":"<32hex>","heartbeat_sec":25}
     ```
3. **单写者与统一应用层保活**：
   - Relay 为每个在线节点启动独立单写者 goroutine + 有界通道 `sendCh`（`cap = 16`，单次写超时 `5s`），保证 `coder/websocket` 写串行且慢连接绝不阻塞来电协程；`sendCh` 满时直接回绝来电 `busy`。
   - **统一心跳协议（消除二义性 & 兼容反代/CDN）**：控制面统一使用应用层 JSON：每 25 秒 PC 发送 `{"type":"ping","ts":<unix_ms>}`，Relay 立即回复 `{"type":"pong","ts":<unix_ms>}`；Relay 读超时 `75s`，PC 连续 2 次（`50s`）未收 `pong` 则主动断开重建。
4. **会话调度下发**：
   ```json
   {"type":"incoming","session_id":"<32hex>","purpose":"mux"}
   ```

#### 2) 手机数据通道（`WSS /v1/connect?purpose=mux|pair`）与 PC 数据通道（`WSS /v1/data?session=<id>`）
1. **原子配额与 Pending 槽位**：
   - Relay 在同一把 `stateMu` 锁下原子校验：
     - 目标 `node_id` 在线（否则发 `{"type":"error","code":"pc_offline"}` 并 Close `4004`）；
     - `node.active + node.pending < max_sessions_per_node`（默认 8）且 `node.pending < max_pending_per_node`（默认 4）；
     - `ipPending[clientIP] < max_pending_per_ip`（默认 2）；
     - `totalActive + totalPending < max_sessions`（默认 128）；
     - 超限发 `{"type":"error","code":"busy"}` 并 Close `4008`。
   - 原子分配 128-bit `session_id`（32 hex），递增 `pending` 计数，写入 `pendingMap[sessionID]`（含 `claimed bool` 所有权标志与 `6s` 超时定时器），向 PC `sendCh` 非阻塞投递 `incoming`（若 `sendCh` 满则立即回滚计数并回 `busy`）。
   - **重要约束**：Pending 等待期间，Relay **严禁**对 `mobileWS` 发起带可取消 Context 的 `Read`（防止取消 Context 毒化合法 `coder/websocket` 连接）；依靠 `6s` 超时定时器与 `--max-pending-per-ip 2` 快速回收。
2. **原子移交（Pending -> Active）**：
   - PC 收到 `incoming` 后，先获取本地并发拨号信号量（上限 8，满则直接丢弃/放弃防恶意 Relay 洪水），在 5 秒内拨出 `WSS /v1/data?session=<session_id>`（边缘签名绑定 `session_id` 与 `X-TT-Node`）。
   - Relay 在 `stateMu` 锁内原子校验 `pendingMap[sessionID]` 存在、`!p.claimed` 且 `p.nodeID == header_X_TT_Node`；标记 `p.claimed = true`、停止超时定时器、移出 `pendingMap`、将计数从 `pending` 原子转为 `active`（唯一所有权移交，绝不双关、绝不超额、绝不泄漏）。
3. **就绪切换与 1:1 流式裸字节桥接**：
   - Relay 向双端各发送一条控制文本帧：
     ```json
     {"type":"ready","session_id":"<32hex>"}
     ```
   - 收到 `ready` 后，三端停止 JSON 读取：
     - 设置 `ws.SetReadLimit(64 * 1024)`；
     - 使用长期生命周期的 `sessionCtx`（**绝不使用短超时 dialCtx！**）调用 `websocket.NetConn(sessionCtx, ws, websocket.MessageBinary)`，并封装 `chunkedConn` 确保任意单次 `Write(p)` 超过 `32 KiB` 时自动切片为 `<= 32 KiB` 帧写入（避免击穿对端 `64 KiB` 读限额）。
   - **流式转发与安全空闲超时（绝不误杀大文件下载）**：
     - Relay **严禁调用整帧缓冲的 `ws.Read()`**，仅通过流式 `NetConn` 双向 `copyLoop` + 全局 `sync.Pool` 复用 **`16 KiB` 缓冲** 转发字节。
     - 严禁对 `websocket.NetConn` 设置固定绝对 `SetDeadline`！改为每会话维护 `lastActive atomic.Int64`（初始为桥接开始时间），每次任一方向成功读取并写入 >0 字节即更新 `lastActive`；独立 watchdog 每 15 秒检查一次，仅当 `now - lastActive > idleTimeout (90s)` 时调用 `cancel(sessionCtx)` 优雅关闭双端；任一方向出错/EOF 也立即 `cancel(sessionCtx)` 并原子递减 `active` 计数。

### 4.3 内层协议细节

#### A. 配对协议（ALPN = `tailterm-pair/1`）
在 mTLS 握手成功后的加密流上，使用 **4 字节大端无符号长度前缀 + JSON**（单帧上限 8 KiB，整条连接硬读写总超时 10 秒）：
- **手机 -> PC**：
  ```json
  {
    "version": 1,
    "proof": "<64hex HMAC-SHA256(raw16(code), \"tailterm-pair-proof-v1\\0\"||cb||raw32(pc_fp)||raw32(device_fp))>",
    "device_name": "Pixel 9",
    "device_model": "Pixel 9",
    "app_version": "0.3.0"
  }
  ```
- **PC -> 手机（成功）**：
  ```json
  {
    "ok": true,
    "device_id": "dev_a1b2c3d4",
    "pc_name": "WORKSTATION-WIN",
    "device_fp": "<64hex>"
  }
  ```
- **PC -> 手机（失败）**：
  ```json
  {
    "ok": false,
    "error_code": "invalid_code | expired | locked | no_active_pairing",
    "message": "配对码无效或已过期"
  }
  ```
- **元数据清洗**：双端对 `device_name`、`device_model`、`app_version`、`pc_name` 严格剔除 `< 0x20` 与 `0x7F` 控制字符并截断至 ≤ 64 rune，杜绝 ANSI 终端转义注入。
- **主键去重（Upsert）**：`authorized_devices.json` 严格以 **`device_fp`** 为唯一主键。同一手机重复配对或吊销后再配对时执行原地 upsert（更新 `device_id`、`revoked=false`、`paired_at`、`device_name`），彻底消除同指纹多条冲突记录。

#### B. 业务多路复用协议（ALPN = `tailterm-mux/1`）
- **Android 侧**：`yamux.Client(tlsConn, cfg)`；**PC 侧**：`yamux.Server(tlsConn, cfg)`。
- **统一 `yamux.Config` 参数**：
  - `AcceptBacklog: 64`
  - `EnableKeepAlive: true`
  - `KeepAliveInterval: 20 * time.Second`
  - `ConnectionWriteTimeout: 15 * time.Second`
  - `MaxStreamWindowSize: 512 * 1024`（512 KiB 每流独立滑动窗口）
  - `StreamOpenTimeout: 15 * time.Second`
  - `StreamCloseTimeout: 30 * time.Second`
  - `LogOutput: io.Discard`
- **PC 侧会话上限与吊销原子一致性（消除 TOCTOU）**：
  - PC 侧全局 `authMu` 同时保护白名单表与 `activeSessions map[string]map[*activeRelaySession]struct{}`（以 `device_fp` 为键）。
  - 限制 PC 侧全局最大活跃 `yamux.Session` 为 `16`，单 `device_fp` 最多保留 **`2`** 条活跃会话（超限时关闭最旧会话，快速释放切网残留槽位）。
  - **原子复检登记**：`yamux.Server` 创建完成后，立即进入 `authMu.Lock()` 二次复检 `!isRevokedLocked(deviceFP)`；若已吊销直接关闭 `yamux.Session` + `tlsConn` + `outerWS` 退出，绝不进入 `AcceptStream`！
  - **吊销即时踢断**：`RevokeDevice` 在同一把 `authMu.Lock()` 内标 `revoked=true`、原子写盘、摘除该 `device_fp` 下所有 `activeRelaySession`，解锁后立即关闭每个会话的 `yamux.Session` + `tlsConn` + `outerWS`，确保已升级 `/ws` 终端和进行中的 HTTP 206 下载在毫秒级强制切断。

#### C. PC 端请求路由、`chanListener` 与 `http.Server` 安全配置
- **防关闭 Panic 的 `chanListener`**：内部使用 `connCh chan net.Conn` + 独立 `done chan struct{}` + `sync.Once`；`Enqueue(conn)` 通过 `select { case connCh <- conn: ... case <-done: conn.Close() }` 投递，`Close()` 仅关闭 `done`（绝不关闭 `connCh`），彻底避免并发 `send on closed channel` panic。
- **专用 `relayHttpSrv` 超时配置**：
  - 仅配置 `ReadHeaderTimeout: 10 * time.Second`、`MaxHeaderBytes: 64 * 1024`；
  - **严禁配置全局 `ReadTimeout` / `WriteTimeout`**（否则强杀长连接 WebSocket 与大文件 206 下载）；
  - 同时在 `ws.go` 的 `upgradeWebSocket` 执行 `hj.Hijack()` 后显式调用 `conn.SetDeadline(time.Time{})` 清除任何潜在截止时间。
- **`checkAuth(w, r)` 集成**：
  1. 若 `r.Context()` 携带由 `relayHttpSrv.ConnContext` 注入的 `relayDevice`：在 `authMu` 下复检该 `deviceFP` 当前未吊销 + `isSameOrigin(r)`，放行。
  2. 否则回落原有逻辑：`isTrustedRemote(r.RemoteAddr)` + `isSameOrigin(r)` +（非 `--no-auth` 时校验 web-token）。
- **本机管理面严格隔离（`adminServer`）**：
  - 监听于独立 `127.0.0.1:0`（不挂载在业务 `mux`），仅设 `ReadHeaderTimeout: 5s`。
  - 每次 `wt-mirror web` 启动通过 CSPRNG 生成全新 256-bit `admin_token`，单独写入 `<stateRootDir>/admin.json`（含 `pid`、`addr`、`token`，**不混入 `web.json`**），且无论是否 `--no-auth` 均强制校验 `Authorization: Bearer <admin_token>`（常量时间比较）。
- **单写者、统一文件锁与 Windows 原子写规范**：
  - 当 `wt-mirror web` 在线时，CLI 的 `pair` / `devices revoke` / `relay config` **唯一**通过 `adminServer` API 执行，由 `web` 进程串行加锁更新内存与落盘。
  - 仅当 `web` 进程离线时 CLI 才直接修改文件；且无论是 `wt-mirror web`（启动加载与运行期落盘）还是离线 CLI（读写），**所有对 `authorized_devices.json` / `relay-config.json` 的磁盘访问均统一获取同一 OS 级锁文件 `<stateRootDir>/relay-store.lock`**（Windows `windows.LockFileEx` / Unix `flock`），彻底消除进程刚启动与离线 CLI 重叠的窗口竞态。
  - 原子落盘步骤：持文件锁 → 同目录创建临时文件 → 写入 → `f.Sync()` → `f.Close()` → Windows 使用 `windows.MoveFileEx(tmp, dst, MOVEFILE_REPLACE_EXISTING|MOVEFILE_WRITE_THROUGH)`（遇 `ERROR_ACCESS_DENIED` / `ERROR_SHARING_VIOLATION` 重试 5 次 × 20ms）；Unix 使用 `os.Rename`。

---

## 5. 边缘防滥用与小内存保护设计（适配小内存 VPS）

面向低配云服务器（如 512 MiB~1 GiB 内存、无 Swap 的 Linux VPS），需严防 Pre-Auth 与运行时 OOM：

1. **进程与内核级内存护栏**：
   - systemd 配置 `Environment="GOMEMLIMIT=96MiB"`、`Environment="GOGC=50"`、`MemoryMax=160M`、`MemoryHigh=128M`、`LimitNOFILE=8192`。
2. **Pre-Auth TCP / TLS 握手层硬上限（兼容反代模式）**：
   - 在 `net.Listener` 外封装 `limitedListener`：全局最大并发 TCP 连接 `--max-tcp-conns 512`，单源 IP 最大并发 TCP 连接 `--max-tcp-per-ip 16`；超限在 Accept 后立即关闭连接，**绝不进入 TLS 握手与 HTTP 解析**。
   - **反代模式豁免**：若直连 `conn.RemoteAddr()` 命中 `--trusted-proxy-cidrs`（如模式 2 的 `127.0.0.1/32`），则豁免 TCP 层的 `--max-tcp-per-ip` 计数（仍受全局 `--max-tcp-conns 512` 约束），由 HTTP 边缘层在解析真实源 IP 后执行单 IP 限流与并发/Pending 上限，避免本机反代被误卡死在 16 条连接。
   - `http.Server` 强制设置 `MaxHeaderBytes: 8 * 1024`（8 KiB，而非 Go 默认 1 MiB）、`ReadHeaderTimeout: 5s`、`IdleTimeout: 30s`。
3. **小内存默认连接与缓冲配额（均支持 CLI 配置）**：
   - `--max-nodes 64`：最大同时在线 PC 节点数。
   - `--max-sessions 128`：全局最大并发数据桥接会话数（含 Pending + Active）。
   - `--max-sessions-per-node 8`：单 PC 节点最大并发数据会话数（含 Pending + Active）。
   - `--max-pending-per-node 4`、`--max-pending-per-ip 2`、`--pending-timeout 6s`。
   - `--idle-timeout 90s`（Watchdog 活跃刷新模式）。
   - 数据面 `sync.Pool` 复用 **`16 KiB`** 缓冲（精确匹配 TLS 1.3 最大 16 KiB Record，128 会话峰值缓冲仅 ~4 MiB）。
4. **单 IP 限流、封禁保护与可信代理 IP 提取**：
   - 令牌桶默认速率 `15 req/s`、突发 `30`；连续 10 次鉴权失败触发 60 秒临时封禁（直接返回空体 `404` + `Connection: close`）。
   - IP 表硬上限 10,000 条：满表时**仅驱逐未封禁的最久空闲桶，绝不提前驱逐处于 60 秒封禁期内的 IP**；全满时降级走全局保护令牌桶。
   - 源 IP 提取规范：
     - 默认 `--trusted-proxy-cidrs=""`：直接取 `r.RemoteAddr`（忽略一切 `X-Forwarded-For` / `CF-Connecting-IP`）。
     - 若配置 `--trusted-proxy-cidrs`（如 `127.0.0.1/32`）：
       - 仅当直连 `r.RemoteAddr` 命中 `--trusted-proxy-cidrs` 时才解析代理头；
       - 常规反代模式：取 `X-Forwarded-For` **最右端首个不在可信代理 CIDR 内的 IP**；
       - 显式配置 `--client-ip-header CF-Connecting-IP`（Cloudflare Tunnel 模式）：仅读取 `CF-Connecting-IP`。

---

## 6. 断网、切网与前后台生命周期重连策略

### 6.1 PC 端（`wt-mirror web`）生命周期与重连策略
1. **运行期动态冷启动**：
   - `wt-mirror web` 启动时若存在 `relay-config.json` 且 `enabled: true` 则自动拉起 `RelayClient`；若尚未配置，后续执行 `wt-mirror pair --relay --relay-url ...` 时通过 `/admin/relay/pair/start`（或 `/admin/relay/reload`）在运行中的 `web` 进程内**动态初始化并拉起 `RelayClient`**，等待控制面完成注册（超时 10s）后再生成返回配对 URI，消除冷启动 `pc_offline`。
2. **控制 WSS 守护与 Windows 休眠恢复**：
   - 断线重连采用 **指数退避 + ±25% 随机抖动**：`1s → 2s → 4s → 8s → 15s → 30s`；稳定在线 > 60s 后退避重置为 `1s`（收到 `4001 replaced` 例外，维持 `10s..30s`）。
   - 每 25s 发 JSON `ping`；**Windows 休眠唤醒检测强制使用剥离单调时钟的墙钟差值**：
     ```go
     if now.Round(0).Sub(prevWall.Round(0)) > 45*time.Second { ... }
     ```
     （规避 Windows 下 Go 单调时钟在休眠期间停摆导致 `time.Since` 失效的陷阱！），检测到休眠唤醒后立即探测控制 WSS，失败则 0 退避重建。
3. **优雅停机**：
   - `wt-mirror web` 监听 `os.Interrupt`/`syscall.SIGTERM` 并提供 `/admin/shutdown`；`web-daemon stop` 优先调用 `/admin/shutdown` 优雅发送控制面 WS Close、关闭所有活跃会话并清理 `web.json` 与 `admin.json`，超时 2s 后再降级 `TerminateProcess`。

### 6.2 Android 端（`tsnet-bridge` + Kotlin）并发与切网策略
1. **严格锁分级（彻底杜绝 UI 主线程 ANR）**：
   - `bridgeMu` **仅**用于保护内存状态快照 `bridgeStatus`、当前引擎指针与递增版本号 `engineGen uint64`，**严禁持锁执行任何网络 I/O、`Shutdown` 或 `Close`**（先在锁内摘除引用，解锁后再关闭资源）。
   - `relay_pair` 在独立可取消的后台上下文中执行，绝不阻塞 `nativeStatusJson()` 轮询，也允许用户在配对中随时取消或切换模式。
   - **跨模式防状态污染**：每次启动新引擎递增 `engineGen`；所有异步回调（`tsnet` watcher、`relay` 维护循环）更新 `bridgeStatus` 前必须校验 `gen == currentGen`，否则直接丢弃。
2. **`RelayTunnelManager` Single-Flight 重连协调器**：
   - 维护 `currentSession *yamux.Session`、`sessionEpoch uint64` 与唤醒广播通道 `stateChanged chan struct{}`。
   - 多个并发 `DialContext`（首页 API、`DiagSyncAgent`、聊天 WS、2 路 206 下载）同时触发 `OpenStream(ctx)` 时：
     - 若 `currentSession` 健康直接开流；
     - 若断连，通过 single-flight 合并为**单次**后台重连，等待方按 `sessionEpoch` 挂起等待（最多 `min(ctx deadline, 6s)`）；
     - 若重连进入确定性失败态（`revoked` / `pc_offline` / `error`），立即关闭/替换 `stateChanged` 广播唤醒全部等待方快速返回具体错误，绝不白等 6s！
     - 每次成功切换新 `yamux.Session` 时，立即调用 `transport.CloseIdleConnections()` 清除旧死流，避免非幂等 POST 复用到已断开的流报 `EOF`。
   - `ReverseProxy.ErrorHandler` 中显式忽略 `errors.Is(e, context.Canceled)`（如用户主动暂停下载或退出页面），不误触发 `pokeNetwork`。
3. **Android 切网（Wi-Fi ↔ 5G）后缘恢复与防吞事件**：
   - `TsnetBridge.registerNetworkWatcher` 区分 `onLost` 与 `onAvailable`/`onLinkPropertiesChanged`：
     - `onLost` 仅记录日志，**绝不消耗 `onAvailable` 的防抖窗口**！
     - `onAvailable` / `onLinkPropertiesChanged`（带新网络标识）立即触发 `nativeNotifyNetworkChange(reason="available")`，仅对连续同源恢复事件做 1.5s 防抖合并，确保 Wi-Fi→5G 切网瞬间立刻执行 `relayPokeNetwork()`（清闲连接 + 2s `yamux.Ping()` 探测 → 失败则 0 退避热重连）。
4. **明确状态呈现（含吊销置顶告警）**：
   - `state` 取值：`stopped | starting | pairing | needs_login | running | pc_offline | revoked | error`。
   - `revoked` 时停止高频重连（改为静默等待用户重新配对），且 `MainActivity` **无论 `lastLoadedOk` 是否为 true**，均在顶部醒目展示吊销告警横幅与「重新配对」按钮。

---

## 7. 三端模块与接口清单

### 7.1 共享协议逻辑与跨端向量校验
`wt-mirror` 与 `agy-chat-android/tsnet-bridge` 各自维护独立 Go module（避免远端构建机同步跨仓库相对路径失败）：
- `server/internal/relayproto/`：边缘 HMAC 签名/验签、Ed25519 身份与 SPKI 指纹、域绑定注册签名、`proof` 信道绑定、length-prefixed JSON、分片 WS `NetConn`、元数据清洗。
- `android/tsnet-bridge/relay_proto.go`：同构精简实现，通过固定测试向量单元测试确保与 `internal/relayproto` 逐字节一致。

### 7.2 中转服务端：`server/cmd/tailterm-relay`
| 文件 | 职责 |
|---|---|
| `cmd/tailterm-relay/main.go` | CLI 参数解析（非回环监听强制要求 `--public-host`）、TLS 证书 `atomic.Pointer[tls.Certificate]` + `GetCertificate`（`SIGHUP` 热重载，失败保留旧证书并日志告警 + 2s 重试）、`SIGHUP` 热重载多行 `--token-file`（忽略空行与 `#` 注释，要求至少 1 条长度 ≥ 16 字符的有效 token，否则保留旧列表且绝不降级为匿名模式；`--allow-anonymous` 为启动期不可变标志）、优雅启停 |
| `cmd/tailterm-relay/server.go` | `limitedListener`（TCP 级全局/单 IP 限流）、可信代理 IP 解析、先验签后入表的 Fail-Closed Nonce 去重、IP 令牌桶与封禁保护、`/v1/pc` 单写者与域绑定 Ed25519 注册、`/v1/connect` & `/v1/data` 原子配额与 1:1 `16 KiB` 流式桥接 + Watchdog 空闲超时 |
| `cmd/tailterm-relay/server_test.go` | 单元测试：静默 404 + `Connection: close`、先验签后入表与满表 Fail-Closed、多行 token 轮换、域绑定防反射、指针相等防误删、并发配额原子性、大流不触发 90s 误杀、空闲超时回收与无泄漏 |

### 7.3 PC 端：`server/`
| 文件 | 职责 |
|---|---|
| `relay_identity.go` | Ed25519 身份（`NotBefore-24h` + 128-bit SerialNumber）、`pc_fp`/`node_id`、OS 文件锁 + Windows `MoveFileExW` 原子落盘、`authorized_devices.json`（以 `device_fp` 为主键）与 `relay-config.json` 读写 |
| `relay_client.go` | 控制 WSS 守护（JSON ping/pong + 墙钟休眠检测 + `4001` 防风暴退避）、并发拨号信号量（8）、内层 TLS 1.3 mTLS（禁用 Tickets + ALPN 严格隔离）、配对状态机（并发上限 2 + 信道绑定 proof）、`yamux.Server`、`authMu` 原子复检与吊销毫秒级踢断、防 panic `chanListener` |
| `relay_admin.go` | 独立 `127.0.0.1:0` 管理服务 + 每次启动新 `admin_token`（存 `admin.json`），提供 `/admin/relay/status`、`/admin/relay/pair/start`（支持冷启动拉起并等待注册）、`/admin/relay/pair/status`、`/admin/relay/devices`、`/admin/relay/devices/revoke`、`/admin/relay/reload`、`/admin/shutdown` |
| `relay_cli.go` | `pair --relay`（支持 `--relay-url`、`--relay-token-file`、环境变量 `TAILTERM_RELAY_TOKEN`、交互输入、`--ttl`、`--wait`、`--json`）、`devices list [--json]`、`devices revoke <id>`、`relay config|status` |
| `main.go` / `pair.go` / `web.go` / `ws.go` | 注册子命令；`web.go` 集成 `adminServer`、优雅停机、`relayHttpSrv`（`ReadHeaderTimeout: 10s`，无全局 Read/WriteTimeout）与 `checkAuth`；`ws.go` `Hijack()` 后显式清零 deadline |
| `relay_e2e_test.go` | 全链路端到端 Go 集成测试与安全对抗测试矩阵（见第 10 节） |

### 7.4 Android 端：`android/`
| 文件 | 职责 |
|---|---|
| `tsnet-bridge/relay_proto.go` | 边缘 HMAC、Ed25519 设备身份（`noBackupFilesDir`）、信道绑定 `proof`、分片 WS `NetConn`、元数据清洗 |
| `tsnet-bridge/relay_client.go` | `RelayTunnelManager`（single-flight 重连、`sessionEpoch`、`CloseIdleConnections`、切网 Ping 探测与 0 退避热重连、独立可取消 `relay_pair`） |
| `tsnet-bridge/bridge.go` | 统一引擎生命周期（无锁 I/O 关闭、`engineGen` 隔离）、**`localAuthMiddleware`（动态 `local_proxy_token` + 严格 `Origin` + `HttpOnly; SameSite=Strict` Cookie + 精细剥离 `tt_local_token` 保留其他 Cookie）**、扩展 `statusSnapshot`（含 `mode`, `relay_url`, `node_id`, `device_id`, `device_fp`, `pc_fp`, `rtt_ms`，**绝不包含 `local_proxy_token`**）、导出 `relay_start` / `relay_pair` / `relay_reset_identity` / `relay_notify_network` / `local_proxy_token` |
| `tsnet-bridge/jni_android.c` | 新增 JNI 桥接 `nativeStartRelay` / `nativePairRelay` / `nativeResetRelayIdentity` / `nativeLocalProxyToken`；所有返回 UTF-8 文本的 JNI 方法采用 **`jbyteArray` 标准 UTF-8 字节数组**（彻底避免 ART `NewStringUTF` 在 4 字节 Emoji/非 BMP 字符上的原生崩溃！） |
| `tsnet/TsnetBridge.kt` | 对应 `external fun`（`ByteArray` -> `String(bytes, Charsets.UTF_8)`）、`TsnetStatus` 扩展字段（不含 `local_proxy_token`）、改造 `NetworkCallback`（`onLost` 不吞 `onAvailable`） |
| `AndroidManifest.xml` | 显式设置 `android:allowBackup="false"` |
| `AgyChatApp.kt` | 三模式 `ConnectionMode`（`RELAY`/`TSNET`/`DIRECT`）、统一 `usesLocalTunnel()`、老配置无痛迁移、`relay_token` 独立存于 `noBackupFilesDir`、`parsePairUri` 强校验 `wss://`、统一暴露内存态 `getLocalProxyToken()` 与 `LocalProxyAuthInterceptor`（仅 `usesLocalTunnel() && host==127.0.0.1 && port==currentProxyPort` 注入） |
| `data/AgyApiClient.kt` | `client` 与 `downloadClient` 统一挂载 `LocalProxyAuthInterceptor`（覆盖 REST API、WebSocket、直接下载） |
| `TerminalActivity.kt` | 适配 `usesLocalTunnel()`；WebView 仅在 `usesLocalTunnel()` 且指向 `127.0.0.1:<currentProxyPort>` 时附加 `local_token` query（经 302 转 `HttpOnly; SameSite=Strict` Cookie）；状态文案适配三模式 |
| `data/DownloadTaskStore.kt` | 独立 `OkHttpClient` 挂载公共 `LocalProxyAuthInterceptor`（确保 HTTP 206 断点续传后台下载通过本地鉴权代理），并适配 `usesLocalTunnel()` 与三模式错误提示 |
| `MainActivity.kt` | 深链弹窗二次确认 + 清 `intent.data`；三模式状态胶囊；`revoked` 置顶告警卡片（不受 `lastLoadedOk` 遮挡）；连接设置三模式单选切换 + 一键粘贴配对 |
| `data/DiagLogStore.kt` | 诊断报告适配三模式，脱敏正则覆盖 `code=`、`rt=`、`local_token=`、`X-TailTerm-Local-Token`、`X-TT-Sig`、`relay_token` 等 |
| `app/build.gradle.kts` | 升级 `versionName = "0.2.11"`、`versionCode = 22` |

---

## 8. 向后兼容与配置迁移

1. **Android 配置无痛迁移**：
   - 新增 `KEY_CONN_MODE = "connection_mode"`（`"relay" | "tsnet" | "direct"`）。
   - 老版本升级（`KEY_CONN_MODE` 缺失）自动依据旧 `KEY_USE_TSNET` 映射为 `"tsnet"` 或 `"direct"`，保留全部既有配置与 `tsnet-state`。
2. **配对 URI 兼容**：
   - 旧格式 `tailterm://pair?addr=...` → 弹窗确认后导入 `TSNET`/`DIRECT`。
   - 新格式 `tailterm://pair?v=1&mode=relay&...` → 弹窗核对 `pc_fp` 与 Relay 域名，确认后切换 `RELAY` 并执行一次性公钥配对。
3. **PC 端平滑升级**：
   - 保持 `wt-mirror web --no-auth --bind 127.0.0.1` 计划任务完全兼容；未配置 Relay 时零额外网络行为。
   - 更新本机 `%LOCALAPPDATA%\iFlyTerm\iflyterm.exe` 时仅停止 Web 守护进程（不杀活跃终端标签），先将旧文件改名再拷入新文件，随后通过计划任务重启。

---

## 9. 自建公网中转（VPS）部署方案

### 9.1 推荐部署模式
1. **模式 1（首选：直连 TLS，最低延迟）**：
   - 域名：`relay.example.com`（DNS A 记录指向你的公网服务器，如 `203.0.113.10`，直连模式无需 CDN 代理）。
   - 证书：使用 Let's Encrypt 签发证书到 `/etc/tailterm-relay/certs/`，续期后向 `tailterm-relay` 发 `SIGHUP` 热重载（`atomic.Pointer` 失败保旧证书）。
   - systemd 低权用户 `tailterm` + `AmbientCapabilities=CAP_NET_BIND_SERVICE` + `GOMEMLIMIT=96MiB` + `MemoryMax=160M`。
   - 云防火墙放行对应监听端口（如 TCP `443` 或自定义端口如 `18445`）。
2. **模式 2（备选：反代 / Cloudflare Tunnel）**：
   - `tailterm-relay` 监听 `127.0.0.1:18445 --public-host relay.example.com --trusted-proxy-cidrs 127.0.0.1/32 --client-ip-header CF-Connecting-IP`，前接 Caddy/Nginx/`cloudflared` 终结 443；`limitedListener` 对 `127.0.0.1` 自动豁免 TCP 层单 IP 16 连接限制。

### 9.2 部署文件清单（`server/deploy/relay/`）
- `tailterm-relay.service`（低权最小权限 systemd 单元）
- `install-relay.sh`（Debian/Ubuntu 一键部署脚本，自动生成高熵多行格式 `relay.token`、创建 `tailterm` 用户、配置服务）

---

## 10. 端到端测试与安全验证计划

### 10.1 自动化测试矩阵（CI / 本地 `go test`）
1. **Relay 服务端测试（`cmd/tailterm-relay/server_test.go`）**：
   - 边缘静默 `404` + `Connection: close`（缺失/错签/超时/重放/未知路径）。
   - 先验签后入 Nonce 表 + 满表 Fail-Closed；IP 令牌桶限流与 60s 封禁保护不被驱逐。
   - 多行 `relay.token` 平滑轮换与 `SIGHUP` 热重载；证书重载失败保留旧证书。
   - 域绑定 Ed25519 注册（含跨主机名反射拦截、`X-TT-Node` 不一致拒绝、旧连接替换防误删）。
   - 并发配额原子性、大流持续传输不触发空闲误杀、真正空闲超时回收、无 goroutine 泄漏。
2. **全链路集成与安全对抗测试（`relay_e2e_test.go`）**：
   - 完整配对（`tailterm-pair/1` + 信道绑定 `proof`）→ 正式业务隧道（`tailterm-mux/1` + `yamux`）→ HTTP API、WebSocket 双向通信、HTTP 206 Range 大文件分段下载（SHA-256 校验）。
   - 重放已消费 `pair_code` 拒绝；错误 `proof` 达 5 次锁定销毁；同一 `device_fp` 重配 Upsert 无冲突。
   - 模拟恶意 Relay 发动 MITM（替换 PC 证书）→ Phone 钉扎 `pc_fp` 失败立即断连，绝不发送 `PairReq`。
   - 未授权设备证书连 `tailterm-mux/1` → TLS 握手层直接拒绝；TLS Session Resumption 禁用验证。
   - 吊销实时踢断 + TOCTOU 验证：`RevokeDevice` 后正在进行的 WebSocket 与 HTTP 流立即中断，随后重连在 TLS 握手层被拒。
   - 本地管理面隔离验证：业务隧道访问管理路径不可达；无 `admin_token` 访问 `adminServer` 返回 401。
   - 断网重连恢复与冷启动动态拉起验证。
3. **Android 侧 Go 测试（`tsnet-bridge/relay_test.go`）**：
   - 与 `internal/relayproto` 跨端测试向量逐字节一致校验。
   - `localAuthMiddleware` 安全单测：非法 `Origin` 返 403、缺失/错 `local_proxy_token` 返 401、正确 Header / Cookie / `GET /?local_token=` 302 种 HttpOnly Cookie 放行且精细剥离 `tt_local_token` 保留其他业务 Cookie；覆盖 `AgyApiClient` 与 `DownloadTaskStore`（HTTP 206）全入口。
   - `RelayTunnelManager` 并发 `DialContext` single-flight 合并与 `revoked`/`pc_offline` 快速唤醒验证。

### 10.2 Android 编译与产物验收
1. 使用 Android NDK 交叉编译 `arm64-v8a` `libtsnetbridge.so`（含 16KB 页对齐 `-Wl,-z,max-page-size=16384`）并验证导出符号。
2. 通过 GitHub Actions / Gradle 编译 `assembleRelease`（开启 R8 混淆压缩与正式 Release Keystore 签名），并通过 `apksigner verify` 校验签名完整性。

---

## 11. 评审修订日志

### 第 1 轮评审修订（v1.0-draft -> v1.1）
独立安全与系统架构评审子代理共提出 **6 项 P0、8 项 P1、4 项 P2**，已**全部逐条采纳并闭环修订**：

| 编号 | 级别 | 问题摘要 | 本轮闭环修订 |
|---|---|---|---|
| P0-1 | P0 | Android 本地回环反代无鉴权且无条件删 `Origin`，存在跨站浏览器/同机恶意 App 致 PC RCE | 新增第 3.4 节：每次启动生成内存 128-bit `local_proxy_token`，前置 `localAuthMiddleware` 强校验 `Origin` 与凭证（Header / `HttpOnly; SameSite=Strict` Cookie / 302 剥离 query），校验通过后才剥离敏感头；覆盖 OkHttp 与 WebView 全入口 |
| P0-2 | P0 | `allowBackup="true"` 致设备私钥与 `relay_token` 遭云备份/ADB 导出 | 修订 3.1/7.4：`AndroidManifest.xml` 显式设 `allowBackup="false"`，设备私钥与 `relay_token` 全部迁入 `context.noBackupFilesDir`，不落 SharedPreferences |
| P0-3 | P0 | `tailterm://pair` 深链无确认易钓鱼劫持，且未清 `intent.data` 致重建重放 | 修订 3.3/7.4：深链强制模态弹窗核对 Relay 域名与 `pc_fp` 并由用户显式确认；处理前清 `intent.data = null`；强校验仅允许 `wss://` |
| P0-4 | P0 | 吊销 TOCTOU 竞态、多进程写反吊销与 Windows `os.Rename` 共享冲突 | 修订 4.3B/4.3C：在线严格单写者经 `adminServer`、离线加 OS 锁文件；`authMu` 同时保护白名单与按 `device_fp` 索引的活跃会话并做握手后原子复检；Windows 用 `MoveFileExW(REPLACE_EXISTING\|WRITE_THROUGH)` 带重试 |
| P0-5 | P0 | 控制面 Ed25519 注册缺域绑定（跨 Relay 反射）与 `X-TT-Node` 绑定；内层 TLS 未禁 Session Tickets | 修订 3.2/4.2.1：注册签名绑定 `canonicalHost + /v1/pc + node_id + nonce(64hex) + server_ts(±300s)` 且强校验 `register.node_id == X-TT-Node`；内层 TLS 禁用 `SessionTicketsDisabled` / `ClientSessionCache=nil` 并断言 `!cs.DidResume` |
| P0-6 | P0 | `coder/websocket` 整帧/压缩内存放大、固定 deadline 误杀 90s 大文件下载、Pending Read 毒化 | 修订 4.2：三端禁用 WS 压缩；数据面流式 `NetConn` + `16 KiB` Pool + `32 KiB` 分片写 + `64 KiB` ReadLimit；`atomic.Int64` 活跃时间戳 + 15s Watchdog 替代固定 deadline；禁止 Pending 阶段可取消 `Read` |
| P1-1 | P1 | 701 MiB ECS 缺 Pre-Auth TCP/TLS 限流与 `MaxHeaderBytes` | 修订 5.2/5.3：增 `limitedListener`（全局 512 / 单 IP 16）、`MaxHeaderBytes=8KiB`、404 带 `Connection: close`，收紧默认配额（64 节点 / 128 会话 / `16 KiB` 缓冲） |
| P1-2 | P1 | Nonce 表顺序/淘汰安全漏洞与 XFF 取源误区 | 修订 4.1/5.4：明确先格式+时间+`hmac.Equal` 验签再入 Nonce 表且满表 Fail-Closed；IP 表不驱逐封禁项；明确 XFF 最右端非可信代理 IP 与 `CF-Connecting-IP` 规则 |
| P1-3 | P1 | 吊销设备滥用 `relay_token` 占坑与无平滑轮换 | 修订 3.5(T5)/4.1/5.3：`--token-file` 支持多行活跃 token + `SIGHUP` 热轮换；增 `--max-pending-per-ip 2` 与 `--pending-timeout 6s` |
| P1-4 | P1 | 控制面替换误删、并发写不安全、配额穿透与 PC 缺反恶意 Relay `incoming` 护栏 | 修订 4.2.1/4.2.2/4.3B：指针相等防误删、`4001` 防风暴退避、节点单写者 `cap 16`、锁内原子校验 `active+pending` 与 `claimed` 所有权移交、PC 并发拨号信号量 8 与单设备上限 2 会话 |
| P1-5 | P1 | 配对窗口 5s 锁死 DoS 与同 `device_fp` 重复配对冲突 | 修订 4.3A：`authorized_devices.json` 以 `device_fp` 为唯一主键原地 Upsert；并发配对连接上限 2、新配对原子替换旧会话、锁定即通知 `--wait` CLI |
| P1-6 | P1 | Android JNI 持锁 ANR、`onLost` 吞 `onAvailable`、并发 `DialContext` 雪崩与跨模式状态覆写 | 修订 6.2：`bridgeMu` 绝不持锁做 I/O、`relay_pair` 独立可取消、`engineGen` 隔离；`onLost` 不占 `onAvailable` 防抖；`RelayTunnelManager` single-flight + `sessionEpoch` + 快速错误唤醒 + `CloseIdleConnections` + 忽略 `context.Canceled` |
| P1-7 | P1 | Windows 单调时钟休眠陷阱、冷启动死锁、停机不优雅、`chanListener` panic、`admin-token` 隔离 | 修订 4.3C/6.1：墙钟差 `Round(0)` 检休眠；`/admin/relay/pair/start` 动态冷启动并等注册；`admin.json` 独立每次新 token；`/admin/shutdown` 优雅停机；`ws.go` Hijack 清 deadline；`chanListener` 独立 `done` 防 panic |
| P1-8 | P1 | Android 多文件硬编码 `isEmbeddedTsnetEnabled()` 与 `revoked` 提示易被遮挡 | 修订 6.2/7.4：统一抽象 `usesLocalTunnel()`，纳入 `TerminalActivity.kt`/`DownloadTaskStore.kt`/`AgyApiClient.kt`；`revoked` 无论 `lastLoadedOk` 均置顶告警 |
| P2-1 | P2 | 时序图与 4.3A 矛盾、`proof` 编码歧义、元数据 ANSI 注入 | 统一时序图与 4.3A，精确定义 `raw16/raw32` 字节拼接 `proof`，双端清洗 `<0x20`/`0x7F` 控制字符 |
| P2-2 | P2 | JNI `NewStringUTF` 遇 4 字节 UTF-8 Emoji 触发 ART 崩溃 | 修订 7.4：所有返回 UTF-8 文本的 JNI 接口改用 `jbyteArray` 标准 UTF-8 字节数组 |
| P2-3 | P2 | 控制面心跳协议二义性与 CDN/反代兼容性 | 修订 4.2.1：统一规定应用层 JSON `ping`/`pong` |
| P2-4 | P2 | 证书热重载保底、CLI token 历史泄露、上游 `Host`、自签证书时钟容错 | 修订 3.1/3.4/7.2/7.3：`atomic.Pointer` 重载保底、CLI 优先 token-file/环境变量、上游 Host `tailterm.relay.local`、自签证书 `NotBefore-24h` + 128-bit SerialNumber |

### 第 2 轮评审修订（v1.1 -> v1.2）
第 2 轮独立复审确认 **0 项 P0**，新发现 **3 项 P1、3 项 P2**，已**全部逐条采纳并闭环修订**：

| 编号 | 级别 | 问题摘要 | 本轮闭环修订 |
|---|---|---|---|
| P1-R2-1 | P1 | `limitedListener` 的 `--max-tcp-per-ip 16` 在模式 2 本机反代下把所有连接误卡死在 16 条 | 修订 5.2/9.2：直连命中 `--trusted-proxy-cidrs` 时豁免 TCP 层 `--max-tcp-per-ip`（保留全局 `--max-tcp-conns 512`），按真实源 IP 的限流交由 HTTP 边缘层处理 |
| P1-R2-2 | P1 | 控制面 `canonicalHost` 回退使用未校验 `r.Host` 可被伪造绕过反射防护 | 修订 4.1/4.2.1/7.2/9.2：非回环监听启动期强制要求 `--public-host`，边缘层强校验 `canonical(r.Host) == canonical(--public-host)`（不匹配静默 404），注册验签严格使用 `canonical(--public-host)`；仅回环测试允许回退 `r.Host` |
| P1-R2-3 | P1 | `DownloadTaskStore.kt` 持有独立 `OkHttpClient` 漏挂本地令牌拦截器致 206 下载全 401 | 修订 3.4/7.4/10.1：抽离公共 `LocalProxyAuthInterceptor` 同时挂载至 `AgyApiClient.client`、`AgyApiClient.downloadClient` 与 `DownloadTaskStore.client` |
| P2-R2-1 | P2 | `local_proxy_token` 误放 `statusSnapshot`、注入未绑定端口、剥离 Cookie 误伤 `wt_mirror_token` | 修订 3.4/7.4：`local_proxy_token` 移出 `statusSnapshot` 仅走独立 JNI；注入严格限定 `usesLocalTunnel() && host==127.0.0.1 && port==currentProxyPort`；逐项解析 Cookie 仅删 `tt_local_token` |
| P2-R2-2 | P2 | `--token-file` `SIGHUP` 热重载缺少空文件/读错保底（防全员断连或误降级匿名） | 修订 4.1/7.2：忽略空行与 `#` 注释，至少 1 条长度 ≥ 16 有效 token 方可替换，否则保旧并告警；`--allow-anonymous` 为启动期不可变标志 |
| P2-R2-3 | P2 | `wt-mirror web` 启动读/写未统一走 `relay-store.lock` | 修订 4.3C：明确 `wt-mirror web` 启动加载、运行期落盘与离线 CLI 统一经 `relay-store.lock` 串行化 |

### 第 3 轮终审结论（v1.2 定稿）
- 第 2 轮全部 3 项 P1 与 3 项 P2 核验闭环，全文无遗留安全、并发、内存或协议歧义。
- 评审子代理最终结论：**`LGTM（0 个未解决 P0/P1/P2 问题）`**，正式冻结设计进入编码落地阶段。
