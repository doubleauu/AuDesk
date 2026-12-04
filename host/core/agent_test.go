package core

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	hostwg "audesk/host/wg"
	"audesk/protocol"
	"audesk/server/api"
	"audesk/server/gost"
	"audesk/server/store"
	serverwg "audesk/server/wg"
)

type forbiddenManager struct{}

func (forbiddenManager) EnsureTunnel(hostwg.TunnelConfig) error {
	panic("sandbox invoked service install")
}
func (forbiddenManager) RemoveTunnel() error              { panic("sandbox invoked service removal") }
func (forbiddenManager) Status() hostwg.TunnelStatus      { panic("sandbox queried service") }
func (forbiddenManager) EnsureFirewall(string, int) error { panic("sandbox invoked firewall") }
func (forbiddenManager) RemoveFirewall() error            { panic("sandbox removed firewall") }

func TestSandboxRejectsServiceDataPath(t *testing.T) {
	path := filepath.Join(DefaultDataDir, DefaultConfigFileName)
	if agent, err := NewAgent(AgentOptions{ConfigPath: path, SandboxMode: true}); err == nil {
		agent.Stop()
		t.Fatal("sandbox accepted the service data directory")
	}
}

func TestHostCredentialRotationRetriesAfterConfigWriteFailure(t *testing.T) {
	dir := t.TempDir()
	const enrollToken = "test-only-local-enroll-token"
	st, err := store.Open(filepath.Join(dir, "server"), enrollToken)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, pubkey, err := hostwg.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	forwarder, err := gost.New(gost.Config{Path: filepath.Join(dir, "gost.json"), BindIPv4: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	handler := api.NewServer(api.Config{WGServerPublicKey: pubkey, RelayIPv4: "203.0.113.2"}, st, &serverwg.Memory{}, forwarder)
	server := httptest.NewServer(handler)
	defer server.Close()
	settings := filepath.Join(dir, "host", "settings.json")
	agent, err := NewAgent(AgentOptions{ConfigPath: settings, AllowHTTPForTest: true, SandboxMode: true})
	if err != nil {
		t.Fatal(err)
	}
	// No workers should confirm the new token before the explicit status check.
	agent.Stop()
	enroll := func(name string) error {
		_, err := agent.Enroll(t.Context(), server.URL, enrollToken, name, strings.Repeat("ab", 32), 0)
		return err
	}
	if err := enroll("Original"); err != nil {
		t.Fatal(err)
	}
	old := agent.Config()
	for _, path := range []string{settings, CredentialsPathFor(settings)} {
		// A directory in place of the file rejects the atomic rename on Windows and Linux.
		if err := os.Rename(path, path+".saved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := enroll("Rotating"); err == nil || !strings.Contains(err.Error(), "save host config") {
			t.Fatalf("rotation should reach local persistence and fail: %v", err)
		}
		if current := agent.Config(); current.HostToken != old.HostToken || current.HostName != old.HostName {
			t.Fatal("failed write changed the in-memory credential or host name")
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".saved", path); err != nil {
			t.Fatal(err)
		}
		saved, err := LoadConfig(settings)
		if err != nil || saved.HostToken != old.HostToken {
			t.Fatalf("failed write did not preserve the persisted credential: %v", err)
		}
	}
	if err := enroll("Rotating"); err != nil {
		t.Fatalf("retry with the original token failed: %v", err)
	}
	current := agent.Config()
	if current.HostID != old.HostID || current.HostToken == old.HostToken {
		t.Fatal("rotation changed host identity or reused the original credential")
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v2/hosts/"+old.HostID+"/status", nil)
	req.Header.Set("Authorization", "Bearer "+current.HostToken)
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, req)
	if result.Code != http.StatusOK {
		t.Fatalf("new credential status = %d", result.Code)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/v2/hosts/"+old.HostID+"/rotate", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+old.HostToken)
	result = httptest.NewRecorder()
	handler.ServeHTTP(result, req)
	if result.Code != http.StatusUnauthorized {
		t.Fatalf("old credential rotation = %d after confirmation", result.Code)
	}
	state, err := os.ReadFile(filepath.Join(dir, "server", "state.json"))
	if err != nil || strings.Contains(string(state), "previous_token_sha256") || strings.Contains(string(state), "previous_token_expires_at") {
		t.Fatalf("confirmation did not persist old credential revocation: %v", err)
	}
}

func TestAgentEnrollAndPairWithIPHTTPS(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("203.0.113.10"), net.ParseIP("2001:db8::1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	const token = "test-only-local-enroll-token"
	for _, origin := range []string{
		"https://203.0.113.10", "https://203.0.113.10:8443",
		"https://[2001:db8::1]", "https://[2001:db8::1]:8443",
	} {
		t.Run(origin, func(t *testing.T) {
			dir := t.TempDir()
			st, err := store.Open(dir, token)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			_, pubkey, err := hostwg.GenerateKeyPair()
			if err != nil {
				t.Fatal(err)
			}
			fwd, err := gost.New(gost.Config{Path: filepath.Join(dir, "gost.json"), BindIPv4: "127.0.0.1"})
			if err != nil {
				t.Fatal(err)
			}
			handler := api.NewServer(api.Config{WGServerPublicKey: pubkey, RelayIPv4: "203.0.113.10"}, st, &serverwg.Memory{}, fwd)
			server := httptest.NewUnstartedServer(handler)
			server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
			server.StartTLS()
			defer server.Close()

			agent, err := NewAgent(AgentOptions{ConfigPath: filepath.Join(dir, "host", "settings.json"), SandboxMode: true})
			if err != nil {
				t.Fatal(err)
			}
			// Prevent background LAN and tunnel workers while testing the TLS control-plane paths.
			agent.Stop()
			transport := agent.httpClient.Transport.(*http.Transport)
			defer transport.CloseIdleConnections()
			transport.TLSClientConfig = &tls.Config{RootCAs: roots}
			wantAddress := strings.TrimPrefix(origin, "https://")
			if !strings.HasSuffix(wantAddress, ":8443") {
				wantAddress += ":443"
			}
			transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				if address != wantAddress {
					t.Errorf("HTTPS dial address = %q, want %q", address, wantAddress)
				}
				return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
			}
			cfg, err := agent.Enroll(t.Context(), " "+origin+"/ ", token, "Test-PC", strings.Repeat("ab", 32), 0)
			if err != nil || cfg.ServerURL != origin || !cfg.Enrolled {
				t.Fatalf("enrollment did not preserve the HTTPS origin: %v", err)
			}
			pairing, err := agent.CreatePairCode(t.Context(), 60)
			if err != nil {
				t.Fatal(err)
			}
			invite, err := protocol.ParsePairURI(pairing.PairURI)
			if err != nil || invite.ServerURL != origin || invite.HostID != cfg.HostID {
				t.Fatalf("pairing did not preserve the HTTPS origin: %v", err)
			}
		})
	}
}

func TestHostAgentEnrollReconnectAndUnenrollInSandbox(t *testing.T) {
	dir := t.TempDir()
	const token = "test-only-local-enroll-token"
	st, err := store.Open(dir, token)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, pubkey, err := hostwg.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	peers := new(serverwg.Memory)
	fwd, err := gost.New(gost.Config{Path: filepath.Join(dir, "gost.json"), BindIPv4: "127.0.0.1", BindIPv6: "::1"})
	if err != nil {
		t.Fatal(err)
	}
	handler := api.NewServer(api.Config{WGServerPublicKey: pubkey, RelayIPv4: "203.0.113.2", RelayIPv6: "2001:db8::2"}, st, peers, fwd)
	server := httptest.NewServer(handler)
	defer server.Close()
	// Never bind the host machine's production discovery port during a test.
	probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		t.Fatal(err)
	}
	probePort := probe.LocalAddr().(*net.UDPAddr).Port
	probe.Close()
	config := filepath.Join(dir, "host", "settings.json")
	agent, err := NewAgent(AgentOptions{ConfigPath: config, AllowHTTPForTest: true, SandboxMode: true,
		TunnelManager: forbiddenManager{}, LANProbePort: probePort})
	if err != nil {
		t.Fatal(err)
	}
	agent.Start()
	defer agent.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg, err := agent.Enroll(ctx, server.URL, token, "Test-PC", strings.Repeat("ab", 32), 0)
	if err != nil || !cfg.Enrolled || cfg.WGAssignedIP != "10.78.0.2/32" {
		t.Fatalf("enrollment failed: %v", err)
	}
	path := filepath.Join(filepath.Dir(CredentialsPathFor(config)), "wg-audesk.conf")
	deadline := time.Now().Add(2 * time.Second)
	for !agent.Snapshot().WireGuard.Running && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !agent.Snapshot().WireGuard.Running {
		t.Fatal("sandbox worker did not render tunnel")
	}
	settings, err := os.ReadFile(config)
	if err != nil || strings.Contains(string(settings), "wg_private_key") || strings.Contains(string(settings), "host_token") {
		t.Fatal("private credential in settings")
	}
	creds, err := os.ReadFile(CredentialsPathFor(config))
	if err != nil || !strings.Contains(string(creds), "wg_private_key") {
		t.Fatal("private key is missing from credential file")
	}
	if _, err := agent.Reconnect("ipv6"); err != nil {
		t.Fatal(err)
	}
	rendered, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(rendered), "Endpoint = [2001:db8::2]:51820") ||
		!strings.Contains(string(rendered), "AllowedIPs = 10.78.0.1/32") {
		t.Fatal("reconnect did not set the scoped IPv6 route")
	}
	if _, err := agent.CreatePairCode(ctx, 60); err != nil {
		t.Fatal(err)
	}
	if err := agent.Unenroll(ctx, false); err != nil {
		t.Fatal(err)
	}
	if agent.Config().IsEnrolled() || len(peers.Peers()) != 0 {
		t.Fatal("unenroll left active enrollment")
	}
	for _, file := range []string{path, CredentialsPathFor(config)} {
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatal("unenroll retained secret file")
		}
	}
}

