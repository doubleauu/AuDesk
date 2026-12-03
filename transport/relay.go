package transport

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"audesk/protocol"

	"github.com/quic-go/quic-go"
)

const (
	relayKeepAliveInterval = 4 * time.Second // Keep the NAT mapping alive during idle QUIC sessions.
	relayRebindCheck       = 25 * time.Millisecond
	relayRebindMinGap      = 100 * time.Millisecond
	relayRebindSilence     = 150 * time.Millisecond
	relaySocketBuffer      = 4 * 1024 * 1024
)

var (
	relayClockStart  = time.Now()
	relayRebindCount atomic.Uint64
	relayBuffers     = sync.Pool{New: func() any { return new([protocol.RelayMaxFrameLen + 1]byte) }}
)

// GetRelayRebindCount returns the number of fast-path bind frames sent by this process.
func GetRelayRebindCount() uint64 { return relayRebindCount.Load() }

func relayNowNs() int64 { return time.Since(relayClockStart).Nanoseconds() }

// ErrRelayBindFailed means the relay address could not be reached or did not
// acknowledge the bind. Only these failures warrant trying another address.
var ErrRelayBindFailed = errors.New("relay bind failed")

// RelaySession establishes an end-to-end authenticated QUIC tunnel over an
// Audesk single-port UDP relay (IPv4 or IPv6), replacing WireGuard fallback.
type RelaySession struct {
	cert        tls.Certificate
	fingerprint string
	ctx         context.Context
	cancel      context.CancelFunc
	seq         atomic.Uint64
	traffic     outerTrafficCounters

	mu            sync.Mutex
	run           bool
	quic          *quic.Conn
	selectedPath  string
	closeDone     chan struct{}
	closedTickets map[protocol.RelaySessionID]struct{}
}

func NewRelaySession() (*RelaySession, error) {
	return NewRelaySessionContext(context.Background())
}

func NewRelaySessionContext(parent context.Context) (*RelaySession, error) {
	if parent == nil {
		parent = context.Background()
	}
	cert, fp, err := MakeEphemeralCert()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	return &RelaySession{
		cert:        cert,
		fingerprint: fp,
		ctx:         ctx,
		cancel:      cancel,
	}, nil
}

func (r *RelaySession) Fingerprint() string {
	return r.fingerprint
}

// Connect binds to the VPS UDP relay using an HMAC-authenticated monotonic
// sequence frame, waits for matching ACK, and runs the mutually pinned QUIC
// handshake. Only pre-ACK failures permit retrying the same ticket. After a
// post-bind failure, a fresh ticket can still use this session's certificate.
func (r *RelaySession) Connect(
	relayAddr string,
	sessionIDHex string,
	roleTokenHex string,
	remoteFingerprint string,
	role byte,
	timeout time.Duration,
) (*quic.Conn, error) {
	if role != protocol.RelayRoleClient && role != protocol.RelayRoleHost {
		return nil, errors.New("invalid relay role")
	}
	sessionID, err := protocol.ParseRelaySessionID(sessionIDHex)
	if err != nil {
		return nil, err
	}
	roleToken, err := protocol.ParseRelayToken(roleTokenHex)
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	if err := r.ctx.Err(); err != nil {
		r.mu.Unlock()
		return nil, err
	}
	if _, closed := r.closedTickets[sessionID]; closed {
		r.mu.Unlock()
		return nil, errors.New("relay ticket already closed")
	}
	if r.run {
		r.mu.Unlock()
		return nil, errors.New("relay session already in use")
	}
	r.run = true
	r.mu.Unlock()

	resetOnErr := func() {
		r.mu.Lock()
		if r.quic == nil {
			r.run = false
		}
		r.mu.Unlock()
	}

	ctx, cancel := context.WithTimeout(r.ctx, timeout)
	defer cancel()

	// A connected socket surfaces asynchronous ICMP errors through Read.
	conn, err := (&net.Dialer{}).DialContext(ctx, "udp", relayAddr)
	if err != nil {
		resetOnErr()
		return nil, fmt.Errorf("%w: dial relay UDP: %w", ErrRelayBindFailed, err)
	}
	udpConn := conn.(*net.UDPConn)
	udpAddr := udpConn.RemoteAddr().(*net.UDPAddr)
	network := "udp4"
	if udpAddr.IP.To4() == nil {
		network = "udp6"
	}
	_ = udpConn.SetReadBuffer(relaySocketBuffer)
	_ = udpConn.SetWriteBuffer(relaySocketBuffer)

	initiator := role == protocol.RelayRoleClient
	clientSynth := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1}
	hostSynth := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 2), Port: 1}
	packet := &relayPacketConn{
		conn:      udpConn,
		sessionID: sessionID,
		role:      role,
		roleToken: roleToken,
		seq:       &r.seq,
		local:     hostSynth,
		remote:    clientSynth,
		rebindCh:  make(chan struct{}, 1),
		traffic:   &r.traffic,
	}
	if initiator {
		packet.local, packet.remote = clientSynth, hostSynth
	}

	bindCtx, cancelBind := context.WithTimeout(ctx, 2*time.Second)
	err = packet.bind(bindCtx)
	cancelBind()
	if err != nil {
		_ = udpConn.Close()
		resetOnErr()
		return nil, fmt.Errorf("%w: %w", ErrRelayBindFailed, err)
	}
	_ = udpConn.SetReadDeadline(time.Time{})

	keepaliveCtx, cancelKeepalive := context.WithCancel(r.ctx)
	keepaliveDone := make(chan struct{})
	go func() {
		defer close(keepaliveDone)
		packet.runKeepalive(keepaliveCtx)
	}()
	stopKeepalive := func() {
		cancelKeepalive()
		<-keepaliveDone
	}

	connection, qTransport, err := connectPinnedQUIC(ctx, packet, packet.remote, r.cert, remoteFingerprint, initiator)
	if err == nil && ctx.Err() != nil {
		_ = connection.CloseWithError(0, "ending relay handshake")
		_ = qTransport.Close()
		err = ctx.Err()
	}
	if err != nil {
		stopKeepalive()
		packet.closeTicket()
		r.mu.Lock()
		if r.closedTickets == nil {
			r.closedTickets = make(map[protocol.RelaySessionID]struct{})
		}
		r.closedTickets[sessionID] = struct{}{}
		r.run = false
		r.mu.Unlock()
		return nil, err
	}

	pathLabel := fmt.Sprintf("relay %s %s", network, udpAddr.String())
	doneCh := make(chan struct{})
	r.mu.Lock()
	r.quic = connection
	r.selectedPath = pathLabel
	r.closeDone = doneCh
	r.mu.Unlock()

	go func() {
		defer close(doneCh)
		select {
		case <-r.ctx.Done():
			_ = connection.CloseWithError(0, "ending relay session")
		case <-connection.Context().Done():
		}
		stopKeepalive()
		_ = qTransport.Close()
		packet.closeTicket()
	}()
	return connection, nil
}

