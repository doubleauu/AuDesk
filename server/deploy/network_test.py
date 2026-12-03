import ipaddress
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

import network


class OriginTests(unittest.TestCase):
    def setUp(self):
        temp = TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.gost = Path(temp.name) / "gost.json"

    def origin(self, *, mode="caddy", domain="", url="", port="", require_ip=False, relays=(), wg_port=51820):
        return network.public_origin(mode, domain, url, port, require_ip, relays, wg_port, self.gost)

    def test_dns_and_proxy(self):
        self.assertEqual(self.origin(domain="audesk.example.com"), ("https://audesk.example.com", "dns", 443))
        self.assertEqual(self.origin(domain="audesk.example.com", port="8443"),
                         ("https://audesk.example.com:8443", "dns", 8443))
        self.assertEqual(self.origin(url="https://audesk.example.com:8443"),
                         ("https://audesk.example.com:8443", "dns", 8443))
        self.assertEqual(self.origin(mode="proxy", domain="audesk.example.com"),
                         ("https://audesk.example.com", "proxy", 443))
        self.assertEqual(self.origin(mode="proxy", url="https://[2001:db8::1]:8443"),
                         ("https://[2001:db8::1]:8443", "proxy", 8443))

    def test_ip_format_and_automatic_preference(self):
        v4, v6 = map(ipaddress.ip_address, ("203.0.113.10", "2001:db8::1"))
        # Documentation addresses are classified as public only inside this formatting fixture.
        with patch.object(network, "is_public_ip", side_effect=lambda ip: ip in (v4, v6)):
            self.assertEqual(self.origin(relays=(v4, v6), require_ip=True), ("https://203.0.113.10", "ip", 443))
            self.assertEqual(self.origin(relays=(v6,), port="8443"), ("https://[2001:db8::1]:8443", "ip", 8443))
            self.assertEqual(self.origin(domain="203.0.113.10", port="8443"), ("https://203.0.113.10:8443", "ip", 8443))
            self.assertEqual(self.origin(domain="2001:0DB8:0:0::1", url="https://[2001:db8::1]:443"),
                             ("https://[2001:db8::1]", "ip", 443))
            self.assertEqual(self.origin(url="https://[2001:db8::1]:8443"), ("https://[2001:db8::1]:8443", "ip", 8443))

    def test_rejects_nonpublic_and_malformed_ips(self):
        for address in ("10.0.0.1", "127.0.0.1", "100.64.0.1", "169.254.0.1", "224.0.0.1", "0.0.0.0",
                        "203.0.113.10", "2001:db8::1", "::", "::1", "::ffff:203.0.113.10", "fc00::1",
                        "fe80::1", "ff02::1", "[fe80::1%eth0]", "203.0.113.256", "0203.0.113.10", "2001:db8:::1"):
            with self.subTest(address=address), self.assertRaises(ValueError):
                self.origin(domain=address)
        with self.assertRaisesRegex(ValueError, "No public IP"):
            self.origin(relays=(ipaddress.ip_address("203.0.113.10"),))

    def test_rejects_invalid_options(self):
        for port in ("0", "-1", "65536", "80", "8080", "18080", "51820", "48084", "48100", "47990"):
            with self.subTest(port=port), self.assertRaises(ValueError):
                self.origin(domain="audesk.example.com", port=port)
        for url in ("https://2001:db8::1", "https://[2001:db8::1]:", "https://[2001:db8::1]foo:8443",
                    "https://audesk.example.com:65536", "https://audesk.example.com/path", "https://audesk.example.com?",
                    "https://user@audesk.example.com", "http://audesk.example.com"):
            with self.subTest(url=url), self.assertRaises(ValueError):
                self.origin(url=url)
        with self.assertRaisesRegex(ValueError, "match the port"):
            self.origin(url="https://audesk.example.com:8443", port="8444")
        with self.assertRaisesRegex(ValueError, "match the Caddy host"):
            self.origin(domain="audesk.example.com", url="https://other.example.com")
        with self.assertRaisesRegex(ValueError, "requires a public IP"):
            self.origin(domain="audesk.example.com", require_ip=True)
        with self.assertRaisesRegex(ValueError, "WireGuard"):
            self.origin(domain="audesk.example.com", port="8443", wg_port=8443)
        self.gost.write_text('{"services":[{"addr":"[2001:db8::1]:8443"}]}', encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "existing GOST listener"):
            self.origin(domain="audesk.example.com", port="8443")


if __name__ == "__main__":
    unittest.main()
