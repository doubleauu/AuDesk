# AuDesk（中英文对照 / Bilingual Documentation）

**AuDesk** 是一套基于 Apollo 串流构建的自托管、免 WireGuard 远程控制套件，三个核心端与共享协议/传输层统一维护在同一仓库中。

**AuDesk** is a self-hosted, WireGuard-free remote control suite built on top of Apollo streaming. All three projects and the shared protocol/transport layers live in this monorepo.

---

## 核心模块 / Architecture & Modules

1. **`server/` (`audesk-server`)**
   - **中文**：单一非特权 Go Docker 容器（UID `10001`、`cap_drop: ALL`、`no-new-privileges`），集成多宿主机注册与凭据轮换、一次性二维码配对（`audesk://pair?v=2`）、局域网路由发布/发现、ICE 信令、RFC 5389 STUN（`UDP 3478`）以及单端口双栈 UDP 中继（`UDP 3479`，线协议 `audesk-relay-v2`）。
   - **English**: Single unprivileged Go Docker container (UID `10001`, `cap_drop: ALL`, `no-new-privileges`) combining multi-host enrollment & credential rotation, one-time QR pairing (`audesk://pair?v=2`), LAN route publication/discovery, ICE signaling, RFC 5389 STUN (`UDP 3478`), and a single-port dual-stack UDP relay (`UDP 3479`, wire protocol `audesk-relay-v2`).

2. **`host/` (`AuDesk Host`)**
   - **中文**：Windows 被控端套件：
     - `host/cmd/audesk-host-service`：Go Windows Service（Session 0 运行，零 Python/PowerShell 运行时依赖），集成原生局域网发现（`UDP 49017`）、ICE / UDP 中继宿主机桥、配置与密钥分离存储（`settings.json` + 严格 ACL 保护的 `secrets\credentials.json`），以及内核级 ACL 保护的 Named Pipe IPC。
     - `host/cmd/audesk-hook`：原生 Win32 轻量钩子命令行工具，负责 16px DPI 感知小光标切换与断流延迟自动锁屏。
     - `host/ui`：轻量级 Wails v2（Go + WebView2）托盘可视化控制中心（状态仪表盘、VPS 注册、二维码配对与设备即时吊销、钩子开关、串流保护急救箱、脱敏日志查看）。
     - `host/installer`：统一 PowerShell 安装/卸载脚本（`Install-AuDeskHost.ps1` / `Uninstall-AuDeskHost.ps1`）与 Inno Setup 打包脚本（`AudeskHost.iss`），具备零修改前置自检（Zero-Mutation Preflight）。
   - **English**: Windows controlled-PC suite:
     - `host/cmd/audesk-host-service`: Go Windows Service (Session 0, zero Python/PowerShell runtime dependency) combining native LAN discovery (`UDP 49017`), ICE/UDP-Relay host bridge, split config & secret storage (`settings.json` + strictly ACL-protected `secrets\credentials.json`), and kernel-ACL-protected Named Pipe IPC.
     - `host/cmd/audesk-hook`: Native Win32 hook CLI for 16px DPI-aware small cursor toggling and delayed auto-lock on stream disconnect.
     - `host/ui`: Lightweight Wails v2 (Go + WebView2) visual tray control center (status dashboard, VPS enrollment, QR pairing & immediate device revocation, hook switches, active-stream-guarded emergency toolbox, sanitized logs).
     - `host/installer`: Unified PowerShell install/uninstall scripts (`Install-AuDeskHost.ps1` / `Uninstall-AuDeskHost.ps1`) and Inno Setup script (`AudeskHost.iss`) with zero-mutation preflight checks.

3. **`client-android/` (`Artemis AU` 通用 APK / Generic APK)**
   - **中文**：Android 主控端，使用 `-PgenericBuild=true` 构建，**编译期零私密地址/指纹/中继 IP**。支持多宿主机运行时存储（`ApolloRouteStore`）、独占式 6 端口本地环回桥协调器（`AuDeskBridgeManager`）、内置相机扫码与 `audesk://pair?v=2` 深链绑定（连网前人工确认及证书指纹钉扎）。
   - **English**: Android controlling client built with `-PgenericBuild=true` (**zero compile-time private URLs, host fingerprints, or relay IPs**), featuring runtime multi-host storage (`ApolloRouteStore`), an exclusive 6-port loopback bridge coordinator (`AuDeskBridgeManager`), in-app camera QR scanning and `audesk://pair?v=2` deep-link binding (pre-network confirmation and certificate pinning).

