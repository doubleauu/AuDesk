package lan

import (
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"audesk/protocol"
)

type stubCursorSource struct {
	mu          sync.Mutex
	snap        protocol.CursorSnapshot
	subscribers map[chan protocol.CursorSnapshot]struct{}
}

func newStubCursorSource() *stubCursorSource {
	return &stubCursorSource{
		snap: protocol.CursorSnapshot{
			Version: protocol.CursorVersion, Generation: 1, Seq: 1, CursorState: protocol.UnknownCursor(),
		},
		subscribers: make(map[chan protocol.CursorSnapshot]struct{}),
	}
}

func (s *stubCursorSource) SubscribeCursor() (<-chan protocol.CursorSnapshot, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := make(chan protocol.CursorSnapshot, 1)
	ch <- s.snap
	s.subscribers[ch] = struct{}{}
	return ch, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ok := s.subscribers[ch]; ok {
			delete(s.subscribers, ch)
			close(ch)
		}
	}
}

func (s *stubCursorSource) Publish(snap protocol.CursorSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snap = snap
	for ch := range s.subscribers {
		select {
		case <-ch:
		default:
		}
		ch <- snap
	}
}

func (s *stubCursorSource) SubscriberCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.subscribers)
}

func TestLANCursorHandshakePushRenewStopAndIdleGate(t *testing.T) {
	var probeKey [32]byte
	for i := range probeKey {
		probeKey[i] = byte(i + 7)
	}
	keys, err := protocol.DeriveLanCursorKeys(probeKey[:])
	if err != nil {
		t.Fatal(err)
	}

	srvConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}

	hub := newStubCursorSource()
	var streamActive atomic.Bool
	var lanActive atomic.Bool
	streamChange := make(chan struct{}, 1)
	packets := make(chan lanCursorPacket, lanCursorPacketQueueSize)
	done := make(chan struct{})
	go serveLANCursor(srvConn, keys, CursorConfig{
		CursorSource:    hub,
		IsStreamActive:  streamActive.Load,
		OnActiveChanged: lanActive.Store,
		StreamChange:    streamChange,
		LeaseTTL:        350 * time.Millisecond,
		SweepInterval:   50 * time.Millisecond,
		MinPushInterval: 10 * time.Millisecond,
	}, packets, done)

	// Forward UDP packets from srvConn into packets channel (simulating serveLANProbes dispatch).
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		buf := make([]byte, 256)
		for {
			n, src, err := srvConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n == protocol.LanCursorControlSize {
				var p lanCursorPacket
				p.src = *src
				p.peerIP = netip.AddrFrom4([4]byte{192, 168, 1, 50})
				copy(p.data[:], buf[:n])
				packets <- p
			}
		}
	}()
	defer func() {
		_ = srvConn.Close()
		<-readerDone
		close(packets)
		<-done
	}()

	cliConn, err := net.DialUDP("udp4", nil, srvConn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer cliConn.Close()

	var nonce [16]byte
	nonce[0] = 0x42
	sub := protocol.EncodeLanCursorSub(keys, nonce)

	// Step 1: SUB -> CHALLENGE (stateless, 69B -> 69B).
	if _, err := cliConn.Write(sub[:]); err != nil {
		t.Fatal(err)
	}
	_ = cliConn.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 128)
	n, err := cliConn.Read(buf)
	if err != nil {
		t.Fatalf("read challenge: %v", err)
	}
	if n != protocol.LanCursorControlSize {
		t.Fatalf("challenge len=%d, want %d", n, protocol.LanCursorControlSize)
	}
	gotNonce, leaseID, err := protocol.DecodeLanCursorChallenge(buf[:n], keys)
	if err != nil || gotNonce != nonce {
		t.Fatalf("decode challenge failed: %v", err)
	}

	// Step 2: CONFIRM while host is IDLE (streamActive=false) -> MUST NOT subscribe!
	confirm := protocol.EncodeLanCursorConfirm(keys, nonce, leaseID)
	if _, err := cliConn.Write(confirm[:]); err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	if hub.SubscriberCount() != 0 {
		t.Fatalf("idle host subscribed to CursorHub: %d", hub.SubscriberCount())
	}

	// Step 3: Turn streamActive=true -> CONFIRM subscribes and immediately pushes initial snapshot!
	streamActive.Store(true)
	if _, err := cliConn.Write(confirm[:]); err != nil {
		t.Fatal(err)
	}
	_ = cliConn.SetReadDeadline(time.Now().Add(time.Second))
	n, err = cliConn.Read(buf)
	if err != nil {
		t.Fatalf("read initial snapshot: %v", err)
	}
	gotLease, snap, err := protocol.DecodeLanCursorSnapshot(buf[:n], keys)
	if err != nil || gotLease != leaseID || snap.Seq != 1 {
		t.Fatalf("initial snapshot mismatch: err=%v lease=%x snap=%+v", err, gotLease, snap)
	}
	if hub.SubscriberCount() != 1 {
		t.Fatalf("expected 1 CursorHub subscriber, got %d", hub.SubscriberCount())
	}

	// Step 4: CursorHub emits I-Beam (32513) -> client receives LCU1 promptly!
	hub.Publish(protocol.CursorSnapshot{
		Version: protocol.CursorVersion, Generation: 1, Seq: 2,
		CursorState: protocol.CursorState{Visible: true, ShapeID: 32513},
	})
	_ = cliConn.SetReadDeadline(time.Now().Add(time.Second))
	n, err = cliConn.Read(buf)
	if err != nil {
		t.Fatalf("read shape snapshot: %v", err)
	}
	_, snap, err = protocol.DecodeLanCursorSnapshot(buf[:n], keys)
	if err != nil || snap.ShapeID != 32513 || snap.Seq != 2 {
		t.Fatalf("shape snapshot mismatch: err=%v snap=%+v", err, snap)
	}

	// Step 5: RENEW with seq=1 succeeds and returns confirmation snapshot; replaying seq=1 is ignored!
	renew1, err := protocol.EncodeLanCursorLeaseControl(protocol.LanCursorMagicRenew, keys, leaseID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cliConn.Write(renew1[:]); err != nil {
		t.Fatal(err)
	}
	_ = cliConn.SetReadDeadline(time.Now().Add(time.Second))
	n, err = cliConn.Read(buf)
	if err != nil {
		t.Fatalf("read renew snapshot: %v", err)
	}
	if _, _, err := protocol.DecodeLanCursorSnapshot(buf[:n], keys); err != nil {
		t.Fatalf("decode renew snapshot: %v", err)
	}
	// Replay same clientSeq=1 must be ignored (no reply).
	if _, err := cliConn.Write(renew1[:]); err != nil {
		t.Fatal(err)
	}
	_ = cliConn.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	if _, err := cliConn.Read(buf); err == nil {
		t.Fatal("replayed RENEW unexpectedly elicited a response")
	}

	// Step 6: STOP with stale seq=1 ignored; STOP with seq=2 unsubscribes immediately!
	staleStop, _ := protocol.EncodeLanCursorLeaseControl(protocol.LanCursorMagicStop, keys, leaseID, 1)
	_, _ = cliConn.Write(staleStop[:])
	time.Sleep(40 * time.Millisecond)
	if hub.SubscriberCount() != 1 {
		t.Fatal("stale STOP tore down active lease")
	}
	stop2, _ := protocol.EncodeLanCursorLeaseControl(protocol.LanCursorMagicStop, keys, leaseID, 2)
	_, _ = cliConn.Write(stop2[:])
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && hub.SubscriberCount() != 0 {
		time.Sleep(15 * time.Millisecond)
	}
	if hub.SubscriberCount() != 0 {
		t.Fatalf("valid STOP did not unsubscribe CursorHub: %d", hub.SubscriberCount())
	}

	// Step 7: Replaying old CONFIRM after STOP MUST BE REJECTED (consumed cookie cannot resurrect lease)!
	if _, err := cliConn.Write(confirm[:]); err != nil {
		t.Fatal(err)
	}
	_ = cliConn.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	if _, err := cliConn.Read(buf); err == nil {
		t.Fatal("replayed CONFIRM after STOP unexpectedly resurrected lease")
	}
	if hub.SubscriberCount() != 0 || lanActive.Load() {
		t.Fatalf("replayed CONFIRM after STOP activated hub=%d active=%v", hub.SubscriberCount(), lanActive.Load())
	}

	// Step 8: Fresh SUB -> CHALLENGE -> CONFIRM succeeds, then stream end + StreamChange tears down immediately!
	var nonce2 [16]byte
	nonce2[0] = 0x77
	sub2 := protocol.EncodeLanCursorSub(keys, nonce2)
	if _, err := cliConn.Write(sub2[:]); err != nil {
		t.Fatal(err)
	}
	_ = cliConn.SetReadDeadline(time.Now().Add(time.Second))
	n, err = cliConn.Read(buf)
	if err != nil {
		t.Fatalf("read second challenge: %v", err)
	}
	gotNonce2, leaseID2, err := protocol.DecodeLanCursorChallenge(buf[:n], keys)
	if err != nil || gotNonce2 != nonce2 {
		t.Fatalf("decode second challenge failed: %v", err)
	}
	confirm2 := protocol.EncodeLanCursorConfirm(keys, nonce2, leaseID2)
	if _, err := cliConn.Write(confirm2[:]); err != nil {
		t.Fatal(err)
	}
	_ = cliConn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := cliConn.Read(buf); err != nil {
		t.Fatalf("second confirm snapshot: %v", err)
	}
	if !lanActive.Load() {
		t.Fatal("OnActiveChanged did not report true when lease became active")
	}
	streamActive.Store(false)
	streamChange <- struct{}{}
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) && (hub.SubscriberCount() != 0 || lanActive.Load()) {
		time.Sleep(10 * time.Millisecond)
	}
	if hub.SubscriberCount() != 0 || lanActive.Load() {
		t.Fatalf("stream stop did not unsubscribe CursorHub: subs=%d active=%v", hub.SubscriberCount(), lanActive.Load())
	}
}

