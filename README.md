# iFlyTerm

**Carry your active desktop AI CLI & Windows Terminal sessions in your pocket.**

iFlyTerm consists of a lightweight cross-platform terminal mirror daemon (`iflyterm`, supporting Windows / macOS / Linux) + optional zero-trust E2EE relay (`iflyterm-relay`) in `server/`, and a native Android client (`android/`) with an embedded Go transport engine (`tsnet-bridge`).

It lets you seamlessly continue **Antigravity (`agy`) / Claude Code (`claude`) / Codex (`codex`) / pi (`pi`)** conversations and full interactive xterm terminals from your phone — with zero changes to your local desktop workflow.

---

## Core Features

- **Native Mobile Chat Experience**: Markdown rendering, collapsible Thinking blocks, folded tool-call cards with expand/collapse bars, per-block code cards with native text selection + 1-tap Copy, Context Token usage & background task monitor, queued/steer (`Alt+M`) prompts, Light & Dark theme (`DayNight`), and local state notifications (`Completed` / `Needs Review` / `Error`).
- **Built-in Raw Terminal View**: Switch any session into a live xterm.js WebView directly inside the Android app (compact mobile tab bar + `Alt+M` / `Ctrl+C` / arrow-key shortcut bar).
- **3 Flexible Transport Modes**:
  1. **Zero-Trust E2EE Public Relay (Recommended, No VPN Required)**: Works over standard HTTPS/WSS (`443` or custom port). The relay is an untrusted dumb pipe; PC and phone authenticate directly via **TLS 1.3 mutual SPKI-pinned Ed25519 mTLS (Session Tickets disabled) + yamux multiplexing**, paired once via a 128-bit channel-bound pairing URI and revocable in milliseconds (`devices revoke`).
  2. **Embedded Tailscale (`tsnet`)**: Built directly into the Android app via `libtsnetbridge.so` — no need to keep the system Tailscale VPN app running.
  3. **Direct Mode**: Connect directly over LAN (`http://192.168.x.x:7681`), Tailscale (`http://100.x.y.z:7681`), or your own HTTPS reverse proxy (`https://term.example.com`). Public internet cleartext HTTP is strictly blocked.
- **Background File Download & In-App Preview**: HTTP `Range` + `If-Range` resumable downloads with progress notifications, built-in Markdown renderer, syntax highlighter (Light/Dark), and sampled image viewer.

---

## Repository Structure

```text
iflyterm/
├── server/                     # Go cross-platform daemon (iflyterm) + Zero-Trust Relay (iflyterm-relay)
│   ├── cmd/tailterm-relay/     # Stateless single-binary public E2EE relay source (Linux / Windows)
│   ├── internal/relayproto/    # Shared E2EE mTLS, HMAC edge auth, and yamux framing protocol
│   ├── deploy/relay/           # systemd unit & one-click Linux relay installer
│   └── scripts/                # Windows (install.ps1) & macOS/Linux (install.sh) installers
├── android/                    # Native Android client (Kotlin) + Go JNI bridge (tsnet-bridge)
│   ├── app/                    # Android application (package: io.qzz.ifly.term)
│   └── tsnet-bridge/           # Go CGO library compiled to arm64-v8a libtsnetbridge.so
├── docs/
│   └── relay-e2ee-design.md    # Zero-Trust E2EE Relay architecture & threat model
└── .github/workflows/
    └── release.yml             # CI/CD: tests, native .so cross-compile, signed Release APK & binaries
```

---

## Quick Start

### 1. Desktop Server (`server/`, Windows / macOS / Linux)

**Windows**: Download `iFlyTerm-server-*-windows-amd64.zip` from [GitHub Releases](../../releases), extract it, and run in PowerShell:

```powershell
# Default: Bearer token authentication enabled
.\scripts\install.ps1

# Optional: disable token auth on trusted loopback/private Tailnet only
.\scripts\install.ps1 -NoAuth
```

**macOS / Linux**: Download `iFlyTerm-server-*-{darwin,linux}-{arm64,amd64}.tar.gz`, extract it, and run:

```bash
./scripts/install.sh
```

Check version or upgrade anytime (background auto-download also stages verified updates for next startup):

```bash
iflyterm --version
iflyterm upgrade --check
iflyterm upgrade
```

Uninstall cleanly at any time (restores Windows Terminal `settings.json` and removes background service):

```powershell
# Windows
.\scripts\uninstall.ps1
# Add -PurgeState to also delete local keys/tokens under %LOCALAPPDATA%\wt-mirror
.\scripts\uninstall.ps1 -PurgeState
```

