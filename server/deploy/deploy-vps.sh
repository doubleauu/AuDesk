#!/usr/bin/env bash
usage() {
  cat <<'EOF'
Usage: deploy-vps.sh [options]
       curl -fsSL https://raw.githubusercontent.com/doubleauu/AuDesk/main/server/deploy/deploy-vps.sh | sudo bash
       curl -fsSL https://cnb.cool/doubleauu/AuDesk/-/git/raw/main/server/deploy/deploy-vps.sh | sudo bash -s -- --mirror cnb
       curl -fsSL https://raw.githubusercontent.com/doubleauu/AuDesk/main/server/deploy/deploy-vps.sh | sudo bash -s -- --domain remote.example.com

  --https caddy|proxy        HTTPS mode (default: caddy)
  --domain DOMAIN_OR_IP      DNS name or public IPv4/IPv6 for Caddy (default: detected public IP)
  --public-url HTTPS_ORIGIN  HTTPS origin with optional port; put IPv6 in brackets
  --ip-https                 Require a Let's Encrypt shortlived public IP certificate
  --https-port PORT          Caddy HTTPS port (default: URL port or 443)
  --http-port PORT           Internal loopback HTTP port (default: saved port or 8080)
  --mirror auto|cnb|github   Release & GOST download source policy (default: auto)
  --version latest|vX.Y.Z    Release version to download (default: latest)
  --release-repo OWNER/REPO  GitHub repository for release downloads (default: doubleauu/AuDesk)
  --cnb-repo OWNER/REPO      CNB mirror repository (default: doubleauu/AuDesk)
  --server FILE              Local Linux audesk-server binary (overrides release download)
  --server-sha256 HASH       SHA-256 for audesk-server (default: GitHub SHA256SUMS.txt or local sidecar)
  --gost-archive FILE        Local GOST 3.x .tar.gz (requires --gost-sha256)
  --gost-sha256 HASH         SHA-256 for the local archive
  --ipv4 ADDRESS|none        Advertised public IPv4 (default: autodetect)
  --ipv6 ADDRESS|none        Advertised public IPv6 (default: autodetect)
  --bind-ipv6 ADDRESS        IPv6 present on this VPS (default: advertised IPv6)
  --wg-cidr ADDRESS/PREFIX   WireGuard gateway and prefix (default: 10.78.0.1/16)
  --wg-port PORT             WireGuard UDP port (default: 51820)
  --show-token               Print the enrollment token explicitly

GitHub is the release metadata source even in CNB mirror mode. Without GitHub access,
provide a trusted --version <tag> --server-sha256 <sha256> to download from CNB.
Use --http-port to select a free port if another service owns the internal listener.
EOF
}

die() { printf '%s\n' "$*" >&2; exit 1; }
parse_args() {
  while (($#)); do
    case "$1" in
      --show-token) show_token=1; shift ;;
      --ip-https) ip_https=1; shift ;;
      --https|--domain|--public-url|--https-port|--http-port|--mirror|--version|--release-repo|--cnb-repo|--server|--server-sha256|--gost-archive|--gost-sha256|--ipv4|--ipv6|--bind-ipv6|--wg-cidr|--wg-port)
        [[ $# -ge 2 && $2 != --* ]] || die "Missing value for $1"
        case "$1" in
          --https) https=$2 ;;
          --domain) domain=$2 ;;
          --public-url) public_url=$2 ;;
          --https-port) https_port=$2 ;;
          --http-port) http_port=$2; http_port_explicit=1 ;;
          --mirror) mirror=$2 ;;
          --version) release_version=$2; version_explicit=1 ;;
          --release-repo) release_repo=$2 ;;
          --cnb-repo) cnb_repo=$2 ;;
          --server) server=$2; server_explicit=1 ;;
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
}

caddy_version_supported() {
  local version=${1%%[[:space:]]*} major minor patch suffix
  [[ $version =~ ^v?(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})([-+][0-9A-Za-z.+-]+)?$ ]] || return 1
  major=${BASH_REMATCH[1]} minor=${BASH_REMATCH[2]} patch=${BASH_REMATCH[3]} suffix=${BASH_REMATCH[4]}
  ((major > 2 || (major == 2 && (minor > 10 || (minor == 10 && patch > 0))))) ||
    [[ $major == 2 && $minor == 10 && $patch == 0 && $suffix != -* ]]
}

caddy_is_supported() {
  local installed_version
  installed_version=$(caddy version 2>/dev/null) && caddy_version_supported "$installed_version"
}

ensure_caddy() {
  if caddy_is_supported; then return; fi
  local installed
  installed=$(caddy_package_version) || die 'Could not determine the Caddy package state before installation.'
  [[ $installed == "$previous_caddy_version" ]] || die 'The Caddy package changed during preparation. Run deployment again.'
  if [[ -n $installed ]] && ! valid_caddy_backup "$tmp/rollback/caddy-prev.deb" "$installed"; then
    die 'Caddy upgrade requires a valid local backup of the installed package. Cache the old package or upgrade Caddy manually.'
  fi
  ensure_packages gnupg
  caddy_package_touched=1
  (
    umask 022
    caddy_repo=https://dl.cloudsmith.io/public/caddy/stable
    curl --proto '=https' -fsSL "$caddy_repo/gpg.key" | gpg --batch --dearmor -o "$tmp/caddy.gpg"
    curl --proto '=https' -fsSL "$caddy_repo/debian.deb.txt" -o "$tmp/caddy.list"
    mkdir -p /usr/share/keyrings /etc/apt/sources.list.d
    install -m 0644 "$tmp/caddy.gpg" /usr/share/keyrings/caddy-stable-archive-keyring.gpg
    install -m 0644 "$tmp/caddy.list" /etc/apt/sources.list.d/caddy-stable.list
    apt-get update
    apt-get install -y --no-install-recommends caddy
  )
  caddy_is_supported || die 'Caddy v2.10.0 or newer is required.'
}

caddy_package_version() {
  local details status version rc
  if details=$(dpkg-query -W -f='${Status}\t${Version}\n' caddy 2>/dev/null); then
    IFS=$'\t' read -r status version <<< "$details"
    case "$status" in
      *' ok installed')
        [[ $version =~ ^[0-9][0-9A-Za-z.:+~\-]*$ ]] || return 1
        printf '%s\n' "$version"
        ;;
      *' ok config-files'|*' ok not-installed') ;;
      *) return 1 ;;
    esac
  else
    rc=$?
    [[ $rc == 1 ]] || return "$rc"
  fi
}

valid_caddy_backup() {
  local archive=$1 version=$2 architecture
  [[ -f $archive && ! -L $archive ]] &&
    [[ $(dpkg-deb -f "$archive" Package 2>/dev/null) == caddy ]] &&
    [[ $(dpkg-deb -f "$archive" Version 2>/dev/null) == "$version" ]] &&
    architecture=$(dpkg-deb -f "$archive" Architecture 2>/dev/null) &&
    [[ -n $architecture && ( $architecture == all || $architecture == "$(dpkg --print-architecture)" ) ]] &&
    dpkg-deb --contents "$archive" >/dev/null 2>&1
}

