package wg

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"audesk/protocol"
)

func TestDryRunWritesRestrictedPeerConfig(t *testing.T) {
	privateKey, publicKey, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := PublicKey(privateKey); err != nil || got != publicKey {
		t.Fatal("generated key does not round trip")
	}
	_, server, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	m := NewDryRun(dir)
	cfg := TunnelConfig{privateKey, server, "[2001:db8::10]:51820", "10.78.0.2/32", "10.78.0.1", protocol.DefaultWGMTU}
	if err := m.EnsureTunnel(cfg); err != nil {
		t.Fatal(err)
	}
	if err := m.EnsureFirewall(cfg.ServerIP, protocol.DefaultApolloHTTPPort); err != nil {
		t.Fatal(err)
	}
	tcp, udp, err := firewallPorts(cfg.ServerIP, protocol.DefaultApolloHTTPPort)
	if err != nil || !reflect.DeepEqual(tcp, []int{47984, 47989, 48010}) || !reflect.DeepEqual(udp, []int{47998, 47999, 48000}) {
		t.Fatal("invalid firewall port lists")
	}
	if err := m.EnsureFirewall(cfg.ServerIP, 47990); err == nil {
		t.Fatal("management port accepted")
	}
	file := filepath.Join(dir, "wg-audesk.conf")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"MTU = 1380", "Address = 10.78.0.2/32", "AllowedIPs = 10.78.0.1/32\n", "PersistentKeepalive = 25"} {
		if !strings.Contains(string(raw), value) {
			t.Fatalf("missing %s", value)
		}
	}
	if strings.Contains(string(raw), "DNS") || strings.Contains(string(raw), "0.0.0.0/0") {
		t.Fatal("unexpected default route or DNS")
	}
	cfg.Endpoint += "\nDNS = 192.0.2.53"
	if err := m.EnsureTunnel(cfg); err == nil {
		t.Fatal("accepted multiline endpoint")
	}
	if err := m.RemoveTunnel(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("sandbox config was not removed")
	}
}
