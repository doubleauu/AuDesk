# AuDesk

简体中文 | [English](README.en.md)

AuDesk 是一套面向 [Apollo](https://github.com/ClassicOldSong/Apollo) 串流的自托管远程控制工具，包含 **Linux VPS 中转端**、**Windows 被控端** 和 **Android 控制端**。在局域网内它会优先直连以获得最低延迟，离开局域网后则通过你自己的 VPS 自动走 IPv6 或 IPv4 原生转发，全程不依赖第三方中转服务器或账号。

## 核心特点

- **局域网直连优先**：Android 端自动通过局域网探测（UDP 49017）寻找电脑，不在同一局域网时无缝回退到 VPS 的 IPv6 / IPv4 中转。
- **原生低开销转发**：Windows 端与 VPS 之间维持常驻内核级 WireGuard 隧道，VPS 侧通过 GOST 原生转发串流端口，单台 VPS 可按槽位托管多台电脑。
- **无域名也能自动 HTTPS**：内置 Caddy 自动签发并续期证书，既支持绑定自己的域名，也支持直接用 VPS 公网 IP 自动获取 Let's Encrypt 短期证书。
- **默认安全隔离**：控制面与串流入口彻底阻断 Apollo 管理端口（`47990`），Android 首次配对校验证书指纹并钉扎，本机凭据仅允许系统管理员访问。
- **捕获态本地自绘光标与动态形态同步**：Android 端支持为外接鼠标与实体触控板在本地渲染光标（支持灵敏度、大小、Windows/macOS 主题与 14 种标准桌面形态），在局域网直连、P2P 与 VPS 中继三条链路下均可自动同步远端光标形态变化，并保持指针捕获避免边缘误触。

---

## 快速开始

### 第一步：部署 Linux VPS

支持 **Debian 11 / 12 / 13** 和 **Ubuntu 20.04 / 22.04 / 24.04**（AMD64）。在一台新的 VPS 上直接执行下面任意一条命令即可完成全部安装与配置（脚本会自动从最新 Release 下载服务端并校验 SHA-256）：

**方式一：无域名纯 IP 自动 HTTPS（最简单，复制即跑）**

```bash
# 默认（二进制优先从 GitHub 下载，失败回退 CNB）
curl -fsSL https://raw.githubusercontent.com/doubleauu/AuDesk/main/server/deploy/deploy-vps.sh | sudo bash

# CNB 镜像（二进制优先从 CNB 下载）
curl -fsSL https://cnb.cool/doubleauu/AuDesk/-/git/raw/main/server/deploy/deploy-vps.sh | sudo bash -s -- --mirror cnb
```

**方式二：使用自己的域名（需提前解析到 VPS）**

```bash
curl -fsSL https://raw.githubusercontent.com/doubleauu/AuDesk/main/server/deploy/deploy-vps.sh | sudo bash -s -- --domain remote.example.com
```

**方式三：接入已有的 Nginx / OpenResty 反代**

```bash
curl -fsSL https://raw.githubusercontent.com/doubleauu/AuDesk/main/server/deploy/deploy-vps.sh | sudo bash -s -- --https proxy --public-url https://remote.example.com
```

> `--mirror cnb` 优先从 CNB 下载二进制。服务端版本与摘要默认由 GitHub 提供。若部署机器无法访问 GitHub，请同时传入已独立核验的 `--version <tag> --server-sha256 <sha256>`。

部署完成后，查看用于绑定电脑的首次注册令牌与 VPS Web 管理面板初始密码：

```bash
sudo cat /var/lib/audesk/enroll-token.txt
sudo cat /var/lib/audesk/admin-password.txt
```

浏览器打开控制面地址下的 **`/admin/`**（访问根路径 `/` 会自动跳转）即可登录 VPS Web 管理面板，用于查看多主机 WireGuard 状态与活跃串流、热调整或互换主机端口槽位、管理注册开关与 P2P/STUN 配置，以及一键升级整个 VPS。

#### 云服务器防火墙需要放行的端口

| 协议 | 端口 | 用途 |
| --- | --- | --- |
| TCP | `80` | Caddy 申请与自动续期证书（使用 Caddy 时需保持开放） |
| TCP | `443` | HTTPS 控制面（如指定 `--https-port` 则放行对应端口） |
| UDP | `51820` | WireGuard 隧道（如指定 `--wg-port` 则放行对应端口） |
| TCP | `47984, 47989, 48010` | 默认第 1 台电脑（槽位 0）的串流控制端口 |
| UDP | `47998, 47999, 48000` | 默认第 1 台电脑（槽位 0）的视频、输入与音频端口 |

> **注意**：
> - `TCP / UDP 47990` 属于 Apollo Web 管理端口，**请始终保持关闭**。
> - 同一台 VPS 注册多台电脑时，第 `k` 号槽位的公网端口在默认端口基础上依次加 `k × 100`（例如槽位 1 为 `48084..48110`）。
> - 无域名纯 IP 证书由 Let's Encrypt 签发，有效期约 6 天，Caddy 会自动续期；若 VPS 处于 NAT 后方，需在 Caddy 中配置 `default_sni` 指向公网 IP。

<details>
<summary>常用部署参数与卸载命令</summary>

可在 `sudo bash -s --` 后追加常用参数：

- `--mirror auto|cnb|github`：服务端和 GOST 二进制下载顺序。`auto` 优先 GitHub，`cnb` 优先 CNB
- `--https-port 8443`：自定义 HTTPS 控制面端口（非 443 时注册地址和配对链接会自动带上端口）
- `--http-port 18081`：指定控制面的内部回环 HTTP 端口。默认使用 `8080`，升级时可继承已保存的端口。若其他进程占用该端口，部署会在安装依赖前中止。
- `--wg-port 3479`：自定义 WireGuard 监听端口
- `--ipv4 none` 或 `--ipv6 none`：关闭对应地址族的中转；如公网 IPv6 与网卡监听地址不同，可指定 `--bind-ipv6 <地址>`
- `--version v0.2.0`：安装指定版本的 Release（默认安装 `latest`）
- `--show-token`：部署结束时直接输出注册令牌

如需卸载 VPS 端（默认保留密钥和已注册主机，方便重装恢复）：

```bash
# 国际源
curl -fsSL https://raw.githubusercontent.com/doubleauu/AuDesk/main/server/deploy/uninstall-vps.sh | sudo bash

# 中国大陆免代理直连（CNB 镜像）
curl -fsSL https://cnb.cool/doubleauu/AuDesk/-/git/raw/main/server/deploy/uninstall-vps.sh | sudo bash
```

如需一并清除所有密钥与注册数据，在末尾追加 `-s -- --purge`。

</details>

---

### 第二步：安装 Windows 被控端

1. 前往 [GitHub Releases](https://github.com/doubleauu/AuDesk/releases/latest) 或 [CNB 中国大陆镜像](https://cnb.cool/doubleauu/AuDesk/-/releases) 下载 **`AuDesk-Host-Setup.exe`** 并运行安装（内置宿主服务、Apollo 钩子、托盘控制中心及官方签名 WireGuard）。
2. **自动处理 [Apollo](https://github.com/ClassicOldSong/Apollo)**：
   - 如果电脑**尚未安装 Apollo**，向导会默认勾选「在线下载并安装官方 Apollo v0.4.6」（内置官方 SHA-256 强制校验，默认官方源失败时自动回退至 CNB 大陆镜像；也支持自定义 HTTPS 镜像或将官方 `Apollo-0.4.6.exe` 放在安装包同目录离线安装；若网络不可用，可跳过并继续完成 AuDesk 安装）。
   - 如果电脑**已安装 Apollo**，安装器会自动跳过，绝不覆盖你现有的 Apollo 配置。
3. 打开托盘控制中心，填入上一步获取的 **VPS HTTPS 地址**、**注册令牌** 与 **主机名** 并保存（系统会自动读取本机 Apollo 证书指纹）。
4. 等待 WireGuard 状态显示为 **已握手**（可随时在面板中切换自动 / IPv4 / IPv6 端点），然后点击生成 **配对二维码**。

---

### 第三步：安装 Android 控制端

1. 前往 [GitHub Releases](https://github.com/doubleauu/AuDesk/releases/latest) 或 [CNB 中国大陆镜像](https://cnb.cool/doubleauu/AuDesk/-/releases) 下载最新的 **`Artemis-AU-*-generic-arm64.apk`** 并安装。
2. 扫描 Windows 托盘生成的二维码（或粘贴 `audesk://pair?v=2...` 配对链接），按提示完成一次 Apollo PIN 配对即可开始连接。
3. 应用内支持按需切换连接路由：**自动**、**仅局域网**、**P2P 直连**、**IPv6 中转**、**IPv4 中转**。
4. 使用外接鼠标或磁吸触控板时，可在设置中开启 **捕获态本地自绘光标**（默认关闭），配合 `Ctrl+Alt+Shift+N` 隐藏 Apollo 远端光标、`Ctrl+Alt+Shift+C` 切换光标模式。

---

## 日常管理说明

- **下载包校验**：每次 Release 仅提供 Linux 服务端、Windows 安装包、Android APK 三个核心文件及一份 `SHA256SUMS.txt`，可在安装前核对完整性。
- **移除单台手机/平板**：在 Windows 托盘的设备列表中吊销会撤销 AuDesk 控制面授权；如需彻底取消串流权限，请同时在 Apollo 中删除该设备。
- **注销电脑**：在托盘点击注销主机后，VPS 会自动移除对应的 WireGuard 节点和公网转发端口。
- **升级体验**：重新运行 VPS 部署命令或 Windows 安装包均可平滑覆盖升级，已有的密钥、配对记录和配置会自动保留。

---

## 源码构建与更多文档

- **服务端与宿主测试**：在仓库根目录执行 `go vet ./...`、`go test -race -count=1 ./...` 与 `node --test server/web/app.test.cjs`
- **VPS 脚本测试**：在 Linux / WSL 中执行 `bash server/deploy/test-vps.sh`
- **托盘控制中心测试**：进入 `host/ui` 执行 `go test -count=1 ./...` 与 `node --test frontend/app.test.cjs`
- **Android 构建与测试**：在仓库根目录执行 `.\client-android\scripts\build-generic-apk.ps1`

进一步了解细节请查阅：

- [协议与端口映射说明](docs/PROTOCOL.md)
- [三端发版与 CI 维护指南](docs/RELEASE.md)
