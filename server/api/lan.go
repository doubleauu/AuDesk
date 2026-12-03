package api

import (
	"errors"
	"net/netip"
	"time"

	"audesk/protocol"
)

type lanEntry struct {
	protocol.LanRoutePublish
	expiresAt time.Time
}

// Call while holding lanMu.
func (s *Server) publishLAN(hostID string, req protocol.LanRoutePublish) error {
	ip, err := netip.ParseAddr(req.IPv4)
	if err != nil || !ip.Is4() || !ip.IsPrivate() {
		return errors.New("ipv4 must be a private RFC1918 address")
	}
	if req.Prefix < 8 || req.Prefix > 32 || req.UDPPort != protocol.DefaultProbePort ||
		!protocol.IsBase64URL(req.ProbeKey, 32, 64) {
		return errors.New("invalid LAN probe parameters")
	}
	if req.IPv6 != "" {
		addr, err := netip.ParseAddr(req.IPv6)
		if err != nil || !addr.Is6() || addr.Is4In6() || !addr.IsGlobalUnicast() {
			return errors.New("invalid LAN IPv6 address")
		}
		req.IPv6 = addr.String()
	}
	now := s.nowFunc()
	for id, entry := range s.lan {
		if !entry.expiresAt.After(now) {
			delete(s.lan, id)
		}
	}
	req.IPv4 = ip.String()
	s.lan[hostID] = lanEntry{req, now.Add(protocol.DefaultLanTTLSecs * time.Second)}
	return nil
}
