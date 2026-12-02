package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"audesk/protocol"
	"audesk/server/api"
	"audesk/server/relay"
	"audesk/server/store"
	"audesk/server/stun"
	"audesk/transport"

	"github.com/quic-go/quic-go"
)

func TestHostAgentEnrollPairAndRelayBridge(t *testing.T) {
	st, err := store.Open(t.TempDir(), "host-agent-test-enroll-token-1234")
	if err != nil {
		t.Fatal(err)
	}
	stunSrv, err := stun.Start(0)
	if err != nil {
		t.Fatal(err)
	}
	defer stunSrv.Close()
	relSrv, err := relay.Start(0, 16)
	if err != nil {
		t.Fatal(err)
	}
	defer relSrv.Close()

	defer st.Close()
	apiSrv := api.NewServer(api.Config{
		PublicURL:        "https://audesk.example.com",
		STUNPort:         stunSrv.Addr4().Port,
		RelayPort:        relSrv.Addr4().Port,
		RelayIPv4:        "127.0.0.1",
		HostPollWait:     1 * time.Second,
		ClientAnswerWait: 2 * time.Second,
	}, st, relSrv)
	defer apiSrv.Close()
	httpSrv := httptest.NewServer(apiSrv)
	defer httpSrv.Close()

	tmpDir := t.TempDir()
	settingsPath := filepath.Join(tmpDir, "settings.json")
	agent, err := NewAgent(AgentOptions{
		ConfigPath:       settingsPath,
		LogPath:          filepath.Join(tmpDir, "host.log"),
		LANProbePort:     0,
		AllowHTTPForTest: true,
		AllowLoopbackICE: true,
		ServeConnOverride: func(conn *quic.Conn) error {
			for {
				d, err := conn.ReceiveDatagram(conn.Context())
				if err != nil {
					return err
				}
				_ = conn.SendDatagram(d)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	agent.Start()
	defer agent.Stop()

	ctx := context.Background()
	apolloFP := strings.Repeat("cd", 32)
	pubCfg, err := agent.Enroll(ctx, httpSrv.URL, "host-agent-test-enroll-token-1234", "Desk-PC", apolloFP)
	if err != nil {
		t.Fatalf("Enroll failed: %v", err)
	}
	if !pubCfg.Enrolled || pubCfg.HostID == "" {
		t.Fatalf("unexpected enrolled config: %+v", pubCfg)
	}

	// Generate QR pair code via agent.
	pairResp, err := agent.CreatePairCode(ctx, 180)
	if err != nil {
		t.Fatalf("CreatePairCode failed: %v", err)
	}

	// Simulated Android client claims pair code.
	clientKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &clientKey.PublicKey, clientKey)
	clientPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	_, clientFP, _ := protocol.ParseCertificatePEM(clientPEM)

	signedPost := func(path string, fpHeader string, body any, out any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		nonce, _ := protocol.RandomToken(16)
		sig, _ := protocol.SignRequest(clientKey, "POST", path, ts, nonce, raw)
		req, _ := http.NewRequest("POST", httpSrv.URL+path, bytes.NewReader(raw))
		if fpHeader != "" {
			req.Header.Set(protocol.HeaderClient, fpHeader)
		}
		req.Header.Set(protocol.HeaderTime, ts)
		req.Header.Set(protocol.HeaderNonce, nonce)
		req.Header.Set(protocol.HeaderSignature, sig)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s failed: err=%v status=%v", path, err, resp)
		}
		defer resp.Body.Close()
		if out != nil {
			_ = json.NewDecoder(resp.Body).Decode(out)
		}
	}

	signedPost("/api/v2/pair/claim", "", protocol.ClaimPairRequest{
		PairCode:      pairResp.PairCode,
		DeviceName:    "Test-Tablet",
		ClientCertPEM: clientPEM,
	}, nil)

	// Verify agent sees the paired device.
	clients, err := agent.ListClients(ctx)
	if err != nil || len(clients) != 1 || clients[0].DeviceName != "Test-Tablet" {
		t.Fatalf("ListClients mismatch: err=%v clients=%+v", err, clients)
	}

	// Client initiates a Relay session and streams datagrams through Host Agent automatically!
	clientRelay, err := transport.NewRelaySession()
	if err != nil {
		t.Fatal(err)
	}
	defer clientRelay.Close()

	var created protocol.CreateSessionResponse
	signedPost("/api/v2/hosts/"+pubCfg.HostID+"/sessions", clientFP, protocol.CreateSessionRequest{
		Mode:       protocol.SessionModeRelay,
		RelayOffer: &protocol.RelayOffer{Fingerprint: clientRelay.Fingerprint(), Family: "ipv4"},
	}, &created)

	// Poll answer.
	var status protocol.SessionStatusResponse
	path := "/api/v2/hosts/" + pubCfg.HostID + "/sessions/" + created.ID
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	nonce, _ := protocol.RandomToken(16)
	sig, _ := protocol.SignRequest(clientKey, "GET", path, ts, nonce, nil)
	req, _ := http.NewRequest("GET", httpSrv.URL+path, nil)
	req.Header.Set(protocol.HeaderClient, clientFP)
	req.Header.Set(protocol.HeaderTime, ts)
	req.Header.Set(protocol.HeaderNonce, nonce)
	req.Header.Set(protocol.HeaderSignature, sig)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET session failed: err=%v status=%v", err, resp)
	}
	_ = json.NewDecoder(resp.Body).Decode(&status)
	resp.Body.Close()
	if status.Status != "answered" || status.RelayAnswer == nil {
		t.Fatalf("expected answered relay session, got %+v", status)
	}

	conn, err := clientRelay.Connect(
		fmt.Sprintf("%s:%d", created.Relay.IPv4, created.Relay.Port),
		created.Relay.SessionID,
		created.Relay.Token,
		status.RelayAnswer.Fingerprint,
		protocol.RelayRoleClient,
		5*time.Second,
	)
	if err != nil {
		t.Fatalf("client relay connect failed: %v", err)
	}
	if err := transport.WaitDatagram(conn); err != nil {
		t.Fatalf("WaitDatagram over agent relay failed: %v", err)
	}

	// Verify live telemetry sees the active tunnel!
	snap := agent.Snapshot()
	if !snap.ServerOnline || len(snap.ActiveTunnels) == 0 {
		t.Fatalf("expected online agent with active tunnel, got %+v", snap)
	}

	// Verify secret separation (#35): settings.json must NOT contain host_token; credentials.json holds it.
	settingsRaw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(settingsRaw), "host_token") || strings.Contains(string(settingsRaw), agent.Config().HostToken) {
		t.Fatal("settings.json leaked host_token")
	}
	if _, err := os.Stat(CredentialsPathFor(settingsPath)); err != nil {
		t.Fatalf("credentials.json missing: %v", err)
	}

	// Server-side revocation (without calling local agent.RevokeClient!) must push revoked_clients
	// over pending poll and terminate Host active tunnels AND Relay forwarding (#07)!
	delReq, _ := http.NewRequest("DELETE", httpSrv.URL+"/api/v2/hosts/"+pubCfg.HostID+"/clients/"+clientFP, nil)
	delReq.Header.Set("Authorization", "Bearer "+agent.Config().HostToken)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil || delResp.StatusCode != http.StatusOK {
		t.Fatalf("server-side revoke failed: err=%v resp=%v", err, delResp)
	}
	delResp.Body.Close()

	if active := relSrv.Stats().ActiveSessions; active != 0 {
		t.Fatalf("expected 0 active relay sessions after revoke, got %d", active)
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(agent.Snapshot().ActiveTunnels) != 0 && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if tunnels := agent.Snapshot().ActiveTunnels; len(tunnels) != 0 {
		t.Fatalf("expected 0 host active tunnels after server-pushed revoke, got %+v", tunnels)
	}
	// Verify revoked client can no longer exchange datagrams through the dead tunnel.
	_ = conn.SendDatagram([]byte("after-revoke-probe"))
	recvCtx, recvCancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer recvCancel()
	if got, err := conn.ReceiveDatagram(recvCtx); err == nil {
		t.Fatalf("expected datagram failure after revoke, got %q", string(got))
	}
}

func TestSequentialFallbackAtHandshakeCapacityPreservesStream(t *testing.T) {
	a := &Agent{activeTunnels: make(map[string]*managedTunnel)}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	reserve := func(id, fp string) *managedTunnel {
		return a.reserveTunnel(ctx, &protocol.PendingSession{ID: id, ClientCertSHA256: fp})
	}
	stream := reserve("stream", "AA")
	if !a.establishTunnel(stream, "ICE P2P") {
		t.Fatal("could not establish stream")
	}
	defer a.finishTunnel(stream)
	for i := 1; i < maxConnectingTunnels; i++ {
		id := strconv.Itoa(i)
		other := reserve(id, id)
		if other == nil {
			t.Fatal("established stream consumed handshake capacity")
		}
		defer a.finishTunnel(other)
	}
	for _, id := range []string{"ice", "ipv6"} {
		probe := reserve(id, "aa")
		if probe == nil {
			t.Fatalf("%s rejected", id)
		}
		if reserve("extra", "unrelated") != nil {
			t.Fatal("exceeded handshake limit")
		}
		go func() {
			<-probe.ctx.Done()
			if a.establishTunnel(probe, "late") {
				t.Error("superseded handshake promoted")
			}
			a.finishTunnel(probe)
		}()
	}
	v4 := reserve("ipv4", "AA")
	if v4 == nil || !a.establishTunnel(v4, "IPv4") || stream.ctx.Err() != nil {
		t.Fatal("fallback rejected or established stream cancelled")
	}
	defer a.finishTunnel(v4)
	for i := 1; i < maxConnectingTunnels; i++ {
		other := a.activeTunnels[strconv.Itoa(i)]
		if other.ctx.Err() != nil {
			t.Fatal("unrelated handshake cancelled")
		}
		if got := a.establishTunnel(other, "other"); got != (i <= maxEstablishedTunnels-2) {
			t.Fatalf("unexpected promotion result %v for handshake %d", got, i)
		}
	}
}

func TestAcceptRelayStopsAfterBind(t *testing.T) {
	server, err := relay.Start(0, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	id, token, _, err := server.Allocate(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	signal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer signal.Close()
	a := &Agent{httpClient: signal.Client()}
	// IPv4 ACKs the host but no client joins. Trying the malformed second
	// target would replace the QUIC timeout with a bind/resolve failure.
	pending := &protocol.PendingSession{Relay: &protocol.RelayTicket{
		SessionID: id, Token: token, PeerFingerprint: strings.Repeat("ab", 32),
		IPv4: "127.0.0.1", IPv6: "invalid::address", Port: server.Addr4().Port,
	}}
	_, _, _, err = a.acceptRelay(context.Background(), HostConfig{ServerURL: signal.URL}, pending)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, transport.ErrRelayBindFailed) {
		t.Fatalf("expected post-bind QUIC deadline, got %v", err)
	}
}

func TestLegacyConfigMigrationAndSecretScrub(t *testing.T) {
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, "config.json")
	settingsPath := filepath.Join(dir, "settings.json")
	legacyJSON := `{"server_url":"https://audesk.example.com","host_id":"0123456789abcdef","host_name":"Upgraded-PC","host_token":"legacy-secret-token-value-123456","apollo_cert_sha256":"` + strings.Repeat("ab", 32) + `"}`
	if err := os.WriteFile(legacyPath, []byte(legacyJSON), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(settingsPath)
	if err != nil {
		t.Fatalf("LoadConfig migration failed: %v", err)
	}
	if !cfg.IsEnrolled() || cfg.HostID != "0123456789abcdef" || cfg.HostToken != "legacy-secret-token-value-123456" {
		t.Fatalf("migrated config mismatch: %+v", cfg)
	}
	// Legacy plaintext config.json must be removed; settings.json must NOT contain host_token; secrets/credentials.json must hold it.
	if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
		t.Fatalf("legacy config.json was not removed after migration")
	}
	sRaw, err := os.ReadFile(settingsPath)
	if err != nil || strings.Contains(string(sRaw), "legacy-secret-token-value-123456") {
		t.Fatalf("settings.json missing or leaked token: err=%v", err)
	}
	cRaw, err := os.ReadFile(CredentialsPathFor(settingsPath))
	if err != nil || !strings.Contains(string(cRaw), "legacy-secret-token-value-123456") {
		t.Fatalf("secrets/credentials.json missing migrated token: err=%v", err)
	}

	// Verify LogBuffer redacts JSON-quoted secrets too (#34).
	redacted := SanitizeLogMessage(`{"host_token":"super-secret-xyz","pair_code":"abc123456"}`)
	if strings.Contains(redacted, "super-secret-xyz") || strings.Contains(redacted, "abc123456") {
		t.Fatalf("JSON secret not redacted: %q", redacted)
	}
}
