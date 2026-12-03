package relay

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"audesk/protocol"
)

const (
	DefaultMaxSessions          = 256
	DefaultMaxSessionsPerHost   = 8
	DefaultMaxSessionsPerClient = 4
	DefaultUnclaimedTTL         = 35 * time.Second
	DefaultIdleTimeout          = 60 * time.Second
	gcInterval                  = 15 * time.Second
	relayHintInterval           = 100 * time.Millisecond
	relayHintMinDataLen         = 2 * protocol.RelayHintFrameLen
)

type peerEndpoint struct {
	conn *net.UDPConn
	addr *net.UDPAddr
}

func (p *peerEndpoint) matches(conn *net.UDPConn, addr *net.UDPAddr) bool {
	return p != nil && p.conn == conn && p.addr.Port == addr.Port && p.addr.IP.Equal(addr.IP)
}

type session struct {
	id           protocol.RelaySessionID
	hostID       string
	clientFP     string
	hostToken    protocol.RelayToken
	clientToken  protocol.RelayToken
	createdAt    time.Time
	idleTimeout  time.Duration
	lastActive   atomic.Int64 // unix nanos
	lastHintNs   atomic.Int64
	bytesRelayed atomic.Uint64

	mu            sync.RWMutex
	hostPeer      *peerEndpoint
	clientPeer    *peerEndpoint
	hostLastSeq   uint64
	clientLastSeq uint64
}

type Stats struct {
	ActiveSessions int    `json:"active_sessions"`
	TotalRelayed   uint64 `json:"total_bytes_relayed"`
}

// Server is a single-port dual-stack (IPv4+IPv6) authenticated UDP packet relay.
// It enforces per-host/per-client quotas, replay-resistant HMAC bind sequences,
// unified frame size limits, and instant revocation teardown.
type Server struct {
	conn4       *net.UDPConn
	conn6       *net.UDPConn
	maxSessions int
	maxPerHost  int
	maxPerCli   int

	mu           sync.RWMutex
	sessions     map[protocol.RelaySessionID]*session
	totalRelayed atomic.Uint64

	closed chan struct{}
	once   sync.Once
	wg     sync.WaitGroup
}

func Start(port int, maxSessions int) (*Server, error) {
	if maxSessions <= 0 {
		maxSessions = DefaultMaxSessions
	}
	conn4, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: port})
	if err != nil {
		return nil, fmt.Errorf("listen relay udp4 :%d: %w", port, err)
	}
	_ = conn4.SetReadBuffer(4 * 1024 * 1024)
	_ = conn4.SetWriteBuffer(4 * 1024 * 1024)

	actualPort := conn4.LocalAddr().(*net.UDPAddr).Port
	var conn6 *net.UDPConn
	if c6, err6 := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6unspecified, Port: actualPort}); err6 == nil {
		_ = c6.SetReadBuffer(4 * 1024 * 1024)
		_ = c6.SetWriteBuffer(4 * 1024 * 1024)
		conn6 = c6
	} else {
		log.Printf("Relay udp6 :%d unavailable (continuing IPv4-only): %v", actualPort, err6)
	}

	s := &Server{
		conn4:       conn4,
		conn6:       conn6,
		maxSessions: maxSessions,
		maxPerHost:  DefaultMaxSessionsPerHost,
		maxPerCli:   DefaultMaxSessionsPerClient,
		sessions:    make(map[protocol.RelaySessionID]*session),
		closed:      make(chan struct{}),
	}
	s.wg.Add(2)
	go s.serve(conn4)
	go s.gcLoop()
	if conn6 != nil {
		s.wg.Add(1)
		go s.serve(conn6)
	}
	return s, nil
}

func (s *Server) Addr4() *net.UDPAddr {
	if s.conn4 == nil {
		return nil
	}
	return s.conn4.LocalAddr().(*net.UDPAddr)
}

func (s *Server) Addr6() *net.UDPAddr {
	if s.conn6 == nil {
		return nil
	}
	return s.conn6.LocalAddr().(*net.UDPAddr)
}

func (s *Server) Allocate(idleTimeout time.Duration) (sessionIDHex, hostTokenHex, clientTokenHex string, err error) {
	return s.AllocateFor("", "", idleTimeout)
}

