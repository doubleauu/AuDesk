package transport

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"math/big"
	"net"
	"net/netip"
	"slices"
	"time"

	"audesk/protocol"
	"github.com/pion/ice/v4"
	"golang.org/x/time/rate"
)

const (
	punchMagic      = "ADP1"
	punchFrameSize  = 48
	punchPoolSize   = 128
	punchProbeLimit = 1024
	punchPromotions = 4
	punchRoundTime  = 10 * time.Second
	punchICETime    = 3 * time.Second
	punchProbe      = 1
	punchAck        = 2
)

var (
	punchRounds = make(chan struct{}, 2)
	punchRate   = rate.NewLimiter(200, 8)
)

type punchPlan struct {
	base      netip.AddrPort
	anchor    netip.AddrPort
	dependent netip.Addr
	known     []netip.AddrPort
	stable    bool
}

func selectPunchPlan(local, remote protocol.ICEDescription, offerer bool) (punchPlan, bool) {
	first, second := local, remote
	if !offerer {
		first, second = remote, local
	}
	for _, x := range first.Mappings {
		for _, y := range second.Mappings {
			if !consistentMapping(x, first) || !consistentMapping(y, second) {
				continue
			}
			a, b := x, y
			if !offerer {
				a, b = y, x
			}
			localStable := a.Samples[0] == a.Samples[1]
			remoteStable := b.Samples[0] == b.Samples[1]
			if localStable == remoteStable {
				continue
			}
			plan := punchPlan{base: a.Base, stable: localStable}
			if localStable {
				plan.anchor, plan.dependent, plan.known = a.Samples[0], b.Samples[0].Addr(), b.Samples
			} else {
				plan.anchor, plan.dependent, plan.known = b.Samples[0], a.Samples[0].Addr(), a.Samples
			}
			return plan, true
		}
	}
	return punchPlan{}, false
}

var nonPublicPunch = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
}

