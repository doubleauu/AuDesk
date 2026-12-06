package store

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"

	"audesk/protocol"
)

const DefaultWGSubnet = "10.78.0.0/16"

var ErrUnauthorized = errors.New("unauthorized host")
var ErrApplyNetwork = errors.New("could not apply host network")

type ReservedPorts struct {
	TCP []int `json:"tcp"`
	UDP []int `json:"udp"`
}

// NetworkChange applies external state and returns compensation for a failed disk write.
// On error the change itself compensates for partial success.
type NetworkChange func(previous, next *HostRecord) (undo func() error, err error)

func (s *Store) NetworkHosts() []HostRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]HostRecord, 0, len(s.hosts))
	for _, host := range s.hosts {
		if host.WGPublicKey != "" {
			out = append(out, *cloneHost(host))
		}
	}
	return out
}

func (s *Store) DeleteHost(hostID string, token string, change NetworkChange) error {
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	host := s.hosts[hostID]
	if s.closed || host == nil || !protocol.ConstantTimeSecretMatch(token, host.TokenSHA256) {
		return ErrUnauthorized
	}
	candidate := maps.Clone(s.hosts)
	delete(candidate, hostID)
	if err := s.commitNetworkLocked(candidate, host, nil, change); err != nil {
		return err
	}
	for hash, ticket := range s.pairTickets {
		if ticket.HostID == hostID {
			delete(s.pairTickets, hash)
		}
	}
	for fp := range host.Clients {
		inUse := false
		for _, remaining := range s.hosts {
			if remaining.Clients[fp] != nil {
				inUse = true
				break
			}
		}
		if !inUse {
			delete(s.parsedCerts, fp)
		}
	}
	return nil
}

func (s *Store) commitNetworkLocked(hosts map[string]*HostRecord, previous, next *HostRecord, change NetworkChange) error {
	var undo func() error
	if change != nil {
		var before, after *HostRecord
		if previous != nil {
			before = cloneHost(previous)
		}
		if next != nil {
			after = cloneHost(next)
		}
		// Host mutations stay serialized, but readers can use the last committed state.
		s.mu.Unlock()
		var err error
		undo, err = change(before, after)
		s.mu.Lock()
		if err != nil {
			return errors.Join(ErrApplyNetwork, err)
		}
		if previous != nil && next != nil {
			next.LastSeenAt = max(previous.LastSeenAt, next.LastSeenAt)
		}
	}
	if err := s.saveHostsLocked(hosts); err != nil {
		if undo != nil {
			s.mu.Unlock()
			err = errors.Join(err, undo())
			s.mu.Lock()
		}
		return errors.Join(ErrApplyNetwork, err)
	}
	s.hosts = hosts
	return nil
}

func (s *Store) allocateNetworkLocked(rec *HostRecord) error {
	usedIPs := make(map[string]bool)
	usedSlots := make(map[int]bool)
	usedPorts := make(map[int]bool)
	for _, h := range s.hosts {
		if h.HostID == rec.HostID || h.WGPublicKey == "" {
			continue
		}
		if h.WGPublicKey == rec.WGPublicKey {
			return errors.New("WireGuard key is already registered")
		}
		usedIPs[h.WGIP] = true
		usedSlots[h.PortSlot] = true
		ports, _ := protocol.RelayPorts(h.ApolloHTTPPort, h.PortSlot)
		for _, port := range ports {
			usedPorts[port.Port] = true
		}
	}
	if rec.WGIP == "" {
		for ip := s.subnet.Addr().Next().Next(); s.subnet.Contains(ip) && s.subnet.Contains(ip.Next()); ip = ip.Next() {
			if last := ip.As4()[3]; last <= 1 || usedIPs[ip.String()] {
				continue
			}
			rec.WGIP = ip.String()
			break
		}
		if rec.WGIP == "" {
			return errors.New("WireGuard address pool is exhausted")
		}
		for slot := 0; slot <= protocol.MaxRelayPort/protocol.PortSlotStride; slot++ {
			if !usedSlots[slot] && s.relayPortsAvailable(rec.ApolloHTTPPort, slot, usedPorts) {
				rec.PortSlot = slot
				return nil
			}
		}
		return errors.New("relay slots are exhausted")
	}
	if !s.relayPortsAvailable(rec.ApolloHTTPPort, rec.PortSlot, usedPorts) {
		return errors.New("Apollo port conflicts with the assigned relay slot")
	}
	return nil
}

func (s *Store) relayPortsAvailable(httpPort, slot int, used map[int]bool) bool {
	ports, err := protocol.RelayPorts(httpPort, slot)
	return err == nil && !slices.ContainsFunc(ports[:], func(p protocol.ApolloPort) bool {
		reserved := s.reserved.TCP
		if p.Network == "udp" {
			reserved = s.reserved.UDP
		}
		return used[p.Port] || slices.Contains(reserved, p.Port)
	})
}

func (s *Store) validateNetwork() error {
	assigned := make([]*HostRecord, 0, len(s.hosts))
	for _, h := range s.hosts {
		if h.ApolloHTTPPort == 0 {
			h.ApolloHTTPPort = protocol.DefaultApolloHTTPPort
		}
		if h.WGPublicKey == "" && h.WGIP == "" {
			continue // v2 records can be upgraded through authenticated rotation.
		}
		ip, err := netip.ParseAddr(h.WGIP)
		if err != nil || !ip.Is4() || !s.subnet.Contains(ip) || !s.subnet.Contains(ip.Next()) ||
			ip.Compare(s.subnet.Addr().Next()) <= 0 || ip.As4()[3] <= 1 ||
			protocol.ValidateWGPublicKey(h.WGPublicKey) != nil {
			return fmt.Errorf("invalid WireGuard assignment for host %s", h.HostID)
		}
		ports, err := protocol.RelayPorts(h.ApolloHTTPPort, h.PortSlot)
		if err != nil {
			return err
		}
		for _, other := range assigned {
			otherPorts, _ := protocol.RelayPorts(other.ApolloHTTPPort, other.PortSlot)
			if h.WGIP == other.WGIP || h.WGPublicKey == other.WGPublicKey || h.PortSlot == other.PortSlot ||
				slices.ContainsFunc(ports[:], func(p protocol.ApolloPort) bool {
					return slices.ContainsFunc(otherPorts[:], func(q protocol.ApolloPort) bool { return p.Port == q.Port })
				}) {
				return errors.New("duplicate host WireGuard assignment or relay port")
			}
		}
		assigned = append(assigned, h)
	}
	return nil
}
