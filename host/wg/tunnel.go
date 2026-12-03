package wg

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sync"

	"audesk/protocol"
	"golang.org/x/crypto/curve25519"
)

const TunnelName = "wg-audesk"

type Manager interface {
	EnsureTunnel(TunnelConfig) error
	RemoveTunnel() error
	Status() TunnelStatus
	EnsureFirewall(wgServerIP string, apolloHTTPPort int) error
	RemoveFirewall() error
}

type TunnelConfig struct {
	PrivateKey      string
	ServerPublicKey string
	Endpoint        string
	AssignedIP      string
	ServerIP        string
	MTU             int
}

type TunnelStatus struct {
	Running       bool   `json:"running"`
	Connected     bool   `json:"connected"`
	LastHandshake int64  `json:"last_handshake,omitempty"`
	RxBytes       uint64 `json:"rx_bytes"`
	TxBytes       uint64 `json:"tx_bytes"`
	Endpoint      string `json:"endpoint,omitempty"`
	Error         string `json:"error,omitempty"`
}

func GenerateKeyPair() (privateKey, publicKey string, err error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return "", "", err
	}
	key[0] &= 248
	key[31] = (key[31] & 127) | 64
	privateKey = base64.StdEncoding.EncodeToString(key)
	publicKey, err = PublicKey(privateKey)
	return
}

func PublicKey(privateKey string) (string, error) {
	if protocol.ValidateWGPublicKey(privateKey) != nil {
		return "", errors.New("invalid local WireGuard private key")
	}
	key, _ := base64.StdEncoding.DecodeString(privateKey)
	pub, err := curve25519.X25519(key, curve25519.Basepoint)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(pub), nil
}

func ParseEndpoint(raw string) (netip.AddrPort, error) {
	endpoint, err := netip.ParseAddrPort(raw)
	addr := endpoint.Addr()
	if err != nil || endpoint.Port() == 0 || addr.Is4In6() || addr.Zone() != "" ||
		(!addr.IsGlobalUnicast() && !addr.IsLoopback()) {
		return netip.AddrPort{}, errors.New("invalid WireGuard endpoint")
	}
	return endpoint, nil
}

func ValidMTU(mtu int) bool {
	return mtu >= 1280 && mtu <= 65535
}

func RenderConfig(cfg TunnelConfig) ([]byte, error) {
	if _, err := PublicKey(cfg.PrivateKey); err != nil {
		return nil, err
	}
	if err := protocol.ValidateWGPublicKey(cfg.ServerPublicKey); err != nil {
		return nil, err
	}
	assigned, err := netip.ParsePrefix(cfg.AssignedIP)
	if err != nil || !assigned.Addr().Is4() || !assigned.Addr().IsGlobalUnicast() || assigned.Bits() != 32 {
		return nil, errors.New("invalid WireGuard assigned IP")
	}
	server, err := netip.ParseAddr(cfg.ServerIP)
	if err != nil || !server.Is4() || !server.IsGlobalUnicast() || server == assigned.Addr() {
		return nil, errors.New("invalid WireGuard server IP")
	}
	endpoint, err := ParseEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	if !ValidMTU(cfg.MTU) {
		return nil, errors.New("unsupported WireGuard MTU")
	}
	return fmt.Appendf(nil, "[Interface]\nPrivateKey = %s\nAddress = %s\nMTU = %d\n\n[Peer]\nPublicKey = %s\nEndpoint = %s\nAllowedIPs = %s/32\nPersistentKeepalive = 25\n",
		cfg.PrivateKey, assigned, cfg.MTU, cfg.ServerPublicKey, endpoint, server), nil
}

func firewallPorts(serverIP string, httpPort int) (tcp, udp []int, err error) {
	ip, err := netip.ParseAddr(serverIP)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
		return nil, nil, errors.New("invalid WireGuard firewall source")
	}
	ports, err := protocol.ApolloPorts(httpPort)
	if err != nil {
		return nil, nil, err
	}
	for _, port := range ports {
		if port.Network == "tcp" {
			tcp = append(tcp, port.Port)
		} else {
			udp = append(udp, port.Port)
		}
	}
	return tcp, udp, nil
}

func writeTunnel(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".wg-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

type DryRun struct {
	path   string
	mu     sync.Mutex
	status TunnelStatus
}

func NewDryRun(secretsDir string) *DryRun {
	return &DryRun{path: filepath.Join(secretsDir, TunnelName+".conf")}
}

func (d *DryRun) EnsureTunnel(cfg TunnelConfig) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	data, err := RenderConfig(cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(d.path), 0700); err != nil {
		return err
	}
	if existing, err := os.ReadFile(d.path); err != nil || string(existing) != string(data) {
		if err := writeTunnel(d.path, data); err != nil {
			return err
		}
	}
	d.status = TunnelStatus{Running: true, Endpoint: cfg.Endpoint}
	return nil
}

func (d *DryRun) RemoveTunnel() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.status = TunnelStatus{}
	err := os.Remove(d.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (d *DryRun) Status() TunnelStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.status
}

func (d *DryRun) EnsureFirewall(ip string, port int) error {
	_, _, err := firewallPorts(ip, port)
	return err
}

func (*DryRun) RemoveFirewall() error { return nil }