4. **`protocol/` & `transport/`**
   - **中文**：共享 Go v2 协议、ICE 与 UDP 中继传输层，以及 Android ARM64 `gomobile` 绑定（`transport/mobile` → `audesk-transport-0.2.0-arm64.aar`）。桥接仅转发 Apollo 所需的六个端口。
   - **English**: Shared Go v2 protocol, ICE and UDP relay transport, and Android ARM64 `gomobile` bindings (`transport/mobile` → `audesk-transport-0.2.0-arm64.aar`). The bridge forwards only Apollo's six required ports.

## 媒体与路由 / Media and Routing

- **中文**：双方协商 `audesk-bridge-v2` 后，TCP 继续使用 QUIC 流，UDP 媒体经 Direct AEAD 旁路传输，使用 ChaCha20-Poly1305、私有 `0x0D` 分流标记及 2048 包抗重放窗口。与 v1 端点协商时，UDP 媒体通过 QUIC DATAGRAM 转发。详见[协议说明](docs/PROTOCOL.md#direct-udp-media-bridge-v2)。
- **English**: When both endpoints negotiate `audesk-bridge-v2`, TCP uses QUIC streams and UDP media takes the Direct AEAD bypass with ChaCha20-Poly1305, a private `0x0D` demultiplexing marker, and a 2048-packet replay window. With a v1 peer, UDP media uses QUIC DATAGRAM. See the [protocol documentation](docs/PROTOCOL.md#direct-udp-media-bridge-v2).
- **中文**：中继接到新 NAT 地址发来的数据时，可用 `ADRN` 提示端点快速发送经过认证的重绑定请求。Android 控制面操作（添加、在线轮询、配对、解除配对、应用列表和退出应用）优先走已验证 LAN，再走 Relay。自动串流依次尝试 ICE、LAN、IPv6 Relay 和 IPv4 Relay。
- **English**: The relay can send an `ADRN` hint when data arrives from a new NAT address so the endpoint can quickly send an authenticated rebind. Android control-plane operations (add, online polling, pair, unpair, app list, and quit) prefer verified LAN, then Relay. Automatic streaming tries ICE, LAN, IPv6 Relay, then IPv4 Relay.

---

## 端口与安全边界 / Ports & Security Boundaries

| 端口 / Port | 协议 / Protocol | 用途（中文） | Purpose (English) |
| --- | --- | --- | --- |
| `443` → `127.0.0.1:8080` | TCP (HTTPS) | 控制面反代入口（注册、配对、ICE 信令、吊销） | HTTPS control plane behind reverse proxy (enrollment, pairing, ICE signaling, revocation) |
| `3478` | UDP | RFC 5389 STUN 公网地址探测 | RFC 5389 STUN NAT traversal |
| `3479` | UDP | 双栈 IPv4/IPv6 中继，转发 QUIC 和 Direct AEAD（`audesk-relay-v2`） | Dual-stack IPv4/IPv6 relay for QUIC and Direct AEAD (`audesk-relay-v2`) |
| `49017` | UDP (LAN) | 宿主机原生局域网发现探测端口 | Host native LAN discovery probe/response port |
| `47984, 47989, 48010` / `47998–48000` | TCP / UDP (Tunnel) | 隧道白名单转发的 6 个 Apollo 端口；**`47990` 管理端口强制阻断** | Strictly allowlisted 6 Apollo ports over tunnel; **management port `47990` is always blocked** |

---

## 快速开始 / Quick Start

### 1. VPS Docker 部署 / VPS Docker Deployment (`server/docker/`)

```bash
cd server/docker
cp .env.example .env
# 编辑 .env，填写外网域名（AUDESK_PUBLIC_URL）及可选公网中继 IP
# Edit .env with your external HTTPS domain (AUDESK_PUBLIC_URL) and optional public relay IPs

# 将当前提交写入 OCI 标签、启动日志和 /healthz / Stamp the current revision in the OCI label, startup log, and /healthz
export AUDESK_GIT_REV="$(git rev-parse HEAD)"

# 模式 A：复用已有 Nginx / OpenResty HTTPS 反向代理（默认仅监听 127.0.0.1:8080）
# Mode A: Behind an existing Nginx / OpenResty HTTPS reverse proxy (binds 127.0.0.1:8080 by default)
docker compose up -d --build

# 模式 B：全新 VPS 独立部署，使用内置 Caddy 自动签发 HTTPS 证书
# Mode B: Standalone fresh VPS with automatic Caddy HTTPS
cp Caddyfile.example Caddyfile   # 编辑域名 / edit domain
docker compose --profile caddy up -d --build
```

- **首次启动获取注册令牌 / Initial Enrollment Token**:
  - **中文**：若未预设 `AUDESK_ENROLL_TOKEN`，服务端首次启动会自动在命名卷 `audesk-data` 内生成 `/data/enroll-token.txt`（不打印到容器日志），可通过 `docker compose exec audesk-server cat /data/enroll-token.txt` 查看。
  - **English**: On first start without `AUDESK_ENROLL_TOKEN`, the server generates an initial host enrollment token inside the `audesk-data` named volume at `/data/enroll-token.txt` (kept out of logs). Read it via `docker compose exec audesk-server cat /data/enroll-token.txt`.

- **从旧版 `./data` 挂载迁移至 `audesk-data` 命名卷 / Upgrading from Legacy `./data` Bind-Mount**:
  - **中文**：当前 `docker-compose.yml` 默认使用命名卷 `audesk-data`，确保全新 Linux VPS 首次启动时非 root UID `10001` 开箱即有写权限。若从旧版 `./data` 目录迁移，请在启动前执行一次数据拷贝：
  - **English**: The updated `docker-compose.yml` uses the named volume `audesk-data` so non-root UID `10001` has write permissions out of the box on a fresh Linux VPS. When upgrading from a legacy `./data` bind-mount, copy existing state once before starting:
  ```bash
  docker volume create audesk-data
  docker run --rm -v "$(pwd)/data:/src:ro" -v audesk-data:/dst alpine sh -c 'cp -a /src/. /dst/ && chown -R 10001:10001 /dst'
  ```

- **反向代理可信网段 / Trusted Proxy CIDRs (`AUDESK_TRUSTED_PROXIES`)**:
  - **中文**：`audesk-server` 二进制自身默认仅信任环回地址（`127.0.0.1/32,::1/128`）传入的 `X-Real-IP`；`docker-compose.yml` 为兼顾 `--profile caddy` 及宿主机反代，默认配置为环回与私网网段，生产环境建议在 `.env` 中将 `AUDESK_TRUSTED_PROXIES` 收紧为实际反代的精确 IP/CIDR。
  - **English**: The `audesk-server` binary defaults to trusting `X-Real-IP` from loopback only (`127.0.0.1/32,::1/128`). `docker-compose.yml` expands this default to loopback plus private bridge subnets so `--profile caddy` and host proxies work out of the box; tighten `AUDESK_TRUSTED_PROXIES` in `.env` to your exact reverse-proxy IP/CIDR in production.

---

### 2. 编译与测试 Go 服务端、传输层与 Windows 宿主机 / Build & Test Go Server, Transport, and Windows Host

```powershell
# 全量静态检查与单元测试 / Static checks and unit tests
go vet ./...
go test -count=1 ./...

# 交叉编译 Linux AMD64 服务端 / Cross-compile Linux AMD64 server binary
$env:GOOS='linux'; $env:GOARCH='amd64'; $env:CGO_ENABLED='0'
go build -trimpath -ldflags="-s -w" -o dist/audesk-server-linux-amd64 ./server/cmd/audesk-server
Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED

# 编译 Windows 宿主机服务与钩子程序 / Build Windows host service & hook binaries
go build -trimpath -ldflags="-s -w" -o dist/audesk-host-service.exe ./host/cmd/audesk-host-service
go build -trimpath -ldflags="-s -w -H=windowsgui" -o dist/audesk-hook.exe ./host/cmd/audesk-hook

# 测试并编译 Wails 托盘控制中心 / Test & build Wails tray UI
Push-Location host/ui
go vet ./...
go test -count=1 ./...
wails build -clean -s -o audesk-host-ui.exe
Copy-Item -Force build\bin\audesk-host-ui.exe ..\..\dist\audesk-host-ui.exe
Pop-Location

# 编译 Android ARM64 传输库 AAR（audesk-relay-v2 协议）/ Build Android ARM64 transport AAR
gomobile bind -target=android/arm64 -androidapi 24 -javapkg com.limelight.ice -o dist/audesk-transport-0.2.0-arm64.aar ./transport/mobile
```

---

### 3. 测试并打包通用版 Android APK / Test & Build Generic Android APK (`client-android/`)

```powershell
.\client-android\scripts\build-generic-apk.ps1
```

- **中文**：脚本会自动运行 Android 全量单元测试、强制启用 `-PgenericBuild=true`（若注入任何 `apolloRoute*` 私密属性将直接中断构建）、验证 `testOnly=false` 与签名、校验 `libgojni.so` 中的 `audesk-relay-v2` 标记与 DEX 符号，并输出签名通用安装包（如 `dist/Artemis-AU-20.2.6.10-generic-arm64.apk`）。只需安装一次，即可通过扫码或 `audesk://pair?v=2` 链接动态绑定任意多台 Windows 宿主机。
- **English**: The script runs the full Android unit test suite, enforces `-PgenericBuild=true` (failing the build if any private `apolloRoute*` property is injected), verifies `testOnly=false`, APK signature, `audesk-relay-v2` inside `libgojni.so`, and DEX descriptors, then outputs a signed generic ARM64 APK (e.g., `dist/Artemis-AU-20.2.6.10-generic-arm64.apk`). Install once and bind any number of Windows hosts via QR code or `audesk://pair?v=2` deep link.

---

### 4. Windows 宿主机安装与沙箱预览 / Windows Host Install & Sandbox Preview

#### 正式安装 / Production Install (Administrator PowerShell)

```powershell
# 安装 AuDesk Host 服务、ACL 隔离目录与托盘自启（可选联动写入 Apollo 钩子）
# Install AuDesk Host service, ACL-isolated data dir, and tray autostart (optionally merge Apollo hooks)
.\host\installer\Install-AuDeskHost.ps1 -ConfigureApolloHooks
```

- **中文**：安装脚本具备零修改前置检查（串流活跃时返回退出码 `10`，权限或缺失产物错误返回 `11`，不会破坏现有服务）；服务将非敏感配置写入 `C:\ProgramData\AuDeskHost\settings.json`，将私钥/令牌隔离在仅 `SYSTEM` 与 `Administrators` 可访问的 `secrets\credentials.json`。
- **English**: The installer runs zero-mutation preflight checks first (exiting `10` if a stream is active, `11` on elevation/prerequisite errors without touching live services). The service stores non-secret settings in `C:\ProgramData\AuDeskHost\settings.json` and isolates private keys/tokens under `secrets\credentials.json` accessible only to `SYSTEM` and `Administrators`.

#### 沙箱预览（不影响宿主机现网服务）/ Sandbox Preview (Without Touching Live Services)

```powershell
# 终端 1：在独立沙箱中运行宿主机后台服务
# Terminal 1: Run host daemon in an isolated sandbox
.\dist\audesk-host-service.exe -console -config "$env:TEMP\audesk-sandbox\settings.json" -log "$env:TEMP\audesk-sandbox\host.log" -pipe "\\.\pipe\audesk-sandbox" -lan-port 49117

# 终端 2：启动指向沙箱管道的托盘控制中心
# Terminal 2: Launch visual tray UI pointing at the sandbox pipe
.\dist\audesk-host-ui.exe -pipe "\\.\pipe\audesk-sandbox"
```

---

## 仓库与提交规范 / Repository & Commit Conventions

- **中文**：严禁将现网 VPS 地址、签名密钥库、私钥、注册令牌或业务运行日志提交入库；本项目 README 文档与 Git 提交信息统一采用**中英文对照**格式。
- **English**: Never commit live VPS endpoints, signing keystores, private keys, enrollment tokens, or runtime logs to Git. Project README documentation and Git commit messages follow a **bilingual Chinese-English** convention.
