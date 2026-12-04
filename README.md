# AuDesk

See [three-platform releases](docs/RELEASE.md) for local builds, Android signing and GitHub Actions. 三端构建、签名与发版维护见 [发版文档](docs/RELEASE.md)。

AuDesk 是基于 Apollo 串流的三端自托管远程控制套件。Android 使用 Apollo 原生连接，优先进行局域网 UDP 49017 HMAC 探测，再依次尝试 VPS 的公网 IPv6 和 IPv4。Windows 被控端通过常驻 WireGuard 连接 VPS，GOST 将已注册主机的六个串流端口转发至对应的隧道 IP。

AuDesk is a self-hosted remote control suite for Apollo. Android uses native Apollo connections and tries an HMAC-verified LAN route first, then the VPS's public IPv6 and IPv4 addresses. The Windows host maintains a WireGuard tunnel to the VPS, where GOST forwards six streaming ports per registered host.

## VPS 部署 / VPS deployment

推荐在 Debian 11/12/13 或 Ubuntu 20.04/22.04/24.04 上使用原生一键脚本。脚本安装内核 WireGuard、独立 nftables 表、GOST 和 AuDesk 控制面，升级时保留 WireGuard 密钥、注册令牌和 `state.json`。

Use the native deployment script on Debian 11/12/13 or Ubuntu 20.04/22.04/24.04. It installs kernel WireGuard, a dedicated nftables table, GOST, and the AuDesk control plane. Upgrades preserve the WireGuard key, enrollment token, and `state.json`.

将 `server/deploy/`、Linux 服务端二进制及其 SHA-256 文件复制到计划部署的 VPS。Caddy 支持指向 VPS 的 DNS 域名和公网 IP。已有 Nginx/OpenResty HTTPS 反代的环境可用 proxy 模式，脚本会打印反代片段。

Copy `server/deploy/`, the Linux server binary, and its SHA-256 file to the intended VPS. Caddy supports a DNS name pointing to the VPS or a public IP address. For an existing Nginx/OpenResty HTTPS reverse proxy, use proxy mode to print the proxy configuration.

```bash
sudo bash deploy-vps.sh --server ./audesk-server-linux-amd64 --https caddy --domain audesk.example.com
sudo bash deploy-vps.sh --server ./audesk-server-linux-amd64 --https proxy --public-url https://audesk.example.com
```

### 无域名纯 IP 自动 HTTPS / Automatic HTTPS without a domain

Caddy 通过 Let's Encrypt 的 `shortlived` 配置签发公网 IPv4 或 IPv6 证书，有效期约六天，由 Caddy 自动续期。脚本会在 Caddy 缺失或版本低于 2.10.0 时，通过官方稳定源安装或升级并再次检查版本。省略目标时优先选择探测到的公网 IPv4，未探测到可用 IPv4 时改用公网 IPv6。也可通过 `--domain <公网IP>` 或 `--public-url <HTTPS origin>` 指定地址。`--ip-https` 要求使用 IP 证书。

Caddy uses Let's Encrypt's `shortlived` profile to issue and automatically renew public IPv4 or IPv6 certificates, which are valid for about six days. The script uses the official stable repository to install or upgrade Caddy when it is missing or older than 2.10.0, then checks the version again. Omit the target to prefer detected public IPv4 and fall back to public IPv6, or select an IP with `--domain` or `--public-url`. The `--ip-https` flag requires an IP certificate.

```bash
sudo bash deploy-vps.sh --server ./audesk-server-linux-amd64 --https caddy --ip-https
sudo bash deploy-vps.sh --server ./audesk-server-linux-amd64 --https caddy --domain 203.0.113.10 --https-port 8443
sudo bash deploy-vps.sh --server ./audesk-server-linux-amd64 --https caddy --public-url 'https://[2001:db8::1]:8443'
```

显式地址是文档示例，部署时请替换为 VPS 的实际公网单播地址。IPv6 在 URL 和二维码中使用方括号。HTTPS 默认使用 TCP 443，使用其他端口时，Windows 注册地址和 Android 配对链接都携带该端口。Caddy 在非默认 HTTPS 端口下使用 TCP 80 上的 HTTP-01。若 VPS 通过 NAT 接收公网流量，Caddy 需要用 `default_sni` 指定该公网 IP，以便向不发送 SNI 的 IP 客户端返回对应证书。