func (r *RelaySession) SelectedPath() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.selectedPath
}

func (r *RelaySession) OuterTraffic() OuterTraffic { return r.traffic.snapshot() }

func (r *RelaySession) Close() {
	r.cancel()
	r.mu.Lock()
	done := r.closeDone
	r.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(1500 * time.Millisecond):
		}
	}
}

type relayPacketConn struct {
	conn                *net.UDPConn
	sessionID           protocol.RelaySessionID
	role                byte
	roleToken           protocol.RelayToken
	seq                 *atomic.Uint64
	local, remote       *net.UDPAddr
	unackedWriteSinceNs atomic.Int64
	lastReadNs          atomic.Int64
	lastRebindNs        atomic.Int64
	rebindCh            chan struct{}
	traffic             *outerTrafficCounters
}

func (p *relayPacketConn) read(buf []byte) (int, error) {
	n, err := p.conn.Read(buf)
	if p.traffic != nil {
		p.traffic.received(n)
	}
	return n, err
}

func (p *relayPacketConn) write(buf []byte) (int, error) {
	n, err := p.conn.Write(buf)
	if p.traffic != nil {
		p.traffic.sent(n)
	}
	return n, err
}

func (p *relayPacketConn) closeTicket() {
	// Release the relay quota while the bound socket is still available.
	frame := protocol.EncodeCloseFrame(p.role, p.sessionID, p.seq.Add(1), p.roleToken)
	_, _ = p.write(frame[:])
	_ = p.conn.Close()
}

func (p *relayPacketConn) writeBind() (uint64, error) {
	seq := p.seq.Add(1)
	frame := protocol.EncodeBindFrame(p.role, p.sessionID, seq, p.roleToken)
	p.lastRebindNs.Store(relayNowNs())
	_, err := p.write(frame[:])
	return seq, err
}

func (p *relayPacketConn) runKeepalive(ctx context.Context) {
	ticker := time.NewTicker(relayRebindCheck)
	defer ticker.Stop()
	lastRead := p.lastReadNs.Load()
	var nextRetry int64
	retryDelay := relayRebindSilence
	hintPending := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.rebindCh:
			hintPending = true
		case <-ticker.C:
		}
		if ctx.Err() != nil {
			return
		}

		if read := p.lastReadNs.Load(); read > lastRead {
			lastRead = read
			nextRetry = 0
			retryDelay = relayRebindSilence
		}
		now := relayNowNs()
		sinceBind := time.Duration(now - p.lastRebindNs.Load())
		if sinceBind < relayRebindMinGap {
			continue
		}
		since := p.unackedWriteSinceNs.Load()
		silent := since > 0 && time.Duration(now-since) >= relayRebindSilence
		if hintPending || (silent && now >= nextRetry) {
			hintPending = false
			if _, err := p.writeBind(); err == nil {
				relayRebindCount.Add(1)
			}
			nextRetry = p.lastRebindNs.Load() + retryDelay.Nanoseconds()
			if retryDelay == 1200*time.Millisecond {
				retryDelay = relayKeepAliveInterval
			} else {
				retryDelay = min(retryDelay*2, relayKeepAliveInterval)
			}
		} else if sinceBind >= relayKeepAliveInterval {
			_, _ = p.writeBind()
		}
	}
}

