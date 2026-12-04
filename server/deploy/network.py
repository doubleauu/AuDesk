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
