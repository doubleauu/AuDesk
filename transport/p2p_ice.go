package transport

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"audesk/protocol"
	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5/stdnet"
	"github.com/quic-go/quic-go"
)

type P2PPeer struct {
	ctx         context.Context
	cancel      context.CancelFunc
	certificate tls.Certificate
	fingerprint string
	ports       []*p2pSocket
	stun        []*stun.URI
	loopback    bool
	mu          sync.Mutex
	base        *ice.Agent
	sampledAt   time.Time
}

type p2pSocket struct {
	*net.UDPConn
	mux     *ice.UniversalUDPMuxDefault
	packets chan punchPacket
}

func (s *p2pSocket) ReadFrom(buffer []byte) (int, net.Addr, error) {
	n, addr, err := s.ReadFromUDPAddrPort(buffer)
	if err != nil {
		return n, nil, err
	}
	return n, net.UDPAddrFromAddrPort(addr), nil
}

func (s *p2pSocket) ReadFromUDPAddrPort(buffer []byte) (int, netip.AddrPort, error) {
	for {
		n, addr, err := s.UDPConn.ReadFromUDPAddrPort(buffer)
		if err != nil {
			return n, netip.AddrPort{}, err
		}
		if n == punchFrameSize && string(buffer[:4]) == punchMagic {
			var packet punchPacket
			copy(packet.frame[:], buffer[:n])
			packet.source = addr
			select {
			case s.packets <- packet:
			default:
			}
			continue
		}
		return n, addr, nil
	}
}

// Each mux owns one UDP base. Host checks, STUN sampling and the stable side
// of a punch round all use that same socket.
func NewP2PPeer(parent context.Context, stunURLs []string) (*P2PPeer, error) {
	return newP2PPeer(parent, stunURLs, false)
}

func newP2PPeer(parent context.Context, stunURLs []string, loopback bool) (*P2PPeer, error) {
	if len(stunURLs) > 2 {
		return nil, errors.New("too many STUN destinations")
	}
	cert, fingerprint, err := MakeEphemeralCert()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	peer := &P2PPeer{ctx: ctx, cancel: cancel, certificate: cert, fingerprint: fingerprint, loopback: loopback}
	for _, value := range stunURLs {
		server, err := stun.ParseURI(value)
		if err != nil || server.Scheme != stun.SchemeTypeSTUN || server.Proto != stun.ProtoTypeUDP {
			cancel()
			return nil, errors.New("invalid UDP STUN destination")
		}
		peer.stun = append(peer.stun, server)
	}
	network, err := stdnet.NewNet()
	if err != nil {
		cancel()
		return nil, err
	}
	interfaces, err := network.Interfaces()
	if err != nil {
		cancel()
		return nil, err
	}
	seen := make(map[netip.Addr]bool)
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || !p2pInterface(iface.Name) {
			continue
		}
		addresses, _ := iface.Addrs()
		for _, addr := range addresses {
			ip, _, err := net.ParseCIDR(addr.String())
			parsed, ok := netip.AddrFromSlice(ip)
			if err != nil || !ok {
				continue
			}
			parsed = parsed.Unmap()
			if seen[parsed] || !candidateIP(parsed, loopback) {
				continue
			}
			seen[parsed] = true
			family := "udp6"
			if parsed.Is4() {
				family = "udp4"
			}
			socket, err := net.ListenUDP(family, net.UDPAddrFromAddrPort(netip.AddrPortFrom(parsed, 0)))
			if err == nil {
				peer.ports = append(peer.ports, newP2PSocket(socket))
			}
			if len(peer.ports) == 8 {
				break
			}
		}
		if len(peer.ports) == 8 {
			break
		}
	}
	if len(peer.ports) == 0 {
		cancel()
		return nil, errors.New("no ICE UDP interfaces")
	}
	context.AfterFunc(ctx, peer.closeSockets)
	return peer, nil
}

func newP2PSocket(socket *net.UDPConn) *p2pSocket {
	s := &p2pSocket{UDPConn: socket, packets: make(chan punchPacket, 32)}
	s.mux = ice.NewUniversalUDPMuxDefault(ice.UniversalUDPMuxParams{
		UDPConn: s, XORMappedAddrCacheTTL: 15 * time.Second, Logger: p2pLogging.NewLogger("ice-mux"),
	})
	return s
}

func p2pInterface(name string) bool {
	name = strings.ToLower(name)
	for _, excluded := range []string{"wireguard", "wg-audesk", "apollo-", "tailscale", "vethernet", "virtualbox", "tun", "tap", "wintun", "clash", "docker"} {
		if strings.Contains(name, excluded) {
			return false
		}
	}
	return true
}

var benchmarkNet = netip.MustParsePrefix("198.18.0.0/15")
var p2pLogging = &logging.DefaultLoggerFactory{DefaultLogLevel: logging.LogLevelDisabled, Writer: io.Discard}

