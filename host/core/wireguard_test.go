package core

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"audesk/host/wg"
	"audesk/protocol"
)

const (
	testWGv4 = "203.0.113.2:3479"
	testWGv6 = "[2001:db8::2]:3479"
)

type trackingTunnel struct {
	mu          sync.Mutex
	config      wg.TunnelConfig
	status      wg.TunnelStatus
	rebuilds    int
	ensureCalls int
}

func (m *trackingTunnel) EnsureTunnel(config wg.TunnelConfig) error {
	if _, err := wg.RenderConfig(config); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureCalls++
	if config != m.config {
		m.config = config
		m.rebuilds++
		m.status = wg.TunnelStatus{Running: true, Connected: true, Endpoint: config.Endpoint, LastHandshake: time.Now().Unix()}
	}
	return nil
}

func (m *trackingTunnel) RemoveTunnel() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.config, m.status = wg.TunnelConfig{}, wg.TunnelStatus{}
	return nil
}

func (m *trackingTunnel) Status() wg.TunnelStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *trackingTunnel) counts() (ensures, rebuilds int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ensureCalls, m.rebuilds
}

func (*trackingTunnel) EnsureFirewall(string, int) error { return nil }
func (*trackingTunnel) RemoveFirewall() error            { return nil }

type firewallFailureTunnel struct {
	*trackingTunnel
	firewallErr  error
	removeErr    error
	leaveRunning bool
	removals     atomic.Int32
}

func (m *firewallFailureTunnel) EnsureFirewall(string, int) error { return m.firewallErr }

func (m *firewallFailureTunnel) RemoveTunnel() error {
	m.removals.Add(1)
	if m.leaveRunning {
		return m.removeErr
	}
	return m.trackingTunnel.RemoveTunnel()
}

func TestApplyTunnelWithdrawsCandidateOnFirewallFailure(t *testing.T) {
	firewallErr := errors.New("test firewall policy unavailable")
	stopErr := errors.New("test tunnel stop failed")
	for _, scenario := range []struct {
		name         string
		leaveRunning bool
		stopErr      error
	}{
		{name: "stopped"},
		{name: "stop failed", leaveRunning: true, stopErr: stopErr},
		{name: "stop claimed success", leaveRunning: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			a, cfg, tracking := newEndpointTestAgent(t, "http://localhost")
			tunnel := &firewallFailureTunnel{trackingTunnel: tracking, firewallErr: firewallErr, removeErr: scenario.stopErr, leaveRunning: scenario.leaveRunning}
			a.tunnel = tunnel
			status, err := a.applyTunnel(cfg.tunnelConfig("auto"), cfg.ApolloHTTPPort)
			if !errors.Is(err, firewallErr) || scenario.stopErr != nil && !errors.Is(err, scenario.stopErr) {
				t.Fatalf("missing firewall or stop error: %v", err)
			}
			if scenario.leaveRunning && !strings.Contains(err.Error(), "still running") {
				t.Fatalf("missing failed stop verification: %v", err)
			}
			if tunnel.removals.Load() != 1 || tunnel.Status().Running != scenario.leaveRunning {
				t.Fatal("unexpected candidate tunnel state")
			}
			if status.Running || status.Connected || status.Error == "" || a.Snapshot().WireGuard != status {
				t.Fatalf("firewall failure published a ready or stale status: %+v", status)
			}
		})
	}
}

