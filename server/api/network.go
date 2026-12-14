package api

import (
	"errors"
	"log"
	"net"
	"net/http"
	"strconv"
	"time"

	"audesk/protocol"
	"audesk/server/gost"
	"audesk/server/store"
	"audesk/server/wg"
)

func peerSpec(h *store.HostRecord) wg.PeerSpec {
	return wg.PeerSpec{PublicKey: h.WGPublicKey, IP: h.WGIP}
}

func forwardSpec(h *store.HostRecord) gost.HostForwardSpec {
	return gost.HostForwardSpec{HostID: h.HostID, WGIP: h.WGIP, PortSlot: h.PortSlot, ApolloHTTPPort: h.ApolloHTTPPort}
}

func (s *Server) SyncNetwork() error {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	var peers []wg.PeerSpec
	var services []gost.HostForwardSpec
	hosts := s.store.NetworkHosts()
	for i := range hosts {
		peers = append(peers, peerSpec(&hosts[i]))
		services = append(services, forwardSpec(&hosts[i]))
	}
	if err := s.wg.SyncPeers(peers); err != nil {
		return err
	}
	return s.forwarder.SyncHosts(services)
}

func (s *Server) changeNetwork(previous, next *store.HostRecord) (func() error, error) {
	var undo []func() error
	rollback := func() error {
		var err error
		for i := len(undo) - 1; i >= 0; i-- {
			err = errors.Join(err, undo[i]())
		}
		return err
	}
	remove := next == nil || next.WGPublicKey == ""
	hadPeer := previous != nil && previous.WGPublicKey != ""
	if remove && hadPeer {
		if err := s.forwarder.RemoveHost(previous.HostID); err != nil {
			return nil, err
		}
		undo = append(undo, func() error { return s.forwarder.UpsertHost(forwardSpec(previous)) })
	}
	keyChanged := hadPeer && (remove || previous.WGPublicKey != next.WGPublicKey)
	if keyChanged {
		if err := s.wg.RemovePeer(previous.WGPublicKey); err != nil {
			return nil, errors.Join(err, rollback())
		}
		undo = append(undo, func() error { return s.wg.SetPeer(peerSpec(previous)) })
	}
	if remove {
		return rollback, nil
	}
	if !hadPeer || peerSpec(previous) != peerSpec(next) {
		if err := s.wg.SetPeer(peerSpec(next)); err != nil {
			return nil, errors.Join(err, rollback())
		}
		undo = append(undo, func() error {
			if hadPeer && !keyChanged {
				return s.wg.SetPeer(peerSpec(previous))
			}
			return s.wg.RemovePeer(next.WGPublicKey)
		})
	}
	if !hadPeer || forwardSpec(previous) != forwardSpec(next) {
		if err := s.forwarder.UpsertHost(forwardSpec(next)); err != nil {
			return nil, errors.Join(err, rollback())
		}
		undo = append(undo, func() error {
			if hadPeer {
				return s.forwarder.UpsertHost(forwardSpec(previous))
			}
			return s.forwarder.RemoveHost(next.HostID)
		})
	}
	return rollback, nil
}

func (s *Server) enrollResponse(host *store.HostRecord, token string) protocol.EnrollHostResponse {
	r := protocol.EnrollHostResponse{
		HostID: host.HostID, HostToken: token, ApolloHTTPPort: host.ApolloHTTPPort,
		WGServerPublicKey: s.cfg.WGServerPublicKey, WGServerIP: s.cfg.WGSubnet.Addr().Next().String(),
		WGSubnetCIDR: s.cfg.WGSubnet.String(), WGMTU: protocol.DefaultWGMTU,
	}
	if host.WGIP != "" {
		r.WGAssignedIP = host.WGIP + "/32"
		r.RelayIPv4, r.RelayIPv6 = s.cfg.RelayIPv4, s.cfg.RelayIPv6
		r.RelayPortOffset = host.PortSlot * protocol.PortSlotStride
		if r.RelayIPv4 != "" {
			r.WGEndpointIPv4 = net.JoinHostPort(r.RelayIPv4, strconv.Itoa(s.cfg.WGPort))
		}
		if r.RelayIPv6 != "" {
			r.WGEndpointIPv6 = net.JoinHostPort(r.RelayIPv6, strconv.Itoa(s.cfg.WGPort))
		}
	}
	return r
}

func (s *Server) handleDeleteHost(w http.ResponseWriter, r *http.Request) {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	host, ok := s.authHost(w, r)
	if !ok {
		return
	}
	id := host.HostID
	if err := s.store.DeleteHost(id, bearerToken(r), s.changeNetwork); err != nil {
		s.writeHostMutationError(w, err)
		return
	}
	s.lanMu.Lock()
	delete(s.lan, id)
	s.lanMu.Unlock()
	s.p2p.revoke(id, "")
	s.relayCursor.RevokeHost(id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleHostStatus(w http.ResponseWriter, r *http.Request) {
	host, ok := s.authHost(w, r)
	if !ok {
		return
	}
	stats, err := s.wg.HandshakeStats()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "WireGuard status unavailable")
		return
	}
	last := stats[host.WGPublicKey]
	response := protocol.HostStatusResponse{}
	if host.WGIP != "" {
		assignment := s.enrollResponse(host, "")
		response.WGEndpointIPv4, response.WGEndpointIPv6 = assignment.WGEndpointIPv4, assignment.WGEndpointIPv6
		response.RelayIPv4, response.RelayIPv6 = assignment.RelayIPv4, assignment.RelayIPv6
		response.RelayPortOffset, response.WGMTU = assignment.RelayPortOffset, assignment.WGMTU
	}
	if !last.IsZero() {
		response.WGLatestHandshake = last.Unix()
		response.WGConnected = s.nowFunc().Sub(last) < 3*time.Minute
	}
	if r.Header.Get(protocol.HeaderRelayCursorCap) == "1" {
		response.RelayCursor = s.relayCursor.PendingDemand(host.HostID, s.nowFunc())
	}
	s.store.TouchHost(host.HostID)
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) writeHostMutationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrUnauthorized):
		writeError(w, http.StatusUnauthorized, "unauthorized host")
	case errors.Is(err, store.ErrStreaming):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, store.ErrApplyNetwork):
		log.Printf("host network transaction failed: %v", err)
		writeError(w, http.StatusServiceUnavailable, "host network update failed")
	default:
		writeError(w, http.StatusBadRequest, err.Error())
	}
}
