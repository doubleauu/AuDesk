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
)

var (
	directMediaRegistry sync.Map // *quic.Conn -> *directMediaChannel
	mediaBuffers        = sync.Pool{New: func() any { return new([protocol.RelayMaxPayloadLen]byte) }}

	directMediaSent          atomic.Uint64
	directMediaReceived      atomic.Uint64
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
	for {
		n, addr, err := m.PacketConn.ReadFrom(dst)
		if err != nil || n == 0 || dst[0] != directMediaTypeByte {
			return n, addr, err
		}
		if media := m.media.Load(); media != nil {
			media.handleIncoming(dst[:n])
		}
	}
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

type directMediaChannel struct {
	ctx      context.Context
	base     net.PacketConn
	remote   net.Addr
	sendAEAD cipher.AEAD
	recvAEAD cipher.AEAD
	sendSalt string
	recvSalt string
	sendSeq  atomic.Uint64
	replayMu sync.Mutex
	replay   mediaReplayWindow
	handler  atomic.Pointer[mediaHandler]
	probeCh  chan [mediaProbeLen]byte
}

func newDirectMediaChannel(ctx context.Context, base net.PacketConn, remote net.Addr, keys []byte, initiator bool) *directMediaChannel {
	defer clear(keys)
	// The TLS exporter provides two fixed-length ChaCha20-Poly1305 keys.
	clientToHost, _ := chacha20poly1305.New(keys[:chacha20poly1305.KeySize])
	hostToClient, _ := chacha20poly1305.New(keys[chacha20poly1305.KeySize:])
	m := &directMediaChannel{
		ctx: ctx, base: base, remote: remote, probeCh: make(chan [mediaProbeLen]byte, 8),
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
	buffer := mediaBuffers.Get().(*[protocol.RelayMaxPayloadLen]byte)
	defer mediaBuffers.Put(buffer)
	header := buffer[:mediaHeaderLen]
	header[0] = directMediaTypeByte
	binary.BigEndian.PutUint64(header[1:], seq)
	plain := buffer[mediaHeaderLen : mediaHeaderLen+mediaPortLen+len(payload)]
	binary.BigEndian.PutUint16(plain, port)
	copy(plain[mediaPortLen:], payload)
	var nonce [chacha20poly1305.NonceSize]byte
	copy(nonce[:4], m.sendSalt)
	copy(nonce[4:], header[1:])
	frame := m.sendAEAD.Seal(header, nonce[:], plain, header)
	n, err := m.base.WriteTo(frame, m.remote)
	if err != nil {
		return err
	}
	if n != len(frame) {
		return io.ErrShortWrite
	}
	directMediaSent.Add(1)
	return nil
}

// attach scopes a handler to a forwarding instance. Payloads are borrowed
// from the receive buffer and are valid only for the duration of the call.
func (m *directMediaChannel) attach(handle mediaHandler) func() {
	m.handler.Store(&handle)
	return func() { m.handler.CompareAndSwap(&handle, nil) }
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
	header := raw[:mediaHeaderLen]
	seq := binary.BigEndian.Uint64(header[1:])
	m.replayMu.Lock()
	acceptable := m.replay.accepts(seq)
	m.replayMu.Unlock()
	if !acceptable {
		directMediaReplayDropped.Add(1)
		return
	}
	var nonce [chacha20poly1305.NonceSize]byte
	copy(nonce[:4], m.recvSalt)
	copy(nonce[4:], header[1:])
	// The mux owns this read buffer until the callback finishes. Reusing it
	// avoids a per-packet plaintext allocation through the AEAD interface.
	ciphertext := raw[mediaHeaderLen:]
	plain, err := m.recvAEAD.Open(ciphertext[:0], nonce[:], ciphertext, header)
	if err != nil {
		directMediaAuthErrors.Add(1)
		return
	}
	m.replayMu.Lock()
	if !m.replay.accepts(seq) {
		m.replayMu.Unlock()
		directMediaReplayDropped.Add(1)
		return
	}
	m.replay.commit(seq)
	m.replayMu.Unlock()

	port := binary.BigEndian.Uint16(plain)
	payload := plain[mediaPortLen:]
	if !validMediaPayload(port, len(payload)) {
		return
	}
	directMediaReceived.Add(1)
	if handle := m.handler.Load(); handle != nil {
		(*handle)(port, payload)
	} else if port == 0 {
		m.deliverProbe(payload)
	}
}
