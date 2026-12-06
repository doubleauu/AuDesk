package transport

import (
	"context"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"audesk/protocol"
	"audesk/server/stun"
)

func TestP2PUsesSameBaseForSTUNAndCarriesPinnedQUIC(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var urls []string
	for range 2 {
		server, err := stun.Start(0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = server.Close() })
		urls = append(urls, "stun:"+netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"),
			uint16(server.Addr4().Port)).String())
	}
	client, err := newP2PPeer(ctx, urls, true)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	host, err := newP2PPeer(ctx, urls, true)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	offer, err := client.Gather(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	verifyBase := false
	for _, mapping := range offer.Mappings {
		if mapping.Base.Addr().IsLoopback() && mapping.Samples[0] == mapping.Base && mapping.Samples[1] == mapping.Base {
			verifyBase = true
		}
	}
	if !verifyBase {
		t.Fatal("both STUN bindings must observe the original UDP base")
	}
	answer, err := host.Gather(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	service, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	go func() {
		conn, err := service.Accept()
		if err == nil {
			defer conn.Close()
			_, _ = io.Copy(conn, conn)
		}
	}()
	hostResult := make(chan error, 1)
	go func() {
		conn, err := host.Connect(answer, offer, false, false, 3*time.Second)
		if err != nil {
			hostResult <- err
			return
		}
		hostResult <- nil
		_ = ServeHostForPort(conn, service.Addr().(*net.TCPAddr).Port)
	}()
	conn, err := client.Connect(offer, answer, true, false, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-hostResult; err != nil {
		t.Fatal(err)
	}
	if !IsDirectMedia(conn) {
		t.Fatal("expected Direct AEAD media")
	}
	if err := WaitDatagramContext(ctx, conn); err != nil {
		t.Fatal(err)
	}
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Write(append(portHeader(47989), 'x')); err != nil {
		t.Fatal(err)
	}
	_ = stream.SetReadDeadline(time.Now().Add(time.Second))
	received := make([]byte, 1)
	if _, err := io.ReadFull(stream, received); err != nil || received[0] != 'x' {
		t.Fatalf("custom Apollo port failed: %v", err)
	}
	blocked, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := blocked.Write(portHeader(47990)); err != nil {
		t.Fatal(err)
	}
	_ = blocked.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := blocked.Read(received); err == nil {
		t.Fatal("Apollo management port accepted")
	}
}

func TestPunchPromotesOriginalSocketsAfterAuthenticatedExchange(t *testing.T) {
	makeSocket := func() (*p2pSocket, netip.AddrPort) {
		t.Helper()
		conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.1:0")))
		if err != nil {
			t.Fatal(err)
		}
		socket := newP2PSocket(conn)
		t.Cleanup(func() { _ = socket.mux.Close() })
		return socket, conn.LocalAddr().(*net.UDPAddr).AddrPort()
	}
	a, anchor := makeSocket()
	b, target := makeSocket()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var key [32]byte
	key[0] = 7
	left := make(chan []punchHit, 1)
	right := make(chan []punchHit, 1)
	go func() {
		hits, _ := runPunchRound(ctx, punchPlan{anchor: anchor, dependent: target.Addr(), stable: true},
			[]*p2pSocket{a}, key, 1, 0, []uint16{target.Port()})
		left <- hits
	}()
	go func() {
		hits, _ := runPunchRound(ctx, punchPlan{anchor: anchor},
			[]*p2pSocket{b}, key, 1, 1, nil)
		right <- hits
	}()
	x, y := <-left, <-right
	if len(x) != 1 || x[0] != (punchHit{a, target}) || len(y) != 1 || y[0] != (punchHit{b, anchor}) {
		t.Fatal("both sides must return the original verified endpoint")
	}
	desc1 := protocol.ICEDescription{Username: "first", Password: strings.Repeat("a", 24)}
	desc2 := protocol.ICEDescription{Username: "second", Password: strings.Repeat("b", 24)}
	result := make(chan error, 2)
	go func() {
		agent, _, err := nominatePromotion(ctx, x, desc1, desc2, true, 1, make(map[*p2pSocket]bool))
		if agent != nil {
			defer agent.Close()
		}
		result <- err
		<-ctx.Done()
	}()
	go func() {
		agent, _, err := nominatePromotion(ctx, y, desc2, desc1, false, 1, make(map[*p2pSocket]bool))
		if agent != nil {
			defer agent.Close()
		}
		result <- err
		<-ctx.Done()
	}()
	for range 2 {
		if err := <-result; err != nil {
			t.Fatalf("ICE on an original punch socket: %v", err)
		}
	}
}

func TestP2PIPv6AndUnreachableCandidateDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	makePeer := func() *P2PPeer {
		t.Helper()
		listener, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
		if err != nil {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		socket := newP2PSocket(listener)
		t.Cleanup(func() { _ = socket.mux.Close() })
		cert, fingerprint, err := MakeEphemeralCert()
		if err != nil {
			t.Fatal(err)
		}
		peerCtx, closePeer := context.WithCancel(ctx)
		t.Cleanup(closePeer)
		peer := &P2PPeer{ctx: peerCtx, cancel: closePeer, certificate: cert,
			fingerprint: fingerprint, ports: []*p2pSocket{socket}, loopback: true}
		context.AfterFunc(peerCtx, peer.closeSockets)
		return peer
	}
	host, client := makePeer(), makePeer()
	silent := makePeer()
	silentAnswer, err := silent.Gather(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	offer, err := client.Gather(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err = client.Connect(offer, silentAnswer, true, false, 120*time.Millisecond); err == nil {
		t.Fatal("a bound socket without ICE responses must not be nominated")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("unanswered ICE ignored the caller's deadline: %s", elapsed)
	}
	client = makePeer()
	offer, err = client.Gather(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := host.Gather(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	hostResult := make(chan error, 1)
	go func() {
		_, err := host.Connect(answer, offer, false, false, 2*time.Second)
		hostResult <- err
	}()
	if _, err := client.Connect(offer, answer, true, false, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := <-hostResult; err != nil {
		t.Fatal(err)
	}
}
