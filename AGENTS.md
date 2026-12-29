# iFlyTerm Repository Guidelines & Release Rules

This file provides repository-level conventions and release rules for coding agents working in `iflyterm`.

## Release Strategy (Server-Only vs. Full Dual-End Release)

iFlyTerm ships both the desktop/relay Go server (`server/`) and the Android client (`android/`) from this single repository. The GitHub Actions workflow in `.github/workflows/release.yml` automatically detects whether `android/` changed so server-only hotfixes do **not** require rebuilding or re-releasing the Android APK.

### 1. Server-Only Release (No Changes Under `android/`)

When a release only changes `server/` (including embedded `server/assets/web/`), scripts, or docs, and `android/` has **zero** changes since the previous stable release tag:

1. **Do NOT bump `versionCode` or `versionName` in `android/app/build.gradle.kts`.**
   - Modifying any file under `android/` will force a full Android NDK + Gradle release build.
2. Commit and push the server changes to `main` (server binary version is injected automatically by CI via `-ldflags "-X main.buildVersion=$REF_NAME"`).
3. Create and push the release tag:
   ```bash
   git tag vX.Y.Z
   git push origin vX.Y.Z
   ```
   - Pre-release tags containing `-` (e.g. `vX.Y.Z-rc.1`) are automatically published with `prerelease: true` and `make_latest: false`.
4. What `.github/workflows/release.yml` does automatically:
   - The `plan` job finds the latest ancestor stable GitHub Release tag and checks `git diff --quiet <prev_tag> <sha> -- android/`.
   - When unchanged (and the previous release contains a signed `iFlyTerm-vA.B.C-arm64-release.apk`, `SHA256SUMS.txt`, and `SHA256SUMS.txt.sig`), `android-build` is **skipped**.
   - The `release` job downloads the previous `SHA256SUMS.txt`, `SHA256SUMS.txt.sig`, and APK, verifies the Ed25519 signature via `server/cmd/sign-release -verify` and the APK SHA-256 (fail-closed), carries the APK forward under its **original filename** (`iFlyTerm-vA.B.C-arm64-release.apk`), and regenerates/re-signs `SHA256SUMS.txt` + `SHA256SUMS.txt.sig`.
5. Client upgrade behavior:
   - Existing Android users on `vA.B.C` see the APK filename version `vA.B.C` and are **not** prompted to reinstall.
   - Older Android users (`< vA.B.C`) still upgrade cleanly to `vA.B.C`.
   - Desktop users running `iflyterm upgrade` (or one-click remote upgrade from Android) upgrade to the new server `vX.Y.Z`.

### 2. Full Dual-End Release (When `android/` Changed)

When a release includes changes under `android/`:

1. Bump `versionCode` (increment by 1) and `versionName` (`"X.Y.Z"`) in `android/app/build.gradle.kts` to match the tag `vX.Y.Z`.
2. Commit and push to `main`, then tag `vX.Y.Z` and push the tag.
3. CI detects `android/` changed, rebuilds `libtsnetbridge.so` (NDK) and the signed Release APK, and publishes all server + Android artifacts together.

### 3. Manual Workflow Dispatch Override

- `workflow_dispatch` provides input `build_android`:
  - `auto` (default): skip Android build when `android/` is unchanged.
  - `always`: force full Android build.
  - `skip`: skip Android build on non-tag CI runs only (ignored on `refs/tags/v*` refs, which fall back to `auto` so a Release is never published without a verified APK).

## Project Layout & Verification

- `server/`: Go daemon, CLI, Web UI (`server/assets/web/`), relay (`server/cmd/tailterm-relay/`), and release Ed25519 signer/verifier (`server/cmd/sign-release/`).
  - Unit tests: `go test -count=1 ./...` (inside `server/`).
- `android/`: Kotlin Android client + `android/tsnet-bridge/` (Go c-shared library).
  - Note: Android updater `AppUpdateManager.kt` + `DownloadTaskStore.kt` separate `versionTag` (APK version from filename) from `assetReleaseTag` (host GitHub Release tag) so carried-forward APKs remain fail-closed validated on both `SHA256SUMS.txt` and Release API fallback paths.
- **Public Repository Hygiene**: Never commit keystores (`.jks`), signing keys, OAuth/relay tokens, personal IPs, or local machine paths into this repository.