backup_caddy_package() {
  local archive
  local -a candidates=(/var/cache/apt/archives/caddy_*.deb)
  for archive in "${candidates[@]}"; do
    if valid_caddy_backup "$archive" "$previous_caddy_version"; then
      install -m 0600 -- "$archive" "$tmp/rollback/caddy-prev.deb" || return 1
      valid_caddy_backup "$tmp/rollback/caddy-prev.deb" "$previous_caddy_version"
      return
    fi
  done

  local download_dir="$tmp/caddy-download"
  mkdir -m 0700 -- "$download_dir" || return 1
  (cd -- "$download_dir" && apt-get download "caddy=$previous_caddy_version") >&2 || return 1
  for archive in "$download_dir"/caddy_*.deb; do
    if valid_caddy_backup "$archive" "$previous_caddy_version"; then
      install -m 0600 -- "$archive" "$tmp/rollback/caddy-prev.deb" || return 1
      valid_caddy_backup "$tmp/rollback/caddy-prev.deb" "$previous_caddy_version"
      return
    fi
  done
  return 1
}

restore_caddy_package() {
  local current
  # Try to recover even if a failed install left dpkg in a partial state.
  if current=$(caddy_package_version) && [[ $current == "$previous_caddy_version" ]]; then return 0; fi
  if [[ -n $previous_caddy_version ]]; then
    valid_caddy_backup "$tmp/rollback/caddy-prev.deb" "$previous_caddy_version" || return 1
    apt-get install -y --no-download --allow-downgrades "$tmp/rollback/caddy-prev.deb" || return 1
  else
    apt-get remove --purge -y caddy || return 1
  fi
  current=$(caddy_package_version) && [[ $current == "$previous_caddy_version" ]]
}

render_caddy_site() {
  local origin=$1 address_kind=$2 port=$3 http_port=$4
  printf '%s {\n' "$origin"
  if [[ $address_kind == ip || $port != 443 ]]; then
    printf '\ttls {\n\t\tissuer acme {\n\t\t\tdir https://acme-v02.api.letsencrypt.org/directory\n'
    if [[ $address_kind == ip ]]; then printf '\t\t\tprofile shortlived\n'; fi
    if [[ $port != 443 ]]; then printf '\t\t\tdisable_tlsalpn_challenge\n'; fi
    printf '\t\t}\n\t}\n'
  fi
  cat <<EOF
	reverse_proxy 127.0.0.1:${http_port} {
		header_up X-Real-IP {remote_host}
	}
}
EOF
}

saved_http_port() {
  local config=$1 line address=''
  [[ -e $config ]] || return 0
  while IFS= read -r line || [[ -n $line ]]; do
    if [[ $line =~ ^[[:space:]]*AUDESK_HTTP_ADDR[[:space:]]*=[[:space:]]*([^[:space:]]*)[[:space:]]*$ ]]; then
      address=${BASH_REMATCH[1]}
    elif [[ $line =~ ^[[:space:]]*AUDESK_HTTP_ADDR[[:space:]]*= ]]; then
      address=''
    fi
  done < "$config" || return 1
  case "$address" in
    \"*\") address=${address:1:-1} ;;
    \'*\') address=${address:1:-1} ;;
  esac
  if [[ $address =~ ^127\.0\.0\.1:([0-9]{1,5})$ ]]; then
    local candidate=$((10#${BASH_REMATCH[1]}))
    if ((candidate >= 1 && candidate <= 65535)); then printf '%s\n' "$candidate"; fi
  fi
}

proc_http_listener_inodes() {
  local table=$1 hex=$2 addresses=$3
  awk -v port="$hex" -v addresses="$addresses" '
    $4 == "0A" {
      split(toupper($2), addr, ":")
      if (addr[2] == port && addr[1] ~ addresses)
        print $10
    }' "$table"
}

proc_http_listener_pids() {
  local port=$1 proc_root=$2 mode=$3 hex inodes inode fd target pid
  local -A sockets=() resolved=()
  # proc prints addresses in native-endian 32-bit words.
  printf -v hex '%04X' "$port"
  inodes=$(proc_http_listener_inodes "$proc_root/net/tcp" "$hex" '^(00000000|0100007F|7F000001)$') || return 1
  if [[ -z $inodes && $mode == no-bind && -e $proc_root/net/tcp6 ]]; then
    # Without a bind probe or ss, proc cannot distinguish IPv6-only wildcard
    # sockets from dual-stack ones. Reject ambiguous wildcard/mapped listeners.
    local ambiguous='^(00000000000000000000000000000000|0000000000000000FFFF0000(0100007F|00000000)|00000000000000000000FFFF(7F000001|00000000))$'
    inodes=$(proc_http_listener_inodes "$proc_root/net/tcp6" "$hex" "$ambiguous") || return 1
    [[ -z $inodes ]] || return 1
  fi
  [[ -n $inodes ]] || return 0
  while IFS= read -r inode; do
    [[ $inode =~ ^[1-9][0-9]*$ ]] || return 1
    sockets[$inode]=1
  done <<< "$inodes"
  for fd in "$proc_root"/[0-9]*/fd/*; do
    target=$(readlink -- "$fd" 2>/dev/null) || continue
    if [[ $target =~ ^socket:\[([0-9]+)\]$ ]]; then
      inode=${BASH_REMATCH[1]}
      if [[ ${sockets[$inode]:-} ]]; then
        pid=${fd%/fd/*}
        printf '%s\n' "${pid##*/}"
        resolved[$inode]=1
      fi
    fi
  done
  [[ ${#resolved[@]} == "${#sockets[@]}" ]]
}

http_listener_pids() {
  local port=$1 mode=$2 listeners state local_addr processes found owner_pattern=',pid=([1-9][0-9]*),fd=[0-9]+\)'
  if ! command -v ss >/dev/null || ! listeners=$(ss -H -tlnp 2>/dev/null); then
    proc_http_listener_pids "$port" /proc "$mode"
    return
  fi
  while read -r state _ _ local_addr _ processes; do
    [[ $state == LISTEN && ${local_addr##*:} == "$port" ]] || continue
    local_addr=${local_addr%:*}
    local_addr=${local_addr#\[}
    local_addr=${local_addr%\]}
    local_addr=${local_addr%%%*}
    case "$local_addr" in
      127.0.0.1|0.0.0.0) ;;
      # ss renders an IPv6-only wildcard as [::] and a dual-stack wildcard as *.
      \*|::ffff:127.0.0.1|::ffff:7f00:1|::ffff:0:0|::ffff:0.0.0.0)
        [[ $mode != no-bind ]] || return 1
        continue
        ;;
      *) continue ;;
    esac
    found=0
    while [[ $processes =~ $owner_pattern ]]; do
      printf '%s\n' "${BASH_REMATCH[1]}"
      processes=${processes#*"${BASH_REMATCH[0]}"}
      found=1
    done
    ((found)) || return 1
  done <<< "$listeners"
}

probe_http_bind() {
  python3 - "$1" <<'PY'
import errno
import socket
import sys

try:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe:
        probe.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        probe.bind(("127.0.0.1", int(sys.argv[1])))
except OSError as exc:
    if exc.errno == errno.EADDRINUSE:
        sys.exit(1)
    print(f"IPv4 bind probe failed: {exc.strerror}", file=sys.stderr)
    sys.exit(2)
PY
}

preflight_http_listener() {
  local port=$1 owners pid main_pid mode=no-bind bind_status=0
  local conflict="Internal HTTP port $port is occupied by another or unidentified process. Free the port or pass --http-port <PORT>."
  if command -v python3 >/dev/null; then
    probe_http_bind "$port" || bind_status=$?
    case "$bind_status" in
      0) return 0 ;;
      1) mode=ipv4 ;;
      *) die "Could not verify the IPv4 loopback bind on internal HTTP port $port." ;;
    esac
  fi
  owners=$(http_listener_pids "$port" "$mode") || die "$conflict"
  if [[ -z $owners ]]; then
    # EADDRINUSE without an IPv4 listener cannot be an AuDesk upgrade.
    [[ $mode == no-bind ]] || die "$conflict"
    return 0
  fi
  systemctl is-active --quiet audesk-server.service || die "$conflict"
  main_pid=$(systemctl show -p MainPID --value audesk-server.service) || die "$conflict"
  [[ $main_pid =~ ^[1-9][0-9]*$ ]] || die "$conflict"
  while IFS= read -r pid; do
    [[ $pid == "$main_pid" ]] || die "$conflict"
  done <<< "$owners"
}

verify_sha() {
  local file=$1 expected=$2 actual
  [[ $expected =~ ^[a-fA-F0-9]{64}$ ]] || die 'A valid SHA-256 is required.'
  actual=$(sha256sum < "$file")
  [[ ${actual%% *} == "${expected,,}" ]] || die 'SHA-256 mismatch.'
}

check_sha_quiet() {
  local file=$1 expected=$2 actual
  [[ -f $file && $expected =~ ^[a-fA-F0-9]{64}$ ]] || return 1
  actual=$(sha256sum < "$file")
  [[ ${actual%% *} == "${expected,,}" ]]
}

mirror_source_order() {
  case "$1" in
    auto) printf 'github cnb\n' ;;
    cnb) printf 'cnb github\n' ;;
    github) printf 'github\n' ;;
    *) die 'Invalid --mirror (expected auto, cnb, or github).' ;;
  esac
}

