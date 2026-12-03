#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
source ./deploy-vps.sh
source ./uninstall-vps.sh

"${PYTHON:-python3}" -B network_test.py

parse_args --https caddy --public-url 'https://[2001:db8::1]:8443' --https-port 8443 --ip-https
[[ $https == caddy && $public_url == 'https://[2001:db8::1]:8443' && $https_port == 8443 && $ip_https == 1 ]]
if (parse_args --https-port --ip-https) 2>/dev/null; then die 'Accepted a missing flag value'; fi
if (parse_args --unknown) 2>/dev/null; then die 'Accepted an unknown flag'; fi

for version in 'v2.10.0 h1:something' '2.10.0+build' v2.10.1 v2.11.0 v3.0.0; do
  caddy_version_supported "$version" || die "Rejected $version"
done
for version in '' v2.6.2 2.9.99 v2.10.0-rc.1 v1.99.0 nonsense; do
  if caddy_version_supported "$version"; then die "Accepted unsupported version $version"; fi
done

tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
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
