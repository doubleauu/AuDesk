package api

import (
	"audesk/server/gost"
	"audesk/server/wg"
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"audesk/protocol"
	"audesk/server/store"
)

func TestPairedClientReceivesExplicitZeroAfterSlotMigration(t *testing.T) {
	dir := t.TempDir()
	subnet := netip.MustParsePrefix(store.DefaultWGSubnet)
	st, err := store.OpenWithSubnet(dir, "", subnet, store.ReservedPorts{TCP: []int{47989}})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	host, token, err := st.EnrollHost(protocol.EnrollHostRequest{
		Name: "Host", ApolloCertSHA256: strings.Repeat("ab", 32), WGPublicKey: wgKey("a"),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if host.PortSlot != 1 {
		t.Fatalf("expected original Slot 1, got %d", host.PortSlot)
	}
	code, _, _, err := st.CreatePairCode(host.HostID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	key, cert, fingerprint := makeClientIdentity(t)
	if _, _, err := st.ClaimPairCode(code, "Tablet", cert); err != nil {
		t.Fatal(err)
	}
	st.Close()

	// Match the offline migration: edit just the persisted host slot and reopen the state.
	path := filepath.Join(dir, "state.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var disk struct {
		Version int                          `json:"version"`
		Hosts   map[string]*store.HostRecord `json:"hosts"`
	}
	if err := json.Unmarshal(data, &disk); err != nil {
		t.Fatal(err)
	}
	disk.Hosts[host.HostID].PortSlot = 0
	data, err = json.Marshal(disk)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	migrated, err := store.Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	if current, err := migrated.AuthenticateHost(host.HostID, token); err != nil || current.WGIP != host.WGIP || current.WGPublicKey != host.WGPublicKey {
		t.Fatal("host credentials or WireGuard assignment changed")
	}
	api := NewServer(Config{RelayIPv4: "203.0.113.2"}, migrated, &wg.Memory{}, nil)
	server := httptest.NewServer(api)
	defer server.Close()
	var reply map[string]json.RawMessage
	status, _, _ := doClientSignedJSON(t, server.URL, "GET", "/api/v2/hosts/"+host.HostID+"/lan", key, fingerprint, nil, &reply)
	if status != http.StatusOK || string(reply["relay_port_offset"]) != "0" {
		t.Fatalf("paired client did not receive explicit Slot 0: HTTP %d", status)
	}
}

func TestHostStatusReflectsIPv6EnabledAfterEnrollment(t *testing.T) {
	dir := t.TempDir()
	const enrollmentToken = "test-only-local-enroll-token"
	st, err := store.Open(dir, enrollmentToken)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	forward, err := gost.New(gost.Config{Path: filepath.Join(dir, "gost.json"), BindIPv4: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	config := Config{RelayIPv4: "203.0.113.2", WGServerPublicKey: wgKey("s"), WGPort: 3479}
	tunnel := new(wg.Memory)
	v4 := httptest.NewServer(NewServer(config, st, tunnel, forward))
	defer v4.Close()
	var enrolled protocol.EnrollHostResponse
	for _, key := range []string{"a", "b"} {
		request := protocol.EnrollHostRequest{Name: "PC", ApolloCertSHA256: strings.Repeat("ab", 32), WGPublicKey: wgKey(key)}
		if code := doHostJSON(t, v4.URL, "POST", "/api/v2/hosts/enroll", enrollmentToken, request, &enrolled); code != 200 {
			t.Fatalf("enroll IPv4 host: HTTP %d", code)
		}
	}
	if enrolled.WGEndpointIPv6 != "" || enrolled.RelayIPv6 != "" || enrolled.RelayPortOffset != protocol.PortSlotStride {
		t.Fatal("expected a single-stack enrollment in a nonzero port slot")
	}
	config.RelayIPv6 = "2001:db8::2"
	dualStack := httptest.NewServer(NewServer(config, st, tunnel, forward))
	defer dualStack.Close()
	var status protocol.HostStatusResponse
	var response map[string]json.RawMessage
	if code := doHostJSON(t, dualStack.URL, "GET", "/api/v2/hosts/"+enrolled.HostID+"/status", enrolled.HostToken, nil, &response); code != 200 {
		t.Fatalf("status: HTTP %d", code)
	}
	if len(response) != 8 {
		t.Fatal("status did not return exactly the handshake and endpoint fields")
	}
	raw, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}
	if status.WGEndpointIPv4 != "203.0.113.2:3479" || status.WGEndpointIPv6 != "[2001:db8::2]:3479" ||
		status.RelayIPv4 != config.RelayIPv4 || status.RelayIPv6 != config.RelayIPv6 ||
		status.RelayPortOffset != protocol.PortSlotStride || status.WGMTU != protocol.DefaultWGMTU {
		t.Fatalf("unexpected endpoint assignment: %+v", status)
	}
}

func makeClientIdentity(t *testing.T) (*rsa.PrivateKey, string, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	_, fp, err := protocol.ParseCertificatePEM(pemText)
	if err != nil {
		t.Fatal(err)
	}
	return key, pemText, fp
}

func doHostJSON(t *testing.T, baseURL, method, path, token string, reqBody any, out any) int {
	t.Helper()
	var bodyBytes []byte
	if reqBody != nil {
		var err error
		bodyBytes, err = json.Marshal(reqBody)
		if err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequest(method, baseURL+path, bytes.NewReader(bodyBytes))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("decode %s %s: %v (body=%s)", method, path, err, string(raw))
		}
	}
	return resp.StatusCode
}

func doClientSignedJSON(t *testing.T, baseURL, method, path string, key crypto.Signer, clientFP string, reqBody any, out any) (int, string, string) {
	t.Helper()
	var bodyBytes []byte
	if reqBody != nil {
		var err error
		bodyBytes, err = json.Marshal(reqBody)
		if err != nil {
			t.Fatal(err)
		}
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	nonce, _ := protocol.RandomToken(16)
	sig, err := protocol.SignRequest(key, method, path, ts, nonce, bodyBytes)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(method, baseURL+path, bytes.NewReader(bodyBytes))
	if err != nil {
		t.Fatal(err)
	}
	if clientFP != "" {
		req.Header.Set(protocol.HeaderClient, clientFP)
	}
	req.Header.Set(protocol.HeaderTime, ts)
	req.Header.Set(protocol.HeaderNonce, nonce)
	req.Header.Set(protocol.HeaderSignature, sig)
	if len(bodyBytes) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("decode %s %s: %v (body=%s)", method, path, err, string(raw))
		}
	}
	return resp.StatusCode, nonce, sig
}

func wgKey(char string) string {
	return base64.StdEncoding.EncodeToString([]byte(strings.Repeat(char, 32)))
}

type faultForwarder struct {
	gost.Forwarder
	fail atomic.Bool
}

func (f *faultForwarder) UpsertHost(h gost.HostForwardSpec) error {
	if f.fail.Load() {
		return errors.New("injected forwarding failure")
	}
	return f.Forwarder.UpsertHost(h)
}

func (f *faultForwarder) RemoveHost(id string) error {
	if f.fail.Load() {
		return errors.New("injected forwarding failure")
	}
	return f.Forwarder.RemoveHost(id)
}

type faultWireGuard struct {
	*wg.Memory
	failRemove atomic.Bool
}

func (f *faultWireGuard) SetPeer(peer wg.PeerSpec) error {
	if f.failRemove.Load() {
		return errors.New("injected WireGuard restoration failure")
	}
	return f.Memory.SetPeer(peer)
}

func (f *faultWireGuard) RemovePeer(key string) error {
	if f.failRemove.Load() {
		return errors.New("injected WireGuard removal failure")
	}
	return f.Memory.RemovePeer(key)
}

func TestIPHTTPSOriginsInPairAndLAN(t *testing.T) {
	key, cert, clientFP := makeClientIdentity(t)
	const token = "test-only-enroll-token-for-ip"
	for _, origin := range []string{
		"https://203.0.113.10", "https://203.0.113.10:8443",
		"https://[2001:db8::1]", "https://[2001:db8::1]:8443",
	} {
		t.Run(origin, func(t *testing.T) {
			st, err := store.Open(t.TempDir(), token)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			forwarder, err := gost.New(gost.Config{Path: filepath.Join(t.TempDir(), "gost.json"), BindIPv4: "127.0.0.1"})
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(NewServer(Config{PublicURL: origin, RelayIPv4: "203.0.113.10",
				RelayIPv6: "2001:db8::1", WGServerPublicKey: wgKey("s")}, st, &wg.Memory{}, forwarder))
			defer server.Close()
			var enrolled protocol.EnrollHostResponse
			certFP := strings.Repeat("ab", 32)
			if status := doHostJSON(t, server.URL, "POST", "/api/v2/hosts/enroll", token,
				protocol.EnrollHostRequest{Name: "Test Host", ApolloCertSHA256: certFP, WGPublicKey: wgKey("a")}, &enrolled); status != 200 {
				t.Fatalf("enroll: HTTP %d", status)
			}
			host := "/api/v2/hosts/" + enrolled.HostID
			var pairing protocol.CreatePairCodeResponse
			if status := doHostJSON(t, server.URL, "POST", host+"/pair-codes", enrolled.HostToken,
				protocol.CreatePairCodeRequest{TTLSeconds: 120}, &pairing); status != 200 {
				t.Fatalf("create pairing: HTTP %d", status)
			}
			invite, err := protocol.ParsePairURI(pairing.PairURI)
			if err != nil || invite.ServerURL != origin || invite.HostID != enrolled.HostID {
				t.Fatalf("incorrect pair invite origin or host: %v", err)
			}
			var bound protocol.ClaimPairResponse
			if status, _, _ := doClientSignedJSON(t, server.URL, "POST", "/api/v2/pair/claim", key, "",
				protocol.ClaimPairRequest{PairCode: invite.PairCode, DeviceName: "Tablet", ClientCertPEM: cert}, &bound); status != 200 || bound.ClientCertSHA256 != clientFP {
				t.Fatalf("claim pairing: HTTP %d", status)
			}
			var lan protocol.LanRouteResponse
			if status, _, _ := doClientSignedJSON(t, server.URL, "GET", host+"/lan", key, clientFP, nil, &lan); status != 200 ||
				lan.RelayIPv4 != "203.0.113.10" || lan.RelayIPv6 != "2001:db8::1" {
				t.Fatalf("signed LAN query: HTTP %d", status)
			}
		})
	}
}

func TestEnrollmentPairLANStatusRotationAndRemoval(t *testing.T) {
	dir := t.TempDir()
	const enrollmentToken = "test-only-shared-enroll-token"
	st, err := store.Open(dir, enrollmentToken)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	gm, err := gost.New(gost.Config{Path: filepath.Join(dir, "gost.json"), BindIPv4: "127.0.0.1", BindIPv6: "::1"})
	if err != nil {
		t.Fatal(err)
	}
	memory := &faultWireGuard{Memory: new(wg.Memory)}
	forward := &faultForwarder{Forwarder: gm}
	forward.fail.Store(true)
	api := NewServer(Config{PublicURL: "https://audesk.example.com", Revision: "test", RelayIPv4: "203.0.113.2",
		RelayIPv6: "2001:db8::2", WGServerPublicKey: wgKey("s")}, st, memory, forward)
	if err := api.SyncNetwork(); err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(api)
	defer httpServer.Close()
	base := httpServer.URL
	enrollPath := "/api/v2/hosts/enroll"
	fingerprint := strings.Repeat("ab", 32)
	request := protocol.EnrollHostRequest{Name: "PC 1", ApolloCertSHA256: fingerprint, WGPublicKey: wgKey("a")}
	var first, second protocol.EnrollHostResponse
	if code := doHostJSON(t, base, "POST", enrollPath, enrollmentToken, request, &first); code != 503 {
		t.Fatalf("expected rollback status, got %d", code)
	}
	if len(st.NetworkHosts()) != 0 || len(memory.Peers()) != 0 {
		t.Fatal("failed enroll leaked a host")
	}
	forward.fail.Store(false)
	if code := doHostJSON(t, base, "POST", enrollPath, enrollmentToken, request, &first); code != 200 {
		t.Fatalf("enroll 1: %d", code)
	}
	request.WGPublicKey, request.Name = wgKey("b"), "PC 2"
	if code := doHostJSON(t, base, "POST", enrollPath, enrollmentToken, request, &second); code != 200 {
		t.Fatalf("enroll 2: %d", code)
	}
	if first.WGAssignedIP != "10.78.0.2/32" || second.WGAssignedIP != "10.78.0.3/32" || first.RelayPortOffset != 0 || second.RelayPortOffset != 100 ||
		second.WGEndpointIPv6 != "[2001:db8::2]:51820" || second.WGMTU != 1380 || second.ApolloHTTPPort != 47989 || len(memory.Peers()) != 2 {
		t.Fatal("unexpected assignments")
	}
	host := "/api/v2/hosts/" + second.HostID
	var health protocol.HealthResponse
	if doHostJSON(t, base, "GET", "/healthz", "", nil, &health) != 200 || health.WGInterface != "wg-audesk" || health.WGPort != 51820 {
		t.Fatal("invalid health")
	}
	var status protocol.HostStatusResponse
	if doHostJSON(t, base, "GET", host+"/status", second.HostToken, nil, &status) != 200 || status.WGConnected {
		t.Fatal("invalid handshake status")
	}
	var pairing protocol.CreatePairCodeResponse
	if doHostJSON(t, base, "POST", host+"/pair-codes", second.HostToken, nil, &pairing) != 200 {
		t.Fatal("create pair code failed")
	}
	pairURI, err := protocol.ParsePairURI(pairing.PairURI)
	if err != nil || pairURI.ApolloCertSHA256 != fingerprint {
		t.Fatal("pair URI lost its certificate pin")
	}
	key, cert, clientFP := makeClientIdentity(t)
	var bound protocol.ClaimPairResponse
	if code, _, _ := doClientSignedJSON(t, base, "POST", "/api/v2/pair/claim", key, "",
		protocol.ClaimPairRequest{PairCode: pairing.PairCode, DeviceName: "Tablet", ClientCertPEM: cert}, &bound); code != 200 {
		t.Fatalf("pair claim: %d", code)
	}
	if bound.ClientCertSHA256 != clientFP || bound.HostID != second.HostID || bound.RelayPortOffset != 100 || bound.RelayIPv6 != "2001:db8::2" {
		t.Fatal("claim assignment mismatch")
	}
	streamPath := host + "/clients/self/stream"
	if code := doHostJSON(t, base, "PUT", streamPath, second.HostToken, protocol.ClientStreamReport{Route: "direct"}, nil); code != 401 {
		t.Fatalf("unsigned stream report: %d", code)
	}
	if code, _, _ := doClientSignedJSON(t, base, "PUT", streamPath, key, clientFP, protocol.ClientStreamReport{Route: "invalid"}, nil); code != 400 {
		t.Fatalf("invalid stream route: %d", code)
	}
	frameLoss := 137
	if code, _, _ := doClientSignedJSON(t, base, "PUT", streamPath, key, clientFP, protocol.ClientStreamReport{
		Route: "relay_ipv6", FrameLossBP: &frameLoss,
	}, nil); code != 204 {
		t.Fatalf("signed stream report: %d", code)
	}
	var clients protocol.ListClientsResponse
	if code := doHostJSON(t, base, "GET", host+"/clients", second.HostToken, nil, &clients); code != 200 || len(clients.Clients) != 1 {
		t.Fatalf("list clients with stream report: %d", code)
	}
	if sample := clients.Clients[0].Stream; sample == nil || sample.Route != "relay_ipv6" ||
		sample.FrameLossBP == nil || *sample.FrameLossBP != frameLoss || sample.ObservedAt == 0 {
		t.Fatalf("unexpected stream report: %+v", sample)
	}
	var lan protocol.LanRouteResponse
	probeKey, _ := protocol.RandomToken(32)
	if doHostJSON(t, base, "PUT", host+"/lan", second.HostToken,
		protocol.LanRoutePublish{IPv4: "192.168.56.2", Prefix: 24, UDPPort: 49017, ProbeKey: probeKey}, nil) != 200 {
		t.Fatal("publish LAN failed")
	}
	code, nonce, sig := doClientSignedJSON(t, base, "GET", host+"/lan", key, clientFP, nil, &lan)
	if code != 200 || !lan.Available || lan.RelayPortOffset != 100 || lan.HostName != "PC 2" || lan.ProbeKey != probeKey {
		t.Fatalf("incorrect signed LAN reply: HTTP %d", code)
	}
	req, _ := http.NewRequest("GET", base+host+"/lan", nil)
	req.Header.Set(protocol.HeaderClient, clientFP)
	req.Header.Set(protocol.HeaderNonce, nonce)
	req.Header.Set(protocol.HeaderTime, strconv.FormatInt(time.Now().Unix(), 10))
	req.Header.Set(protocol.HeaderSignature, sig)
	reply, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	reply.Body.Close()
	if reply.StatusCode != 401 {
		t.Fatal("accepted reused nonce")
	}
	var rotated protocol.EnrollHostResponse
	if code := doHostJSON(t, base, "POST", host+"/rotate", second.HostToken, protocol.RotateHostRequest{WGPublicKey: wgKey("c"), Name: "PC 2 renamed"}, &rotated); code != 200 {
		t.Fatalf("rotate: %d", code)
	}
	if rotated.WGAssignedIP != second.WGAssignedIP || rotated.RelayPortOffset != second.RelayPortOffset || rotated.HostToken == second.HostToken {
		t.Fatal("rotation changed assignments or reused token")
	}
	if doHostJSON(t, base, "DELETE", host, second.HostToken, nil, nil) != 401 {
		t.Fatal("old token still authorizes deletion")
	}
	if code, _, _ := doClientSignedJSON(t, base, "DELETE", host+"/clients/self", key, clientFP, nil, nil); code != 200 {
		t.Fatalf("self revoke: %d", code)
	}
	if code, _, _ := doClientSignedJSON(t, base, "GET", host+"/lan", key, clientFP, nil, nil); code != 401 {
		t.Fatalf("LAN after revocation: %d", code)
	}
	if code, _, _ := doClientSignedJSON(t, base, "PUT", streamPath, key, clientFP, protocol.ClientStreamReport{Route: "direct"}, nil); code != 401 {
		t.Fatalf("report after revocation: %d", code)
	}
	configPath := filepath.Join(dir, "gost.json")
	beforeDelete, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	memory.failRemove.Store(true)
	if code := doHostJSON(t, base, "DELETE", host, rotated.HostToken, nil, nil); code != 503 {
		t.Fatalf("expected failed WireGuard removal, got %d", code)
	}
	memory.failRemove.Store(false)
	afterDelete, err := os.ReadFile(configPath)
	if err != nil || !bytes.Equal(beforeDelete, afterDelete) || len(memory.Peers()) != 2 {
		t.Fatal("failed peer removal did not restore GOST listeners")
	}
	if doHostJSON(t, base, "DELETE", host, rotated.HostToken, nil, nil) != 204 || len(memory.Peers()) != 1 {
		t.Fatal("deletion did not remove its peer")
	}
	if doHostJSON(t, base, "GET", host+"/sessions/pending", rotated.HostToken, nil, nil) != 404 {
		t.Fatal("obsolete endpoint remains")
	}
}
