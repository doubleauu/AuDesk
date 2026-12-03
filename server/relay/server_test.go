package relay

import (
	"bytes"
	"errors"
	"net"
	"testing"
	"time"

	"audesk/protocol"
)

func TestRebindHintRequiresKnownSessionBoundPeerAndMinimumFrame(t *testing.T) {
	srv, err := Start(0, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	idHex, hostTokenHex, clientTokenHex, err := srv.Allocate(0)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := protocol.ParseRelaySessionID(idHex)
	hostToken, _ := protocol.ParseRelayToken(hostTokenHex)
	clientToken, _ := protocol.ParseRelayToken(clientTokenHex)
	dial := func() *net.UDPConn {
		t.Helper()
		conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: srv.Addr4().Port})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	host, client, moved := dial(), dial(), dial()
	expectSilence := func(conn *net.UDPConn) {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		var raw [64]byte
		var netErr net.Error
		if n, err := conn.Read(raw[:]); !errors.As(err, &netErr) || !netErr.Timeout() {
			t.Fatalf("expected timeout, got %d bytes and %v", n, err)
		}
	}
	expectHint := func(conn *net.UDPConn) time.Time {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		var raw [64]byte
		n, err := conn.Read(raw[:])
		if got, ok := protocol.DecodeHintFrame(raw[:n]); err != nil || !ok || got != id {
			t.Fatalf("expected session hint, got %d bytes and %v", n, err)
		}
		return time.Now()
	}
	payload := bytes.Repeat([]byte{'v'}, 40-protocol.RelayDataHeaderLen)
	unknownID := id
	unknownID[0] ^= 1
	sendData(t, moved, id, payload)
	expectSilence(moved) // The session exists but neither role is bound.
	mustBind(t, host, protocol.RelayRoleHost, id, 1, hostToken)
	sendData(t, moved, unknownID, payload)
	expectSilence(moved)
	sendData(t, moved, id, payload[:len(payload)-1])
	expectSilence(moved)
	sendData(t, host, id, payload)
	expectSilence(host) // The sender is already bound, even though its destination is absent.

	sendData(t, moved, id, payload)
	firstHint := expectHint(moved) // Exactly 40 bytes and only one bound role suffice.
	sendData(t, client, id, payload)
	expectSilence(client) // A different source port shares the same session rate limit.
	time.Sleep(time.Until(firstHint.Add(relayHintInterval)))
	mustBind(t, client, protocol.RelayRoleClient, id, 1, clientToken)
	sendData(t, moved, id, payload)
	expectHint(moved)
	expectSilence(host)
	if got := srv.Stats().TotalRelayed; got != 0 {
		t.Fatalf("hint traffic was forwarded: %d bytes", got)
	}
	wrongToken := clientToken
	wrongToken[0] ^= 1
	forged := protocol.EncodeBindFrame(protocol.RelayRoleClient, id, 2, wrongToken)
	if _, err := moved.Write(forged[:]); err != nil {
		t.Fatal(err)
	}
	expectSilence(moved)
	sendData(t, host, id, payload)
	if got := recvData(t, client, id); !bytes.Equal(got, payload) {
		t.Fatal("old client stopped receiving before authenticated rebind")
	}
	mustBind(t, moved, protocol.RelayRoleClient, id, 2, clientToken)
	sendData(t, host, id, payload)
	if got := recvData(t, moved, id); !bytes.Equal(got, payload) {
		t.Fatal("new client did not receive after authenticated rebind")
	}
}

