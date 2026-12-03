package wg

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"audesk/protocol"
)

type PeerSpec struct {
	PublicKey string
	IP        string
}

type Controller interface {
	SyncPeers([]PeerSpec) error
	SetPeer(PeerSpec) error
	RemovePeer(string) error
	HandshakeStats() (map[string]time.Time, error)
}

type CLI struct{ iface string }

func NewCLI(iface string) (*CLI, error) {
	if runtime.GOOS != "linux" {
		return nil, errors.New("kernel WireGuard controller requires Linux")
	}
	if !regexp.MustCompile(`^[a-zA-Z0-9_-]{1,15}$`).MatchString(iface) {
		return nil, errors.New("invalid WireGuard interface")
	}
	return &CLI{iface: iface}, nil
}

func (c *CLI) run(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "wg", args...).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if stderr := strings.TrimSpace(string(exit.Stderr)); stderr != "" {
				return "", fmt.Errorf("wg %s on %s: %w: %s", args[0], c.iface, err, stderr)
			}
		}
		return "", fmt.Errorf("wg %s on %s: %w", args[0], c.iface, err)
	}
	return string(out), nil
}

func validatePeer(p PeerSpec) error {
	ip, err := netip.ParseAddr(p.IP)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
		return errors.New("invalid WireGuard peer IP")
	}
	return protocol.ValidateWGPublicKey(p.PublicKey)
}

func (c *CLI) SetPeer(p PeerSpec) error {
	if err := validatePeer(p); err != nil {
		return err
	}
	_, err := c.run("set", c.iface, "peer", p.PublicKey, "allowed-ips", p.IP+"/32")
	return err
}

func (c *CLI) RemovePeer(key string) error {
	if err := protocol.ValidateWGPublicKey(key); err != nil {
		return err
	}
	_, err := c.run("set", c.iface, "peer", key, "remove")
	return err
}

func (c *CLI) SyncPeers(peers []PeerSpec) error {
	want := make(map[string]string, len(peers))
	for _, p := range peers {
		if err := validatePeer(p); err != nil {
			return err
		}
		want[p.PublicKey] = p.IP + "/32"
	}
	out, err := c.run("show", c.iface, "allowed-ips")
	if err != nil {
		return err
	}
	args := []string{"set", c.iface}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		key := fields[0]
		if allowed, exists := want[key]; !exists {
			args = append(args, "peer", key, "remove")
		} else if len(fields) == 2 && fields[1] == allowed {
			delete(want, key)
		}
	}
	for key, ip := range want {
		args = append(args, "peer", key, "allowed-ips", ip)
	}
	if len(args) == 2 {
		return nil
	}
	_, err = c.run(args...)
	return err
}

func (c *CLI) PublicKey() (string, error) {
	out, err := c.run("show", c.iface, "public-key")
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(out)
	return key, protocol.ValidateWGPublicKey(key)
}

func (c *CLI) HandshakeStats() (map[string]time.Time, error) {
	out, err := c.run("show", c.iface, "latest-handshakes")
	if err != nil {
		return nil, err
	}
	return parseHandshakes(out)
}

func parseHandshakes(out string) (map[string]time.Time, error) {
	stats := make(map[string]time.Time)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 || protocol.ValidateWGPublicKey(fields[0]) != nil {
			return nil, errors.New("invalid wg latest-handshakes output")
		}
		ts, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || ts < 0 {
			return nil, errors.New("invalid WireGuard handshake time")
		}
		if ts != 0 {
			stats[fields[0]] = time.Unix(ts, 0)
		}
	}
	return stats, nil
}

type Memory struct {
	mu    sync.Mutex
	peers map[string]PeerSpec
}

func (m *Memory) SyncPeers(peers []PeerSpec) error {
	candidate := make(map[string]PeerSpec, len(peers))
	for _, p := range peers {
		if err := validatePeer(p); err != nil {
			return err
		}
		candidate[p.PublicKey] = p
	}
	m.mu.Lock()
	m.peers = candidate
	m.mu.Unlock()
	return nil
}

func (m *Memory) SetPeer(p PeerSpec) error {
	if err := validatePeer(p); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.peers == nil {
		m.peers = make(map[string]PeerSpec)
	}
	m.peers[p.PublicKey] = p
	return nil
}

func (m *Memory) RemovePeer(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.peers, key)
	return nil
}

func (m *Memory) HandshakeStats() (map[string]time.Time, error) {
	return map[string]time.Time{}, nil
}

func (m *Memory) Peers() []PeerSpec {
	m.mu.Lock()
	defer m.mu.Unlock()
	peers := make([]PeerSpec, 0, len(m.peers))
	for _, p := range m.peers {
		peers = append(peers, p)
	}
	return peers
}
