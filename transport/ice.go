// Package transport establishes mutually authenticated QUIC tunnels over direct
// ICE UDP pairs or single-port Audesk UDP relays, forwarding only Apollo's six
// local streaming ports.
package transport

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"time"

	"audesk/protocol"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	pion "github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"
	"github.com/quic-go/quic-go"
)

type Description = protocol.ICEDescription

type ICESession struct {
	agent       *ice.Agent
	cert        tls.Certificate
	fingerprint string
	ctx         context.Context
	cancel      context.CancelFunc
	done        chan struct{}
	mu          sync.Mutex
	quic        *quic.Conn
	run         bool
	closeDone   chan struct{}
	traffic     *outerTrafficCounters
}

func NewICESession(stunURL string, allowLoopback bool) (*ICESession, error) {
	return NewICESessionContext(context.Background(), stunURL, allowLoopback)
}

func NewICESessionContext(parent context.Context, stunURL string, allowLoopback bool) (*ICESession, error) {
	return newICESession(parent, stunURL, allowLoopback)
}

func newICESession(parent context.Context, stunURL string, allowLoopback bool, extra ...ice.AgentOption) (*ICESession, error) {
	if parent == nil {
		parent = context.Background()
	}
	network, err := stdnet.NewNet()
	if err != nil {
		return nil, err
	}
	traffic := &outerTrafficCounters{}
	options := []ice.AgentOption{
		ice.WithNet(&iceNetwork{Net: network, traffic: traffic}),
		ice.WithNetworkTypes([]ice.NetworkType{ice.NetworkTypeUDP4, ice.NetworkTypeUDP6}),
		ice.WithCandidateTypes([]ice.CandidateType{ice.CandidateTypeHost, ice.CandidateTypeServerReflexive}),
		ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled),
	}
	if allowLoopback {
		options = append(options, ice.WithIncludeLoopback())
	} else {
		options = append(options,
			ice.WithInterfaceFilter(func(name string) bool {
				name = strings.ToLower(name)
				for _, excluded := range []string{"wireguard", "apollo-", "tailscale", "vethernet", "virtualbox", "tun", "tap", "wintun", "clash", "docker"} {
					if strings.Contains(name, excluded) {
						return false
					}
				}
				return true
			}),
			ice.WithIPFilter(func(ip net.IP) bool {
				addr, ok := netip.AddrFromSlice(ip)
				return ok && addr.Unmap().IsGlobalUnicast() &&
					!netip.MustParsePrefix("198.18.0.0/15").Contains(addr.Unmap())
			}),
		)
		if runtime.GOOS == "windows" {
			options = append(options, ice.WithPortRange(47320, 47399))
		}
	}
	if stunURL != "" {
		uri, err := stun.ParseURI(stunURL)
		if err != nil || uri.Scheme != stun.SchemeTypeSTUN {
			return nil, errors.New("expected a UDP STUN URL")
		}
		options = append(options, ice.WithUrls([]*stun.URI{uri}))
	}
	agent, err := ice.NewAgentWithOptions(append(options, extra...)...)
	if err != nil {
		return nil, err
	}
	cert, fp, err := MakeEphemeralCert()
	if err != nil {
		agent.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	s := &ICESession{agent: agent, cert: cert, fingerprint: fp, ctx: ctx, cancel: cancel,
		done: make(chan struct{}), traffic: traffic}
	if err = agent.OnCandidate(func(candidate ice.Candidate) {
		if candidate == nil {
			close(s.done)
		}
	}); err == nil {
		err = agent.GatherCandidates()
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *ICESession) Gather(timeout time.Duration) (Description, error) {
	ctx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()
	select {
	case <-s.done:
	case <-ctx.Done():
		return Description{}, ctx.Err()
	}
	username, password, err := s.agent.GetLocalUserCredentials()
	if err != nil {
		return Description{}, err
	}
	candidates, err := s.agent.GetLocalCandidates()
	if err != nil {
		return Description{}, err
	}
	if len(candidates) == 0 {
		return Description{}, errors.New("no local UDP candidates")
	}
	if len(candidates) > 64 {
		return Description{}, errors.New("too many local UDP candidates")
	}
	description := Description{Username: username, Password: password, Fingerprint: s.fingerprint}
	for _, candidate := range candidates {
		description.Candidates = append(description.Candidates, candidate.Marshal())
	}
	return description, nil
}

func ParseDescription(data []byte) (Description, error) {
	var remote Description
	if len(data) > 32768 {
		return remote, errors.New("ICE description too large")
	}
	if err := json.Unmarshal(data, &remote); err != nil {
		return remote, err
	}
	return remote, nil
}

func (s *ICESession) Connect(remote Description, offerer bool, timeout time.Duration) (*quic.Conn, error) {
	s.mu.Lock()
	if s.run {
		s.mu.Unlock()
		return nil, errors.New("ICE session already used")
	}
	s.run = true
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()
	if len(remote.Candidates) == 0 || len(remote.Candidates) > 64 ||
		len(remote.Username) < 4 || len(remote.Username) > 256 ||
		len(remote.Password) < 22 || len(remote.Password) > 256 {
		return nil, errors.New("invalid remote ICE credentials")
	}
	for _, description := range remote.Candidates {
		candidate, err := ice.UnmarshalCandidate(description)
		if err != nil {
			return nil, fmt.Errorf("invalid ICE candidate: %w", err)
		}
		if ip := net.ParseIP(candidate.Address()); ip == nil || ip.IsUnspecified() || ip.IsMulticast() ||
			!candidate.NetworkType().IsUDP() || (candidate.Type() != ice.CandidateTypeHost &&
			candidate.Type() != ice.CandidateTypeServerReflexive) {
			return nil, errors.New("candidate is not a direct UDP address")
		}
		if err = s.agent.AddRemoteCandidate(candidate); err != nil {
			return nil, err
		}
	}

	var direct *ice.Conn
	var err error
	if offerer {
		direct, err = s.agent.Dial(ctx, remote.Username, remote.Password)
	} else {
		direct, err = s.agent.Accept(ctx, remote.Username, remote.Password)
	}
	if err != nil {
		return nil, fmt.Errorf("ICE connectivity: %w", err)
	}
	pair, err := s.agent.GetSelectedCandidatePair()
	if err != nil || pair == nil || pair.Local.Type() == ice.CandidateTypeRelay || pair.Remote.Type() == ice.CandidateTypeRelay {
		return nil, errors.New("ICE did not nominate a direct UDP path")
	}

	client := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1}
	host := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 2), Port: 1}
	packet := &icePacketConn{Conn: direct, local: host, remote: client}
	if offerer {
		packet.local, packet.remote = client, host
	}
	connection, qTransport, err := connectPinnedQUIC(ctx, packet, packet.remote, s.cert, remote.Fingerprint, offerer)
	if err != nil {
		return nil, err
	}
	doneCh := make(chan struct{})
	s.mu.Lock()
	s.quic = connection
	s.closeDone = doneCh
	s.mu.Unlock()
	go func() {
		defer close(doneCh)
		select {
		case <-s.ctx.Done():
			connection.CloseWithError(0, "ending ICE session")
		case <-connection.Context().Done():
		}
		qTransport.Close()
		s.agent.Close()
	}()
	return connection, nil
}