func candidateIP(ip netip.Addr, loopback bool) bool {
	return (ip.IsGlobalUnicast() && !benchmarkNet.Contains(ip)) || (loopback && ip.IsLoopback())
}

func newP2PAgent(ports []*p2pSocket, username, password string) (*ice.Agent, error) {
	muxes := make([]ice.UDPMux, 0, len(ports))
	for _, port := range ports {
		muxes = append(muxes, port.mux)
	}
	options := []ice.AgentOption{
		ice.WithUDPMux(ice.NewMultiUDPMuxDefault(muxes...)),
		ice.WithNetworkTypes([]ice.NetworkType{ice.NetworkTypeUDP4, ice.NetworkTypeUDP6}),
		ice.WithCandidateTypes([]ice.CandidateType{ice.CandidateTypeHost}),
		ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled),
		ice.WithCheckInterval(40 * time.Millisecond),
		ice.WithLoggerFactory(p2pLogging),
	}
	if username != "" {
		options = append(options, ice.WithLocalCredentials(username, password))
	}
	return ice.NewAgentWithOptions(options...)
}

func gatherHosts(ctx context.Context, agent *ice.Agent) ([]ice.Candidate, error) {
	done := make(chan struct{})
	if err := agent.OnCandidate(func(candidate ice.Candidate) {
		if candidate == nil {
			close(done)
		}
	}); err != nil {
		return nil, err
	}
	if err := agent.GatherCandidates(); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-done:
		return agent.GetLocalCandidates()
	}
}

