#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
source ./deploy-vps.sh
source ./uninstall-vps.sh

"${PYTHON:-python3}" -B network_test.py

parse_args --https caddy --public-url 'https://[2001:db8::1]:8443' --https-port 8443 --http-port 18081 --ip-https --mirror cnb --version v0.2.0 --release-repo doubleauu/AuDesk --cnb-repo doubleauu/AuDesk
[[ $https == caddy && $public_url == 'https://[2001:db8::1]:8443' && $https_port == 8443 && $http_port == 18081 &&
    $http_port_explicit == 1 && $ip_https == 1 && $mirror == cnb && $release_version == v0.2.0 &&
    $version_explicit == 1 && $release_repo == doubleauu/AuDesk && $cnb_repo == doubleauu/AuDesk ]]
if (parse_args --https-port --ip-https) 2>/dev/null; then die 'Accepted a missing flag value'; fi
if (parse_args --http-port --ip-https) 2>/dev/null; then die 'Accepted a missing --http-port value'; fi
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
script = Path("deploy-vps.sh").read_bytes()
marker = b"<<'\''AUDESK_NETWORK_PY'\''\n"
start = script.index(marker) + len(marker)
end = script.index(b"\nAUDESK_NETWORK_PY\n", start) + 1
assert script[start:end] == Path("network.py").read_bytes(), "Embedded network validator drifted from network.py"
'
(
  script_dir=''
  out=$(validate_network 10.78.0.1/16 203.0.113.10 '' '' caddy audesk.example.com '' '' 0 51820 18081)
  [[ $out == '10.78.0.1 10.78.0.0/16 https://audesk.example.com dns 443' ]]
)

# Verify piped execution (--help) works cleanly for both deploy and uninstall scripts.
deploy_help=$(bash -s -- --help < deploy-vps.sh)
uninstall_help=$(bash -s -- --help < uninstall-vps.sh)
grep -Fq 'raw.githubusercontent.com/doubleauu/AuDesk/main/server/deploy/deploy-vps.sh' <<< "$deploy_help"
grep -Fq 'Usage: uninstall-vps.sh' <<< "$uninstall_help"

for version in 'v2.10.0 h1:something' '2.10.0+build' v2.10.1 v2.11.0 v3.0.0; do
  caddy_version_supported "$version" || die "Rejected $version"
done
for version in '' v2.6.2 2.9.99 v2.10.0-rc.1 v1.99.0 nonsense; do
  if caddy_version_supported "$version"; then die "Accepted unsupported version $version"; fi
done

tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT

(
  config="$tmp/saved-server.env"
  printf 'AUDESK_HTTP_ADDR=127.0.0.1:18081\nAUDESK_HTTP_ADDR="127.0.0.1:01882"\n' > "$config"
  [[ $(saved_http_port "$config") == 1882 ]]
  printf 'AUDESK_HTTP_ADDR=0.0.0.0:18083\n' >> "$config"
  [[ -z $(saved_http_port "$config") ]]
  printf 'AUDESK_HTTP_ADDR=127.0.0.1:65536\n' >> "$config"
  [[ -z $(saved_http_port "$config") ]]

  proc="$tmp/proc"
  mkdir -p "$proc/net" "$proc/42/fd" "$proc/73/fd"
  printf ' 0: 0100007F:46A1 remote 0A tx tr rexmit uid timeout 1234\n' > "$proc/net/tcp"
  printf ' 0: 00000000000000000000000000000000:46A1 remote 0A tx tr rexmit uid timeout 1235\n' > "$proc/net/tcp6"
  ln -s 'socket:[1234]' "$proc/42/fd/1"
  ln -s 'socket:[1235]' "$proc/73/fd/1"
  [[ $(proc_http_listener_pids 18081 "$proc" ipv4) == 42 ]]
  [[ -z $(proc_http_listener_pids 18082 "$proc" ipv4) ]]
  rm -- "$proc/42/fd/1"
  if proc_http_listener_pids 18081 "$proc" ipv4 >/dev/null; then die 'Accepted an unresolved IPv4 /proc listener'; fi
  : > "$proc/net/tcp"
  if proc_http_listener_pids 18081 "$proc" no-bind >/dev/null; then die 'Accepted an ambiguous wildcard without ss or a bind probe'; fi
  printf ' 0: 00000000000000000000000001000000:46A1 remote 0A tx tr rexmit uid timeout 1235\n' > "$proc/net/tcp6"
  [[ -z $(proc_http_listener_pids 18081 "$proc" no-bind) ]]
)

# Use real Linux sockets and a separate IPv4 owner to check both discovery backends.
"${PYTHON:-python3}" -B - <<'PY'
import os
import shutil
import socket
import subprocess
import sys