func TestWireGuardRecoveryWithdrawsTunnelOnFirewallFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"status":"ok","wg_connected":true}`)
	}))
	defer server.Close()
	a, cfg, tracking := newEndpointTestAgent(t, server.URL)
	// Simulate a tunnel that was running before the worker tried to revalidate policy.
	if err := tracking.EnsureTunnel(cfg.tunnelConfig("auto")); err != nil {
		t.Fatal(err)
	}
	tunnel := &firewallFailureTunnel{trackingTunnel: tracking, firewallErr: errors.New("test firewall policy unavailable")}
	a.tunnel = tunnel
	a.Start()
	defer a.Stop()
	waitForEndpoints(t, 4*time.Second, func() bool {
		return a.Snapshot().ServerWireGuard.WGConnected
	})
	status := a.Snapshot().WireGuard
	if tunnel.removals.Load() != 1 || tunnel.Status().Running || status.Running || status.Connected ||
		!strings.Contains(status.Error, tunnel.firewallErr.Error()) {
		t.Fatalf("worker kept an unsafe candidate or lost its firewall error: %+v", status)
	}
}

func newEndpointTestAgent(t *testing.T, url string) (*Agent, HostConfig, *trackingTunnel) {
	t.Helper()
	cfg := DefaultHostConfig()
	cfg.ServerURL, cfg.HostID, cfg.HostToken = url, "0123456789abcdef", strings.Repeat("a", 43)
	cfg.WGAssignedIP, cfg.WGServerIP = "10.78.0.2/32", "10.78.0.1"
	cfg.WGEndpointIPv4, cfg.RelayIPv4 = testWGv4, "203.0.113.2"
	var err error
	cfg.WGPrivateKey, cfg.WGPublicKey, err = wg.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	_, cfg.WGServerPublicKey, err = wg.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		t.Fatal(err)
	}
	port := probe.LocalAddr().(*net.UDPAddr).Port
	probe.Close()
	tunnel := new(trackingTunnel)
	a, err := NewAgent(AgentOptions{ConfigPath: path, TunnelManager: tunnel, LANProbePort: port})
	if err != nil {
		t.Fatal(err)
	}
	return a, cfg, tunnel
}

func waitForEndpoints(t *testing.T, timeout time.Duration, done func() bool) {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for !done() {
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatal("timed out waiting for the WireGuard worker")
		}
	}
}

func TestWireGuardWorkerSynchronizesEndpoints(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "dual stack"
		if legacy {
			name = "legacy server"
		}
		t.Run(name, func(t *testing.T) {
			remote := protocol.HostStatusResponse{WGConnected: true}
			if !legacy {
				// The IPv4 port changes as IPv6 comes up. The healthy tunnel should keep using its old port.
				remote.WGEndpointIPv4, remote.WGEndpointIPv6 = "203.0.113.2:3480", testWGv6
				remote.RelayIPv4, remote.RelayIPv6 = "203.0.113.2", "2001:db8::2"
				remote.RelayPortOffset, remote.WGMTU = protocol.PortSlotStride, 1400
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/healthz":
					_, _ = io.WriteString(w, `{"status":"ok"}`)
				case "/api/v2/hosts/0123456789abcdef/status":
					_ = json.NewEncoder(w).Encode(remote)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			a, initial, tunnel := newEndpointTestAgent(t, server.URL)
			defer a.Stop()
			version := a.Snapshot().ConfigVersion
			a.Start()
			waitForEndpoints(t, 4*time.Second, func() bool { return a.Snapshot().ServerWireGuard.WGConnected })
			snapshot := a.Snapshot()
			onDisk, err := LoadConfig(a.opts.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			if legacy {
				if onDisk != initial || snapshot.Config != initial.Public() || snapshot.ConfigVersion != version {
					t.Fatal("legacy response changed saved endpoints")
				}
				return
			}
			expected := initial
			expected.WGEndpointIPv4, expected.WGEndpointIPv6 = remote.WGEndpointIPv4, remote.WGEndpointIPv6
			expected.RelayIPv6, expected.RelayPortOffset, expected.WGMTU = remote.RelayIPv6, remote.RelayPortOffset, remote.WGMTU
			if onDisk != expected || snapshot.Config != expected.Public() || snapshot.ConfigVersion != version+1 ||
				!snapshot.ServerOnline || !snapshot.WireGuard.Connected || snapshot.WireGuard.Endpoint != testWGv4 {
				t.Fatal("first status poll did not sync endpoints while preserving health")
			}
			waitForEndpoints(t, 12*time.Second, func() bool { calls, _ := tunnel.counts(); return calls >= 2 })
			if _, rebuilds := tunnel.counts(); rebuilds != 1 || tunnel.Status().Endpoint != testWGv4 {
				t.Fatal("the next worker tick replaced a healthy tunnel")
			}
			if _, err := a.Reconnect("ipv6"); err != nil {
				t.Fatal(err)
			}
			if tunnel.Status().Endpoint != testWGv6 || a.Config().WGEndpointFamily != "ipv6" {
				t.Fatal("reconnect did not use the refreshed IPv6 endpoint")
			}
		})
	}
}

type endpointTransport func(*http.Request) (*http.Response, error)

func (f endpointTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type endpointResponseBody struct {
	io.Reader
	close func()
}

func (b endpointResponseBody) Close() error { b.close(); return nil }

func TestEndpointSyncDoesNotBlockForegroundConfigWrites(t *testing.T) {
	a, _, _ := newEndpointTestAgent(t, "http://localhost")
	statusClosing, canceled := make(chan struct{}), make(chan struct{})
	remote := `{"wg_connected":true,"wg_endpoint_ipv6":"[2001:db8::2]:3479","relay_ipv6":"2001:db8::2"}`
	var first atomic.Bool
	a.httpClient.Transport = endpointTransport(func(r *http.Request) (*http.Response, error) {
		var body io.ReadCloser = io.NopCloser(strings.NewReader(`{"status":"ok"}`))
		if strings.HasSuffix(r.URL.Path, "/status") {
			body = io.NopCloser(strings.NewReader(remote))
			if first.CompareAndSwap(false, true) {
				body = endpointResponseBody{Reader: strings.NewReader(remote), close: func() {
					close(statusClosing)
					<-r.Context().Done() // Reconnect holds cfgWriteMu and waits for wgLoop at this point.
					close(canceled)
				}}
			}
		}
		return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
	})
	a.Start()
	select {
	case <-statusClosing:
	case <-time.After(3 * time.Second):
		a.Stop()
		t.Fatal("worker never fetched status")
	}
	reconnected := make(chan error, 1)
	go func() { _, err := a.Reconnect("ipv4"); reconnected <- err }()
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("reconnect did not cancel the worker")
	}
	updated := make(chan error, 1)
	go func() { _, err := a.UpdateSettings("test-adapter", false, false, 7); updated <- err }()
	for _, result := range []chan error{reconnected, updated} {
		select {
		case err := <-result:
			if err != nil {
				a.Stop()
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("a foreground configuration write deadlocked")
		}
	}
	defer a.Stop()
	// A settings write can win TryLock on restart. Re-run the next sync here to verify it merges
	// from the latest configuration regardless of the order the foreground writes took.
	var response protocol.HostStatusResponse
	if err := json.Unmarshal([]byte(remote), &response); err != nil {
		t.Fatal(err)
	}
	waitForEndpoints(t, 3*time.Second, func() bool {
		return a.syncEndpoints(t.Context(), a.Config(), response).WGEndpointIPv6 == testWGv6
	})
	onDisk, err := LoadConfig(a.opts.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if onDisk != a.Config() || onDisk.WlanAlias != "test-adapter" || onDisk.AutoLockDelaySec != 7 ||
		onDisk.WGEndpointIPv4 != "" || onDisk.WGEndpointFamily != "auto" {
		t.Fatal("the persisted config lost a foreground setting or retained a retired endpoint")
	}
}

func TestEndpointSyncRejectsMalformedAssignment(t *testing.T) {
	a, initial, _ := newEndpointTestAgent(t, "http://localhost")
	defer a.Stop()
	for _, invalid := range []protocol.HostStatusResponse{
		{WGEndpointIPv6: "2001:db8::2:3479"},
		{WGEndpointIPv6: "203.0.113.2:3479"},
		{WGEndpointIPv6: "[::ffff:203.0.113.2]:3479"},
		{WGEndpointIPv6: "[2001:db8::2]:0"},
		{WGEndpointIPv6: testWGv6, RelayIPv6: "203.0.113.2"},
		{WGEndpointIPv6: testWGv6, RelayPortOffset: -100},
		{WGEndpointIPv6: testWGv6, RelayPortOffset: 1},
		{WGEndpointIPv6: testWGv6, RelayPortOffset: 65000},
		{WGEndpointIPv6: testWGv6, WGMTU: -1},
		{WGEndpointIPv6: testWGv6, WGMTU: 65536},
	} {
		if got := a.syncEndpoints(t.Context(), initial, invalid); got != initial || a.Config() != initial ||
			a.Snapshot().ConfigVersion != 1 {
			t.Fatalf("invalid status response changed config: %+v", invalid)
		}
	}
}
