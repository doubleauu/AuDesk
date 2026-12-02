package transport

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"audesk/protocol"

	"github.com/quic-go/quic-go"
)

const relayKeepAliveInterval = 15 * time.Second

// RelaySession establishes an end-to-end authenticated QUIC tunnel over an
// Audesk single-port UDP relay (IPv4 or IPv6), replacing WireGuard fallback.
type RelaySession struct {
	cert        tls.Certificate
	fingerprint string
	ctx         context.Context
	cancel      context.CancelFunc

	mu           sync.Mutex
	run          bool
	quic         *quic.Conn
	selectedPath string
}

func NewRelaySession() (*RelaySession, error) {
	cert, fp, err := MakeEphemeralCert()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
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

// Connect binds to the VPS UDP relay, waits for relay ACK, and runs the
// mutually pinned QUIC handshake over the relay socket.
// role must be protocol.RelayRoleClient (initiator=true) or protocol.RelayRoleHost (initiator=false).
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
	if r.run {
		r.mu.Unlock()
		return nil, errors.New("relay session already used")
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

	udpAddr, err := net.ResolveUDPAddr("udp", relayAddr)
	if err != nil {
		resetOnErr()
		return nil, fmt.Errorf("resolve relay address: %w", err)
	}
	network := "udp4"
	if udpAddr.IP != nil && udpAddr.IP.To4() == nil {
		network = "udp6"
	}
	udpConn, err := net.DialUDP(network, nil, udpAddr)
	if err != nil {
		resetOnErr()
		return nil, fmt.Errorf("dial relay UDP: %w", err)
	}
	// Best-effort larger socket buffers for bursty high-bitrate video streams.
	_ = udpConn.SetReadBuffer(2 * 1024 * 1024)
	_ = udpConn.SetWriteBuffer(2 * 1024 * 1024)

	initiator := role == protocol.RelayRoleClient
	clientSynth := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1}
	hostSynth := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 2), Port: 1}
	packet := &relayPacketConn{
		conn:      udpConn,
		sessionID: sessionID,
		role:      role,
		roleToken: roleToken,
		local:     hostSynth,
		remote:    clientSynth,
	}
	if initiator {
		packet.local, packet.remote = clientSynth, hostSynth
	}

	if err := packet.bind(ctx); err != nil {
		udpConn.Close()
		resetOnErr()
		return nil, fmt.Errorf("relay bind handshake: %w", err)
	}
	_ = udpConn.SetReadDeadline(time.Time{})

	keepaliveDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(relayKeepAliveInterval)
		defer ticker.Stop()
		bindFrame := protocol.EncodeBindFrame(role, sessionID, roleToken)
		for {
			select {
			case <-keepaliveDone:
				return
			case <-r.ctx.Done():
				return
			case <-ticker.C:
				_, _ = udpConn.Write(bindFrame[:])
			}
		}
	}()

	connection, qTransport, err := connectPinnedQUIC(ctx, packet, packet.remote, r.cert, remoteFingerprint, initiator)
	if err != nil {
		close(keepaliveDone)
		udpConn.Close()
		return nil, err
	}

	pathLabel := fmt.Sprintf("relay %s %s", network, udpAddr.String())
	r.mu.Lock()
	r.quic = connection
	r.selectedPath = pathLabel
	r.mu.Unlock()

	go func() {
		select {
		case <-r.ctx.Done():
			connection.CloseWithError(0, "ending relay session")
		case <-connection.Context().Done():
		}
		close(keepaliveDone)
		qTransport.Close()
		udpConn.Close()
	}()
	return connection, nil
}

func (r *RelaySession) SelectedPath() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.selectedPath
}

func (r *RelaySession) Close() {
	r.cancel()
}

type relayPacketConn struct {
	conn          *net.UDPConn
	sessionID     protocol.RelaySessionID
	role          byte
	roleToken     protocol.RelayToken
	local, remote *net.UDPAddr
}

func (p *relayPacketConn) bind(ctx context.Context) error {
	bindFrame := protocol.EncodeBindFrame(p.role, p.sessionID, p.roleToken)
	var buf [64]byte
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := p.conn.Write(bindFrame[:]); err != nil {
			return err
		}
		deadline := time.Now().Add(250 * time.Millisecond)
		if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
			deadline = ctxDeadline
		}
		_ = p.conn.SetReadDeadline(deadline)
		n, err := p.conn.Read(buf[:])
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				continue
			}
			return err
		}
		if id, ok := protocol.DecodeAckFrame(buf[:n]); ok && id == p.sessionID {
			return nil
		}
	}
}

func (p *relayPacketConn) ReadFrom(dst []byte) (int, net.Addr, error) {
	var raw [2048]byte
	for {
		n, err := p.conn.Read(raw[:])
		if err != nil {
			return 0, nil, err
		}
		// Ignore periodic bind ACKs during normal QUIC streaming.
		if _, isAck := protocol.DecodeAckFrame(raw[:n]); isAck {
			continue
		}
		id, payload, ok := protocol.DecodeDataFrame(raw[:n])
		if !ok || id != p.sessionID {
			continue
		}
		copied := copy(dst, payload)
		return copied, p.remote, nil
	}
}

func (p *relayPacketConn) WriteTo(payload []byte, destination net.Addr) (int, error) {
	if destination == nil || destination.String() != p.remote.String() {
		return 0, errors.New("destination is outside this relay session")
	}
	if len(payload)+protocol.RelayDataHeaderLen > 1600 {
		return 0, errors.New("relay packet exceeds maximum frame size")
	}
	var frame [1600]byte
	protocol.WriteDataHeader(frame[:protocol.RelayDataHeaderLen], p.sessionID)
	copy(frame[protocol.RelayDataHeaderLen:], payload)
	if _, err := p.conn.Write(frame[:protocol.RelayDataHeaderLen+len(payload)]); err != nil {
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
