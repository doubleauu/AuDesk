package transport

import (
	"context"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"audesk/protocol"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/chacha20poly1305"
)

const (
	directMediaTypeByte = 0x0d
	mediaHeaderLen      = 1 + 8
	mediaPortLen        = 2
	mediaOverhead       = mediaHeaderLen + mediaPortLen + chacha20poly1305.Overhead
	mediaCounterLimit   = 1 << 62
	mediaReplaySize     = 2048
	mediaProbeLen       = 16
	mediaVideoQueueSize = 512
	mediaHighQueueSize  = 128
)

var (
	directMediaRegistry sync.Map // *quic.Conn -> *directMediaChannel
	mediaSendBuffers    = sync.Pool{New: func() any { return new(mediaSendBuffer) }}

	directMediaSent          atomic.Uint64
	directMediaReceived      atomic.Uint64
	directMediaVideoSent     atomic.Uint64
	directMediaVideoReceived atomic.Uint64
	directMediaAuthErrors    atomic.Uint64
	directMediaReplayDropped atomic.Uint64
)

func lookupDirectMedia(conn *quic.Conn) *directMediaChannel {
	media, ok := directMediaRegistry.Load(conn)
	if !ok {
		return nil
	}
	return media.(*directMediaChannel)
}

// IsDirectMedia reports whether conn has an active v2 media channel.
func IsDirectMedia(conn *quic.Conn) bool { return lookupDirectMedia(conn) != nil }

type muxPacketConn struct {
	net.PacketConn
	media atomic.Pointer[directMediaChannel]
}

func (m *muxPacketConn) ReadFrom(dst []byte) (int, net.Addr, error) {
	// The relay can read directly into QUIC's scratch buffer. Media uses the
	// payload in place; only QUIC packets need to move past the relay header.
	if relay, ok := m.PacketConn.(*relayPacketConn); ok && len(dst) > protocol.RelayMaxFrameLen {
		for {
			payload, err := relay.readPayload(dst[:protocol.RelayMaxFrameLen+1])
			if err != nil {
				return 0, nil, err
			}
			if !m.dispatchMedia(payload) {
				return copy(dst, payload), relay.remote, nil
			}
		}
	}
	for {
		n, addr, err := m.PacketConn.ReadFrom(dst)
		if err != nil || n == 0 || !m.dispatchMedia(dst[:n]) {
			return n, addr, err
		}
	}
}

func (m *muxPacketConn) dispatchMedia(payload []byte) bool {
	if payload[0] != directMediaTypeByte {
		return false
	}
	if media := m.media.Load(); media != nil {
		media.handleIncoming(payload)
	}
	return true
}

func (m *muxPacketConn) SetReadBuffer(bytes int) error {
	if conn, ok := m.PacketConn.(interface{ SetReadBuffer(int) error }); ok {
		return conn.SetReadBuffer(bytes)
	}
	return errors.ErrUnsupported
}

func (m *muxPacketConn) SetWriteBuffer(bytes int) error {
	if conn, ok := m.PacketConn.(interface{ SetWriteBuffer(int) error }); ok {
		return conn.SetWriteBuffer(bytes)
	}
	return errors.ErrUnsupported
}

type mediaReplayWindow struct {
	maxSeq uint64
	seen   [mediaReplaySize / 64]uint64
}

func (w *mediaReplayWindow) accepts(seq uint64) bool {
	if seq == 0 || seq >= mediaCounterLimit {
		return false
	}
	if seq > w.maxSeq {
		return true
	}
	return w.maxSeq-seq < mediaReplaySize && w.seen[mediaWord(seq)]&(1<<(seq%64)) == 0
}

func mediaWord(seq uint64) uint64 { return seq / 64 % (mediaReplaySize / 64) }

// commit reuses exactly the bits from expired sequence numbers in the ring.
// The caller must authenticate and check the sequence before committing it.
func (w *mediaReplayWindow) commit(seq uint64) {
	if seq > w.maxSeq {
		if seq-w.maxSeq >= mediaReplaySize {
			clear(w.seen[:])
		} else {
			for start := w.maxSeq + 1; start <= seq; {
				offset := start % 64
				count := min(seq-start+1, 64-offset)
				mask := (uint64(1)<<count - 1) << offset
				w.seen[mediaWord(start)] &^= mask
				start += count
			}
		}
		w.maxSeq = seq
	}
	w.seen[mediaWord(seq)] |= 1 << (seq % 64)
}