preflight = """
source ./deploy-vps.sh
command() {
  if [[ $1 == -v && ( $2 == ss && $TEST_BACKEND == proc || $2 == python3 && $TEST_PROBE == no-bind ) ]]; then
    return 1
  fi
  builtin command "$@"
}
systemctl() {
  case "$*" in
    'is-active --quiet audesk-server.service') [[ -n $TEST_MAIN_PID ]] ;;
    'show -p MainPID --value audesk-server.service') printf '%s\\n' "$TEST_MAIN_PID" ;;
    *) return 99 ;;
  esac
}
preflight_http_listener "$1"
"""

def check(port, *, backend, probe="bind", owner="", allow):
    env = dict(os.environ, TEST_BACKEND=backend, TEST_PROBE=probe, TEST_MAIN_PID=str(owner))
    result = subprocess.run(["bash", "-euo", "pipefail", "-c", preflight, "test", str(port)],
                            env=env, capture_output=True, text=True, timeout=15)
    if allow:
        assert result.returncode == 0, (backend, probe, result.stderr)
    else:
        assert result.returncode == 1 and f"Internal HTTP port {port} is occupied" in result.stderr, (
            backend, probe, result.returncode, result.stderr)

backends = ("ss", "proc") if shutil.which("ss") else ("proc",)
with socket.socket(socket.AF_INET6, socket.SOCK_STREAM) as listener:
    listener.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 0)
    listener.bind(("::", 0))
    listener.listen()
    port = listener.getsockname()[1]
    for backend in backends:
        # Even the reported AuDesk PID cannot authorize a dual-stack socket.
        check(port, backend=backend, owner=os.getpid(), allow=False)
        check(port, backend=backend, probe="no-bind", owner=os.getpid(), allow=False)