func (s *Server) AllocateFor(hostID, clientFP string, idleTimeout time.Duration) (sessionIDHex, hostTokenHex, clientTokenHex string, err error) {
	if idleTimeout <= 0 {
		idleTimeout = DefaultIdleTimeout
	}
	var id protocol.RelaySessionID
	var hostTok, clientTok protocol.RelayToken
	if _, err = rand.Read(id[:]); err != nil {
		return "", "", "", err
	}
	if _, err = rand.Read(hostTok[:]); err != nil {
		return "", "", "", err
	}
	if _, err = rand.Read(clientTok[:]); err != nil {
		return "", "", "", err
	}

	now := time.Now()
	sess := &session{
		id:          id,
		hostID:      hostID,
		clientFP:    clientFP,
		hostToken:   hostTok,
		clientToken: clientTok,
		createdAt:   now,
		idleTimeout: idleTimeout,
	}
	sess.lastActive.Store(now.UnixNano())

	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sessions) >= s.maxSessions {
		return "", "", "", errors.New("relay session capacity reached")
	}
	if hostID != "" || clientFP != "" {
		hostCount, cliCount := 0, 0
		for _, existing := range s.sessions {
			if hostID != "" && existing.hostID == hostID {
				hostCount++
			}
			if clientFP != "" && existing.clientFP == clientFP {
				cliCount++
			}
		}
		if hostID != "" && hostCount >= s.maxPerHost {
			return "", "", "", errors.New("per-host relay session quota reached")
		}
		if clientFP != "" && cliCount >= s.maxPerCli {
			return "", "", "", errors.New("per-client relay session quota reached")
		}
	}
	s.sessions[id] = sess

	return hex.EncodeToString(id[:]), hex.EncodeToString(hostTok[:]), hex.EncodeToString(clientTok[:]), nil
}

// Release immediately frees a relay session (e.g., on signaling eviction, cancel, or expiry).
func (s *Server) Release(sessionIDHex string) {
	id, err := protocol.ParseRelaySessionID(sessionIDHex)
	if err != nil {
		return
	}
	s.mu.Lock()
	delete(s.sessions, id)
	s.mu.Unlock()
}

// RevokeClient immediately drops all active relay allocations belonging to (hostID, clientFP).
func (s *Server) RevokeClient(hostID, clientFP string) int {
	removed := 0
	s.mu.Lock()
	for id, sess := range s.sessions {
		if sess.hostID == hostID && sess.clientFP == clientFP {
			delete(s.sessions, id)
			removed++
		}
	}
	s.mu.Unlock()
	return removed
}

func (s *Server) Stats() Stats {
	s.mu.RLock()
	active := len(s.sessions)
	s.mu.RUnlock()
	return Stats{
		ActiveSessions: active,
		TotalRelayed:   s.totalRelayed.Load(),
	}
}

func (s *Server) Close() error {
	var err error
	s.once.Do(func() {
		close(s.closed)
		if s.conn4 != nil {
			err = s.conn4.Close()
		}
		if s.conn6 != nil {
			if e := s.conn6.Close(); e != nil && err == nil {
				err = e
			}
		}
		s.wg.Wait()
	})
	return err
}

func (s *Server) serve(conn *net.UDPConn) {
	defer s.wg.Done()
	// Allocate +2 bytes over unified max so oversized datagrams are detected and discarded whole.
	buf := make([]byte, protocol.RelayMaxFrameLen+2)
	for {
		n, peer, err := conn.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			select {
			case <-s.closed:
				return
			default:
				continue
			}
		}
		if n < protocol.RelayDataHeaderLen || n > protocol.RelayMaxFrameLen {
			continue
		}
		data := buf[:n]

		if id, _, ok := protocol.DecodeDataFrame(data); ok {
			s.handleData(conn, peer, id, data)
			continue
		}
		if role, id, seq, ok := protocol.DecodeBindHeader(data); ok {
			s.handleBind(conn, peer, role, id, seq, data)
			continue
		}
		if role, id, seq, ok := protocol.DecodeCloseHeader(data); ok {
			s.handleClose(role, id, seq, data)
		}
	}
}

