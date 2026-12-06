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
)

type Client struct {
	ctx    context.Context
	cancel context.CancelFunc
	peer   *transport.P2PPeer
	offer  protocol.ICEDescription
	mu     sync.Mutex
	bridge func()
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
	return err
}

func (c *Client) Close() {
	c.cancel()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bridge != nil {
		c.bridge()
		c.bridge = nil
	}
}
