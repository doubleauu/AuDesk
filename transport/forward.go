package transport

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
)

var tcpPorts = [...]uint16{47984, 47989, 48010}
var udpPorts = [...]uint16{47998, 47999, 48000}

const (
	maxGameDatagram   = 1160 // Fits comfortably inside 1200B QUIC datagrams (2B port + 1160B = 1162B)
	probeLength       = 2 + 16
	loopback          = "127.0.0.1"
	udpPeerLockExpiry = 10 * time.Second
)

type ForwardStats struct {
	OversizedUDPDropped uint64
	UDPSendErrors       uint64
}

var (
	oversizedUDPDropped atomic.Uint64
	udpSendErrors       atomic.Uint64
)

func GetForwardStats() ForwardStats {
	return ForwardStats{
		OversizedUDPDropped: oversizedUDPDropped.Load(),
		UDPSendErrors:       udpSendErrors.Load(),
	}
}

func localAddress(port uint16) string { return fmt.Sprintf("%s:%d", loopback, port) }

func allowedTCP(port uint16) bool {
	for _, known := range tcpPorts {
		if port == known {
			return true
		}
	}
	return false
}

func portHeader(port uint16) []byte {
	return binary.BigEndian.AppendUint16(nil, port)
}

// WaitDatagram verifies bidirectional QUIC datagrams before exposing the route.
func WaitDatagram(connection *quic.Conn) error {
	nonce := make([]byte, probeLength)
	if _, err := rand.Read(nonce[2:]); err != nil {
		return err
	}
	for range 3 {
		if err := connection.SendDatagram(nonce); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(connection.Context(), 500*time.Millisecond)
		response, err := connection.ReceiveDatagram(ctx)
		cancel()
		if err == nil && bytes.Equal(response, nonce) {
			return nil
		}
	}
	return errors.New("UDP datagram echo probe did not return")
}

// ServeHost exposes only the six known Apollo streaming ports on loopback.
func ServeHost(connection *quic.Conn) error {
	tcpTargets := make(map[uint16]uint16, len(tcpPorts))
	udpTargets := make(map[uint16]uint16, len(udpPorts))
	for _, port := range tcpPorts {
		tcpTargets[port] = port
	}
	for _, port := range udpPorts {
		udpTargets[port] = port
	}
	return serveHost(connection, tcpTargets, udpTargets)
}

func serveHost(connection *quic.Conn, tcpTargets, udpTargets map[uint16]uint16) error {
	ctx := connection.Context()
	udp := make(map[uint16]*net.UDPConn, len(udpTargets))
	for port, target := range udpTargets {
		socket, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(target)})
		if err != nil {
			return err
		}
		defer socket.Close()
		udp[port] = socket
		go forwardUDP(connection, socket, port, nil)
	}
	go func() {
		for {
			stream, err := connection.AcceptStream(ctx)
			if err != nil {
				return
			}
			go func() {
				var header [2]byte
				_ = stream.SetReadDeadline(time.Now().Add(2 * time.Second))
				if _, err := io.ReadFull(stream, header[:]); err != nil {
					abortStream(stream)
					return
				}
				_ = stream.SetReadDeadline(time.Time{})
				port := binary.BigEndian.Uint16(header[:])
				targetPort := tcpTargets[port]
				if !allowedTCP(port) || targetPort == 0 {
					abortStream(stream)
					return
				}
				target, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp4", localAddress(targetPort))
				if err != nil {
					abortStream(stream)
					return
				}
				bridgeTCP(ctx, target.(*net.TCPConn), stream)
			}()
		}
	}()
	for {
		data, err := connection.ReceiveDatagram(ctx)
		if err != nil {
			return err
		}
		if len(data) <= 2 || len(data) > 2+maxGameDatagram {
			if len(data) > 2+maxGameDatagram {
				oversizedUDPDropped.Add(1)
			}
			continue
		}
		port := binary.BigEndian.Uint16(data)
		if port == 0 && len(data) == probeLength {
			if err := connection.SendDatagram(data); err != nil {
				udpSendErrors.Add(1)
			}
		} else if target := udp[port]; target != nil {
			if _, err := target.Write(data[2:]); err != nil {
				udpSendErrors.Add(1)
			}
		}
	}
}

type slot struct {
	socket   *net.UDPConn
	mu       sync.Mutex
	peer     netipEndpoint
	lastSeen time.Time
}

type netipEndpoint struct {
	ip   net.IP
	port int
}

// acceptOrLockPeer binds the return UDP target to the first local peer and
// resists hijacking by another local process while the peer remains active.
func (s *slot) acceptOrLockPeer(address *net.UDPAddr, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.peer.port == 0 || now.Sub(s.lastSeen) > udpPeerLockExpiry {
		s.peer = netipEndpoint{ip: append(net.IP(nil), address.IP...), port: address.Port}
		s.lastSeen = now
		return true
	}
	if s.peer.port == address.Port && s.peer.ip.Equal(address.IP) {
		s.lastSeen = now
		return true
	}
	return false
}

func (s *slot) write(data []byte) {
	s.writeAt(data, time.Now())
}

