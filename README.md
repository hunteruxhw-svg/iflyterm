# iFlyTerm

**Carry your active desktop AI CLI & terminal sessions in your pocket.**

iFlyTerm consists of a lightweight cross-platform terminal mirror daemon (`iflyterm`, supporting Windows / macOS / Linux) + optional zero-trust E2EE relay (`iflyterm-relay`) in `server/`, and a native Android client (`android/`) with an embedded Go transport engine (`tsnet-bridge`).

It lets you seamlessly continue **Antigravity (`agy`) / Claude Code (`claude`) / Codex (`codex`) / pi (`pi`)** conversations and full interactive xterm terminals from your phone — with zero changes to your local desktop workflow.

---

## Core Features

- **Chat-First Mobile Experience**:
  - Multi-CLI native conversation view (`agy`, `claude`, `codex`, `pi`) with Markdown rendering, collapsible Thinking blocks, two-level folded tool-call cards, per-block copyable code cards, scrollable/card/fullscreen Markdown tables, message timestamps, and downloadable file cards with file sizes.
  - **Real-Time `/` Slash & `@` Mention Completion**: Dynamic slash command & argument completion (including skills and interactive TUI handoff such as `/resume`), plus 4-character session short codes (`#xxxx`) and an `@` quick-mention button across all connected Agent CLIs.
  - **PC-Persisted Per-Session Drafts**: Draft messages are saved per conversation/tab on the host server (`agy-drafts.json`) and synced automatically across session switches and app restarts.
  - **Streamlined Home & History Archiving**: Clean top bar with unified network/signal indicator and `+` menu, plus right-swipe archiving to mark history sessions done and fold them into **More History** without backfilling older records.
  - **Voice & State Notifications**: Unified running state for subagents and background tasks with animated monitor pulse, local notifications (`Completed` / `Needs Review` / `Error` / `Download Complete`), and audio feedback using either host hook packs or Android standalone on-demand OpenPeon voice packs.
- **One-Tap Preview & Resumable Downloads**:
  - Tap images or previewable text/code/Markdown files once to open in-app preview directly, with a top-bar Download button right inside preview.
  - HTTP `Range` + `If-Range` resumable background downloads in Download Manager with timestamps, completion tips, and optional voice cues.
- **Built-in Raw Terminal View**:
  - Switch any session into a live xterm.js WebView directly inside the Android app with smooth mobile scrolling, IME-aware layout settling, auto-fading scroll-to-bottom FAB (both Chat and Terminal), and quick keys (`Alt+M` / `Ctrl+C` / `Esc` / arrows).
- **3 Flexible Transport Modes (No Hard Tailscale Dependency)**:
  1. **Zero-Trust E2EE Public Relay (Recommended, No VPN Required)**: Works over standard HTTPS/WSS (`443` or custom port). The relay is an untrusted dumb pipe; PC and phone authenticate directly via **TLS 1.3 mutual SPKI-pinned Ed25519 mTLS (Session Tickets disabled) + yamux multiplexing**, paired once via a 128-bit channel-bound pairing URI and revocable in milliseconds (`devices revoke`).
  2. **Direct Mode**: Connect directly over LAN (`http://192.168.x.x:7681`), Tailscale (`http://100.x.y.z:7681`), or your own HTTPS reverse proxy (`https://term.example.com`). Public internet cleartext HTTP is strictly blocked.
  3. **Embedded Tailscale (`tsnet`, Optional)**: Built directly into the Android app via `libtsnetbridge.so` — no need to keep the system Tailscale VPN app running, and completely optional if you use Relay or LAN.

---

## Repository Structure

```text
iflyterm/
├── server/                     # Go cross-platform daemon (iflyterm) + Zero-Trust Relay (iflyterm-relay)
│   ├── cmd/tailterm-relay/     # Stateless single-binary public E2EE relay source (Linux / Windows)
│   ├── cmd/sign-release/       # Ed25519 release manifest signer (SHA256SUMS.txt.sig)
│   ├── internal/relayproto/    # Shared E2EE mTLS, HMAC edge auth, and yamux framing protocol
│   ├── deploy/relay/           # systemd unit & one-click Linux relay installer
│   └── scripts/                # Windows (install.ps1) & macOS/Linux (install.sh) installers
├── android/                    # Native Android client (Kotlin) + Go JNI bridge (tsnet-bridge)
│   ├── app/                    # Android application (package: io.qzz.ifly.term)
│   └── tsnet-bridge/           # Go CGO library compiled to arm64-v8a libtsnetbridge.so
├── docs/
│   ├── USER_GUIDE.md           # Chinese quick-start & feature guide
│   ├── relay-e2ee-design.md    # Zero-Trust E2EE Relay architecture & threat model
│   └── cross-platform-multi-host-design.md # Multi-host & cross-platform daemon design
└── .github/workflows/
    └── release.yml             # CI/CD: tests, native .so cross-compile, signed Release APK & Ed25519 manifest
```