func TestRelayAuthReplayProtectionNATRebindAndRevoke(t *testing.T) {
	srv, err := Start(0, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	sidHex, hostTokHex, clientTokHex, err := srv.AllocateFor("host1", "client1", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	sid, _ := protocol.ParseRelaySessionID(sidHex)
	hostTok, _ := protocol.ParseRelayToken(hostTokHex)
	clientTok, _ := protocol.ParseRelayToken(clientTokHex)
	wrongTok := clientTok
	wrongTok[0] ^= 0xff

	serverAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: srv.Addr4().Port}
	hostConn, _ := net.DialUDP("udp4", nil, serverAddr)
	defer hostConn.Close()
	clientConn1, _ := net.DialUDP("udp4", nil, serverAddr)
	defer clientConn1.Close()

	// Wrong token must NOT receive an ACK.
	badBind := protocol.EncodeBindFrame(protocol.RelayRoleClient, sid, 1, wrongTok)
	_, _ = clientConn1.Write(badBind[:])
	_ = clientConn1.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	var ackBuf [64]byte
	if _, err := clientConn1.Read(ackBuf[:]); err == nil {
		t.Fatal("invalid token received ACK")
	}

	// Bind host (seq=1) and client1 (seq=1).
	mustBind(t, hostConn, protocol.RelayRoleHost, sid, 1, hostTok)
	mustBind(t, clientConn1, protocol.RelayRoleClient, sid, 1, clientTok)

	// Replaying exact same bind frame (seq=1) from another socket must be rejected (#16)!
	attackerConn, _ := net.DialUDP("udp4", nil, serverAddr)
	defer attackerConn.Close()
	replayed := protocol.EncodeBindFrame(protocol.RelayRoleClient, sid, 1, clientTok)
	_, _ = attackerConn.Write(replayed[:])
	_ = attackerConn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if _, err := attackerConn.Read(ackBuf[:]); err == nil {
		t.Fatal("replayed bind sequence was accepted")
	}

	// Send data client1 -> host.
	sendData(t, clientConn1, sid, []byte("ping-1"))
	if got := recvData(t, hostConn, sid); !bytes.Equal(got, []byte("ping-1")) {
		t.Fatalf("got %q want ping-1", got)
	}

	// Legitimate NAT rebind uses strictly higher seq=2 -> succeeds!
	clientConn2, _ := net.DialUDP("udp4", nil, serverAddr)
	defer clientConn2.Close()
	mustBind(t, clientConn2, protocol.RelayRoleClient, sid, 2, clientTok)

	sendData(t, hostConn, sid, []byte("pong-2"))
	if got := recvData(t, clientConn2, sid); !bytes.Equal(got, []byte("pong-2")) {
		t.Fatalf("got %q want pong-2", got)
	}
	if srv.Stats().TotalRelayed == 0 {
		t.Fatal("expected non-zero relayed byte count")
	}

	// RevokeClient immediately drops active relay session (#07)!
	if n := srv.RevokeClient("host1", "client1"); n != 1 || srv.Stats().ActiveSessions != 0 {
		t.Fatalf("RevokeClient removed=%d active=%d", n, srv.Stats().ActiveSessions)
	}
}

func TestRelayPerClientQuotaAndSweep(t *testing.T) {
	srv, err := Start(0, 32)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	var ids []string
	for i := 0; i < DefaultMaxSessionsPerClient; i++ {
		id, _, _, err := srv.AllocateFor("hostA", "cliA", 10*time.Second)
		if err != nil {
			t.Fatalf("alloc %d failed: %v", i, err)
		}
		ids = append(ids, id)
	}
	// Exceeding per-client quota must fail (#22).
	if _, _, _, err := srv.AllocateFor("hostA", "cliA", 10*time.Second); err == nil {
		t.Fatal("expected per-client quota rejection")
	}
	// Release frees slot immediately.
	srv.Release(ids[0])
	if _, _, _, err := srv.AllocateFor("hostA", "cliA", 10*time.Second); err != nil {
		t.Fatalf("alloc after release failed: %v", err)
	}

	srv.sweep(time.Now().Add(DefaultUnclaimedTTL + time.Second))
	if srv.Stats().ActiveSessions != 0 {
		t.Fatalf("expected unclaimed sessions evicted, got %d", srv.Stats().ActiveSessions)
	}
}

func mustBind(t *testing.T, conn *net.UDPConn, role byte, sid protocol.RelaySessionID, seq uint64, tok protocol.RelayToken) {
	t.Helper()
	frame := protocol.EncodeBindFrame(role, sid, seq, tok)
	if _, err := conn.Write(frame[:]); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	var buf [64]byte
	n, err := conn.Read(buf[:])
	if err != nil {
		t.Fatal(err)
	}
	gotID, gotSeq, ok := protocol.DecodeAckFrame(buf[:n])
	if !ok || gotID != sid || gotSeq != seq {
		t.Fatalf("invalid ACK frame: ok=%v seq=%d", ok, gotSeq)
	}
}

func sendData(t *testing.T, conn *net.UDPConn, sid protocol.RelaySessionID, payload []byte) {
	t.Helper()
	buf := make([]byte, protocol.RelayDataHeaderLen+len(payload))
	protocol.WriteDataHeader(buf, sid)
	copy(buf[protocol.RelayDataHeaderLen:], payload)
	if _, err := conn.Write(buf); err != nil {
		t.Fatal(err)
	}
}

func recvData(t *testing.T, conn *net.UDPConn, sid protocol.RelaySessionID) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 2048)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	gotID, payload, ok := protocol.DecodeDataFrame(buf[:n])
	if !ok || gotID != sid {
		t.Fatalf("invalid data frame: ok=%v", ok)
	}
	return append([]byte(nil), payload...)
}

func TestRelayAuthenticatedCloseFreesQuotaImmediately(t *testing.T) {
	srv, err := Start(0, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	sidHex, _, clientTokHex, err := srv.AllocateFor("host1", "client1", 60*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	sid, _ := protocol.ParseRelaySessionID(sidHex)
	cliTok, _ := protocol.ParseRelayToken(clientTokHex)

	conn, err := net.DialUDP("udp4", nil, srv.Addr4())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Bind with seq=1, then send forged close (must ignore), then valid ADCL close with seq=2.
	bind := protocol.EncodeBindFrame(protocol.RelayRoleClient, sid, 1, cliTok)
	_, _ = conn.Write(bind[:])
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 64)
	if _, err := conn.Read(buf); err != nil {
		t.Fatalf("bind ack failed: %v", err)
	}

	badTok := cliTok
	badTok[0] ^= 0xff
	forgedClose := protocol.EncodeCloseFrame(protocol.RelayRoleClient, sid, 2, badTok)
	_, _ = conn.Write(forgedClose[:])
	time.Sleep(40 * time.Millisecond)
	if srv.Stats().ActiveSessions != 1 {
		t.Fatalf("forged ADCL close dropped session!")
	}

	validClose := protocol.EncodeCloseFrame(protocol.RelayRoleClient, sid, 2, cliTok)
	_, _ = conn.Write(validClose[:])
	deadline := time.Now().Add(time.Second)
	for srv.Stats().ActiveSessions != 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if srv.Stats().ActiveSessions != 0 {
		t.Fatalf("valid ADCL close did not release quota immediately: active=%d", srv.Stats().ActiveSessions)
	}
}
