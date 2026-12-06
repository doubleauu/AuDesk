# AuDesk v2 控制面与原生转发

AuDesk 使用 HTTPS 控制面下发配对与路由信息。LAN 直连通过 HMAC 探测确认。启用 P2P 后，Android 和 Windows 可通过 ICE 建立加密隧道并转发 Apollo 串流。公网中继地址通向 VPS 上的 GOST，GOST 将 Apollo TCP/UDP 流量送入独立 WireGuard 隧道。

## 配对与签名

配对链接格式为 `audesk://pair?v=2&server=…&host=…&name=…&cert=…&code=…`。其中 `server` 是无路径前缀的 HTTPS origin，`host` 是 16 位小写十六进制主机 ID，`cert` 是 Apollo 证书 SHA-256，`code` 是一次性 base64url 配对码。二维码使用前应核对控制面地址与主机证书指纹。配对码默认 300 秒，允许 60–600 秒，每台主机最多保留 5 个有效码。

`server` 支持域名、IPv4 和带方括号的 IPv6，可含自定义 HTTPS 端口。示例为 `https://203.0.113.10`、`https://203.0.113.10:8443`、`https://[2001:db8::1]` 和 `https://[2001:db8::1]:8443`。部署脚本把该 origin 写入 `AUDESK_PUBLIC_URL`，默认 443 省略端口。HTTPS 监听端口纳入 GOST TCP 保留，Caddy 同时保留对应 UDP 端口供 HTTP/3。控制面地址族和端口保留在配对链接中，请求签名只使用下列 `PATH`，协议版本仍为 v2。

无域名部署直接执行 `deploy-vps.sh`（默认启用 Caddy 纯 IP 模式），或通过 `--public-url 'https://[2001:db8::1]:8443'` 指定 origin（替换为实际公网地址）。纯 IP 模式由 Caddy 2.10.0 或更新版本向 Let's Encrypt 申请 `shortlived` IP 证书并自动续期，公网 TCP 80 需长期开放以供 HTTP-01。Windows 和 Android 用系统信任库验证控制面证书。配对链接的 `cert` 对应 Apollo 主机证书。[部署参数和端口](../README.md#第一步部署-linux-vps)

注册使用 VPS enroll bearer。主机管理 API 使用 host bearer。客户端以证书私钥签名请求，头字段为 `X-Audesk-Time`、`X-Audesk-Nonce` 和 `X-Audesk-Signature`。已注册客户端另外发送 `X-Audesk-Client` 证书指纹。签名输入为以下 UTF-8 字段以 LF 拼接，最后一行无尾随 LF。

```text
audesk-v2
METHOD
PATH
UNIX_SECONDS
NONCE
BODY_SHA256_HEX
```

Android 使用 RSA PKCS#1 v1.5 与 SHA-256，签名编码为无填充 base64url。控制面接受时钟偏差 ±45 秒，拒绝重放的随机数。首次 Apollo PIN 配对通过二维码 SHA-256 验证实际主机证书，后续 HTTPS 连接钉扎该证书。VPS 的 AuDesk 授权和 Apollo 本身的设备配对分别生效。

## HTTP 接口

| 方法和路径 | 鉴权 | 用途 |
| --- | --- | --- |
| `GET /healthz` | 无 | `status`、`version`、`revision`、`wg_port`、`wg_interface` |
| `POST /api/v2/hosts/enroll` | Enroll bearer | 注册主机，返回主机凭据、隧道参数和中转分配 |
| `POST /api/v2/hosts/{hostId}/rotate` | Host bearer | 轮换 token，可更新名称、Apollo 指纹、WireGuard 公钥和 Apollo HTTP 端口 |
| `DELETE /api/v2/hosts/{hostId}` | Host bearer | 注销主机、回收隧道地址和端口槽位 |
| `GET /api/v2/hosts/{hostId}/status` | Host bearer | 返回 `wg_latest_handshake`、`wg_connected` 以及最新双栈端点、中继地址、端口偏移与 MTU |
| `POST /api/v2/hosts/{hostId}/pair-codes` | Host bearer | 生成一次性配对码和配对链接 |
| `POST /api/v2/pair/claim` | 请求体客户端证书 + 签名 | 原子消费配对码，签发控制面授权 |
| `GET /api/v2/hosts/{hostId}/clients` | Host bearer | 列出已授权客户端 |
| `DELETE /api/v2/hosts/{hostId}/clients/{clientId}` | Host bearer | 吊销客户端控制面授权 |
| `DELETE /api/v2/hosts/{hostId}/clients/self` | Client signature | 客户端自行撤销控制面授权 |
| `PUT /api/v2/hosts/{hostId}/lan` | Host bearer | 公布 LAN 探测地址、前缀和密钥 |
| `GET /api/v2/hosts/{hostId}/lan` | Client signature | 读取有效 LAN 候选及最新公网路由参数 |
| `GET /api/v2/hosts/{hostId}/p2p/inbox` | Host bearer | 声明主机 P2P 可用，长轮询当前会话 |
| `POST /api/v2/hosts/{hostId}/p2p` | Client signature | 提交 ICE offer，创建 P2P 会话 |
| `POST /api/v2/hosts/{hostId}/p2p/{sid}/answer` | Host bearer | 提交 ICE answer 或拒绝确认 |
| `GET /api/v2/hosts/{hostId}/p2p/{sid}` | Client signature | 等待 answer 或拒绝确认 |
| `PUT /api/v2/hosts/{hostId}/p2p/{sid}` | Client signature | 确认或续期已验证的 P2P 会话 |
| `DELETE /api/v2/hosts/{hostId}/p2p/{sid}` | Client signature | 关闭或取消本客户端的 P2P 会话 |