release_download_base() {
  local source repo version
  if (($# == 2)); then
    source=github repo=$1 version=$2
  else
    source=$1 repo=$2 version=$3
  fi
  [[ $repo =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]] || die 'Invalid repository slug (expected OWNER/REPO).'
  if [[ $version != latest && ! $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z.-]+)?$ ]]; then
    die 'Invalid --version (expected latest or vX.Y.Z).'
  fi
  case "$source" in
    github)
      if [[ $version == latest ]]; then
        printf 'https://github.com/%s/releases/latest/download\n' "$repo"
      else
        printf 'https://github.com/%s/releases/download/%s\n' "$repo" "$version"
      fi
      ;;
    cnb)
      if [[ $version == latest ]]; then
        printf 'https://cnb.cool/%s/-/releases/latest/download\n' "$repo"
      else
        printf 'https://cnb.cool/%s/-/releases/download/%s\n' "$repo" "$version"
      fi
      ;;
    *) die "Unsupported release source: $source" ;;
  esac
}

extract_manifest_sha256() {
  local manifest=$1 filename=$2 line hash name
  while IFS= read -r line || [[ -n $line ]]; do
    line=${line%$'\r'}
    if [[ $line =~ ^([0-9a-fA-F]{64})[[:space:]]+\*?([^/[:space:]]+)$ ]]; then
      hash=${BASH_REMATCH[1]}
      name=${BASH_REMATCH[2]}
      if [[ $name == "$filename" ]]; then
        printf '%s\n' "${hash,,}"
        return 0
      fi
    fi
  done < "$manifest"
  return 1
}

resolve_local_sha256() {
  local file=$1 hash manifest
  if [[ -r $file.sha256 ]]; then
    read -r hash _ < "$file.sha256"
    printf '%s\n' "${hash%$'\r'}"
    return 0
  fi
  manifest="$(dirname -- "$file")/SHA256SUMS.txt"
  if [[ -r $manifest ]]; then
    extract_manifest_sha256 "$manifest" "$(basename -- "$file")"
    return $?
  fi
  return 1
}

download_release_server() {
  local gh_repo=$1 version=$2 out_dir=$3 explicit_sha=${4:-} mirror_mode=${5:-auto}
  local cnb_slug=${6:-$gh_repo}
  local source repo base manifest_file binary_file order latest redirect http_code effective
  local expected_sha=$explicit_sha
  case "$(uname -m)" in
    x86_64) ;;
    *) die 'Automatic audesk-server downloads are provided for AMD64. For other architectures use --server.' ;;
  esac
  order=$(mirror_source_order "$mirror_mode")
  binary_file="$out_dir/audesk-server-linux-amd64"
  manifest_file="$out_dir/SHA256SUMS.txt"

  local pin_help='Provide a trusted --version <tag> --server-sha256 <sha256> to download without GitHub metadata.'
  if [[ -n $expected_sha && ! $expected_sha =~ ^[a-fA-F0-9]{64}$ ]]; then
    die 'Invalid --server-sha256 (expected 64 hexadecimal characters).'
  fi
  if [[ $version == latest ]]; then
    local tag_pattern='^v[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z.-]+)?$'
    base=$(release_download_base github "$gh_repo" latest) || return 1
    latest=${base%/download}
    redirect=$(curl --proto '=https' --proto-redir '=https' -sSLI \
      --connect-timeout 10 --retry 2 --max-time 60 -o /dev/null \
      -w '%{http_code} %{url_effective}' "$latest") ||
      die "Could not resolve the latest GitHub release. $pin_help"
    read -r http_code effective <<< "$redirect"
    version=${effective#"${latest%/latest}/tag/"}
    [[ $http_code == 200 && $version =~ $tag_pattern ]] ||
      die "The GitHub latest release did not resolve to a versioned release tag. $pin_help"
  fi
  if [[ -z $expected_sha ]]; then
    base=$(release_download_base github "$gh_repo" "$version") || return 1
    curl --proto '=https' --proto-redir '=https' -fSL --connect-timeout 10 --retry 2 --max-time 60 \
      -o "$manifest_file" "$base/SHA256SUMS.txt" ||
      die "Could not download GitHub SHA256SUMS.txt for $version. $pin_help"
    expected_sha=$(extract_manifest_sha256 "$manifest_file" 'audesk-server-linux-amd64') ||
      die "GitHub SHA256SUMS.txt for $version has no valid server digest. $pin_help"
  fi

  for source in $order; do
    repo=$gh_repo
    if [[ $source == cnb ]]; then repo=$cnb_slug; fi
    base=$(release_download_base "$source" "$repo" "$version") || return 1
    rm -f -- "$binary_file"
    if ! curl --proto '=https' -fSL --connect-timeout 10 --retry 2 --max-time 180 -o "$binary_file" "$base/audesk-server-linux-amd64"; then
      printf 'Warning: failed to download audesk-server-linux-amd64 from %s, trying fallback if available.\n' "$source" >&2
      rm -f -- "$binary_file"
      continue
    fi
    if check_sha_quiet "$binary_file" "$expected_sha"; then
      printf '%s\n' "$binary_file"
      return 0
    fi
    printf 'Warning: SHA-256 mismatch for audesk-server-linux-amd64 from %s.\n' "$source" >&2
    rm -f -- "$binary_file"
  done
  die 'Failed to download and verify audesk-server-linux-amd64 from all configured sources.'
}