func TestUnenrollWhenRemoteEnrollmentIsMissingOrUnreachable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		force  bool
	}{
		{"unauthorized", http.StatusUnauthorized, false},
		{"not found", http.StatusNotFound, false},
		{"force local", http.StatusServiceUnavailable, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(tc.status)
			}))
			defer server.Close()

			path := filepath.Join(t.TempDir(), "settings.json")
			cfg := DefaultHostConfig()
			cfg.ServerURL, cfg.HostID = server.URL, "0123456789abcdef"
			cfg.HostToken = strings.Repeat("a", 43)
			if err := SaveConfig(path, cfg); err != nil {
				t.Fatal(err)
			}
			agent, err := NewAgent(AgentOptions{ConfigPath: path, AllowHTTPForTest: true, SandboxMode: true})
			if err != nil {
				t.Fatal(err)
			}
			defer agent.Stop()
			if !agent.Config().IsEnrolled() {
				t.Fatal("fixture did not load an enrollment")
			}
			if tc.force {
				if err := agent.Unenroll(context.Background(), false); err == nil || !agent.Config().IsEnrolled() {
					t.Fatal("remote failure did not preserve enrollment for a retry")
				}
			}
			if err := agent.Unenroll(context.Background(), tc.force); err != nil {
				t.Fatal(err)
			}
			if requests.Load() != 1 || agent.Config().IsEnrolled() {
				t.Fatal("unexpected remote requests or retained enrollment")
			}
			if _, err := os.Stat(CredentialsPathFor(path)); !os.IsNotExist(err) {
				t.Fatal("unenroll retained credential file")
			}
		})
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
