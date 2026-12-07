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
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"audesk/protocol"
	"github.com/quic-go/quic-go"
)

var tcpPorts = [...]uint16{47984, 47989, 48010}
var udpPorts = [...]uint16{47998, 47999, 48000}

const (
	maxGameDatagram   = 1160 // Fits comfortably inside 1200B QUIC datagrams (2B port + 1160B = 1162B)
	probeLength       = 2 + mediaProbeLen
	loopback          = "127.0.0.1"
	udpPeerLockExpiry = 10 * time.Second
	videoPort         = 47998
	videoSocketBuffer = 2 * 1024 * 1024
	highSocketBuffer  = 512 * 1024
	videoMaxAge       = 25 * time.Millisecond
	videoSlowSend     = 3 * time.Millisecond
	videoShedTime     = 10 * time.Millisecond
	videoPendingLimit = 8 * (2 + maxGameDatagram)
	highBurstLimit    = 8
)

type ForwardStats struct {
	OversizedUDPDropped      uint64
	UDPSendErrors            uint64
	HighQueueDropped         uint64
	VideoQueueDropped        uint64
	VideoStaleDropped        uint64
	VideoBackpressureDropped uint64
	DirectMediaSent          uint64
	DirectMediaReceived      uint64
	DirectMediaVideoSent     uint64
	DirectMediaVideoReceived uint64
	DirectMediaAuthErrors    uint64
	DirectMediaReplayDropped uint64
}

var (
	oversizedUDPDropped      atomic.Uint64
	udpSendErrors            atomic.Uint64
	highQueueDropped         atomic.Uint64
	videoQueueDropped        atomic.Uint64
	videoStaleDropped        atomic.Uint64
	videoBackpressureDropped atomic.Uint64
)

func GetForwardStats() ForwardStats {
	return ForwardStats{
		OversizedUDPDropped:      oversizedUDPDropped.Load(),
		UDPSendErrors:            udpSendErrors.Load(),
		HighQueueDropped:         highQueueDropped.Load(),
		VideoQueueDropped:        videoQueueDropped.Load(),
		VideoStaleDropped:        videoStaleDropped.Load(),
		VideoBackpressureDropped: videoBackpressureDropped.Load(),
		DirectMediaSent:          directMediaSent.Load(),
		DirectMediaReceived:      directMediaReceived.Load(),
		DirectMediaVideoSent:     directMediaVideoSent.Load(),
		DirectMediaVideoReceived: directMediaVideoReceived.Load(),
		DirectMediaAuthErrors:    directMediaAuthErrors.Load(),
		DirectMediaReplayDropped: directMediaReplayDropped.Load(),
	}
}

type queuedVideo struct {
	data     []byte
	queuedAt time.Time
}

type datagramSender struct {
	send       func([]byte) error
	cancelSend func()
	bytesSent  func() uint64
	highMu     sync.Mutex // Serialize producers during eviction.
	highCh     chan []byte
	videoCh    chan queuedVideo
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
	sender := newDatagramSender(connection.SendDatagram, func() uint64 {
		return connection.ConnectionStats().BytesSent
	})
	// quic-go waits for capacity or connection close when its send queue is full.
	sender.cancelSend = func() { _ = connection.CloseWithError(0, "ending UDP forwarding") }
	return sender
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
		highQueueDropped.Add(1)
	default:
	}
	// No other producer can fill the slot while highMu is held.
	s.highCh <- data
}

