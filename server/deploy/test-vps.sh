#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
source ./deploy-vps.sh
source ./uninstall-vps.sh

"${PYTHON:-python3}" -B network_test.py

parse_args --https caddy --public-url 'https://[2001:db8::1]:8443' --https-port 8443 --ip-https --mirror cnb --version v0.2.0 --release-repo doubleauu/AuDesk --cnb-repo doubleauu/AuDesk
[[ $https == caddy && $public_url == 'https://[2001:db8::1]:8443' && $https_port == 8443 && $ip_https == 1 && $mirror == cnb && $release_version == v0.2.0 && $version_explicit == 1 && $release_repo == doubleauu/AuDesk && $cnb_repo == doubleauu/AuDesk ]]
if (parse_args --https-port --ip-https) 2>/dev/null; then die 'Accepted a missing flag value'; fi
if (parse_args --unknown) 2>/dev/null; then die 'Accepted an unknown flag'; fi

[[ $(mirror_source_order auto) == 'github cnb' ]]
[[ $(mirror_source_order cnb) == 'cnb github' ]]
[[ $(mirror_source_order github) == 'github' ]]
if (mirror_source_order invalid) 2>/dev/null; then die 'Accepted invalid mirror policy'; fi

[[ $(release_download_base github doubleauu/AuDesk latest) == 'https://github.com/doubleauu/AuDesk/releases/latest/download' ]]
[[ $(release_download_base github doubleauu/AuDesk v0.2.0) == 'https://github.com/doubleauu/AuDesk/releases/download/v0.2.0' ]]
[[ $(release_download_base cnb doubleauu/AuDesk latest) == 'https://cnb.cool/doubleauu/AuDesk/-/releases/latest/download' ]]
[[ $(release_download_base cnb doubleauu/AuDesk v0.2.0) == 'https://cnb.cool/doubleauu/AuDesk/-/releases/download/v0.2.0' ]]
if (release_download_base github 'invalid/repo/extra' latest) 2>/dev/null; then die 'Accepted invalid release repo'; fi
if (release_download_base cnb doubleauu/AuDesk '0.2.0') 2>/dev/null; then die 'Accepted invalid release version'; fi

# Verify embedded network validator matches network.py and works when piped without sibling files.
"${PYTHON:-python3}" -c '
from pathlib import Path
script = Path("deploy-vps.sh").read_text(encoding="utf-8")
start = script.index("<<'\''AUDESK_NETWORK_PY'\''\n") + len("<<'\''AUDESK_NETWORK_PY'\''\n")
end = script.index("\nAUDESK_NETWORK_PY\n", start)
embedded = script[start:end].rstrip("\n")
source = Path("network.py").read_text(encoding="utf-8").rstrip("\n")
assert embedded == source, "Embedded network validator drifted from network.py"
'
(
  script_dir=''
  out=$(validate_network 10.78.0.1/16 203.0.113.10 '' '' caddy audesk.example.com '' '' 0 51820)
  [[ $out == '10.78.0.1 10.78.0.0/16 https://audesk.example.com dns 443' ]]
)

# Verify piped execution (--help) works cleanly for both deploy and uninstall scripts.
bash -s -- --help < deploy-vps.sh | grep -Fq 'raw.githubusercontent.com/doubleauu/AuDesk/main/server/deploy/deploy-vps.sh'
bash -s -- --help < uninstall-vps.sh | grep -Fq 'Usage: uninstall-vps.sh'

for version in 'v2.10.0 h1:something' '2.10.0+build' v2.10.1 v2.11.0 v3.0.0; do
  caddy_version_supported "$version" || die "Rejected $version"
done
for version in '' v2.6.2 2.9.99 v2.10.0-rc.1 v1.99.0 nonsense; do
  if caddy_version_supported "$version"; then die "Accepted unsupported version $version"; fi
done

tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT

