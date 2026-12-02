package transport

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"audesk/protocol"
	"audesk/server/relay"

	"github.com/quic-go/quic-go"
)

func TestDirectICECarriesAuthenticatedQUIC(t *testing.T) {
	client, err := NewICESession("", true)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	host, err := NewICESession("", true)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()

	offer, err := client.Gather(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := host.Gather(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}

	tcp, audio := startMockApollo(t)
	hostReady := make(chan error, 1)
	go func() {
		conn, err := host.Connect(offer, false, 5*time.Second)
		hostReady <- err
		if err == nil {
			_ = serveHost(conn,
				map[uint16]uint16{47984: uint16(tcp.Addr().(*net.TCPAddr).Port)},
				map[uint16]uint16{48000: uint16(audio.LocalAddr().(*net.UDPAddr).Port)},
			)
		}
	}()

	conn, err := client.Connect(answer, true, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-hostReady; err != nil {
		t.Fatal(err)
	}
	if err := WaitDatagram(conn); err != nil {
		t.Fatal(err)
	}
	if client.SelectedPath() == "" || host.SelectedPath() == "" {
		t.Fatal("ICE selected path is missing")
	}
	verifyForwarding(t, conn, tcp, audio)
}

func TestRelayCarriesAuthenticatedQUICAndFallbackAfterQUICFailure(t *testing.T) {
	relSrv, err := relay.Start(0, 16)
	if err != nil {
		t.Fatal(err)
	}
	defer relSrv.Close()

	relayAddr4 := fmt.Sprintf("127.0.0.1:%d", relSrv.Addr4().Port)

	t.Run("valid mutual pin over IPv4 relay", func(t *testing.T) {
		runRelayE2E(t, relSrv, relayAddr4, relayAddr4)
	})

	if relSrv.Addr6() != nil {
		t.Run("cross-family IPv6 client to IPv4 host relay", func(t *testing.T) {
			if !supportsIPv6UDPLoopback() {
				t.Skip("host network stack does not deliver IPv6 loopback UDP packets")
			}
			relayAddr6 := fmt.Sprintf("[::1]:%d", relSrv.Addr6().Port)
			runRelayE2E(t, relSrv, relayAddr4, relayAddr6)
		})
	}

	t.Run("retry succeeds on second target after first target ACK then QUIC failure", func(t *testing.T) {
		// Regression test for review #15: first target completes Relay ACK,
		// then QUIC fails (bad peer / timeout); same RelaySession must remain
		// reusable on a second target with the same announced certificate!
		sid1, hostTok1, _, err := relSrv.Allocate(30 * time.Second)
		if err != nil {
			t.Fatal(err)
		}
		hostSess, err := NewRelaySession()
		if err != nil {
			t.Fatal(err)
		}
		defer hostSess.Close()

		// Attempt 1: ACK succeeds against relSrv, no client joins so QUIC times out.
		_, err = hostSess.Connect(relayAddr4, sid1, hostTok1, strings.Repeat("a", 64), protocol.RelayRoleHost, 350*time.Millisecond)
		if err == nil || errors.Is(err, ErrRelayBindFailed) {
			t.Fatalf("expected post-bind QUIC error, got %v", err)
		}

		// Attempt 2: Reuse the SAME hostSess (same fingerprint!) against a working peer.
		sid2, hostTok2, clientTok2, err := relSrv.Allocate(30 * time.Second)
		if err != nil {
			t.Fatal(err)
		}
		clientSess, err := NewRelaySession()
		if err != nil {
			t.Fatal(err)
		}
		defer clientSess.Close()

		hostDone := make(chan error, 1)
		go func() {
			conn, err := hostSess.Connect(relayAddr4, sid2, hostTok2, clientSess.Fingerprint(), protocol.RelayRoleHost, 4*time.Second)
			hostDone <- err
			if err == nil {
				for {
					d, err := conn.ReceiveDatagram(conn.Context())
					if err != nil {
						return
					}
					_ = conn.SendDatagram(d)
				}
			}
		}()

		cliConn, err := clientSess.Connect(relayAddr4, sid2, clientTok2, hostSess.Fingerprint(), protocol.RelayRoleClient, 4*time.Second)
		if err != nil {
			t.Fatalf("second attempt client connect failed: %v", err)
		}
		if err := <-hostDone; err != nil {
			t.Fatalf("second attempt host reuse failed: %v", err)
		}
		if err := WaitDatagram(cliConn); err != nil {
			t.Fatalf("second attempt datagram echo failed: %v", err)
		}
	})

	t.Run("parent context cancel terminates active relay tunnel", func(t *testing.T) {
		sid, hostTok, clientTok, err := relSrv.Allocate(30 * time.Second)
		if err != nil {
			t.Fatal(err)
		}
		parentCtx, parentCancel := context.WithCancel(context.Background())
		hostSess, err := NewRelaySessionContext(parentCtx)
		if err != nil {
			t.Fatal(err)
		}
		clientSess, err := NewRelaySession()
		if err != nil {
			t.Fatal(err)
		}
		defer clientSess.Close()

		hostConnCh := make(chan *quic.Conn, 1)
		go func() {
			c, err := hostSess.Connect(relayAddr4, sid, hostTok, clientSess.Fingerprint(), protocol.RelayRoleHost, 4*time.Second)
			if err == nil {
				hostConnCh <- c
			}
		}()
		cliConn, err := clientSess.Connect(relayAddr4, sid, clientTok, hostSess.Fingerprint(), protocol.RelayRoleClient, 4*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		hostConn := <-hostConnCh
		parentCancel()
		select {
		case <-hostConn.Context().Done():
		case <-time.After(2 * time.Second):
			t.Fatal("host QUIC conn did not close on parent context cancel")
		}
		select {
		case <-cliConn.Context().Done():
		case <-time.After(2 * time.Second):
			t.Fatal("client QUIC conn did not observe close")
		}
	})
}

func TestRelayBindTimeout(t *testing.T) {
	sink, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	for _, tc := range []struct {
		name         string
		parent, want time.Duration
	}{
		{"blackholed relay", 10 * time.Second, 2 * time.Second},
		{"short parent deadline", 150 * time.Millisecond, 150 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), tc.parent)
			defer cancel()
			session, err := NewRelaySessionContext(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			start := time.Now()
			_, err = session.Connect(sink.LocalAddr().String(), strings.Repeat("ab", protocol.RelaySessionIDLen),
				strings.Repeat("cd", protocol.RelayTokenLen), strings.Repeat("ef", 32), protocol.RelayRoleClient, 10*time.Second)
			if !errors.Is(err, ErrRelayBindFailed) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected bind deadline, got %v", err)
			}
			if elapsed := time.Since(start); elapsed < tc.want-100*time.Millisecond || elapsed > tc.want+500*time.Millisecond {
				t.Fatalf("bind took %s, expected %s", elapsed, tc.want)
			}
		})
	}
}

