package ipc

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"audesk/host/core"
	"audesk/protocol"
	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func TestCursorPipeNarrowAccessAndLocalIdentity(t *testing.T) {
	identity, err := cursorIdentityForToken(windows.GetCurrentProcessToken())
	if err != nil {
		t.Fatal("unable to identify test process")
	}
	if cursorPipeAccess&windows.FILE_APPEND_DATA != 0 {
		t.Fatal("client access allows creating a named pipe instance")
	}
	name := fmt.Sprintf(`\\.\pipe\audesk-test-cursor-%d`, os.Getpid())
	// The test process stands in for the service and needs instance creation
	// rights. The dial below still requests exactly the tray's limited access.
	listener, err := winio.ListenPipe(name, &winio.PipeConfig{
		SecurityDescriptor: fmt.Sprintf("D:P(A;;GA;;;SY)(A;;GA;;;%s)", identity.sid),
	})
	if err != nil {
		t.Fatal("unable to create isolated test pipe")
	}
	defer listener.Close()
	accepted := make(chan bool, 1)
	go func() {
		server, err := listener.Accept()
		if err != nil {
			accepted <- false
			return
		}
		defer server.Close()
		expected := identity.session == windows.WTSGetActiveConsoleSessionId()
		wrongSession := identity
		wrongSession.session--
		accepted <- verifiedCursorClient(server, identity) == expected &&
			!verifiedCursorClient(server, wrongSession)
	}()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	conn, err := winio.DialPipeAccess(ctx, name, cursorPipeAccess)
	if err != nil {
		t.Fatal("narrow access could not open the isolated pipe")
	}
	defer conn.Close()
	if cursorPipeHandle(conn) == 0 || (identity.sid != "S-1-5-18" && verifiedCursorServer(conn)) {
		t.Fatal("invalid pipe handle or untrusted owner accepted")
	}
	select {
	case ok := <-accepted:
		if !ok {
			t.Fatal("client process token or session check failed")
		}
	case <-ctx.Done():
		t.Fatal("isolated pipe did not accept the client")
	}
}

func TestCursorPipeSamplerExpiryAndLeaseBoundary(t *testing.T) {
	hub := core.NewCursorHub()
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	go serveCursorSampler(ctx, server, hub, windows.WTSGetActiveConsoleSessionId())
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	readLease := func() uint64 {
		t.Helper()
		var data [8]byte
		if _, err := io.ReadFull(client, data[:]); err != nil {
			t.Fatal(err)
		}
		return binary.BigEndian.Uint64(data[:])
	}
	if readLease() != 0 {
		t.Fatal("idle service requested sampling")
	}
	updates, unsubscribe := hub.SubscribeCursor()
	defer unsubscribe()
	lease := readLease()
	if lease == 0 {
		t.Fatal("service did not issue a sampling lease")
	}
	send := func(generation uint64, id uint16) {
		t.Helper()
		var frame cursorPipeMessage
		binary.BigEndian.PutUint64(frame[:8], generation)
		frame[8] = cursorReportVisible
		binary.BigEndian.PutUint16(frame[9:], id)
		if _, err := client.Write(frame[:]); err != nil {
			t.Fatal(err)
		}
	}
	send(lease-1, 32513)
	send(lease, 32649)
	for {
		select {
		case state := <-updates:
			if state.ShapeID == 32513 {
				t.Fatal("late frame from an old lease was accepted")
			}
			if state.ShapeID == 32649 {
				goto waitForExpiry
			}
		case <-ctx.Done():
			t.Fatal("current lease update not published")
		}
	}
waitForExpiry:
	select {
	case state := <-updates:
		if state.CursorState != protocol.UnknownCursor() || state.Generation <= lease {
			t.Fatalf("expired sampler did not revoke its lease: %v", state)
		}
	case <-ctx.Done():
		t.Fatal("sampler expiry did not publish Unknown")
	}
}
