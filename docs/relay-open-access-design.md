# iFlyTerm 公网中转开放化、GitHub Star / 批量邀请码个人通行证与多节点演进架构设计

> 版本：v1.1（已定稿，含 Stargazers 快照 + 每周随机抖动自动静默续期、手机 App 扫码直接批准新电脑免开浏览器）  
> 状态：双路独立安全与系统架构终审 + 跨会话里程碑评审全票 LGTM（0 个未解决 P0/P1/P2 问题）  
> 关联文档：[`docs/relay-e2ee-design.md`](./relay-e2ee-design.md)、[`docs/cross-platform-multi-host-design.md`](./cross-platform-multi-host-design.md)  
> 适用仓库：
> - `iflyterm/server/`（PC 端 `iflyterm`、中转服务端 `iflyterm-relay`、共享协议 `internal/relayproto`、签名目录 `internal/relaydir`、安装脚本 `server/scripts/`）
> - `iflyterm/android/`（Android 客户端 + `tsnet-bridge`）
> - `proxy-worker/iflyterm-auth/`（Cloudflare Worker：GitHub Star / 批量邀请码发证中心 + 吊销列表 + 离线根签名多节点目录与信任包）

---

## 1. 背景与核心目标

### 1.1 现状痛点
当前 iFlyTerm 的零信任 E2EE 中转（`docs/relay-e2ee-design.md`）已具备完整的端到端安全能力，但在开放给普通用户使用时存在四个核心卡点：
1. **无法开箱即用**：PC 端没有内置默认公网中转地址，直接运行发布包内的 `./scripts/install.sh && iflyterm pair --relay --wait`（仓库源路径 `server/scripts/install.sh`）会因缺少 `--relay-url`、父 Shell `PATH` 未刷新、以及 daemon 启动竞态而失败。
2. **令牌不可共享、无用户隔离**：`iflyterm-relay` 当前仅支持「全员共用 `--token-file` 静态令牌」或「`--allow-anonymous` 完全裸奔」两种二选一模式，作者无法在不泄露私有主令牌的前提下向他人开放，也无法封禁单个滥用者。
3. **缺少服务端主机配额与主动解绑**：缺乏「免费用户最多绑定 3 台主机，作者/VIP 不限」的服务端强校验，也没有在旧电脑重装/失联后由手机端主动释放名额的机制。
4. **未面向多中转节点预留扩展**：将来新增国内/海外/社区中转节点时，若采用各节点独立维护静态令牌文件或中心数据库，运维与同步成本极高。

### 1.2 核心设计目标
1. **保持零信任 E2EE 安全边界绝不降级**：发证中心（`auth.ifly.qzz.io`）与中转节点（`relay-term.ifly.qzz.io:18445`）只负责中转准入鉴权与密文转发，**永不接触** PC/手机的 E2EE 私钥、指纹或任何明文业务数据。
2. **双渠道独立发证：GitHub Star 自助领取 + 管理员批量邀请码（如 30/50 个）**：
   - 公开渠道：用户通过 GitHub App OAuth（最小只读 `Starring: Read-only`）验证已 Star `kegechen/iflyterm`，免费领取绑定不可变 GitHub 数字 ID（`sub=gh:<id>`）的独立无状态 Ed25519 通行证；
   - 邀请渠道：管理员可在受 Cloudflare Access 保护的面板一键批量生成 1~100 个 80-bit 一次性邀请码（可配批次备注、`free`/`vip` 等级、`max_hosts`、有效期），受邀用户**无需 GitHub 账号、无需点 Star** 即可兑换独立通行证（`sub=inv:<id>`），并支持同 `sub` 续期与跨第 2/3 台电脑无缝转移；
   - VIP 特权：作者（`VIP_GITHUB_IDS` 或兼容现有静态 `--token-file`）享有**不限主机数 + VIP 硬预留连接与独立 Nonce 槽位**，作者私有主令牌绝不外泄；
   - 设备级密钥隔离：PC 与手机各自持有独立 `(jti, seed)`（归属同一 `sub`），**明文配对链接永不携带长期私钥**。
3. **服务端强校验「免费最多 3 台主机」+ 手机端一键主动解绑**：
   - Relay 服务端按 `sub` 强校验绑定主机数上限（免费默认 3 台，带可读 `host_label`）；
   - 手机 App 删除主机时调用 `POST /v1/unbind` 释放云端名额、毫秒级踢断在线控制面与全部活跃数据桥接，并写入「解绑墓碑」防离线旧电脑开机自动抢回名额；辅以 30 天不活跃自动回收兜底。
4. **一条命令丝滑上手 + 多节点平滑演进**：
   - 客户端内置默认官方中转 `wss://relay-term.ifly.qzz.io:18445/v1` 与发证/目录中心 `https://auth.ifly.qzz.io`，同时完整保留 `--relay-url` 给自建用户完全独立运行；
   - 复用 `remote-assist-tool` 的「离线双根公钥 → 签名多节点目录与热密钥信任包」架构，天然适配多节点横向扩容。

---

## 2. 总体架构与域名拓扑

### 2.1 域名规划（统一归属 `ifly.qzz.io`）

| 组件 | 域名 / 地址 | 部署位置 | 职责 |
|---|---|---|---|
| **默认官方中转节点** | `wss://relay-term.ifly.qzz.io:18445/v1` | 公网 VPS（`iflyterm-relay`） | 双模边缘验签、VIP/Free 双池与 Nonce 隔离、3 主机绑定与墓碑、主动解绑踢断、1:1 E2EE 密文桥接 |
| **未来扩展中转节点** | `wss://relay-<region>.ifly.qzz.io/v1` | 多地 VPS / 社区节点 | 同上，共享同一离线根信任包，实现 `ift1` 通行证跨节点通用 |
| **发证与目录中心** | `https://auth.ifly.qzz.io` | Cloudflare Worker（`proxy-worker/iflyterm-auth`） | GitHub App OAuth + Star 校验、批量邀请码生成/兑换/续期、设备级委派签发、独立密钥签名吊销列表、离线根签名多节点目录与信任包、Cloudflare Access 管理面 |

### 2.2 系统交互与信任根拓扑

```mermaid
flowchart TB
    subgraph Offline["离线冷根 (私钥离线保管，双公钥 primary/backup 内置三端)"]
        ROOT["离线根签发 directory.json (含信任包)<br/>背书 issuer_pubkeys / revocation_pubkeys / nodes / revoked_kids"]
    end

    subgraph Auth["auth.ifly.qzz.io (Cloudflare Worker + SQLite AuthDO)"]
        OAUTH["GitHub App OAuth (Starring: Read-only, PKCE + state_binder)"]
        INV["批量邀请码兑换/续期 (Crockford32 80-bit, SHA-256 存储)"]
        ISSUER["Ed25519 通行证现场签发器 (ISSUER_KEY)<br/>+ pair-ticket / delegate-mobile / delegate-pc / refresh"]
        REV["/v1/revocations.json (独立 REVOCATION_KEY 签名, 24h TTL, 边缘缓存)"]
        DIR["/v1/directory.json (离线根签名目录 + 信任包, 边缘缓存)"]
        ADM["/admin/* (Cloudflare Access 保护: 批量发码/撤销/封禁/VIP)"]
        OAUTH --> ISSUER
        INV --> ISSUER
    end

    subgraph Relays["官方中转集群 (当前 1 节点，支持多节点扩展)"]
        R1["relay-term.ifly.qzz.io:18445 (iflyterm-relay)<br/>双 Nonce 表 + VIP 预留池 + activeBridges + bindings.json"]
        R2["relay-hk.ifly.qzz.io (未来扩展节点)"]
    end

    subgraph PC["用户电脑 (iflyterm)"]
        CLI["iflyterm pair --relay --wait / --invite<br/>(无有效证自动领证 + 申请 5min pair_only 票据 pt)"]
        DAEMON["iflyterm web daemon (持有 PC 专属 jti_pc)"]
    end

    subgraph Mobile["Android App (iFlyTerm + tsnet-bridge)"]
        ACCT["多账号 passports.json (按 sub 分键, 持有手机专属 jti_mobile)"]
        HOSTS["HostStore (HostProfile.relaySub + 自建 secret.json)"]
        BRIDGE["tsnet-bridge (离线根信任包 + Ed25519 签名 + /v1/unbind + mTLS)"]
    end

    ROOT -.->|"离线签名发布"| DIR
    CLI <-->|"1. Star 设备流 或 邀请码兑换 -> 获 PC 专属 ift1"| ISSUER
    CLI <-->|"2. 配对前申请 5min pair_only 票据 pt (canonical_auth_v1)"| ISSUER
    R1 -.->|"每 5 分钟同步吊销表 + 定期同步信任包"| REV
    R1 -.->|"验签信任包 (离线根公钥)"| DIR
    DAEMON <-->|"3. WSS /v1/pc (X-TT-Cert + Ed25519 v2 Sig)"| R1
    BRIDGE <-->|"4. WSS /v1/connect (pt 入场 -> mTLS 内按需交付 jti_mobile)"| R1
    BRIDGE -->|"5. POST /v1/unbind (主动释放名额 + 全量踢断)"| R1
    DAEMON <==>|"内层 TLS 1.3 双向 SPKI 钉扎 mTLS (Relay/Auth 零明文)"| BRIDGE
```

---

## 3. 个人通行证、密钥隔离与双模边缘鉴权规范

### 3.1 个人通行证格式（`ift1` Passport）

所有 Base64URL 编解码统一采用 **严格无填充 Base64URL**（RFC 4648 §5；Go 端 `base64.RawURLEncoding.Strict()`，解码前先校验纯 `[A-Za-z0-9_-]` 字符集）。

- **本地完整通行证（4 段式，仅存本地 `0600` 文件与内存）**：
  ```text
  ift1.<b64url(payload_json)>.<b64url(issuer_sig_64b)>.<b64url(user_seed_32b)>
  ```
- **HTTP 请求头 `X-TT-Cert`（3 段式，仅含公开证书，不含 `user_seed`）**：
  ```text
  ift1.<b64url(payload_json)>.<b64url(issuer_sig_64b)>
  ```
  Relay 与 Auth 若在 `X-TT-Cert` 中收到 4 段字符串，**必须立即静默拒签，且严禁在任何日志中打印原值**。

#### Cloudflare Workers ↔ Go Ed25519 跨语言密钥规范（平台硬约束）
Cloudflare Workers（`workerd`）的 Web Crypto API 不支持 `"raw"` 导入 Ed25519 私钥，也无从 32 字节 raw seed 直接派生公钥的 API，因此双方严格遵守以下规范：
1. **Issuer / Revocation 私钥存储与导入**：
   - 离线生成 32 字节 Ed25519 seed，Base64 编码后存入 Worker Secret（`ISSUER_PRIVATE_KEY_B64` / `REVOCATION_PRIVATE_KEY_B64`）；
   - Worker 启动加载时，将 32 字节 raw seed 前拼接 RFC 8410 固定 16 字节 PKCS#8 DER 前缀 `302e020100300506032b657004220420` 组成 48 字节，调用 `crypto.subtle.importKey("pkcs8", pkcs8Bytes, { name: "Ed25519" }, false, ["sign"])`；
   - Go 端直接使用 `ed25519.NewKeyFromSeed(seed32)`，公钥为 `priv.Public().(ed25519.PublicKey)`。
