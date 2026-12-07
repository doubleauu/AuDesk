// Package mobile exposes the P2P bridge to Artemis AU through gomobile.
package mobile

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"audesk/protocol"
	"audesk/transport"
	"github.com/quic-go/quic-go"
)

// CursorListener receives callbacks on a native worker. Implementations should
// queue UI work and return promptly. A closed optional stream leaves P2P intact.
type CursorListener interface {
	OnCursorSnapshot(generation, seq int64, visible bool, shapeID int32)
	OnCursorClosed()
}

type Client struct {
	ctx          context.Context
	cancel       context.CancelFunc
	peer         *transport.P2PPeer
	offer        protocol.ICEDescription
	mu           sync.Mutex
	bridge       func()
	conn         *quic.Conn
	cursor       CursorListener
	cursorCancel context.CancelFunc
}

func NewClient(stunJSON string) (*Client, error) {
	var stun []string
	if err := json.Unmarshal([]byte(stunJSON), &stun); err != nil {
		return nil, errors.New("invalid STUN configuration")
	}
	ctx, cancel := context.WithCancel(context.Background())
	peer, err := transport.NewP2PPeer(ctx, stun)
	if err != nil {
		cancel()
		return nil, err
	}
	return &Client{ctx: ctx, cancel: cancel, peer: peer}, nil
}

func (c *Client) Offer(timeoutMS int) (string, error) {
	if timeoutMS < 1 || timeoutMS > 30000 {
		return "", errors.New("invalid P2P deadline")
	}
	offer, err := c.peer.Gather(time.Duration(timeoutMS) * time.Millisecond)
	if err != nil {
		return "", err
	}
	c.offer = offer
	encoded, err := json.Marshal(offer)
	return string(encoded), err
}

func (c *Client) Connect(answerJSON string, deep bool, port, timeoutMS int) error {
	if timeoutMS < 1 || timeoutMS > 30000 || len(answerJSON) > protocol.MaxBodyBytes {
		return errors.New("invalid P2P answer or deadline")
	}
	var answer protocol.ICEDescription
	if err := json.Unmarshal([]byte(answerJSON), &answer); err != nil {
		return errors.New("invalid P2P answer")
	}
	ctx, cancel := context.WithTimeout(c.ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()
	deadline, _ := ctx.Deadline()
	quic, err := c.peer.Connect(c.offer, answer, true, deep, time.Until(deadline))
	if err != nil {
		return err
	}
	if err = transport.WaitDatagramContext(ctx, quic); err != nil {
		c.Close()
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	c.bridge, err = transport.ServeClientForPort(quic, port)
	if err == nil {
		c.conn = quic
		c.startCursorLocked()
	}
	return err
}

// SetCursorListener enables the optional stream before or after Connect.
func (c *Client) SetCursorListener(listener CursorListener) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return
	}
	c.cursor = listener
	if listener == nil && c.cursorCancel != nil {
		c.cursorCancel()
	}
	c.startCursorLocked()
}

func (c *Client) startCursorLocked() {
	if c.conn == nil || c.cursor == nil || c.cursorCancel != nil || c.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithCancel(c.conn.Context())
	c.cursorCancel = cancel
	go c.listenCursor(ctx, cancel, c.conn)
}

func (c *Client) listenCursor(ctx context.Context, cancel context.CancelFunc, conn *quic.Conn) {
	defer cancel()
	_ = transport.ListenCursor(ctx, conn, func(snapshot protocol.CursorSnapshot) {
		c.mu.Lock()
		listener := c.cursor
		c.mu.Unlock()
		if listener != nil && ctx.Err() == nil && c.ctx.Err() == nil {
			listener.OnCursorSnapshot(int64(snapshot.Generation), int64(snapshot.Seq), snapshot.Visible, int32(snapshot.ShapeID))
		}
	})
	c.mu.Lock()
	c.cursorCancel = nil
	if ctx.Err() != nil && conn.Context().Err() == nil && c.ctx.Err() == nil {
		// An explicit detach cancelled the stream. A newer listener may already be waiting.
		c.startCursorLocked()
		c.mu.Unlock()
		return
	}
	listener := c.cursor
	c.cursor = nil
	c.mu.Unlock()
	if listener != nil && c.ctx.Err() == nil {
		listener.OnCursorClosed()
	}
}

func (c *Client) Close() {
	c.cancel()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cursor = nil
	c.conn = nil
	if c.cursorCancel != nil {
		c.cursorCancel()
	}
	if c.bridge != nil {
		c.bridge()
		c.bridge = nil
	}
}