type mediaHandler func(port uint16, payload []byte)

type receivedMedia struct {
	port     uint16
	size     uint16
	queuedAt time.Time
	payload  [maxGameDatagram]byte
}

type mediaReceiveQueue struct {
	ready   chan *receivedMedia
	free    chan *receivedMedia
	dropped *atomic.Uint64
}

func newMediaReceiveQueue(size int, dropped *atomic.Uint64) mediaReceiveQueue {
	q := mediaReceiveQueue{ready: make(chan *receivedMedia, size), free: make(chan *receivedMedia, size), dropped: dropped}
	frames := make([]receivedMedia, size)
	for i := range frames {
		q.free <- &frames[i]
	}
	return q
}

type mediaReceiver struct {
	ctx            context.Context
	high, video    mediaReceiveQueue
	workersRunning atomic.Int32
	done           chan struct{}
}

func (r *mediaReceiver) enqueue(port uint16, payload []byte) {
	if r.ctx.Err() != nil {
		return
	}
	queue := &r.high
	if port == videoPort {
		queue = &r.video
	}
	select {
	case frame := <-queue.free:
		frame.port = port
		frame.size = uint16(copy(frame.payload[:], payload))
		if port == videoPort {
			frame.queuedAt = time.Now()
		}
		// Every occupied slot has a corresponding buffer, including the slot
		// reserved above, so publishing to ready cannot block the UDP reader.
		queue.ready <- frame
	default:
		queue.dropped.Add(1)
	}
}

func (r *mediaReceiver) run(queue *mediaReceiveQueue, handle mediaHandler) {
	defer func() {
		if r.workersRunning.Add(-1) == 0 {
			close(r.done)
		}
	}()
	for r.ctx.Err() == nil {
		select {
		case <-r.ctx.Done():
			return
		case frame := <-queue.ready:
			if r.ctx.Err() == nil {
				if frame.port == videoPort && time.Since(frame.queuedAt) > videoMaxAge {
					videoStaleDropped.Add(1)
				} else {
					handle(frame.port, frame.payload[:frame.size])
				}
			}
			queue.free <- frame
		}
	}
}

type mediaSendBuffer struct {
	data  [protocol.RelayMaxPayloadLen]byte
	nonce [chacha20poly1305.NonceSize]byte
}

type directMediaChannel struct {
	ctx       context.Context
	base      net.PacketConn
	remote    net.Addr
	sendAEAD  cipher.AEAD
	recvAEAD  cipher.AEAD
	sendSalt  string
	recvSalt  string
	sendSeq   atomic.Uint64
	replayMu  sync.Mutex
	replay    mediaReplayWindow
	recvNonce [chacha20poly1305.NonceSize]byte // guarded by replayMu
	initiator bool
	receiver  atomic.Pointer[mediaReceiver]
	probeCh   chan [mediaProbeLen]byte
}

func newDirectMediaChannel(ctx context.Context, base net.PacketConn, remote net.Addr, keys []byte, initiator bool) *directMediaChannel {
	defer clear(keys)
	// The TLS exporter provides two fixed-length ChaCha20-Poly1305 keys.
	clientToHost, _ := chacha20poly1305.New(keys[:chacha20poly1305.KeySize])
	hostToClient, _ := chacha20poly1305.New(keys[chacha20poly1305.KeySize:])
	m := &directMediaChannel{
		ctx: ctx, base: base, remote: remote, initiator: initiator, probeCh: make(chan [mediaProbeLen]byte, 8),
		sendAEAD: clientToHost, recvAEAD: hostToClient, sendSalt: "ADMC", recvSalt: "ADMH",
	}
	if !initiator {
		m.sendAEAD, m.recvAEAD = m.recvAEAD, m.sendAEAD
		m.sendSalt, m.recvSalt = m.recvSalt, m.sendSalt
	}
	return m
}

func validMediaPayload(port uint16, size int) bool {
	if port == 0 {
		return size == mediaProbeLen
	}
	for _, known := range udpPorts {
		if port == known {
			return size >= 1 && size <= maxGameDatagram
		}
	}
	return false
}

