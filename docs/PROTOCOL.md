# AuDesk Protocol & Architecture (v2)

## Overview

AuDesk connects a controlling client (Android `Artemis AU`) to one or more controlled Windows hosts (`Audesk Host`) through a single unprivileged Docker server (`audesk-server`), without requiring WireGuard.

## Ports

| Service | Transport | Default Port | Exposure |
| :--- | :--- | :--- | :--- |
| Control API (`/healthz`, `/api/v2/*`) | TCP HTTP | `8080` | Loopback only behind HTTPS proxy (443) or Caddy |
| STUN (RFC 5389 Binding) | UDP (v4/v6) | `3478` | Public |
| Single-Port UDP Relay | UDP (v4/v6) | `3479` | Public |
| LAN Direct Probe (Host only) | UDP (v4) | `49017` | Local LAN subnet only |

## Authentication Model

1. **Host Enrollment (`POST /api/v2/hosts/enroll`)**: Authenticated via `Authorization: Bearer <AUDESK_ENROLL_TOKEN>`. Issues a unique 16-hex `host_id` and per-host `host_token` (stored hashed via SHA-256).
2. **One-Time QR Pairing (`POST /api/v2/hosts/{hostId}/pair-codes` → `POST /api/v2/pair/claim`)**:
   - Host requests a short-lived 256-bit `pair_code` (60–600s) and displays `audesk://pair?v=2&server=...&host=...&name=...&cert=...&code=...`.
   - Client submits its X.509 certificate PEM (`RSA >= 2048` or `ECDSA >= P-256`) and signs the claim request with its private key (Proof-of-Possession). Server atomically consumes `pair_code` and authorizes the client certificate SHA-256 for that host.
3. **Client Signed Requests**:
   - Headers: `X-Audesk-Client`, `X-Audesk-Time` (±45s window), `X-Audesk-Nonce` (replay-checked), `X-Audesk-Signature` (raw base64url).
   - Canonical payload:
     ```text
     audesk-v2
     <METHOD>
     <PATH>
     <UNIX_SECONDS>
     <NONCE>
     <LOWERCASE_HEX_SHA256_OF_BODY>
     ```
4. **End-to-End Media Security**:
   - Both ICE P2P and Single-Port UDP Relay run TLS 1.3 / QUIC (`alpn: apollo-ice-bridge-v1`) with ephemeral ECDSA P-256 keys mutually pinned by SHA-256 fingerprints exchanged through authenticated signaling.
   - `transport.ServeHost` strictly allows only Apollo's 6 local streaming ports (`TCP 47984, 47989, 48010`; `UDP 47998, 47999, 48000`) and blocks management port `47990`.

## Single-Port UDP Relay Wire Format

- **Bind / NAT-Rebind Frame (37 bytes)**: `[4B "ADR1"][1B role (0=host,1=client)][16B session_id][16B role_token]`
- **Bind Ack Frame (20 bytes)**: `[4B "ADRK"][16B session_id]`
- **Data Frame (20 + N bytes)**: `[4B "ADRD"][16B session_id][N bytes encrypted QUIC packet]`

Total header overhead is 20 bytes, allowing QUIC's 1200-byte initial packets to fit within IPv6's 1280-byte minimum MTU without fragmentation. The server listens on both `udp4` and `udp6` and bridges cross-family (IPv6 ↔ IPv4) peers transparently.