func TestProductionAllowlistRejectsManagementPortImmediately(t *testing.T) {
	// Verify all 6 production allowlist ports (3 TCP + 3 UDP) explicitly (#37).
	for _, allowed := range []uint16{47984, 47989, 48010} {
		if !allowedTCP(allowed) {
			t.Fatalf("expected streaming TCP port %d allowed", allowed)
		}
	}
	if len(udpPorts) != 3 || udpPorts[0] != 47998 || udpPorts[1] != 47999 || udpPorts[2] != 48000 {
		t.Fatalf("unexpected production UDP port allowlist: %v", udpPorts)
	}
	for _, denied := range []uint16{0, 22, 80, 443, 3389, 47990, 47991} {
		if allowedTCP(denied) {
			t.Fatalf("disallowed port %d was permitted", denied)
		}
	}

	// Verify ServeHost resets a stream targeting 47990 with explicit QUIC StreamError (not timeout!).
	relSrv, err := relay.Start(0, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer relSrv.Close()
	addr := fmt.Sprintf("127.0.0.1:%d", relSrv.Addr4().Port)
	sid, hostTok, clientTok, err := relSrv.Allocate(30 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	hostSess, _ := NewRelaySession()
	defer hostSess.Close()
	cliSess, _ := NewRelaySession()
	defer cliSess.Close()

	go func() {
		if c, err := hostSess.Connect(addr, sid, hostTok, cliSess.Fingerprint(), protocol.RelayRoleHost, 4*time.Second); err == nil {
			_ = ServeHost(c)
		}
	}()
	conn, err := cliSess.Connect(addr, sid, clientTok, hostSess.Fingerprint(), protocol.RelayRoleClient, 4*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	stream, err := conn.OpenStreamSync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_ = stream.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = stream.Write(portHeader(47990))
	start := time.Now()
	_, readErr := stream.Read(make([]byte, 1))
	elapsed := time.Since(start)
	if readErr == nil {
		t.Fatal("management port 47990 was accepted by production ServeHost")
	}
	var streamErr *quic.StreamError
	if !errors.As(readErr, &streamErr) {
		t.Fatalf("expected explicit QUIC StreamError reset for 47990, got %T: %v (elapsed=%s)", readErr, readErr, elapsed)
	}
}

func TestUDPSlotResistsLocalPeerHijack(t *testing.T) {
	s := &slot{}
	now := time.Now()
	legit := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 51001}
	attacker := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 51002}

	if !s.acceptOrLockPeer(legit, now) {
		t.Fatal("first peer should lock")
	}
	if s.acceptOrLockPeer(attacker, now.Add(time.Second)) {
		t.Fatal("second local peer hijacked active UDP slot")
	}
	if !s.acceptOrLockPeer(legit, now.Add(2*time.Second)) {
		t.Fatal("legitimate peer should remain accepted")
	}
	if !s.writeAt([]byte("downlink-ok"), now.Add(3*time.Second)) {
		t.Fatal("downlink to active peer should be accepted")
	}
	// Downlink after idle expiry MUST drop and clear expired peer (#23).
	if s.writeAt([]byte("downlink-expired"), now.Add(2*time.Second+udpPeerLockExpiry+time.Second)) {
		t.Fatal("downlink to expired peer was not dropped")
	}
	if !s.acceptOrLockPeer(attacker, now.Add(2*time.Second+udpPeerLockExpiry+2*time.Second)) {
		t.Fatal("expired slot should allow new peer after idle timeout")
	}
}

func runRelayE2E(t *testing.T, relSrv *relay.Server, hostRelayAddr, clientRelayAddr string) {
	t.Helper()
	sid, hostTok, clientTok, err := relSrv.Allocate(30 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	hostSess, err := NewRelaySession()
	if err != nil {
		t.Fatal(err)
	}
	defer hostSess.Close()
	clientSess, err := NewRelaySession()
	if err != nil {
		t.Fatal(err)
	}
	defer clientSess.Close()

	tcp, audio := startMockApollo(t)
	hostReady := make(chan error, 1)
	go func() {
		conn, err := hostSess.Connect(hostRelayAddr, sid, hostTok, clientSess.Fingerprint(), protocol.RelayRoleHost, 5*time.Second)
		hostReady <- err
		if err == nil {
			_ = serveHost(conn,
				map[uint16]uint16{47984: uint16(tcp.Addr().(*net.TCPAddr).Port)},
				map[uint16]uint16{48000: uint16(audio.LocalAddr().(*net.UDPAddr).Port)},
			)
		}
	}()

	conn, err := clientSess.Connect(clientRelayAddr, sid, clientTok, hostSess.Fingerprint(), protocol.RelayRoleClient, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-hostReady; err != nil {
		t.Fatal(err)
	}
	if err := WaitDatagram(conn); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(clientSess.SelectedPath(), "relay ") {
		t.Fatalf("unexpected relay path: %q", clientSess.SelectedPath())
	}
	verifyForwarding(t, conn, tcp, audio)
}

func supportsIPv6UDPLoopback() bool {
	srv, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback, Port: 0})
	if err != nil {
		return false
	}
	defer srv.Close()
	cli, err := net.DialUDP("udp6", nil, srv.LocalAddr().(*net.UDPAddr))
	if err != nil {
		return false
	}
	defer cli.Close()
	if _, err := cli.Write([]byte("ping")); err != nil {
		return false
	}
	_ = srv.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	var buf [16]byte
	n, _, err := srv.ReadFromUDP(buf[:])
	return err == nil && n == 4
}

func startMockApollo(t *testing.T) (net.Listener, *net.UDPConn) {
	t.Helper()
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tcp.Close() })
	audio, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = audio.Close() })
	return tcp, audio
}