func publicPunchIP(ip netip.Addr) bool {
	if !ip.Is4() || !candidateIP(ip, false) || ip.IsPrivate() {
		return false
	}
	for _, prefix := range nonPublicPunch {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

func consistentMapping(mapping protocol.ICEMapping, description protocol.ICEDescription) bool {
	if len(mapping.Samples) != 2 || mapping.Samples[0].Addr() != mapping.Samples[1].Addr() ||
		!publicPunchIP(mapping.Samples[0].Addr()) {
		return false
	}
	for _, sample := range mapping.Samples {
		found := false
		for _, value := range description.Candidates {
			candidate, err := ice.UnmarshalCandidate(value)
			if err != nil || candidate.Address() != sample.Addr().String() || candidate.Port() != int(sample.Port()) {
				continue
			}
			related := candidate.RelatedAddress()
			if (candidate.Type() == ice.CandidateTypeHost && sample == mapping.Base) ||
				(candidate.Type() == ice.CandidateTypeServerReflexive && related != nil &&
					related.Address == mapping.Base.Addr().String() && related.Port == int(mapping.Base.Port())) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func remoteCandidates(remote protocol.ICEDescription, loopback bool) ([]ice.Candidate, error) {
	const maxPredictions = 32
	candidates := make([]ice.Candidate, 0, len(remote.Candidates)+maxPredictions)
	seen := make(map[netip.AddrPort]bool)
	for _, value := range remote.Candidates {
		candidate, err := ice.UnmarshalCandidate(value)
		if err != nil {
			return nil, errors.New("invalid ICE candidate")
		}
		addr, err := netip.ParseAddr(candidate.Address())
		if err != nil || !candidateIP(addr.Unmap(), loopback) || addr.Zone() != "" ||
			!candidate.NetworkType().IsUDP() || candidate.Component() != 1 || candidate.Port() < 1 ||
			candidate.Port() > 65535 || (candidate.Type() != ice.CandidateTypeHost &&
			candidate.Type() != ice.CandidateTypeServerReflexive) {
			return nil, errors.New("invalid direct UDP candidate")
		}
		seen[netip.AddrPortFrom(addr.Unmap(), uint16(candidate.Port()))] = true
		candidates = append(candidates, candidate)
	}
	for _, mapping := range remote.Mappings {
		if len(candidates) >= len(remote.Candidates)+maxPredictions || !consistentMapping(mapping, remote) {
			continue
		}
		first, last := mapping.Samples[0], mapping.Samples[1]
		if first == last {
			continue
		}
		normal, err := reflexiveCandidate(mapping.Base, last, 0)
		if err != nil {
			continue
		}
		for _, offset := range [...]int{1, -1, 2, -2, 3, -3, 4, -4} {
			if len(candidates) >= len(remote.Candidates)+maxPredictions {
				break
			}
			port := int(last.Port()) + offset
			if port < 1024 || port > 65535 {
				continue
			}
			destination := netip.AddrPortFrom(last.Addr(), uint16(port))
			if seen[destination] {
				continue
			}
			if candidate, err := reflexiveCandidate(mapping.Base, destination, normal.Priority()-256); err == nil {
				candidates = append(candidates, candidate)
				seen[destination] = true
			}
		}
	}
	return candidates, nil
}

type punchPacket struct {
	frame  [punchFrameSize]byte
	source netip.AddrPort
	socket *p2pSocket
}

func punchKey(local, remote protocol.ICEDescription, offerer bool) [32]byte {
	if !offerer {
		local, remote = remote, local
	}
	return sha256.Sum256([]byte("audesk-punch-v1\x00" + local.Password + "\x00" + remote.Password +
		"\x00" + local.Fingerprint + "\x00" + remote.Fingerprint))
}

func punchFrame(key [32]byte, round byte, sender, kind byte, nonce [16]byte) [punchFrameSize]byte {
	var frame [punchFrameSize]byte
	copy(frame[:4], punchMagic)
	frame[4], frame[5], frame[6] = round, sender, kind
	copy(frame[8:24], nonce[:])
	mac := hmac.New(sha256.New, key[:])
	_, _ = mac.Write(frame[:32])
	copy(frame[32:], mac.Sum(nil)[:16])
	return frame
}

func sampledPorts(excluded map[uint16]bool) ([]uint16, error) {
	ports := make([]uint16, 0, punchProbeLimit)
	for len(ports) < punchProbeLimit {
		number, err := rand.Int(rand.Reader, big.NewInt(65535-1024+1))
		if err != nil {
			return nil, err
		}
		port := 1024 + uint16(number.Int64())
		if !excluded[port] {
			excluded[port] = true
			ports = append(ports, port)
		}
	}
	slices.Sort(ports)
	return ports, nil
}

func (p *P2PPeer) openPunchPool(plan punchPlan) []*p2pSocket {
	if plan.stable {
		for _, socket := range p.ports {
			if socket.LocalAddr().(*net.UDPAddr).AddrPort() == plan.base {
				return []*p2pSocket{socket}
			}
		}
		return nil
	}
	pool := make([]*p2pSocket, 0, punchPoolSize)
	for range punchPoolSize {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IP(plan.base.Addr().AsSlice())})
		if err != nil {
			break
		}
		pool = append(pool, newP2PSocket(conn))
	}
	return pool
}

type punchHit struct {
	socket *p2pSocket
	peer   netip.AddrPort
}

func runPunchRound(ctx context.Context, plan punchPlan, pool []*p2pSocket,
	key [32]byte, round, sender byte, ports []uint16) ([]punchHit, error) {
	if len(pool) == 0 {
		return nil, errors.New("punch socket allocation failed")
	}
	ctx, cancel := context.WithTimeout(ctx, punchRoundTime)
	defer cancel()
	incoming := make(chan punchPacket, 128)
	for _, socket := range pool {
		go func() {
			for {
				select {
				case packet := <-socket.packets:
					packet.socket = socket
					select {
					case incoming <- packet:
					case <-ctx.Done():
						return
					}
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	expectedIP, probeCount := plan.anchor.Addr(), len(pool)*3
	if plan.stable {
		expectedIP, probeCount = plan.dependent, len(ports)
	}
	limiter := rate.NewLimiter(128, 8)
	ticker := time.NewTicker(8 * time.Millisecond)
	defer ticker.Stop()
	var hits []punchHit
	var settle <-chan time.Time
	attempts, next := 0, 0
	sent := make(map[[16]byte]punchHit)
	seen := make(map[[16]byte]bool)
	emit := func(socket *p2pSocket, dest netip.AddrPort, kind byte, nonce [16]byte) bool {
		if attempts >= punchProbeLimit || !limiter.Allow() || !punchRate.Allow() {
			return false
		}
		attempts++
		frame := punchFrame(key, round, sender, kind, nonce)
		_, err := socket.WriteToUDPAddrPort(frame[:], dest)
		return err == nil
	}
	for {
		select {
		case <-ctx.Done():
			return hits, nil
		case <-settle:
			return hits, nil
		case <-ticker.C:
			// Save part of the packet budget for authenticated responses.
			if next >= probeCount || attempts >= punchProbeLimit-punchPoolSize {
				continue
			}
			socket, destination := pool[next%len(pool)], plan.anchor
			if plan.stable {
				destination = netip.AddrPortFrom(plan.dependent, ports[next])
			}
			var nonce [16]byte
			if _, err := rand.Read(nonce[:]); err != nil {
				return nil, err
			}
			if emit(socket, destination, punchProbe, nonce) {
				sent[nonce] = punchHit{socket, destination}
				next++
			}
		case packet := <-incoming:
			if packet.source.Addr() != expectedIP {
				continue
			}
			kind := packet.frame[6]
			if kind != punchAck && kind != punchProbe {
				continue
			}
			var nonce [16]byte
			copy(nonce[:], packet.frame[8:24])
			expected := punchFrame(key, round, sender^1, kind, nonce)
			if !hmac.Equal(packet.frame[:], expected[:]) {
				continue
			}
			if kind == punchAck {
				probe, ok := sent[nonce]
				if !ok || probe.socket != packet.socket || probe.peer != packet.source {
					continue
				}
				delete(sent, nonce)
			} else {
				if seen[nonce] || len(seen) >= punchProbeLimit ||
					!emit(packet.socket, packet.source, punchAck, nonce) {
					continue
				}
				seen[nonce] = true
			}
			hit := punchHit{packet.socket, packet.source}
			duplicate := false
			for _, previous := range hits {
				duplicate = duplicate || previous == hit
			}
			if !duplicate && len(hits) < punchPromotions {
				hits = append(hits, hit)
				if settle == nil {
					timer := time.NewTimer(500 * time.Millisecond)
					defer timer.Stop()
					settle = timer.C
				}
			}
		}
	}
}

func promotedCredentials(description protocol.ICEDescription, round byte) (string, string) {
	// Distinguish nomination of a promoted pair from checks still in flight.
	digest := sha256.Sum256([]byte("audesk-punch-ice-v1\x00" + description.Password))
	return "p" + string('0'+round) + description.Username, base64.RawURLEncoding.EncodeToString(digest[:])
}

func (p *P2PPeer) promotePunch(ctx context.Context, plan punchPlan, local, remote protocol.ICEDescription,
	offerer bool, sampledAt time.Time) (*ice.Agent, *ice.Conn, error) {
	select {
	case punchRounds <- struct{}{}:
		defer func() { <-punchRounds }()
	default:
		return nil, nil, errors.New("punch capacity reached")
	}
	key := punchKey(local, remote, offerer)
	sender := byte(0)
	if !offerer {
		sender = 1
	}
	excluded := make(map[uint16]bool)
	for _, address := range plan.known {
		excluded[address.Port()] = true
	}
	for round := byte(1); round <= 2; round++ {
		deadline, _ := ctx.Deadline()
		if time.Until(deadline) <= punchICETime || time.Since(sampledAt) >= 15*time.Second {
			break
		}
		var targets []uint16
		if plan.stable {
			var err error
			targets, err = sampledPorts(excluded)
			if err != nil {
				return nil, nil, err
			}
		}
		pool := p.openPunchPool(plan)
		probeCtx, stop := context.WithDeadline(ctx, deadline.Add(-punchICETime))
		hits, err := runPunchRound(probeCtx, plan, pool, key, round, sender, targets)
		stop()
		var agent *ice.Agent
		var conn *ice.Conn
		keep := make(map[*p2pSocket]bool)
		if len(hits) > 0 {
			agent, conn, err = nominatePromotion(ctx, hits, local, remote, offerer, round, keep)
		}
		if !plan.stable {
			for _, socket := range pool {
				if err == nil && conn != nil && keep[socket] {
					_ = socket.SetReadBuffer(videoSocketBuffer)
					context.AfterFunc(p.ctx, func() { _ = socket.mux.Close() })
				} else {
					_ = socket.mux.Close()
				}
			}
		}
		if conn != nil && err == nil {
			return agent, conn, nil
		}
	}
	return nil, nil, errors.New("no nominated punch path")
}

func nominatePromotion(ctx context.Context, hits []punchHit, local, remote protocol.ICEDescription,
	offerer bool, round byte, keep map[*p2pSocket]bool) (*ice.Agent, *ice.Conn, error) {
	nominationCtx, cancel := context.WithTimeout(ctx, punchICETime)
	defer cancel()
	var sockets []*p2pSocket
	var candidates []ice.Candidate
	seen := make(map[netip.AddrPort]bool)
	for _, hit := range hits {
		if !keep[hit.socket] {
			sockets = append(sockets, hit.socket)
			keep[hit.socket] = true
		}
		if !seen[hit.peer] {
			candidate, err := ice.NewCandidateHost(&ice.CandidateHostConfig{
				Network: "udp", Address: hit.peer.Addr().String(), Port: int(hit.peer.Port()), Component: 1,
			})
			if err != nil {
				return nil, nil, err
			}
			candidates = append(candidates, candidate)
			seen[hit.peer] = true
		}
	}
	username, password := promotedCredentials(local, round)
	agent, err := newP2PAgent(sockets, username, password)
	if err != nil {
		return nil, nil, err
	}
	if _, err := gatherHosts(nominationCtx, agent); err != nil {
		agent.Close()
		return nil, nil, err
	}
	remote.Username, remote.Password = promotedCredentials(remote, round)
	conn, err := startChecks(nominationCtx, agent, remote, offerer, candidates)
	if err != nil {
		agent.Close()
		return nil, nil, err
	}
	return agent, conn, nil
}
