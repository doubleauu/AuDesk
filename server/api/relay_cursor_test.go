package api

import (
	"bytes"
	"crypto"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"audesk/protocol"
	"audesk/server/store"
	"audesk/server/wg"
)

type stubWGController struct{}

func (stubWGController) SyncPeers([]wg.PeerSpec) error                   { return nil }
func (stubWGController) SetPeer(wg.PeerSpec) error                       { return nil }
func (stubWGController) RemovePeer(string) error                         { return nil }
func (stubWGController) HandshakeStats() (map[string]time.Time, error) {
	return map[string]time.Time{}, nil
}
func (stubWGController) PeerStats() (map[string]wg.PeerStats, error) {
	return map[string]wg.PeerStats{}, nil
}

func doHostJSONWithHeaders(t *testing.T, baseURL, method, path, token string, headers map[string]string, body, out any) int {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, baseURL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("decode %s %s: %v", method, path, err)
		}
	}
	return resp.StatusCode
}

func setupRelayCursorTestEnv(t *testing.T) (*Server, *httptest.Server, *store.Store, *store.HostRecord, string, crypto.Signer, string) {
	t.Helper()
	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	host, token, err := st.EnrollHost(protocol.EnrollHostRequest{
		Name:             "Host",
		ApolloCertSHA256: strings.Repeat("ab", 32),
		WGPublicKey:      wgKey("a"),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	code, _, _, err := st.CreatePairCode(host.HostID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	key, cert, fp := makeClientIdentity(t)
	if _, _, err := st.ClaimPairCode(code, "Tablet", cert); err != nil {
		t.Fatal(err)
	}
	handler := NewServer(Config{}, st, stubWGController{}, nil)
	handler.relayCursor.pollWait = 300 * time.Millisecond
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return handler, srv, st, host, token, key, fp
}

func TestRelayCursorLifecycleAndLongPollWakeup(t *testing.T) {
	_, srv, _, host, token, key, fp := setupRelayCursorTestEnv(t)
	base := "/api/v2/hosts/" + host.HostID
	streamID := "stream_id_0123456789ab"

	// Non-relay stream report with cursor_stream_id is rejected.
	if code, _, _ := doClientSignedJSON(t, srv.URL, "PUT", base+"/clients/self/stream", key, fp,
		protocol.ClientStreamReport{Route: "p2p", CursorStreamID: streamID}, nil); code != http.StatusBadRequest {
		t.Fatalf("non-relay stream with cursor_stream_id: got %d, want 400", code)
	}

	// Polling before reporting stream returns unavailable.
	var pollResp protocol.RelayCursorPollResponse
	if code, _, _ := doClientSignedJSON(t, srv.URL, "POST", base+"/clients/self/cursor/poll", key, fp,
		protocol.RelayCursorPollRequest{StreamID: streamID}, &pollResp); code != http.StatusOK || pollResp.State != protocol.RelayCursorStateUnavailable {
		t.Fatalf("poll before stream report: code=%d resp=%+v", code, pollResp)
	}

	// Report eligible relay_ipv4 stream.
	if code, _, _ := doClientSignedJSON(t, srv.URL, "PUT", base+"/clients/self/stream", key, fp,
		protocol.ClientStreamReport{Route: "relay_ipv4", CursorStreamID: streamID}, nil); code != http.StatusNoContent {
		t.Fatalf("stream report: got %d, want 204", code)
	}

	// First poll activates intent and returns pending immediately.
	pollResp = protocol.RelayCursorPollResponse{}
	if code, _, _ := doClientSignedJSON(t, srv.URL, "POST", base+"/clients/self/cursor/poll", key, fp,
		protocol.RelayCursorPollRequest{StreamID: streamID}, &pollResp); code != http.StatusOK || pollResp.State != protocol.RelayCursorStatePending || pollResp.After == "" {
		t.Fatalf("initial poll: code=%d resp=%+v", code, pollResp)
	}
	pendingCursor := pollResp.After

	// Legacy host GET /status without capability header omits relay_cursor.
	var statusLegacy protocol.HostStatusResponse
	if code := doHostJSONWithHeaders(t, srv.URL, "GET", base+"/status", token, nil, nil, &statusLegacy); code != http.StatusOK || statusLegacy.RelayCursor != nil {
		t.Fatalf("legacy status: code=%d relay_cursor=%+v", code, statusLegacy.RelayCursor)
	}

	// Capable host GET /status sees pending intent.
	var statusCap protocol.HostStatusResponse
	if code := doHostJSONWithHeaders(t, srv.URL, "GET", base+"/status", token,
		map[string]string{protocol.HeaderRelayCursorCap: "1"}, nil, &statusCap); code != http.StatusOK || statusCap.RelayCursor == nil || len(statusCap.RelayCursor.Intents) != 1 {
		t.Fatalf("capable status: code=%d relay_cursor=%+v", code, statusCap.RelayCursor)
	}
	demand := statusCap.RelayCursor
	intent := demand.Intents[0]
	if intent.ClientCertSHA256 != fp || intent.StreamID != streamID || intent.Route != "relay_ipv4" {
		t.Fatalf("unexpected intent: %+v", intent)
	}

	// Confirm-only PUT establishes grant without delivering a snapshot yet.
	producerID := "producer_0123456789ab"
	var prodResp protocol.RelayCursorProducerResponse
	if code := doHostJSONWithHeaders(t, srv.URL, "PUT", base+"/cursor/producer", token, nil,
		protocol.RelayCursorProducerRequest{
			ServerEpoch: demand.ServerEpoch,
			ProducerID:  producerID,
			OpSeq:       1,
			Grants:      []protocol.RelayCursorGrant{{IntentID: intent.IntentID, HostSessionID: "sess-1"}},
		}, &prodResp); code != http.StatusOK || prodResp.LeaseMS <= 0 {
		t.Fatalf("confirm producer: code=%d resp=%+v", code, prodResp)
	}

	// Start waiting long-poll in background; push snapshot from host and verify immediate wakeup.
	type pollOutcome struct {
		code int
		resp protocol.RelayCursorPollResponse
	}
	waitCh := make(chan pollOutcome, 1)
	go func() {
		var out protocol.RelayCursorPollResponse
		code, _, _ := doClientSignedJSON(t, srv.URL, "POST", base+"/clients/self/cursor/poll", key, fp,
			protocol.RelayCursorPollRequest{StreamID: streamID, After: pendingCursor}, &out)
		waitCh <- pollOutcome{code: code, resp: out}
	}()

	time.Sleep(35 * time.Millisecond)
	snap1, err := protocol.RelayCursorSnapshotFrom(protocol.CursorSnapshot{
		Version: protocol.CursorVersion, Generation: 1, Seq: 2,
		CursorState: protocol.CursorState{Visible: true, ShapeID: 32513}, // IBeam
	})
	if err != nil {
		t.Fatal(err)
	}
	if code := doHostJSONWithHeaders(t, srv.URL, "PUT", base+"/cursor/producer", token, nil,
		protocol.RelayCursorProducerRequest{
			ServerEpoch: demand.ServerEpoch,
			ProducerID:  producerID,
			OpSeq:       2,
			Grants:      []protocol.RelayCursorGrant{{IntentID: intent.IntentID, HostSessionID: "sess-1"}},
			Snapshot:    &snap1,
		}, &prodResp); code != http.StatusOK || prodResp.LeaseMS <= 0 {
		t.Fatalf("publish snapshot: code=%d resp=%+v", code, prodResp)
	}

	outcome := <-waitCh
	if outcome.code != http.StatusOK || outcome.resp.State != protocol.RelayCursorStateActive ||
		outcome.resp.Snapshot == nil || outcome.resp.Snapshot.ShapeID != 32513 || outcome.resp.SourceEpoch == "" {
		t.Fatalf("long-poll wakeup got %+v", outcome)
	}

	// Polling with up-to-date cursor returns 204 after pollWait.
	if code, _, _ := doClientSignedJSON(t, srv.URL, "POST", base+"/clients/self/cursor/poll", key, fp,
		protocol.RelayCursorPollRequest{StreamID: streamID, After: outcome.resp.After}, nil); code != http.StatusNoContent {
		t.Fatalf("unchanged poll: got %d, want 204", code)
	}

	// Idempotent re-send of same snapshot succeeds; conflicting state at same position returns 409.
	if code := doHostJSONWithHeaders(t, srv.URL, "PUT", base+"/cursor/producer", token, nil,
		protocol.RelayCursorProducerRequest{
			ServerEpoch: demand.ServerEpoch,
			ProducerID:  producerID,
			OpSeq:       3,
			Grants:      []protocol.RelayCursorGrant{{IntentID: intent.IntentID, HostSessionID: "sess-1"}},
			Snapshot:    &snap1,
		}, &prodResp); code != http.StatusOK {
		t.Fatalf("idempotent snapshot: got %d, want 200", code)
	}
	conflictSnap := snap1
	conflictSnap.ShapeID = 32649
	if code := doHostJSONWithHeaders(t, srv.URL, "PUT", base+"/cursor/producer", token, nil,
		protocol.RelayCursorProducerRequest{
			ServerEpoch: demand.ServerEpoch,
			ProducerID:  producerID,
			OpSeq:       4,
			Grants:      []protocol.RelayCursorGrant{{IntentID: intent.IntentID, HostSessionID: "sess-1"}},
			Snapshot:    &conflictSnap,
		}, nil); code != http.StatusConflict {
		t.Fatalf("conflicting same-pos snapshot: got %d, want 409", code)
	}

	// Stale op_seq and competing producer ID both return 409.
	if code := doHostJSONWithHeaders(t, srv.URL, "PUT", base+"/cursor/producer", token, nil,
		protocol.RelayCursorProducerRequest{
			ServerEpoch: demand.ServerEpoch,
			ProducerID:  producerID,
			OpSeq:       3,
			Grants:      []protocol.RelayCursorGrant{{IntentID: intent.IntentID, HostSessionID: "sess-1"}},
		}, nil); code != http.StatusConflict {
		t.Fatalf("stale op_seq: got %d, want 409", code)
	}
	if code := doHostJSONWithHeaders(t, srv.URL, "PUT", base+"/cursor/producer", token, nil,
		protocol.RelayCursorProducerRequest{
			ServerEpoch: demand.ServerEpoch,
			ProducerID:  "other_producer_98765432",
			OpSeq:       1,
			Grants:      []protocol.RelayCursorGrant{{IntentID: intent.IntentID, HostSessionID: "sess-1"}},
		}, nil); code != http.StatusConflict {
		t.Fatalf("competing producer: got %d, want 409", code)
	}

	// Subsequent stream report omitting cursor_stream_id revokes eligibility immediately.
	if code, _, _ := doClientSignedJSON(t, srv.URL, "PUT", base+"/clients/self/stream", key, fp,
		protocol.ClientStreamReport{Route: "relay_ipv4"}, nil); code != http.StatusNoContent {
		t.Fatalf("clear stream report: got %d, want 204", code)
	}
	pollResp = protocol.RelayCursorPollResponse{}
	if code, _, _ := doClientSignedJSON(t, srv.URL, "POST", base+"/clients/self/cursor/poll", key, fp,
		protocol.RelayCursorPollRequest{StreamID: streamID}, &pollResp); code != http.StatusOK || pollResp.State != protocol.RelayCursorStateUnavailable {
		t.Fatalf("poll after omitting cursor_stream_id: code=%d resp=%+v", code, pollResp)
	}
}

func TestRelayCursorRevocationRotationExpiryAndIsolation(t *testing.T) {
	handler, srv, st, host, token, key, fp := setupRelayCursorTestEnv(t)
	base := "/api/v2/hosts/" + host.HostID
	streamID := "stream_revoke_01234567"

	var clockMu sync.Mutex
	now := time.Now()
	handler.nowFunc = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	// Oversized body (> 512 B) rejected before decoding.
	big := map[string]string{"stream_id": streamID, "after": strings.Repeat("a", 600)}
	if code, _, _ := doClientSignedJSON(t, srv.URL, "POST", base+"/clients/self/cursor/poll", key, fp, big, nil); code != http.StatusBadRequest {
		t.Fatalf("oversized poll body: got %d, want 400", code)
	}

	// Unpaired client cannot poll.
	rogueKey, _, rogueFP := makeClientIdentity(t)
	if code, _, _ := doClientSignedJSON(t, srv.URL, "POST", base+"/clients/self/cursor/poll", rogueKey, rogueFP,
		protocol.RelayCursorPollRequest{StreamID: streamID}, nil); code != http.StatusUnauthorized {
		t.Fatalf("unpaired poll: got %d, want 401", code)
	}

	// Report + initial poll -> enter long-poll wait -> revoke client mid-wait -> waiter gets 401 immediately!
	if code, _, _ := doClientSignedJSON(t, srv.URL, "PUT", base+"/clients/self/stream", key, fp,
		protocol.ClientStreamReport{Route: "relay_ipv6", CursorStreamID: streamID}, nil); code != http.StatusNoContent {
		t.Fatalf("stream report: got %d", code)
	}
	var initPoll protocol.RelayCursorPollResponse
	if code, _, _ := doClientSignedJSON(t, srv.URL, "POST", base+"/clients/self/cursor/poll", key, fp,
		protocol.RelayCursorPollRequest{StreamID: streamID}, &initPoll); code != http.StatusOK {
		t.Fatalf("init poll: got %d", code)
	}

	handler.relayCursor.pollWait = 3 * time.Second
	revokedCodeCh := make(chan int, 1)
	go func() {
		code, _, _ := doClientSignedJSON(t, srv.URL, "POST", base+"/clients/self/cursor/poll", key, fp,
			protocol.RelayCursorPollRequest{StreamID: streamID, After: initPoll.After}, nil)
		revokedCodeCh <- code
	}()
	time.Sleep(40 * time.Millisecond)
	if code := doHostJSONWithHeaders(t, srv.URL, "DELETE", base+"/clients/"+fp, token, nil, nil, nil); code != http.StatusOK {
		t.Fatalf("revoke client: got %d", code)
	}
	select {
	case code := <-revokedCodeCh:
		if code != http.StatusUnauthorized {
			t.Fatalf("revoked waiting poll got %d, want 401", code)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("revoked waiting poll did not wake up promptly")
	}

	// Pair a second client to verify replay-cache isolation & TTL expiry sweep.
	code2, _, _, err := st.CreatePairCode(host.HostID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	key2, cert2, fp2 := makeClientIdentity(t)
	if _, _, err := st.ClaimPairCode(code2, "Tablet2", cert2); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := doClientSignedJSON(t, srv.URL, "PUT", base+"/clients/self/stream", key2, fp2,
		protocol.ClientStreamReport{Route: "relay_ipv4", CursorStreamID: streamID}, nil); code != http.StatusNoContent {
		t.Fatalf("client2 stream report: got %d", code)
	}
	if code, _, _ := doClientSignedJSON(t, srv.URL, "POST", base+"/clients/self/cursor/poll", key2, fp2,
		protocol.RelayCursorPollRequest{StreamID: streamID}, nil); code != http.StatusOK {
		t.Fatalf("client2 poll: got %d", code)
	}

	// Fill cursor replay cache completely and confirm regular GET /lan still works (200)!
	handler.relayCursor.replay = protocol.NewReplayCache(1, 91)
	_ = handler.relayCursor.replay.CheckAndMarkForOwner("other", "filled", now)
	if code, _, _ := doClientSignedJSON(t, srv.URL, "POST", base+"/clients/self/cursor/poll", key2, fp2,
		protocol.RelayCursorPollRequest{StreamID: streamID}, nil); code != http.StatusTooManyRequests {
		t.Fatalf("full cursor replay cache: got %d, want 429", code)
	}
	var lan protocol.LanRouteResponse
	if code, _, _ := doClientSignedJSON(t, srv.URL, "GET", base+"/lan", key2, fp2, nil, &lan); code != http.StatusOK {
		t.Fatalf("regular GET /lan failed under saturated cursor replay cache: %d", code)
	}

	// Advance past stream TTL and verify sweep cleans host bucket completely.
	advance(20 * time.Second)
	handler.relayCursor.Sweep(handler.nowFunc())
	if demand := handler.relayCursor.PendingDemand(host.HostID, handler.nowFunc()); demand != nil {
		t.Fatalf("expected expired demand to be swept, got %+v", demand)
	}

	// Rotate host token: old token MUST be rejected with 401 (never returning 409 intents)
	// and existing relay cursor state is cleared immediately.
	var rotated protocol.EnrollHostResponse
	if code := doHostJSONWithHeaders(t, srv.URL, "POST", base+"/rotate", token, nil,
		protocol.RotateHostRequest{Name: "Host"}, &rotated); code != http.StatusOK || rotated.HostToken == "" {
		t.Fatalf("rotate host: code=%d", code)
	}
	if code, _, _ := doClientSignedJSON(t, srv.URL, "PUT", base+"/clients/self/stream", key2, fp2,
		protocol.ClientStreamReport{Route: "relay_ipv4", CursorStreamID: streamID}, nil); code != http.StatusNoContent {
		t.Fatalf("post-rotate stream report: got %d", code)
	}
	handler.relayCursor.replay = protocol.NewReplayCache(relayCursorReplayEntries, relayCursorReplayTTL)
	if code, _, _ := doClientSignedJSON(t, srv.URL, "POST", base+"/clients/self/cursor/poll", key2, fp2,
		protocol.RelayCursorPollRequest{StreamID: streamID}, nil); code != http.StatusOK {
		t.Fatalf("post-rotate poll: got %d", code)
	}
	if code := doHostJSONWithHeaders(t, srv.URL, "PUT", base+"/cursor/producer", token, nil,
		protocol.RelayCursorProducerRequest{
			ServerEpoch: "stale_epoch_0000",
			ProducerID:  "old_producer_01234567",
			OpSeq:       1,
			Grants:      []protocol.RelayCursorGrant{},
		}, nil); code != http.StatusUnauthorized {
		t.Fatalf("old token producer after rotation got %d, want 401", code)
	}
}
