//go:build windows

package ipc

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"time"
	"unsafe"

	"audesk/host/core"
	"audesk/host/syswin"
	"audesk/protocol"
	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const (
	cursorPipeName = `\\.\pipe\audesk-host-cursor-v1`
	// READ_CONTROL for server ownership verification, SYNCHRONIZE, read/write
	// data and read attributes. FILE_CREATE_PIPE_INSTANCE is intentionally absent.
	cursorPipeAccess = 0x00120083
	cursorSampleRate = time.Second / 30
	cursorHeartbeat  = time.Second
	cursorSampleTTL  = 2500 * time.Millisecond
	cursorPipeIO     = 500 * time.Millisecond
)

var cursorClientSession = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetNamedPipeClientSessionId")

type cursorIdentity struct {
	session uint32
	sid     string
}

func cursorIdentityForToken(token windows.Token) (cursorIdentity, error) {
	user, err := token.GetTokenUser()
	if err != nil {
		return cursorIdentity{}, err
	}
	var session, returned uint32
	err = windows.GetTokenInformation(token, windows.TokenSessionId,
		(*byte)(unsafe.Pointer(&session)), uint32(unsafe.Sizeof(session)), &returned)
	if err != nil {
		return cursorIdentity{}, err
	}
	return cursorIdentity{session, user.User.Sid.String()}, nil
}

func activeCursorIdentity() cursorIdentity {
	session := windows.WTSGetActiveConsoleSessionId()
	if session == 0 || session == 0xffffffff {
		return cursorIdentity{}
	}
	var token windows.Token
	if err := windows.WTSQueryUserToken(session, &token); err != nil {
		return cursorIdentity{}
	}
	defer token.Close()
	identity, err := cursorIdentityForToken(token)
	if err != nil || identity.session != session || identity.sid == "" || identity.sid == "S-1-5-18" {
		return cursorIdentity{}
	}
	return identity
}

func cursorPipeHandle(conn net.Conn) windows.Handle {
	if file, ok := conn.(interface{ Fd() uintptr }); ok {
		return windows.Handle(file.Fd())
	}
	return 0
}

func verifiedCursorClient(conn net.Conn, expected cursorIdentity) bool {
	handle := cursorPipeHandle(conn)
	var pid, session uint32
	if handle == 0 || windows.GetNamedPipeClientProcessId(handle, &pid) != nil || pid == 0 {
		return false
	}
	ok, _, _ := cursorClientSession.Call(uintptr(handle), uintptr(unsafe.Pointer(&session)))
	if ok == 0 || session != expected.session {
		return false
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	if windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token) != nil {
		return false
	}
	defer token.Close()
	identity, err := cursorIdentityForToken(token)
	return err == nil && identity == expected && session == windows.WTSGetActiveConsoleSessionId()
}

func verifiedCursorServer(conn net.Conn) bool {
	handle := cursorPipeHandle(conn)
	if handle == 0 {
		return false
	}
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	return err == nil && owner != nil && owner.IsWellKnown(windows.WinLocalSystemSid)
}

func startCursorListener(ctx context.Context, listener net.Listener, hub *core.CursorHub,
	identity cursorIdentity) (func(), <-chan struct{}) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		acceptCursorSampler(ctx, listener, hub, identity)
	}()
	return func() {
		cancel()
		<-done
	}, done
}

// RunCursorServer follows the service's Windows session notifications and
// rechecks the console identity during active subscriptions.
func RunCursorServer(ctx context.Context, hub *core.CursorHub, sessionChanged <-chan struct{}) {
	var current cursorIdentity
	var stop func()
	var done <-chan struct{}
	closeListener := func() {
		if stop != nil {
			stop()
			stop = nil
			done = nil
		}
	}
	defer closeListener()

	ticker := time.NewTimer(time.Second)
	ticker.Stop()
	defer ticker.Stop()
	for ctx.Err() == nil {
		active, demand := hub.CursorDemand()
		identity := activeCursorIdentity()
		select {
		case <-done:
			closeListener()
		default:
		}
		if identity != current || stop == nil {
			closeListener()
			current = identity
			if identity.sid != "" {
				sddl := fmt.Sprintf("O:SYD:P(A;;GA;;;SY)(A;;0x%08x;;;%s)", cursorPipeAccess, identity.sid)
				listener, err := winio.ListenPipe(cursorPipeName, &winio.PipeConfig{
					SecurityDescriptor: sddl, InputBufferSize: 256, OutputBufferSize: 256,
				})
				if err == nil {
					stop, done = startCursorListener(ctx, listener, hub, identity)
				}
			}
		}
		var recheck <-chan time.Time
		if active {
			ticker.Reset(time.Second)
			recheck = ticker.C
		}
		select {
		case <-ctx.Done():
		case <-sessionChanged:
		case <-demand:
		case <-recheck:
		}
		ticker.Stop()
	}
}

