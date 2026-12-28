# iFlyTerm 公网中转密钥体系、离线双根治理与部署运维手册

> 本文档面向项目维护者与自建运维人员，系统说明 iFlyTerm 公网中转（`auth.ifly.qzz.io` + `relay-term.ifly.qzz.io:18445`）的**离线双根信任链**、**热密钥轮换与应急止损**、以及**首次部署与日常运维操作**。文档中不包含任何私钥或个人敏感凭据。

---

## 1. 密钥体系全景与分层职责

iFlyTerm 采用「**离线双根信任锚 + 在线双热密钥隔离**」架构，将高风险私钥彻底离线化，同时把日常签发与吊销职责解耦：

| 层级 | 密钥名称 | 标识 | 存放位置 | 核心职责 |
|---|---|---|---|---|
| **离线信任根（冷）** | **主根 `primary`** | `signer: "primary"` | **纯离线冷存**（密码管理器 / 加密 U 盘，绝不上网） | 签发官方 `directory.json`（声明受信任的在线热公钥 `k1`/`r1`、废除名单 `revoked_kids`、以及官方中转节点目录）。 |
| **离线信任根（冷）** | **备根 `backup`** | `signer: "backup"` | **异地独立离线冷存**（与主根物理隔离） | **灾备接管**：仅在 `primary` 丢失、损坏或疑似泄露时启用，无缝签发更高 `serial` 的 `directory.json` 接管全网信任。 |
| **在线热密钥（热）** | **发证密钥 (`ISSUER`)** | `kid: "k1"` | Cloudflare Worker Secret `ISSUER_PRIVATE_KEY_B64` | 签发用户 `ift1` 通行证与 5 分钟 `pair_only` 入场票据。**不参与**吊销列表签名。 |
| **在线热密钥（热）** | **吊销密钥 (`REVOCATION`)** | `kid: "r1"` | Cloudflare Worker Secret `REVOCATION_PRIVATE_KEY_B64` | 专职签发 `/v1/revocations.json`（24h 硬过期 + `serial++` 防回滚）。即使 `k1` 泄露也能独立发布吊销列表。 |
| **会话加密密钥（热）** | **`SESSION_MASTER_KEY`** | — | Cloudflare Worker Secret `SESSION_MASTER_KEY` | 经 HKDF-SHA256 派生 CSRF HMAC 密钥与 5 分钟未 Star 复查加密 Cookie (`__Host-ift_pending`) 的 AES-256-GCM 密钥。 |

> **零信任边界重申**：上述所有密钥**仅用于公网中转的外层准入与目录信任**。终端/聊天业务数据仍走内层 TLS 1.3 双向 SPKI 钉扎 mTLS 端到端加密——即便全部在线密钥泄露，中转服务器与发证中心也**无法解密任何明文流量，也无法伪造已配对 PC 或手机的身份**。

---

## 2. 离线双根（`primary` / `backup`）到底有什么用？什么时候用？

所有官方构建的 PC 端（`server/internal/relaydir/types.go`）、中转服务端（`tailterm-relay`）与 Android 端（`android/tsnet-bridge/relay_passport.go`）在编译时均内置了 **`primary` + `backup` 两把离线根公钥**。客户端只信任这两把根签名的 `directory.json`。

### 2.1 什么时候使用「主根 `primary`」？（常规与热钥应急）

| 场景 | 触发时机 | 操作说明 |
|---|---|---|
| **① 首次初始化发布** | 刚部署完 `auth.ifly.qzz.io` | 使用 `primary` 签发 `serial = 1` 的 `directory.json`，包含初始 `k1`、`r1` 公钥与默认节点 `wss://relay-term.ifly.qzz.io:18445/v1`，上传至 `/admin/directory`。 |
| **② 180 天目录例行续签** | `directory.json` 有效期上限 180 天（半年）；剩余 `< 14 天` 时看板与状态告警 | 保持节点与公钥不变，将 `--serial` 加 1，使用 `primary` 重新离线签发一份 180 天有效的新 `directory.json` 并发布。 |
| **③ 新增 / 扩容 / 下线中转节点** | 新增第二/三个区域节点（如新加坡/日本/欧洲），或将旧节点切换为 `draining` / `disabled` | 修改 `--node` 列表并令 `--serial` 加 1，用 `primary` 签发发布。PC 与 Android 端会在目录同步后自动识别新官方节点（含官方域隔离校验）。 |
| **④ 在线热私钥 `k1` / `r1` 轮换或疑似泄露** | 定期轮换，或怀疑 Cloudflare Worker 中的 `k1` / `r1` 私钥泄露 | 1) 生成新热密钥 `k2`（或 `r2`）并更新 Worker Secret 与 `ISSUER_KID` / `REVOCATION_KID`；<br>2) 使用 `primary` 签发 `serial + 1` 的新目录：在 `issuer_pubkeys` / `revocation_pubkeys` 中加入新公钥，并将泄露的旧 `k1` / `r1` 加入 `--revoked-kid`；<br>3) 发布后，全网 Relay 同步目录即秒级清退所有由旧 `kid` 签发的活跃连接。 |

