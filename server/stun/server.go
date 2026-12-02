package stun

import (
	"errors"
	"fmt"
	"log"
	"net"
	"sync"

	pionstun "github.com/pion/stun/v4"
)

// Known RFC 5389 / ICE comprehension-required request attributes (< 0x8000).
var knownComprehensionRequiredAttrs = map[pionstun.AttrType]bool{
	pionstun.AttrMappedAddress:      true,
	pionstun.AttrUsername:           true,
	pionstun.AttrMessageIntegrity:   true,
	pionstun.AttrErrorCode:          true,
	pionstun.AttrUnknownAttributes:  true,
	pionstun.AttrRealm:              true,
	pionstun.AttrNonce:              true,
	pionstun.AttrXORMappedAddress:   true,
	pionstun.AttrPriority:           true,
	pionstun.AttrUseCandidate:       true,
	pionstun.AttrChangeRequest:      true,
	pionstun.AttrResponsePort:       true,
}

// Server implements an RFC 5389 UDP STUN Binding server over dual-stack IPv4/IPv6.
type Server struct {
	conn4  *net.UDPConn
	conn6  *net.UDPConn
	wg     sync.WaitGroup
	closed chan struct{}
	once   sync.Once
}

func Start(port int) (*Server, error) {
	conn4, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: port})
	if err != nil {
		return nil, fmt.Errorf("listen STUN udp4 :%d: %w", port, err)
	}
	actualPort := conn4.LocalAddr().(*net.UDPAddr).Port
	var conn6 *net.UDPConn
	if c6, err6 := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6unspecified, Port: actualPort}); err6 == nil {
		conn6 = c6
	} else {
		log.Printf("STUN udp6 :%d unavailable (continuing IPv4-only): %v", actualPort, err6)
	}

	s := &Server{
		conn4:  conn4,
		conn6:  conn6,
		closed: make(chan struct{}),
	}
	s.wg.Add(1)
	go s.serve(conn4)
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
	buf := make([]byte, 1500)
	var req pionstun.Message
	var resp pionstun.Message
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
		if n < 20 || !pionstun.IsMessage(buf[:n]) {
			continue
		}
		req.Reset()
		req.Raw = append(req.Raw[:0], buf[:n]...)
		if err := req.Decode(); err != nil {
			continue
		}
		if req.Type != pionstun.BindingRequest {
			continue
		}
		// RFC 5389 §15.5: if FINGERPRINT is present, discard request if checksum mismatches.
		if req.Contains(pionstun.AttrFingerprint) {
			if err := pionstun.Fingerprint.Check(&req); err != nil {
				continue
			}
		}
		// RFC 5389 §7.3.1: reject unknown comprehension-required attributes (< 0x8000) with 420.
		var unknownAttrs pionstun.UnknownAttributes
		for _, attr := range req.Attributes {
			if attr.Type.Required() && !knownComprehensionRequiredAttrs[attr.Type] {
				unknownAttrs = append(unknownAttrs, attr.Type)
			}
		}
		resp.Reset()
		if len(unknownAttrs) > 0 {
			if err := resp.Build(
				&req,
				pionstun.BindingError,
				pionstun.CodeUnknownAttribute,
				unknownAttrs,
				pionstun.NewSoftware("audesk-stun"),
				pionstun.Fingerprint,
			); err == nil {
				_, _ = conn.WriteToUDP(resp.Raw, peer)
			}
			continue
		}

		mappedIP := peer.IP
		if v4 := mappedIP.To4(); v4 != nil {
			mappedIP = v4
		}
		if err := resp.Build(
			&req,
			pionstun.BindingSuccess,
			&pionstun.XORMappedAddress{IP: mappedIP, Port: peer.Port},
			pionstun.NewSoftware("audesk-stun"),
			pionstun.Fingerprint,
		); err != nil {
			continue
		}
		_, _ = conn.WriteToUDP(resp.Raw, peer)
	}
}
