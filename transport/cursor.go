package transport

import (
	"context"
	"time"

	"audesk/protocol"
	"github.com/quic-go/quic-go"
)

const cursorIOTimeout = 2 * time.Second

// CursorSource provides an initial snapshot and a latest-only update channel.
type CursorSource interface {
	SubscribeCursor() (<-chan protocol.CursorSnapshot, func())
}

func serveCursor(stream *quic.Stream, source CursorSource) {
	defer abortStream(stream)
	_ = stream.SetReadDeadline(time.Now().Add(cursorIOTimeout))
	if err := protocol.ReadCursorSubscribe(stream); err != nil {
		return
	}
	updates, unsubscribe := source.SubscribeCursor()
	defer unsubscribe()
	for {
		select {
		case <-stream.Context().Done():
			return
		case snapshot, open := <-updates:
			if !open {
				return
			}
			_ = stream.SetDeadline(time.Now().Add(cursorIOTimeout))
			if err := protocol.WriteCursorSnapshot(stream, snapshot); err != nil {
				return
			}
			if err := protocol.ReadCursorReceipt(stream, snapshot); err != nil {
				return
			}
		}
	}
}

// ListenCursor runs independently of forwarding. An old host resets the
// reserved stream, which ends this optional subscription.
func ListenCursor(ctx context.Context, conn *quic.Conn, deliver func(protocol.CursorSnapshot)) error {
	openCtx, cancel := context.WithTimeout(ctx, cursorIOTimeout)
	stream, err := conn.OpenStreamSync(openCtx)
	cancel()
	if err != nil {
		return err
	}
	defer abortStream(stream)
	stop := context.AfterFunc(ctx, func() { abortStream(stream) })
	defer stop()

	_ = stream.SetDeadline(time.Now().Add(cursorIOTimeout))
	if _, err := stream.Write(portHeader(protocol.CursorStreamID)); err != nil {
		return err
	}
	if err := protocol.WriteCursorSubscribe(stream); err != nil {
		return err
	}
	var previous protocol.CursorSnapshot
	for {
		snapshot, err := protocol.ReadCursorSnapshot(stream)
		if err != nil {
			return err
		}
		_ = stream.SetReadDeadline(time.Time{})
		if snapshot.NewerThan(previous) && ctx.Err() == nil {
			previous = snapshot
			deliver(snapshot)
		}
		_ = stream.SetWriteDeadline(time.Now().Add(cursorIOTimeout))
		if err := protocol.WriteCursorReceipt(stream, snapshot); err != nil {
			return err
		}
	}
}