```bash
# macOS / Linux
./scripts/uninstall.sh
```

#### Build from source

```powershell
cd server
go test ./...
go build -trimpath -ldflags "-s -w" -o iflyterm.exe .
```

### 2. Self-Host the Zero-Trust Relay (Optional, Linux / Windows VPS)

Build `iflyterm-relay` (or download from GitHub Releases):

```bash
cd server
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o iflyterm-relay ./cmd/tailterm-relay
```

Deploy on Debian/Ubuntu with systemd hardening (`GOMEMLIMIT=96MiB`, `MemoryMax=160M`):

```bash
sudo bash server/deploy/relay/install-relay.sh \
  --binary ./iflyterm-relay \
  --public-host relay.example.com \
  --tls-cert /etc/iflyterm-relay/certs/fullchain.pem \
  --tls-key /etc/iflyterm-relay/certs/privkey.pem
```

Pair your PC with your Android phone:

```powershell
# Start one-time 5-minute E2EE pairing window on PC
iflyterm pair --relay --relay-url wss://relay.example.com/v1 --relay-token-file C:\path\to\relay.token --wait

# List / revoke authorized phones anytime
iflyterm devices list
iflyterm devices revoke <device_id>
```

### 3. Android App (`android/`)

Install `iFlyTerm-*-arm64-release.apk` from [GitHub Releases](../../releases), tap **连接设置 → 粘贴配对链接**, verify the PC SPKI fingerprint (`pc_fp`), and confirm pairing.

---

## Building Official Signed Release APKs via GitHub Actions

The workflow in [`.github/workflows/release.yml`](.github/workflows/release.yml) automatically:
1. Runs all Go unit & E2EE tests for `server/` and `android/tsnet-bridge/`.
2. Cross-compiles `android/app/src/main/jniLibs/arm64-v8a/libtsnetbridge.so` from source using Android NDK (with 16KB page-size alignment `-Wl,-z,max-page-size=16384`).
3. Builds the R8-minified, resource-shrunk Release APK and signs it using your repository secrets.
4. On pushing a tag (`v*`), creates a GitHub Release with the signed Release APK, Windows Server ZIP, Linux/Windows Relay binaries, and `SHA256SUMS.txt`.

### Configuring Release Signing Secrets

Generate a release keystore once (keep the `.jks` file backed up safely offline — **never commit it to Git**):

```bash
keytool -genkeypair -v -keystore iflyterm-release.jks -alias iflyterm \
  -keyalg RSA -keysize 2048 -validity 10000
base64 -w 0 iflyterm-release.jks
```

Add these 4 repository secrets under **Settings → Secrets and variables → Actions**:

| Secret Name | Description |
|---|---|
| `ANDROID_KEYSTORE_BASE64` | Base64-encoded `.jks` keystore file |
| `ANDROID_KEYSTORE_PASSWORD` | Keystore password |
| `ANDROID_KEY_ALIAS` | Key alias (e.g. `iflyterm`) |
| `ANDROID_KEY_PASSWORD` | Key password |

Then trigger a release by tagging a version:

```bash
git tag v0.3.1
git push origin v0.3.1
```

---

## Security & Privacy Notes

- **Zero-Trust Relay**: All payloads between PC and Android are end-to-end encrypted with TLS 1.3 mutual Ed25519 certificate pinning (`pc_fp` / `device_fp`) and channel-bound pairing proofs. See [`docs/relay-e2ee-design.md`](docs/relay-e2ee-design.md) for the complete protocol & threat model.
- **File Download Hardening**: `/api/agy/file` rejects UNC/SMB paths, Win32 device paths, NTFS Alternate Data Streams, symlinks resolving to credential directories, and sensitive directories/extensions (`%LOCALAPPDATA%\wt-mirror`, `~/.ssh`, `~/.aws`, `~/.kube`, `.env`, `.key`, `.pem`, `.jks`, etc.). You may optionally restrict downloads to specific directories via `IFLYTERM_ALLOWED_FILE_ROOTS`.
- **DNS Rebinding & CSRF Defense**: `--no-auth` mode strictly enforces a Host allowlist (loopback, RFC1918, Tailscale CGNAT, `*.ts.net`, or explicit `IFLYTERM_ALLOWED_HOSTS`). Local CLI hooks require a generated `X-Hook-Token` and direct loopback origin.
- **No Unwanted Permission Skipping**: New sessions default to launching `agy` (without `--dangerously-skip-permissions`) and reject shell metacharacter injection.

## License

[MIT](LICENSE)
