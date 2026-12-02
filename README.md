# AuDesk

AuDesk is a self-hosted, WireGuard-free remote control suite built on top of Apollo streaming:

1. **`server/` (`audesk-server`)**: Single unprivileged Docker container combining multi-host enrollment, one-time QR pairing, LAN route discovery, ICE signaling, RFC 5389 STUN (`UDP 3478`), and a single-port dual-stack encrypted-QUIC UDP relay (`UDP 3479`).
2. **`transport/`**: Shared Go transport library supporting both direct ICE P2P and single-port UDP relay over mutually certificate-pinned TLS 1.3 / QUIC, forwarding only Apollo's 6 streaming ports (blocking management port `47990`), plus `gomobile` bindings (`transport/mobile`) for Android.
3. **`host/`**: Windows controlled-PC suite (Go Windows Service + lightweight Wails/WebView2 visual tray client + unified installer).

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

## Development & Tests

```powershell
go vet ./...
go test -v ./...
```