func (s *ICESession) SelectedPath() string {
	pair, err := s.agent.GetSelectedCandidatePair()
	if err != nil || pair == nil {
		return ""
	}
	return fmt.Sprintf("%s %s:%d -> %s %s:%d", pair.Local.Type(),
		pair.Local.Address(), pair.Local.Port(), pair.Remote.Type(), pair.Remote.Address(), pair.Remote.Port())
}

func (s *ICESession) OuterTraffic() OuterTraffic { return s.traffic.snapshot() }

func (s *ICESession) Close() {
	s.cancel()
	s.mu.Lock()
	connection := s.quic
	done := s.closeDone
	s.mu.Unlock()
	if connection == nil {
		s.agent.Close()
		return
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(1500 * time.Millisecond):
		}
	}
}

type icePacketConn struct {
	*ice.Conn
	local, remote *net.UDPAddr
}

// Wrap the ICE agent's sockets before Pion demultiplexes STUN, QUIC and
// Direct AEAD, so each outer datagram is counted exactly once.
type iceNetwork struct {
	pion.Net
	traffic *outerTrafficCounters
}

func (n *iceNetwork) ListenUDP(network string, addr *net.UDPAddr) (pion.UDPConn, error) {
	conn, err := n.Net.ListenUDP(network, addr)
	if err != nil {
		return nil, err
	}
	return &iceUDPSocket{UDPConn: conn, traffic: n.traffic}, nil
}

func (n *iceNetwork) DialUDP(network string, local, remote *net.UDPAddr) (pion.UDPConn, error) {
	conn, err := n.Net.DialUDP(network, local, remote)
	if err != nil {
		return nil, err
	}
	return &iceUDPSocket{UDPConn: conn, traffic: n.traffic}, nil
}

func (n *iceNetwork) ListenPacket(network, addr string) (net.PacketConn, error) {
	conn, err := n.Net.ListenPacket(network, addr)
	if err != nil {
		return nil, err
	}
	return &iceUDPSocket{UDPConn: conn.(*net.UDPConn), traffic: n.traffic}, nil
}

type iceUDPSocket struct {
	pion.UDPConn
	traffic *outerTrafficCounters
}

func (s *iceUDPSocket) ReadFrom(buf []byte) (int, net.Addr, error) {
	n, addr, err := s.UDPConn.ReadFrom(buf)
	s.traffic.received(n)
	return n, addr, err
}

func (s *iceUDPSocket) WriteTo(buf []byte, addr net.Addr) (int, error) {
	n, err := s.UDPConn.WriteTo(buf, addr)
	s.traffic.sent(n)
	return n, err
}

func (s *iceUDPSocket) Read(buf []byte) (int, error) {
	n, err := s.UDPConn.Read(buf)
	s.traffic.received(n)
	return n, err
}

func (s *iceUDPSocket) Write(buf []byte) (int, error) {
	n, err := s.UDPConn.Write(buf)
	s.traffic.sent(n)
	return n, err
}

func (p *icePacketConn) LocalAddr() net.Addr { return p.local }

func (p *icePacketConn) ReadFrom(buffer []byte) (int, net.Addr, error) {
	n, err := p.Read(buffer)
	return n, p.remote, err
}

func (p *icePacketConn) WriteTo(buffer []byte, destination net.Addr) (int, error) {
	if destination != p.remote && (destination == nil || destination.String() != p.remote.String()) {
		return 0, errors.New("destination is outside this ICE connection")
	}
	return p.Write(buffer)
}
