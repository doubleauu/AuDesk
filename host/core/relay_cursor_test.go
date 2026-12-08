package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	hostwg "audesk/host/wg"
	"audesk/protocol"
)

type stubTunnelManager struct {
	mu     sync.Mutex
	status hostwg.TunnelStatus
}

func (m *stubTunnelManager) SetStatus(st hostwg.TunnelStatus) {
	m.mu.Lock()
	m.status = st
	m.mu.Unlock()
}

func (m *stubTunnelManager) EnsureTunnel(hostwg.TunnelConfig) error { return nil }
func (m *stubTunnelManager) RemoveTunnel() error                    { return nil }
func (m *stubTunnelManager) EnsureFirewall(string, int) error       { return nil }
func (m *stubTunnelManager) RemoveFirewall() error                  { return nil }
func (m *stubTunnelManager) Status() hostwg.TunnelStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

type stubRelayVerifier struct {
	mu      sync.Mutex
	allowed bool
	sessID  string
}

func (v *stubRelayVerifier) Set(allowed bool, sessID string) {
	v.mu.Lock()
	v.allowed = allowed
	v.sessID = sessID
	v.mu.Unlock()
}

func (v *stubRelayVerifier) VerifyRelaySession(_ context.Context, check RelaySessionCheck, wgConnected bool) RelaySessionDecision {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.allowed || !wgConnected || !protocol.IsRelayRoute(check.Route) {
		return RelaySessionDecision{}
	}
	return RelaySessionDecision{Verified: true, HostSessionID: v.sessID, Mode: "test"}
}

func writeTestHostConfig(t *testing.T, serverURL, hostID, token string) string {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, DefaultConfigFileName)
	priv, pub, err := hostwg.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	_, srvPub, err := hostwg.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cfg := HostConfig{
		ServerURL:         serverURL,
		HostID:            hostID,
		HostName:          "TestHost",
		HostToken:         token,
		ApolloCertSHA256:  strings.Repeat("ab", 32),
		ApolloHTTPPort:    protocol.DefaultApolloHTTPPort,
		WGPrivateKey:      priv,
		WGPublicKey:       pub,
		WGServerPublicKey: srvPub,
		WGEndpointIPv4:    "198.51.100.1:51820",
		WGAssignedIP:      "10.200.0.2/32",
		WGServerIP:        "10.200.0.1",
		WGMTU:             1280,
		WGEndpointFamily:  "ipv4",
	}
	if err := SaveConfig(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	return cfgPath
}