ipv4_service = """
import socket
import sys
with socket.socket() as listener:
    listener.bind(("127.0.0.1", int(sys.argv[1])))
    listener.listen()
    print("ready", flush=True)
    sys.stdin.read()
"""
for address in ("::1", "::"):
    with socket.socket(socket.AF_INET6, socket.SOCK_STREAM) as listener:
        listener.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
        listener.bind((address, 0))
        listener.listen()
        port = listener.getsockname()[1]
        for backend in backends:
            check(port, backend=backend, allow=True)
            # ss distinguishes wildcard families without Python. proc alone
            # can safely ignore loopback but cannot identify wildcard V6ONLY.
            check(port, backend=backend, probe="no-bind", allow=backend == "ss" or address == "::1")
        with subprocess.Popen([sys.executable, "-B", "-c", ipv4_service, str(port)],
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as service:
            try:
                assert service.stdout.readline().strip() == "ready", "IPv4 listener did not start"
                for backend in backends:
                    for probe in ("bind", "no-bind"):
                        check(port, backend=backend, probe=probe, owner=service.pid, allow=True)
                        check(port, backend=backend, probe=probe, owner=os.getpid(), allow=False)
            finally:
                service.stdin.close()
                service.wait(timeout=5)
print("Live IPv4/IPv6 listener regressions passed using " + " and ".join(backends) + ".")
PY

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
      https://github.com/doubleauu/AuDesk/releases/latest) printf '200 https://github.com/doubleauu/AuDesk/releases/tag/v0.2.2' ;;
      https://github.com/doubleauu/AuDesk/releases/download/v0.2.2/SHA256SUMS.txt) cp "$tmp/manifest.txt" "$out" ;;
      https://github.com/doubleauu/AuDesk/releases/download/v0.2.2/audesk-server-linux-amd64) cp "$payload" "$out" ;;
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

  # The primary resolves the version and supplies the digest, but its binary is unavailable.
  # The mirror has a stale latest and serves the old bytes even at the pinned tag.
  stale="$tmp/stale-server"
  printf 'older-server\n' > "$stale"
  mirror_payload=$stale
  curl() {
    local out='' url=''
    while (($#)); do
      if [[ $1 == -o ]]; then out=$2; shift 2; else url=$1; shift; fi
    done
    printf '%s\n' "$url" >> "$tmp/server-requests"
    case "$url" in
      https://github.com/doubleauu/AuDesk/releases/latest) printf '200 https://github.com/doubleauu/AuDesk/releases/tag/v0.2.2' ;;
      https://github.com/doubleauu/AuDesk/releases/download/v0.2.2/SHA256SUMS.txt) cp "$tmp/manifest.txt" "$out" ;;
      https://github.com/doubleauu/AuDesk/releases/download/v0.2.2/audesk-server-linux-amd64) return 28 ;;
      https://cnb.cool/doubleauu/AuDesk/-/releases/latest) printf '200 https://cnb.cool/doubleauu/AuDesk/-/releases/tag/v0.2.1' ;;
      https://cnb.cool/doubleauu/AuDesk/-/releases/download/*/SHA256SUMS.txt)
        printf '%s  audesk-server-linux-amd64\n' "$(sha256sum < "$stale" | cut -d ' ' -f 1)" > "$out" ;;
      https://cnb.cool/doubleauu/AuDesk/-/releases/download/v*/audesk-server-linux-amd64) cp "$mirror_payload" "$out" ;;
      *) return 22 ;;
    esac
  }
  if (download_release_server doubleauu/AuDesk latest "$dl_dir" '' auto) 2>"$tmp/stale-error"; then
    die 'Accepted stale mirror bytes'
  fi
  grep -Fq 'SHA-256 mismatch' "$tmp/stale-error"
  grep -Fxq 'https://cnb.cool/doubleauu/AuDesk/-/releases/download/v0.2.2/audesk-server-linux-amd64' "$tmp/server-requests"
  if grep -Eq 'cnb\.cool.*(latest|SHA256SUMS|v0\.2\.1)' "$tmp/server-requests"; then
    die 'Looked up a replacement version or checksum on the fallback mirror'
  fi
  mirror_payload=$payload
  recovered=$(download_release_server doubleauu/AuDesk latest "$dl_dir" '' auto)
  cmp -s "$payload" "$recovered"

  # Even a self-consistent stale mirror cannot replace unreachable GitHub metadata.
  gost_payload="$tmp/sample-gost.tar.gz"
  printf 'fake-gost-archive\n' > "$gost_payload"
  gost_good_sha=$(sha256sum < "$gost_payload")
  gost_good_sha=${gost_good_sha%% *}
  curl() {
    local out='' url=''
    while (($#)); do
      if [[ $1 == -o ]]; then out=$2; shift 2; else url=$1; shift; fi
    done
    printf '%s\n' "$url" >> "$tmp/offline-requests"
    case "$url" in
      https://cnb.cool/doubleauu/AuDesk/-/releases/latest) printf '200 https://cnb.cool/doubleauu/AuDesk/-/releases/tag/v0.2.1' ;;
      https://cnb.cool/doubleauu/AuDesk/-/releases/download/v0.2.1/SHA256SUMS.txt)
        printf '%s  audesk-server-linux-amd64\n' "$(sha256sum < "$stale" | cut -d ' ' -f 1)" > "$out" ;;
      https://cnb.cool/doubleauu/AuDesk/-/releases/download/v0.2.1/audesk-server-linux-amd64) cp "$stale" "$out" ;;
      https://cnb.cool/doubleauu/AuDesk/-/releases/download/v0.2.2/audesk-server-linux-amd64) cp "$payload" "$out" ;;
      https://cnb.cool/doubleauu/AuDesk/-/releases/download/deps-v1/gost_3.3.3_linux_amd64.tar.gz) cp "$gost_payload" "$out" ;;
      *) return 28 ;;
    esac
  }
  for mirror_mode in auto cnb; do
    for version in latest v0.2.2; do
      : > "$tmp/offline-requests"
      if (download_release_server doubleauu/AuDesk "$version" "$dl_dir" '' "$mirror_mode") 2>"$tmp/offline-error"; then
        die 'Accepted untrusted CNB metadata while GitHub was offline'
      fi
      grep -Fq -- '--version <tag> --server-sha256 <sha256>' "$tmp/offline-error"
      if grep -Fq 'cnb.cool' "$tmp/offline-requests"; then die 'Requested untrusted mirror metadata'; fi
    done
    downloaded_cnb=$(download_release_server doubleauu/AuDesk v0.2.2 "$dl_dir" "$good_sha" "$mirror_mode")
    cmp -s "$payload" "$downloaded_cnb"
  done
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
  # Run the complete deployment entry point with an isolated root and stubbed system interfaces.
  scratch="$tmp/upgrade"
  mkdir -p "$scratch/bin"
  printf '#!/bin/sh\nprintf "v3.3.3\\n"\n' > "$scratch/bin/gost"
  chmod 0755 "$scratch/bin/gost"
  tar -czf "$scratch/gost.tar.gz" -C "$scratch/bin" gost
  printf 'new server binary\n' > "$scratch/server-payload"
  server_sha=$(sha256sum < "$scratch/server-payload" | cut -d ' ' -f 1)
  gost_sha=$(sha256sum < "$scratch/gost.tar.gz" | cut -d ' ' -f 1)
  mkdir -p "$scratch/deb/DEBIAN"
  cat > "$scratch/deb/DEBIAN/control" <<'EOF'
Package: caddy
Version: 2.6.2-1
Architecture: all
Maintainer: Test Fixture <test@example.invalid>
Description: Synthetic Caddy rollback package
EOF
  dpkg-deb --root-owner-group --build "$scratch/deb" "$scratch/old-caddy.deb" >/dev/null
  sed -i 's/^Architecture: all/Architecture: incompatible-fixture/' "$scratch/deb/DEBIAN/control"
  dpkg-deb --root-owner-group --build "$scratch/deb" "$scratch/wrong-arch-caddy.deb" >/dev/null
  sed -i -e 's/2.6.2-1/2.10.0-1/' -e 's/^Architecture:.*/Architecture: all/' "$scratch/deb/DEBIAN/control"
  dpkg-deb --root-owner-group --build "$scratch/deb" "$scratch/wrong-caddy.deb" >/dev/null
  export LC_ALL=C
  export scratch
  id() { if [[ $1 == -u ]]; then printf '0\n'; else [[ $1 == audesk || $1 == audesk-gost ]]; fi; }
  getent() { [[ $* == 'group audesk' ]]; }
  dpkg-query() {
    if [[ ${*: -1} == nftables && $fault == apt-downgrade-no-backup ]]; then return 1; fi
    if [[ ${*: -1} == curl && $fault == http-* && $fault != http-caddy-owned &&
          $fault != http-proxy-inherited && $fault != http-low-port ]]; then
      return 1
    fi
    if [[ ${*: -1} != caddy ]]; then printf 'install ok installed'; return; fi
    [[ -f $root/caddy-version ]] || return 1
    printf 'install ok installed\t%s\n' "$(<"$root/caddy-version")"
  }
  modprobe() { [[ $* == wireguard ]]; }
  groupadd() { return 99; }
  useradd() { return 99; }
  apt-get() {
    printf 'apt %s\n' "$*" >> "$scratch/events"
    case "$*" in
      update) ;;
      'download caddy=2.6.2-1')
        [[ $PWD == "$root/tmp/"*/caddy-download ]] || return 99
        [[ $fault == apt-downgrade-download ]] || return 100
        cp "$scratch/old-caddy.deb" caddy_2.6.2-1_all.deb
        ;;
      'install -y --no-install-recommends caddy')
        command mkdir -p "$root/etc/caddy" "$root/var/lib/caddy"
        [[ -f $root/etc/caddy/Caddyfile ]] || printf '# package Caddyfile\n' > "$root/etc/caddy/Caddyfile"
        printf '2.10.0-1\n' > "$root/caddy-version"
        ;;
      'remove --purge -y caddy')
        rm -- "$root/caddy-version" "$root/etc/caddy/Caddyfile"
        ;;
      'install -y --allow-downgrades caddy=2.6.2-1')
        # The remote repository no longer retains the old package.
        return 100
        ;;
      'install -y --no-download --allow-downgrades '*)
        [[ $5 == "$root/tmp/"*/rollback/caddy-prev.deb ]] || return 99
        cmp -s "$5" "$scratch/old-caddy.deb" || return 99
        [[ $fault != apt-downgrade-fails ]] || return 1
        printf '2.6.2-1\n' > "$root/caddy-version"
        ;;
      *) return 99 ;;
    esac
  }
  gpg() {
    [[ $1 == --batch && $2 == --dearmor && $3 == -o && $4 == "$root/tmp/"* ]] || return 99
    cat > "$4"
  }
  wg() { return 99; }
  sleep() { :; }
  python3() {
    if [[ $# == 2 && $1 == - && $2 =~ ^[0-9]+$ && $fault != http-real-dual* ]]; then
      cat >/dev/null
      case "$fault" in
        http-external-*|http-unknown-owner|http-mixed-owners|http-caddy-owned|http-proxy-inherited|http-invalid-main-pid|http-inactive)
          return 1 ;;
        *) return 0 ;;
      esac
    fi
    command python3 "$@"
  }
  ss() {
    [[ $* == '-H -tlnp' ]] || return 99
    case "$fault" in
      http-external-default)
        printf 'LISTEN 0 4096 *:8080 *:* users:(("filebrowser-quantum",pid=900,fd=4))\n' ;;
      http-external-custom)
        printf 'LISTEN 0 4096 127.0.0.1:18081 0.0.0.0:* users:(("fixture-web",pid=900,fd=4))\n' ;;
      http-external-ipv6)
        printf 'LISTEN 0 4096 *:18081 *:* users:(("fixture-web",pid=900,fd=4))\n' ;;
      http-unknown-owner)
        printf 'LISTEN 0 4096 127.0.0.1:18081 0.0.0.0:*\n' ;;
      http-mixed-owners)
        printf 'LISTEN 0 4096 0.0.0.0:18081 0.0.0.0:* users:(("audesk-server",pid=42,fd=4),("fixture-web",pid=900,fd=4))\n' ;;
      http-caddy-owned|http-invalid-main-pid|http-inactive)
        printf 'LISTEN 0 4096 127.0.0.1:18081 0.0.0.0:* users:(("audesk-server",pid=42,fd=4))\n'
        printf 'LISTEN 0 4096 [::1]:18081 [::]:* users:(("fixture-ipv6",pid=900,fd=4))\n'
        ;;
      http-real-dual) command ss "$@" ;;
      http-real-dual-proc) return 127 ;;
      http-proxy-inherited)
        printf 'LISTEN 0 4096 127.0.0.1:18081 0.0.0.0:* users:(("audesk-server",pid=42,fd=4))\n'
        printf 'LISTEN 0 4096 *:8080 *:* users:(("filebrowser-quantum",pid=900,fd=4))\n'
        ;;
    esac
  }
  install() {
    local -a args=()
    while (($#)); do
      case "$1" in
        -o|-g) shift 2 ;;
        /*) [[ $1 == "$scratch/"* ]] || return 99; args+=("$1"); shift ;;
        *) args+=("$1"); shift ;;
      esac
    done
    command install "${args[@]}"
  }
  curl() {
    case "$*" in
      *"http://127.0.0.1:$expected_http/healthz")
        printf 'health\n' >> "$scratch/events"
        [[ $fault != health ]] ;;
      *https://dl.cloudsmith.io/public/caddy/stable/gpg.key) printf 'fixture gpg key\n' ;;
      *https://dl.cloudsmith.io/public/caddy/stable/debian.deb.txt*)
        [[ ${*: -1} == "$root/tmp/"* ]] || return 99
        printf 'fixture source\n' > "${*: -1}" ;;
      *) return 99 ;;
    esac
  }
  nft() {
    case "$*" in
      'list tables') printf 'table inet audesk_wg\n' ;;
      'list table inet audesk_wg') printf 'table inet audesk_wg { # original firewall\n}\n' ;;
      '-f '*) grep -Fq 'original firewall' "$2" && printf 'restored nft\n' >> "$scratch/events" ;;
      *) return 99 ;;
    esac
  }
  caddy() {
    if [[ $1 == version ]]; then
      [[ -f $root/caddy-version ]] || return 127
      local package_version
      package_version=$(<"$root/caddy-version")
      printf 'v%s\n' "${package_version%%-*}"
    else
      printf 'caddy %s\n' "$1" >> "$scratch/events"
      [[ $1 == validate && $fault != apt-* ]]
    fi
  }
  systemctl() {
    printf '%s\n' "$*" >> "$scratch/events"
    case "$*" in
      'is-active --quiet caddy.service') [[ -f $root/caddy-version ]] ;;
      'is-active --quiet audesk-server.service') [[ $fault != http-inactive ]] ;;
      'show -p MainPID --value audesk-server.service')
        if [[ $fault == http-invalid-main-pid ]]; then printf '0\n'; else printf '42\n'; fi ;;
      'is-active --quiet '*) return 0 ;;
      'is-enabled caddy.service') [[ -f $root/caddy-version ]] && printf 'enabled\n' ;;
      'is-enabled '*) printf 'enabled\n'; return 0 ;;
      'reload audesk-wg-firewall.service') [[ $fault != firewall ]] ;;
      'try-restart audesk-gost.service') [[ $fault != gost ]] ;;
      'restart audesk-server.service')
        [[ $fault != server ]] || cmp -s "$root/usr/local/libexec/audesk-server" "$scratch/old-server"
        ;;
      'reload caddy.service')
        [[ $fault != caddy ]] || cmp -s "$root/etc/caddy/Caddyfile" "$scratch/old-caddy"
        ;;
      daemon-reload|'start '*|'stop '*|'reload-or-restart '*|'restart audesk-gost.service'|'enable '*|'disable '*) return 0 ;;
      *) return 99 ;;
    esac
  }
  export -f id getent dpkg-query modprobe groupadd useradd apt-get gpg wg sleep python3 ss install curl nft caddy systemctl
  for fault in firewall gost server health caddy apt-install apt-downgrade-cache apt-downgrade-download \
      apt-downgrade-no-backup apt-downgrade-fails http-external-default http-external-custom http-external-ipv6 \
      http-real-dual http-real-dual-proc \
      http-unknown-owner http-mixed-owners http-invalid-main-pid http-inactive http-caddy-owned http-proxy-inherited http-low-port \
      http-invalid-range http-reserved http-conflict-https http-conflict-wg http-conflict-gost; do
    root="$scratch/$fault"
    export root fault expected_http=8080
    export TMPDIR="$root/tmp"
    mkdir -p "$TMPDIR" "$root/run/systemd/system" "$root/run/lock" "$root/usr/local/libexec" \
      "$root/etc/audesk" "$root/etc/wireguard" "$root/etc/nftables.d" "$root/etc/systemd/system" \
      "$root/var/lib/audesk"
    printf 'ID=ubuntu\nVERSION_ID=24.04\n' > "$root/etc/os-release"
    printf 'old server binary\n' > "$scratch/old-server"
    printf '{\n  admin off\n}\n' > "$scratch/old-caddy"
    cp "$scratch/old-server" "$root/usr/local/libexec/audesk-server"
    if [[ $fault != apt-install ]]; then
      mkdir "$root/etc/caddy"
      cp "$scratch/old-caddy" "$root/etc/caddy/Caddyfile"
      printf '2.10.0\n' > "$root/caddy-version"
    fi
    if [[ $fault == apt-downgrade* || $fault == http-external-default ]]; then
      printf '2.6.2-1\n' > "$root/caddy-version"
      mkdir -p "$root/usr/share/keyrings" "$root/etc/apt/sources.list.d"
      printf 'old caddy key\n' > "$root/usr/share/keyrings/caddy-stable-archive-keyring.gpg"
      printf 'old source\n' > "$root/etc/apt/sources.list.d/caddy-stable.list"
      mkdir -p "$root/var/cache/apt/archives"
      if [[ $fault == apt-downgrade-cache || $fault == apt-downgrade-fails ]]; then
        cp "$scratch/old-caddy.deb" "$root/var/cache/apt/archives/caddy_2.6.2-1_all.deb"
      else
        # A matching filename does not make a wrong version or architecture usable.
        cp "$scratch/wrong-caddy.deb" "$root/var/cache/apt/archives/caddy_2.6.2-1_all.deb"
        cp "$scratch/wrong-arch-caddy.deb" "$root/var/cache/apt/archives/caddy_2.6.2-1_incompatible-fixture.deb"
      fi
    fi
    printf 'old gost binary\n' > "$root/usr/local/libexec/audesk-gost"
    printf 'old firewall binary\n' > "$root/usr/local/libexec/audesk-wg-firewall"
    printf 'old server configuration\n' > "$root/etc/audesk/server.env"
    printf 'GOST_API=audesk:%064d@127.0.0.1:18080\n' 0 > "$root/etc/audesk/gost.env"
    printf 'old nftables config\n' > "$root/etc/nftables.d/audesk-wg.nft"
    printf 'old unit\n' > "$root/etc/systemd/system/audesk-server.service"
    printf 'test-wireguard-key\n' > "$root/etc/wireguard/wg-audesk.key"
    printf '[Interface]\nPrivateKey = test-wireguard-key\nAddress = 10.78.0.1/16\nListenPort = 51820\nMTU = 1380\n' > "$root/etc/wireguard/wg-audesk.conf"
    printf '{"services":[]}\n' > "$root/var/lib/audesk/gost.json"
    mode=caddy
    port_args=()
    case "$fault" in
      http-proxy-inherited)
        mode=proxy
        expected_http=18081
        printf 'AUDESK_HTTP_ADDR=127.0.0.1:18081\n' > "$root/etc/audesk/server.env"
        ;;
      http-caddy-owned)
        expected_http=18081
        port_args=(--http-port 18081)
        printf 'AUDESK_HTTP_ADDR=127.0.0.1:8080\n' > "$root/etc/audesk/server.env"
        ;;
      http-low-port)
        mode=proxy
        expected_http=81
        port_args=(--http-port 81)
        ;;
      http-external-default|http-real-dual*) ;;
      http-invalid-range) port_args=(--http-port 0) ;;
      http-reserved) port_args=(--http-port 47989) ;;
      http-conflict-https) port_args=(--http-port 18081 --https-port 18081) ;;
      http-conflict-wg) port_args=(--http-port 51820) ;;
      http-conflict-gost)
        port_args=(--http-port 18081)
        printf '{"services":[{"addr":"[::]:18081","listener":{"type":"tcp"}}]}\n' > "$root/var/lib/audesk/gost.json"
        ;;
      http-*) port_args=(--http-port 18081) ;;
    esac
    chmod 0640 "$root/etc/audesk/server.env"
    chmod 0750 "$root/usr/local/libexec/audesk-server"
    chmod 0755 "$root/etc/wireguard" "$root/var/lib/audesk"
    chmod 0711 "$root/etc/audesk" "$root/usr/local/libexec"
    : > "$scratch/events"
    files_and_modes() {
      (cd "$root" && find etc usr var \( -type d -o -type f \) -print0 | sort -z | xargs -0 -r stat -c '%a %u:%g %n')
      (cd "$root" && find etc usr var -type f -print0 | sort -z | xargs -0 -r sha256sum)
    }
    files_and_modes > "$scratch/before"
    sed -E "s#/(etc|usr|var|run)/#$root/\1/#g" deploy-vps.sh > "$scratch/deploy.sh"
    deploy=(bash "$scratch/deploy.sh" --https "$mode" --domain audesk.example.com --ipv4 203.0.113.10 --ipv6 none
      "${port_args[@]}" --server "$scratch/server-payload" --server-sha256 "$server_sha"
      --gost-archive "$scratch/gost.tar.gz" --gost-sha256 "$gost_sha")
    exit_code=0
    if [[ $fault == http-real-dual* ]]; then
      command python3 -B - "${deploy[@]}" > "$scratch/output" 2>&1 <<'PY' || exit_code=$?
import socket
import subprocess
import sys

with socket.socket(socket.AF_INET6, socket.SOCK_STREAM) as listener:
    listener.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 0)
    listener.bind(("::", 0))
    listener.listen()
    port = str(listener.getsockname()[1])
    sys.exit(subprocess.call(sys.argv[1:] + ["--http-port", port], timeout=15))
PY
    else
      "${deploy[@]}" > "$scratch/output" 2>&1 || exit_code=$?
    fi
    if [[ $fault == http-caddy-owned || $fault == http-proxy-inherited || $fault == http-low-port ]]; then
      if ((exit_code)); then cat "$scratch/output" >&2; die "Expected successful deployment for $fault"; fi
      grep -Fxq "AUDESK_HTTP_ADDR=127.0.0.1:$expected_http" "$root/etc/audesk/server.env"
      grep -Fxq "HTTPS_MODE=$mode" "$root/etc/audesk/deploy.env"
      grep -Fxq "HTTP_PORT=$expected_http" "$root/etc/audesk/deploy.env"
      grep -Fxq "PathExists=$root/var/lib/audesk/ops/request.json" "$root/etc/systemd/system/audesk-ops.path"
      grep -Fq -- '-run-ops' "$root/etc/systemd/system/audesk-ops.service"
      [[ -d $root/var/lib/audesk/ops ]]
      [[ -d $root/var/lib/audesk/ops-state ]]
      grep -Fxq 'health' "$scratch/events"
      unit="$root/etc/systemd/system/audesk-server.service"
      if [[ $fault == http-low-port ]]; then
        grep -Fxq 'AmbientCapabilities=CAP_NET_ADMIN CAP_NET_BIND_SERVICE' "$unit"
        grep -Fxq 'CapabilityBoundingSet=CAP_NET_ADMIN CAP_NET_BIND_SERVICE' "$unit"
      else
        grep -Fxq 'AmbientCapabilities=CAP_NET_ADMIN' "$unit"
        grep -Fxq 'show -p MainPID --value audesk-server.service' "$scratch/events"
      fi
      if [[ $mode == caddy ]]; then
        grep -Fq 'reverse_proxy 127.0.0.1:18081 {' "$root/etc/caddy/audesk.d/control-plane.caddy"
      else
        grep -Fq "proxy_pass http://127.0.0.1:$expected_http;" "$scratch/output"
        grep -Fq 'proxy_set_header Host $host;' "$scratch/output"
      fi
      continue
    fi
    if ((!exit_code)); then
      die "Deployment did not fail at the injected $fault error"
    fi
    files_and_modes > "$scratch/after"
    diff -u "$scratch/before" "$scratch/after"
    if [[ $fault == apt-downgrade-no-backup ]]; then
      grep -Fq 'Cannot back up the installed Caddy package before upgrading' "$scratch/output"
      grep -Fxq 'apt download caddy=2.6.2-1' "$scratch/events"
      if grep -Eq '^(apt (update|install|remove)|start |restart |reload |daemon-reload|caddy validate)' "$scratch/events"; then
        die 'Touched package or service state without a valid local Caddy backup'
      fi
      [[ $(<"$root/caddy-version") == 2.6.2-1 && -z $(find "$TMPDIR" -mindepth 1 -print -quit) ]]
      continue
    fi
    if [[ $fault == http-* ]]; then
      case "$fault" in
        http-invalid-range) grep -Fq 'Invalid --http-port' "$scratch/output" ;;
        http-reserved|http-conflict-*) grep -Fq 'Internal HTTP port conflicts' "$scratch/output" ;;
        http-external-default) grep -Fq 'Internal HTTP port 8080 is occupied' "$scratch/output" ;;
        http-real-dual*) grep -Eq 'Internal HTTP port [0-9]+ is occupied' "$scratch/output" ;;
        *) grep -Fq 'Internal HTTP port 18081 is occupied' "$scratch/output" ;;
      esac
      if grep -Eq '^(apt |start |restart |reload |daemon-reload|enable |caddy validate|health)' "$scratch/events"; then
        die "Mutated package or service state despite rejecting $fault"
      fi
      [[ -z $(find "$TMPDIR" -mindepth 1 -print -quit) ]]
      continue
    fi
    if [[ $fault == apt-downgrade-fails ]]; then
      grep -Fq 'AuDesk rollback was incomplete.' "$scratch/output"
      grep -Fq 'Could not restore the previous Caddy package state.' "$scratch/output"
      if grep -Fxq 'AuDesk rollback completed.' "$scratch/output"; then die 'Reported a failed downgrade as restored'; fi
      [[ $(<"$root/caddy-version") == 2.10.0-1 ]]
      [[ -n $(find "$TMPDIR" -name caddy-version -print -quit) ]]
    elif ! grep -Fxq 'AuDesk rollback completed.' "$scratch/output"; then
      cat "$scratch/output" >&2
      die "Missing successful rollback for $fault"
    fi
    grep -Fxq 'restored nft' "$scratch/events"
    grep -Fxq 'restart audesk-gost.service' "$scratch/events"
    grep -Fxq 'restart audesk-server.service' "$scratch/events"
    [[ $(grep -Fxc 'daemon-reload' "$scratch/events") == 2 ]]
    if [[ $fault != apt-downgrade-fails ]]; then [[ -z $(find "$TMPDIR" -mindepth 1 -print -quit) ]]; fi
    if [[ $fault == apt-* ]]; then
      grep -Fxq 'apt install -y --no-install-recommends caddy' "$scratch/events"
      grep -Fxq 'caddy validate' "$scratch/events"
    fi
    if [[ $fault == apt-install ]]; then
      grep -Fxq 'apt remove --purge -y caddy' "$scratch/events"
      [[ ! -e $root/caddy-version ]]
    elif [[ $fault == apt-downgrade-cache || $fault == apt-downgrade-download ]]; then
      grep -Eq '^apt install -y --no-download --allow-downgrades .*/rollback/caddy-prev\.deb$' "$scratch/events"
      [[ $(<"$root/caddy-version") == 2.6.2-1 ]]
      if [[ $fault == apt-downgrade-cache ]]; then
        if grep -Fq 'apt download ' "$scratch/events"; then die 'Bypassed a verified cached Caddy package'; fi
      else
        grep -Fxq 'apt download caddy=2.6.2-1' "$scratch/events"
      fi
    fi
    if [[ $fault == health ]]; then
      [[ $(grep -Fxc health "$scratch/events") == 20 ]]
      grep -Fq 'Control plane did not become healthy' "$scratch/output"
    fi
    if [[ $fault == caddy ]]; then
      [[ $(grep -Fxc 'reload caddy.service' "$scratch/events") == 2 ]]
    fi
  done
)

(
  # Simulate installing an uninstalled package and skipping a supported Caddy binary.
  umask 077
  caddy() { cat "$tmp/version"; }
  caddy_package_version() { return 0; }
  previous_caddy_version=''
  ensure_packages() { [[ $* == gnupg ]]; }
  curl() { [[ $4 == https://dl.cloudsmith.io/public/caddy/stable/* ]]; }
  gpg() { cat; }
  mkdir() { [[ $* == *caddy* || $* == '-p /usr/share/keyrings /etc/apt/sources.list.d' ]]; }
  install() { [[ $* == *caddy-stable* ]]; }
  apt-get() {
    [[ $(umask) == 0022 ]]
    printf '%s\n' "$*" >> "$tmp/apt.log"
    if [[ $1 == install ]]; then printf 'v2.10.0\n' > "$tmp/version"; fi
  }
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
    render_caddy_site "$site" "$kind" "$port" 18081 > "$tmp/Caddyfile"
    grep -Fxq "$site {" "$tmp/Caddyfile"
    grep -Fq 'reverse_proxy 127.0.0.1:18081' "$tmp/Caddyfile"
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
render_caddy_site 'https://[2001:db8::1]:8443' ip 8443 18081 > "$site_dir/control-plane.caddy"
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