func (p *relayPacketConn) bind(ctx context.Context) error {
	cancelled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = p.conn.SetDeadline(time.Now())
		close(cancelled)
	})
	defer func() {
		if !stop() {
			<-cancelled
		}
		_ = p.conn.SetDeadline(time.Time{})
	}()
	var buf [protocol.RelayMaxFrameLen + 2]byte
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		seqNum, err := p.writeBind()
		if err != nil {
			return err
		}
		deadline := time.Now().Add(250 * time.Millisecond)
		if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
			deadline = ctxDeadline
		}
		_ = p.conn.SetReadDeadline(deadline)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		for {
			n, err := p.read(buf[:])
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if isMessageTooLong(err) {
					continue
				}
				// Retry a silent probe only. ICMP and other socket errors
				// must immediately return control to the route selector.
				var netErr net.Error
				if errors.As(err, &netErr) && netErr.Timeout() {
					break
				}
				return err
			}
			// Require exact sequence match with the bind attempt just transmitted (#16).
			if id, ackSeq, ok := protocol.DecodeAckFrame(buf[:n]); ok && id == p.sessionID && ackSeq == seqNum {
				p.lastReadNs.Store(relayNowNs())
				return nil
			}
		}
	}
}

func (p *relayPacketConn) ReadFrom(dst []byte) (int, net.Addr, error) {
	buf := relayBuffers.Get().(*[protocol.RelayMaxFrameLen + 1]byte)
	defer relayBuffers.Put(buf)
	for {
		payload, err := p.readPayload(buf[:])
		if err != nil {
			return 0, nil, err
		}
		// Never silently truncate a QUIC packet if the caller buffer is smaller.
		if len(payload) <= len(dst) {
			return copy(dst, payload), p.remote, nil
		}
	}
}

// readPayload uses a scratch buffer larger than the maximum wire frame so an
// oversized datagram is rejected on both truncating and error-returning sockets.
func (p *relayPacketConn) readPayload(raw []byte) ([]byte, error) {
	for {
		n, err := p.read(raw)
		if err != nil {
			if isMessageTooLong(err) {
				continue
			}
			return nil, err
		}
		if n > protocol.RelayMaxFrameLen {
			continue
		}
		if id, ok := protocol.DecodeHintFrame(raw[:n]); ok {
			if id == p.sessionID {
				select {
				case p.rebindCh <- struct{}{}:
				default:
				}
			}
			continue
		}
		if id, _, ok := protocol.DecodeAckFrame(raw[:n]); ok {
			if id == p.sessionID {
				p.noteRead()
			}
			continue
		}
		id, payload, ok := protocol.DecodeDataFrame(raw[:n])
		if !ok || id != p.sessionID {
			continue
		}
		p.noteRead()
		return payload, nil
	}
}

func (p *relayPacketConn) noteRead() {
	p.unackedWriteSinceNs.Store(0)
	p.lastReadNs.Store(relayNowNs())
}

func (p *relayPacketConn) WriteTo(payload []byte, destination net.Addr) (int, error) {
	if destination != p.remote && (destination == nil || destination.String() != p.remote.String()) {
		return 0, errors.New("destination is outside this relay session")
	}
	if len(payload) == 0 || len(payload) > protocol.RelayMaxPayloadLen {
		return 0, errors.New("relay packet exceeds maximum unified payload size")
	}
	frame := relayBuffers.Get().(*[protocol.RelayMaxFrameLen + 1]byte)
	defer relayBuffers.Put(frame)
	protocol.WriteDataHeader(frame[:protocol.RelayDataHeaderLen], p.sessionID)
	copy(frame[protocol.RelayDataHeaderLen:], payload)
	p.unackedWriteSinceNs.CompareAndSwap(0, relayNowNs())
	if _, err := p.write(frame[:protocol.RelayDataHeaderLen+len(payload)]); err != nil {
		return 0, err
	}
	return len(payload), nil
}

func (p *relayPacketConn) Close() error                       { return p.conn.Close() }
func (p *relayPacketConn) LocalAddr() net.Addr                { return p.local }
func (p *relayPacketConn) SetDeadline(t time.Time) error      { return p.conn.SetDeadline(t) }
func (p *relayPacketConn) SetReadDeadline(t time.Time) error  { return p.conn.SetReadDeadline(t) }
func (p *relayPacketConn) SetWriteDeadline(t time.Time) error { return p.conn.SetWriteDeadline(t) }
func (p *relayPacketConn) SetReadBuffer(bytes int) error      { return p.conn.SetReadBuffer(bytes) }
func (p *relayPacketConn) SetWriteBuffer(bytes int) error     { return p.conn.SetWriteBuffer(bytes) }