注册请求含 `name`、`apollo_cert_sha256`、`wg_public_key`，并可传 `apollo_http_port`。WireGuard 公钥为标准 Base64 编码的非全零 32 字节 Curve25519 公钥。注册地址从配置的 IPv4 池依次分配，保留网关与保留地址。已分配主机轮换时保留自己的 IP 和槽位。空闲的 IP 与槽位可被后续主机复用。

注册和轮换的成功响应含 `host_id`、`host_token`、`wg_server_public_key`、`wg_endpoint_ipv4`、`wg_endpoint_ipv6`、`wg_assigned_ip`、`wg_server_ip`、`wg_subnet_cidr`、`wg_mtu`，以及 `relay_ipv4`、`relay_ipv6`、`relay_port_offset`、`apollo_http_port`。WireGuard 默认 UDP 51820、MTU 1380。Windows 端只将 VPS 网关 `/32` 加入 AllowedIPs，并保持 25 秒 keepalive。

配对响应包括 `host_id`、`host_name`、`apollo_cert_sha256`、`client_cert_sha256` 与上述四个中转字段。LAN 响应包括这些中转字段和 `host_name`，并在 LAN 候选有效时携带 `available`、`ipv4`、`prefix`、`udp_port`、`probe_key`、`ipv6`（如主机提供）与 `expires_in`。候选 TTL 为 75 秒，IPv4 候选必须是 RFC 1918 地址。客户端发送由 4 字节 `APQ1`、16 字节随机数、32 字节 HMAC-SHA256 组成的 UDP 49017 探测包，并验证同一随机数、`APR1` 与对应 HMAC。探测确认后直接连接 LAN Apollo 端口。

## P2P 开播前选路

- 自动模式按 LAN、P2P、VPS IPv6、VPS IPv4 依次选路。P2P 从请求会话到验证 Apollo 共用 3 秒。手动 P2P 的预算为 30 秒，开启回退时依次尝试 LAN、VPS IPv6、VPS IPv4。
- VPS 和 Windows Host 默认启用 P2P。VPS 默认下发 Cloudflare 和 Twilio 的 UDP STUN 地址。可设置 `AUDESK_P2P_STUN` 配置两个以逗号分隔的 STUN URL。Windows Host 正在轮询时，签名的 LAN 响应通过 `p2p_stun` 下发 STUN 地址。
- 在 VPS 或 Windows Host 设置 `AUDESK_P2P=0` 可关闭 P2P。Windows Host 也支持 `-p2p=false`，显式命令行参数优先。
- Android 和 Windows 交换 ICE 候选和临时证书指纹。验证加密路径后，P2P 转发 Apollo 六个串流端口。管理端口 47990 和自定义端口偏移 H+1 禁止转发。

## 中转端口

| 协议 | 用途 | 主机端口（以 H 为 HTTP 基准） | 默认端口 |
| --- | --- | --- | ---: |
| TCP | HTTPS | H − 5 | 47984 |
| TCP | HTTP | H | 47989 |
| TCP | RTSP | H + 21 | 48010 |
| UDP | 视频 | H + 9 | 47998 |
| UDP | 控制 | H + 10 | 47999 |
| UDP | 音频 | H + 11 | 48000 |

VPS 入口端口为表内主机端口加 `slot * 100`，映射端口不得超过 65000。固定端口 47990 与每个主机的管理端口 `H + 1` 均被阻断。TCP/UDP 转发的目标始终是已注册主机的 WireGuard IPv4 和原始 Apollo 端口。Android 按公网 IPv6、IPv4 分别使用同一端口偏移，保持 RTSP 请求 URL 的逻辑端口，给实际连接的 RTSP 和基于 SETUP 的 UDP 套接字应用偏移。LAN、默认槽位与普通手动直连的偏移为 0。客户端根据本地公网 IPv6 可用性选择 IPv6 候选，IPv6 路径失败后冷却 5 分钟，网络变更可清除旧网络的冷却。

GOST 为每个地址族生成独立监听。UDP 使用 `keepAlive: true`、`ttl: "120s"`、`readBufferSize: 65535`、`readQueueSize: 1024`、`backlog: 128`。服务端持久化 `gost.json`，Admin API 增删改仅操作受影响的 listener。注册、轮换、注销失败时补偿已应用的 WireGuard 与 GOST 变更。服务端启动时及运行期间根据存储完成对账。可显式选择命令式 reload 回退，整进程 reload 的串流影响由该命令决定。

参考：[GOST 动态配置 API](https://v3.gost.run/tutorials/api/config/)、[GOST 端口转发](https://v3.gost.run/tutorials/port-forwarding/)。