func (m *directMediaChannel) nextSequence() (uint64, error) {
	for {
		previous := m.sendSeq.Load()
		seq := previous + 1
		// Pion's STUN classifier tests just bytes 4..7 for the magic cookie.
		// Skip that block of 256 counter values so ICE carries every frame.
		if uint32(seq>>8) == 0x2112a442 {
			seq += 256 - seq%256
		}
		if seq >= mediaCounterLimit {
			return 0, errors.New("direct media counter exhausted")
		}
		if m.sendSeq.CompareAndSwap(previous, seq) {
			return seq, nil
		}
	}
}

func (m *directMediaChannel) Send(port uint16, payload []byte) error {
	if !validMediaPayload(port, len(payload)) {
		return errors.New("invalid direct media port or payload size")
	}
	if err := m.ctx.Err(); err != nil {
		return err
	}
	seq, err := m.nextSequence()
	if err != nil {
		return err
	}
	buffer := mediaSendBuffers.Get().(*mediaSendBuffer)
	defer mediaSendBuffers.Put(buffer)
	header := buffer.data[:mediaHeaderLen]
	header[0] = directMediaTypeByte
	binary.BigEndian.PutUint64(header[1:], seq)
	plain := buffer.data[mediaHeaderLen : mediaHeaderLen+mediaPortLen+len(payload)]
	binary.BigEndian.PutUint16(plain, port)
	copy(plain[mediaPortLen:], payload)
	copy(buffer.nonce[:4], m.sendSalt)
	copy(buffer.nonce[4:], header[1:])
	frame := m.sendAEAD.Seal(header, buffer.nonce[:], plain, header)
	n, err := m.base.WriteTo(frame, m.remote)
	if err != nil {
		return err
	}
	if n != len(frame) {
		return io.ErrShortWrite
	}
	directMediaSent.Add(1)
	if port == videoPort {
		directMediaVideoSent.Add(1)
	}
	return nil
}

// attach keeps loopback writes off the QUIC reader. The forwarding instance
// closes its sockets on shutdown, waking any in-progress local writes.
func (m *directMediaChannel) attach(handle mediaHandler) func() {
	ctx, cancel := context.WithCancel(m.ctx)
	receiver := &mediaReceiver{
		ctx: ctx, done: make(chan struct{}),
		high:  newMediaReceiveQueue(mediaHighQueueSize, &highQueueDropped),
		video: newMediaReceiveQueue(mediaVideoQueueSize, &videoQueueDropped),
	}
	receiver.workersRunning.Store(2)
	go receiver.run(&receiver.high, handle)
	go receiver.run(&receiver.video, handle)
	m.receiver.Store(receiver)
	return func() {
		m.receiver.CompareAndSwap(receiver, nil)
		cancel()
	}
}

func (m *directMediaChannel) deliverProbe(payload []byte) {
	select {
	case m.probeCh <- [mediaProbeLen]byte(payload):
	default:
	}
}

func (m *directMediaChannel) handleIncoming(raw []byte) {
	if len(raw) <= mediaOverhead || len(raw) > mediaOverhead+maxGameDatagram {
		return
	}
	plain := m.openIncoming(raw)
	if plain == nil {
		return
	}

	port := binary.BigEndian.Uint16(plain)
	payload := plain[mediaPortLen:]
	if !validMediaPayload(port, len(payload)) {
		return
	}
	directMediaReceived.Add(1)
	if port == videoPort {
		directMediaVideoReceived.Add(1)
	}
	if port == 0 && m.initiator {
		m.deliverProbe(payload)
	} else if receiver := m.receiver.Load(); receiver != nil {
		receiver.enqueue(port, payload)
	}
}

func (m *directMediaChannel) openIncoming(raw []byte) []byte {
	header := raw[:mediaHeaderLen]
	seq := binary.BigEndian.Uint64(header[1:])
	m.replayMu.Lock()
	defer m.replayMu.Unlock()
	if !m.replay.accepts(seq) {
		directMediaReplayDropped.Add(1)
		return nil
	}
	copy(m.recvNonce[:4], m.recvSalt)
	copy(m.recvNonce[4:], header[1:])
	// The mux owns the read buffer until dispatch returns.
	ciphertext := raw[mediaHeaderLen:]
	plain, err := m.recvAEAD.Open(ciphertext[:0], m.recvNonce[:], ciphertext, header)
	if err != nil {
		directMediaAuthErrors.Add(1)
		return nil
	}
	m.replay.commit(seq)
	return plain
}
