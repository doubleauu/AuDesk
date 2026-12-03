// Package mobile provides narrow gomobile bindings used by Artemis AU for
// both direct ICE P2P and single-port UDP Relay connections.
package mobile

import (
	"encoding/json"
	"errors"
	"sync"
	"time"

	"audesk/protocol"
	"audesk/transport"
)

// ProtocolVersion identifies the embedded relay wire version ("audesk-relay-v2")
// so Android clients and APK packaging checks can detect stale AAR builds.
func ProtocolVersion() string {
	return protocol.RelayWireVersion
}

type Client struct {
	session     *transport.ICESession
	mu          sync.Mutex
	closeBridge func()
	closed      bool
}

func NewClient(stunURL string) (*Client, error) {
	session, err := transport.NewICESession(stunURL, false)
	if err != nil {
		return nil, err
	}
	return &Client{session: session}, nil
}

func (c *Client) Offer(timeoutMillis int) (string, error) {
	if timeoutMillis < 1 || timeoutMillis > 5000 {
		return "", errors.New("invalid ICE gather timeout")
	}
	description, err := c.session.Gather(time.Duration(timeoutMillis) * time.Millisecond)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(description)
	return string(encoded), err
}

func (c *Client) Connect(answer string, timeoutMillis int) (string, error) {
	if timeoutMillis < 1 || timeoutMillis > 12000 {
		return "", errors.New("invalid ICE connection timeout")
	}
	description, err := transport.ParseDescription([]byte(answer))
	if err != nil {
		return "", err
	}
	secure, err := c.session.Connect(description, true, time.Duration(timeoutMillis)*time.Millisecond)
	if err != nil {
		return "", err
	}
	if err = transport.WaitDatagram(secure); err != nil {
		c.session.Close()
		return "", err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return "", errors.New("ICE client closed")
	}
	c.closeBridge, err = transport.ServeClientWithCloser(secure)
	c.mu.Unlock()
	if err != nil {
		c.session.Close()
		return "", err
	}
	if path := c.session.SelectedPath(); path != "" {
		return path, nil
	}
	c.Close()
	return "", errors.New("selected ICE path is no longer available")
}

func (c *Client) OuterTotalBytes() int64 {
	stats := c.session.OuterTraffic()
	return stats.RxBytes + stats.TxBytes
}

func (c *Client) Close() {
	c.mu.Lock()
	c.closed = true
	cb := c.closeBridge
	c.closeBridge = nil
	c.mu.Unlock()
	// Synchronously release the 6 local 127.0.0.1 sockets BEFORE returning (#14).
	if cb != nil {
		cb()
	}
	c.session.Close()
}

// RelayClient connects to an Audesk VPS UDP relay with mutually pinned QUIC.
type RelayClient struct {
	session     *transport.RelaySession
	mu          sync.Mutex
	closeBridge func()
	closed      bool
}

func NewRelayClient() (*RelayClient, error) {
	session, err := transport.NewRelaySession()
	if err != nil {
		return nil, err
	}
	return &RelayClient{session: session}, nil
}

func (r *RelayClient) Fingerprint() string {
	return r.session.Fingerprint()
}

func (r *RelayClient) Connect(relayAddr, sessionIDHex, tokenHex, hostFingerprint string, timeoutMillis int) (string, error) {
	if timeoutMillis < 1 || timeoutMillis > 15000 {
		return "", errors.New("invalid relay connection timeout")
	}
	secure, err := r.session.Connect(
		relayAddr,
		sessionIDHex,
		tokenHex,
		hostFingerprint,
		protocol.RelayRoleClient,
		time.Duration(timeoutMillis)*time.Millisecond,
	)
	if err != nil {
		// Android obtains a new ticket for each route attempt.
		r.session.Close()
		return "", err
	}
	if err = transport.WaitDatagram(secure); err != nil {
		r.session.Close()
		return "", err
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return "", errors.New("relay client closed")
	}
	r.closeBridge, err = transport.ServeClientWithCloser(secure)
	r.mu.Unlock()
	if err != nil {
		r.session.Close()
		return "", err
	}
	return r.session.SelectedPath(), nil
}

func (r *RelayClient) OuterTotalBytes() int64 {
	stats := r.session.OuterTraffic()
	return stats.RxBytes + stats.TxBytes
}

func (r *RelayClient) Close() {
	r.mu.Lock()
	r.closed = true
	cb := r.closeBridge
	r.closeBridge = nil
	r.mu.Unlock()
	if cb != nil {
		cb()
	}
	r.session.Close()
}
