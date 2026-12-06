package transport

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math/rand/v2"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/pion/stun/v4"
	"github.com/quic-go/quic-go"
)

type mediaTestPacketConn struct {
	net.PacketConn
	mu     sync.Mutex
	frames [][]byte
}

func (p *mediaTestPacketConn) WriteTo(frame []byte, _ net.Addr) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frames = append(p.frames, slices.Clone(frame))
	return len(frame), nil
}

func testMediaPair(t *testing.T, base net.PacketConn) (*directMediaChannel, *directMediaChannel) {
	t.Helper()
	keys := bytes.Repeat([]byte{0xa5}, 64)
	copy(keys[32:], bytes.Repeat([]byte{0x5a}, 32))
	clientKeys, hostKeys := slices.Clone(keys), slices.Clone(keys)
	client := newDirectMediaChannel(context.Background(), base, nil, clientKeys, true)
	host := newDirectMediaChannel(context.Background(), base, nil, hostKeys, false)
	if !bytes.Equal(clientKeys, make([]byte, 64)) || !bytes.Equal(hostKeys, make([]byte, 64)) {
		t.Fatal("exporter keys were left in the input buffer")
	}
	return client, host
}

func TestDirectMediaRoundTripAndTampering(t *testing.T) {
	base := &mediaTestPacketConn{}
	client, host := testMediaPair(t, base)
	probe := bytes.Repeat([]byte{1}, mediaProbeLen)
	payload := bytes.Repeat([]byte{0xb6}, maxGameDatagram)
	before := GetForwardStats()
	type deliveredFrame struct {
		port    uint16
		payload []byte
	}
	delivered := make(chan deliveredFrame, 2)
	defer host.attach(func(port uint16, data []byte) {
		delivered <- deliveredFrame{port, slices.Clone(data)}
	})()
	if err := client.Send(videoPort, payload); err != nil {
		t.Fatal(err)
	}
	frame := base.frames[0]
	if len(frame) != 1187 || frame[0] != directMediaTypeByte || binary.BigEndian.Uint64(frame[1:]) != 1 {
		t.Fatalf("unexpected maximum-size media frame: %d bytes, header %x", len(frame), frame[:mediaHeaderLen])
	}
	for _, index := range []int{0, 2, mediaHeaderLen, len(frame) - 1} {
		altered := slices.Clone(frame)
		altered[index] ^= 1
		host.handleIncoming(altered)
		if host.replay != (mediaReplayWindow{}) || len(delivered) != 0 {
			t.Fatal("an unauthenticated frame changed the replay window or reached forwarding")
		}
	}
	client.handleIncoming(slices.Clone(frame)) // The opposite direction uses a different key and nonce salt.
	if client.replay != (mediaReplayWindow{}) {
		t.Fatal("a reflected media frame changed the replay window")
	}
	host.handleIncoming(slices.Clone(frame))
	host.handleIncoming(slices.Clone(frame))
	if host.replay.maxSeq != 1 {
		t.Fatal("a valid frame must be delivered once even after tampering attempts")
	}
	select {
	case got := <-delivered:
		if got.port != videoPort || !bytes.Equal(got.payload, payload) {
			t.Fatalf("unexpected decrypted media: port=%d payload length=%d", got.port, len(got.payload))
		}
	case <-time.After(time.Second):
		t.Fatal("decrypted media did not reach forwarding")
	}
	if err := host.Send(0, probe); err != nil {
		t.Fatal(err)
	}
	client.handleIncoming(slices.Clone(base.frames[1]))
	select {
	case got := <-client.probeCh:
		if !bytes.Equal(got[:], probe) {
			t.Fatal("reverse-direction probe mismatch")
		}
	default:
		t.Fatal("reverse-direction probe did not arrive")
	}
	after := GetForwardStats()
	if after.DirectMediaSent-before.DirectMediaSent != 2 ||
		after.DirectMediaReceived-before.DirectMediaReceived != 2 ||
		after.DirectMediaAuthErrors-before.DirectMediaAuthErrors != 5 ||
		after.DirectMediaReplayDropped-before.DirectMediaReplayDropped != 1 {
		t.Fatalf("incorrect direct media counters: before=%+v after=%+v", before, after)
	}
}

