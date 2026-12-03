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
	"sync/atomic"
	"testing"
	"time"

	"audesk/protocol"
	"audesk/server/relay"

	"github.com/quic-go/quic-go"
)

func TestDatagramSenderPriorityAndBackpressure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	before := GetForwardStats()
	blocked, release := make(chan struct{}), make(chan struct{})
	controls := make(chan byte, 64)
	firstVideo := true
	sender := newDatagramSender(func(data []byte) error {
		if binary.BigEndian.Uint16(data) != videoPort {
			controls <- data[2]
		} else if firstVideo {
			firstVideo = false
			close(blocked)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}, func() uint64 { return 0 })
	done := make(chan struct{})
	go func() {
		defer close(done)
		sender.run(ctx)
	}()
	video := append(portHeader(videoPort), 0)
	sender.enqueue(videoPort, video)
	select {
	case <-blocked:
	case <-time.After(time.Second):
		t.Fatal("video send never started")
	}
	// Hold one in-flight video send while ingress fills the queues. The first
	// waiting frame will be stale and a fresh one should hit the shed window.
	sender.videoCh <- queuedVideo{data: video, queuedAt: time.Now().Add(-time.Second)}
	time.Sleep(5 * time.Millisecond)
	for range 32 {
		sender.enqueue(videoPort, video)
	}
	for i := range 70 {
		const port = 47999
		sender.enqueue(port, append(portHeader(port), byte(i)))
	}
	if got := GetForwardStats().VideoQueueDropped - before.VideoQueueDropped; got != 17 {
		t.Fatalf("overflow drops = %d, want 17", got)
	}
	deadline := time.NewTimer(80 * time.Millisecond)
	defer deadline.Stop()
	close(release)
	for i := 6; i < 70; i++ {
		select {
		case got := <-controls:
			if got != byte(i) {
				t.Fatalf("control FIFO got %d, want %d", got, i)
			}
		case <-deadline.C:
			t.Fatalf("control delayed behind video at packet %d", i)
		}
	}
	for {
		stats := GetForwardStats()
		if stats.VideoStaleDropped > before.VideoStaleDropped && stats.VideoBackpressureDropped > before.VideoBackpressureDropped {
			break
		}
		select {
		case <-deadline.C:
			t.Fatalf("missing stale or backpressure drops: before %+v, after %+v", before, stats)
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("dispatcher did not exit on cancel")
	}
}

func TestDatagramSenderReservesQUICCapacityForControl(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var bytesSent atomic.Uint64
	sent := make(chan uint16, 32)
	sender := newDatagramSender(func(frame []byte) error {
		sent <- binary.BigEndian.Uint16(frame)
		return nil
	}, bytesSent.Load)
	done := make(chan struct{})
	go func() {
		defer close(done)
		sender.run(ctx)
	}()
	expect := func(port uint16) {
		t.Helper()
		select {
		case got := <-sent:
			if got != port {
				t.Fatalf("next send port = %d, want %d", got, port)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for port %d", port)
		}
	}
	frame := make([]byte, 2+maxGameDatagram)
	binary.BigEndian.PutUint16(frame, videoPort)
	for range videoPendingLimit / len(frame) {
		sender.enqueue(videoPort, frame)
		expect(videoPort)
	}
	before := GetForwardStats().VideoBackpressureDropped
	sender.enqueue(videoPort, frame)
	deadline := time.After(time.Second)
	for GetForwardStats().VideoBackpressureDropped == before {
		select {
		case <-deadline:
			t.Fatal("video was not shed while QUIC had no send progress")
		case <-time.After(time.Millisecond):
		}
	}
	sender.enqueue(47999, portHeader(47999))
	expect(47999)
	bytesSent.Add(uint64(len(frame)))
	sender.enqueue(videoPort, frame)
	expect(videoPort)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("dispatcher did not exit on cancel")
	}
}

func TestDatagramSenderProgressAndBlockedSendCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const control uint16 = 47999
	sent := make(chan uint16, highBurstLimit+3)
	blocked := make(chan struct{})
	release := make(chan struct{})
	var sender *datagramSender
	controlCount := 0
	sender = newDatagramSender(func(frame []byte) error {
		port := binary.BigEndian.Uint16(frame)
		sent <- port
		if port == control {
			controlCount++
			// Keep the high queue ready throughout the test.
			sender.enqueue(control, frame)
			if controlCount == highBurstLimit+1 {
				close(blocked)
				<-release
				return context.Canceled
			}
		}
		return nil
	}, func() uint64 { return 0 })
	sender.cancelSend = func() { close(release) }
	sender.enqueue(control, portHeader(control))
	sender.enqueue(videoPort, portHeader(videoPort))
	done := make(chan struct{})
	go func() {
		defer close(done)
		sender.run(ctx)
	}()
	select {
	case <-blocked:
	case <-time.After(time.Second):
		t.Fatal("control traffic did not make progress")
	}
	for i := range highBurstLimit + 2 {
		want := control
		if i == highBurstLimit {
			want = videoPort
		}
		select {
		case got := <-sent:
			if got != want {
				t.Fatalf("send %d: got port %d, want %d", i, got, want)
			}
		default:
			t.Fatalf("missing send %d", i)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancellation did not release blocked datagram send")
	}
}

func TestRelayFirstWriteAfterIdleStartsSilenceWindow(t *testing.T) {
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	peer := server.LocalAddr().(*net.UDPAddr)
	conn, err := net.DialUDP("udp4", nil, peer)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	packet := &relayPacketConn{conn: conn, role: protocol.RelayRoleClient, seq: new(atomic.Uint64), remote: peer}
	packet.lastRebindNs.Store(relayNowNs())
	packet.noteRead()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		packet.runKeepalive(ctx)
	}()
	defer func() { cancel(); <-done }()
	time.Sleep(220 * time.Millisecond)
	started := time.Now()
	if _, err := packet.WriteTo([]byte{1}, peer); err != nil {
		t.Fatal(err)
	}
	_ = server.SetReadDeadline(started.Add(time.Second))
	var frame [protocol.RelayMaxFrameLen]byte
	n, _, err := server.ReadFromUDP(frame[:])
	if err != nil || string(frame[:min(n, 4)]) != "ADRD" {
		t.Fatalf("first frame was not data: %q (%v)", frame[:min(n, 4)], err)
	}
	n, _, err = server.ReadFromUDP(frame[:])
	if err != nil || string(frame[:min(n, 4)]) != "ADR2" {
		t.Fatalf("unanswered data did not trigger rebind: %q (%v)", frame[:min(n, 4)], err)
	}
	if elapsed := time.Since(started); elapsed < relayRebindSilence {
		t.Fatalf("first write triggered rebind after %s", elapsed)
	}
}