func TestLANCursorDuplicateConfirmNoExtendAndExpiredRenewRejected(t *testing.T) {
	var probeKey [32]byte
	for i := range probeKey {
		probeKey[i] = byte(i + 19)
	}
	keys, err := protocol.DeriveLanCursorKeys(probeKey[:])
	if err != nil {
		t.Fatal(err)
	}

	srvConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}

	hub := newStubCursorSource()
	packets := make(chan lanCursorPacket, lanCursorPacketQueueSize)
	done := make(chan struct{})
	// Long sweep interval (5s) vs short TTL (140ms) specifically tests inline expiry BEFORE sweep!
	go serveLANCursor(srvConn, keys, CursorConfig{
		CursorSource:    hub,
		IsStreamActive:  func() bool { return true },
		LeaseTTL:        140 * time.Millisecond,
		SweepInterval:   5 * time.Second,
		MinPushInterval: 10 * time.Millisecond,
	}, packets, done)

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		buf := make([]byte, 256)
		for {
			n, src, err := srvConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n == protocol.LanCursorControlSize && protocol.IsLanCursorClientHeader(buf[:n]) {
				var p lanCursorPacket
				p.src = *src
				p.peerIP = netip.AddrFrom4([4]byte{192, 168, 1, 60})
				copy(p.data[:], buf[:n])
				packets <- p
			}
		}
	}()
	defer func() {
		_ = srvConn.Close()
		<-readerDone
		close(packets)
		<-done
	}()

	cliConn, err := net.DialUDP("udp4", nil, srvConn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer cliConn.Close()

	var nonce [16]byte
	nonce[0] = 0x55
	sub := protocol.EncodeLanCursorSub(keys, nonce)
	if _, err := cliConn.Write(sub[:]); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 128)
	_ = cliConn.SetReadDeadline(time.Now().Add(time.Second))
	n, err := cliConn.Read(buf)
	if err != nil {
		t.Fatalf("read challenge: %v", err)
	}
	_, leaseID, err := protocol.DecodeLanCursorChallenge(buf[:n], keys)
	if err != nil {
		t.Fatal(err)
	}

	confirm := protocol.EncodeLanCursorConfirm(keys, nonce, leaseID)
	if _, err := cliConn.Write(confirm[:]); err != nil {
		t.Fatal(err)
	}
	_ = cliConn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := cliConn.Read(buf); err != nil {
		t.Fatalf("read initial snapshot: %v", err)
	}

	// Send duplicate CONFIRM at 90ms (should NOT extend 140ms TTL!).
	time.Sleep(90 * time.Millisecond)
	if _, err := cliConn.Write(confirm[:]); err != nil {
		t.Fatal(err)
	}
	_ = cliConn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := cliConn.Read(buf); err != nil {
		t.Fatalf("duplicate confirm while live should echo snapshot: %v", err)
	}

	// Wait another 80ms (total ~170ms > 140ms TTL, well BEFORE 5s sweep).
	// If duplicate CONFIRM had extended TTL, the lease would still be alive until ~230ms.
	// And RENEW arriving before sweep MUST reject the expired lease and unsubscribe!
	time.Sleep(80 * time.Millisecond)
	renew1, err := protocol.EncodeLanCursorLeaseControl(protocol.LanCursorMagicRenew, keys, leaseID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cliConn.Write(renew1[:]); err != nil {
		t.Fatal(err)
	}
	_ = cliConn.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	if _, err := cliConn.Read(buf); err == nil {
		t.Fatal("RENEW unexpectedly revived expired lease (or duplicate CONFIRM extended TTL)")
	}
	if hub.SubscriberCount() != 0 {
		t.Fatalf("expired lease was not cleaned up inline on RENEW: subs=%d", hub.SubscriberCount())
	}

	// Replaying CONFIRM after expiry must also be rejected!
	if _, err := cliConn.Write(confirm[:]); err != nil {
		t.Fatal(err)
	}
	_ = cliConn.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	if _, err := cliConn.Read(buf); err == nil {
		t.Fatal("replayed CONFIRM resurrected expired lease")
	}
}