2. **用户密钥对现场生成（Worker 端）**：
   - 签发每张通行证时调用 `await crypto.subtle.generateKey({ name: "Ed25519" }, true, ["sign", "verify"])`；
   - 调用 `const jwk = await crypto.subtle.exportKey("jwk", keyPair.privateKey)`，直接提取 `jwk.d`（43 字符 base64url = 32 字节 `user_seed`）与 `jwk.x`（43 字符 base64url = 32 字节 `user_pub`）；
   - 跨语言单元测试（`node --test` ↔ Go `internal/relayproto` ↔ Android `tsnet-bridge`）强制验证：Worker 导出的 `jwk.d` 经 Go `ed25519.NewKeyFromSeed` 派生的公钥逐字节等于 `jwk.x`，且 `issuer_sig`、`edge_v2_sig`、`auth_v1_sig` 100% 互验通过。

#### Payload JSON 结构（严格限制原始字节 ≤ 1024 B）

```json
{
  "v": 1,
  "kid": "k1",
  "jti": "9f8e7d6c5b4a3210",
  "sub": "gh:12345678",
  "tier": "free",
  "scope": "full",
  "max_hosts": 3,
  "pub": "<43-char base64url of 32-byte Ed25519 pubkey>",
  "iat": 1735190000,
  "exp": 1742966000
}
```

| 字段 | 类型与严格校验规则（Go 端启用 `DisallowUnknownFields()` 且拒绝尾随字节） | 含义 |
|---|---|---|
| `v` | `int`，必须等于 `1` | 通行证版本 |
| `kid` | `string`，`^[a-z0-9_-]{1,16}$` | 签发者公钥 ID |
| `jti` | `string`，严格 16 位小写 hex（64-bit CSPRNG） | 本张通行证唯一编号 |
| `sub` | `string`，`^(gh:[0-9]{1,20}\|inv:[0-9a-f]{16}\|vip:[a-z0-9_-]{1,32})$` | 账号主体唯一标识（不可变 GitHub 数字 ID 或邀请码主体 ID） |
| `tier` | `"free"` \| `"vip"` | 用户等级 |
| `scope` | `"full"` \| `"pair_only"` | 权限范围（`pair_only` 仅限 5 分钟配对入场票据） |
| `bind_node` | 可选 `string`：`scope=="pair_only"` 时**必填且为 32 位小写 hex**；`scope=="full"` 时必须省略/为空 | 绑定目标 PC `node_id` |
| `max_hosts` | `int`：`tier=="free"` 必须 `1 <= max_hosts <= 32`（默认 `3`）；`tier=="vip"` 必须严格等于 `0` | 最大绑定主机数（`0`=不限） |
| `pub` | 严格 43 字符 Base64URL，解码严格 32 字节 | 本通行证 Ed25519 公钥 |
| `iat` | `int64` Unix 秒（验签允许 +300s 时钟偏差） | 签发时间（保证 `iat >= max(now, sub_revoked_before + 1)`） |
| `exp` | `int64` Unix 秒：强制 `exp > iat`；`scope=="full"` 时 `0 < exp - iat <= 180天`；`scope=="pair_only"` 时 `0 < exp - iat <= 10分钟` | 过期时间（免费 90 天、VIP 180 天、配对票据 5 分钟） |

#### Issuer 签名域隔离
直接对解码后的原始字节 `payload_raw_bytes` 签名（不依赖 JSON 重序列化）：

```text
issuer_msg = "iflyterm-passport-v1\x00" || payload_raw_bytes
issuer_sig = Ed25519.Sign(issuer_priv[kid], issuer_msg)
```

### 3.2 Relay 双模边缘鉴权规范（100% 兼容现有静态令牌）

`iflyterm-relay` 在非匿名模式下要求配置 `--token-file` 或 `--issuer-pubkey-file`（或信任包）**至少其一**：

| 模式 | 触发条件 | 签名算法 | 身份与归属 |
|---|---|---|---|
| **Mode 1：Legacy 静态 VIP 令牌** | **无 `X-TT-Cert` 头**且配置 `--token-file` | 现有 v1 `HMAC-SHA256`（`X-TT-Sig` 64 hex） | `tier="vip"`, `max_hosts=0`, `sub` 默认 `"static:vip"`（配置 `--static-vip-owner-sub gh:<author_id>` 时映射为该 `sub`，支持作者旧设备与新证互通） |
| **Mode 2：`ift1` 无状态通行证** | **携带 `X-TT-Cert` 头**且配置 Issuer 公钥 | **v2 `Ed25519`**（`X-TT-Sig` 128 hex） | 按验签后的 `cert.sub`、`cert.tier`、`cert.scope`、`cert.max_hosts` 生效 |

#### Mode 2 边缘请求头与 `canonical_v2`（全参数防篡改与跨节点防反射）
所有请求强制校验：每个 `X-TT-*` 头仅允许出现 1 次（`len(r.Header.Values(k)) == 1`）；拒绝任何非空 `Origin` 头；拒绝白名单外或重复出现的 Query 参数。

- `X-TT-Cert`: 3 段式 `ift1.<b64url(payload)>.<b64url(sig)>`（硬上限 1536 字节）
- `X-TT-Ts`: 十进制 Unix 秒（`|serverNow - ts| <= 60`）
- `X-TT-Nonce`: 严格 32 位小写 hex
- `X-TT-Node`: 严格 32 位小写 hex（`GET /v1/bindings` 固定传 32 个 `'0'`）
- `X-TT-Sig`: 严格 128 位小写 hex（64 字节 Ed25519 签名）

**`canonical_v2` 规范串**（`SignEdgeHeaders` 升级为必填 `canonicalHost` 与 `actionParam`，由编译器强校验所有调用点）：

```text
canonical_v2 = "iflyterm-edge-v2\n"
             + canonicalHost + "\n"
             + METHOD + "\n"
             + URL_PATH + "\n"
             + node_id + "\n"
             + action_param + "\n"
             + ts + "\n"
             + nonce
```

| 端点 | 允许方法 | 允许 Query 参数 | `action_param` 规范值 | `scope=="pair_only"` 权限 |
|---|---|---|---|---|
| `/v1/pc` | `GET` (WS) | 仅允许空（`rebind` 放进签名 `register` 帧） | `""` | **拒绝** |
| `/v1/connect` | `GET` (WS) | 可选 `purpose` ∈ `{"mux","pair"}`（缺省规范 `"mux"`） | `"purpose=mux"` \| `"purpose=pair"` | 仅 `purpose=="pair"` 且 `node_id == cert.bind_node` 放行 |
| `/v1/data` | `GET` (WS) | 必填 `session`（32 hex） | `"session=<32hex>"` | **拒绝** |
| `/v1/unbind` | `POST` | 禁 Query；强制 `ContentLength==0` 且无 `Transfer-Encoding` | `""` | **拒绝** |
| `/v1/bindings` | `GET` | 禁 Query | `""` | **拒绝** |

#### Relay 边缘校验顺序（严防 Pre-Auth CPU/内存 DoS，坚持全边缘静默 `404`）
1. **HTTP 方法、路径、Host、Query 白名单、`Origin` 为空、`Content-Length`/`Upgrade` 预检**（`server.go` 显式放行 `POST /v1/unbind` 与 `GET /v1/bindings`；WS 路径验签前预检 `Upgrade: websocket`；不匹配一律静默 `404` + `Connection: close`）。
2. **源 IP 提取 & IP 令牌桶 / 封禁表检查**。
3. **单值 Header 与廉价格式校验**：`X-TT-Node`、`X-TT-Ts`（±60s）、`X-TT-Nonce`、`X-TT-Sig`、及 Mode 2 的 `X-TT-Cert`（≤ 1536B、3 段式）。
4. **Mode 2 廉价元数据与吊销预检（零 Ed25519 CPU 消耗！）**：
   - Strict Base64URL 解码 + `DisallowUnknownFields` JSON 解析 + 全字段范围校验；
   - **`now >= exp` 直接拒签**（零 Ed25519 开销！因步骤 3 保证时钟误差 ≤ ±60s，客户端本地解析 `payload.exp` 即可 100% 精准识别过期，既保住静默 404 隐身防线，又消除过期证 CPU 放大与吊销 Oracle）；
   - 检查 `kid` 命中未吊销 Issuer 公钥、`revokedJTIs[jti]`、`revokedSubs[sub]`、**`cert.iat <= subRevokedBefore[sub]`**（含等号，彻底消除同秒竞争！）；
   - 检查 `scope == "pair_only"` 权限边界；
   - 检查吊销表状态：若尚未加载有效吊销表或 `now > revocations.expires_at` 且 `tier == "free"`，立即 Fail-Closed 拒签（Mode 1 静态 VIP 永远放行保底）；
   - **Mode 2 独立 Pre-Auth Ed25519 CPU 令牌桶**（独立于 Mode 1 HMAC，如 `400 verifications/s`）。
5. **密码学验签（含合法 `jti` 证书验签 LRU 缓存）**：
   - 查有界 LRU 缓存 `verifiedCertCache`（上限 2,048 条，键为 `sha256(X-TT-Cert)`，吊销表或公钥更新时整体清空）：命中则跳过 `issuer_sig` 验签；未命中则验 `issuer_sig` 通过后入缓存；
   - 验 `Ed25519.Verify(parsedCert.Pub, canonical_v2, sigBytes)`。
6. **VIP / Free 物理隔离 Nonce 表与按 `sub` 限流（先验签，后入表）**：
   - **双隔离 Nonce 表**：`vipNonces`（上限 2,000，120s 窗口，专供 Mode 1 与 `tier=="vip"`）；`freeNonces`（上限 10,000，120s 窗口，专供 `tier=="free"`）；两表独立锁与 Fail-Closed。
   - **单免费 `sub` 限流（写入 `freeNonces` 之前，`subLimiters` 硬上限 10,000 条 + 2 分钟空闲驱逐）**：
     - 单免费 `sub` 在 120s 内最多持有 **`60` 条活跃 Nonce**；
     - 单免费 `sub` 全端点速率 `2 req/s`（burst `10`），管理端点（`/v1/unbind`、`/v1/bindings`）额外收紧为 `1 req/5s`（burst `3`、每分钟 ≤ 10 次）；
     - **超限响应不罚源 IP**：返回静默 `404` + `Connection: close`，**绝不调用 `recordAuthFail`**（防止同公司/校园 NAT 下的嘈杂免费用户连累同 IP 的 VIP 被封 60s！）。
