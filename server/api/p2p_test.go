package api

import (
	"crypto"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"audesk/protocol"
	"audesk/server/store"
)

func TestP2PSessionIsScopedAndRevocable(t *testing.T) {
	st, err := store.Open(t.TempDir(), "")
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
	pair := func() (crypto.Signer, string) {
		t.Helper()
		code, _, _, err := st.CreatePairCode(host.HostID, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		key, cert, fingerprint := makeClientIdentity(t)
		if _, _, err := st.ClaimPairCode(code, "Tablet", cert); err != nil {
			t.Fatal(err)
		}
		return key, fingerprint
	}
	key, fingerprint := pair()
	otherKey, other := pair()
	stun := []string{"stun:127.0.0.1:13478", "stun:127.0.0.1:13479"}
	handler := NewServer(Config{P2PSTUN: stun}, st, nil, nil)
	server := httptest.NewServer(handler)
	defer server.Close()
	base := "/api/v2/hosts/" + host.HostID
	p2p := base + "/p2p"
	client := func(method, path string, body, out any, expected int) {
		t.Helper()
		code, _, _ := doClientSignedJSON(t, server.URL, method, path, key, fingerprint, body, out)
		if code != expected {
			t.Fatalf("%s %s: got %d, want %d", method, path, code, expected)
		}
	}
	var lan protocol.LanRouteResponse
	client("GET", base+"/lan", nil, &lan, http.StatusOK)
	if len(lan.P2PSTUN) != 0 {
		t.Fatal("host advertised before the worker connected")
	}
	if status := doHostJSON(t, server.URL, "GET", p2p+"/inbox", token, nil, new(protocol.P2PInbox)); status != http.StatusOK {
		t.Fatalf("inbox: %d", status)
	}
	client("GET", base+"/lan", nil, &lan, http.StatusOK)
	if len(lan.P2PSTUN) != 2 {
		t.Fatal("host capability missing")
	}
	description := protocol.ICEDescription{Username: "test", Password: strings.Repeat("a", 24),
		Fingerprint: strings.Repeat("ab", 32), Candidates: []string{"candidate"}}
	var ticket protocol.P2PSession
	client("POST", p2p, protocol.P2POffer{Description: description}, &ticket, http.StatusCreated)
	session := p2p + "/" + ticket.ID
	if code, _, _ := doClientSignedJSON(t, server.URL, "GET", session, otherKey, other, nil, nil); code != http.StatusNotFound {
		t.Fatalf("another paired client could read the session: %d", code)
	}
	client("PUT", session, nil, nil, http.StatusConflict)
	if status := doHostJSON(t, server.URL, "POST", session+"/answer", token, description, nil); status != http.StatusNoContent {
		t.Fatalf("answer: %d", status)
	}
	var answer protocol.P2PSession
	client("GET", session, nil, &answer, http.StatusOK)
	if answer.Answer == nil || answer.Offer != nil {
		t.Fatal("incorrect client snapshot")
	}
	client("PUT", session, nil, nil, http.StatusNoContent)
	client("DELETE", session, nil, nil, http.StatusNoContent)
	client("GET", session, nil, nil, http.StatusNotFound)
	client("POST", p2p, protocol.P2POffer{Description: description, Deep: true}, &ticket, http.StatusCreated)
	if status := doHostJSON(t, server.URL, "DELETE", base+"/clients/"+fingerprint, token, nil, nil); status != http.StatusOK {
		t.Fatalf("revoke: %d", status)
	}
	var inbox protocol.P2PInbox
	if status := doHostJSON(t, server.URL, "GET", p2p+"/inbox", token, nil, &inbox); status != http.StatusOK || len(inbox.Sessions) != 0 {
		t.Fatal("revoked session remains in the host inbox")
	}
}