func verifyForwarding(t *testing.T, connection *quic.Conn, tcp net.Listener, audio *net.UDPConn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	probe := bytes.Repeat([]byte{0x5a}, 1024)
	go func() {
		socket, err := tcp.Accept()
		if err == nil {
			defer socket.Close()
			_, _ = io.Copy(socket, socket)
		}
	}()
	stream, err := connection.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = stream.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err = stream.Write(append(portHeader(47984), probe...)); err != nil {
		t.Fatal(err)
	}
	_ = stream.Close()
	if actual, err := io.ReadAll(stream); err != nil || !bytes.Equal(actual, probe) {
		t.Fatalf("TCP payload len %d, err %v", len(actual), err)
	}

	// Management port 47990 must be actively reset (QUIC StreamError), never timed out or accepted.
	restricted, err := connection.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = restricted.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = restricted.Write(portHeader(47990))
	_, err = restricted.Read(make([]byte, 1))
	var streamErr *quic.StreamError
	if !errors.As(err, &streamErr) {
		t.Fatalf("management port 47990 expected QUIC StreamError reset, got %v", err)
	}

	go func() {
		var packet [1200]byte
		if size, peer, err := audio.ReadFromUDP(packet[:]); err == nil {
			_, _ = audio.WriteToUDP(packet[:size], peer)
		}
	}()
	if err := connection.SendDatagram(append(portHeader(48000), probe...)); err != nil {
		t.Fatal(err)
	}
	actual, err := connection.ReceiveDatagram(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(actual) != 2+len(probe) || binary.BigEndian.Uint16(actual) != 48000 || !bytes.Equal(actual[2:], probe) {
		t.Fatalf("UDP datagram echo mismatch: len=%d", len(actual))
	}
}

func TestAllThreeProductionUDPPortsRoundTrip(t *testing.T) {
	relSrv, err := relay.Start(0, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer relSrv.Close()
	addr := fmt.Sprintf("127.0.0.1:%d", relSrv.Addr4().Port)
	sid, hostTok, clientTok, err := relSrv.Allocate(30 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	hostSess, _ := NewRelaySession()
	defer hostSess.Close()
	cliSess, _ := NewRelaySession()
	defer cliSess.Close()

	udpTargets := map[uint16]uint16{}
	for _, p := range udpPorts {
		sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sock.Close() })
		udpTargets[p] = uint16(sock.LocalAddr().(*net.UDPAddr).Port)
		go func(u *net.UDPConn) {
			var buf [1200]byte
			for {
				n, peer, err := u.ReadFromUDP(buf[:])
				if err != nil {
					return
				}
				_, _ = u.WriteToUDP(buf[:n], peer)
			}
		}(sock)
	}

	go func() {
		if c, err := hostSess.Connect(addr, sid, hostTok, cliSess.Fingerprint(), protocol.RelayRoleHost, 4*time.Second); err == nil {
			_ = serveHost(c, map[uint16]uint16{}, udpTargets)
		}
	}()
	conn, err := cliSess.Connect(addr, sid, clientTok, hostSess.Fingerprint(), protocol.RelayRoleClient, 4*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := WaitDatagram(conn); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	for _, p := range []uint16{47998, 47999, 48000} {
		payload := []byte(fmt.Sprintf("media-udp-port-%d", p))
		if err := conn.SendDatagram(append(portHeader(p), payload...)); err != nil {
			t.Fatalf("send UDP port %d: %v", p, err)
		}
		got, err := conn.ReceiveDatagram(ctx)
		if err != nil {
			t.Fatalf("recv UDP port %d: %v", p, err)
		}
		if binary.BigEndian.Uint16(got) != p || !bytes.Equal(got[2:], payload) {
			t.Fatalf("UDP port %d echo mismatch: got port=%d payload=%q", p, binary.BigEndian.Uint16(got), string(got[2:]))
		}
	}
}