7. **统一静默响应**：步骤 1~5 鉴权/格式/过期/吊销失败以及步骤 6 的 Nonce 重放，按规则记 `recordAuthFail` 并返回空体 `404 Not Found` + `Connection: close`。

### 3.3 Auth 服务统一 Ed25519 鉴权规范（`canonical_auth_v1`）

`auth.ifly.qzz.io` 上所有需持 `ift1` 调用的写/委派/续期端点（`POST /v1/auth/pair-ticket`、`POST /v1/auth/delegate-mobile`、`POST /v1/auth/delegate-pc`、`POST /v1/auth/device/approve-by-app`、`POST /v1/auth/auto-renew`、`POST /v1/auth/invite/renew`、`POST /v1/auth/refresh`）严格执行以下规范，**严禁将 4 段 `ift1` 当 Bearer 传输**：
- **请求头**：`X-TT-Cert`（3 段式，不含 `user_seed`）、`X-TT-Ts`（±60s）、`X-TT-Nonce`（32 hex）、`X-TT-Sig`（128 hex Ed25519）；
- **签名规范串（强制绑定 Host 与完整请求体哈希防篡改）**：
  ```text
  canonical_auth_v1 = "iflyterm-auth-v1\n"
                    + "auth.ifly.qzz.io\n"
                    + METHOD + "\n"
                    + URL_PATH + "\n"
                    + sha256_lower_hex(raw_body) + "\n"
                    + ts + "\n"
                    + nonce
  ```
- **AuthDO 强制校验链**：
  1. 请求体大小 ≤ 4 KiB、Strict Base64URL + 完整 `cert` 校验、验证 `issuer_sig` 与 `user_sig`；
  2. **强制拦截 `pair_only` 提权**：上述全部 7 个接口**无例外断言 `cert.scope == "full"`**（`pair_only` 票据绝对无法调用任何 Auth 端点！）；
  3. **单 `sub` / 单 IP 限频前置**：验签通过后、写入 `auth_nonces` 之前，先执行单 `sub` 与单 IP 速率限频（覆盖 `pair-ticket`/`delegate-*`/`device/approve-by-app`/`auto-renew`/`refresh`/`invite/renew`），防止单个恶意账号刷爆全局 10,000 条 `auth_nonces`；
  4. **强制实时查库与存在性断言**：`!users[sub].banned`、**`issued_certs[jti]` 必须存在且 `row.sub == cert.sub && !row.revoked`**、`cert.iat > sub_revoked_before[sub]`；
  5. **有效期边界**：
     - `pair-ticket` / `delegate-mobile` / `delegate-pc` / `device/approve-by-app`：要求 `now < cert.exp` 且 `cert.exp - now >= 600`（剩余 ≥ 10 分钟）；
     - `auto-renew` / `invite/renew` / `refresh`：允许在 `now < cert.exp` 或**过期宽限期（`now - cert.exp <= 30天`）**内自证拥有原 `sub`；
  6. **防重放 Nonce 表**：在 `AuthDO` 的 `auth_nonces` 表（120s 窗口、上限 10,000、写入前先惰性清理过期行、满表 Fail-Closed）记录 `(nonce, expires_at)`。

---

## 4. 主机绑定配额（3 台上限）、解绑墓碑与全量踢断状态机

### 4.1 配额双池隔离与 VIP 硬预留护栏

| 资源项 | 全局总上限 | 免费池上限（Free 共享） | VIP 专属硬预留 | 单免费 `sub` 上限 |
|---|---|---|---|---|
| **持久化绑定主机数** | 10,000 免费用户 | — | **不限** | **3 台**（按 `cert.max_hosts`） |
| **同时在线 PC 节点** | `--max-nodes 64` | `--public-max-nodes 48` | **16 个槽位硬预留** | ≤ 3 台 |
| **单 IP 在线 PC 节点** | `--max-nodes-per-ip 12` | 仅对 `free` 计数与拦截 | **VIP 完全豁免** | — |
| **并发数据桥接会话** | `--max-sessions 128` | `--public-max-sessions 96` | **32 条会话硬预留** | `--max-sessions-per-user 6`（单节点 Free `--public-max-sessions-per-node 4` / VIP `--max-sessions-per-node 8`） |
| **单 IP 并发 TCP** | `--max-tcp-per-ip 32` | 直连 `:443` 默认 32（反代模式豁免可信代理 IP） | — | — |
| **防重放 Nonce 表** | — | `freeNonces` 10,000（单 `sub` ≤ 60） | `vipNonces` 2,000 独立表 | 60 条 / 120s |

### 4.2 持久化绑定账本（`BindingStore` 与低内存流式落盘）

Relay 抽象 `BindingStore` 接口（当前单节点为 `LocalFileBindingStore`，落盘至 `--state-dir /var/lib/iflyterm-relay/bindings.json`；未来多节点可切换为 `CentralLeaseBindingStore`）：

```json
{
  "version": 1,
  "users": {
    "gh:12345678": {
      "nodes": {
        "a1b2c3...32hex": {
          "host_label": "WIN-DEV-PC",
          "bound_jti": "9f8e7d6c5b4a3210",
          "bound_at": 1735190000,
          "last_seen": 1735276400
        }
      },
      "unbound": {
        "d4e5f6...32hex": 1735270000
      }
    }
  }
}
```

- **解耦锁与低内存流式落盘**：
  - 内存状态在 `stateMu` 内修改并递增 `dirtyVersion`，**绝不在 `stateMu` 内做任何磁盘 I/O**；
  - 独立 `persistMu` 获取轻量快照后，通过 **`json.NewEncoder(bufio.NewWriter(tmpFile))` 流式编码**写入同目录临时文件 → `fsync` → 原子 `rename`（避免整块 `json.Marshal` 在 128 MiB `GOMEMLIMIT` 下产生 30 MiB 内存尖峰）；
  - `last_seen` 仅在注册上线、下线、新建数据会话、或距上次落盘 `>= 6h` 时更新并标 dirty（2 秒节流合并落盘）；新增绑定与 `was_bound == true` 解绑调用 `FlushSync(targetVersion)` 确保返回前已落盘；`SIGTERM` 时同步 `srv.FlushState()`。
- **容量与 GC**：免费用户上限 `10,000`；单用户 `unbound` 墓碑上限 **`8`** 条（TTL 30 天）；活跃绑定超 `--binding-ttl 720h`（30 天）自动回收；小时级 GC 清理过期项并立即删除 `len(nodes)==0 && len(unbound)==0` 的空用户条目。

### 4.3 闭环状态机与 TOCTOU 竞态消除

#### 1) `/v1/pc` 注册帧升级（`tailterm-relay-reg-v2` + `host_label`）
- `ControlMsg` 新增 `RegVer int`、`Rebind bool`、`HostLabel string`、`MaxHosts int`、`BoundCount int`；Relay 服务端对收到的 `HostLabel` 强制再次执行 `SanitizeMetadata(label, 32)` 清洗防终端注入；
- `RegVer == 2` 时，PC 身份私钥签名覆盖：
  ```text
  msg_v2 = "tailterm-relay-reg-v2\n" + canonicalHost + "\n/v1/pc\n" + node_id + "\n" + nonce + "\n" + server_ts + "\n" + rebind_flag
  ```
  其中 `rebind_flag` 为 `"1"` 或 `"0"`，由 PC 身份私钥直接背书防中间层篡改（同时兼容旧版无 `Rebind` 的 `v1`）。
- **原子入表**：在 Ed25519 挑战-响应验签通过**之后**，于同一个 `stateMu.Lock()` 内严格按「先全部准入检查，再清退旧归属并落表」顺序原子执行（避免失败注册误踢原主在线会话）：
  1. 对 `tier == "free"`：清过期项 → 若 `!rebind` 且命中 `unbound[nodeID]` 返回 `{"type":"error","code":"unbound"}` + Close `4010` → 若未绑定且 `len(nodes) >= cert.max_hosts` 返回 `{"type":"error","code":"host_limit_reached","max_hosts":3,"bound_count":3}` + Close `4009` → 校验公共池与 `freeIPNodes`；
  2. 全部准入通过后，若 `s.nodes[nodeID]` 已存在且 `!sameOwner(existing.ownerSub, caller.sub)`：清退旧归属的 pending 与活跃桥接并记审计日志；
  3. 对 `tier == "free"` 写入/更新绑定（若 `rebind` 则清除墓碑），并登记 `s.nodes[nodeID]`（含 `ownerSub`、`ownerTier`、`jti`、`certIAT`、`certExp`、`hostLabel`）。
- **已在线长连接跨 `exp` 清退**：控制面每 25s 心跳检查 `now >= node.certExp`，到期发 `{"type":"error","code":"token_expired"}` + Close `4011` 并清退全部关联会话。

#### 2) `/v1/connect` 归属校验顺序（消除跨账号在线探测 Oracle）
在 `stateMu.Lock()` 内严格按序执行：
1. 若 `caller.tier == "free"`：
   - **先查 `users[caller.sub].nodes[nodeID]`**（不碰全局 `s.nodes`）：不存在直接返回 `{"type":"error","code":"not_bound"}` + Close `4012`；
   - **仅当已绑定后**，再查 `pc := s.nodes[nodeID]`：若 `pc == nil || !sameOwner(pc.ownerSub, caller.sub)`，统一返回 `{"type":"error","code":"pc_offline"}` + Close `4004`；
   - 校验公共会话池、`userSessions[sub] < MaxSessionsPerUser` 与 `nodeSessions < PublicMaxSessionsPerNode`。
2. 若 `caller.tier == "vip"`：查 `pc := s.nodes[nodeID]`，若 `pc == nil || !sameOwner(pc.ownerSub, caller.sub)` 返回 `4004 pc_offline`（仅 `--static-vip-owner-sub` 显式配置时允许作者 Mode 1 与 Mode 2 互通，不同 VIP 之间禁止互通）。

#### 3) `/v1/data` 与 `activeBridges` 双端凭证追踪（消除 TOCTOU、单证漏踢与池计数漂移）
- `pendingSession` 补存 `ownerSub`、`ownerTier`、`mobileJTI`、`mobileIAT`、`mobileExp` 与 `mobileWS`；
- `RelayServer` 维护 `activeBridges map[string]map[string]*activeBridge`；每个 `*activeBridge` 持有 `{sessionID, nodeID, ownerSub, poolTier, pcJTI, pcIAT, mobileJTI, mobileIAT, minCertExp, ctx, cancel, mobileWS, pcWS, cleanupOnce sync.Once}`（其中 `poolTier = ps.ownerTier`，`minCertExp = min(pcExp, mobileExp)`，严格按 `ps.ownerTier` 记账，防止账号升级期间双端短时 `tier` 不一致导致 `publicActive`/`totalActive` 计数漂移）；
- `handlePCData` 在 `stateMu.Lock()` 内：复检 `sameOwner(caller.sub, ps.ownerSub)`、`s.nodes[headerNodeID]` 在线且同归属、以及（Free 时）`nodeID` 仍在 `users[sub].nodes` → 创建 `sessionCtx, sessionCancel` 并立即写入 `activeBridges[nodeID][sessionID]` → 将 `(pcWS, ab)` 一并交由 `ps.readyCh` 给 `bridgePair`；
- `bridgePair` 发送 `"ready"` 帧使用派生自 `ab.ctx` 的 5s 子 context（不再用 `context.Background()`）；空闲 watchdog 每次巡检同步检查 **`now >= ab.minCertExp`**（确保任意一端通行证到期后即便持续有流量也会及时清退）；退出与 `kickNodeLocked`/`kickRevoked` 统一经 `ab.cleanupOnce` 并在 `stateMu` 内校验指针相等 `activeBridges[nodeID][sessionID] == ab` 后才删条目并按 `ab.poolTier` 递减计数，杜绝重复扣减与漏踢。