download_gost_archive() {
  local gost_ver=$1 arch=$2 expected_sha=$3 out_dir=$4 mirror_mode=${5:-auto} cnb_slug=${6:-doubleauu/AuDesk}
  local asset archive source url order
  asset="gost_${gost_ver}_linux_${arch}.tar.gz"
  archive="$out_dir/$asset"
  order=$(mirror_source_order "$mirror_mode")

  for source in $order; do
    case "$source" in
      github) url="https://github.com/go-gost/gost/releases/download/v${gost_ver}/${asset}" ;;
      cnb)
        [[ $cnb_slug =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]] || die 'Invalid --cnb-repo (expected OWNER/REPO).'
        url="https://cnb.cool/${cnb_slug}/-/releases/download/deps-v1/${asset}"
        ;;
    esac
    rm -f -- "$archive"
    if ! curl --proto '=https' -fSL --connect-timeout 10 --retry 2 --max-time 180 -o "$archive" "$url"; then
      printf 'Warning: failed to download %s from %s, trying fallback if available.\n' "$asset" "$source" >&2
      rm -f -- "$archive"
      continue
    fi
    if check_sha_quiet "$archive" "$expected_sha"; then
      printf '%s\n' "$archive"
      return 0
    fi
    printf 'Warning: SHA-256 mismatch for %s from %s.\n' "$asset" "$source" >&2
    rm -f -- "$archive"
  done
  die "Failed to download and verify ${asset} against the pinned official SHA-256."
}

