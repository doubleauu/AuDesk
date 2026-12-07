package transport

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"audesk/protocol"
	"github.com/quic-go/quic-go"
)

type testCursorSource struct {
	updates chan protocol.CursorSnapshot
	ended   chan struct{}
}

func (s *testCursorSource) SubscribeCursor() (<-chan protocol.CursorSnapshot, func()) {
	return s.updates, func() { close(s.ended) }
}

func TestCursorStreamFlowControlLeavesForwardingIndependent(t *testing.T) {
	source := &testCursorSource{make(chan protocol.CursorSnapshot, 1), make(chan struct{})}
	first := protocol.CursorSnapshot{
		Version: protocol.CursorVersion, Generation: 1, Seq: 1, CursorState: protocol.UnknownCursor(),
	}
	source.updates <- first
	conn := cursorTestConnection(t, source)
	stream, err := conn.OpenStreamSync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_ = stream.SetDeadline(time.Now().Add(4 * time.Second))
	if _, err := stream.Write(portHeader(protocol.CursorStreamID)); err != nil {
		t.Fatal(err)
	}
	if err := protocol.WriteCursorSubscribe(stream); err != nil {
		t.Fatal(err)
	}
	if got, err := protocol.ReadCursorSnapshot(stream); err != nil || got != first {
		t.Fatalf("initial snapshot %v, %v", got, err)
	}
	next := first
	next.Seq++
	next.ShapeID = 32513
	source.updates <- next

	// Neither the stalled receipt nor another attempt at subscribing may
	// strand the regular forwarding paths on this connection.
	if err := ListenCursor(t.Context(), conn, func(protocol.CursorSnapshot) {
		t.Error("second subscription on one connection was accepted")
	}); err == nil {
		t.Fatal("duplicate cursor stream did not close")
	}
	verifyCursorTestTCP(t, conn)
	_ = stream.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if got, err := protocol.ReadCursorSnapshot(stream); err == nil {
		t.Fatalf("host sent another frame before receiving credit: %v", got)
	}
	// The source overwrites a pending shape while the first frame is in flight.
	<-source.updates
	next.Seq++
	next.ShapeID = 32649
	source.updates <- next

	_ = stream.SetReadDeadline(time.Now().Add(time.Second))
	if err := protocol.WriteCursorReceipt(stream, first); err != nil {
		t.Fatal(err)
	}
	if got, err := protocol.ReadCursorSnapshot(stream); err != nil || got != next {
		t.Fatalf("latest snapshot %v, %v", got, err)
	}
	if err := protocol.WriteCursorReceipt(stream, next); err != nil {
		t.Fatal(err)
	}
	abortStream(stream)
	select {
	case <-source.ended:
	case <-time.After(time.Second):
		t.Fatal("idle cursor stream held its subscription after close")
	}
}

func TestCursorStreamNegotiationWithAndWithoutHostSupport(t *testing.T) {
	t.Run("supported", func(t *testing.T) {
		source := &testCursorSource{make(chan protocol.CursorSnapshot, 1), make(chan struct{})}
		snapshot := protocol.CursorSnapshot{
			Version: protocol.CursorVersion, Generation: 2, Seq: 1,
			CursorState: protocol.CursorState{Visible: true, ShapeID: 32651},
		}
		source.updates <- snapshot
		conn := cursorTestConnection(t, source)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		delivered := false
		_ = ListenCursor(ctx, conn, func(got protocol.CursorSnapshot) {
			delivered = got == snapshot
			cancel()
		})
		if !delivered {
			t.Fatal("mobile reader did not receive initial host state")
		}
		verifyCursorTestTCP(t, conn)
	})
	t.Run("old host", func(t *testing.T) {
		conn := cursorTestConnection(t, nil)
		if err := ListenCursor(t.Context(), conn, func(protocol.CursorSnapshot) {
			t.Error("old host unexpectedly returned a cursor snapshot")
		}); err == nil {
			t.Fatal("unsupported stream did not close")
		}
		verifyCursorTestTCP(t, conn)
	})
}

func cursorTestConnection(t *testing.T, source CursorSource) *quic.Conn {
	t.Helper()
	sockets := make([]*net.UDPConn, 2)
	for i := range sockets {
		socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = socket.Close() })
		sockets[i] = socket
	}
	target, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = target.Close() })
	go func() {
		echo, err := target.Accept()
		if err == nil {
			defer echo.Close()
			_, _ = io.Copy(echo, echo)
		}
	}()
	hostCert, hostPin, err := MakeEphemeralCert()
	if err != nil {
		t.Fatal(err)
	}
	clientCert, clientPin, err := MakeEphemeralCert()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	alpn := []string{alpnProtocolV1}
	hostReady := make(chan error, 1)
	go func() {
		host, tr, err := connectPinnedQUICWithALPN(ctx, sockets[0], sockets[1].LocalAddr(), hostCert, clientPin, false, alpn)
		hostReady <- err
		if err == nil {
			defer tr.Close()
			_ = serveHost(host, map[uint16]uint16{47989: uint16(target.Addr().(*net.TCPAddr).Port)}, nil, source)
		}
	}()
	conn, tr, err := connectPinnedQUICWithALPN(ctx, sockets[1], sockets[0].LocalAddr(), clientCert, hostPin, true, alpn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.CloseWithError(0, "")
		_ = tr.Close()
	})
	if err := <-hostReady; err != nil {
		t.Fatal(err)
	}
	if err := WaitDatagramContext(ctx, conn); err != nil {
		t.Fatal(err)
	}
	return conn
}

func verifyCursorTestTCP(t *testing.T, conn *quic.Conn) {
	t.Helper()
	stream, err := conn.OpenStreamSync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer abortStream(stream)
	_ = stream.SetDeadline(time.Now().Add(time.Second))
	if _, err = stream.Write(append(portHeader(47989), 'x')); err != nil {
		t.Fatal(err)
	}
	var response [1]byte
	if _, err = io.ReadFull(stream, response[:]); err != nil || response[0] != 'x' {
		t.Fatalf("Apollo stream unavailable: %v", err)
	}
}