#### 4) `POST /v1/unbind` 与 `GET /v1/bindings`（Free + VIP 全闭环）
- **`POST /v1/unbind`**（在 `stateMu.Lock()` 内原子执行）：
  1. 若 `caller.tier == "free"` 且 `nodeID` 存在于 `users[caller.sub].nodes`（`was_bound == true`）：删除绑定、写入 `unbound[nodeID] = now`、递增 `dirtyVersion`；若不存在（`was_bound == false` 或 VIP）：**零写墓碑、零磁盘 I/O**；
  2. **无论 `was_bound` 真假或 Free/VIP**：一律检查并调用 `kickNodeLocked(nodeID, caller.sub, "unbound", CloseUnbound, "unbound")`，只要 `s.nodes[nodeID]` / `s.pending` / `activeBridges[nodeID]` 存在 `sameOwner(ownerSub, caller.sub)` 的在线控制面或会话，立即摘除并在解锁后毫秒级发送 Close `4010` + 关闭全部活跃桥接！
  3. 若 `was_bound == true`，经 `persistMu` 执行 `FlushSync(targetVersion)` 后返回 `200 {"ok":true,"was_bound":true,"kicked_sessions":N}`；否则直接返回 `200 {"ok":true,"was_bound":false,"kicked_sessions":N}`。
- **`GET /v1/bindings`**：
  - `tier == "free"`：返回 `users[sub].nodes` 列表（含 `node_id`、`host_label`、`online`、`bound_at`、`last_seen`）及 `max_hosts`；
  - `tier == "vip"`：返回当前在线且 `sameOwner(ownerSub, caller.sub)` 的实时节点列表及 `max_hosts: 0`（使 VIP 在手机「中转名额管理」也能查看并远程踢断自己的在线主机）。
- 吊销同步发现新增封禁 `sub`/`jti`/`sub_revoked_before` 时，同步调用 `kickRevoked(...)` 毫秒级清退所有匹配的已在线控制面（核对 `ownerSub`/`jti`/`certIAT <= subRevokedBefore[sub]`）、Pending（核对 `ownerSub`/`mobileJTI`/`mobileIAT <= subRevokedBefore[sub]`）与活跃桥接（**同时核对 `ownerSub`、`pcJTI`、`mobileJTI`、`pcIAT <= subRevokedBefore[sub]` 与 `mobileIAT <= subRevokedBefore[sub]`**，彻底消除单证吊销漏踢）。

> **WebSocket Close 状态码总表**（均仅用于通过边缘鉴权建立 WS 后）：`4001` (`CloseReplaced`)、`4004` (`ClosePCOffline`)、`4008` (`CloseBusy`)、`4009` (`CloseHostLimit`)、`4010` (`CloseUnbound`)、`4011` (`CloseTokenExpired`)、`4012` (`CloseNotBound`)。

---

## 5. 发证、批量邀请码与目录中心设计（`proxy-worker/iflyterm-auth`）

### 5.1 Worker 目录与部署规范
严格对齐同类 Cloudflare Worker 部署规范（`proxy-worker/timer/wrangler.toml`）：
- 目录：`proxy-worker/iflyterm-auth/`，`compatibility_date = "2026-12-21"`，`workers_dev = false`，`routes = [{ pattern = "auth.ifly.qzz.io", custom_domain = true }]`；
- 单例 SQLite Durable Object：`[[durable_objects.bindings]] name = "AUTH" class_name = "AuthDO"` + `[exports.AuthDO] type = "durable-object" storage = "sqlite"`；
- **密钥隔离**（全部经 `wrangler secret put` 注入，绝不入库）：
  - `GITHUB_CLIENT_ID` / `GITHUB_CLIENT_SECRET`（优先 **GitHub App User-to-Server OAuth**，仅开 Account Permissions → `Starring: Read-only`，零仓库写权限）
  - `GITHUB_STARS_TOKEN`（可选只读 PAT / GitHub App Installation Token，供 6 小时 Cron 同步 `kegechen/iflyterm` 公开 Stargazers 快照享受 5,000 req/h 额度）
  - `ISSUER_PRIVATE_KEY_B64`（32B raw Ed25519 seed base64，对应 `ISSUER_KID="k1"`）
  - `REVOCATION_PRIVATE_KEY_B64`（**独立** 32B raw Ed25519 seed base64，对应 `REVOCATION_KID="r1"`）
  - `SESSION_MASTER_KEY`（32B 随机密钥，经 HKDF-SHA256 分别派生 `csrf_key` 与 `pending_cookie_enc_key`）
  - `ACCESS_AUD`（Cloudflare Access AUD，保护 `/admin/*`）
- **定时任务（`[triggers]`）**：`crons = ["0 */6 * * *"]`（每 6 小时在无状态 Worker 层分页拉取 `kegechen/iflyterm` Stargazers 全量快照写入 `AuthDO`）。
- **普通变量（`[vars]`）**：
  `GITHUB_TARGET_REPO = "kegechen/iflyterm"`、`VIP_GITHUB_IDS = "<作者数字ID>"`、`FREE_MAX_HOSTS = "3"`、`FREE_TOKEN_TTL_DAYS = "90"`、`VIP_TOKEN_TTL_DAYS = "180"`、`MIN_GITHUB_ACCOUNT_AGE_DAYS = "7"`、`ACCESS_TEAM_DOMAIN = "https://<team>.cloudflareaccess.com"`、`ADMIN_EMAILS = "<admin@example.com>"`（真实值仅配置在私有部署仓库的 `wrangler.toml` / Secrets 中）。

### 5.2 `AuthDO` SQLite 表结构（零 `user_seed` 落盘、零内存驻留）

**核心安全与平台事务铁律**：
1. **零私钥落盘与零内存驻留**：`AuthDO` **不设立**任何暂存明文 `user_seed` 的内存 Map 或持久化列，所有审批流程仅在 SQLite 落盘零私钥元数据。
2. **Cloudflare SQLite DO 同步事务与 Web Crypto 异步四步编排**：`ctx.storage.transactionSync(fn)` 为纯同步回调不可 `await`，且所有 GitHub 外部 `fetch` 必须留在无状态 Worker 层（绝不在 DO `blockConcurrencyWhile` 内阻塞）。所有签发端点统一采用标准四步：
   - **Step 1（预检）**：同步读取并校验状态/限频/权限（避免无效轮询浪费密钥生成 CPU）；
   - **Step 2（事务外密钥生成）**：在请求栈内 `await crypto.subtle.generateKey("Ed25519")` + `exportKey("jwk")` 获取 `(user_seed, user_pub)`，生成随机 `jti`；
   - **Step 3（`transactionSync` 原子提交）**：在单一同步事务内二次复检并原子消费一次性码/写入 `auth_nonces`、递增 `daily_issue_count`、更新 `users.renewed_until = max(old, new_exp)`、插入 `issued_certs` 并构造确定性 `payloadRawBytes`；
   - **Step 4（事务外确定性签名返回）**：对内存已加载的 `issuerPrivKey` 执行 `await crypto.subtle.sign` 拼装 `ift1` 直接写入 HTTP 响应返回（零落盘、零内存驻留、100% 免疫 DO 休眠重启与 Isolate 切换）。
3. 写表前先惰性清理过期行，并辅以小时级 Alarm GC（首次写入或 6h Cron 入口幂等检查并补种 `ctx.storage.setAlarm`，防止冷部署未触发首个 Alarm）。

| 表名 | 核心字段 | 上限与 GC 策略 |
|---|---|---|
| `device_codes` | `device_code_hash PK, user_code UNIQUE, status (pending\|approved\|consumed), sub, tier, max_hosts, token_ttl_days, approved_exp, approved_by_jti, approved_at, expires_at, last_poll_at` | 活跃上限 **2,000**（`device/start` 先惰性删过期行；`approved_exp`/`approved_by_jti`/`approved_at` 用于 App 批准时强制继承 `caller_cert.exp` 及 `device/poll` 消费前在途吊销复检） |
| `mobile_exchanges` | `exchange_code_hash PK, code_challenge, mobile_nonce, sub, tier, max_hosts, token_ttl_days, expires_at` | TTL **60s**，单次原子消费后现场签发 `ift1` |
| `oauth_states` | `state_hash PK, binder_hash, flow (device\|web\|mobile), user_code, code_challenge, mobile_nonce, expires_at` | TTL **300s**，回调单次原子消费 |
| `users` | `sub PK, source (github\|invite), label, tier, max_hosts, auto_renew, invite_batch_id, token_ttl_days, renewed_until, daily_issue_day, daily_issue_count, banned, ban_reason, created_at, updated_at` | 单 `sub` 每日最多签发 10 张完整证（含多端错峰自动续期）；`invite_batch_id`/`token_ttl_days`/`auto_renew` 供邀请码 `auto-renew` O(1) 联查生效批次 |
| `issued_certs` | `jti PK, sub, kid, scope, iat, exp, revoked, renewed_to` | Alarm 清理阈值 **`exp < now - 31*86400`**（严格大于 30 天宽限期）；`renewed_to` 记录已通过 `auto-renew` 换出的新 `jti`，防止同一旧 `jti` 重复调用 `auto-renew` |
| `stargazers` | `github_user_id PK` | 本仓库 `kegechen/iflyterm` Stargazers 全量快照（6h Cron 全量分页成功后原子替换；首次 OAuth 通过立即增量插入；供 `auto-renew` 0.1ms O(1) 本地查 Star） |
| `sub_revoked_before` | `sub PK, revoked_before` | O(1) 全量自救吊销时间戳；新证强制 `iat = max(now, revoked_before + 1)` |
| `invite_batches` | `batch_id PK, note, tier, max_hosts, token_ttl_days (1..180), auto_renew (0\|1), total_count, redeemed_count, created_at, expires_at, revoked` | 管理员批量邀请码批次台账（`1 <= token_ttl_days <= 180`；`auto_renew` 默认 `1` 长期免打扰，可设 `0` 为固定时长体验码） |
| `invites` | `code_hash PK, batch_id, seq, code_hint, status (unused\|redeemed\|revoked), sub, redeemed_at, expires_at` | 仅存 `SHA-256(normalized_code)` + 前 4 位无风险提示 `code_hint`（支持按 `(batch_id, seq)` 撤销单码） |
| `transfer_codes` | `code_hash PK, sub, parent_jti, created_at, tier, max_hosts, parent_exp, expires_at` | 全局上限 **500** 行，单 `sub` 每小时 ≤ 5 次，TTL **300s** |
| `auth_nonces` | `nonce PK, expires_at` | Auth 边缘防重放表：120s 窗口、上限 **10,000**、满表 Fail-Closed |
| `consumed_cids` | `cid PK, expires_at` | 5 分钟未 Star 复查 Cookie 防重放 |
| `rate_limits` | `bucket_key PK, count, window_start, banned_until` | IP/操作级滑动窗口限频与封禁 |
| `meta` | `key PK, value` | 存 `revocations_serial`、**当前已签名 `revocations_envelope`（含 `issued_at`，防多 PoP `serial` 漂移）**、`stargazers_synced_at`、离线根签名 `directory_envelope` 等 |

