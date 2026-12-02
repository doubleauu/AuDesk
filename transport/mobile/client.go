// Package mobile provides narrow gomobile bindings used by Artemis AU for
// both direct ICE P2P and single-port UDP Relay connections.
package mobile

import (
	"encoding/json"
	"errors"
	"time"

	"audesk/protocol"
	"audesk/transport"
)

type Client struct {
	session *transport.ICESession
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
	if err = transport.ServeClient(secure); err != nil {
		c.session.Close()
		return "", err
	}
	if path := c.session.SelectedPath(); path != "" {
		return path, nil
	}
	c.session.Close()
	return "", errors.New("selected ICE path is no longer available")
}

func (c *Client) Close() { c.session.Close() }

// RelayClient connects to an Audesk VPS UDP relay with mutually pinned QUIC.
type RelayClient struct {
	session *transport.RelaySession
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
		r.session.Close()
		return "", err
	}
	if err = transport.WaitDatagram(secure); err != nil {
		r.session.Close()
		return "", err
	}
	if err = transport.ServeClient(secure); err != nil {
		r.session.Close()
		return "", err
	}
	return r.session.SelectedPath(), nil
}

func (r *RelayClient) Close() { r.session.Close() }