detect_public_ip() {
  local family=$1 url ip
  local -a endpoints=()
  if [[ $family == 4 ]]; then
    endpoints=(https://api64.ipify.org https://4.ipw.cn)
  else
    endpoints=(https://api64.ipify.org https://6.ipw.cn)
  fi
  for url in "${endpoints[@]}"; do
    ip=$(curl "-${family}fsS" --connect-timeout 4 --max-time 6 "$url" 2>/dev/null | tr -d '[:space:]' || true)
    if [[ -n $ip ]]; then
      printf '%s\n' "$ip"
      return 0
    fi
  done
  return 0
}

validate_network() {
  if [[ -n ${script_dir:-} && -r "$script_dir/network.py" ]]; then
    python3 "$script_dir/network.py" "$@"
    return
  fi
  python3 - "$@" <<'AUDESK_NETWORK_PY'
import ipaddress
import json
from pathlib import Path
import re
import sys
from urllib.parse import urlsplit


DNS_NAME = re.compile(r"(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+"
                      r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?", re.I | re.ASCII)
IPV6_GLOBAL_UNICAST = ipaddress.ip_network("2000::/3")
# Older Python releases classify some special-purpose ranges as global.
NON_PUBLIC_V6 = tuple(map(ipaddress.ip_network, (
    "2001::/23", "2002::/16", "3fff::/20",
)))
PUBLIC_V6_EXCEPTIONS = tuple(map(ipaddress.ip_network, (
    "2001:1::1/128", "2001:1::2/128", "2001:1::3/128", "2001:3::/32",
    "2001:4:112::/48", "2001:20::/28", "2001:30::/28",
)))
NON_PUBLIC_V4 = ipaddress.ip_network("192.0.0.0/24")
DEPRECATED_6TO4_RELAY = ipaddress.ip_network("192.88.99.0/24")
GOST_CONFIG = Path("/var/lib/audesk/gost.json")
APOLLO_BASE_PORTS = (47984, 47989, 48010, 47998, 47999, 48000)


def is_public_ip(ip):
    if ip.version == 6:
        if any(ip in network for network in PUBLIC_V6_EXCEPTIONS):
            return True
        if ip not in IPV6_GLOBAL_UNICAST or any(ip in network for network in NON_PUBLIC_V6):
            return False
    elif ip in NON_PUBLIC_V4:
        return ip.packed[-1] in (9, 10)
    elif ip in DEPRECATED_6TO4_RELAY:
        return False
    return ip.is_global and not (ip.is_multicast or ip.is_reserved)


def parse_port(raw, label):
    if not re.fullmatch(r"[0-9]{1,5}", raw) or not 1 <= int(raw) <= 65535:
        raise ValueError(f"Invalid {label} port (expected 1–65535)")
    return int(raw)


def caddy_host(raw):
    bracketed = raw.startswith("[") and raw.endswith("]")
    host = raw[1:-1] if bracketed else raw
    try:
        ip = ipaddress.ip_address(host)
    except ValueError:
        # Numeric dotted input must not be reinterpreted as a DNS name.
        if bracketed or len(host) > 253 or not DNS_NAME.fullmatch(host) or host.rsplit(".", 1)[-1].isdigit():
            raise ValueError("Use a valid DNS name or public IP address for Caddy") from None
        return host, "dns"
    if (ip.version == 4 and (bracketed or host != str(ip))) or "%" in host or not is_public_ip(ip):
        raise ValueError("Caddy IP HTTPS requires a public unicast IPv4 or IPv6 address")
    return (f"[{ip}]" if ip.version == 6 else str(ip)), "ip"


def https_authority(mode, domain, url, port_flag):
    if mode == "proxy" and not url:
        url = "https://" + domain
    port = parse_port(port_flag, "HTTPS") if port_flag else None
    host = None
    if url:
        if not re.fullmatch(r"https://[^\s/\\?#@]+", url):
            raise ValueError("Use an HTTPS origin without a path or credentials")
        origin = urlsplit(url)
        # urlsplit accepts some malformed bracketed authorities. Parse the entire authority.
        authority = re.fullmatch(r"(\[[^\[\]]+\]|[^:\[\]]+)(?::[0-9]+)?", origin.netloc)
        if not authority:
            raise ValueError("Invalid HTTPS authority; use brackets around IPv6 in --public-url")
        host = authority[1]
        url_port = origin.port
        if url_port == 0:
            raise ValueError("Invalid HTTPS port (expected 1–65535)")
        if port is not None and url_port is not None and port != url_port:
            raise ValueError("--https-port must match the port in --public-url")
        port = port or url_port
    return url, host, port or 443


def reserved_port(port, wg_port):
    return port in (80, 18080, wg_port, 47990) or any(
        base <= port <= 65000 and (port - base) % 100 == 0 for base in APOLLO_BASE_PORTS
    )


def gost_listener_ports(gost_path):
    if not gost_path.is_file():
        return set()
    with gost_path.open(encoding="utf-8") as stream:
        services = json.load(stream).get("services", [])
    ports = set()
    for service in services:
        _, sep, raw_port = service["addr"].rpartition(":")
        if sep and re.fullmatch(r"[0-9]{1,5}", raw_port):
            ports.add(int(raw_port))
    return ports


def validate_control_ports(mode, http_port, https_port, wg_port, gost_path):
    http_port = parse_port(str(http_port), "internal HTTP")
    if reserved_port(http_port, wg_port) or http_port == https_port:
        raise ValueError("Internal HTTP port conflicts with an HTTPS, AuDesk, WireGuard, or Apollo slot port")
    gost_ports = gost_listener_ports(gost_path)
    if http_port in gost_ports:
        raise ValueError("Internal HTTP port conflicts with an existing GOST listener")
    if mode == "caddy":
        if reserved_port(https_port, wg_port):
            raise ValueError("HTTPS port conflicts with an AuDesk, WireGuard, or Apollo slot port")
        if https_port in gost_ports:
            raise ValueError("HTTPS port conflicts with an existing GOST listener")


def public_origin(mode, domain, url, port_flag, require_ip, relays, wg_port, gost_path, http_port=8080):
    url, origin_host, port = https_authority(mode, domain, url, port_flag)

    if mode == "proxy":
        if require_ip or port_flag:
            raise ValueError("--ip-https and --https-port require --https caddy; use --public-url for a proxy")
        validate_control_ports(mode, http_port, port, wg_port, gost_path)
        return url, "proxy", port

    if origin_host is not None:
        host, kind = caddy_host(origin_host)
        if domain and caddy_host(domain)[0].lower() != host.lower():
            raise ValueError("Public URL must match the Caddy host")
    elif domain:
        host, kind = caddy_host(domain)
    else:
        ip = next((ip for ip in relays if is_public_ip(ip)), None)
        if ip is None:
            raise ValueError("No public IP detected; specify --domain or --public-url")
        host, kind = caddy_host(str(ip))
    if require_ip and kind != "ip":
        raise ValueError("--ip-https requires a public IP address")

    validate_control_ports(mode, http_port, port, wg_port, gost_path)
    return f"https://{host}" + (f":{port}" if port != 443 else ""), kind, port


def check_ports(mode, domain, url, port_flag, wg_port, http_port):
    _, _, port = https_authority(mode, domain, url, port_flag)
    validate_control_ports(mode, http_port, port, int(wg_port), GOST_CONFIG)


def main(wg_cidr, ipv4, ipv6, bind_ipv6, mode, domain, url, port_flag, require_ip, wg_port, http_port):
    gateway = ipaddress.IPv4Interface(wg_cidr)
    if gateway.network.prefixlen > 29 or not gateway.ip.is_private or gateway.ip != gateway.network.network_address + 1:
        raise ValueError("WireGuard gateway must be the first usable address of a private IPv4 subnet (/29 or larger)")
    if not (ipv4 or ipv6):
        raise ValueError("Configure at least one public relay IP address")
    relays = []
    for raw, family, advertise in ((ipv4, 4, True), (ipv6, 6, True), (bind_ipv6, 6, False)):
        if raw:
            ip = ipaddress.ip_address(raw)
            if ip.version != family or ip.is_unspecified or ip.is_multicast or "%" in raw:
                raise ValueError("Invalid relay IP address")
            if advertise:
                relays.append(ip)
    url, kind, port = public_origin(mode, domain, url, port_flag, require_ip == "1", relays,
                                    int(wg_port), GOST_CONFIG, http_port)
    print(gateway.ip, gateway.network, url, kind, port)


if __name__ == "__main__":
    try:
        if sys.argv[1:2] == ["--check-ports"]:
            check_ports(*sys.argv[2:])
        else:
            main(*sys.argv[1:])
    except (OSError, ValueError) as exc:
        print(exc, file=sys.stderr)
        sys.exit(1)
AUDESK_NETWORK_PY
}

snapshot_upgrade() {
  local target unit tables installed
  if [[ $https == caddy ]]; then
    installed=$(caddy_package_version) || die 'Could not determine the existing Caddy package state.'
    [[ $installed == "$previous_caddy_version" ]] || die 'The Caddy package changed during preparation. Run deployment again.'
  fi
  : > "$tmp/rollback/created"
  : > "$tmp/rollback/directories"
  for target in "${managed_dirs[@]}"; do
    if [[ -d $target ]]; then
      dir_state[$target]=$(stat -Lc '%u:%g %a' -- "$target")
    elif [[ -e $target || -L $target ]]; then
      die 'A managed deployment directory is not a directory.'
    else
      dir_state[$target]=''
    fi
    printf '%s\t%s\n' "$target" "${dir_state[$target]}" >> "$tmp/rollback/directories"
  done
  for target in "${managed_files[@]}"; do
    if [[ -f $target || -L $target ]]; then
      cp -a --parents -- "$target" "$tmp/rollback"
    elif [[ -e $target ]]; then
      die 'A managed deployment path is not a file.'
    else
      printf '%s\n' "$target" >> "$tmp/rollback/created"
    fi
  done
  for unit in "${managed_services[@]}"; do
    if systemctl is-active --quiet "$unit"; then active_services[$unit]=1; fi
    enabled_services[$unit]=$(systemctl is-enabled "$unit" 2>/dev/null) || true
  done
  tables=$(nft list tables)
  if grep -Fxq 'table inet audesk_wg' <<< "$tables"; then
    nft list table inet audesk_wg > "$tmp/rollback/firewall.nft"
  fi
  if [[ $https == caddy ]]; then
    printf '%s\n' "$previous_caddy_version" > "$tmp/rollback/caddy-version"
  fi
}

install_upgrade_file() {
  local source=$1 target=$2 mode=$3
  staged_file=$(mktemp -- "$(dirname -- "$target")/.audesk-install.XXXXXX")
  if [[ -n $mode ]]; then
    install -m "$mode" -- "$source" "$staged_file"
  else
    cp --preserve=mode,ownership -- "$source" "$staged_file"
  fi
  mv -fT -- "$staged_file" "$target"
  staged_file=''
}

rollback_upgrade() {
  local unit backup target stage tables state owner mode i enabled failed=0
  if [[ -n $staged_file ]]; then rm -f -- "$staged_file" || failed=1; fi
  if ((services_touched)); then
    for unit in audesk-ops.path audesk-server.service audesk-gost.service wg-quick@wg-audesk.service audesk-wg-firewall.service; do
      if [[ ! ${active_services[$unit]:-} ]]; then
        systemctl stop "$unit" || failed=1
      fi
    done
  fi
  if ((caddy_touched)); then
    if ((caddy_package_touched)) && ! restore_caddy_package; then
      printf 'Could not restore the previous Caddy package state.\n' >&2
      failed=1
    fi
    if [[ ! ${active_services[caddy.service]:-} ]] && systemctl is-active --quiet caddy.service; then
      systemctl stop caddy.service || failed=1
    fi
  fi
  for target in "${managed_files[@]}"; do
    backup="$tmp/rollback$target"
    if [[ -e $backup || -L $backup ]]; then
      if [[ ! -d $(dirname -- "$target") ]]; then
        mkdir -p -- "$(dirname -- "$target")" || { failed=1; continue; }
      fi
      if stage=$(mktemp -- "$(dirname -- "$target")/.audesk-rollback.XXXXXX"); then
        cp -a --remove-destination -- "$backup" "$stage" &&
          mv -fT -- "$stage" "$target" || failed=1
        rm -f -- "$stage" || failed=1
      else
        failed=1
      fi
    fi
  done
  while IFS= read -r target; do
    rm -f -- "$target" || failed=1
  done < "$tmp/rollback/created"
  for ((i=${#managed_dirs[@]}-1; i>=0; i--)); do
    target=${managed_dirs[i]}
    state=${dir_state[$target]}
    if [[ -n $state ]]; then
      read -r owner mode <<< "$state"
      [[ -d $target ]] || mkdir -p -- "$target" || failed=1
      chown -- "$owner" "$target" && chmod -- "$mode" "$target" || failed=1
    elif [[ -d $target && ! -L $target ]]; then
      rmdir -- "$target" || failed=1
    fi
  done
  systemctl daemon-reload || failed=1
  for unit in "${managed_services[@]}"; do
    if ((!enable_touched)) && { [[ $unit != caddy.service ]] || ((!caddy_touched)); }; then continue; fi
    enabled=$(systemctl is-enabled "$unit" 2>/dev/null) || true
    case "${enabled_services[$unit]}:$enabled" in
      enabled:enabled|enabled-runtime:enabled-runtime) ;;
      enabled:*) systemctl enable "$unit" || failed=1 ;;
      enabled-runtime:*)
        if [[ $enabled == enabled ]]; then systemctl disable "$unit" || failed=1; fi
        systemctl enable --runtime "$unit" || failed=1
        ;;
      *:enabled) systemctl disable "$unit" || failed=1 ;;
      *:enabled-runtime) systemctl disable --runtime "$unit" || failed=1 ;;
    esac
  done
  if ((services_touched)); then
    if [[ ${active_services[audesk-wg-firewall.service]:-} ]]; then
      systemctl reload-or-restart audesk-wg-firewall.service || failed=1
    fi
    if [[ ${active_services[wg-quick@wg-audesk.service]:-} ]]; then
      systemctl start wg-quick@wg-audesk.service || failed=1
    fi
    if tables=$(nft list tables); then
      {
        if grep -Fxq 'table inet audesk_wg' <<< "$tables"; then
          printf 'delete table inet audesk_wg\n'
        fi
        if [[ -f $tmp/rollback/firewall.nft ]]; then cat "$tmp/rollback/firewall.nft"; fi
      } > "$tmp/rollback/restore.nft"
      if [[ -s $tmp/rollback/restore.nft ]]; then nft -f "$tmp/rollback/restore.nft" || failed=1; fi
    else
      failed=1
    fi
    for unit in audesk-gost.service audesk-server.service; do
      if [[ ${active_services[$unit]:-} ]]; then systemctl restart "$unit" || failed=1; fi
    done
    if [[ ${active_services[audesk-ops.path]:-} ]]; then
      systemctl start audesk-ops.path || failed=1
    fi
  fi
  if ((caddy_touched)) && [[ ${active_services[caddy.service]:-} ]]; then
    if systemctl is-active --quiet caddy.service; then
      systemctl reload caddy.service || failed=1
    else
      systemctl start caddy.service || failed=1
    fi
  fi
  return "$failed"
}

finish_upgrade() {
  local status=$?
  if ((status)); then
    printf 'AuDesk deployment failed while %s. Restoring the previous installation.\n' "$phase" >&2
    if rollback_upgrade; then
      printf 'AuDesk rollback completed.\n' >&2
    else
      printf 'AuDesk rollback was incomplete. Protected backups are in %s/rollback.\n' "$tmp" >&2
      return
    fi
  fi
  rm -rf -- "$tmp"
}

if [[ -n ${BASH_SOURCE[0]:-} && ${BASH_SOURCE[0]} != "$0" ]]; then return 0; fi
set -euo pipefail
umask 077
[[ ${1:-} != -h && ${1:-} != --help ]] || { usage; exit 0; }
https='' domain='' public_url='' https_port='' http_port=8080 http_port_explicit=0 ip_https=0 ipv4=auto ipv6=auto bind_ipv6=''
wg_cidr=10.78.0.1/16 wg_port=51820 gost_archive='' gost_sha='' server='' server_sha='' show_token=0
server_explicit=0 version_explicit=0 mirror=auto release_version=latest release_repo=doubleauu/AuDesk cnb_repo=doubleauu/AuDesk
script_dir=''
if [[ -n ${BASH_SOURCE[0]:-} && -f ${BASH_SOURCE[0]} ]]; then
  script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
fi
parse_args "$@"

if [[ -t 0 ]]; then
  if [[ -z $https ]]; then
    read -r -p 'HTTPS mode (caddy/proxy) [caddy]: ' https
    https=${https:-caddy}
  fi
  if [[ $https == caddy && -z $domain && -z $public_url ]] && ((!ip_https)); then
    read -r -p "DNS name or public IP (bracketed IPv6 also accepted). Leave blank for a detected IP and a Let's Encrypt shortlived certificate: " domain
  fi
  if [[ $https == proxy && -z $public_url && -z $domain ]]; then
    read -r -p 'Public HTTPS origin: ' public_url
  fi
elif [[ -z $https ]]; then
  https=caddy
fi
[[ $https == proxy || $https == caddy ]] || { usage >&2; die 'Select an HTTPS mode.'; }
mirror_source_order "$mirror" >/dev/null
[[ $wg_port =~ ^[1-9][0-9]{0,4}$ ]] && ((wg_port <= 65535)) || die 'Invalid WireGuard UDP port.'
[[ $(id -u) == 0 ]] || die 'Run as root.'
[[ $(uname -s) == Linux && -d /run/systemd/system ]] || die 'A running Linux systemd instance is required.'
. /etc/os-release
case "$ID:$VERSION_ID" in
  debian:11|debian:12|debian:13|ubuntu:20.04|ubuntu:22.04|ubuntu:24.04) ;;
  *) die 'Supported systems are Debian 11/12/13 and Ubuntu 20.04/22.04/24.04.' ;;