### 5.3 核心发证、邀请码与委派接口规范

#### 1) 编码与响应头分层规范
- **统一 80-bit 无歧义编码（邀请码与转移码共用）**：采用标准 **Crockford Base32（精确 32 字符：`0123456789ABCDEFGHJKMNPQRSTVWXYZ`，每字符严格 5-bit，无取模偏差）**，16 位 = 严格 80-bit 熵。
  - 邀请码格式：`IFT-XXXX-XXXX-XXXX-XXXX`；转移码格式：`TR-XXXX-XXXX-XXXX-XXXX`；
  - 归一化规则：去空白与连字符 → 转大写 → 将 `O→0`、`I/L→1` → 校验前缀与长度后计算 `SHA-256`。
- **HTTP 响应头分层**：
  - 所有页面与动态 API 强制设置：`X-Frame-Options: DENY`、`X-Content-Type-Options: nosniff`、`Referrer-Policy: no-referrer`、`Content-Security-Policy: default-src 'none'; style-src 'unsafe-inline'; form-action 'self' https://github.com; frame-ancestors 'none'; base-uri 'none'`；
  - 登录/发证/委派/管理路由设置 `Cache-Control: no-store, private`；
  - 公开只读且自带 Ed25519 签名的 `/v1/revocations.json`（`Cache-Control: public, max-age=60`）与 `/v1/directory.json`（`Cache-Control: public, max-age=300`）启用 Worker `caches.default` 边缘缓存，发布更新时主动 `cache.delete` 失效，保护单例 `AuthDO`。

#### 2) 渠道 A：GitHub Star 登录领证（CLI 设备流 / 网页自助 / Android PKCE 深链）
- **GitHub Star 校验**：优先 GitHub App User-to-Server OAuth（仅 Account `Starring: Read-only`），调 `GET /user` + `GET /user/starred/kegechen/iflyterm`（`204`=已 Star，`404`=未 Star，`401/403/5xx`=系统故障）；若回退 Classic OAuth App（无写 scope）且空 scope 触发 `X-Accepted-OAuth-Scopes`，自动走公开只读接口 `GET /users/{login}/starred?per_page=100`（最多 3 页，新 Star 置顶第 1 条），绝不索要仓库写权限。
- **OAuth Login CSRF 强绑定**：
  - `redirect_uri` 服务端硬编码 `https://auth.ifly.qzz.io/v1/oauth/callback`；
  - `GET /authorize?code=XXXX-YYYY`（及 `GET /mobile/start?code_challenge=...&mobile_nonce=...`）校验输入格式、下发 `__Host-ift_csrf`（`HttpOnly; Secure; SameSite=Lax; Path=/; Max-Age=600`）并展示显式确认按钮；
  - `POST /v1/oauth/start` 校验 `Origin === "https://auth.ifly.qzz.io"`、`Sec-Fetch-Site === "same-origin"` 与 CSRF Token；在 `AuthDO` 写入 `(sha256(state), sha256(state_binder), flow, user_code, code_challenge, mobile_nonce, expires_at)`，下发 `__Host-ift_oauth_bind=<state_binder>`（`HttpOnly; Secure; SameSite=Lax; Path=/; Max-Age=300`）后跳转 GitHub；
  - `GET /v1/oauth/callback` 在 `transactionSync` 内原子取出并删除 `oauth_states` 行，常量时间校验 `sha256(cookie["__Host-ift_oauth_bind"]) == stored_binder_hash` 并下发 `Max-Age=0` 清零 Cookie。
- **未 Star 5 分钟复查加固**：
  - 将 `{ cid, access_token, flow, user_code_hash, code_challenge, mobile_nonce, exp }` 用 `HKDF(SESSION_MASTER_KEY, "pending-enc")` 派生的 AES-256-GCM 密钥（随机 96-bit IV，AAD=`"iflyterm-pending-v1"`）加密存入 `__Host-ift_pending`（**`HttpOnly; Secure; SameSite=Lax; Path=/; Max-Age=300`**，使用 `SameSite=Lax` 以兼容 `github.com → 302 /v1/oauth/callback → 303 /pending-star` 跨站重定向导航，防止 Chromium/WebKit 在 `SameSite=Strict` 下丢失 Cookie）；
  - callback 设完 Cookie 后 `303 See Other` 跳至无参 `/pending-star`（向全部 3 种 `flow` 刷新 `__Host-ift_csrf`，外链带 `rel="noopener noreferrer"`）；
  - `POST /v1/oauth/recheck` 严格校验 `Origin`、`Sec-Fetch-Site: same-origin`、`SameSite=Lax` 与 `__Host-ift_csrf` 四重防护，**所有上下文仅从解密后的 Cookie 读取**；通过后写入 `consumed_cids[cid]`、清零 Cookie、尽力调用 GitHub 吊销临时 `access_token`。
- **统一推进 `renewed_until` 与严格限定 `stargazers` 写入点**：
  - CLI `device/poll`、Web callback/recheck、Android `mobile/exchange` 签发完整证时，均在 `transactionSync` 内原子更新 `users[sub].renewed_until = max(old, new_exp)`；
  - **`INSERT OR IGNORE INTO stargazers` 仅允许在真正完成 GitHub Star API 校验通过的 OAuth 出口（`GET /v1/oauth/callback` 与 `POST /v1/oauth/recheck`）执行**；`device/poll`、`mobile/exchange` 与 `device/approve-by-app` **严禁触碰 `stargazers` 表**（彻底封死已 Unstar 用户借 `approve-by-app` + `device/poll` 毒化 `stargazers` 绕过 Star 校验！）。
- **手机 App 扫码直接批准新电脑（第 2/3/N 台电脑免开浏览器、免碰 GitHub）**：
  - 新电脑执行 `install.sh --pair` 或 `pair --relay` 输出的 `https://auth.ifly.qzz.io/authorize?code=XXXX-YYYY` 二维码**同时兼容浏览器与 iFlyTerm 手机 App 扫一扫**；
  - 手机 App 扫码时严格校验精确目标 **`scheme == "https" && host == "auth.ifly.qzz.io" && path == "/authorize"`** 及 `user_code` 格式（`^[A-Z2-9]{4}-[A-Z2-9]{4}$`），且批准请求固定发往硬编码 `AUTH_BASE_URL`（绝不从二维码动态取 host 防向第三方泄露 `X-TT-Cert`）；本地 `passports.json` 已有有效官方账号时，弹出模态确认框展示 `user_code` 与默认选中的有效 `primary_sub`（多账号支持切换），用户点「批准」后经 `canonical_auth_v1` 调用 **`POST /v1/auth/device/approve-by-app`**（Body `{"user_code":"XXXX-YYYY"}`，单 `sub` 每小时 ≤ 5 次、单 IP 每分钟 ≤ 5 次、错误码连续 5 次封 15 分钟）；
  - `AuthDO` 校验 `cert.scope=="full"`、未封禁/未吊销、`cert.exp - now >= 600` 及 `device_codes` 处于未过期 `pending` 态后，原子置为 `approved` 并记录 **`approved_exp = caller_cert.exp`**、`approved_by_jti = cert.jti`、`approved_at = now`；
  - 新电脑 `device/poll` 消费 App 审批记录前，必须实时复检 `!users[sub].banned`、`!issued_certs[approved_by_jti].revoked`、`approved_at > sub_revoked_before[sub]` 与 `approved_exp > max(now, sub_revoked_before[sub] + 1) + 600`（`tier`/`max_hosts` 实时取自 `users[sub]`），现场签发出的独立 `(jti_pc, seed_pc)` **严格继承 `exp = approved_exp`**，绝不绕过 Star 或固定时长邀请码约束。
- **后台每周随机抖动自动静默续期（`POST /v1/auth/auto-renew`，零打扰、零 DDoS 风险）**：
  - **Stargazers 快照同步**：Worker 每 6 小时 Cron 在无状态层分页拉取 `GET /repos/kegechen/iflyterm/stargazers?per_page=100`（遵循 GitHub REST API 400 页 = 40,000 Star 硬分页上限；注：Workers Free Plan 单次调用限 50 子请求即最多 49 页 ≈ 4,900 Star，超量切 Paid Plan 或 GraphQL）；**仅当全部分页无报错完成且通过防误清护栏（原表 > 10 条时拒绝异常为 0 条的空快照并告警）时**，采用 `stargazers_staging` 临时表每 500 个 ID 一条多值 `INSERT` 分批写入，最后在单一 `transactionSync` 内原子替换 `stargazers` 表并更新 `meta.stargazers_synced_at`（任何网络/限流故障均保留旧快照绝不清空）；
  - **服务端防 DDoS 与防滥用护栏**：
    1. `POST /v1/auth/auto-renew` 严格走 `canonical_auth_v1`（`scope=="full"`、存在性断言、`!banned`、`!revoked`、`iat > sub_revoked_before`）；
    2. **单证一次性 + 24 小时硬冷却**：校验 **`row.renewed_to == ""`** 且 **`now - cert.iat >= 86400`**（刚签发未满 24h 的证拒绝自动续期，已成功自动续期过的旧 `jti` 标记 `renewed_to = new_jti` 禁止再次调用 `auto-renew`，单设备频率硬封顶 ≤ 1 次/24h）；
    3. **三类用户准入判定**：
       - `users[sub].tier == "vip"`：直接签发 `new_exp = now + VIP_TOKEN_TTL_DAYS*86400`；
       - `users[sub].source == "github"`：O(1) 查本地 `stargazers` 表——存在则签发 `new_exp = now + FREE_TOKEN_TTL_DAYS*86400`；若 `now - meta.stargazers_synced_at > 48h`（同步器故障），宽容降级续期 `max(caller_cert.exp, now + 14*86400)` 防误杀并告警；否则返回 `403 {"code":"star_required"}`；
       - `users[sub].source == "invite"`：按 `users[sub].invite_batch_id` O(1) 联查 `invite_batches.revoked == 0` 且 `users[sub].auto_renew == 1` 时，按 `users[sub].token_ttl_days`（≤ 180 天）续满新周期；若批次已作废或 `auto_renew == 0`（固定时长体验码）则返回 `403 {"code":"fixed_term"}`；
    4. 新证 `tier` / `max_hosts` 实时取自 `users[sub]`，遵循四步编排现场签发并推进 `users[sub].renewed_until = max(old, new_exp)`；
  - **客户端错峰调度与控制面平滑刷新（PC daemon & Android App）**：
    - 仅当持有官方 `ift1` 且满足 **`now - cert.iat >= 7天 + deterministicJitter(nodeID_or_deviceFP, 0..48h)`**（或剩余 `< 30天` 且 `now - cert.iat >= 24h`）时后台静默触发 1 次；
    - **PC 端平滑刷新防常驻 90 天误停**：自动续期成功后原子更新磁盘与内存凭证；若 `activeTotal == 0`（无活跃数据会话），**立即平滑重连 `/v1/pc` 刷新 Relay 侧 `jti/certIAT/certExp`**；若 `activeTotal > 0`，置 `pendingControlRefresh = true` 待活跃会话归零（或距旧 `certExp < 24h`）时触发重连；且收到 Close `4011` 时先比对 `latestJTI != connJTI && now < latestExp`——若已有更新有效证则严禁进入终态，立即以新证重连；
    - **Android 端热同步**：原子更新 `passports.json.accounts[sub]` 后同步通知 `tsnet-bridge` 刷新对应 `sub` 的运行中内存凭证（若正处于 `token_expired` 终态则立即唤醒重连）；
    - 失败则按至少 6 小时退避（收到 `star_required`/`fixed_term` 则至少 7 天不再尝试，且仅在剩余 `< 14天` 时温和提醒用户）。