func TestRelayFastNATRebind(t *testing.T) {
	for _, tc := range []struct {
		name string
		hint bool
		max  time.Duration
	}{
		{"server hint", true, 175 * time.Millisecond},
		{"legacy server silence fallback", false, 200 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := relay.Start(0, 8)
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()
			addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: srv.Addr4().Port}
			proxy, swap, hints := startRelayPortProxy(t, addr, tc.hint)
			sid, hostToken, clientToken, err := srv.Allocate(0)
			if err != nil {
				t.Fatal(err)
			}
			host, err := NewRelaySession()
			if err != nil {
				t.Fatal(err)
			}
			defer host.Close()
			client, err := NewRelaySession()
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			hostReady := make(chan error, 1)
			go func() {
				conn, err := host.Connect(addr.String(), sid, hostToken, client.Fingerprint(), protocol.RelayRoleHost, 3*time.Second)
				hostReady <- err
				if err == nil && IsDirectMedia(conn) {
					_ = serveHost(conn, nil, nil)
				}
			}()
			conn, err := client.Connect(proxy, sid, clientToken, host.Fingerprint(), protocol.RelayRoleClient, 3*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if err := <-hostReady; err != nil {
				t.Fatal(err)
			}
			media := lookupDirectMedia(conn)
			if media == nil {
				t.Fatal("relay rebind test requires direct media")
			}
			if err := WaitDatagram(conn); err != nil {
				t.Fatal(err)
			}
			// Keep the link healthy through several timer ticks, then refresh the
			// last read immediately before swapping to a different outer socket.
			initialRebinds := GetRelayRebindCount()
			for range 20 {
				time.Sleep(10 * time.Millisecond)
				if err := WaitDatagram(conn); err != nil {
					t.Fatal(err)
				}
			}
			if GetRelayRebindCount() != initialRebinds {
				t.Fatal("steady traffic triggered a fast rebind")
			}
			start := time.Now()
			swap()
			var probe [mediaProbeLen]byte
			probe[0] = 1
			for {
				if err := media.Send(0, probe[:]); err != nil {
					t.Fatal(err)
				}
				select {
				case got := <-media.probeCh:
					if got != probe {
						t.Fatal("unexpected direct media echo")
					}
				case <-time.After(5 * time.Millisecond):
					if time.Since(start) >= tc.max {
						t.Fatalf("same direct media session did not recover in %s (hints received at proxy: %d)", tc.max, hints.Load())
					}
					continue
				}
				break
			}
			elapsed := time.Since(start)
			t.Logf("same direct media session recovered in %s", elapsed)
			if elapsed >= tc.max || GetRelayRebindCount() <= initialRebinds || hints.Load() == 0 {
				t.Fatalf("recovery evidence: time=%s, fast binds=%d, hints at proxy=%d", elapsed, GetRelayRebindCount()-initialRebinds, hints.Load())
			}
			if !tc.hint && elapsed < 125*time.Millisecond {
				t.Fatalf("legacy rebind recovered before the 150ms receive-silence threshold: %s", elapsed)
			}
		})
	}
}