esac
need_server_download=0
if ((server_explicit)); then
  [[ -f $server ]] || die 'AuDesk server binary missing. Specify --server.'
  if [[ -z $server_sha ]]; then
    server_sha=$(resolve_local_sha256 "$server") || true
  fi
  verify_sha "$server" "$server_sha"
elif ((!version_explicit)) && [[ -n $script_dir && -f "$script_dir/../../dist/audesk-server-linux-amd64" ]]; then
  server="$script_dir/../../dist/audesk-server-linux-amd64"
  if [[ -z $server_sha ]]; then
    server_sha=$(resolve_local_sha256 "$server") || true
  fi
  verify_sha "$server" "$server_sha"
else
  release_download_base github "$release_repo" "$release_version" >/dev/null
  release_download_base cnb "$cnb_repo" "$release_version" >/dev/null
  need_server_download=1
fi
if [[ -n $gost_archive ]]; then verify_sha "$gost_archive" "$gost_sha"; fi

exec 9>>/run/lock/audesk-deploy.lock
flock -x 9
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
server_env=/etc/audesk/server.env
if ((!http_port_explicit)); then
  inherited_port=$(saved_http_port "$server_env") || die 'Could not read the existing AuDesk HTTP port.'
  http_port=${inherited_port:-$http_port}
