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
	videoPort         = 47998
	videoSocketBuffer = 256 * 1024
	videoMaxAge       = 25 * time.Millisecond
	videoSlowSend     = 3 * time.Millisecond
	videoShedTime     = 10 * time.Millisecond
	videoPendingLimit = 8 * (2 + maxGameDatagram)
)

type ForwardStats struct {
	OversizedUDPDropped      uint64
	UDPSendErrors            uint64
	VideoQueueDropped        uint64
	VideoStaleDropped        uint64
	VideoBackpressureDropped uint64
}

var (
	oversizedUDPDropped      atomic.Uint64
	udpSendErrors            atomic.Uint64
	videoQueueDropped        atomic.Uint64
	videoStaleDropped        atomic.Uint64
	videoBackpressureDropped atomic.Uint64
)

func GetForwardStats() ForwardStats {
	return ForwardStats{
		OversizedUDPDropped:      oversizedUDPDropped.Load(),
		UDPSendErrors:            udpSendErrors.Load(),
		VideoQueueDropped:        videoQueueDropped.Load(),
		VideoStaleDropped:        videoStaleDropped.Load(),
		VideoBackpressureDropped: videoBackpressureDropped.Load(),
	}
}

type queuedVideo struct {
	data     []byte
	queuedAt time.Time
}

type datagramSender struct {
	send      func([]byte) error
	bytesSent func() uint64
	highMu    sync.Mutex // Serialize producers during eviction.
	highCh    chan []byte
	videoCh   chan queuedVideo
}

func newDatagramSender(send func([]byte) error, bytesSent func() uint64) *datagramSender {
	return &datagramSender{
		send:      send,
		bytesSent: bytesSent,
		highCh:    make(chan []byte, 64),
		videoCh:   make(chan queuedVideo, 16),
	}
}

func quicDatagramSender(connection *quic.Conn) *datagramSender {
	return newDatagramSender(connection.SendDatagram, func() uint64 {
		return connection.ConnectionStats().BytesSent
	})
}

func (s *datagramSender) enqueue(port uint16, data []byte) {
	if port == videoPort {
		select {
		case s.videoCh <- queuedVideo{data: data, queuedAt: time.Now()}:
		default:
			videoQueueDropped.Add(1)
		}
		return
	}

	s.highMu.Lock()
	defer s.highMu.Unlock()
	select {
	case s.highCh <- data:
		return
	default:
	}
	select {
	case <-s.highCh:
	default:
	}
	// No other producer can fill the slot while highMu is held.
	s.highCh <- data
}

func (s *datagramSender) run(ctx context.Context) {
	var video queuedVideo
	var shedUntil time.Time
	lastSent := s.bytesSent()
	var pendingVideo uint64
	for ctx.Err() == nil {
		select {
		case data := <-s.highCh:
			s.sendFrame(data)
			continue
		default:
		}
		if video.data == nil {
			select {
			case <-ctx.Done():
				return
			case data := <-s.highCh:
				s.sendFrame(data)
			case video = <-s.videoCh:
				// Recheck highCh in case both channels woke this select.
			}
			continue
		}

		now := time.Now()
		switch {
		case now.Sub(video.queuedAt) > videoMaxAge:
			videoStaleDropped.Add(1)
		case now.Before(shedUntil):
			videoBackpressureDropped.Add(1)
		default:
			// Sent QUIC bytes include other traffic and packet overhead, so this
			// estimates video backlog. Shed before video fills the 32-frame FIFO
			// and keep the slow-send check as a fallback.
			sent := s.bytesSent()
			pendingVideo -= min(pendingVideo, sent-lastSent)
			lastSent = sent
			size := uint64(len(video.data))
			if pendingVideo+size > videoPendingLimit {
				videoBackpressureDropped.Add(1)
				break
			}
			started := time.Now()
			if s.sendFrame(video.data) {
				pendingVideo += size
			}
			if completed := time.Now(); completed.Sub(started) >= videoSlowSend {
				shedUntil = completed.Add(videoShedTime)
			}
		}
		video = queuedVideo{}
	}
}

func (s *datagramSender) sendFrame(data []byte) bool {
	if err := s.send(data); err != nil {
		udpSendErrors.Add(1)
		return false
	}
	return true
}

func tuneLoopbackUDP(socket *net.UDPConn, port uint16) {
	if port == videoPort {
		_ = socket.SetReadBuffer(videoSocketBuffer)
		_ = socket.SetWriteBuffer(videoSocketBuffer)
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
		tuneLoopbackUDP(socket, port)
		udp[port] = socket
	}
	sender := quicDatagramSender(connection)
	go sender.run(ctx)
	for port, socket := range udp {
		go forwardUDP(ctx, sender, socket, port, nil)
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
			sender.enqueue(port, data)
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
	udpCtx, cancelUDP := context.WithCancel(ctx)
	tcp := make(map[uint16]net.Listener, len(tcpPorts))
	udp := make(map[uint16]*slot, len(udpPorts))
	var localResources []io.Closer
	var closeOnce sync.Once
	closeListeners := func() {
		closeOnce.Do(func() {
			cancelUDP()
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
		tuneLoopbackUDP(socket, port)
		udp[port] = &slot{socket: socket}
	}
	context.AfterFunc(udpCtx, closeListeners)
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
	sender := quicDatagramSender(connection)
	go sender.run(udpCtx)
	for port, endpoint := range udp {
		go forwardUDP(udpCtx, sender, endpoint.socket, port, endpoint)
	}
	go func() {
		for {
			data, err := connection.ReceiveDatagram(udpCtx)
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

func forwardUDP(ctx context.Context, sender *datagramSender, socket *net.UDPConn, port uint16, endpoint *slot) {
	var buffer [65536]byte
	for ctx.Err() == nil {
		n, source, err := socket.ReadFromUDP(buffer[:])
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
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
		frame := make([]byte, 2+n)
		binary.BigEndian.PutUint16(frame, port)
		copy(frame[2:], buffer[:n])
		sender.enqueue(port, frame)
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