// startRelayPortProxy keeps QUIC's local socket stable and changes only the
// source port seen by the relay. Filtering ADRN simulates a legacy relay.
func startRelayPortProxy(t *testing.T, server *net.UDPAddr, forwardHints bool) (string, func(), *atomic.Uint64) {
	t.Helper()
	front, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = front.Close() })
	var active atomic.Pointer[net.UDPConn]
	var client atomic.Pointer[net.UDPAddr]
	var hints atomic.Uint64
	open := func() *net.UDPConn {
		conn, err := net.DialUDP("udp4", nil, server)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		go func() {
			var raw [protocol.RelayMaxFrameLen + 2]byte
			for {
				n, err := conn.Read(raw[:])
				if err != nil {
					return
				}
				if active.Load() != conn {
					continue
				}
				if _, ok := protocol.DecodeHintFrame(raw[:n]); ok {
					hints.Add(1)
					if !forwardHints {
						continue
					}
				}
				if peer := client.Load(); peer != nil {
					_, _ = front.WriteToUDP(raw[:n], peer)
				}
			}
		}()
		return conn
	}
	active.Store(open())
	next := open()
	go func() {
		var raw [protocol.RelayMaxFrameLen + 2]byte
		for {
			n, peer, err := front.ReadFromUDP(raw[:])
			if err != nil {
				return
			}
			client.Store(peer)
			_, _ = active.Load().Write(raw[:n])
		}
	}()
	return front.LocalAddr().String(), func() { active.Store(next) }, &hints
}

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

	tcp, udp := startMockApollo(t)
	hostReady := make(chan error, 1)
	go func() {
		conn, err := host.Connect(offer, false, 5*time.Second)
		hostReady <- requireMediaMode(conn, err, true)
		if err == nil {
			_ = serveHost(conn, tcp, udp)
		}
	}()

	conn, err := client.Connect(answer, true, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-hostReady; err != nil {
		t.Fatal(err)
	}
	if err := requireMediaMode(conn, nil, true); err != nil {
		t.Fatal(err)
	}
	if client.SelectedPath() == "" || host.SelectedPath() == "" {
		t.Fatal("ICE selected path is missing")
	}
	before := client.OuterTraffic()
	verifyForwarding(t, conn)
	assertForwardedTraffic(t, before, client.OuterTraffic())
}