func acceptCursorSampler(ctx context.Context, listener net.Listener, hub *core.CursorHub, identity cursorIdentity) {
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	defer listener.Close()
	for ctx.Err() == nil {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		if verifiedCursorClient(conn, identity) {
			serveCursorSampler(ctx, conn, hub, identity.session)
		}
		_ = conn.Close()
	}
}

// The service sends a uint64 lease (zero pauses sampling). Reports bind to
// that lease and carry a heartbeat, a visible shape or a hidden shape.
const (
	cursorReportHeartbeat = 0
	cursorReportVisible   = 1
	cursorReportHidden    = 2
)

type cursorPipeMessage [11]byte

func serveCursorSampler(ctx context.Context, conn net.Conn, hub *core.CursorHub, session uint32) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	reports := make(chan cursorPipeMessage)
	go readCursorPipe(ctx, conn, reports, 11)
	var generation uint64
	defer func() { hub.EndCursorSampling(generation) }()
	expiry := time.NewTimer(cursorSampleTTL)
	expiry.Stop()
	defer expiry.Stop()

	for ctx.Err() == nil {
		active, demand := hub.CursorDemand()
		generation = hub.BeginCursorSampling()
		var command [8]byte
		binary.BigEndian.PutUint64(command[:], generation)
		if writeCursorPipe(conn, command[:]) != nil {
			return
		}
		var expired <-chan time.Time
		if generation != 0 {
			expiry.Reset(cursorSampleTTL)
			expired = expiry.C
		} else {
			expiry.Stop()
		}
		// Recheck demand after installing the lease, including rapid off/on transitions.
		if active != (generation != 0) {
			continue
		}
	sampling:
		for {
			select {
			case <-ctx.Done():
				return
			case <-demand:
				break sampling
			case <-expired:
				return
			case frame, open := <-reports:
				if !open || session != windows.WTSGetActiveConsoleSessionId() {
					return
				}
				if generation == 0 || binary.BigEndian.Uint64(frame[:8]) != generation {
					continue
				}
				shape := binary.BigEndian.Uint16(frame[9:])
				state := protocol.CursorState{ShapeID: shape, Visible: frame[8] == cursorReportVisible}
				switch frame[8] {
				case cursorReportHeartbeat:
					if shape != 0 {
						return
					}
				case cursorReportVisible, cursorReportHidden:
					if !state.Valid() {
						return
					}
					hub.ReportCursor(generation, state)
				default:
					return
				}
				expiry.Reset(cursorSampleTTL)
			}
		}
	}
}

func readCursorPipe(ctx context.Context, conn net.Conn, messages chan<- cursorPipeMessage, size int) {
	defer close(messages)
	for {
		var message cursorPipeMessage
		if _, err := io.ReadFull(conn, message[:size]); err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case messages <- message:
		}
	}
}

func writeCursorPipe(conn net.Conn, data []byte) error {
	if err := conn.SetWriteDeadline(time.Now().Add(cursorPipeIO)); err != nil {
		return err
	}
	n, err := conn.Write(data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}

// RunCursorSampler sleeps in the pipe while there is no P2P demand. If the
// service is absent, it retries with a bounded backoff.
func RunCursorSampler(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		dialCtx, cancel := context.WithTimeout(ctx, cursorPipeIO)
		conn, err := winio.DialPipeAccess(dialCtx, cursorPipeName, cursorPipeAccess)
		cancel()
		if err == nil {
			if verifiedCursorServer(conn) {
				backoff = time.Second
				sampleCursorPipe(ctx, conn)
			}
			_ = conn.Close()
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
		backoff = min(backoff*2, 5*time.Second)
	}
}

func sampleCursorPipe(ctx context.Context, conn net.Conn) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	commands := make(chan cursorPipeMessage)
	go readCursorPipe(ctx, conn, commands, 8)
	ticker := time.NewTicker(cursorSampleRate)
	ticker.Stop()
	defer ticker.Stop()
	var ticks <-chan time.Time
	var generation uint64
	var last protocol.CursorState
	var lastReport time.Time
	var probe syswin.CursorProbe
	for {
		var now time.Time
		select {
		case <-ctx.Done():
			return
		case command, open := <-commands:
			if !open {
				return
			}
			generation = binary.BigEndian.Uint64(command[:])
			if generation == 0 {
				ticker.Stop()
				ticks = nil
				probe = syswin.CursorProbe{}
				continue
			}
			ticker.Reset(cursorSampleRate)
			ticks = ticker.C
			last = protocol.CursorState{}
			now = time.Now()
		case now = <-ticks:
		}
		state := probe.Sample()
		var report cursorPipeMessage
		switch {
		case last != state:
			report[8] = cursorReportHidden
			if state.Visible {
				report[8] = cursorReportVisible
			}
			binary.BigEndian.PutUint16(report[9:], state.ShapeID)
		case now.Sub(lastReport) < cursorHeartbeat:
			continue
		}
		binary.BigEndian.PutUint64(report[:8], generation)
		if writeCursorPipe(conn, report[:]) != nil {
			return
		}
		last, lastReport = state, now
	}
}