func TestDirectMediaVideoBurst(t *testing.T) {
	const count = 256
	base := &mediaTestPacketConn{}
	client, host := testMediaPair(t, base)
	var payload [maxGameDatagram]byte
	for i := range count {
		binary.BigEndian.PutUint16(payload[:], uint16(i))
		if err := client.Send(videoPort, payload[:]); err != nil {
			t.Fatal(err)
		}
	}
	seen := make(chan uint16, count)
	detach := host.attach(func(port uint16, data []byte) {
		seen <- binary.BigEndian.Uint16(data)
	})
	defer detach()
	before := GetForwardStats()
	for _, frame := range base.frames {
		host.handleIncoming(frame)
		clear(frame) // The UDP reader can reuse its scratch buffer immediately.
	}
	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	for want := range count {
		select {
		case got := <-seen:
			if got != uint16(want) {
				t.Fatalf("received frame %d, want %d", got, want)
			}
		case <-timeout.C:
			t.Fatalf("received %d of %d frames", want, count)
		}
	}
	after := GetForwardStats()
	if after.VideoQueueDropped != before.VideoQueueDropped || after.VideoStaleDropped != before.VideoStaleDropped {
		t.Fatalf("burst caused drops: before=%+v after=%+v", before, after)
	}
}

func TestDirectMediaHighQueueOverflowAndDetach(t *testing.T) {
	_, host := testMediaPair(t, &mediaTestPacketConn{})
	started := make(chan struct{})
	release := make(chan struct{})
	var released sync.Once
	unblock := func() { released.Do(func() { close(release) }) }
	defer unblock()
	detach := host.attach(func(uint16, []byte) {
		close(started)
		<-release
	})
	defer detach()
	receiver := host.receiver.Load()
	receiver.enqueue(47999, []byte{1})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("control handler did not start")
	}
	before := GetForwardStats()
	for range mediaHighQueueSize + 1 {
		receiver.enqueue(48000, []byte{2})
	}
	after := GetForwardStats()
	if after.HighQueueDropped-before.HighQueueDropped != 2 || after.VideoQueueDropped != before.VideoQueueDropped {
		t.Fatalf("unexpected overflow counters: before=%+v after=%+v", before, after)
	}
	detach()
	unblock()
	select {
	case <-receiver.done:
	case <-time.After(time.Second):
		t.Fatal("workers did not exit with queued frames")
	}
}

