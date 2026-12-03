#!/usr/bin/env bash
set -euo pipefail
umask 077

usage() {
  cat <<'EOF'
Usage: deploy-vps.sh --https caddy --domain DOMAIN [options]
       deploy-vps.sh --https proxy --public-url https://DOMAIN [options]
  --server FILE              Linux audesk-server binary (default: ../../dist/audesk-server-linux-amd64)
  --server-sha256 HASH       SHA-256 (default: read FILE.sha256)
  --gost-archive FILE        Local GOST 3.x .tar.gz (requires --gost-sha256)
  --gost-sha256 HASH         SHA-256 for the local archive
  --ipv4 ADDRESS|none        Advertised public IPv4 (default: autodetect)
  --ipv6 ADDRESS|none        Advertised public IPv6 (default: autodetect)
  --bind-ipv6 ADDRESS        IPv6 present on this VPS (default: advertised IPv6)
  --wg-cidr ADDRESS/PREFIX   WireGuard gateway and prefix (default: 10.78.0.1/16)
  --wg-port PORT             WireGuard UDP port (default: 51820)
  --show-token              Print the enrollment token explicitly
EOF
}

die() { printf '%s\n' "$*" >&2; exit 1; }
[[ ${1:-} != -h && ${1:-} != --help ]] || { usage; exit 0; }
https='' domain='' public_url='' ipv4=auto ipv6=auto bind_ipv6=''
wg_cidr=10.78.0.1/16 wg_port=51820 gost_archive='' gost_sha='' server_sha='' show_token=0
script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
server="$script_dir/../../dist/audesk-server-linux-amd64"
while (($#)); do
  case "$1" in
    --show-token) show_token=1; shift; continue ;;
    --https|--domain|--public-url|--server|--server-sha256|--gost-archive|--gost-sha256|--ipv4|--ipv6|--bind-ipv6|--wg-cidr|--wg-port)
      (($# >= 2)) || die "Missing value for $1"
      case "$1" in
        --https) https=$2 ;;
        --domain) domain=$2 ;;
        --public-url) public_url=$2 ;;
        --server) server=$2 ;;
        --server-sha256) server_sha=$2 ;;
        --gost-archive) gost_archive=$2 ;;
        --gost-sha256) gost_sha=$2 ;;
        --ipv4) ipv4=$2 ;;
        --ipv6) ipv6=$2 ;;
        --bind-ipv6) bind_ipv6=$2 ;;
        --wg-cidr) wg_cidr=$2 ;;
        --wg-port) wg_port=$2 ;;
      esac
      shift 2 ;;
    *) die "Unknown argument: $1" ;;
  esac
done

if [[ -t 0 ]]; then
  if [[ -z $https ]]; then read -r -p 'HTTPS mode (caddy/proxy): ' https; fi
  if [[ $https == caddy && -z $domain ]]; then read -r -p 'Public DNS name: ' domain; fi
  if [[ $https == proxy && -z $public_url && -z $domain ]]; then
    read -r -p 'Public HTTPS origin: ' public_url
  fi
fi
[[ $https == proxy || $https == caddy ]] || { usage >&2; die 'Select an HTTPS mode.'; }
domain_pattern='^([a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?\.)+[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?$'
if [[ $https == caddy ]]; then
  [[ $domain =~ $domain_pattern ]] || die 'Caddy requires a valid DNS name.'
  [[ -z $public_url || $public_url == "https://$domain" ]] || die 'Public URL must match the Caddy domain.'
fi
if [[ -z $public_url ]]; then public_url="https://$domain"; fi
[[ $public_url =~ ^https://[^[:space:]/?#@]+$ ]] || die 'Use an HTTPS origin without a path or credentials.'
[[ $wg_port =~ ^[1-9][0-9]{0,4}$ ]] && ((wg_port <= 65535)) || die 'Invalid WireGuard UDP port.'
[[ $(id -u) == 0 ]] || die 'Run as root.'
[[ $(uname -s) == Linux && -d /run/systemd/system ]] || die 'A running Linux systemd instance is required.'
. /etc/os-release
case "$ID:$VERSION_ID" in
  debian:11|debian:12|debian:13|ubuntu:20.04|ubuntu:22.04|ubuntu:24.04) ;;
  *) die 'Supported systems are Debian 11/12/13 and Ubuntu 20.04/22.04/24.04.' ;;