- **Android 手机端 PKCE + `mobile_nonce` 防劫持回调**：
  - App 启动 Chrome Custom Tabs 前在进程内存生成 256-bit `code_verifier` 与 128-bit `mobile_nonce`（TTL 5 分钟、单次有效），向授权页传 `code_challenge = b64url(SHA256(code_verifier))` 与 `mobile_nonce`；
  - 授权通过后，`AuthDO` 在 `mobile_exchanges` 写入零私钥审批记录（TTL 60s），回调 `iflyterm://auth?exchange=<64hex>&nonce=<32hex>`（绝不将明文 `ift1` 放进 DeepLink；后续可叠加 `/.well-known/assetlinks.json` HTTPS App Links 双保险）；
  - App 收到回调立即清空 `intent.data`，**先验证内存存在未过期且匹配的 `mobile_nonce`**（否则静默丢弃），再携 `code_verifier` 调 `POST /v1/auth/mobile/exchange`，`AuthDO` 验 `SHA256(code_verifier) == stored_code_challenge` 后原子消费、更新 `users[sub].renewed_until` 并现场签发手机专属 `ift1` 返回！

#### 3) 渠道 B：管理员批量邀请码 + 同 `sub` 续期 + 高熵跨机转移
- **管理端批量生成（Cloudflare Access 保护：`POST /admin/invites/batch` + `/admin` UI）**：
  - 一次生成 `1..100` 个邀请码（配 `batch_note`、`tier`、`max_hosts`、`code_ttl_days`、`token_ttl_days`、`auto_renew` 默认 `true`），仅存 `SHA-256` + `code_hint`，一次性返回明文清单（CSV 导出对 `batch_note` 首字符 `= + - @` 做防公式注入转义）；
  - 支持 `GET /admin/invites/batches`、按批次撤销 `POST /admin/invites/batch/revoke`、按 `(batch_id, seq)` 撤销单码、按 `sub` 封禁。
- **首次兑换（`POST /v1/auth/invite/redeem` 与网页兑换）**：
  - 单 IP 每分钟 ≤ 3 次、连续 5 次无效码封 15 分钟；网页表单叠加同源与 `__Host-ift_csrf`；
  - `transactionSync` 原子消费邀请码，分配新 `sub = inv:<16hex>`、写入 `users[sub]` 的 `invite_batch_id = batch.batch_id`、`token_ttl_days = batch.token_ttl_days`、`auto_renew = batch.auto_renew` 与 `renewed_until = now + token_ttl_days*86400`，现场签发独立 `ift1` 返回。
- **同 `sub` 续期与多设备同步（彻底解决邀请码续期断链）**：
  - **`POST /v1/auth/invite/renew`**（经 `canonical_auth_v1` 鉴权，允许过期 30 天宽限期内自证原 `sub`）：
    - 仅允许 `users[sub].source == "invite"` 调用（GitHub 账号直接重走 Star 复查即可）；
    - 等级约束：禁止用 `free` 邀请码降级 `vip` 账号；允许同级续期，或用 `vip` 邀请码将 `free` 邀请账号升级为 `vip`（同步更新 `users[sub].tier` 与 `max_hosts`）；
    - 原子消费新邀请码，**保留原 `sub`**，同步更新 `users[sub]` 的 `invite_batch_id = batch.batch_id`、`token_ttl_days = batch.token_ttl_days`、`auto_renew = batch.auto_renew`，计算 `new_exp = min(now + 180天, max(old_renewed_until, now + token_ttl_days*86400))`（确保 `new_exp > now` 且短码绝不缩短剩余有效期），更新 `users[sub].renewed_until = new_exp` 并现场签发新周期 `ift1`；
  - **`POST /v1/auth/refresh`**（经 `canonical_auth_v1` 鉴权，允许过期 30 天宽限期内）：
    - 准入条件强制校验 **`users[sub].renewed_until > caller_cert.exp && users[sub].renewed_until > now + 600`**（彻底杜绝签出 `exp < iat` 倒挂证！）；
    - 新证的 `tier`、`max_hosts` **实时取自 `users[sub]`**（防止管理员调整/降级后旧 `tier` 残留），`exp = min(users[sub].renewed_until, now + 180天)`——**账号在一端续期，其余已配对 PC 与手机均可自动/一键同步，0 重配恢复**！
- **跨第 2/3 台电脑安全转移**：
  - 已激活电脑运行 `iflyterm relay transfer` 调 `POST /v1/auth/delegate-pc`（`canonical_auth_v1` 鉴权、`scope=="full"`、单 `sub` 每小时 ≤ 5 次），生成 5 分钟一次性 **80-bit `TR-XXXX-XXXX-XXXX-XXXX`** 转移码（存 `SHA-256`，记录 `parent_jti`、`created_at` 与 `parent_exp = caller_cert.exp`）；
  - 新电脑运行 `iflyterm relay login --transfer` 调 **`POST /v1/auth/transfer/redeem`**（单 IP 3 次/分、连续 5 次封 15 分 + 全局失败熔断；`transactionSync` 原子消费前**实时复检 `!users[sub].banned`、`!issued_certs[parent_jti].revoked`、`created_at > sub_revoked_before[sub]` 与 `parent_exp > now + 600`**，封死 5 分钟在途转移码绕过吊销），现场签发同 `sub` 新独立 `(jti_pc2, seed_pc2)`，**严格继承 `new_cert.exp = parent_exp`**（绝不放大有效期）。

#### 4) 无私钥泄露配对闭环：`pair-ticket` + 按需 `delegate-mobile`
- **路径判定规则（按 PC 当前凭证类型，而非域名）**：当 PC 当前配置的凭证为 **`ift1` 通行证**时，一律走下述 `pt` + 按需 `delegate-mobile` 路径；当 PC 配置为 **Mode 1 静态令牌**（无论是连官方 `wss://relay-term.ifly.qzz.io:18445/v1` 还是自建 Relay）时，保持原有 `rt=<static_token>` 路径，不调用 `auth.ifly.qzz.io`。
1. **配对前申请 5 分钟入场票据**：PC 持 `ift1` 运行 `iflyterm pair --relay` 时，经 `canonical_auth_v1` 调 `POST /v1/auth/pair-ticket`（带 `node_id`，单 `sub` 每小时 ≤ 15 次），获取 5 分钟有效、`scope: "pair_only"`、`bind_node: <node_id>` 的票据 `pt`；
2. **零长期私钥配对链接**：`iflyterm://pair?v=1&mode=relay&relay=...&node=...&fp=...&code=...&pt=<5min_pair_only>&name=<pc_name>`（5 分钟自动作废，有效期内也仅限该 PC 的 `purpose=pair`）；
3. **两阶段提交 + 官方域隔离 + 按需内层 mTLS 交付**：
   - **官方凭证域隔离铁律**：客户端（Android & PC）**仅当目标 `relayUrl` 命中经离线根验签的官方目录节点（`official == true`，或冷启动默认 `wss://relay-term.ifly.qzz.io:18445/v1`）**时，才允许携带 `passports.json` 官方通行证或写入 `HostProfile.relaySub`；非官方自建地址一律只走 `rt=`/`secret.json`，绝不向第三方 Relay 发送官方 `X-TT-Cert`；
   - **Android 预检 `pt`**：在解析 `pt.sub` 决定 `need_passport` 之前，Android 必须先校验目标 `relayUrl` 属于官方节点，并用离线根信任包强验 `pt` 的 `issuer_sig`、`scope == "pair_only"`、`bind_node == node` 与 `now < pt.exp`；验证通过后再查 `passports.json.accounts[pt.sub]` 是否已有剩余 > 14 天的有效证，有则置 `PairReq.need_passport = false` 跳过委派；
   - **PC 端 `handlePairConn` 读写死线分离与两阶段提交**：
     - 严格使用独立 `SetReadDeadline` / `SetWriteDeadline`（不再使用现网 `relay_client.go:940` 的 `SetDeadline`）；读 `PairReq` 设 5s 读死线；
     - 在 `authMu` 内验 `PairProof`：若 `ps.inFlight == true` 直接设 5s 写死线返回 `error_code: "pair_in_progress"` 且**不递增 `ps.attempts`**；校验通过后置 `ps.inFlight = true`（**暂不落盘设备、暂不置 `ps.consumed = true`**），立即释放 `authMu`；
     - 若 `need_passport == true`：无锁以独立 6s 超时经 `canonical_auth_v1` 调 `POST /v1/auth/delegate-mobile`（新证强制 **`new_cert.exp = caller_cert.exp`**；失败则清 `ps.inFlight`、设 5s 写死线返回 `error_code: "delegate_failed"` 且不消费配对码）；
     - 成功后短暂持 `authMu` 复检并原子落盘 `authorized_devices.json` + `ps.consumed = true; ps.finish()` → 解锁后设 `SetWriteDeadline(+10s)` 写回 `PairResp`（含 `RelayPassport`，帧体约 1.8 KiB < `MaxPairFrameSize = 8 KiB`）；
   - Android `tsnet-bridge` 握手后设独立 15s 读死线接收 `PairResp`；收到 `RelayPassport` 后强制经离线根信任包验证 `issuer_sig`、`scope=="full"`、`now < exp` 与 **`RelayPassport.sub == pt.sub`**，按 `sub` 存入多账号 `passports.json`。

