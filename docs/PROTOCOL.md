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
   - Both ICE P2P and Single-Port UDP Relay use TLS 1.3 QUIC with ephemeral ECDSA P-256 certificates mutually pinned by SHA-256 fingerprints exchanged through authenticated signaling. QUIC handles the session lifecycle and forwards TCP.
   - Peers prefer ALPN `audesk-bridge-v2` for direct UDP media. Peers that negotiate `apollo-ice-bridge-v1` carry UDP in QUIC DATAGRAM frames.
   - `transport.ServeHost` strictly allows only Apollo's 6 local streaming ports (`TCP 47984, 47989, 48010`; `UDP 47998, 47999, 48000`) and blocks management port `47990`.

## Client revocation and session cancellation

- `DELETE /api/v2/hosts/{hostId}/clients/self` uses the signed v2 headers with an empty body. It returns `200` after revoking the caller's certificate for this host, releasing that client's relay allocations and notifying the host to close its tunnels. Missing authorization, including a repeat after revocation, returns `404`. Invalid signatures for authorized clients and replayed nonces return `401`.
- `DELETE /api/v2/hosts/{hostId}/sessions/{sessionId}` uses the same signed headers with an empty body. A client may cancel only its own session before the signaling offer expires. Successful cancellation returns `200`, releases the relay allocation, and notifies the host if it has already picked up the offer. A missing, expired, or other client's session returns `404`.

## Direct UDP Media (Bridge v2)

- The same packet connection carries QUIC and direct media. The relay wraps either payload in `ADRD`. ICE carries either payload on the nominated candidate pair.
- Each media frame contains type byte `0x0D`, an unsigned 64-bit big-endian counter, and ChaCha20-Poly1305 ciphertext with a 16-byte tag. The 9-byte header is authenticated as associated data. The plaintext contains a 2-byte big-endian destination port followed by 1–1160 bytes. Port 0 carries a 16-byte echo probe.
- The 64-byte TLS exporter value for label `audesk-media-aead-v1` supplies the client-to-host key first and host-to-client key second. Each direction prefixes the counter with the 4-byte nonce salt `ADMC` or `ADMH`, respectively.
- Counters start at 1 and advance below `2^62`. The sender skips counters that would put Pion's STUN magic cookie at frame bytes 4–7. The receiver commits counters to a 2048-packet replay window after authentication succeeds.
- A maximum-size frame is 1187 bytes, or 1207 bytes inside `ADRD`. The outer IPv6 and UDP headers bring it to 1255 bytes.

## Single-Port UDP Relay Wire Format

- Bind, rebind, and close use a 61-byte frame `[4B "ADR2" or "ADCL"][1B role (0=host,1=client)][16B session_id][8B sequence][32B HMAC-SHA256]`. The role token keys the HMAC.
- Bind acknowledgment is `[4B "ADK2"][16B session_id][8B sequence]`.
- Rebind hint is `[4B "ADRN"][16B session_id]`.
- Data uses `[4B "ADRD"][16B session_id][N bytes of QUIC packet or direct AEAD frame]`.

Total header overhead is 20 bytes, allowing QUIC's 1200-byte initial packets to fit within IPv6's 1280-byte minimum MTU without fragmentation. The server listens on both `udp4` and `udp6` and bridges cross-family (IPv6 ↔ IPv4) peers transparently.