esac
[[ -f $server ]] || die 'AuDesk server binary missing. Specify --server.'
if [[ -z $server_sha && -r $server.sha256 ]]; then
  read -r server_sha _ < "$server.sha256"
fi
verify_sha() {
  local file=$1 expected=$2 actual
  [[ $expected =~ ^[a-fA-F0-9]{64}$ ]] || die 'A valid SHA-256 is required.'
  actual=$(sha256sum < "$file")
  [[ ${actual%% *} == "${expected,,}" ]] || die 'SHA-256 mismatch.'
}
verify_sha "$server" "$server_sha"
if [[ -n $gost_archive ]]; then verify_sha "$gost_archive" "$gost_sha"; fi

exec 9>/run/lock/audesk-deploy.lock
flock -x 9
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
export DEBIAN_FRONTEND=noninteractive
ensure_packages() {
  local package
  local -a missing=()
  for package in "$@"; do
    if [[ $(dpkg-query -W -f='${Status}' "$package" 2>/dev/null || true) != 'install ok installed' ]]; then
      missing+=("$package")
    fi
  done
  if ((${#missing[@]})); then
    (umask 022; apt-get update; apt-get install -y --no-upgrade --no-install-recommends "${missing[@]}")
  fi
}
ensure_packages wireguard-tools nftables curl ca-certificates iproute2 python3
modprobe wireguard 2>/dev/null || [[ -d /sys/module/wireguard ]] || die 'Kernel WireGuard is unavailable.'

if [[ $ipv4 == auto ]]; then ipv4=$(curl -4fsS --max-time 5 https://api64.ipify.org || true); fi
if [[ $ipv6 == auto ]]; then ipv6=$(curl -6fsS --max-time 5 https://api64.ipify.org || true); fi
if [[ $ipv4 == none ]]; then ipv4=''; fi
if [[ $ipv6 == none ]]; then ipv6=''; fi
if [[ -z $bind_ipv6 ]]; then bind_ipv6=$ipv6; fi
read -r wg_ip wg_subnet < <(python3 - "$wg_cidr" "$ipv4" "$ipv6" "$bind_ipv6" "$public_url" <<'PY'
import ipaddress
import sys
from urllib.parse import urlsplit
try:
    gateway = ipaddress.IPv4Interface(sys.argv[1])
    if gateway.network.prefixlen > 29 or not gateway.ip.is_private or gateway.ip != gateway.network.network_address + 1:
        raise ValueError("WireGuard gateway must be the first usable address of a private IPv4 subnet (/29 or larger)")
    if not (sys.argv[2] or sys.argv[3]):
        raise ValueError("Configure at least one public IP address")
    for raw, family in zip(sys.argv[2:5], (4, 6, 6)):
        if raw:
            ip = ipaddress.ip_address(raw)
            if ip.version != family or ip.is_unspecified or ip.is_multicast or '%' in raw:
                raise ValueError("Invalid relay IP address")
    origin = urlsplit(sys.argv[5])
    if not origin.hostname or origin.username or origin.password or (origin.port is not None and origin.port == 0):
        raise ValueError("Invalid public HTTPS origin")
    print(gateway.ip, gateway.network)
except ValueError as exc:
    print(exc, file=sys.stderr)
    sys.exit(1)
PY
) || die 'Network configuration validation failed.'
if [[ -n $ipv6 ]]; then
  ip -6 -o addr show | python3 -c '
import ipaddress, sys
target = ipaddress.IPv6Address(sys.argv[1])
sys.exit(not any(ipaddress.IPv6Interface(line.split()[3]).ip == target for line in sys.stdin))
' "$bind_ipv6" || die 'Set --bind-ipv6 to the corresponding IPv6 address assigned to this VPS.'
fi

if [[ -z $gost_archive ]]; then
  gost_version=3.3.3
  case "$(uname -m)" in
    x86_64) arch=amd64; gost_sha=f4c1255dc892a7014c0ad6e5f1c3573108f7bea4403f04f21873406ab58aa666 ;;
    *) die 'Automatic GOST downloads are provided for AMD64. For other architectures use --gost-archive.' ;;
  esac
  asset="gost_${gost_version}_linux_${arch}.tar.gz"
  gost_archive="$tmp/$asset"
  curl --proto '=https' -fSL --retry 3 --max-time 180 -o "$gost_archive" \
    "https://github.com/go-gost/gost/releases/download/v${gost_version}/$asset"
  verify_sha "$gost_archive" "$gost_sha"
fi
tar -xOzf "$gost_archive" gost > "$tmp/gost"
chmod 0700 "$tmp/gost"
"$tmp/gost" -V 2>&1 | grep -Eq '(^|[[:space:]])v?3\.[0-9]+\.[0-9]+' || die 'GOST 3.x is required.'

# Keep the deployed gateway, private key and state across upgrades.
install -d -m 0700 /etc/wireguard
key=/etc/wireguard/wg-audesk.key
wg_config=/etc/wireguard/wg-audesk.conf
if [[ -e $wg_config && ! -s $key ]]; then die 'Existing WireGuard config has no managed key file.'; fi
if [[ ! -s $key ]]; then
  wg genkey > "$tmp/wg.key"
  install -m 0600 "$tmp/wg.key" "$key"
fi
chmod 0600 "$key"
cat > "$tmp/wg.conf" <<EOF
[Interface]
PrivateKey = $(<"$key")
Address = $wg_cidr
ListenPort = $wg_port
MTU = 1380
EOF
if [[ -f $wg_config ]]; then
  cmp -s "$wg_config" "$tmp/wg.conf" || die 'Existing wg-audesk.conf differs. Use the original gateway/port on upgrade.'
else
  install -m 0600 "$tmp/wg.conf" "$wg_config"
fi

getent group audesk >/dev/null || groupadd --system audesk
id audesk >/dev/null 2>&1 || useradd --system -g audesk -d /var/lib/audesk -s /usr/sbin/nologin audesk
id audesk-gost >/dev/null 2>&1 || useradd --system -g audesk -d /nonexistent -s /usr/sbin/nologin audesk-gost
install -d -o audesk -g audesk -m 0750 /var/lib/audesk
install -d -m 0755 /etc/audesk /etc/nftables.d /usr/local/libexec
if [[ ! -e /var/lib/audesk/gost.json ]]; then
  printf '{"services":[]}\n' > "$tmp/gost.json"
  install -o audesk -g audesk -m 0640 "$tmp/gost.json" /var/lib/audesk/gost.json
fi
gost_env=/etc/audesk/gost.env
gost_changed=0
if [[ ! -e $gost_env ]]; then
  gost_pass=$(python3 -c 'import secrets; print(secrets.token_hex(32))')
  printf 'GOST_API=audesk:%s@127.0.0.1:18080\n' "$gost_pass" > "$tmp/gost.env"
  install -m 0600 "$tmp/gost.env" "$gost_env"
  gost_changed=1
else
  gost_api=$(<"$gost_env")
  [[ $gost_api =~ ^GOST_API=audesk:([[:xdigit:]]{64})@127\.0\.0\.1:18080$ ]] ||
    die 'Existing GOST credentials file has an invalid format.'
  gost_pass=${BASH_REMATCH[1]}
fi
chmod 0600 "$gost_env"
cat > "$tmp/server.env" <<EOF
AUDESK_GOST_API_USER=audesk
AUDESK_GOST_API_PASSWORD=$gost_pass
AUDESK_HTTP_ADDR=127.0.0.1:8080
AUDESK_DATA_DIR=/var/lib/audesk
AUDESK_PUBLIC_URL=$public_url
AUDESK_RELAY_IPV4=$ipv4
AUDESK_RELAY_IPV6=$ipv6
AUDESK_GOST_BIND_IPV6=$bind_ipv6
AUDESK_WG_PORT=$wg_port
AUDESK_WG_SUBNET=$wg_subnet
EOF
install -m 0600 "$tmp/server.env" /etc/audesk/server.env
install -m 0755 "$server" /usr/local/libexec/.audesk-server.new
mv -f /usr/local/libexec/.audesk-server.new /usr/local/libexec/audesk-server
if ! cmp -s "$tmp/gost" /usr/local/libexec/audesk-gost; then
  gost_changed=1
  install -m 0755 "$tmp/gost" /usr/local/libexec/.audesk-gost.new
  mv -f /usr/local/libexec/.audesk-gost.new /usr/local/libexec/audesk-gost
fi

cat > "$tmp/audesk-wg.nft" <<EOF
table inet audesk_wg {
  chain input {
    type filter hook input priority -5; policy accept;
    iifname "wg-audesk" ip daddr $wg_ip ct state established,related accept
    iifname "wg-audesk" ip daddr $wg_ip icmp type echo-request accept
    iifname "wg-audesk" drop
  }
  chain forward {
    type filter hook forward priority -5; policy accept;
    iifname "wg-audesk" drop
    oifname "wg-audesk" drop
  }
}
EOF
install -m 0644 "$tmp/audesk-wg.nft" /etc/nftables.d/audesk-wg.nft
cat > "$tmp/audesk-wg-firewall" <<'EOF'
#!/bin/sh
set -eu
case "$1" in
  load)
    {
      if /usr/sbin/nft list table inet audesk_wg >/dev/null 2>&1; then
        printf 'delete table inet audesk_wg\n'
      fi
      cat /etc/nftables.d/audesk-wg.nft
    } | /usr/sbin/nft -f -
    ;;
  unload)
    if /usr/sbin/nft list table inet audesk_wg >/dev/null 2>&1; then
      /usr/sbin/nft delete table inet audesk_wg
    fi
    ;;
  *) exit 2 ;;