fi
[[ $http_port =~ ^[0-9]{1,5}$ ]] || die 'Invalid --http-port (expected 1–65535).'
http_port=$((10#$http_port))
((http_port >= 1 && http_port <= 65535)) || die 'Invalid --http-port (expected 1–65535).'
preflight_http_listener "$http_port"
if command -v python3 >/dev/null; then
  validate_network --check-ports "$https" "$domain" "$public_url" "$https_port" "$wg_port" "$http_port" ||
    die 'Control-plane port validation failed.'
fi
mkdir -m 0700 -- "$tmp/rollback"
previous_caddy_version=''
if [[ $https == caddy ]]; then
  previous_caddy_version=$(caddy_package_version) || die 'Could not determine the existing Caddy package state.'
  if [[ -n $previous_caddy_version ]] && ! caddy_is_supported; then
    backup_caddy_package ||
      die 'Cannot back up the installed Caddy package before upgrading. Cache the old package or upgrade Caddy manually.'
  fi
fi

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
ensure_packages curl ca-certificates python3
if ((need_server_download)); then
  server=$(download_release_server "$release_repo" "$release_version" "$tmp" "$server_sha" "$mirror" "$cnb_repo")
fi
if [[ $ipv4 == auto ]]; then ipv4=$(detect_public_ip 4); fi
if [[ $ipv6 == auto ]]; then ipv6=$(detect_public_ip 6); fi
if [[ $ipv4 == none ]]; then ipv4=''; fi
if [[ $ipv6 == none ]]; then ipv6=''; fi
if [[ -z $bind_ipv6 ]]; then bind_ipv6=$ipv6; fi
network=$(validate_network "$wg_cidr" "$ipv4" "$ipv6" "$bind_ipv6" \
  "$https" "$domain" "$public_url" "$https_port" "$ip_https" "$wg_port" "$http_port") || die 'Network configuration validation failed.'
read -r wg_ip wg_subnet public_url address_kind https_port <<< "$network"
ensure_packages wireguard-tools nftables iproute2
modprobe wireguard 2>/dev/null || [[ -d /sys/module/wireguard ]] || die 'Kernel WireGuard is unavailable.'

if [[ -n $ipv6 ]]; then
  ip -6 -o addr show | python3 -c '
import ipaddress, sys
target = ipaddress.IPv6Address(sys.argv[1])
sys.exit(not any(ipaddress.IPv6Interface(line.split()[3]).ip == target for line in sys.stdin))
' "$bind_ipv6" || die 'Set --bind-ipv6 to the corresponding IPv6 address assigned to this VPS.'
fi

public_http3=false
if [[ $https == caddy ]]; then
  public_http3=true
fi

if [[ -z $gost_archive ]]; then
  gost_version=3.3.3
  case "$(uname -m)" in
    x86_64) arch=amd64; gost_sha=f4c1255dc892a7014c0ad6e5f1c3573108f7bea4403f04f21873406ab58aa666 ;;
    *) die 'Automatic GOST downloads are provided for AMD64. For other architectures use --gost-archive.' ;;
  esac
  gost_archive=$(download_gost_archive "$gost_version" "$arch" "$gost_sha" "$tmp" "$mirror" "$cnb_repo")
fi
tar -xOzf "$gost_archive" gost > "$tmp/gost"
chmod 0700 "$tmp/gost"
"$tmp/gost" -V 2>&1 | grep -Eq '(^|[[:space:]])v?3\.[0-9]+\.[0-9]+' || die 'GOST 3.x is required.'

key=/etc/wireguard/wg-audesk.key
wg_config=/etc/wireguard/wg-audesk.conf
gost_env=/etc/audesk/gost.env
deploy_env=/etc/audesk/deploy.env
caddy_site=/etc/caddy/audesk.d/control-plane.caddy
caddy_config=/etc/caddy/Caddyfile
managed_files=(
  /usr/local/libexec/audesk-server /usr/local/libexec/audesk-gost /usr/local/libexec/audesk-wg-firewall
  "$server_env" "$gost_env" "$deploy_env" /etc/nftables.d/audesk-wg.nft
  /etc/systemd/system/audesk-wg-firewall.service /etc/systemd/system/audesk-gost.service
  /etc/systemd/system/audesk-server.service
  /etc/systemd/system/audesk-ops.path /etc/systemd/system/audesk-ops.service
  /etc/systemd/system/wg-quick@wg-audesk.service.d/audesk-firewall.conf
  /etc/systemd/system/nftables.service.d/audesk-wg.conf
  "$key" "$wg_config" "$caddy_site"
)
# Parents precede their children, so rollback removes newly-created directories in reverse order.
managed_dirs=(
  /etc/wireguard /var/lib/audesk /var/lib/audesk/ops /var/lib/audesk/ops-state /etc/audesk /etc/nftables.d /usr/local /usr/local/libexec
  /etc/systemd/system /etc/systemd/system/wg-quick@wg-audesk.service.d
  /etc/systemd/system/nftables.service.d
)
# Existing GOST runtime state continues to be owned by the running service.
if [[ ! -e /var/lib/audesk/gost.json ]]; then managed_files+=(/var/lib/audesk/gost.json); fi
managed_services=(audesk-wg-firewall.service wg-quick@wg-audesk.service audesk-gost.service audesk-server.service audesk-ops.path)
if [[ $https == caddy ]]; then
  managed_files+=("$caddy_config" /usr/share/keyrings/caddy-stable-archive-keyring.gpg /etc/apt/sources.list.d/caddy-stable.list)
  managed_dirs+=(/etc/caddy /etc/caddy/audesk.d /etc/apt /etc/apt/sources.list.d /usr/share /usr/share/keyrings /var/lib/caddy)