func TestRelayBindCancellationInterruptsSilentUDPRead(t *testing.T) {
	silent, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	session, err := NewRelaySession()
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	result := make(chan error, 1)
	go func() {
		_, err := session.Connect(silent.LocalAddr().String(), strings.Repeat("12", protocol.RelaySessionIDLen),
			strings.Repeat("34", protocol.RelayTokenLen),
			session.Fingerprint(), protocol.RelayRoleClient, 5*time.Second)
		result <- err
	}()
	_ = silent.SetReadDeadline(time.Now().Add(time.Second))
	var bind [64]byte
	bindBytes, _, err := silent.ReadFromUDP(bind[:])
	if err != nil {
		t.Fatal(err)
	}
	session.Close()
	select {
	case err := <-result:
		if !errors.Is(err, ErrRelayBindFailed) || !errors.Is(err, context.Canceled) {
			t.Fatalf("bind cancellation returned %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("cancelled bind remained blocked on UDP")
	}
	stats := session.OuterTraffic()
	if stats.TxBytes != int64(bindBytes) || stats.TxPackets != 1 || stats.RxBytes != 0 {
		t.Fatalf("unexpected outer bind traffic: %+v", stats)
	}
}

func TestRelayBindReturnsImmediateSocketError(t *testing.T) {
	listener, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn, err := net.DialUDP("udp4", nil, listener.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	packet := &relayPacketConn{conn: conn, role: protocol.RelayRoleClient, seq: &atomic.Uint64{}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- packet.bind(ctx) }()
	_ = listener.SetReadDeadline(time.Now().Add(time.Second))
	var bind [64]byte
	if _, _, err := listener.ReadFromUDP(bind[:]); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	err = <-result
	var socketError *net.OpError
	if !errors.As(err, &socketError) || !errors.Is(err, net.ErrClosed) {
		t.Fatalf("bind did not propagate the immediate socket error: %v", err)
	}
	if packet.seq.Load() != 1 {
		t.Fatalf("bind retried after a socket error: %d attempts", packet.seq.Load())
	}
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

	t.Run("post-bind failures release quota and require a fresh ticket", func(t *testing.T) {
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
		for i := range 5 {
			sid, hostToken, _, err := relSrv.AllocateFor("quota-test-host", clientSess.Fingerprint(), 0)
			if err != nil {
				t.Fatalf("allocation %d: %v", i, err)
			}
			_, err = hostSess.Connect(relayAddr4, sid, hostToken, clientSess.Fingerprint(), protocol.RelayRoleHost, 200*time.Millisecond)
			if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrRelayBindFailed) {
				t.Fatalf("attempt %d: expected post-bind QUIC deadline, got %v", i, err)
			}
			deadline := time.Now().Add(250 * time.Millisecond)
			for relSrv.Stats().ActiveSessions != 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if active := relSrv.Stats().ActiveSessions; active != 0 {
				t.Fatalf("attempt %d left %d active relay sessions", i, active)
			}
			_, err = hostSess.Connect(relayAddr4, sid, hostToken, clientSess.Fingerprint(), protocol.RelayRoleHost, 200*time.Millisecond)
			if err == nil || errors.Is(err, ErrRelayBindFailed) {
				t.Fatalf("attempt %d reused the closed ticket: %v", i, err)
			}
		}

		sid2, hostTok2, clientTok2, err := relSrv.AllocateFor("quota-test-host", clientSess.Fingerprint(), 0)
		if err != nil {
			t.Fatal(err)
		}

		hostDone := make(chan error, 1)
		go func() {
			conn, err := hostSess.Connect(relayAddr4, sid2, hostTok2, clientSess.Fingerprint(), protocol.RelayRoleHost, 4*time.Second)
			hostDone <- err
			if err == nil {
				_ = serveHost(conn, nil, nil)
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
		deadline := time.Now().Add(time.Second)
		for IsDirectMedia(hostConn) || IsDirectMedia(cliConn) {
			if time.Now().After(deadline) {
				t.Fatal("closed connections remained in the direct media registry")
			}
			time.Sleep(time.Millisecond)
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

	tcp, udp := startMockApollo(t)
	hostReady := make(chan error, 1)
	go func() {
		conn, err := hostSess.Connect(hostRelayAddr, sid, hostTok, clientSess.Fingerprint(), protocol.RelayRoleHost, 5*time.Second)
		hostReady <- requireMediaMode(conn, err, true)
		if err == nil {
			_ = serveHost(conn, tcp, udp)
		}
	}()

	conn, err := clientSess.Connect(clientRelayAddr, sid, clientTok, hostSess.Fingerprint(), protocol.RelayRoleClient, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-hostReady; err != nil {
		t.Fatal(err)
	}
	if err := requireMediaMode(conn, nil, true); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(clientSess.SelectedPath(), "relay ") {
		t.Fatalf("unexpected relay path: %q", clientSess.SelectedPath())
	}
	before := clientSess.OuterTraffic()
	verifyForwarding(t, conn)
	assertForwardedTraffic(t, before, clientSess.OuterTraffic())
}

func assertForwardedTraffic(t *testing.T, before, after OuterTraffic) {
	t.Helper()
	// Each UDP protocol port exchanges a 1024-byte echo, plus encryption overhead.
	minBytes := int64(len(udpPorts) * 1024)
	if after.RxBytes-before.RxBytes < minBytes || after.TxBytes-before.TxBytes < minBytes ||
		after.RxPackets-before.RxPackets < int64(len(udpPorts)) ||
		after.TxPackets-before.TxPackets < int64(len(udpPorts)) {
		t.Fatalf("missing outer UDP echo traffic: before=%+v after=%+v", before, after)
	}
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

func requireMediaMode(conn *quic.Conn, err error, direct bool) error {
	if err != nil {
		return err
	}
	alpn := alpnProtocolV1
	if direct {
		alpn = alpnProtocolV2
	}
	if negotiated := conn.ConnectionState().TLS.NegotiatedProtocol; negotiated != alpn || IsDirectMedia(conn) != direct {
		return fmt.Errorf("negotiated ALPN %q, direct media=%t; expected %q and direct media=%t", negotiated, IsDirectMedia(conn), alpn, direct)
	}
	return nil
}

func startMockApollo(t *testing.T) (map[uint16]uint16, map[uint16]uint16) {
	t.Helper()
	tcp := make(map[uint16]uint16, len(tcpPorts))
	for _, port := range tcpPorts {
		listener, err := net.Listen("tcp4", localAddress(0))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		tcp[port] = uint16(listener.Addr().(*net.TCPAddr).Port)
		go func() {
			socket, err := listener.Accept()
			if err == nil {
				defer socket.Close()
				_, _ = io.Copy(socket, socket)
			}
		}()
	}
	udp := make(map[uint16]uint16, len(udpPorts))
	for _, port := range udpPorts {
		socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = socket.Close() })
		udp[port] = uint16(socket.LocalAddr().(*net.UDPAddr).Port)
		go func() {
			var packet [maxGameDatagram]byte
			n, peer, err := socket.ReadFromUDP(packet[:])
			if err == nil {
				_, _ = socket.WriteToUDP(packet[:n], peer)
			}
		}()
	}
	return tcp, udp
}

func verifyForwarding(t *testing.T, conn *quic.Conn) {
	t.Helper()
	if err := WaitDatagram(conn); err != nil {
		t.Fatal(err)
	}
	localTCP := make(map[uint16]string, len(tcpPorts))
	localUDP := make(map[uint16]string, len(udpPorts))
	// Use ephemeral sockets so this test can run alongside a local Apollo.
	// The tunnel still uses all six real protocol port IDs.
	stop, err := serveClientWithCloser(conn, func(port uint16) (net.Listener, error) {
		listener, err := net.Listen("tcp4", localAddress(0))
		if err == nil {
			localTCP[port] = listener.Addr().String()
		}
		return listener, err
	}, func(port uint16) (*net.UDPConn, error) {
		socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err == nil {
			localUDP[port] = socket.LocalAddr().String()
		}
		return socket, err
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	for _, port := range tcpPorts {
		t.Run(fmt.Sprintf("TCP %d", port), func(t *testing.T) {
			socket, err := net.DialTimeout("tcp4", localTCP[port], time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer socket.Close()
			_ = socket.SetDeadline(time.Now().Add(2 * time.Second))
			payload := []byte(fmt.Sprintf("Apollo TCP %d", port))
			if _, err := socket.Write(payload); err != nil {
				t.Fatal(err)
			}
			if err := socket.(*net.TCPConn).CloseWrite(); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(socket)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("TCP echo mismatch: %q, %v", got, err)
			}
		})
	}

	for _, port := range udpPorts {
		t.Run(fmt.Sprintf("UDP %d", port), func(t *testing.T) {
			socket, err := net.Dial("udp4", localUDP[port])
			if err != nil {
				t.Fatal(err)
			}
			defer socket.Close()
			_ = socket.SetDeadline(time.Now().Add(2 * time.Second))
			payload := bytes.Repeat([]byte{byte(port)}, 1024)
			if _, err := socket.Write(payload); err != nil {
				t.Fatal(err)
			}
			var got [maxGameDatagram]byte
			n, err := socket.Read(got[:])
			if err != nil || !bytes.Equal(got[:n], payload) {
				t.Fatalf("UDP echo mismatch: n=%d, %v", n, err)
			}
		})
	}

	if IsDirectMedia(conn) {
		if err := WaitDatagram(conn); err != nil {
			t.Fatalf("direct probe with client forwarding active: %v", err)
		}
	}

	ctx, cancel := context.WithTimeout(conn.Context(), 2*time.Second)
	defer cancel()
	restricted, err := conn.OpenStreamSync(ctx)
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
}

func TestV1OnlyPeerFallsBackToQUICDatagrams(t *testing.T) {
	for _, legacyClient := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy client=%t", legacyClient), func(t *testing.T) {
			tcp, udp := startMockApollo(t)
			newSocket := func() net.PacketConn {
				t.Helper()
				socket, err := net.ListenPacket("udp4", localAddress(0))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = socket.Close() })
				return socket
			}
			hostPacket, clientPacket := newSocket(), newSocket()
			hostCert, hostFP, err := MakeEphemeralCert()
			if err != nil {
				t.Fatal(err)
			}
			clientCert, clientFP, err := MakeEphemeralCert()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			hostReady := make(chan error, 1)
			hostDone := make(chan struct{})
			go func() {
				defer close(hostDone)
				var conn *quic.Conn
				var qt *quic.Transport
				var err error
				if legacyClient {
					conn, qt, err = connectPinnedQUIC(ctx, hostPacket, clientPacket.LocalAddr(), hostCert, clientFP, false)
				} else {
					conn, qt, err = connectPinnedQUICWithALPN(ctx, hostPacket, clientPacket.LocalAddr(), hostCert, clientFP, false, []string{alpnProtocolV1})
				}
				hostReady <- requireMediaMode(conn, err, false)
				if err == nil {
					stop := context.AfterFunc(ctx, func() { _ = conn.CloseWithError(0, "test done") })
					defer stop()
					defer qt.Close()
					_ = serveHost(conn, tcp, udp)
				}
			}()
			defer func() {
				cancel()
				<-hostDone
			}()
			var conn *quic.Conn
			var qt *quic.Transport
			if legacyClient {
				conn, qt, err = connectPinnedQUICWithALPN(ctx, clientPacket, hostPacket.LocalAddr(), clientCert, hostFP, true, []string{alpnProtocolV1})
			} else {
				conn, qt, err = connectPinnedQUIC(ctx, clientPacket, hostPacket.LocalAddr(), clientCert, hostFP, true)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer qt.Close()
			defer conn.CloseWithError(0, "test done")
			if err := <-hostReady; err != nil {
				t.Fatal(err)
			}
			if err := requireMediaMode(conn, nil, false); err != nil {
				t.Fatal(err)
			}
			before := GetForwardStats()
			verifyForwarding(t, conn)
			after := GetForwardStats()
			if before.DirectMediaSent != after.DirectMediaSent || before.DirectMediaReceived != after.DirectMediaReceived {
				t.Fatal("legacy forwarding used the direct media channel")
			}
		})
	}
}