#### 5) 吊销列表接口 `GET /v1/revocations.json`（严格单调递增 + 多 PoP 持久信封一致 + 硬过期）
- 统一采用原始字节 Base64URL 信封，域前缀 `"iflyterm-revocations-v1\x00"`，由独立 `REVOCATION_PRIVATE_KEY` 签名：
  ```json
  { "kind": "revocations", "kid": "r1", "payload": "<base64url raw JSON>", "sig": "<base64url 64B>" }
  ```
- Payload 含 `version: 1`、`serial`、`issued_at`、`expires_at`（`expires_at - issued_at <= 24h`）、`revoked_jtis`、`revoked_subs`、`sub_revoked_before`；三项总条数硬上限 **`8,000` 条**，响应体硬上限 **`1 MiB`**（导出时仅包含 `exp >= now - 300` 的未自然过期被吊销 `jti`，不占用 Relay 配额，但 `issued_certs` 库表仍保留满 31 天供宽限期查库）；
- **无歧义单调递增与多 PoP 一致性**：`AuthDO` 的 `meta` 表**持久化缓存当前已签名的完整 `revocations_envelope`（含 `issued_at`）**，**仅在以下 3 种事件发生时**重新签发并执行 `serial++`：① 新增/变更吊销；② Alarm 清理了已导出过的过期 `jti`；③ 距上次 `issued_at >= 6h`（由 `GET /v1/revocations.json` 回源惰性触发 + `AuthDO` 小时级 Alarm 兜底共同保障，绝不因 24h 无新吊销而过期）。正常 60s 边缘缓存过期回源直接原样返回 `meta.revocations_envelope`，保证全球多 Cloudflare PoP 逐字节一致、绝不引发 `serial` 漂移！
- Relay 端防回滚严格校验 **`new.serial > current.serial || bytes.Equal(newPayloadRaw, curPayloadRaw)`**；持久化完整签名信封至 `/var/lib/iflyterm-relay/revocations.cache.json`（启动强制重新验签）；同步请求强制 HTTPS、禁重定向、5s 超时；持续失联超 `expires_at`（24h）后 Mode 1 静态 VIP 继续放行，Mode 2 免费池 Fail-Closed 并在看板高亮告警；同步支持本地 `--revoked-file` + `SIGHUP` 离线应急叠加。

---

## 6. 多 Relay 节点与离线根信任链设计（对齐 `remote-assist-tool`）

### 6.1 离线双根信任包与节点目录（`GET /v1/directory.json`）
- **双离线根公钥（内置在 Relay、PC 与 Android `tsnet-bridge` 二进制中）**：`primary` + `backup` 两把 Ed25519 公钥（私钥离线冷存，绝不入库）。
- **信封格式**（总大小 ≤ 64 KiB，域前缀 `"iflyterm-directory-v1\x00"`）：
  `{ "kind": "directory", "signer": "primary", "payload": "<base64url raw JSON>", "sig": "<base64url 64B>" }`
- **Payload 结构**（节点 ≤ 32 个，`expires_at - issued_at <= 180天`）：
  ```json
  {
    "version": 1,
    "serial": 1,
    "issued_at": 1735190000,
    "expires_at": 1742966000,
    "policy": "prefer-default",
    "default_node": "main",
    "issuer_pubkeys": { "k1": "<base64url 32B>" },
    "revocation_pubkeys": { "r1": "<base64url 32B>" },
    "revoked_kids": [],
    "nodes": [
      { "id": "main", "name": "官方默认节点", "region": "global", "url": "wss://relay-term.ifly.qzz.io:18445/v1", "status": "active", "weight": 100, "official": true }
    ]
  }
  ```
- **密钥治理与一期边界**：热密钥 `k1`/`r1` 疑似泄露时，离线根签发 `serial+1` 将其纳入 `revoked_kids` 并启用 `k2`/`r2`（Relay 同步即清退）；v1 阶段官方节点 ≤ 3 个，有意不引入 `StatusKey`，若 `primary` 泄露则启用 `backup` 根并随小版本更新内置吊销。

### 6.2 防回滚校验、冷启动兜底与节点生命周期
1. **三端防回滚缓存**：Relay（`/var/lib/iflyterm-relay/directory.cache.json`）、PC（`<stateRootDir>/directory.cache.json`）与 Android（`noBackupFilesDir/relay-state/directory.cache.json`）均保存完整签名信封，加载/更新强制校验：`signer ∈ {"primary","backup"}`、验签通过、`version==1`、`issued_at <= now+300s`、`now < expires_at`、`expires_at - issued_at <= 180天`、`new.serial > cur.serial || bytes.Equal(newPayloadRaw, curPayloadRaw)`。
2. **冷启动防循环依赖与误杀兜底**：
   - **Relay 冷启动**：同时支持 `--issuer-pubkey-file` 与 **`--revocation-pubkey-file`**（均支持 `SIGHUP` 热重载），消除无 `directory.cache.json` 时无法验签 `revocations.cache.json` 的循环依赖；启动时先加载本地缓存，无有效吊销缓存时**同步执行一次 5s 超时首拉**，失败则后台快速指数重试（`5s → 15s → 30s → 5min`），未拿到有效吊销表前免费池 Fail-Closed、Mode 1 静态 VIP 正常放行，`install-relay.sh` 部署验收步骤校验首拉成功；
   - **PC / Android 冷启动**：已有 `relay-config.json` / 本地缓存时直接工作，不因 `auth.ifly.qzz.io` 短暂不可达阻塞启动；无目录缓存时安全回退内置默认地址 `wss://relay-term.ifly.qzz.io:18445/v1`（及内置种子热公钥，仅用于验签且可被更高 `serial` 目录覆盖）；目录距过期 `< 14天` 时在状态与看板发出续签预警，超期后仍允许已配置连接运行但停止采信该目录新增节点。
3. **`nodes[].url` 强校验**：必须 `wss://`、无 userinfo/query/fragment、路径仅空或 `/v1`、禁回环/RFC1918 私有/链路本地 IP 字面量。
4. **节点状态**：`active`（参与新配对选优）、`draining`（存量保持并在 `relay status` 提示迁移）、`disabled`（拒新连，提示 `iflyterm pair --relay` 迁往健康节点）。显式传 `--relay-url` 的自建用户完全绕过官方目录与 Auth。

---

## 7. 服务端运维、PC 端、Android 端与安装脚本全链路设计

### 7.1 `iflyterm-relay` 部署与小内存 VPS 适配
- **systemd 单元（`server/deploy/relay/tailterm-relay.service` & `install-relay.sh`）**：
  - 使用原生 **`StateDirectory=iflyterm-relay` + `StateDirectoryMode=0750`**（在 `ProtectSystem=strict` 下自动创建并授权 `/var/lib/iflyterm-relay`）；
  - 内存护栏调整为 `Environment="GOMEMLIMIT=128MiB"`、`MemoryHigh=160M`、`MemoryMax=192M`（适配 512 MiB~1 GiB VPS 的多租户账本与吊销同步）；
  - 启动参数支持 `--state-dir`、`--issuer-pubkey-file`、`--revocation-pubkey-file`、`--revocations-url`、`--directory-url`、`--revoked-file`、`--static-vip-owner-sub`、`--public-max-nodes 48`、`--public-max-sessions 96`、`--public-max-sessions-per-node 4`、`--max-sessions-per-user 6`、`--max-nodes-per-ip 12`、`--max-tcp-per-ip 32`、`--binding-ttl 720h`；
  - `SIGHUP` 热重载 TLS、`--token-file`、`--issuer-pubkey-file`、`--revocation-pubkey-file`、`--revoked-file`；`SIGTERM` 后同步 `srv.FlushState()`；
  - `admin.go` 看板展示 VIP/Free 槽位占用、绑定总用户数、吊销表与目录 `serial`/过期倒计时（硬过期高亮告警）。

### 7.2 安装脚本与 PC 端全链路闭环
1. **安装脚本（仓库路径 `server/scripts/install.sh`、`server/scripts/install.ps1`、`server/scripts/uninstall.sh`，发布包路径 `./scripts/...`）**：
   - 对外主推一键命令：macOS/Linux 为 `./scripts/install.sh --pair`（或 `./scripts/install.sh && ~/.local/bin/iflyterm pair --relay --wait`）；Windows 为 `.\scripts\install.ps1 -Pair`（脚本内同时更新当前会话 `$env:Path`）；
   - `install.sh` 按 `$SHELL` 仅修改用户实际使用的配置（zsh 改 `~/.zshrc`，bash 改 `~/.bashrc` 或 `~/.bash_profile`），带 `# iFlyTerm PATH` 标记并在 `uninstall.sh` 同步无痕清理；
   - 重启服务后循环调用 `"${TARGET_BIN}" relay status --json`（验证本地管理面真实可达且 PID 存活，最多 5s）才退出；`pair --relay` 内置 3s（250ms 步长）重试。
2. **PC 端 `RelayManager` 与 CLI 对齐**：
   - `RelayManager` 新增 `StartOrReloadWithRebind(cfg, rebindOnce bool)`（`rebindOnce` 仅首轮生效，绝不落盘；切 `RelayURL` 或切 `sub` 时调用 `closeAllActiveSessions()`）；
   - 收到本地 `token_expired` 或 Close `4009/4010/4011` 立即停止重连并关闭 `attemptDoneCh` 唤醒 `WaitRegistered`（锁内复检 `m.connected`/`m.terminalErr`）；
   - `handlePairStart` 在 `!st.Connected` 时、以及 `iflyterm relay login` 热加载时均调用 `StartOrReloadWithRebind(cfg, true)`；`relay_admin.go` 返回结构化 `error_code`，CLI 捕获 `host_limit_reached` 后主动调 `GET /v1/bindings` 展示带 `host_label` + `last_seen` 的已绑表格并给出解绑指引；
   - 凭证输入默认推荐无参设备授权或 `--token-stdin` / `--invite-stdin` / `--token-file` / 环境变量防 Shell 历史泄露；新增 `iflyterm relay login / hosts / unbind / transfer`。

### 7.3 Android 端多账号通行证、深链安全与主动解绑闭环
1. **按 `sub` 分键的多账号账本 `noBackupFilesDir/relay-account/passports.json`（`0600` 原子写）**：
   - 结构：`{ "primary_sub": "gh:...", "accounts": { "<sub1>": { "passport": "ift1...", "tier": "...", "exp": ... } } }`；
   - `HostProfile` 新增 `relaySub: String = ""`：`relaySub` 非空时精准按 `host.relaySub` 路由对应账号通行证；为空时回退单主机 `hosts/<hostId>/secret.json`（兼容自建与静态 VIP）；
   - 删除单台主机**绝不删除** `passports.json` 账号条目；配对异号 PC 时弹窗醒目提示并独立按新 `sub` 保存，绝不静默覆盖现有账号导致旧主机断连；`ParsedPair` 严格拆分 `pairTicket`（`pt=`，仅内存使用永不落盘）与 `relayToken`（`rt=`，仅自建落盘）。