fi
if [[ $https == caddy || -f $caddy_site ]]; then managed_services+=(caddy.service); fi
declare -A active_services=() enabled_services=() dir_state=()
snapshot_upgrade
phase='writing managed deployment files'
staged_file='' services_touched=0 caddy_touched=0 caddy_package_touched=0 enable_touched=0
trap finish_upgrade EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# Keep the deployed gateway, private key and state across upgrades.
install -d -m 0700 /etc/wireguard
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
install -d -o audesk -g audesk -m 0750 /var/lib/audesk /var/lib/audesk/ops
install -d -o root -g audesk -m 0750 /var/lib/audesk/ops-state
install -d -m 0755 /etc/audesk /etc/nftables.d /usr/local/libexec
if [[ ! -e /var/lib/audesk/gost.json ]]; then
  printf '{"services":[]}\n' > "$tmp/gost.json"
  install -o audesk -g audesk -m 0640 "$tmp/gost.json" /var/lib/audesk/gost.json
fi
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
AUDESK_HTTP_ADDR=127.0.0.1:${http_port}
AUDESK_DATA_DIR=/var/lib/audesk
AUDESK_PUBLIC_URL=$public_url
AUDESK_PUBLIC_HTTP3=$public_http3
AUDESK_RELAY_IPV4=$ipv4
AUDESK_RELAY_IPV6=$ipv6
AUDESK_GOST_BIND_IPV6=$bind_ipv6
AUDESK_WG_PORT=$wg_port
AUDESK_WG_SUBNET=$wg_subnet
EOF
install_upgrade_file "$tmp/server.env" "$server_env" 0600
cat > "$tmp/deploy.env" <<EOF
HTTPS_MODE=$https
PUBLIC_URL=$public_url
DOMAIN=$domain
HTTPS_PORT=$https_port
IP_HTTPS=$ip_https
HTTP_PORT=$http_port
MIRROR=$mirror
IPV4=${ipv4:-none}
IPV6=${ipv6:-none}
BIND_IPV6=$bind_ipv6
WG_CIDR=$wg_cidr
WG_PORT=$wg_port
RELEASE_REPO=$release_repo
CNB_REPO=$cnb_repo
EOF
install -o root -g audesk -m 0640 "$tmp/deploy.env" "$deploy_env"
install_upgrade_file "$server" /usr/local/libexec/audesk-server 0755
if ! cmp -s "$tmp/gost" /usr/local/libexec/audesk-gost; then
  gost_changed=1
  install_upgrade_file "$tmp/gost" /usr/local/libexec/audesk-gost 0755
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
server_caps=CAP_NET_ADMIN
if ((http_port < 1024)); then
  server_caps+=' CAP_NET_BIND_SERVICE'
fi
cat > "$tmp/audesk-server.service" <<EOF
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
AmbientCapabilities=$server_caps
CapabilityBoundingSet=$server_caps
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
cat > "$tmp/audesk-ops.path" <<'EOF'
[Unit]
Description=Watch AuDesk VPS ops requests

[Path]
PathExists=/var/lib/audesk/ops/request.json

[Install]
WantedBy=multi-user.target
EOF
cat > "$tmp/audesk-ops.service" <<'EOF'
[Unit]
Description=Execute AuDesk VPS upgrade or configuration task
After=network-online.target

[Service]
Type=oneshot
ExecStart=/usr/local/libexec/audesk-server -run-ops -data /var/lib/audesk -deploy-env /etc/audesk/deploy.env
EOF
for unit in audesk-wg-firewall audesk-gost audesk-server audesk-ops; do
  install -m 0644 "$tmp/$unit.service" "/etc/systemd/system/$unit.service"
done
install -m 0644 "$tmp/audesk-ops.path" /etc/systemd/system/audesk-ops.path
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
phase='reloading systemd units'
systemctl daemon-reload
services_touched=1
phase='applying AuDesk firewall and starting WireGuard/GOST'
systemctl start audesk-wg-firewall.service wg-quick@wg-audesk.service audesk-gost.service
systemctl reload audesk-wg-firewall.service
phase='restarting AuDesk GOST/server'
if ((gost_changed)); then systemctl try-restart audesk-gost.service; fi
systemctl restart audesk-server.service
phase='waiting for the control plane health check'
health_deadline=$((SECONDS + 20))
healthy=0
for ((attempt=1; attempt<=20 && SECONDS<health_deadline; attempt++)); do
  remaining=$((health_deadline - SECONDS))
  if curl -fsS --max-time "$((remaining < 2 ? remaining : 2))" "http://127.0.0.1:${http_port}/healthz" >/dev/null 2>&1; then
    healthy=1
    break
  fi
  if ((attempt < 20 && SECONDS < health_deadline)); then sleep 1; fi
done
((healthy)) || die 'Control plane did not become healthy within 20 seconds. Check journalctl -u audesk-server.'

phase='applying Caddy configuration'
if [[ $https == caddy ]]; then
  caddy_touched=1
  ensure_caddy
  install -d -m 0755 /etc/caddy/audesk.d
  render_caddy_site "$public_url" "$address_kind" "$https_port" "$http_port" > "$tmp/site"
  if ! grep -Fxq 'import /etc/caddy/audesk.d/*.caddy' "$caddy_config"; then
    cp -pL -- "$caddy_config" "$tmp/Caddyfile"
    printf '\nimport /etc/caddy/audesk.d/*.caddy\n' >> "$tmp/Caddyfile"
    install_upgrade_file "$tmp/Caddyfile" "$caddy_config" ''
  fi
  install_upgrade_file "$tmp/site" "$caddy_site" 0644
  caddy validate --config "$caddy_config" --adapter caddyfile
  if systemctl is-active --quiet caddy.service; then
    systemctl reload caddy.service
  else
    systemctl start caddy.service
  fi
else
  if [[ -f $caddy_site ]]; then
    caddy_touched=1
    rm -f -- "$caddy_site"
    if systemctl is-active --quiet caddy.service; then systemctl reload caddy.service; fi
  fi
  cat <<EOF
Nginx/OpenResty location for the HTTPS virtual host:
  location / {
      proxy_pass http://127.0.0.1:${http_port};
      proxy_set_header Host \$host;
      proxy_set_header X-Real-IP \$remote_addr;
  }
EOF
fi
phase='enabling AuDesk services'
enable_touched=1
systemctl enable audesk-wg-firewall.service wg-quick@wg-audesk.service audesk-gost.service audesk-server.service audesk-ops.path
systemctl start audesk-ops.path
if [[ $https == caddy ]]; then systemctl enable caddy.service; fi
trap 'rm -rf -- "$tmp"' EXIT
printf '\nControl plane: %s\nWeb panel: %s/admin/  (initial password: sudo cat /var/lib/audesk/admin-password.txt)\nEnrollment token: sudo cat /var/lib/audesk/enroll-token.txt\n' "$public_url" "$public_url"
if ((show_token)); then cat /var/lib/audesk/enroll-token.txt; fi
printf 'Cloud ingress: UDP %s for WireGuard and TCP %s for HTTPS.\n' "$wg_port" "$https_port"
if [[ $https == caddy ]]; then
  printf 'Keep public TCP 80 reachable for ACME HTTP-01 issuance and renewal.\n'
  if [[ $address_kind == ip ]]; then
    printf "Let's Encrypt shortlived IP certificates last about six days; Caddy renews them automatically.\n"
  fi
fi
printf 'Open these Apollo ports per registered slot (actual set is listed below):\n'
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