### 2.2 什么时候使用「备根 `backup`」？（灾难接管）

**平时永远不要动 `backup` 私钥，应与 `primary` 分开异地冷存。** 仅在以下两种极端场景启用：

1. **`primary` 离线私钥丢失或损坏**：无法再签发新 `directory.json`（导致 180 天后目录过期、无法新增节点或轮换热密钥）。
2. **`primary` 离线私钥疑似泄露**：担心攻击者签发恶意 `directory.json` 注入假节点或假发证公钥。

**应急接管流程**：
1. 取出异地冷存的 `root-backup.seed.b64`；
2. 用 `--signer backup` 和更高的 `--serial`（严格大于现网 `serial`）签发新 `directory.json` 并发布到 `/admin/directory` —— 全网存量 PC / Android / Relay 无需升级软件即可立即验证并采信；
3. 若发生 `primary` 泄露，随后尽快生成一对全新的离线双根公钥、发布客户端小版本移除已泄露的旧 `primary` 公钥并升级内置根。

---

## 3. 离线签发 `directory.json` 操作命令

发证仓库内置了零外部依赖的离线签名脚本 `proxy-worker/iflyterm-auth/scripts/sign-directory.mjs`（需 Node.js 22+）。

### 3.1 常规续签或新增多节点示例（使用 `primary`）

```bash
node scripts/sign-directory.mjs \
  --signer primary \
  --root-seed-file /secure-usb/root-primary.seed.b64 \
  --serial 2 \
  --ttl-days 180 \
  --issuer-pub "k1=<ISSUER_K1_PUB_B64U>" \
  --revocation-pub "r1=<REVOCATION_R1_PUB_B64U>" \
  --node "main|官方默认节点|cn|wss://relay-term.ifly.qzz.io:18445/v1|active|100|true" \
  --node "sg|新加坡加速节点|ap-southeast|wss://relay-sg.ifly.qzz.io/v1|active|100|true" \
  --out /tmp/directory-v2.json
```

### 3.2 热密钥 `k1` 泄露应急吊销示例（写入 `revoked_kids`）

```bash
node scripts/sign-directory.mjs \
  --signer primary \
  --root-seed-file /secure-usb/root-primary.seed.b64 \
  --serial 3 \
  --ttl-days 180 \
  --issuer-pub "k2=<NEW_ISSUER_K2_PUB_B64U>" \
  --revocation-pub "r1=<REVOCATION_R1_PUB_B64U>" \
  --revoked-kid k1 \
  --node "main|官方默认节点|cn|wss://relay-term.ifly.qzz.io:18445/v1|active|100|true" \
  --out /tmp/directory-v3.json
```

### 3.3 发布签名目录至 `auth.ifly.qzz.io`

通过 Cloudflare Access 认证后，将生成的 JSON 原文 POST 至管理接口（服务端自动校验结构、64 字节签名长度及防回滚 `serial`，并立即清除 Cloudflare Edge Cache）：

```bash
curl -X POST https://auth.ifly.qzz.io/admin/directory \
  -H "Content-Type: application/json" \
  -H "Cf-Access-Jwt-Assertion: <ACCESS_JWT>" \
  --data-binary @/tmp/directory-v2.json
```

也可直接在浏览器通过 Cloudflare Access 登录 `https://auth.ifly.qzz.io/admin` 检查当前 `directory_serial`、`revocations_serial` 与 `stargazers_synced_at` 状态。

---

## 4. 首次上线部署清单（一次性配置）

### 4.1 GitHub 侧：创建最小权限 GitHub App（用于 Star 领证）

1. 打开 GitHub Settings → Developer settings → **GitHub Apps** → New GitHub App：
   - **GitHub App name**：如 `iFlyTerm Auth`
   - **Homepage URL**：`https://auth.ifly.qzz.io`
   - **Callback URL**：`https://auth.ifly.qzz.io/v1/oauth/callback`（**必须精确一致**）
   - 取消勾选 Webhook（不需要）
   - **Account permissions** → 仅开 `Starring: Read-only`（**零仓库读写权限**）
2. 创建后记录 `Client ID` 并生成 `Client secret`。
3. （可选但推荐）创建一个仅公共仓库只读的 Fine-grained PAT 作为 `GITHUB_STARS_TOKEN`，使 6 小时 Stargazers Cron 享有 5,000 req/h 限额而非匿名 60 req/h。

### 4.2 Cloudflare Zero Trust 侧：保护 `/admin/*`

1. 在 Cloudflare Zero Trust → Access → Applications 中为 `auth.ifly.qzz.io/admin*` 新建 Self-hosted 应用，策略仅放行管理员邮箱（与 `wrangler.toml` 的 `ADMIN_EMAILS` 一致）。
2. 复制该应用的 **Application Audience (AUD) Tag**，用于设置 `ACCESS_AUD` Secret。