func (s *datagramSender) run(ctx context.Context) {
	if s.cancelSend != nil {
		stop := context.AfterFunc(ctx, s.cancelSend)
		defer stop()
	}
	var video queuedVideo
	var shedUntil time.Time
	lastSent := s.bytesSent()
	var pendingVideo uint64
	var highBurst int
	for ctx.Err() == nil {
		if highBurst >= highBurstLimit && video.data == nil {
			select {
			case video = <-s.videoCh:
			default:
			}
		}
		if video.data == nil || highBurst < highBurstLimit {
			select {
			case data := <-s.highCh:
				s.sendFrame(data)
				highBurst = min(highBurst+1, highBurstLimit)
				continue
			default:
			}
		}
		if video.data == nil {
			select {
			case <-ctx.Done():
				return
			case data := <-s.highCh:
				s.sendFrame(data)
				highBurst = min(highBurst+1, highBurstLimit)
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
			highBurst = 0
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
	size := highSocketBuffer
	if port == videoPort {
		size = videoSocketBuffer
	}
	_ = socket.SetReadBuffer(size)
	_ = socket.SetWriteBuffer(size)
}

func localAddress(port uint16) string { return fmt.Sprintf("%s:%d", loopback, port) }

func portHeader(port uint16) []byte {
	return binary.BigEndian.AppendUint16(nil, port)
}

// WaitDatagram verifies the negotiated UDP forwarding path before exposing the route.
func WaitDatagram(connection *quic.Conn) error {
	return WaitDatagramContext(connection.Context(), connection)
}

func WaitDatagramContext(ctx context.Context, connection *quic.Conn) error {
	if media := lookupDirectMedia(connection); media != nil {
		return waitDirectDatagramContext(ctx, media)
	}
	nonce := make([]byte, probeLength)
	if _, err := rand.Read(nonce[2:]); err != nil {
		return err
	}
	for range 3 {
		if err := connection.SendDatagram(nonce); err != nil {
			return err
		}
		receiveCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		response, err := connection.ReceiveDatagram(receiveCtx)
		cancel()
		if err == nil && bytes.Equal(response, nonce) {
			return nil
		}
	}
	return errors.New("UDP datagram echo probe did not return")
}

func waitDirectDatagramContext(ctx context.Context, media *directMediaChannel) error {
	var nonce [mediaProbeLen]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	for range 3 {
		if err := media.Send(0, nonce[:]); err != nil {
			return err
		}
		timer := time.NewTimer(500 * time.Millisecond)
	wait:
		for {
			select {
			case response := <-media.probeCh:
				if response == nonce {
					timer.Stop()
					return nil
				}
			case <-timer.C:
				break wait
			case <-media.ctx.Done():
				timer.Stop()
				return context.Cause(media.ctx)
			case <-ctx.Done():
				timer.Stop()
				return context.Cause(ctx)
			}
		}
	}
	return errors.New("UDP datagram echo probe did not return")
}

func udpSender(ctx context.Context, connection *quic.Conn, media *directMediaChannel) mediaHandler {
	if media != nil {
		return func(port uint16, payload []byte) {
			if err := media.Send(port, payload); err != nil {
				udpSendErrors.Add(1)
			}
		}
	}
	sender := quicDatagramSender(connection)
	go sender.run(ctx)
	return func(port uint16, payload []byte) {
		frame := make([]byte, 2+len(payload))
		binary.BigEndian.PutUint16(frame, port)
		copy(frame[2:], payload)
		sender.enqueue(port, frame)
	}
}

func receiveQUICDatagrams(ctx context.Context, connection *quic.Conn, receive mediaHandler) error {
	for {
		data, err := connection.ReceiveDatagram(ctx)
		if err != nil {
			return err
		}
		if len(data) > 2+maxGameDatagram {
			oversizedUDPDropped.Add(1)
		} else if len(data) > 2 {
			receive(binary.BigEndian.Uint16(data), data[2:])
		}
	}
}

// ServeHostForPort exposes only Apollo's six streaming ports on loopback.
func ServeHostForPort(connection *quic.Conn, httpPort int) error {
	return ServeHostForPortWithCursor(connection, httpPort, nil)
}

// ServeHostForPortWithCursor adds an optional read-only stream on the same connection.
func ServeHostForPortWithCursor(connection *quic.Conn, httpPort int, cursor CursorSource) error {
	ports, err := protocol.ApolloPorts(httpPort)
	if err != nil {
		return err
	}
	tcpTargets := make(map[uint16]uint16, 3)
	udpTargets := make(map[uint16]uint16, 3)
	canonical, _ := protocol.ApolloPorts(protocol.DefaultApolloHTTPPort)
	for index, port := range ports {
		number := uint16(canonical[index].Port)
		if port.Network == "tcp" {
			tcpTargets[number] = uint16(port.Port)
		} else {
			udpTargets[number] = uint16(port.Port)
		}
	}
	return serveHost(connection, tcpTargets, udpTargets, cursor)
}

func serveHost(connection *quic.Conn, tcpTargets, udpTargets map[uint16]uint16, cursor CursorSource) error {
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
	media := lookupDirectMedia(connection)
	send := udpSender(ctx, connection, media)
	receive := func(port uint16, payload []byte) {
		if port == 0 && len(payload) == mediaProbeLen {
			send(port, payload)
		} else if target := udp[port]; target != nil {
			if _, err := target.Write(payload); err != nil {
				udpSendErrors.Add(1)
			}
		}
	}
	if media != nil {
		defer media.attach(receive)()
	}
	for port, socket := range udp {
		go forwardUDP(ctx, send, socket, port, nil)
	}
	go func() {
		var cursorActive atomic.Bool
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
				if port == protocol.CursorStreamID && cursor != nil {
					if !cursorActive.CompareAndSwap(false, true) {
						abortStream(stream)
						return
					}
					defer cursorActive.Store(false)
					serveCursor(stream, cursor)
					return
				}
				targetPort := tcpTargets[port]
				if targetPort == 0 {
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
	if media != nil {
		<-ctx.Done()
		return context.Cause(ctx)
	}
	return receiveQUICDatagrams(ctx, connection, receive)
}

type slot struct {
	socket   *net.UDPConn
	mu       sync.Mutex
	peer     netip.AddrPort
	lastSeen time.Time
}

// acceptOrLockPeer binds the return UDP target to the first local peer and
// resists hijacking by another local process while the peer remains active.
func (s *slot) acceptOrLockPeer(address netip.AddrPort, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.peer.IsValid() || now.Sub(s.lastSeen) > udpPeerLockExpiry {
		s.peer = address
		s.lastSeen = now
		return true
	}
	if s.peer == address {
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
	if s.peer.IsValid() && now.Sub(s.lastSeen) > udpPeerLockExpiry {
		s.peer = netip.AddrPort{}
		s.mu.Unlock()
		return false
	}
	address := s.peer
	s.mu.Unlock()
	if !address.IsValid() {
		return false
	}
	if s.socket != nil {
		if _, err := s.socket.WriteToUDPAddrPort(data, address); err != nil {
			udpSendErrors.Add(1)
		}
	}
	return true
}

// ServeClient binds only app-local loopback listeners for Apollo streaming.
// ServeClientForPort binds six loopback sockets and returns a synchronous closer.
func ServeClientForPort(connection *quic.Conn, httpPort int) (func(), error) {
	ports, err := protocol.ApolloPorts(httpPort)
	if err != nil {
		return nil, err
	}
	return serveClientWithPorts(connection, ports, func(port uint16) (net.Listener, error) {
		return net.Listen("tcp4", localAddress(port))
	}, func(port uint16) (*net.UDPConn, error) {
		return net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(port)})
	})
}

func serveClientWithPorts(connection *quic.Conn, ports [6]protocol.ApolloPort,
	listenTCP func(uint16) (net.Listener, error),
	listenUDP func(uint16) (*net.UDPConn, error)) (func(), error) {
	ctx := connection.Context()
	udpCtx, cancelUDP := context.WithCancel(ctx)
	tcp := make(map[uint16]net.Listener, len(tcpPorts))
	udp := make(map[uint16]*slot, len(udpPorts))
	var localResources []io.Closer
	var detachMedia func()
	var closeOnce sync.Once
	closeListeners := func() {
		closeOnce.Do(func() {
			cancelUDP()
			if detachMedia != nil {
				detachMedia()
			}
			for _, resource := range localResources {
				_ = resource.Close()
			}
		})
	}
	canonical, _ := protocol.ApolloPorts(protocol.DefaultApolloHTTPPort)
	for index, entry := range ports {
		if entry.Network != "tcp" {
			continue
		}
		port := uint16(entry.Port)
		listener, err := listenTCP(port)
		if err != nil {
			closeListeners()
			return nil, err
		}
		localResources = append(localResources, listener)
		tcp[uint16(canonical[index].Port)] = listener
	}
	for index, entry := range ports {
		if entry.Network != "udp" {
			continue
		}
		port := uint16(entry.Port)
		socket, err := listenUDP(port)
		if err != nil {
			closeListeners()
			return nil, err
		}
		localResources = append(localResources, socket)
		wirePort := uint16(canonical[index].Port)
		tuneLoopbackUDP(socket, wirePort)
		udp[wirePort] = &slot{socket: socket}
	}
	media := lookupDirectMedia(connection)
	send := udpSender(udpCtx, connection, media)
	receive := func(port uint16, payload []byte) {
		if target := udp[port]; target != nil {
			target.write(payload)
		}
	}
	if media != nil {
		detachMedia = media.attach(receive)
	} else {
		go receiveQUICDatagrams(udpCtx, connection, receive)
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
	for port, endpoint := range udp {
		go forwardUDP(udpCtx, send, endpoint.socket, port, endpoint)
	}
	return closeListeners, nil
}

func forwardUDP(ctx context.Context, send mediaHandler, socket *net.UDPConn, port uint16, endpoint *slot) {
	var buffer [65536]byte
	for ctx.Err() == nil {
		n, source, err := socket.ReadFromUDPAddrPort(buffer[:])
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
			if !source.Addr().IsLoopback() || !endpoint.acceptOrLockPeer(source, time.Now()) {
				continue
			}
		}
		send(port, buffer[:n])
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