2. **DeepLink、App 扫码批准新电脑与后台无感续期**：
   - `AndroidManifest.xml` 增加 `<data android:scheme="iflyterm" android:host="auth" />`；`MainActivity` 拆分 `handleDeepLinkIntent` 按 `host` 分流；
   - **扫一扫兼容新电脑授权二维码**：`QrScanActivity` 扫到 `https://auth.ifly.qzz.io/authorize?code=XXXX-YYYY` 时，若本地已有有效官方账号则弹模态确认框并调 `POST /v1/auth/device/approve-by-app` 秒批新电脑（免开浏览器）；
   - **后台每周随机错峰自动续期**：App 启动/切前台时检测 `now - cert.iat >= 7天 + deterministicJitter(deviceFP, 0..48h)` 静默调用 `POST /v1/auth/auto-renew` 热更新 `passports.json`，用户日常零感知；
   - 仅当自动续期因取消 Star 或固定时长码被拒且距过期 `< 14天` 时展示温和提醒；`now >= exp` 置终态 `token_expired`（`tsnet-bridge` 对 `token_expired` / `not_bound` / `unbound` 快速失败），顶部横幅支持一键 `refresh` / GitHub PKCE / `invite/renew` 恢复。
3. **删除主机联动主动解绑与名额管理（严格区分官方 vs 自建，防止 `404` 静默泄漏名额）**：
   - 删除 Relay 主机弹窗提示并禁用重复点击，按 `host.relaySub` 分流：
     - **官方 `ift1` 主机（`host.relaySub.isNotBlank()`）**：先本地检查 `passports.json.accounts[relaySub]` 的 `exp`（已过期直接提示先刷新通行证再解绑），有效则 5 秒超时调用 `nativeRelayUnbind`；仅 `200` 视为解绑成功并执行 `deleteHostAsync(hostId)`；**收到 `404` 严禁视为成功**（因官方 Relay 鉴权失败/限流/吊销表故障均返回静默 `404`），明确提示「云端解绑被拒绝（通行证可能已失效或暂时受限），云端名额未释放」，提供「刷新通行证后重试 / 重试 / 仅删除本地（稍后在名额管理补解绑）」选项；
     - **自建/静态令牌主机（`host.relaySub.isBlank()`）**：尝试调用 `nativeRelayUnbind`，`200` 或 `404`（旧版/自建不支持）均直接执行 `deleteHostAsync(hostId)`；网络超时提供「重试 / 仅删除本地」。
   - 「中转名额管理」页按所选账号调 `nativeRelayListBindings` 展示云端所有绑定主机（含 `host_label`、在线状态、`last_seen`）并支持一键远程解绑。
4. **全三端凭证脱敏铁律**：
   PC Go、Android `tsnet-bridge`、`DiagLogStore`、OkHttp 拦截器统一脱敏正则：
   `ift1(?:\.|%2e)[A-Za-z0-9_-]+(?:\.|%2e)[A-Za-z0-9_-]+(?:(?:\.|%2e)[A-Za-z0-9_-]+)?`、`X-TT-Cert:\s*[^\s]+`、`pt=`、`rt=`、`code=`、`exchange=`、`device_code`、`access_token`、`code_verifier`、`(?:IFT|TR)-[0-9A-Za-z-]+`。

---

## 8. 威胁模型与安全审计矩阵

| 威胁场景 | 攻击者能力 | 防护机制 |
|---|---|---|
| **T1: 业务密文窃听/篡改** | 攻破 `auth.ifly.qzz.io` 或 `relay-term.ifly.qzz.io:18445` | 零信任 E2EE 边界零变化：内层 TLS 1.3 双向 SPKI 钉扎 mTLS（禁用 Tickets），Auth 与 Relay 均无明文可见性也无法伪造 PC/手机身份。 |
| **T2: 免费用户刷满 Nonce 表打垮 VIP** | 持合法免费 `ift1` 高频发唯一 Nonce 请求 | `vipNonces`（2,000）与 `freeNonces`（10,000）物理隔离；单免费 `sub` 限 60 条活跃 Nonce + 独立令牌桶，超限静默拒绝不罚源 IP。 |
| **T3: GitHub OAuth Login CSRF / 手机深链劫持** | 诱导点击恶意授权链接或同机恶意 App 劫持 `iflyterm://auth` | 网页流强制 `Origin`/`Sec-Fetch-Site`/CSRF + `__Host-ift_oauth_bind` 强绑定 `state` + `CSP frame-ancestors 'none'`；手机深链强制 PKCE (`code_challenge`/`code_verifier`) + 进程内存一次性 `mobile_nonce`。 |
| **T4: 聊天记录泄露配对链接或 `pt` 提权** | 获取已发出的 `iflyterm://pair?...` 并试图拿 `pt` 换长期证 | 配对链接仅含 5 分钟 `scope=pair_only` + 绑定单 `node_id` 的 `pt`；Auth 全部委派接口强制 `scope=="full"` + `canonical_auth_v1` + `auth_nonces`，彻底封死提权。 |
| **T5: 委派自我续期绕过 Star 复查 / 邀请码过期** | 取消 Star 后反复调 `delegate-mobile` / `delegate-pc` 续命 | 委派新证强制严格继承 `new_cert.exp = caller_cert.exp`（且 `refresh` 仅可同步 `users[sub].renewed_until`），唯有重查 Star 或消费新邀请码才可推进到期日。 |
| **T6: 异号/恶意 PC 通过 `PairResp` 覆盖手机全局账号** | 诱导扫码配对他人 PC 下发异号 `RelayPassport` | Android 端用离线根信任包强验 `issuer_sig`、`scope=="full"` 与 `RelayPassport.sub == pt.sub`，按 `sub` 分键存于多账号 `passports.json`，绝不覆写原有账号。 |
| **T7: 吊销列表冻结 / 回滚 / 热私钥失陷反锁** | 阻断拉取、重放旧列表或窃取在线热私钥 | 独立 `REVOCATION_KEY` 签名、强制 `expires_at ≤ 24h` + 每次重签 `serial++` + 重启验签；过期后免费池 Fail-Closed；离线双根支持 `revoked_kids` 一键废除泄露热密钥。 |
| **T8: 跨账号在线探测 / 解绑 TOCTOU / `fsync` DoS** | 探测他人 `node_id`、解绑并发建连、伪造 `node_id` 刷解绑 | `/v1/connect` 先查账本消除 Oracle；`stateMu` 内原子踢断控制面 + pending + `activeBridges`；`was_bound==false` 零写墓碑零写盘；`persistMu` 流式刷盘不阻塞 `stateMu`。 |
| **T9: 邀请码 / 转移码爆破 / 数据库泄露窃 `user_seed`** | 枚举邀请码/转移码或读取 `AuthDO` SQLite | 80-bit 标准 Crockford Base32 + 仅存 `SHA-256` + 单 IP/全局限频熔断 + `transactionSync` 原子消费；`user_seed` 现场签发零落盘、零内存驻留。 |

---

## 9. 分阶段实施路线与验证标准

### 阶段一：共享协议、离线根目录与 `iflyterm-relay` 服务端改造（`server/`）
- `internal/relayproto`：4 段/3 段 `ift1` Strict 编解码、`canonical_v2`、`canonical_auth_v1`、`tailterm-relay-reg-v2`（含 `rebind`/`host_label`）、固定跨端测试向量。
- `internal/relaydir`：离线双根验签、签名目录与信任包解析、防回滚持久化与 URL 强校验。
- `cmd/tailterm-relay`：双模鉴权、双隔离 Nonce 表、`subLimiters`、Mode 2 CPU 限流 + `verifiedCertCache` LRU、`BindingStore` + 流式 `LocalFileBindingStore`、`activeBridges`（`sync.Once`）与 `kickNodeLocked`/`kickRevoked`、`POST /v1/unbind`（Free+VIP）、`GET /v1/bindings`、Close `4009~4012`、吊销表与目录冷启动首拉 + 快速重试 + 硬过期 Fail-Closed、`admin.go` 看板、`tailterm-relay.service`（`StateDirectory` + `GOMEMLIMIT=128MiB`）。
- 验收：`go test -race ./...` 覆盖全部安全/并发/边界用例。

### 阶段二：Cloudflare Worker 发证、批量邀请码与目录中心（`proxy-worker/iflyterm-auth/`）
- 新建独立 Worker（`[exports.AuthDO]` SQLite + Web Crypto PKCS#8/JWK 现场签发 Ed25519 + 零私钥元数据落盘）；
- 实现 GitHub App OAuth + Star 校验（含 `state_binder` / `__Host-ift_pending` / Android PKCE + `mobile_nonce`）、批量邀请码管理与兑换/同 `sub` 续期、`refresh`、`pair-ticket`、`delegate-mobile`、`delegate-pc` + `transfer/redeem`（全部强校验 `canonical_auth_v1` + `auth_nonces` + `scope=="full"` + `exp` 封顶）、独立 `REVOCATION_KEY` 每次重签 `serial++` 的 `/v1/revocations.json` 与边缘缓存 `/v1/directory.json`；
- 验收：`node --test` 全量单测 + Node ↔ Go 跨语言 Ed25519/PKCS#8/JWK 互验签测试向量 100% 通过。

### 阶段三：PC 端、Android 端与安装脚本全链路打通
- PC 端：内置默认 `wss://relay-term.ifly.qzz.io:18445/v1` + `https://auth.ifly.qzz.io` + 离线双根公钥；`pair --relay` 自动领证 / `--invite` / `pair-ticket` / 两阶段按需 `delegate-mobile`；`relay login / hosts / unbind / transfer`；`StartOrReloadWithRebind` 与终态快速唤醒；`server/scripts/install.sh --pair` / `install.ps1 -Pair` / `uninstall.sh` 升级；
- Android 端：`tsnet-bridge` 镜像实现离线根信任包 + v2 Ed25519 签名 + `nativeRelayUnbind` / `nativeRelayListBindings` + `PairReq.need_passport` / 15s 读死线（同步更新 `.github/workflows/release.yml` 显式单测文件列表，并用跨端固定测试向量校验 Worker / Server / Android 三端一致）；多账号 `passports.json` + `HostProfile.relaySub`（含旧主机覆写配对时清理旧 `secret.json` 并保留既有状态清理调用）+ `AndroidManifest` `host="auth"` PKCE 深链 + `QrScanActivity` 扫码秒批 + 后台错峰自动续期 + 删除联动主动解绑 + 「中转名额管理」+ 全链路脱敏；
- 验收：Go E2E 集成测试 + `rbuild` 远端构建 Android APK + 真机全流程闭环验收。