func (s *slot) writeAt(data []byte, now time.Time) bool {
	s.mu.Lock()
	if s.peer.port != 0 && now.Sub(s.lastSeen) > udpPeerLockExpiry {
		s.peer = netipEndpoint{}
		s.mu.Unlock()
		return false
	}
	address := s.peer
	s.mu.Unlock()
	if address.port == 0 {
		return false
	}
	if s.socket != nil {
		if _, err := s.socket.WriteToUDP(data, &net.UDPAddr{IP: address.ip, Port: address.port}); err != nil {
			udpSendErrors.Add(1)
		}
	}
	return true
}

// ServeClient binds only app-local loopback listeners for Apollo streaming.
func ServeClient(connection *quic.Conn) error {
	_, err := ServeClientWithCloser(connection)
	return err
}

// ServeClientWithCloser binds the 6 app-local loopback listeners and returns an
// idempotent synchronous closer so callers (e.g. Android bridge preemption) can
// guarantee all 127.0.0.1 sockets are closed BEFORE returning (#14).
func ServeClientWithCloser(connection *quic.Conn) (func(), error) {
	ctx := connection.Context()
	tcp := make(map[uint16]net.Listener, len(tcpPorts))
	udp := make(map[uint16]*slot, len(udpPorts))
	var localResources []io.Closer
	var closeOnce sync.Once
	closeListeners := func() {
		closeOnce.Do(func() {
			for _, resource := range localResources {
				_ = resource.Close()
			}
		})
	}
	for _, port := range tcpPorts {
		listener, err := net.Listen("tcp4", localAddress(port))
		if err != nil {
			closeListeners()
			return nil, err
		}
		localResources = append(localResources, listener)
		tcp[port] = listener
	}
	for _, port := range udpPorts {
		socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(port)})
		if err != nil {
			closeListeners()
			return nil, err
		}
		localResources = append(localResources, socket)
		udp[port] = &slot{socket: socket}
	}
	context.AfterFunc(ctx, closeListeners)
	for port, listener := range tcp {
		go func(p uint16, l net.Listener) {
			for {
				local, err := l.Accept()
				if err != nil {
					return
				}
				if tcpRemote, ok := local.RemoteAddr().(*net.TCPAddr); !ok || !tcpRemote.IP.IsLoopback() {
					_ = local.Close()
					continue
				}
				go func() {
					openContext, cancel := context.WithTimeout(ctx, 2*time.Second)
					defer cancel()
					stream, err := connection.OpenStreamSync(openContext)
					if err != nil {
						_ = local.Close()
						return
					}
					_ = stream.SetWriteDeadline(time.Now().Add(2 * time.Second))
					if _, err = stream.Write(portHeader(p)); err != nil {
						_ = local.Close()
						abortStream(stream)
						return
					}
					_ = stream.SetWriteDeadline(time.Time{})
					bridgeTCP(ctx, local.(*net.TCPConn), stream)
				}()
			}
		}(port, listener)
	}
	for port, endpoint := range udp {
		go forwardUDP(connection, endpoint.socket, port, endpoint)
	}
	go func() {
		for {
			data, err := connection.ReceiveDatagram(ctx)
			if err != nil {
				return
			}
			if len(data) > 2 && len(data) <= 2+maxGameDatagram {
				if target := udp[binary.BigEndian.Uint16(data)]; target != nil {
					target.write(data[2:])
				}
			} else if len(data) > 2+maxGameDatagram {
				oversizedUDPDropped.Add(1)
			}
		}
	}()
	return closeListeners, nil
}

func forwardUDP(connection *quic.Conn, socket *net.UDPConn, port uint16, endpoint *slot) {
	var buffer [65536]byte
	frame := portHeader(port)
	for {
		n, source, err := socket.ReadFromUDP(buffer[:])
		if err != nil {
			if errors.Is(err, net.ErrClosed) || connection.Context().Err() != nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if n == 0 {
			continue
		}
		if n > maxGameDatagram {
			oversizedUDPDropped.Add(1)
			continue
		}
		if endpoint != nil {
			if !source.IP.IsLoopback() || !endpoint.acceptOrLockPeer(source, time.Now()) {
				continue
			}
		}
		if err := connection.SendDatagram(append(frame[:2], buffer[:n]...)); err != nil {
			udpSendErrors.Add(1)
		}
	}
}

func abortStream(stream *quic.Stream) {
	stream.CancelRead(1)
	stream.CancelWrite(1)
}

func bridgeTCP(ctx context.Context, local *net.TCPConn, stream *quic.Stream) {
	defer local.Close()
	stop := context.AfterFunc(ctx, func() { _ = local.Close() })
	defer stop()
	done := make(chan struct{})
	go func() {
		if _, err := io.Copy(stream, local); err != nil {
			stream.CancelWrite(1)
		} else {
			_ = stream.Close()
		}
		close(done)
	}()
	if _, err := io.Copy(local, stream); err != nil {
		stream.CancelRead(1)
		_ = local.Close()
	} else {
		_ = local.CloseWrite()
	}
	<-done
}