### 4.3 Cloudflare Workers 侧：注入 Secrets 并部署 `iflyterm-auth`

在 `proxy-worker` 仓库根目录执行：

```bash
# 1. 登录 Cloudflare（若本地 token 过期）
npx wrangler login

# 2. 注入 7 个 Secrets（绝不入库）
npx wrangler secret put GITHUB_CLIENT_ID -c iflyterm-auth/wrangler.toml
npx wrangler secret put GITHUB_CLIENT_SECRET -c iflyterm-auth/wrangler.toml
npx wrangler secret put GITHUB_STARS_TOKEN -c iflyterm-auth/wrangler.toml
npx wrangler secret put ISSUER_PRIVATE_KEY_B64 -c iflyterm-auth/wrangler.toml
npx wrangler secret put REVOCATION_PRIVATE_KEY_B64 -c iflyterm-auth/wrangler.toml
npx wrangler secret put SESSION_MASTER_KEY -c iflyterm-auth/wrangler.toml
npx wrangler secret put ACCESS_AUD -c iflyterm-auth/wrangler.toml

# 3. 部署 Worker（自动绑定 auth.ifly.qzz.io 自定义域与 6h Cron）
npm run deploy:iflyterm-auth

# 4. 发布初始 directory-v1.json（见 §3.3）
```

### 4.4 Relay VPS 侧：升级并启动 `iflyterm-relay`

1. 将离线生成的**纯公钥文件**（`issuer-pubkeys.txt`、`revocation-pubkeys.txt`，不含私钥）上传至 Relay 服务器 `/etc/iflyterm-relay/`，并设置属主为 `root:iflyterm`、权限 `0640`（供 `User=iflyterm` 只读访问，禁止留作 `root:root 0640`）：
   ```bash
   sudo chown root:iflyterm /etc/iflyterm-relay/issuer-pubkeys.txt /etc/iflyterm-relay/revocation-pubkeys.txt
   sudo chmod 0640 /etc/iflyterm-relay/issuer-pubkeys.txt /etc/iflyterm-relay/revocation-pubkeys.txt
   ```
   文件内容采用 `iflyterm-relay` 约定的纯文本逐行 `kid:<base64url>` 格式（支持 `#` 注释），例如：
   ```text
   # /etc/iflyterm-relay/issuer-pubkeys.txt
   k1:<ISSUER_K1_PUB_B64U>
   ```
   ```text
   # /etc/iflyterm-relay/revocation-pubkeys.txt
   r1:<REVOCATION_R1_PUB_B64U>
   ```
2. 在 Relay 服务器编译/部署新版 `iflyterm-relay`，推荐使用 `server/deploy/relay/install-relay.sh` 安装并启用 `iflyterm-relay.service`（对应模板 `server/deploy/relay/tailterm-relay.service`，已内置 `StateDirectory=iflyterm-relay` 与 `GOMEMLIMIT=128MiB`）：
   - `--issuer-pubkey-file /etc/iflyterm-relay/issuer-pubkeys.txt`
   - `--revocation-pubkey-file /etc/iflyterm-relay/revocation-pubkeys.txt`
   - `--revoked-file /etc/iflyterm-relay/revoked.txt`（可选，供离线应急吊销热重载）
   - `--directory-url https://auth.ifly.qzz.io/v1/directory.json`
   - `--revocations-url https://auth.ifly.qzz.io/v1/revocations.json`
   - `--static-vip-owner-sub gh:<作者数字ID>`（使原有 Mode 1 静态令牌 VIP 与 Mode 2 作者账号无缝互通）
3. `systemctl daemon-reload && systemctl restart iflyterm-relay`，确认日志显示首拉 `directory.json` 与 `revocations.json` 成功且无报错。

---

## 5. 日常运维与故障排查速查

- **批量发邀请码**：浏览器打开 `https://auth.ifly.qzz.io/admin`，填写备注、数量（1~100）、等级（`free`/`vip`）、最大主机数、码有效期、证周期与是否开启自动续期，点击生成并一键下载 CSV（自动防公式注入）。
- **紧急封禁某用户或单张证**：调用 `/admin/users/ban` 或 `/admin/certs/revoke`，`auth.ifly.qzz.io` 会立即 `serial++` 重签 `/v1/revocations.json` 并清边缘缓存；Relay 同步后毫秒级踢断活跃控制面与数据桥接。
- **Relay 侧离线应急吊销**（即使 `auth.ifly.qzz.io` 不可达）：编辑 Relay 本地 `--revoked-file` 后执行 `systemctl reload iflyterm-relay`（发送 `SIGHUP` 热重载，不中断在线隧道）。
- **目录到期预警**：建议在日历设置每 **150 天**（约 5 个月）提醒一次，提前 30 天使用 `primary` 签发下一期 180 天有效期的 `directory.json`。
