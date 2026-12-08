# AuDesk

[简体中文](README.md) | English

AuDesk is a self-hosted remote desktop suite built around [Apollo](https://github.com/ClassicOldSong/Apollo), covering a **Linux VPS relay**, a **Windows host agent**, and an **Android client**. On your local network it connects directly for minimal latency; away from home it falls back seamlessly to native IPv6 or IPv4 forwarding through your own VPS without relying on third-party relay services or accounts.

## Highlights

- **Direct LAN first**: The Android client probes your local network (UDP 49017 with HMAC verification) before falling back to your VPS over public IPv6 or IPv4.
- **Native low-overhead forwarding**: The Windows host maintains a persistent kernel WireGuard tunnel to the VPS, where GOST forwards the six native Apollo streaming ports per host slot.
- **Automatic HTTPS with or without a domain**: Built-in Caddy support issues and renews certificates automatically for your domain name or directly for a public IP address via Let's Encrypt short-lived IP certificates.
- **Locked down by default**: The Apollo management port (`47990`) is blocked on both the VPS and host tunnel, Android pins the host certificate fingerprint from the QR invite, and host credentials stay behind system administrator ACLs.
- **Captured local soft cursor with dynamic shape sync**: Android can render a local cursor for external mice and physical touchpads (with sensitivity, size, Windows/macOS themes, and 14 standard desktop shapes), syncing remote cursor shape changes over LAN direct, P2P, and VPS relay while keeping pointer capture to avoid edge gestures.

---

## Quick Start

### 1. Deploy the Linux VPS

Supported systems: **Debian 11 / 12 / 13** and **Ubuntu 20.04 / 22.04 / 24.04** (AMD64). Run a single command on a fresh VPS—the script downloads and SHA-256 verifies `audesk-server-linux-amd64` from the latest GitHub Release and sets up WireGuard, nftables isolation, GOST, and Caddy automatically.

**Option A: Automatic IP HTTPS without a domain (zero flags)**

```bash
# Default (GitHub binaries with CNB fallback)
curl -fsSL https://raw.githubusercontent.com/doubleauu/AuDesk/main/server/deploy/deploy-vps.sh | sudo bash

# CNB mirror (prefer CNB binaries)
curl -fsSL https://cnb.cool/doubleauu/AuDesk/-/git/raw/main/server/deploy/deploy-vps.sh | sudo bash -s -- --mirror cnb
```

With `--mirror cnb`, CNB is the first binary download source. The server version and checksum come from GitHub by default. For a host without GitHub access, supply an independently verified `--version <tag> --server-sha256 <sha256>`.

**Option B: With your own domain name (DNS pointed to the VPS)**

```bash
curl -fsSL https://raw.githubusercontent.com/doubleauu/AuDesk/main/server/deploy/deploy-vps.sh | sudo bash -s -- --domain remote.example.com
```

**Option C: Behind an existing Nginx / OpenResty HTTPS reverse proxy**

```bash
curl -fsSL https://raw.githubusercontent.com/doubleauu/AuDesk/main/server/deploy/deploy-vps.sh | sudo bash -s -- --https proxy --public-url https://remote.example.com
```

Once deployment finishes, read the enrollment token for your Windows host and the initial password for the VPS Web admin panel:

```bash
sudo cat /var/lib/audesk/enroll-token.txt
sudo cat /var/lib/audesk/admin-password.txt
```

Open **`/admin/`** on your control-plane HTTPS origin (visiting `/` redirects to `/admin/`) to monitor hosts, WireGuard traffic, and active streams, reassign or swap multi-host port slots live, edit runtime/deployment settings, or trigger a full VPS upgrade.

#### Required VPS Firewall Ports

| Protocol | Ports | Purpose |
| --- | --- | --- |
| TCP | `80` | ACME HTTP-01 certificate issuance and renewal (keep open when using Caddy) |
| TCP | `443` | HTTPS control plane (or your custom `--https-port`) |
| UDP | `51820` | WireGuard tunnel (or your custom `--wg-port`) |
| TCP | `47984, 47989, 48010` | Streaming control ports for the first host (slot 0) |
| UDP | `47998, 47999, 48000` | Video, input, and audio ports for the first host (slot 0) |

> **Notes**:
> - Keep `TCP / UDP 47990` closed at all times—it is Apollo's web administration port.
> - Additional hosts enrolled on the same VPS receive port slot `k` with a public offset of `k × 100` (for example, slot 1 uses `48084..48110`).
> - Let's Encrypt short-lived IP certificates last about six days and are renewed automatically by Caddy. If your VPS sits behind NAT, configure Caddy's `default_sni` to match the public IP.

<details>
<summary>Common deployment flags and uninstall command</summary>

Append flags after `sudo bash -s --`:

- `--mirror auto|cnb|github` — source order for server and GOST binaries. `auto` tries GitHub first and `cnb` tries CNB first
- `--https-port 8443` — use a custom HTTPS port for the control plane
- `--http-port 18081` — use a custom internal loopback HTTP port. The default is `8080`, and upgrades reuse the saved port unless overridden. A listener owned by another process stops deployment before dependency installation.
- `--wg-port 3479` — change the WireGuard UDP listen port
- `--ipv4 none` or `--ipv6 none` — disable an address family (use `--bind-ipv6 <addr>` if the local interface IPv6 differs from the advertised address)
- `--version v0.2.0` — pin a specific GitHub Release tag (defaults to `latest`)
- `--show-token` — print the enrollment token at the end of deployment

To uninstall the VPS services (preserving keys and enrolled state by default for easy reinstall):

```bash
curl -fsSL https://raw.githubusercontent.com/doubleauu/AuDesk/main/server/deploy/uninstall-vps.sh | sudo bash
```

Add `-s -- --purge` to remove keys and enrollment state as well.

</details>

---

### 2. Install the Windows Host

1. Download and run **`AuDesk-Host-Setup.exe`** from [GitHub Releases](https://github.com/doubleauu/AuDesk/releases/latest) or the [CNB China Mirror](https://cnb.cool/doubleauu/AuDesk/-/releases) (bundles the host service, Apollo hooks, tray console, and signed official WireGuard binaries).
2. **Automatic [Apollo](https://github.com/ClassicOldSong/Apollo) handling**:
   - On a **fresh PC without Apollo**, the wizard defaults to downloading and installing official Apollo v0.4.6 with strict pinned SHA-256 verification (GitHub primary with automatic CNB China mirror fallback; also supports a custom HTTPS mirror or an offline local `Apollo-0.4.6.exe` placed beside the installer; if offline, you can skip Apollo and still finish installing AuDesk Host).
   - On a PC where **Apollo is already installed**, the wizard skips Apollo automatically without touching your existing Apollo setup.
3. Open the AuDesk tray console, enter your **VPS HTTPS URL**, **enrollment token**, and a **host name**, then save (the Apollo certificate fingerprint is detected automatically).
4. Wait until the WireGuard card shows a recent handshake (you can switch between Auto, IPv4, and IPv6 endpoints anytime), then generate a **pairing QR code**.

---

### 3. Install the Android Client

1. Download and install the latest **`Artemis-AU-*-generic-arm64.apk`** from [GitHub Releases](https://github.com/doubleauu/AuDesk/releases/latest) or the [CNB China Mirror](https://cnb.cool/doubleauu/AuDesk/-/releases).
2. Scan the QR code from the Windows tray console (or paste the `audesk://pair?v=2...` invite link), then finish the one-time Apollo PIN pairing.
3. Choose your preferred route mode anytime in the app: **Auto**, **LAN Only**, **P2P Direct**, **IPv6 Relay**, or **IPv4 Relay**.
4. For external mice or physical touchpads, you can enable **Captured local soft cursor** in Settings (off by default). Press `Ctrl+Alt+Shift+N` to hide the Apollo cursor or `Ctrl+Alt+Shift+C` to cycle cursor modes.

---

## Day-to-Day Management

- **Release verification**: Every release ships only three clean platform packages—the Linux server binary, the Windows all-in-one installer, and the Android APK—alongside a single `SHA256SUMS.txt` manifest.
- **Revoking a client**: Revoking a device in the Windows tray console removes its AuDesk control-plane access. Remove it in Apollo as well to revoke direct streaming trust.
- **Unenrolling a host**: Unenrolling from the tray console automatically removes that host's WireGuard peer and public GOST forwarding ports from the VPS.
- **Upgrades**: Re-running the VPS deployment command or `AuDesk-Host-Setup.exe` upgrades cleanly in place while keeping existing keys, settings, and paired devices intact.

---

## Building from Source & Further Reading

- **Server & host tests**: Run `go vet ./...`, `go test -race -count=1 ./...`, and `node --test server/web/app.test.cjs` from the repository root.
- **VPS deployment tests**: Run `bash server/deploy/test-vps.sh` on Linux or WSL.
- **Tray UI tests**: Run `go test -count=1 ./...` and `node --test frontend/app.test.cjs` inside `host/ui`.
- **Android build & tests**: Run `.\client-android\scripts\build-generic-apk.ps1` from the repository root.

See also:

- [Three-Platform Release Guide](docs/RELEASE.en.md)
- [Protocol & Port Mapping Reference (Chinese)](docs/PROTOCOL.md)
