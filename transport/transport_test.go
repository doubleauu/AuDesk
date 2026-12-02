package transport

import (
	"bytes"
	"context"
	"encoding/binary"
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

func TestRelayCarriesAuthenticatedQUICAndEnforcesPin(t *testing.T) {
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

	t.Run("mismatched fingerprint rejected", func(t *testing.T) {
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

		hostErrCh := make(chan error, 1)
		go func() {
			_, err := hostSess.Connect(relayAddr4, sid, hostTok, clientSess.Fingerprint(), protocol.RelayRoleHost, 3*time.Second)
			hostErrCh <- err
		}()
		badFP := strings.Repeat("0", 64)
		_, clientErr := clientSess.Connect(relayAddr4, sid, clientTok, badFP, protocol.RelayRoleClient, 3*time.Second)
		if clientErr == nil {
			t.Fatal("expected handshake failure with mismatched host fingerprint")
		}
		hostSess.Close()
		<-hostErrCh
	})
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

	// Management port 47990 must never be forwarded.
	restricted, err := connection.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = restricted.SetDeadline(time.Now().Add(time.Second))
	_, _ = restricted.Write(portHeader(47990))
	if _, err = restricted.Read(make([]byte, 1)); err == nil {
		t.Fatal("management port 47990 was accepted")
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
