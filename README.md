# AuDesk

AuDesk is a self-hosted, WireGuard-free remote control suite built on top of Apollo streaming. All three projects live in this monorepo:

1. **`server/` (`audesk-server`)**: Single unprivileged Docker container combining multi-host enrollment, one-time QR pairing, LAN route discovery, ICE signaling, RFC 5389 STUN (`UDP 3478`), and a single-port dual-stack encrypted-QUIC UDP relay (`UDP 3479`).
2. **`host/` (`AuDesk Host`)**: Windows controlled-PC suite:
   - `host/cmd/audesk-host-service`: Go Windows Service (Session 0, zero Python/PowerShell) combining native LAN discovery (`UDP 49017`), ICE/UDP-Relay host bridge, and kernel-ACL-protected Named Pipe IPC.
   - `host/cmd/audesk-hook`: Instant native Win32 hook CLI for 16px DPI-aware small cursor and delayed auto-lock.
   - `host/ui`: Lightweight Wails (Go + WebView2) visual tray control center (status dashboard, VPS enrollment, QR code pairing & device revocation, hook switches, active-stream-guarded emergency toolbox, sanitized logs).
   - `host/installer`: PowerShell & Inno Setup unified installer scripts.
3. **`client-android/` (`Artemis AU` Generic APK)**: Android controlling client with zero compile-time private addresses, runtime multi-host storage (`ApolloRouteStore`), in-app camera QR scanning & `audesk://pair?v=2` deep-link binding, and encrypted QUIC-over-UDP-Relay fallback replacing WireGuard.
4. **`protocol/` & `transport/`**: Shared Go v2 protocol, ICE + UDP Relay QUIC transport (strictly forwarding Apollo's 6 streaming ports and blocking management port `47990`), and Android `gomobile` bindings (`transport/mobile`).

## Quick Start

### 1. VPS Docker (`server/docker/`)

```bash
cd server/docker
cp .env.example .env
# Edit .env with your domain / optional public relay IPs

# Mode A: Behind an existing Nginx / OpenResty HTTPS reverse proxy (default)
docker compose up -d --build

# Mode B: Standalone fresh VPS with automatic Caddy HTTPS
cp Caddyfile.example Caddyfile   # edit domain
docker compose --profile caddy up -d --build
```

On first start without `AUDESK_ENROLL_TOKEN`, the server generates an initial host enrollment token inside the `audesk-data` named volume at `/data/enroll-token.txt` (`docker compose exec audesk-server cat /data/enroll-token.txt`, kept out of logs).

> **Upgrading from a legacy `./data` bind-mount deployment**: Before starting the updated `docker-compose.yml` (which uses the named volume `audesk-data` so non-root UID `10001` has write permissions out of the box), copy existing state into the named volume once:
> ```bash
> docker volume create audesk-data
> docker run --rm -v "$(pwd)/data:/src:ro" -v audesk-data:/dst alpine sh -c 'cp -a /src/. /dst/ && chown -R 10001:10001 /dst'
> ```
> If running behind a reverse proxy on a separate Docker bridge network (e.g. `--profile caddy`), explicitly set `AUDESK_TRUSTED_PROXIES` to the proxy subnet/IP; by default only loopback (`127.0.0.1/32,::1/128`) is trusted for `X-Real-IP`.

### 2. Build & Test Go Server, Transport, and Windows Host

```powershell
go vet ./...
go test -v ./...

# Build host service & hook binaries
go build -trimpath -ldflags="-s -w" -o dist/audesk-host-service.exe ./host/cmd/audesk-host-service
go build -trimpath -ldflags="-s -w -H=windowsgui" -o dist/audesk-hook.exe ./host/cmd/audesk-hook

# Test & build Wails tray UI
Push-Location host/ui
go vet ./...
go test -v ./...
wails build -clean -s -o audesk-host-ui.exe
Copy-Item -Force build\bin\audesk-host-ui.exe ..\..\dist\audesk-host-ui.exe
Pop-Location

# Build Android ARM64 transport AAR (audesk-relay-v2 wire protocol)
gomobile bind -target=android/arm64 -androidapi 24 -javapkg com.limelight.ice -o dist/audesk-transport-0.2.0-arm64.aar ./transport/mobile
```

### 3. Test & Build Generic Android APK (`client-android/`)

```powershell
.\client-android\scripts\build-generic-apk.ps1
```

Produces a signed generic ARM64 APK (`dist/Artemis-AU-20.2.6.6-generic-arm64.apk`) with **no hardcoded VPS URLs, host fingerprints, or relay IPs**. Install once, then bind any number of Windows hosts via QR code or `audesk://pair?v=2` link.

## Sandbox Preview (Windows Host Without Touching Live Services)

```powershell
# Terminal 1: run host daemon in isolated sandbox
.\dist\audesk-host-service.exe -console -config "$env:TEMP\audesk-sandbox\settings.json" -log "$env:TEMP\audesk-sandbox\host.log" -pipe "\\.\pipe\audesk-sandbox" -lan-port 49117

# Terminal 2: launch visual tray UI pointing at sandbox pipe
.\dist\audesk-host-ui.exe -pipe "\\.\pipe\audesk-sandbox"
```