esac
EOF
install -m 0755 "$tmp/audesk-wg-firewall" /usr/local/libexec/audesk-wg-firewall

cat > "$tmp/audesk-wg-firewall.service" <<'EOF'
[Unit]
Description=AuDesk WireGuard input isolation
After=nftables.service
Before=wg-quick@wg-audesk.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/libexec/audesk-wg-firewall load
ExecReload=/usr/local/libexec/audesk-wg-firewall load
ExecStop=/usr/local/libexec/audesk-wg-firewall unload

[Install]
WantedBy=multi-user.target
EOF
cat > "$tmp/audesk-gost.service" <<'EOF'
[Unit]
Description=AuDesk GOST TCP/UDP forwarding
After=network-online.target wg-quick@wg-audesk.service
Wants=network-online.target
Requires=wg-quick@wg-audesk.service

[Service]
User=audesk-gost
Group=audesk
EnvironmentFile=/etc/audesk/gost.env
ExecStart=/usr/local/libexec/audesk-gost -C /var/lib/audesk/gost.json
Restart=on-failure
CapabilityBoundingSet=
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
EOF
cat > "$tmp/audesk-server.service" <<'EOF'
[Unit]
Description=AuDesk control plane
After=network-online.target audesk-wg-firewall.service wg-quick@wg-audesk.service audesk-gost.service
Requires=audesk-wg-firewall.service wg-quick@wg-audesk.service audesk-gost.service

