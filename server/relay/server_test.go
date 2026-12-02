package relay

import (
	"bytes"
	"net"
	"testing"
	"time"

	"audesk/protocol"
)

func TestRelayAuthForwardAndNATRebind(t *testing.T) {
	srv, err := Start(0, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	sidHex, hostTokHex, clientTokHex, err := srv.Allocate(30 * time.Second)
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
	badBind := protocol.EncodeBindFrame(protocol.RelayRoleClient, sid, wrongTok)
	_, _ = clientConn1.Write(badBind[:])
	_ = clientConn1.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	var ackBuf [64]byte
	if _, err := clientConn1.Read(ackBuf[:]); err == nil {
		t.Fatal("invalid token received ACK")
	}

	// Bind host and client1 properly.
	mustBind(t, hostConn, protocol.RelayRoleHost, sid, hostTok)
	mustBind(t, clientConn1, protocol.RelayRoleClient, sid, clientTok)

	// Send data client1 -> host.
	sendData(t, clientConn1, sid, []byte("ping-1"))
	if got := recvData(t, hostConn, sid); !bytes.Equal(got, []byte("ping-1")) {
		t.Fatalf("got %q want ping-1", got)
	}

	// Simulate NAT rebind: client moves to a new UDP socket and re-binds with valid token.
	clientConn2, _ := net.DialUDP("udp4", nil, serverAddr)
	defer clientConn2.Close()
	mustBind(t, clientConn2, protocol.RelayRoleClient, sid, clientTok)

	// Host replies -> must arrive at clientConn2!
	sendData(t, hostConn, sid, []byte("pong-2"))
	if got := recvData(t, clientConn2, sid); !bytes.Equal(got, []byte("pong-2")) {
		t.Fatalf("got %q want pong-2", got)
	}
	if srv.Stats().TotalRelayed == 0 {
		t.Fatal("expected non-zero relayed byte count")
	}
}

func TestRelaySweepEvictsExpired(t *testing.T) {
	srv, err := Start(0, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	_, _, _, err = srv.Allocate(10 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if srv.Stats().ActiveSessions != 1 {
		t.Fatalf("want 1 session, got %d", srv.Stats().ActiveSessions)
	}
	srv.sweep(time.Now().Add(DefaultUnclaimedTTL + time.Second))
	if srv.Stats().ActiveSessions != 0 {
		t.Fatalf("expected unclaimed session evicted, got %d", srv.Stats().ActiveSessions)
	}
}

func mustBind(t *testing.T, conn *net.UDPConn, role byte, sid protocol.RelaySessionID, tok protocol.RelayToken) {
	t.Helper()
	frame := protocol.EncodeBindFrame(role, sid, tok)
	if _, err := conn.Write(frame[:]); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	var buf [64]byte
	n, err := conn.Read(buf[:])
	if err != nil {
		t.Fatal(err)
	}
	gotID, ok := protocol.DecodeAckFrame(buf[:n])
	if !ok || gotID != sid {
		t.Fatalf("invalid ACK frame: ok=%v", ok)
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
