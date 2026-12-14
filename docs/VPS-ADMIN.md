# AuDesk VPS 管理面板 v0.3.0

服务端保留 `/api/v2` 和现有端口分配，Windows 与 Android v0.2.9 客户端可继续使用。管理界面已编入 Linux amd64 程序。仅升级控制面时，可按下文手动替换服务端。面板的「整机升级」还会更新转发、防火墙、服务单元及相关部署配置。

## 获取程序

从 [v0.3.0 正式版](https://github.com/doubleauu/AuDesk/releases/tag/v0.3.0) 下载 `audesk-server-linux-amd64` 和同一版本的 `SHA256SUMS.txt`。正式发布流程见[发版指南](RELEASE.md)。从对应标签单独构建时，默认沿用共享版本号。

```bash
set -euo pipefail
out=dist/v0.3.0
mkdir -p "$out"
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -mod=readonly -trimpath \
  -o "$out/audesk-server-linux-amd64" ./server/cmd/audesk-server
(cd "$out" && sha256sum audesk-server-linux-amd64 > SHA256SUMS.txt)
```

独立测试候选版可追加链接参数 `-ldflags "-X audesk/server/version.Current=0.3.0-rc.2"`，并在隔离环境核对健康端点返回的版本。自行构建的程序应使用对应的本地校验清单。

## 统计口径

- 服务端每 5 秒采样，页面关闭时仍会采集。Linux 资源来自系统 CPU、内存以及数据目录所在文件系统。读不到的数据以未知或短横线显示。
- 按主机统计 WireGuard 收发增量，方向以 VPS 为准。包括隧道开销，不含绕过 VPS 的直连视频。首次启动、重启、计数不可读或采样中断后重新建立基线。计数器归零后从新值继续累计。统计不能用于精确计费。新鲜度按服务端时间计算，样本达到 30 秒时提示过期。
- 按北京时间将数据计入采样所在小时。默认保留 30 个自然日，可配置 7 至 365 天，每小时清理。月累计只覆盖仍保留的样本。历史页可选近 24 小时、7 天、30 天和单台主机。
- 近 3 分钟有 WireGuard 握手视为在线。串流时长按同一设备相隔不超过 15 秒的连续上报估算，多个设备的时长会累加。控制延迟和丢帧率分别取有效样本均值。P2P 以签发的会话为分母，首次激活为成功，续租不重复计数。
- `admin-history.db` 位于服务端数据目录，保存按主机与小时汇总的数据、管理操作记录、最多 10 份运行配置快照。快照只含注册开关、P2P、配对默认时长和保留天数。恢复前自动保存当前运行配置。快照不含业务密钥、配对数据或整机部署设置，仍应按私有文件保护。数据库不可用时应检查目录权限、可用磁盘和服务日志。
- 网页升级只接受高于当前版本的稳定版。回到旧版本需手动操作。网页检查可以发现更新，不会自动触发升级。选择 latest 时会先核验并锁定稳定版本。任务失败时查看脱敏阶段、退出码和回滚结果。若回滚未完成或无法确认，请暂停重试并核实服务与备份。

## 手动替换服务端

适用于标准 systemd 安装、Linux x86_64、当前版本 v0.2.9。自定义安装需先核实程序、数据和服务单元路径。以下步骤仅在计划维护时由管理员执行。

1. 确认正确的目标机器。逐台确认 Apollo IPC 空闲且 UDP 47998–48000 未被串流占用。状态不明、正在串流或有运维任务时暂停。面板只能识别近期上报。重启控制面可能中断 P2P。
2. 将服务端程序和校验清单放入目标机仅 root 可访问的暂存目录。核对可信来源的 SHA-256。进入该目录，以 root 在同一 Bash 会话中执行以下核验。备份包含敏感文件，只留在目标机受保护目录内。若文件正在变化导致比对失败，暂停并在空闲时重新创建备份。

```bash
set -euo pipefail
umask 077
test "$(uname -m)" = x86_64
test "$(id -u)" = 0
grep -E '^[0-9a-fA-F]{64}  audesk-server-linux-amd64$' SHA256SUMS.txt | sha256sum -c -
systemctl is-active --quiet audesk-server
test ! -e /var/lib/audesk/ops/request.json
if systemctl is-active --quiet audesk-ops.service; then exit 1; fi
bin=/usr/local/libexec/audesk-server
backup=$(mktemp -d /root/audesk-before-upgrade-XXXXXXXX)
echo "$backup"
tar --acls --xattrs --numeric-owner -C / -cf "$backup/restore.tar" \
  usr/local/libexec/audesk-server var/lib/audesk etc/audesk etc/systemd/system/audesk-server.service
tar --acls --xattrs -C / -df "$backup/restore.tar" >/dev/null
(cd "$backup" && sha256sum restore.tar > SHA256SUMS && sha256sum -c SHA256SUMS)
tar -xOf "$backup/restore.tar" usr/local/libexec/audesk-server > "$backup/previous"
cmp "$backup/previous" "$bin"
```

3. 再次确认空闲和备份检查成功，记录上一步输出的备份目录。只替换程序并重启控制面。不要运行整机部署脚本。标准安装的控制面监听地址从本机环境文件中读取，检查时只访问回环接口。

```bash
addr=$(sed -n 's/^AUDESK_HTTP_ADDR=//p' /etc/audesk/server.env)
[[ "$addr" =~ ^127\.0\.0\.1:[0-9]+$ ]]
stage=$(mktemp "$bin.stage-XXXXXXXX")
trap 'rm -f -- "$stage"' EXIT
install -m 0755 audesk-server-linux-amd64 "$stage"
cmp "$stage" audesk-server-linux-amd64
mv -f "$stage" "$bin"
trap - EXIT
systemctl restart audesk-server
curl -fsS --retry 8 --retry-connrefused --retry-delay 1 "http://$addr/healthz" |
  python3 -c 'import sys,json; assert json.load(sys.stdin)["version"]=="0.3.0"'
curl -fsS "http://$addr/admin/" >/dev/null
```

4. 从原 HTTPS 入口登录，核对版本、主机、设备授权、槽位和服务检查。确认原 GOST、WireGuard 和反向代理都正常。约 10 秒后检查统计，流量和质量图需要真实样本。检查失败时及时回退。

## 程序回退

如原会话已关闭，重新进入 root 的 Bash 会话并将 `backup` 设为上面记录的备份目录。再次确认没有串流和运维任务，再执行下列步骤。此次回退保留当前注册数据和新建统计库。不要直接覆盖现有数据目录。

```bash
set -euo pipefail
bin=/usr/local/libexec/audesk-server
(cd "${backup:?}" && sha256sum -c SHA256SUMS)
tar -xOf "$backup/restore.tar" usr/local/libexec/audesk-server | cmp - "$backup/previous"
stage=$(mktemp "$bin.stage-XXXXXXXX")
trap 'rm -f -- "$stage"' EXIT
install -m 0755 "$backup/previous" "$stage"
mv -f "$stage" "$bin"
trap - EXIT
systemctl restart audesk-server
systemctl is-active --quiet audesk-server
```

重新检查回环健康端点、原 HTTPS 管理入口和主机连接，确认服务端版本已回到原值。