func TestDirectMediaReceiverDoesNotBlockQUIC(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	listen := func() net.PacketConn {
		t.Helper()
		conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	hostUDP, clientUDP := listen(), listen()
	hostCert, hostFP, err := MakeEphemeralCert()
	if err != nil {
		t.Fatal(err)
	}
	clientCert, clientFP, err := MakeEphemeralCert()
	if err != nil {
		t.Fatal(err)
	}
	type hostResult struct {
		conn *quic.Conn
		err  error
	}
	ready := make(chan hostResult, 1)
	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		conn, tr, err := connectPinnedQUIC(ctx, hostUDP, clientUDP.LocalAddr(), hostCert, clientFP, false)
		if tr != nil {
			defer tr.Close()
		}
		ready <- hostResult{conn, err}
		<-ctx.Done()
	}()
	defer func() { cancel(); <-hostDone }()
	clientConn, clientTransport, err := connectPinnedQUIC(ctx, clientUDP, hostUDP.LocalAddr(), clientCert, hostFP, true)
	if err != nil {
		t.Fatal(err)
	}
	defer clientTransport.Close()
	host := <-ready
	if host.err != nil {
		t.Fatal(host.err)
	}
	clientMedia, hostMedia := lookupDirectMedia(clientConn), lookupDirectMedia(host.conn)
	started := make(chan struct{}, 1)
	control := make(chan []byte, 1)
	detach := hostMedia.attach(func(port uint16, payload []byte) {
		switch port {
		case videoPort:
			started <- struct{}{}
			<-host.conn.Context().Done() // Simulate a write stalled until its socket closes.
		case 47999:
			control <- slices.Clone(payload)
		case 0:
			_ = hostMedia.Send(0, payload)
		}
	})
	defer detach()
	receiver := hostMedia.receiver.Load()
	if err := clientMedia.Send(videoPort, []byte{1}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("video did not enter the blocked handler")
	}
	before := GetForwardStats().VideoQueueDropped
	for range cap(receiver.video.ready) + 8 {
		if err := clientMedia.Send(videoPort, []byte{2}); err != nil {
			t.Fatal(err)
		}
	}
	if err := clientMedia.Send(47999, []byte{3}); err != nil {
		t.Fatal(err)
	}
	if err := WaitDatagram(clientConn); err != nil {
		t.Fatalf("probe stalled behind video: %v", err)
	}
	select {
	case data := <-control:
		if !bytes.Equal(data, []byte{3}) {
			t.Fatal("control payload did not survive reuse of the mux buffer")
		}
	case <-ctx.Done():
		t.Fatal("control media stalled behind video")
	}
	if GetForwardStats().VideoQueueDropped <= before {
		t.Fatal("overflow video was not dropped")
	}
	stream, err := clientConn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = stream.SetWriteDeadline(time.Now().Add(time.Second))
	if _, err := stream.Write([]byte("control")); err != nil {
		t.Fatal(err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	remote, err := host.conn.AcceptStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = remote.SetReadDeadline(time.Now().Add(time.Second))
	if data, err := io.ReadAll(remote); err != nil || string(data) != "control" {
		t.Fatalf("QUIC stream stalled or corrupted: %q (%v)", data, err)
	}
	_ = host.conn.CloseWithError(0, "test complete")
	select {
	case <-receiver.done:
	case <-ctx.Done():
		t.Fatal("media workers did not stop when the connection closed")
	}
}

func TestMediaReplayWindow(t *testing.T) {
	var w mediaReplayWindow
	for _, seq := range []uint64{0, mediaCounterLimit} {
		if w.accepts(seq) {
			t.Fatalf("out-of-range sequence %d accepted", seq)
		}
	}
	w.commit(2)
	w.commit(2049)
	if w.accepts(1) || w.accepts(2) || !w.accepts(3) || !w.accepts(2048) {
		t.Fatal("an unaligned jump corrupted the window boundary")
	}
	w.commit(3)
	w.commit(2050)
	if w.accepts(3) || !w.accepts(4) {
		t.Fatal("a single-step rotation corrupted the window boundary")
	}
	w.commit(5000)
	if !w.accepts(2953) || w.accepts(2952) || w.accepts(5000) {
		t.Fatal("a full-window jump failed to discard old bits")
	}

	rng := rand.New(rand.NewPCG(1, 2))
	accepted := make(map[uint64]bool)
	maxSeq := w.maxSeq
	accepted[maxSeq] = true
	for range 20000 {
		seq := maxSeq + uint64(rng.IntN(2250)) - 2244
		want := (seq > maxSeq || maxSeq-seq < mediaReplaySize) && !accepted[seq]
		if got := w.accepts(seq); got != want {
			t.Fatalf("sequence %d with max %d: accepts=%t, want %t", seq, maxSeq, got, want)
		}
		if want {
			w.commit(seq)
			maxSeq = max(maxSeq, seq)
			accepted[seq] = true
		}
	}
}

func TestDirectMediaSendCounter(t *testing.T) {
	base := &mediaTestPacketConn{}
	client, _ := testMediaPair(t, base)
	for _, invalid := range []struct{ port, size int }{{0, 1}, {47990, 1}, {videoPort, 0}, {videoPort, maxGameDatagram + 1}} {
		if err := client.Send(uint16(invalid.port), make([]byte, invalid.size)); err == nil {
			t.Fatalf("sent an invalid port or payload: %+v", invalid)
		}
	}
	if client.sendSeq.Load() != 0 {
		t.Fatal("invalid media changed the counter")
	}

	var sends sync.WaitGroup
	for range 64 {
		sends.Go(func() {
			if err := client.Send(videoPort, []byte{1}); err != nil {
				t.Error(err)
			}
		})
	}
	sends.Wait()
	seen := make(map[uint64]bool)
	for _, frame := range base.frames {
		seq := binary.BigEndian.Uint64(frame[1:mediaHeaderLen])
		if seq < 1 || seq > 64 || seen[seq] {
			t.Fatalf("invalid or reused sequence %d", seq)
		}
		seen[seq] = true
	}
	if len(seen) != 64 {
		t.Fatalf("sent %d of 64 concurrent packets", len(seen))
	}

	cookieStart := uint64(0x2112a442) << 8
	client.sendSeq.Store(cookieStart - 1)
	if err := client.Send(videoPort, []byte{1}); err != nil {
		t.Fatal(err)
	}
	frame := base.frames[len(base.frames)-1]
	if seq := binary.BigEndian.Uint64(frame[1:mediaHeaderLen]); seq != cookieStart+256 || stun.IsMessage(frame) {
		t.Fatal("counter did not skip the range classified as STUN by Pion")
	}
	client.sendSeq.Store(mediaCounterLimit - 2)
	if err := client.Send(videoPort, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := client.Send(videoPort, []byte{1}); err == nil || client.sendSeq.Load() != mediaCounterLimit-1 {
		t.Fatal("counter did not stop before the nonce limit")
	}
}

func TestMediaMuxDropsUnnegotiatedFrames(t *testing.T) {
	listener, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	peer, err := net.Dial("udp4", listener.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	mux := &muxPacketConn{PacketConn: listener}
	_ = mux.SetReadDeadline(time.Now().Add(time.Second))
	_, _ = peer.Write([]byte{directMediaTypeByte})
	_, _ = peer.Write([]byte{0x40, 2, 3})
	var buffer [1200]byte
	n, _, err := mux.ReadFrom(buffer[:])
	if err != nil || !bytes.Equal(buffer[:n], []byte{0x40, 2, 3}) {
		t.Fatalf("mux did not pass the next QUIC packet: %x, %v", buffer[:n], err)
	}
}