[Service]
User=audesk
Group=audesk
EnvironmentFile=/etc/audesk/server.env
ExecStart=/usr/local/libexec/audesk-server
Restart=on-failure
RestartSec=3
AmbientCapabilities=CAP_NET_ADMIN
CapabilityBoundingSet=CAP_NET_ADMIN
NoNewPrivileges=yes
ProtectSystem=strict
ReadWritePaths=/var/lib/audesk
ProtectHome=yes
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
EOF

if ! cmp -s "$tmp/audesk-gost.service" /etc/systemd/system/audesk-gost.service; then
  gost_changed=1
fi
for unit in audesk-wg-firewall audesk-gost audesk-server; do
  install -m 0644 "$tmp/$unit.service" "/etc/systemd/system/$unit.service"
done
install -d -m 0755 /etc/systemd/system/wg-quick@wg-audesk.service.d
cat > "$tmp/au-firewall.conf" <<'EOF'
[Unit]
Requires=audesk-wg-firewall.service
After=audesk-wg-firewall.service
EOF
install -m 0644 "$tmp/au-firewall.conf" /etc/systemd/system/wg-quick@wg-audesk.service.d/audesk-firewall.conf
install -d -m 0755 /etc/systemd/system/nftables.service.d
cat > "$tmp/nftables-audesk-wg.conf" <<'EOF'
[Service]
ExecStartPost=/usr/local/libexec/audesk-wg-firewall load
ExecReload=/usr/local/libexec/audesk-wg-firewall load
EOF
install -m 0644 "$tmp/nftables-audesk-wg.conf" /etc/systemd/system/nftables.service.d/audesk-wg.conf
systemctl daemon-reload
systemctl enable --now audesk-wg-firewall.service wg-quick@wg-audesk.service audesk-gost.service
systemctl reload audesk-wg-firewall.service
if ((gost_changed)); then systemctl try-restart audesk-gost.service; fi
systemctl enable audesk-server.service
systemctl restart audesk-server.service
for ((attempt=1; attempt<=20; attempt++)); do
  if curl -fsS --max-time 2 http://127.0.0.1:8080/healthz >/dev/null 2>&1; then break; fi
  ((attempt < 20)) || die 'Control plane did not become healthy. Check journalctl -u audesk-server.'
  sleep 1