func (s *Server) handleData(srcConn *net.UDPConn, srcAddr *net.UDPAddr, id protocol.RelaySessionID, frame []byte) {
	s.mu.RLock()
	sess := s.sessions[id]
	s.mu.RUnlock()
	if sess == nil {
		return
	}
	var dst *peerEndpoint
	var hint bool
	sess.mu.RLock()
	if sess.hostPeer.matches(srcConn, srcAddr) {
		dst = sess.clientPeer
	} else if sess.clientPeer.matches(srcConn, srcAddr) {
		dst = sess.hostPeer
	} else {
		hint = len(frame) >= relayHintMinDataLen && (sess.hostPeer != nil || sess.clientPeer != nil)
	}
	sess.mu.RUnlock()

	if dst == nil {
		if hint {
			now := time.Now().UnixNano()
			last := sess.lastHintNs.Load()
			if now-last >= relayHintInterval.Nanoseconds() && sess.lastHintNs.CompareAndSwap(last, now) {
				response := protocol.EncodeHintFrame(id)
				_, _ = srcConn.WriteToUDP(response[:], srcAddr)
			}
		}
		return
	}
	sess.lastActive.Store(time.Now().UnixNano())
	if written, err := dst.conn.WriteToUDP(frame, dst.addr); err == nil && written > 0 {
		sess.bytesRelayed.Add(uint64(written))
		s.totalRelayed.Add(uint64(written))
	}
}

func (s *Server) handleBind(srcConn *net.UDPConn, srcAddr *net.UDPAddr, role byte, id protocol.RelaySessionID, seq uint64, frame []byte) {
	s.mu.RLock()
	sess := s.sessions[id]
	s.mu.RUnlock()
	if sess == nil {
		return
	}
	expected := sess.hostToken
	if role == protocol.RelayRoleClient {
		expected = sess.clientToken
	}
	if !protocol.VerifyBindMAC(frame, expected) {
		return
	}

	ep := &peerEndpoint{
		conn: srcConn,
		addr: &net.UDPAddr{
			IP:   append(net.IP(nil), srcAddr.IP...),
			Port: srcAddr.Port,
			Zone: srcAddr.Zone,
		},
	}

	sess.mu.Lock()
	if role == protocol.RelayRoleHost {
		if seq <= sess.hostLastSeq {
			sess.mu.Unlock()
			return // Reject replayed or stale bind sequence.
		}
		sess.hostLastSeq = seq
		sess.hostPeer = ep
	} else {
		if seq <= sess.clientLastSeq {
			sess.mu.Unlock()
			return // Reject replayed or stale bind sequence.
		}
		sess.clientLastSeq = seq
		sess.clientPeer = ep
	}
	sess.mu.Unlock()
	sess.lastActive.Store(time.Now().UnixNano())

	ack := protocol.EncodeAckFrame(id, seq)
	_, _ = srcConn.WriteToUDP(ack[:], srcAddr)
}

// handleClose processes an authenticated ADCL close frame so a peer tearing down
// a short-lived relay lease frees its per-client/per-host quota immediately (#22).
func (s *Server) handleClose(role byte, id protocol.RelaySessionID, seq uint64, frame []byte) {
	s.mu.RLock()
	sess := s.sessions[id]
	s.mu.RUnlock()
	if sess == nil {
		return
	}
	expected := sess.hostToken
	if role == protocol.RelayRoleClient {
		expected = sess.clientToken
	}
	if !protocol.VerifyBindMAC(frame, expected) {
		return
	}
	sess.mu.Lock()
	if role == protocol.RelayRoleHost {
		if seq <= sess.hostLastSeq {
			sess.mu.Unlock()
			return
		}
		sess.hostLastSeq = seq
	} else {
		if seq <= sess.clientLastSeq {
			sess.mu.Unlock()
			return
		}
		sess.clientLastSeq = seq
	}
	sess.mu.Unlock()

	s.mu.Lock()
	delete(s.sessions, id)
	s.mu.Unlock()
}

func (s *Server) gcLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(gcInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.closed:
			return
		case now := <-ticker.C:
			s.sweep(now)
		}
	}
}

func (s *Server) sweep(now time.Time) {
	nowUnix := now.UnixNano()
	s.mu.Lock()
	for id, sess := range s.sessions {
		sess.mu.RLock()
		bothBound := sess.hostPeer != nil && sess.clientPeer != nil
		sess.mu.RUnlock()
		last := time.Unix(0, sess.lastActive.Load())
		if !bothBound && now.Sub(sess.createdAt) > DefaultUnclaimedTTL {
			delete(s.sessions, id)
			continue
		}
		if nowUnix-sess.lastActive.Load() > sess.idleTimeout.Nanoseconds() && now.Sub(last) > sess.idleTimeout {
			delete(s.sessions, id)
		}
	}
	s.mu.Unlock()
}
