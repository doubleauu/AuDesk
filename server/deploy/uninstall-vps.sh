#!/usr/bin/env bash
remove_caddy_site() (
  local caddy_config=$1 site_dir=$2 tmp caddy_changed=0
  local site=$site_dir/control-plane.caddy
  tmp=$(mktemp -d)
  trap 'rm -rf -- "$tmp"' EXIT
  if [[ -f $site ]]; then
    cp -p "$site" "$tmp/site"
    rm -f "$site"
    caddy_changed=1
  fi
  if { [[ ! -e $site_dir ]] || rmdir "$site_dir" 2>/dev/null; } &&
      [[ -f $caddy_config ]] && grep -Fxq 'import /etc/caddy/audesk.d/*.caddy' "$caddy_config"; then
    cp -p "$caddy_config" "$tmp/Caddyfile"
    sed -i '\|^import /etc/caddy/audesk\.d/\*\.caddy$|d' "$caddy_config"
    caddy_changed=1
  fi
  if ((caddy_changed)) && systemctl is-active --quiet caddy && ! systemctl reload caddy; then
    if [[ -f $tmp/Caddyfile ]]; then cp -p "$tmp/Caddyfile" "$caddy_config"; fi
    if [[ -f $tmp/site ]]; then
      install -d -m 0755 "$site_dir"
      cp -p "$tmp/site" "$site"
    fi
    printf 'Caddy could not withdraw the AuDesk configuration. Correct it and rerun uninstall.\n' >&2
    return 1
  fi
)

if [[ -n ${BASH_SOURCE[0]:-} && ${BASH_SOURCE[0]} != "$0" ]]; then return 0; fi
set -euo pipefail

if [[ ${1:-} == --help || ${1:-} == -h ]]; then
  printf '%s\n' 'Usage: uninstall-vps.sh [--purge]' 'By default, state, keys and enrollment credentials are preserved for reinstall.'
  exit 0
fi
purge=0
if [[ ${1:-} == --purge ]]; then purge=1; shift; fi
(($# == 0)) || { printf 'Unknown uninstall argument.\n' >&2; exit 2; }
[[ $(id -u) == 0 && -d /run/systemd/system ]] || { printf 'Run as root on the AuDesk Linux VPS.\n' >&2; exit 1; }
exec 9>/run/lock/audesk-deploy.lock
flock -x 9

for unit in audesk-ops.path audesk-ops.service audesk-server.service audesk-gost.service wg-quick@wg-audesk.service audesk-wg-firewall.service; do
  [[ $(systemctl show "$unit" -p LoadState --value) != not-found ]] || continue
  systemctl disable --now "$unit"
done
if command -v nft >/dev/null && nft list table inet audesk_wg >/dev/null 2>&1; then
  nft delete table inet audesk_wg
fi
rm -f /etc/systemd/system/audesk-{server,gost,wg-firewall,ops}.service \
  /etc/systemd/system/audesk-ops.path \
  /etc/systemd/system/wg-quick@wg-audesk.service.d/audesk-firewall.conf \
  /etc/systemd/system/nftables.service.d/audesk-wg.conf \
  /usr/local/libexec/audesk-{server,gost,wg-firewall} /etc/nftables.d/audesk-wg.nft
rmdir /etc/systemd/system/wg-quick@wg-audesk.service.d /etc/systemd/system/nftables.service.d 2>/dev/null || true
systemctl daemon-reload

remove_caddy_site /etc/caddy/Caddyfile /etc/caddy/audesk.d
if ((purge)); then
  rm -f /etc/wireguard/wg-audesk.conf /etc/wireguard/wg-audesk.key /etc/audesk/server.env /etc/audesk/gost.env /etc/audesk/deploy.env
  rmdir /etc/audesk 2>/dev/null || true
  rm -rf -- /var/lib/audesk
fi
printf 'AuDesk services and tunnel firewall removed.\n'