# Verify release download and SHA256SUMS.txt parsing/verification with stubbed curl.
(
  payload="$tmp/sample-server"
  printf 'fake-audesk-server-binary\n' > "$payload"
  good_sha=$(sha256sum < "$payload")
  good_sha=${good_sha%% *}
  printf '%s  other-file.exe\r\n%s  audesk-server-linux-amd64\r\n' \
    '0000000000000000000000000000000000000000000000000000000000000000' "$good_sha" > "$tmp/manifest.txt"
  [[ $(extract_manifest_sha256 "$tmp/manifest.txt" audesk-server-linux-amd64) == "$good_sha" ]]
  mkdir -p "$tmp/local"
  cp "$payload" "$tmp/local/audesk-server-linux-amd64"
  cp "$tmp/manifest.txt" "$tmp/local/SHA256SUMS.txt"
  [[ $(resolve_local_sha256 "$tmp/local/audesk-server-linux-amd64") == "$good_sha" ]]

  uname() { printf 'x86_64\n'; }
  curl() {
    local out='' url=''
    while (($#)); do
      if [[ $1 == -o ]]; then out=$2; shift 2; else url=$1; shift; fi
    done
    case "$url" in
      https://github.com/doubleauu/AuDesk/releases/latest/download/SHA256SUMS.txt) cp "$tmp/manifest.txt" "$out" ;;
      https://github.com/doubleauu/AuDesk/releases/latest/download/audesk-server-linux-amd64) cp "$payload" "$out" ;;
      *) return 22 ;;
    esac
  }
  dl_dir="$tmp/dl"
  mkdir -p "$dl_dir"
  downloaded=$(download_release_server doubleauu/AuDesk latest "$dl_dir" '' github doubleauu/AuDesk)
  [[ $downloaded == "$dl_dir/audesk-server-linux-amd64" ]]
  cmp -s "$payload" "$downloaded"
  if (download_release_server doubleauu/AuDesk latest "$dl_dir" 'ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff' github doubleauu/AuDesk) 2>/dev/null; then
    die 'Accepted mismatched release SHA-256'
  fi

  # Verify automatic fallback from unreachable GitHub to CNB mirror for both server and pinned GOST archive.
  gost_payload="$tmp/sample-gost.tar.gz"
  printf 'fake-gost-archive\n' > "$gost_payload"
  gost_good_sha=$(sha256sum < "$gost_payload")
  gost_good_sha=${gost_good_sha%% *}
  curl() {
    local out='' url=''
    while (($#)); do
      if [[ $1 == -o ]]; then out=$2; shift 2; else url=$1; shift; fi
    done
    case "$url" in
      https://cnb.cool/doubleauu/AuDesk/-/releases/latest/download/SHA256SUMS.txt) cp "$tmp/manifest.txt" "$out" ;;
      https://cnb.cool/doubleauu/AuDesk/-/releases/latest/download/audesk-server-linux-amd64) cp "$payload" "$out" ;;
      https://cnb.cool/doubleauu/AuDesk/-/releases/download/deps-v1/gost_3.3.3_linux_amd64.tar.gz) cp "$gost_payload" "$out" ;;
      *) return 28 ;;
    esac
  }
  downloaded_cnb=$(download_release_server doubleauu/AuDesk latest "$dl_dir" '' auto doubleauu/AuDesk)
  cmp -s "$payload" "$downloaded_cnb"
  downloaded_gost=$(download_gost_archive 3.3.3 amd64 "$gost_good_sha" "$dl_dir" auto doubleauu/AuDesk)
  cmp -s "$gost_payload" "$downloaded_gost"

  # Tampered CNB mirror for GOST must be rejected and fall back to verified GitHub official archive.
  curl() {
    local out='' url=''
    while (($#)); do
      if [[ $1 == -o ]]; then out=$2; shift 2; else url=$1; shift; fi
    done
    case "$url" in
      https://cnb.cool/doubleauu/AuDesk/-/releases/download/deps-v1/gost_3.3.3_linux_amd64.tar.gz) printf 'tampered' > "$out" ;;
      https://github.com/go-gost/gost/releases/download/v3.3.3/gost_3.3.3_linux_amd64.tar.gz) cp "$gost_payload" "$out" ;;
      *) return 22 ;;
    esac
  }
  recovered_gost=$(download_gost_archive 3.3.3 amd64 "$gost_good_sha" "$dl_dir" cnb doubleauu/AuDesk)
  cmp -s "$gost_payload" "$recovered_gost"
)

(
  # Simulate apt upgrading an installed distribution package. All package and filesystem mutations here are stubs.
  umask 077
  caddy() { cat "$tmp/version"; }
  ensure_packages() { [[ $* == gnupg ]]; }
  curl() { [[ $4 == https://dl.cloudsmith.io/public/caddy/stable/* ]]; }
  gpg() { cat; }
  install() { [[ $* == *caddy-stable* ]]; }
  apt-get() {
    [[ $(umask) == 0022 ]]
    printf '%s\n' "$*" >> "$tmp/apt.log"
    if [[ $1 == install ]]; then printf 'v2.10.0\n' > "$tmp/version"; fi
  }
  printf 'v2.6.2\n' > "$tmp/version"
  ensure_caddy
  grep -Fxq 'update' "$tmp/apt.log"
  grep -Fxq 'install -y --no-install-recommends caddy' "$tmp/apt.log"
  [[ $(umask) == 0077 ]]
  rm -f -- "$tmp/apt.log"
  ensure_caddy
  [[ ! -e $tmp/apt.log ]]
  rm -f -- "$tmp/version"
  apt-get() { [[ $(umask) == 0022 ]]; }
  if (ensure_caddy) 2>/dev/null; then die 'Accepted missing Caddy after installation'; fi
)

for origin in 'https://203.0.113.10' 'https://[2001:db8::1]' 'https://audesk.example.com'; do
  kind=ip
  if [[ $origin == *example.com ]]; then kind=dns; fi
  for port in 443 8443; do
    site=$origin
    if [[ $port != 443 ]]; then site+=:$port; fi
    render_caddy_site "$site" "$kind" "$port" > "$tmp/Caddyfile"
    grep -Fxq "$site {" "$tmp/Caddyfile"
    grep -Fq 'reverse_proxy 127.0.0.1:8080' "$tmp/Caddyfile"
    grep -Fq 'header_up X-Real-IP {remote_host}' "$tmp/Caddyfile"
    if [[ $kind == ip ]]; then
      grep -Fq 'profile shortlived' "$tmp/Caddyfile"
    elif grep -Fq 'profile ' "$tmp/Caddyfile"; then
      die 'The DNS site specifies a certificate profile'
    fi
    if [[ $port != 443 ]]; then
      grep -Fq 'disable_tlsalpn_challenge' "$tmp/Caddyfile"
    elif grep -Fq 'disable_tlsalpn_challenge' "$tmp/Caddyfile"; then
      die 'The default port disables TLS-ALPN'
    fi
    if [[ $kind == ip || $port != 443 ]]; then
      grep -Fq 'dir https://acme-v02.api.letsencrypt.org/directory' "$tmp/Caddyfile"
    fi
    if [[ -n ${CADDY:-} ]]; then
      XDG_DATA_HOME="$tmp/data" XDG_CONFIG_HOME="$tmp/config" \
        "$CADDY" validate --config "$tmp/Caddyfile" --adapter caddyfile
      if [[ $kind == ip ]]; then
        "$CADDY" adapt --config "$tmp/Caddyfile" --adapter caddyfile | \
          "${PYTHON:-python3}" -c '
import json, sys
from urllib.parse import urlsplit

origin = urlsplit(sys.argv[1])
apps = json.load(sys.stdin)["apps"]
policies = apps["tls"]["automation"]["policies"]
issuers = next(p["issuers"] for p in policies if p.get("subjects") == [origin.hostname])
assert len(issuers) == 1
assert issuers[0]["module"] == "acme" and issuers[0]["profile"] == "shortlived"
assert issuers[0]["ca"] == "https://acme-v02.api.letsencrypt.org/directory"
assert f":{origin.port or 443}" in next(iter(apps["http"]["servers"].values()))["listen"]
' "$site"
      fi
    fi
  done
done

site_dir=$tmp/audesk.d
config=$tmp/Caddyfile
mkdir "$site_dir"
render_caddy_site 'https://[2001:db8::1]:8443' ip 8443 > "$site_dir/control-plane.caddy"
printf 'import /etc/caddy/audesk.d/*.caddy\nimport /etc/caddy/other.d/*.caddy\n' > "$config"
cp "$config" "$tmp/Caddyfile.old"
systemctl() { [[ $1 == is-active ]]; }
if remove_caddy_site "$config" "$site_dir" 2>/dev/null; then die 'Accepted a failed Caddy reload'; fi
cmp "$config" "$tmp/Caddyfile.old"
[[ -f $site_dir/control-plane.caddy ]]

systemctl() { [[ $1 == is-active || $1 == reload ]]; }
touch "$site_dir/other.caddy"
remove_caddy_site "$config" "$site_dir"
cmp "$config" "$tmp/Caddyfile.old"
[[ -f $site_dir/other.caddy && ! -e $site_dir/control-plane.caddy ]]
rm "$site_dir/other.caddy"
remove_caddy_site "$config" "$site_dir"
[[ ! -e $site_dir ]]
[[ $(<"$config") == 'import /etc/caddy/other.d/*.caddy' ]]
printf 'VPS deployment regression checks passed.\n'