done

caddy_site=/etc/caddy/audesk.d/control-plane.caddy
if [[ $https == caddy ]]; then
  if ! dpkg-query -W -f='${Status}' caddy 2>/dev/null | grep -qx 'install ok installed'; then
    (umask 022; apt-get update)
    if ! apt-cache show caddy >/dev/null 2>&1; then
      ensure_packages gnupg
      (
        umask 022
        caddy_repo=https://dl.cloudsmith.io/public/caddy/stable
        curl -fsSL "$caddy_repo/gpg.key" | gpg --batch --dearmor -o "$tmp/caddy.gpg"
        curl -fsSL "$caddy_repo/debian.deb.txt" -o "$tmp/caddy.list"
        install -m 0644 "$tmp/caddy.gpg" /usr/share/keyrings/caddy-stable-archive-keyring.gpg
        install -m 0644 "$tmp/caddy.list" /etc/apt/sources.list.d/caddy-stable.list
      )
    fi
    ensure_packages caddy
  fi
  install -d -m 0755 /etc/caddy/audesk.d
  cat > "$tmp/site" <<EOF
$domain {
  reverse_proxy 127.0.0.1:8080 {
    header_up X-Real-IP {remote_host}
  }
}
EOF
  caddy_config=/etc/caddy/Caddyfile
  cp -p "$caddy_config" "$tmp/Caddyfile.old"
  if [[ -f $caddy_site ]]; then cp -p "$caddy_site" "$tmp/site.old"; fi
  if ! grep -Fxq 'import /etc/caddy/audesk.d/*.caddy' "$caddy_config"; then
    printf '\nimport /etc/caddy/audesk.d/*.caddy\n' >> "$caddy_config"
  fi
  install -m 0644 "$tmp/site" "$caddy_site"
  apply_caddy() {
    caddy validate --config "$caddy_config" --adapter caddyfile &&
      systemctl enable caddy || return 1
    if systemctl is-active --quiet caddy; then
      systemctl reload caddy
    else
      systemctl start caddy
    fi
  }
  if ! apply_caddy; then
    cp -p "$tmp/Caddyfile.old" "$caddy_config"
    if [[ -f $tmp/site.old ]]; then cp -p "$tmp/site.old" "$caddy_site"; else rm -f "$caddy_site"; fi
    die 'Caddy could not apply the AuDesk site.'
  fi
else
  if [[ -f $caddy_site ]]; then
    mv "$caddy_site" "$tmp/site.old"
    if systemctl is-active --quiet caddy && ! systemctl reload caddy; then
      mv "$tmp/site.old" "$caddy_site"
      die 'Caddy could not withdraw the old AuDesk site.'
    fi
  fi
  cat <<'EOF'
Nginx/OpenResty location for the HTTPS virtual host:
  location / {
      proxy_pass http://127.0.0.1:8080;
      proxy_set_header Host $host;
      proxy_set_header X-Real-IP $remote_addr;
  }
EOF
fi
printf '\nControl plane: %s\nEnrollment token: sudo cat /var/lib/audesk/enroll-token.txt\n' "$public_url"
if ((show_token)); then cat /var/lib/audesk/enroll-token.txt; fi
printf 'Cloud ingress: UDP %s for WireGuard and TCP 443 for HTTPS' "$wg_port"
if [[ $https == caddy ]]; then printf ' plus TCP 80 for ACME'; fi
printf '.\nOpen these Apollo ports per registered slot (actual set is listed below):\n'
printf '  TCP 47984/47989/48010 + slot*100; UDP 47998/47999/48000 + slot*100.\n'
printf '  Keep TCP/UDP 47990 closed. Use the registered HTTP base for custom-port hosts.\n'
python3 - /var/lib/audesk/gost.json <<'PY'
import json
import sys
with open(sys.argv[1], encoding="utf-8") as stream:
    services = json.load(stream).get("services", [])
for proto in ("tcp", "udp"):
    ports = sorted({int(service["addr"].rsplit(":", 1)[1])
                    for service in services if service["listener"]["type"] == proto})
    if ports:
        print("  Registered " + proto.upper() + ": " + ", ".join(map(str, ports)))
PY