The explicit IPs above are documentation addresses. Replace them with your VPS's real public unicast address. Use brackets around IPv6 in URLs and QR invites. HTTPS defaults to TCP 443. Include a custom port in the Windows enrollment address and Android pair invite. Caddy uses HTTP-01 on TCP 80 when HTTPS uses a custom port. For a VPS receiving traffic through NAT, configure Caddy's `default_sni` with the public IP so clients connecting by IP without SNI receive the correct certificate. [Caddy TLS options](https://caddyserver.com/docs/caddyfile/options#default-sni) · [Let's Encrypt IP certificates](https://letsencrypt.org/2026/01/15/6day-and-ip-general-availability)

- 公网地址可用 `--ipv4`、`--ipv6` 覆盖，`none` 表示关闭该地址族。若对外 IPv6 与本机监听地址不同，另设 `--bind-ipv6`。GOST 支持指定已校验的离线压缩包 `--gost-archive FILE --gost-sha256 HASH`。
- Override public addresses with `--ipv4` and `--ipv6`. Use `none` to disable an address family. Use `--bind-ipv6` when the local listener address differs from the advertised IPv6 address. Supply a verified local GOST archive with `--gost-archive FILE --gost-sha256 HASH`.
- 控制面和 GOST 管理 API 分别监听回环 TCP 8080 和 18080。云安全组开放 HTTPS TCP 443 或自定义端口、WireGuard UDP 51820 或 `--wg-port`，以及每个已注册槽位的六个 Apollo 端口。域名和纯 IP 的 Caddy 模式均需长期放行公网 TCP 80，供 ACME HTTP-01 签发与续期。
- The control plane and GOST Admin API listen on loopback TCP 8080 and 18080, respectively. Allow TCP 443 or the custom HTTPS port, UDP 51820 or `--wg-port` for WireGuard, and six Apollo ports per registered slot. Keep public TCP 80 reachable in both Caddy modes for ACME HTTP-01 issuance and renewal.
- 注册令牌查看命令为 `sudo cat /var/lib/audesk/enroll-token.txt`。卸载执行 `sudo bash uninstall-vps.sh`，需要同时清理注册数据和密钥时加 `--purge`。
- Read the enrollment token with `sudo cat /var/lib/audesk/enroll-token.txt`. Run `sudo bash uninstall-vps.sh` to remove the deployment. Add `--purge` to also remove enrollment state and keys.

| 槽位 / Slot | 偏移 / Offset | TCP | UDP |
| --- | ---: | --- | --- |
| 0 | 0 | 47984, 47989, 48010 | 47998, 47999, 48000 |
| 1 | 100 | 48084, 48089, 48110 | 48098, 48099, 48100 |
| k | 100 × k | 47984/47989/48010 + 偏移 | 47998/47999/48000 + 偏移 |

表格采用默认 Apollo HTTP 端口。目标端口由各主机的 Apollo HTTP 基准推导，偏移只用于 VPS 公网入口。TCP/UDP 47990 始终保留，Apollo 管理端口不进入转发表。

The table assumes Apollo's default HTTP port. Each host's HTTP base determines its target ports. The slot offset applies to the public listeners only. TCP/UDP 47990 remain reserved, and GOST excludes the Apollo administration port.

## Windows 被控端 / Windows host

1. 安装 Apollo 和 AuDesk Host。AuDesk 优先使用安装目录 `wireguard\` 下的 `wireguard.exe` / `wg.exe`，其次是已安装的官方 WireGuard。
2. 在托盘控制中心输入 VPS HTTPS 地址、首次注册令牌和主机名。控制中心读取 Apollo 证书指纹，默认 Apollo HTTP 端口为 47989。
3. 等待 WireGuard 卡片显示最近握手。卡片可切换 IPv4、IPv6 或自动端点，并支持手动重连。生成二维码后交给 Android 扫描。

1. Install Apollo and AuDesk Host. AuDesk checks the bundled `wireguard\` directory first, then the official WireGuard installation.
2. Enter the VPS HTTPS origin, initial enrollment token, and host name in the tray control center. The control center reads the Apollo certificate fingerprint. Apollo HTTP defaults to 47989.
3. Wait for the WireGuard card to show a handshake. It supports manual reconnection and automatic, IPv4 or IPv6 endpoint selection. Generate a QR invite for Android.

隧道服务固定为 `WireGuardTunnel$wg-audesk`。隧道路由仅包含 VPS 的 WireGuard 网关 `/32`。私钥与主机令牌位于受 SYSTEM 和 Administrators ACL 保护的 `secrets\credentials.json`，隧道配置同目录。升级旧 AuDesk 主机时，在同一控制面保存一次注册信息即可补齐 WireGuard 分配并保留已有主机 ID 与配对。

The tunnel service is `WireGuardTunnel$wg-audesk`. Its route covers only the VPS WireGuard gateway `/32`. The private key and host token live in `secrets\credentials.json` alongside the tunnel config under a SYSTEM-and-Administrators ACL. On upgrade, save the existing enrollment against the same control plane to provision WireGuard while retaining the host ID and pairings.

PowerShell 安装器可通过 `-WireGuardBundleDir` 指向两个官方可执行文件。运行 `host/installer/Stage-WireGuard.ps1` 可以将它们从系统安装目录复制到 `dist/wireguard`，随后编译 `AudeskHost.iss`。安装器串流活跃时返回 10，预检错误返回 11。

Pass `-WireGuardBundleDir` to the PowerShell installer to include both official executables. Run `host/installer/Stage-WireGuard.ps1` to stage them in `dist/wireguard` before compiling `AudeskHost.iss`. The installer returns 10 on active streaming and 11 on preflight errors.

## Android 控制端 / Android client

安装通用 Artemis AU APK，扫码或粘贴 `audesk://pair?v=2` 链接后，在 Apollo 上完成 PIN 配对。首次配对校验二维码内的 Apollo 证书 SHA-256，后续 HTTPS 请求使用已保存的证书。路由模式为自动、仅局域网、IPv6 中转或 IPv4 中转。原来的 `p2p` 偏好按自动处理。

Install the generic Artemis AU APK, scan or paste the `audesk://pair?v=2` invite, and complete Apollo PIN pairing. The initial handshake verifies the Apollo certificate fingerprint from the QR code. Subsequent HTTPS requests use the pinned certificate. Route modes are automatic, LAN only, IPv6 relay, and IPv4 relay. The old `p2p` preference resolves to automatic.

端口偏移由 HTTPS 控制面下发，客户端会把偏移应用到原生 HTTPS、RTSP 和三个 UDP 媒体端口。新连接根据当前网络选择路径。活跃串流跨接口或地址族的连续性取决于 Apollo、Android 与公网 NAT，切网恢复效果需实机验证。

The HTTPS control plane provides the slot offset. Android applies it to native HTTPS, RTSP, and the three UDP media ports. New connections select a route on the current network. Active streaming across interface or address-family changes depends on Apollo, Android, and the intervening NAT and needs validation on physical devices.

设备列表中的吊销会撤销 AuDesk 控制面的授权。要同时撤销 Apollo 配对，请在 Apollo 中删除该设备。注销整台主机会撤销该主机的 WireGuard peer 和 GOST 公网入口。

Revoking a device removes its AuDesk control-plane authorization. Remove the device in Apollo to revoke its Apollo pairing as well. Unenrolling a host removes that host's WireGuard peer and GOST public listeners.

## 构建与验证 / Build and verification

- Go 项目在仓库根目录运行 `go vet ./...` 和 `go test -race -count=1 ./...`。Linux AMD64 入口为 `./server/cmd/audesk-server`，Windows AMD64 两个入口为 `./host/cmd/audesk-host-service` 和 `./host/cmd/audesk-hook`。
- Run `go vet ./...` and `go test -race -count=1 ./...` at the repository root. Build `./server/cmd/audesk-server` for Linux AMD64 and the two host commands for Windows AMD64.
- 在本地执行 `bash server/deploy/test-vps.sh` 检查部署参数、站点生成和卸载清理。可用 `CADDY` 环境变量指向本地 Caddy 2.10.0 或更高版本，额外执行配置校验。
- Run `bash server/deploy/test-vps.sh` locally for deployment arguments, site generation, and uninstall cleanup. Set `CADDY` to a local Caddy 2.10.0 or newer binary to validate the generated configurations.
- `host/ui` 是独立 Go 模块，运行 `go vet ./...`、`go test -count=1 ./...` 和 `wails build -platform windows/amd64 -s -o audesk-host-ui.exe`。
- `host/ui` is a separate Go module. Run its vet and tests, then build the tray UI with Wails.
- 在仓库根目录运行 `.\client-android\scripts\build-generic-apk.ps1`。脚本执行全量单测，构建签名 ARM64 APK，并验证清单、签名、原生库和 DEX 路由类。
- Run `.\client-android\scripts\build-generic-apk.ps1` at the repository root. It runs the full unit suite and builds a signed ARM64 APK, then checks the manifest, signature, native library, and route classes in DEX.

[协议与端口说明 / Protocol and port mapping](docs/PROTOCOL.md)
