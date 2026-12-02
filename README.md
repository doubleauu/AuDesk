# AuDesk

AuDesk is a self-hosted, WireGuard-free remote control suite built on top of Apollo streaming:

1. **`server/` (`audesk-server`)**: Single unprivileged Docker container combining multi-host enrollment, one-time QR pairing, LAN route discovery, ICE signaling, RFC 5389 STUN (`UDP 3478`), and a single-port dual-stack encrypted-QUIC UDP relay (`UDP 3479`).
2. **`transport/`**: Shared Go transport library supporting both direct ICE P2P and single-port UDP relay over mutually certificate-pinned TLS 1.3 / QUIC, forwarding only Apollo's 6 streaming ports (blocking management port `47990`), plus `gomobile` bindings (`transport/mobile`) for Android.
3. **`host/` (`Audesk Host`)**: Windows controlled-PC suite:
   - `host/cmd/audesk-host-service`: Go Windows Service (Session 0, zero Python/PowerShell) combining native LAN discovery (`UDP 49017`), ICE/UDP-Relay host bridge, and kernel-ACL-protected Named Pipe IPC.
   - `host/cmd/audesk-hook`: Instant native Win32 hook CLI for 16px DPI-aware small cursor and delayed auto-lock.
   - `host/ui`: Lightweight Wails (Go + WebView2) visual tray control center (status dashboard, VPS enrollment, QR code pairing & device revocation, hook switches, active-stream-guarded emergency toolbox, sanitized logs).
   - `host/installer`: PowerShell & Inno Setup unified installer scripts.

## Quick Start (VPS Docker)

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

On first start without `AUDESK_ENROLL_TOKEN`, the server generates an initial host enrollment token in `./data/enroll-token.txt` (kept out of logs).

## Build & Test

```powershell
# Core protocol, server, transport, and host backend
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
```

## Sandbox Preview (Without Touching Live Production Services)

```powershell
# Terminal 1: run host daemon in isolated sandbox
.\dist\audesk-host-service.exe -console -config "$env:TEMP\audesk-sandbox\config.json" -log "$env:TEMP\audesk-sandbox\host.log" -pipe "\\.\pipe\audesk-sandbox" -lan-port 49117

# Terminal 2: launch visual tray UI pointing at sandbox pipe
.\dist\audesk-host-ui.exe -pipe "\\.\pipe\audesk-sandbox"
```