func TestRelayCursorHostLifecyclePureRelayAndSharedHub(t *testing.T) {
	hostID := "0123456789abcdef"
	token := "host_secret_token_0123456789"
	clientFP := strings.Repeat("cd", 32)
	intentID := "1122334455667788"
	serverEpoch := "aabbccddeeff0011"

	var mu sync.Mutex
	var statusHeaders []string
	var demand *protocol.RelayCursorDemand
	var producerReqs []protocol.RelayCursorProducerRequest
	var statusCalls atomic.Int32
	leaseMS := int64(4000)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(protocol.HealthResponse{Status: "ok"})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v2/hosts/"+hostID+"/lan":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/hosts/"+hostID+"/status":
			statusCalls.Add(1)
			mu.Lock()
			statusHeaders = append(statusHeaders, r.Header.Get(protocol.HeaderRelayCursorCap))
			d := demand
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(protocol.HostStatusResponse{
				WGConnected: true, // Server reports recent handshake even when local tunnel is down!
				RelayCursor: d,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v2/hosts/"+hostID+"/cursor/producer":
			var req protocol.RelayCursorProducerRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			mu.Lock()
			producerReqs = append(producerReqs, req)
			var intents []protocol.RelayCursorIntent
			if demand != nil {
				intents = demand.Intents
			}
			curLease := leaseMS
			if len(req.Grants) == 0 {
				curLease = 0
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(protocol.RelayCursorProducerResponse{
				ServerEpoch: serverEpoch,
				LeaseMS:     curLease,
				Intents:     intents,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	hub := NewCursorHub()
	verifier := &stubRelayVerifier{}
	tunnel := &stubTunnelManager{}
	// Local tunnel starts STOPPED (Running=false, Connected=false) even though server says WGConnected=true.
	cfgPath := writeTestHostConfig(t, srv.URL, hostID, token)
	agent, err := NewAgent(AgentOptions{
		TunnelManager:          tunnel,
		ConfigPath:             cfgPath,
		LANProbePort:           49217,
		AllowHTTPForTest:       true,
		EnableP2P:              false, // Pure relay: P2P disabled!
		CursorSource:           hub,
		RelaySessionVerifier:   verifier,
		RelayCursorMinInterval: 30 * time.Millisecond,
		RelayCursorKeepalive:   150 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	agent.Start()
	defer agent.Stop()

	// Wait for initial /status with capability header and confirm zero demand -> zero sampling.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && statusCalls.Load() == 0 {
		time.Sleep(15 * time.Millisecond)
	}
	if statusCalls.Load() == 0 {
		t.Fatal("host did not call GET /status")
	}
	mu.Lock()
	if len(statusHeaders) == 0 || statusHeaders[0] != "1" {
		t.Fatalf("missing X-Audesk-Relay-Cursor header on /status: %v", statusHeaders)
	}
	if len(producerReqs) != 0 {
		t.Fatalf("unexpected producer PUT without demand: %d", len(producerReqs))
	}
	mu.Unlock()
	if active, _ := hub.CursorDemand(); active {
		t.Fatal("CursorHub should have zero demand when idle")
	}

	// Enable verifier while local WG tunnel is STOPPED -> MUST REJECT even though serverWG.WGConnected == true!
	verifier.Set(true, "sess-relay-1")
	mu.Lock()
	demand = &protocol.RelayCursorDemand{
		ServerEpoch: serverEpoch,
		Intents: []protocol.RelayCursorIntent{{
			IntentID:         intentID,
			ClientCertSHA256: clientFP,
			StreamID:         "stream_0123456789abcd",
			Route:            "relay_ipv4",
			RemainingMS:      15000,
		}},
	}
	mu.Unlock()
	agent.notifyRelayCursorDemand(*demand)
	time.Sleep(120 * time.Millisecond)
	mu.Lock()
	if len(producerReqs) != 0 {
		t.Fatalf("stopped local WG tunnel must not grant relay cursor, got %d PUTs", len(producerReqs))
	}
	mu.Unlock()
	if active, _ := hub.CursorDemand(); active {
		t.Fatal("stopped local WG tunnel must not subscribe to CursorHub")
	}

	// Start 3-shot wakeup while verifier is temporarily not ready (simulates shot 1 arriving before Apollo media ports),
	// then bring local WG + verifier online BEFORE shot 2 fires -> shot 2 MUST still run and activate relay cursor!
	verifier.Set(false, "")
	tunnel.SetStatus(hostwg.TunnelStatus{Running: true, Connected: true})
	agent.NotifyStreamActivity()
	// Wait until shot 1 runs and fails verification (demand seen on /status, RelayCursor stripped from Snapshot).
	callsBeforeShot1 := statusCalls.Load()
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && statusCalls.Load() == callsBeforeShot1 {
		time.Sleep(20 * time.Millisecond)
	}
	if agent.Snapshot().ServerWireGuard.RelayCursor != nil {
		t.Fatal("RelayCursor metadata must be stripped from ServerWireGuard snapshot before IPC exposure")
	}
	// Now verifier becomes ready -> remaining wakeup shots must activate without waiting 30s!
	verifier.Set(true, "sess-relay-1")

	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if active, _ := hub.CursorDemand(); active {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if active, _ := hub.CursorDemand(); !active {
		t.Fatal("Relay cursor publisher did not subscribe to CursorHub on remaining wakeup shot")
	}

	// Simulate tray sampler emitting a hand cursor (32649) on shared hub.
	gen := hub.BeginCursorSampling()
	if gen == 0 {
		t.Fatal("BeginCursorSampling returned 0 with active relay subscriber")
	}
	if !hub.ReportCursor(gen, protocol.CursorState{Visible: true, ShapeID: 32649}) {
		t.Fatal("ReportCursor failed")
	}

	// Also attach a concurrent P2P subscriber on the same shared hub!
	p2pCh, p2pUnsub := hub.SubscribeCursor()
	defer p2pUnsub()
	p2pSnap := <-p2pCh
	if p2pSnap.ShapeID != 32649 {
		t.Fatalf("shared hub P2P subscriber got shape %d, want 32649", p2pSnap.ShapeID)
	}

	// Wait for host to push shape 32649 to VPS.
	foundHand := false
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !foundHand {
		mu.Lock()
		for _, r := range producerReqs {
			if r.Snapshot != nil && r.Snapshot.ShapeID == 32649 {
				foundHand = true
				break
			}
		}
		mu.Unlock()
		if !foundHand {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if !foundHand {
		t.Fatal("host never published hand cursor snapshot (32649) to relay producer endpoint")
	}
	mu.Lock()
	if len(producerReqs) < 2 || producerReqs[0].Snapshot != nil {
		t.Fatalf("first producer PUT must be confirm-only (snapshot=nil), got %+v", producerReqs[0])
	}
	mu.Unlock()

	// Revoke local session -> on next keepalive host sends clearing PUT (grants=[]) and unsubscribes from hub.
	verifier.Set(false, "")
	cleared := false
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !cleared {
		mu.Lock()
		if len(producerReqs) > 0 && len(producerReqs[len(producerReqs)-1].Grants) == 0 {
			cleared = true
		}
		mu.Unlock()
		if !cleared {
			time.Sleep(25 * time.Millisecond)
		}
	}
	if !cleared {
		t.Fatal("host did not send clearing PUT when local session ended")
	}
	// Shared hub must STILL remain active because P2P subscriber is still attached!
	if active, _ := hub.CursorDemand(); !active {
		t.Fatal("shared hub dropped demand while P2P subscriber remained attached")
	}
	// Closing P2P subscriber drops demand to false.
	p2pUnsub()
	if active, _ := hub.CursorDemand(); active {
		t.Fatal("shared hub did not drop demand after all subscribers unsubscribed")
	}
}

func TestRelayCursorMidStreamToggleDiscoveredWithoutNewHookEvent(t *testing.T) {
	testRelayDiscovery(t, false)
}

func TestRelayCursorHookBeforeMediaPorts(t *testing.T) {
	testRelayDiscovery(t, true)
}

func testRelayDiscovery(t *testing.T, earlyHook bool) {
	hostID := "0123456789abcdef"
	token := "host_secret_token_0123456789"
	clientFP := strings.Repeat("cd", 32)
	intentID := "9988776655443322"
	serverEpoch := "1122334455667788"

	var mu sync.Mutex
	var demand *protocol.RelayCursorDemand
	var streamActive atomic.Bool
	streamActive.Store(!earlyHook)
	var statusCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(protocol.HealthResponse{Status: "ok"})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v2/hosts/"+hostID+"/lan":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/hosts/"+hostID+"/status":
			statusCalls.Add(1)
			mu.Lock()
			d := demand
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(protocol.HostStatusResponse{
				WGConnected: true,
				RelayCursor: d,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v2/hosts/"+hostID+"/cursor/producer":
			var req protocol.RelayCursorProducerRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			mu.Lock()
			var intents []protocol.RelayCursorIntent
			if demand != nil {
				intents = demand.Intents
			}
			lease := int64(4000)
			if len(req.Grants) == 0 {
				lease = 0
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(protocol.RelayCursorProducerResponse{
				ServerEpoch: serverEpoch,
				LeaseMS:     lease,
				Intents:     intents,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	hub := NewCursorHub()
	verifier := &stubRelayVerifier{}
	verifier.Set(true, "sess-midstream-1")
	tunnel := &stubTunnelManager{}
	tunnel.SetStatus(hostwg.TunnelStatus{Running: true, Connected: true})

	cfgPath := writeTestHostConfig(t, srv.URL, hostID, token)
	agent, err := NewAgent(AgentOptions{
		TunnelManager:                 tunnel,
		ConfigPath:                    cfgPath,
		LANProbePort:                  49218,
		AllowHTTPForTest:              true,
		EnableP2P:                     false,
		CursorSource:                  hub,
		RelaySessionVerifier:          verifier,
		ProbeLocalStreamActive:        streamActive.Load,
		RelayCursorMinInterval:        30 * time.Millisecond,
		RelayCursorKeepalive:          150 * time.Millisecond,
		RelayCursorActivePollInterval: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	agent.Start()
	defer agent.Stop()

	// Let the initial startup 3-shot window finish while soft cursor is still OFF (demand == nil).
	time.Sleep(600 * time.Millisecond)
	if active, _ := hub.CursorDemand(); active {
		t.Fatal("CursorHub should remain idle while user has soft cursor OFF")
	}

	if earlyHook {
		before := statusCalls.Load()
		agent.NotifyStreamActivity()
		time.Sleep(700 * time.Millisecond)
		if statusCalls.Load() != before {
			t.Fatal("inactive local recheck triggered HTTP status discovery")
		}
		streamActive.Store(true)
	}
	// No further hook after media ports become available.
	mu.Lock()
	demand = &protocol.RelayCursorDemand{
		ServerEpoch: serverEpoch,
		Intents: []protocol.RelayCursorIntent{{
			IntentID:         intentID,
			ClientCertSHA256: clientFP,
			StreamID:         "stream_mid_0123456789",
			Route:            "relay_ipv4",
			RemainingMS:      15000,
		}},
	}
	mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if active, _ := hub.CursorDemand(); active {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if active, _ := hub.CursorDemand(); !active {
		t.Fatal("mid-stream soft cursor toggle was not discovered by active-stream fast poll")
	}
}

func TestAgentProbeLocalStreamActiveCoalescedAndInvalidated(t *testing.T) {
	var probeCalls atomic.Int32
	var active atomic.Bool
	active.Store(true)

	cfgPath := writeTestHostConfig(t, "http://127.0.0.1:1", "0123456789abcdef", "host_secret_token_0123456789")
	agent, err := NewAgent(AgentOptions{
		TunnelManager:    &stubTunnelManager{},
		ConfigPath:       cfgPath,
		LANProbePort:     49219,
		AllowHTTPForTest: true,
		ProbeLocalStreamActive: func() bool {
			probeCalls.Add(1)
			return active.Load()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Stop()

	// Multiple rapid probes within the short 500ms window must coalesce to a single underlying call.
	for i := 0; i < 5; i++ {
		if !agent.probeLocalStreamActive() {
			t.Fatal("expected active stream")
		}
	}
	if got := probeCalls.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced probe call, got %d", got)
	}

	// NotifyStreamActivity() must invalidate the cache immediately and signal lanStreamChange.
	active.Store(false)
	agent.NotifyStreamActivity()
	select {
	case <-agent.lanStreamChange:
	default:
		t.Fatal("NotifyStreamActivity did not signal lanStreamChange")
	}
	if agent.probeLocalStreamActive() {
		t.Fatal("cache was not invalidated after NotifyStreamActivity")
	}
	if got := probeCalls.Load(); got != 2 {
		t.Fatalf("expected 2nd probe call after invalidation, got %d", got)
	}
}
