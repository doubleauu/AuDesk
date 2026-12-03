package api

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"audesk/protocol"
	"audesk/server/relay"
	"audesk/server/store"
	"audesk/server/stun"
	"audesk/transport"
)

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

func TestEndToEndEnrollPairLanRelayAndRevoke(t *testing.T) {
	st, err := store.Open(t.TempDir(), "super-secret-enroll-token-for-test")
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

	srv := NewServer(Config{
		PublicURL:        "https://audesk.example.com",
		Revision:         "test-revision",
		STUNPort:         stunSrv.Addr4().Port,
		RelayPort:        relSrv.Addr4().Port,
		RelayIPv4:        "127.0.0.1",
		HostPollWait:     2 * time.Second,
		ClientAnswerWait: 2 * time.Second,
	}, st, relSrv)
	defer srv.Close()
	defer st.Close()
	httpSrv := httptest.NewServer(srv)
	defer httpSrv.Close()

	// 1. Health check.
	var health protocol.HealthResponse
	if code := doHostJSON(t, httpSrv.URL, "GET", "/healthz", "", nil, &health); code != http.StatusOK ||
		health.Status != "ok" || health.Version != protocol.Version || health.Revision != "test-revision" ||
		health.STUNPort != stunSrv.Addr4().Port || health.RelayPort != relSrv.Addr4().Port {
		t.Fatalf("healthz failed: code=%d %+v", code, health)
	}

	// 2. Host enrollment.
	apolloFP := strings.Repeat("12", 32)
	var enrolled protocol.EnrollHostResponse
	code := doHostJSON(t, httpSrv.URL, "POST", "/api/v2/hosts/enroll", "super-secret-enroll-token-for-test", protocol.EnrollHostRequest{
		Name:             "ROG-Desktop",
		ApolloCertSHA256: apolloFP,
	}, &enrolled)
	if code != http.StatusOK || !protocol.IsHexID(enrolled.HostID, 16) || enrolled.HostToken == "" {
		t.Fatalf("enroll failed: code=%d %+v", code, enrolled)
	}

	// 3. Host creates one-time QR pair code.
	var pairResp protocol.CreatePairCodeResponse
	code = doHostJSON(t, httpSrv.URL, "POST", "/api/v2/hosts/"+enrolled.HostID+"/pair-codes", enrolled.HostToken, protocol.CreatePairCodeRequest{
		TTLSeconds: 180,
	}, &pairResp)
	if code != http.StatusOK || pairResp.PairCode == "" || pairResp.PairURI == "" {
		t.Fatalf("pair-codes failed: code=%d %+v", code, pairResp)
	}
	parsedURI, err := protocol.ParsePairURI(pairResp.PairURI)
	if err != nil || parsedURI.HostID != enrolled.HostID || parsedURI.PairCode != pairResp.PairCode {
		t.Fatalf("invalid pair URI: %v %+v", err, parsedURI)
	}

	// 4. Client claims pair code with RSA Proof-of-Possession signature.
	clientKey, clientPEM, clientFP := makeClientIdentity(t)
	var claimResp protocol.ClaimPairResponse
	code, _, _ = doClientSignedJSON(t, httpSrv.URL, "POST", "/api/v2/pair/claim", clientKey, "", protocol.ClaimPairRequest{
		PairCode:      parsedURI.PairCode,
		DeviceName:    "Android-Tablet",
		ClientCertPEM: clientPEM,
	}, &claimResp)
	if code != http.StatusOK || claimResp.HostID != enrolled.HostID || claimResp.ClientCertSHA256 != clientFP {
		t.Fatalf("pair claim failed: code=%d %+v", code, claimResp)
	}
	// Re-using same pair code must fail.
	if dupCode, _, _ := doClientSignedJSON(t, httpSrv.URL, "POST", "/api/v2/pair/claim", clientKey, "", protocol.ClaimPairRequest{
		PairCode:      parsedURI.PairCode,
		DeviceName:    "Replay-Device",
		ClientCertPEM: clientPEM,
	}, nil); dupCode != http.StatusUnauthorized {
		t.Fatalf("reused pair code returned %d, want 401", dupCode)
	}

	// 5. Host publishes LAN candidate and Client reads it.
	probeKey, _ := protocol.RandomToken(32)
	code = doHostJSON(t, httpSrv.URL, "PUT", "/api/v2/hosts/"+enrolled.HostID+"/lan", enrolled.HostToken, protocol.LanRoutePublish{
		IPv4:     "10.20.30.40",
		Prefix:   16,
		UDPPort:  49017,
		ProbeKey: probeKey,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("publish LAN failed: %d", code)
	}
	var lanResp protocol.LanRouteResponse
	code, _, _ = doClientSignedJSON(t, httpSrv.URL, "GET", "/api/v2/hosts/"+enrolled.HostID+"/lan", clientKey, clientFP, nil, &lanResp)
	if code != http.StatusOK || !lanResp.Available || lanResp.IPv4 != "10.20.30.40" || lanResp.RelayPort != relSrv.Addr4().Port {
		t.Fatalf("get LAN mismatch: code=%d %+v", code, lanResp)
	}

	// 6. Full Relay session signaling + real QUIC-over-UDP-Relay data handshake!
	clientRelay, err := transport.NewRelaySession()
	if err != nil {
		t.Fatal(err)
	}
	defer clientRelay.Close()
	hostRelay, err := transport.NewRelaySession()
	if err != nil {
		t.Fatal(err)
	}
	defer hostRelay.Close()

	var createSess protocol.CreateSessionResponse
	code, _, _ = doClientSignedJSON(t, httpSrv.URL, "POST", "/api/v2/hosts/"+enrolled.HostID+"/sessions", clientKey, clientFP, protocol.CreateSessionRequest{
		Mode: protocol.SessionModeRelay,
		RelayOffer: &protocol.RelayOffer{
			Fingerprint: clientRelay.Fingerprint(),
			Family:      "ipv4",
		},
	}, &createSess)
	if code != http.StatusOK || createSess.Relay == nil {
		t.Fatalf("create relay session failed: code=%d %+v", code, createSess)
	}

	// Host polls pending session, answers with its QUIC fingerprint, and accepts on UDP relay.
	hostDone := make(chan error, 1)
	go func() {
		var pending protocol.PendingSessionResponse
		c := doHostJSON(t, httpSrv.URL, "GET", "/api/v2/hosts/"+enrolled.HostID+"/sessions/pending", enrolled.HostToken, nil, &pending)
		if c != http.StatusOK || pending.Pending == nil || pending.Pending.Mode != protocol.SessionModeRelay {
			hostDone <- fmt.Errorf("unexpected pending response: code=%d %+v", c, pending)
			return
		}
		ac := doHostJSON(t, httpSrv.URL, "POST", "/api/v2/hosts/"+enrolled.HostID+"/sessions/"+pending.Pending.ID+"/answer", enrolled.HostToken, protocol.SessionAnswerRequest{
			RelayAnswer: &protocol.RelayAnswer{Fingerprint: hostRelay.Fingerprint()},
		}, nil)
		if ac != http.StatusOK {
			hostDone <- fmt.Errorf("submit answer failed: %d", ac)
			return
		}
		rt := pending.Pending.Relay
		conn, err := hostRelay.Connect(fmt.Sprintf("%s:%d", rt.IPv4, rt.Port), rt.SessionID, rt.Token, rt.PeerFingerprint, protocol.RelayRoleHost, 5*time.Second)
		if err != nil {
			hostDone <- err
			return
		}
		hostDone <- nil
		_ = transport.ServeHost(conn)
	}()

	var sessStatus protocol.SessionStatusResponse
	code, _, _ = doClientSignedJSON(t, httpSrv.URL, "GET", "/api/v2/hosts/"+enrolled.HostID+"/sessions/"+createSess.ID, clientKey, clientFP, nil, &sessStatus)
	if code != http.StatusOK || sessStatus.Status != "answered" || sessStatus.RelayAnswer == nil {
		t.Fatalf("poll relay answer failed: code=%d %+v", code, sessStatus)
	}
	clientConn, err := clientRelay.Connect(
		fmt.Sprintf("%s:%d", createSess.Relay.IPv4, createSess.Relay.Port),
		createSess.Relay.SessionID,
		createSess.Relay.Token,
		sessStatus.RelayAnswer.Fingerprint,
		protocol.RelayRoleClient,
		5*time.Second,
	)
	if err != nil {
		t.Fatalf("client relay connect: %v", err)
	}
	if err := <-hostDone; err != nil {
		t.Fatalf("host relay error: %v", err)
	}
	if err := transport.WaitDatagram(clientConn); err != nil {
		t.Fatalf("relay datagram echo failed: %v", err)
	}

	// 7. Full ICE session signaling round-trip through /api/v2/hosts/{hostId}/sessions.
	iceClient, err := transport.NewICESession("", true)
	if err != nil {
		t.Fatal(err)
	}
	defer iceClient.Close()
	iceHost, err := transport.NewICESession("", true)
	if err != nil {
		t.Fatal(err)
	}
	defer iceHost.Close()
	iceOffer, err := iceClient.Gather(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var iceCreate protocol.CreateSessionResponse
	code, usedNonce, usedSig := doClientSignedJSON(t, httpSrv.URL, "POST", "/api/v2/hosts/"+enrolled.HostID+"/sessions", clientKey, clientFP, protocol.CreateSessionRequest{
		Mode:     protocol.SessionModeICE,
		ICEOffer: &iceOffer,
	}, &iceCreate)
	if code != http.StatusOK || iceCreate.Mode != protocol.SessionModeICE {
		t.Fatalf("create ICE session failed: code=%d %+v", code, iceCreate)
	}
	// Replay of exact same nonce/signature must be rejected (401).
	replayBody, _ := json.Marshal(protocol.CreateSessionRequest{Mode: protocol.SessionModeICE, ICEOffer: &iceOffer})
	replayReq, _ := http.NewRequest("POST", httpSrv.URL+"/api/v2/hosts/"+enrolled.HostID+"/sessions", bytes.NewReader(replayBody))
	replayReq.Header.Set(protocol.HeaderClient, clientFP)
	replayReq.Header.Set(protocol.HeaderTime, strconv.FormatInt(time.Now().Unix(), 10))
	replayReq.Header.Set(protocol.HeaderNonce, usedNonce)
	replayReq.Header.Set(protocol.HeaderSignature, usedSig)
	replayResp, err := http.DefaultClient.Do(replayReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replayed request returned %d, want 401", replayResp.StatusCode)
	}

	iceHostErr := make(chan error, 1)
	go func() {
		var pending protocol.PendingSessionResponse
		c := doHostJSON(t, httpSrv.URL, "GET", "/api/v2/hosts/"+enrolled.HostID+"/sessions/pending", enrolled.HostToken, nil, &pending)
		if c != http.StatusOK || pending.Pending == nil || pending.Pending.Mode != protocol.SessionModeICE || pending.Pending.ICEOffer == nil {
			iceHostErr <- fmt.Errorf("unexpected ICE pending: code=%d %+v", c, pending)
			return
		}
		iceAns, err := iceHost.Gather(2 * time.Second)
		if err != nil {
			iceHostErr <- err
			return
		}
		ac := doHostJSON(t, httpSrv.URL, "POST", "/api/v2/hosts/"+enrolled.HostID+"/sessions/"+pending.Pending.ID+"/answer", enrolled.HostToken, protocol.SessionAnswerRequest{
			ICEAnswer: &iceAns,
		}, nil)
		if ac != http.StatusOK {
			iceHostErr <- fmt.Errorf("submit ICE answer failed: %d", ac)
			return
		}
		conn, err := iceHost.Connect(*pending.Pending.ICEOffer, false, 5*time.Second)
		if err != nil {
			iceHostErr <- err
			return
		}
		iceHostErr <- nil
		_ = transport.ServeHost(conn)
	}()

	var iceStatus protocol.SessionStatusResponse
	code, _, _ = doClientSignedJSON(t, httpSrv.URL, "GET", "/api/v2/hosts/"+enrolled.HostID+"/sessions/"+iceCreate.ID, clientKey, clientFP, nil, &iceStatus)
	if code != http.StatusOK || iceStatus.Status != "answered" || iceStatus.ICEAnswer == nil {
		t.Fatalf("poll ICE answer failed: code=%d %+v", code, iceStatus)
	}
	iceConn, err := iceClient.Connect(*iceStatus.ICEAnswer, true, 5*time.Second)
	if err != nil {
		t.Fatalf("client ICE connect: %v", err)
	}
	if err := <-iceHostErr; err != nil {
		t.Fatalf("host ICE error: %v", err)
	}
	if err := transport.WaitDatagram(iceConn); err != nil {
		t.Fatalf("ICE datagram echo failed: %v", err)
	}

	// 8. Multi-host isolation: enroll Host B and verify Host A's client is denied on Host B.
	var enrolledB protocol.EnrollHostResponse
	code = doHostJSON(t, httpSrv.URL, "POST", "/api/v2/hosts/enroll", "super-secret-enroll-token-for-test", protocol.EnrollHostRequest{
		Name:             "Office-PC",
		ApolloCertSHA256: strings.Repeat("34", 32),
	}, &enrolledB)
	if code != http.StatusOK || enrolledB.HostID == enrolled.HostID {
		t.Fatalf("enroll Host B failed: code=%d %+v", code, enrolledB)
	}
	code, _, _ = doClientSignedJSON(t, httpSrv.URL, "GET", "/api/v2/hosts/"+enrolledB.HostID+"/lan", clientKey, clientFP, nil, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("cross-host client got %d, want 401", code)
	}

	// 9. Host rejects a session with busy -> client receives immediate busy status & relay slot is released (#30, #22).
	var busyCreate protocol.CreateSessionResponse
	code, _, _ = doClientSignedJSON(t, httpSrv.URL, "POST", "/api/v2/hosts/"+enrolled.HostID+"/sessions", clientKey, clientFP, protocol.CreateSessionRequest{
		Mode:       protocol.SessionModeRelay,
		RelayOffer: &protocol.RelayOffer{Fingerprint: strings.Repeat("55", 32), Family: "ipv4"},
	}, &busyCreate)
	if code != http.StatusOK || busyCreate.Relay == nil {
		t.Fatalf("create busy test session failed: %d", code)
	}
	var busyPending protocol.PendingSessionResponse
	if c := doHostJSON(t, httpSrv.URL, "GET", "/api/v2/hosts/"+enrolled.HostID+"/sessions/pending", enrolled.HostToken, nil, &busyPending); c != http.StatusOK || busyPending.Pending == nil {
		t.Fatalf("poll busy pending failed: %d", c)
	}
	if c := doHostJSON(t, httpSrv.URL, "POST", "/api/v2/hosts/"+enrolled.HostID+"/sessions/"+busyPending.Pending.ID+"/reject", enrolled.HostToken, protocol.SessionRejectRequest{Reason: "busy"}, nil); c != http.StatusOK {
		t.Fatalf("reject busy failed: %d", c)
	}
	var busyStatus protocol.SessionStatusResponse
	code, _, _ = doClientSignedJSON(t, httpSrv.URL, "GET", "/api/v2/hosts/"+enrolled.HostID+"/sessions/"+busyCreate.ID, clientKey, clientFP, nil, &busyStatus)
	if code != http.StatusOK || busyStatus.Status != "busy" {
		t.Fatalf("expected busy status, got code=%d %+v", code, busyStatus)
	}

	// A second authorized device cannot cancel the first device's relay ticket.
	otherKey, otherPEM, otherFP := makeClientIdentity(t)
	var otherPair protocol.CreatePairCodeResponse
	hostPath := "/api/v2/hosts/" + enrolled.HostID
	if code := doHostJSON(t, httpSrv.URL, "POST", hostPath+"/pair-codes", enrolled.HostToken,
		protocol.CreatePairCodeRequest{TTLSeconds: 180}, &otherPair); code != http.StatusOK {
		t.Fatalf("create second pair code: %d", code)
	}
	if code, _, _ := doClientSignedJSON(t, httpSrv.URL, "POST", "/api/v2/pair/claim", otherKey, "",
		protocol.ClaimPairRequest{PairCode: otherPair.PairCode, DeviceName: "Second-Device", ClientCertPEM: otherPEM}, nil); code != http.StatusOK {
		t.Fatalf("pair second device: %d", code)
	}
	cancelPath := hostPath + "/sessions/" + createSess.ID
	if code, _, _ := doClientSignedJSON(t, httpSrv.URL, "DELETE", cancelPath, otherKey, otherFP, nil, nil); code != http.StatusNotFound {
		t.Fatalf("wrong client cancelled relay ticket: %d", code)
	}
	if err := transport.WaitDatagram(clientConn); err != nil {
		t.Fatal("wrong client interrupted relay traffic:", err)
	}

	// Client self-revoke is signed, is scoped to the caller and drops its active relay.
	var listResp protocol.ListClientsResponse
	code = doHostJSON(t, httpSrv.URL, "GET", "/api/v2/hosts/"+enrolled.HostID+"/clients", enrolled.HostToken, nil, &listResp)
	if code != http.StatusOK || len(listResp.Clients) != 2 {
		t.Fatalf("list clients mismatch: code=%d %+v", code, listResp)
	}
	selfPath := hostPath + "/clients/self"
	if code := doHostJSON(t, httpSrv.URL, "DELETE", selfPath, enrolled.HostToken, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("unsigned self-revoke returned %d", code)
	}
	if code, _, _ := doClientSignedJSON(t, httpSrv.URL, "DELETE", selfPath, otherKey, clientFP, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("forged self-revoke returned %d", code)
	}
	reusedTime := strconv.FormatInt(time.Now().Unix(), 10)
	reusedSig, err := protocol.SignRequest(clientKey, "DELETE", selfPath, reusedTime, usedNonce, nil)
	if err != nil {
		t.Fatal(err)
	}
	reusedNonce, err := http.NewRequest("DELETE", httpSrv.URL+selfPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	reusedNonce.Header.Set(protocol.HeaderClient, clientFP)
	reusedNonce.Header.Set(protocol.HeaderTime, reusedTime)
	reusedNonce.Header.Set(protocol.HeaderNonce, usedNonce)
	reusedNonce.Header.Set(protocol.HeaderSignature, reusedSig)
	reusedResp, err := http.DefaultClient.Do(reusedNonce)
	if err != nil {
		t.Fatal(err)
	}
	_ = reusedResp.Body.Close()
	if reusedResp.StatusCode != http.StatusUnauthorized || !st.HasAuthorizedClient(enrolled.HostID, clientFP) {
		t.Fatal("self-revoke accepted a reused nonce")
	}
	if code, _, _ := doClientSignedJSON(t, httpSrv.URL, "DELETE", "/api/v2/hosts/"+enrolledB.HostID+"/clients/self",
		clientKey, clientFP, nil, nil); code != http.StatusNotFound {
		t.Fatalf("cross-host self-revoke returned %d", code)
	}
	code, _, _ = doClientSignedJSON(t, httpSrv.URL, "DELETE", selfPath, clientKey, clientFP, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("revoke client failed: %d", code)
	}
	var revokeNotice protocol.PendingSessionResponse
	if c := doHostJSON(t, httpSrv.URL, "GET", "/api/v2/hosts/"+enrolled.HostID+"/sessions/pending", enrolled.HostToken, nil, &revokeNotice); c != http.StatusOK || len(revokeNotice.RevokedClients) != 1 || revokeNotice.RevokedClients[0] != clientFP {
		t.Fatalf("expected revoke notice on pending poll, got code=%d %+v", c, revokeNotice)
	}
	if relSrv.Stats().ActiveSessions != 0 {
		t.Fatalf("expected all active relay sessions dropped on revoke, got %d", relSrv.Stats().ActiveSessions)
	}
	if code, _, _ := doClientSignedJSON(t, httpSrv.URL, "DELETE", selfPath, clientKey, clientFP, nil, nil); code != http.StatusNotFound {
		t.Fatalf("repeated self-revoke returned %d", code)
	}
	if !st.HasAuthorizedClient(enrolled.HostID, otherFP) {
		t.Fatal("self-revoke removed another client")
	}
	code, _, _ = doClientSignedJSON(t, httpSrv.URL, "GET", "/api/v2/hosts/"+enrolled.HostID+"/lan", clientKey, clientFP, nil, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("revoked client got %d, want 401", code)
	}
}

func TestRendezvousIdleWaiterNotEvictedAndReliableRevocationAck(t *testing.T) {
	var released []string
	rv := NewRendezvous(func(id string) { released = append(released, id) })
	defer rv.Close()

	// P0 regression: idle Host waiting on WaitPending MUST be woken immediately when EnqueueSession runs pruneLocked!
	waitResult := make(chan *protocol.PendingSession, 1)
	go func() {
		pending := rv.WaitPending(context.Background(), "0123456789abcdef", 5*time.Second, 0).Pending
		waitResult <- pending
	}()
	// Give Host goroutine time to park on mb.notify.
	time.Sleep(60 * time.Millisecond)

	start := time.Now()
	sessID, err := rv.EnqueueSession("0123456789abcdef", strings.Repeat("aa", 32), protocol.SessionModeRelay, nil, &protocol.RelayTicket{SessionID: "rel1"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-waitResult:
		if got == nil || got.ID != sessID {
			t.Fatalf("expected woken pending session %s, got %+v", sessID, got)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("idle Host waiter missed notification (took %s)", elapsed)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("idle Host waiter was stranded after pruneLocked deleted its mailbox!")
	}

	// #30 regression: overflow queue eviction MUST preserve terminal "busy" status for client WaitAnswer.
	var firstID string
	for i := 0; i < maxSessionsPerHost+1; i++ {
		id, err := rv.EnqueueSession("fedcba9876543210", strings.Repeat("bb", 32), protocol.SessionModeRelay, nil, &protocol.RelayTicket{SessionID: fmt.Sprintf("r-%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			firstID = id
		}
	}
	evictedStatus := rv.WaitAnswer(context.Background(), "fedcba9876543210", strings.Repeat("bb", 32), firstID, 200*time.Millisecond)
	if evictedStatus.Status != "busy" {
		t.Fatalf("expected evicted session to report 'busy', got %+v", evictedStatus)
	}

	// P1 #07 regression: revocation MUST persist across unacknowledged polls until Host sends ack_revoked.
	fp := strings.Repeat("cc", 32)
	rv.RevokeClient("0123456789abcdef", fp)
	poll1 := rv.WaitPending(context.Background(), "0123456789abcdef", 200*time.Millisecond, 0)
	rev1, seq1 := poll1.RevokedClients, poll1.RevokedSeq
	if len(rev1) != 1 || rev1[0] != fp || seq1 == 0 {
		t.Fatalf("first poll missing revocation: rev=%v seq=%d", rev1, seq1)
	}
	// Simulate dropped HTTP response: next poll repeats ack=0 and MUST still receive revocation!
	poll2 := rv.WaitPending(context.Background(), "0123456789abcdef", 200*time.Millisecond, 0)
	rev2, seq2 := poll2.RevokedClients, poll2.RevokedSeq
	if len(rev2) != 1 || rev2[0] != fp || seq2 != seq1 {
		t.Fatalf("unacked revocation was lost: rev=%v seq=%d", rev2, seq2)
	}
	// Now acknowledge seq1 -> revocation is cleared!
	rev3 := rv.WaitPending(context.Background(), "0123456789abcdef", 60*time.Millisecond, seq1).RevokedClients
	if len(rev3) != 0 {
		t.Fatalf("expected revocation cleared after ack=%d, got %v", seq1, rev3)
	}
}