---

## Quick Start

### 1. Desktop Server (`server/`, Windows / macOS / Linux)

**Windows**: Download `iFlyTerm-server-*-windows-amd64.zip` from [GitHub Releases](../../releases), extract it, and run in PowerShell:

```powershell
# Default: Bearer token authentication enabled (no Tailscale required)
.\scripts\install.ps1

# Optional: disable token auth on trusted loopback/private LAN only
.\scripts\install.ps1 -NoAuth
```

**macOS / Linux**: Download `iFlyTerm-server-*-{darwin,linux}-{arm64,amd64}.tar.gz`, extract it, and run:

```bash
./scripts/install.sh
```

Check version or upgrade anytime (background auto-download stages Ed25519-verified updates for next startup):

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

Install `iFlyTerm-*-arm64-release.apk` from [GitHub Releases](../../releases), tap **+ → 扫码添加主机** or **主机管理与切换** (paste the pairing URI), verify the PC SPKI fingerprint (`pc_fp`), and confirm pairing.

---

## Building Official Signed Release APKs via GitHub Actions

The workflow in [`.github/workflows/release.yml`](.github/workflows/release.yml) automatically:
1. Runs all Go unit & E2EE tests (`-race` on Linux) for `server/` and `android/tsnet-bridge/`.
2. Cross-compiles `android/app/src/main/jniLibs/arm64-v8a/libtsnetbridge.so` from source using Android NDK (with 16KB page-size alignment `-Wl,-z,max-page-size=16384`).
3. Builds the R8-minified, resource-shrunk Release APK and signs it using your repository secrets.
4. On pushing a tag (`v*`), generates `SHA256SUMS.txt`, signs it with Ed25519 (`SHA256SUMS.txt.sig`), and publishes a GitHub Release with all platform binaries and the signed APK.

### Configuring Release Signing Secrets

Generate a release keystore once (keep the `.jks` file backed up safely offline — **never commit it to Git**):

```bash
keytool -genkeypair -v -keystore iflyterm-release.jks -alias iflyterm \
  -keyalg RSA -keysize 2048 -validity 10000
base64 -w 0 iflyterm-release.jks
```

Add these 5 repository secrets under **Settings → Secrets and variables → Actions**:

| Secret Name | Description |
|---|---|
| `ANDROID_KEYSTORE_BASE64` | Base64-encoded `.jks` keystore file |
| `ANDROID_KEYSTORE_PASSWORD` | Keystore password |
| `ANDROID_KEY_ALIAS` | Key alias (e.g. `iflyterm`) |
| `ANDROID_KEY_PASSWORD` | Key password |
| `RELEASE_SIGNING_KEY` | Base64-encoded Ed25519 private key for signing `SHA256SUMS.txt.sig` |

Then trigger a release by tagging a version:

```bash
git tag v0.6.0
git push origin v0.6.0
```

---

## Security & Privacy Notes

- **Zero-Trust Relay**: All payloads between PC and Android are end-to-end encrypted with TLS 1.3 mutual Ed25519 certificate pinning (`pc_fp` / `device_fp`) and channel-bound pairing proofs. See [`docs/relay-e2ee-design.md`](docs/relay-e2ee-design.md) for the complete protocol & threat model.
- **Verified Self-Updates**: The desktop server enforces Fail-Closed **Ed25519 signature verification (`SHA256SUMS.txt.sig`)** plus `SHA256SUMS.txt` checksum validation before staging or installing updates; the Android updater enforces HTTPS anti-downgrade redirects, `SHA256SUMS.txt` verification, and Android official APK signing key continuity.
- **File Download Hardening**: `/api/agy/file` rejects UNC/SMB paths, Win32 device paths, NTFS Alternate Data Streams, symlinks resolving to credential directories, and sensitive directories/extensions (`%LOCALAPPDATA%\wt-mirror`, `~/.ssh`, `~/.aws`, `~/.kube`, `.env`, `.key`, `.pem`, `.jks`, etc.). You may optionally restrict downloads to specific directories via `IFLYTERM_ALLOWED_FILE_ROOTS`.
- **DNS Rebinding & CSRF Defense**: `--no-auth` mode strictly enforces a Host allowlist (loopback, RFC1918, Tailscale CGNAT, `*.ts.net`, or explicit `IFLYTERM_ALLOWED_HOSTS`). Local CLI hooks require a generated `X-Hook-Token` and direct loopback origin.
- **Strict Write Binding & No Unwanted Permission Skipping**: Terminal writes strictly validate bound conversation targets to prevent cross-session hijacking; new sessions default to launching `agy` without `--dangerously-skip-permissions` and reject shell metacharacter injection.

## License

[MIT](LICENSE)
