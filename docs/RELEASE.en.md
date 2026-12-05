# AuDesk Three-Platform Release Guide

Every official release ships three clean platform artifacts plus a single checksum manifest:

| Platform | Asset | Purpose |
| --- | --- | --- |
| Linux server | `audesk-server-linux-amd64` | Downloaded and verified automatically by `deploy-vps.sh` |
| Windows host | `AuDesk-Host-Setup.exe` | All-in-one Inno installer bundling the service, Apollo hooks, tray console, and signed WireGuard, with optional SHA-256-verified online/offline official Apollo v0.4.6 setup |
| Android client | `Artemis-AU-<version>-generic-arm64.apk` | Generic ARM64 Android APK |
| Verification | `SHA256SUMS.txt` | Unified SHA-256 manifest for all three assets |

## Local Build & Publish (Windows)

The Windows host checks for stable releases under Settings → App updates. The generic ARM64 Artemis AU controller checks under Settings → Check for app updates. Both check the public CNB release first and consult GitHub when CNB is unavailable or behind. They verify the tagged installer against `SHA256SUMS.txt` and retain the tag and digest when switching download sources. Neither app needs a CNB token.

Publish a newer `vMAJOR.MINOR.PATCH` tag with `AuDesk-Host-Setup.exe` and `SHA256SUMS.txt` in the same stable release. The build script passes the installer version to the control center. The app opens the existing Windows installer after the host service confirms that Apollo is idle.

For each installable Android update, increment `versionCode` and `versionSuffix` in `client-android/release-version.json` and keep the existing package name and signing certificate. Artemis AU verifies the APK checksum, package name, signing certificate, and version before opening the Android package installer for confirmation. Android 8 and later may require permission to install apps from Artemis AU first.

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

When both secrets are unset, CI emits an `-unsigned.apk` test artifact. Stable releases require a signed APK. Setting only one secret fails the Android job.

### Automatic CNB China Mirror Sync

[.github/workflows/sync-cnb.yml](../.github/workflows/sync-cnb.yml) and [scripts/sync-cnb-release.py](../scripts/sync-cnb-release.py) mirror code and releases to `https://cnb.cool/doubleauu/AuDesk` whenever the `CNB_TOKEN` Actions secret (`repo-code:rw`, `repo-contents:rw`) is configured:

- Pushes to `main` and `v*` tags mirror automatically to CNB;
- Published or edited GitHub Releases mirror all release assets and `SHA256SUMS.txt` to CNB;
- After publishing with the default `GITHUB_TOKEN`, CI explicitly calls the mirror workflow with the published tag. This syncs code and the matching assets when GitHub suppresses the release event. Without `CNB_TOKEN`, the mirror job skips the sync;
- Pinned third-party dependencies (`gost_3.3.3_linux_amd64.tar.gz` and `Apollo-0.4.6.exe`) are mirrored under CNB tag `deps-v1` and always verified against hardcoded official SHA-256 digests.

Enter a signed Apollo mirror URL in the Windows wizard, or supply it through the `AUDESK_APOLLO_URL` environment variable for silent installs. Inno logs the original command line before running installer code when `/LOG` is enabled, so use `/APOLLOURL` for public URLs.

The VPS deploy script uses GitHub to resolve `latest` and obtain the authoritative `SHA256SUMS.txt`. With `--mirror cnb`, it downloads the binary from CNB first and verifies it against the trusted digest. When GitHub is unavailable, supply both an independently verified `--version <tag> --server-sha256 <sha256>`.

If another service uses `8080`, deploy with a free port such as `--http-port 18081`. This sets the loopback listener, health check, Caddy upstream, and `--https proxy` snippet. Upgrades reuse the saved port unless overridden. The deploy script checks listener ownership before installing dependencies.

## Verifying Downloads

- **Linux**: `sha256sum -c SHA256SUMS.txt`
- **Windows PowerShell**: `Get-FileHash -Algorithm SHA256 <file>`