func TestLANCursorForgedSubDoesNotExhaustValidClientRateLimit(t *testing.T) {
	var probeKey [32]byte
	for i := range probeKey {
		probeKey[i] = byte(i + 31)
	}
	keys, err := protocol.DeriveLanCursorKeys(probeKey[:])
	if err != nil {
		t.Fatal(err)
	}

	srvConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}

	hub := newStubCursorSource()
	packets := make(chan lanCursorPacket, lanCursorPacketQueueSize)
	done := make(chan struct{})
	go serveLANCursor(srvConn, keys, CursorConfig{
		CursorSource:   hub,
		IsStreamActive: func() bool { return true },
	}, packets, done)

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		buf := make([]byte, 256)
		for {
			n, src, err := srvConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n == protocol.LanCursorControlSize && protocol.IsLanCursorClientHeader(buf[:n]) {
				var p lanCursorPacket
				p.src = *src
				p.peerIP = netip.AddrFrom4([4]byte{192, 168, 1, 70})
				copy(p.data[:], buf[:n])
				packets <- p
			}
		}
	}()
	defer func() {
		_ = srvConn.Close()
		<-readerDone
		close(packets)
		<-done
	}()

	cliConn, err := net.DialUDP("udp4", nil, srvConn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer cliConn.Close()

	// Send 16 forged SUB packets with valid header + keyID but bogus MAC from the same peerIP
	// (2x the per-IP authenticated budget of 8/s).
	var nonce [16]byte
	nonce[0] = 0x11
	forged := protocol.EncodeLanCursorSub(keys, nonce)
	forged[len(forged)-1] ^= 0xff
	for i := 0; i < 16; i++ {
		if _, err := cliConn.Write(forged[:]); err != nil {
			t.Fatal(err)
		}
	}

	// Legitimate SUB immediately afterward MUST still receive a valid CHALLENGE!
	validSub := protocol.EncodeLanCursorSub(keys, nonce)
	if _, err := cliConn.Write(validSub[:]); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 128)
	_ = cliConn.SetReadDeadline(time.Now().Add(time.Second))
	n, err := cliConn.Read(buf)
	if err != nil {
		t.Fatalf("forged SUB exhausted valid client's rate-limit budget: %v", err)
	}
	if _, _, err := protocol.DecodeLanCursorChallenge(buf[:n], keys); err != nil {
		t.Fatalf("invalid challenge after forged SUB flood: %v", err)
	}
}