func (p *P2PPeer) Gather(timeout time.Duration) (protocol.ICEDescription, error) {
	ctx, cancel := context.WithTimeout(p.ctx, timeout)
	defer cancel()
	agent, err := newP2PAgent(p.ports, "", "")
	if err != nil {
		return protocol.ICEDescription{}, err
	}
	keepAgent := false
	defer func() {
		if !keepAgent {
			_ = agent.Close()
		}
	}()
	hosts, err := gatherHosts(ctx, agent)
	if err != nil {
		return protocol.ICEDescription{}, err
	}
	username, password, err := agent.GetLocalUserCredentials()
	if err != nil {
		return protocol.ICEDescription{}, err
	}
	description := protocol.ICEDescription{Username: username, Password: password, Fingerprint: p.fingerprint}
	for _, host := range hosts {
		description.Candidates = append(description.Candidates, host.Marshal())
	}
	sampleCtx, stop := context.WithTimeout(ctx, 450*time.Millisecond)
	defer stop()
	type observation struct{ server, mapped netip.AddrPort }
	samples := make([][]observation, len(p.ports))
	var work sync.WaitGroup
	for portIndex, socket := range p.ports {
		samples[portIndex] = make([]observation, len(p.stun))
		base := socket.LocalAddr().(*net.UDPAddr).AddrPort()
		for serverIndex, server := range p.stun {
			work.Go(func() {
				family := "ip6"
				if base.Addr().Is4() {
					family = "ip4"
				}
				addresses, err := net.DefaultResolver.LookupNetIP(sampleCtx, family, server.Host)
				if err != nil || len(addresses) == 0 {
					return
				}
				destination := netip.AddrPortFrom(addresses[0].Unmap(), uint16(server.Port))
				address, err := socket.mux.GetXORMappedAddrContext(sampleCtx, net.UDPAddrFromAddrPort(destination), 450*time.Millisecond)
				if err != nil {
					return
				}
				ip, ok := netip.AddrFromSlice(address.IP)
				if ok && address.Port > 0 && address.Port <= 65535 {
					samples[portIndex][serverIndex] = observation{destination, netip.AddrPortFrom(ip.Unmap(), uint16(address.Port))}
				}
			})
		}
	}
	work.Wait()
	for index, observations := range samples {
		base := p.ports[index].LocalAddr().(*net.UDPAddr).AddrPort()
		seen := make(map[netip.AddrPort]bool)
		for _, sample := range observations {
			if mapped := sample.mapped; mapped.IsValid() && mapped != base && !seen[mapped] {
				seen[mapped] = true
				candidate, err := reflexiveCandidate(base, mapped, 0)
				if err == nil {
					description.Candidates = append(description.Candidates, candidate.Marshal())
				}
			}
		}
		if base.Addr().Is4() && len(observations) == 2 && observations[0].server != observations[1].server &&
			observations[0].mapped.IsValid() && observations[1].mapped.IsValid() {
			description.Mappings = append(description.Mappings, protocol.ICEMapping{
				Base: base, Samples: []netip.AddrPort{observations[0].mapped, observations[1].mapped},
			})
		}
	}
	if ctx.Err() != nil {
		return protocol.ICEDescription{}, ctx.Err()
	}
	if !description.Valid() {
		return protocol.ICEDescription{}, errors.New("invalid local ICE description")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil {
		return protocol.ICEDescription{}, p.ctx.Err()
	}
	if p.base != nil || !p.sampledAt.IsZero() {
		return protocol.ICEDescription{}, errors.New("P2P peer already prepared")
	}
	p.sampledAt, p.base = time.Now(), agent
	keepAgent = true
	return description, nil
}

func reflexiveCandidate(base, mapped netip.AddrPort, priority uint32) (ice.Candidate, error) {
	return ice.NewCandidateServerReflexive(&ice.CandidateServerReflexiveConfig{
		Network: "udp", Component: 1, Address: mapped.Addr().String(), Port: int(mapped.Port()),
		RelAddr: base.Addr().String(), RelPort: int(base.Port()), Priority: priority,
	})
}

func startChecks(ctx context.Context, agent *ice.Agent, remote protocol.ICEDescription, offerer bool, candidates []ice.Candidate) (*ice.Conn, error) {
	for _, candidate := range candidates {
		if err := agent.AddRemoteCandidate(candidate); err != nil {
			return nil, err
		}
	}
	if offerer {
		return agent.Dial(ctx, remote.Username, remote.Password)
	}
	return agent.Accept(ctx, remote.Username, remote.Password)
}

func (p *P2PPeer) Connect(local, remote protocol.ICEDescription, initiator, deep bool, timeout time.Duration) (*quic.Conn, error) {
	ctx, cancel := context.WithTimeout(p.ctx, timeout)
	defer cancel()
	if !local.Valid() || !remote.Valid() || local.Fingerprint != p.fingerprint {
		return nil, errors.New("invalid P2P descriptions")
	}
	candidates, err := remoteCandidates(remote, p.loopback)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	agent, sampledAt := p.base, p.sampledAt
	p.base = nil
	p.mu.Unlock()
	if agent == nil {
		return nil, errors.New("P2P peer has no prepared ICE agent")
	}
	username, password, err := agent.GetLocalUserCredentials()
	if err != nil || username != local.Username || password != local.Password {
		agent.Close()
		return nil, errors.New("P2P local description does not match its ICE agent")
	}
	basic := ctx
	stopBasic := func() {}
	plan, canPunch := selectPunchPlan(local, remote, initiator)
	if deep && canPunch && time.Since(sampledAt) < 15*time.Second {
		basic, stopBasic = context.WithTimeout(ctx, 4*time.Second)
	} else {
		canPunch = false
	}
	conn, err := startChecks(basic, agent, remote, initiator, candidates)
	stopBasic()
	if err != nil && deep && canPunch && ctx.Err() == nil {
		agent.Close()
		agent, conn, err = p.promotePunch(ctx, plan, local, remote, initiator, sampledAt)
	}
	if err != nil {
		if agent != nil {
			agent.Close()
		}
		return nil, fmt.Errorf("P2P connectivity: %w", err)
	}

	pair, err := agent.GetSelectedCandidatePair()
	if err != nil || pair == nil || pair.Local.Type() == ice.CandidateTypeRelay || pair.Remote.Type() == ice.CandidateTypeRelay {
		agent.Close()
		return nil, errors.New("ICE did not nominate a direct path")
	}
	if local, ok := netip.AddrFromSlice(net.ParseIP(pair.Local.Address())); ok {
		for _, port := range p.ports {
			address := port.LocalAddr().(*net.UDPAddr).AddrPort()
			if address.Addr() == local.Unmap() && int(address.Port()) == pair.Local.Port() {
				_ = port.SetReadBuffer(videoSocketBuffer)
				break
			}
		}
	}
	client := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1}
	host := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 2), Port: 1}
	packet := &icePacketConn{Conn: conn, local: host, remote: client}
	if initiator {
		packet.local, packet.remote = client, host
	}
	secure, qt, err := connectPinnedQUIC(ctx, packet, packet.remote, p.certificate, remote.Fingerprint, initiator)
	if err != nil {
		agent.Close()
		return nil, err
	}
	go func() {
		select {
		case <-p.ctx.Done():
			_ = secure.CloseWithError(0, "P2P closed")
		case <-secure.Context().Done():
		}
		_ = qt.Close()
		_ = agent.Close()
		p.Close()
	}()
	return secure, nil
}

func (p *P2PPeer) Close() { p.cancel() }

func (p *P2PPeer) closeSockets() {
	p.mu.Lock()
	agent := p.base
	p.base = nil
	p.mu.Unlock()
	if agent != nil {
		_ = agent.Close()
	}
	for _, socket := range p.ports {
		_ = socket.mux.Close()
	}
}

type icePacketConn struct {
	*ice.Conn
	local, remote *net.UDPAddr
}

func (p *icePacketConn) LocalAddr() net.Addr { return p.local }
func (p *icePacketConn) ReadFrom(buffer []byte) (int, net.Addr, error) {
	n, err := p.Read(buffer)
	return n, p.remote, err
}

func (p *icePacketConn) WriteTo(buffer []byte, destination net.Addr) (int, error) {
	if destination == nil || destination.String() != p.remote.String() {
		return 0, errors.New("destination is outside this ICE connection")
	}
	return p.Write(buffer)
}
