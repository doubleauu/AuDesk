# AuDesk Three-Platform Release Guide

Every official release ships three clean platform artifacts plus a single checksum manifest:

| Platform | Asset | Purpose |
| --- | --- | --- |
| Linux server | `audesk-server-linux-amd64` | Downloaded and verified automatically by `deploy-vps.sh` |
| Windows host | `AuDesk-Host-Setup.exe` | All-in-one Inno installer bundling the service, Apollo hooks, tray console, and signed WireGuard, with optional SHA-256-verified online/offline official Apollo v0.4.6 setup |
| Android client | `Artemis-AU-<version>-generic-arm64.apk` | Generic ARM64 Android APK |
| Verification | `SHA256SUMS.txt` | Unified SHA-256 manifest for all three assets |

## Local Build & Publish (Windows)

### Prerequisites

- Go (matching `go.mod`), an AMD64 C compiler for the Go race detector, Node.js, and the Wails CLI (matching `host/ui/go.mod`)
- Inno Setup 6 (auto-detected or passed via `-IsccPath`) and WireGuard for Windows
- JDK 17+, Android SDK 36, and NDK 28.2.13676358

### Build & Verify Locally

```powershell
.\scripts\publish-release.ps1 -Tag v0.2.0
```

This runs Go and Wails tests, builds the Linux server binary, compiles the Windows host binaries and Inno installer with verified WireGuard executables, runs the full Android unit suite and signed APK build, and generates `dist/SHA256SUMS.txt`.

### Publish a Release

After auditing repository history and pushing an annotated tag on a clean checkout, publish the verified artifacts:

```powershell
.\scripts\publish-release.ps1 -Tag v0.2.0 -ReuseArtifacts -Publish -NotesFile <release-notes.md>
```

The script creates a draft release, uploads all assets, verifies them, and publishes the release atomically.

## GitHub Actions Releases

Pushing a `v*` tag triggers [.github/workflows/release.yml](../.github/workflows/release.yml), which builds and tests all three platforms in parallel, generates `SHA256SUMS.txt`, and publishes the release. Manual `workflow_dispatch` runs support branch validation.

### Android Signing Secrets

Configure both secrets under **Settings → Secrets and variables → Actions** for upgrade-compatible signed APKs:

- `ARTEMIS_KEYSTORE_BASE64`: Base64-encoded PKCS12 keystore (key alias `touchpad-test`)
- `ARTEMIS_KEYSTORE_PASSWORD`: Keystore and key password

When both secrets are unset, CI emits an `-unsigned.apk` artifact. Setting only one secret fails the Android job to prevent misconfiguration.

### Automatic CNB China Mirror Sync

[.github/workflows/sync-cnb.yml](../.github/workflows/sync-cnb.yml) and [scripts/sync-cnb-release.py](../scripts/sync-cnb-release.py) mirror code and releases to `https://cnb.cool/doubleauu/AuDesk` whenever the `CNB_TOKEN` Actions secret (`repo-code:rw`, `repo-contents:rw`) is configured:

- Pushes to `main` and `v*` tags mirror automatically to CNB;
- Published or edited GitHub Releases mirror all release assets and `SHA256SUMS.txt` to CNB;
- Pinned third-party dependencies (`gost_3.3.3_linux_amd64.tar.gz` and `Apollo-0.4.6.exe`) are mirrored under CNB tag `deps-v1` and always verified against hardcoded official SHA-256 digests.

## Verifying Downloads

- **Linux**: `sha256sum -c SHA256SUMS.txt`
- **Windows PowerShell**: `Get-FileHash -Algorithm SHA256 <file>`
