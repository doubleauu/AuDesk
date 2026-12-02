package api

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"time"

	"audesk/protocol"
)

const (
	sessionOfferLifetime = 35 * time.Second
	maxSessionsPerHost   = 8
)

type lanEntry struct {
	ipv4      string
	prefix    int
	udpPort   int
	probeKey  string
	ipv6      string
	expiresAt time.Time
}

type signalingSession struct {
	id               string
	hostID           string
	clientCertSHA256 string
	mode             string
	iceOffer         *protocol.ICEDescription
	iceAnswer        *protocol.ICEDescription
	relayHostTicket  *protocol.RelayTicket
	relayAnswer      *protocol.RelayAnswer
	deadline         time.Time
	claimed          bool
	answeredCh       chan struct{}
}

type hostMailbox struct {
	notify chan struct{}
	queue  []*signalingSession
}

type Rendezvous struct {
	mu        sync.Mutex
	lan       map[string]lanEntry
	mailboxes map[string]*hostMailbox
	sessions  map[string]*signalingSession
	nowFunc   func() time.Time
}

func NewRendezvous() *Rendezvous {
	return &Rendezvous{
		lan:       make(map[string]lanEntry),
		mailboxes: make(map[string]*hostMailbox),
		sessions:  make(map[string]*signalingSession),
		nowFunc:   time.Now,
	}
}

func isRFC1918(addr netip.Addr) bool {
	if !addr.Is4() {
		return false
	}
	b := addr.As4()
	return b[0] == 10 || (b[0] == 172 && b[1] >= 16 && b[1] <= 31) || (b[0] == 192 && b[1] == 168)
}

func (r *Rendezvous) PublishLAN(hostID string, req protocol.LanRoutePublish) error {
	ip, err := netip.ParseAddr(req.IPv4)
	if err != nil || !isRFC1918(ip) {
		return errors.New("ipv4 must be a private RFC1918 address")
	}
	if req.Prefix < 8 || req.Prefix > 32 {
		return errors.New("prefix must be between 8 and 32")
	}
	if req.UDPPort < 1024 || req.UDPPort > 65535 {
		return errors.New("invalid udp_port")
	}
	if !protocol.IsBase64URL(req.ProbeKey, 32, 64) {
		return errors.New("invalid probe_key")
	}
	cleanV6 := ""
	if req.IPv6 != "" {
		v6, err := netip.ParseAddr(req.IPv6)
		if err != nil || !v6.Is6() || v6.IsLoopback() || v6.IsUnspecified() || v6.IsMulticast() {
			return errors.New("invalid ipv6 candidate")
		}
		cleanV6 = v6.String()
	}

	r.mu.Lock()
	r.lan[hostID] = lanEntry{
		ipv4:      ip.String(),
		prefix:    req.Prefix,
		udpPort:   req.UDPPort,
		probeKey:  req.ProbeKey,
		ipv6:      cleanV6,
		expiresAt: r.nowFunc().Add(protocol.DefaultLanTTLSecs * time.Second),
	}
	r.mu.Unlock()
	return nil
}

func (r *Rendezvous) GetLAN(hostID string) (lanEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.lan[hostID]
	if !ok {
		return lanEntry{}, false
	}
	if !entry.expiresAt.After(r.nowFunc()) {
		delete(r.lan, hostID)
		return lanEntry{}, false
	}
	return entry, true
}

func (r *Rendezvous) EnqueueSession(
	hostID string,
	clientCertSHA256 string,
	mode string,
	iceOffer *protocol.ICEDescription,
	relayHostTicket *protocol.RelayTicket,
) (string, error) {
	id, err := protocol.RandomHex(16)
	if err != nil {
		return "", err
	}
	now := r.nowFunc()
	sess := &signalingSession{
		id:               id,
		hostID:           hostID,
		clientCertSHA256: clientCertSHA256,
		mode:             mode,
		iceOffer:         iceOffer,
		relayHostTicket:  relayHostTicket,
		deadline:         now.Add(sessionOfferLifetime),
		answeredCh:       make(chan struct{}),
	}

	r.mu.Lock()
	r.pruneLocked(now)
	mb := r.mailboxLocked(hostID)
	if len(mb.queue) >= maxSessionsPerHost {
		// Drop oldest pending item to keep fresh client attempts responsive.
		dropped := mb.queue[0]
		mb.queue = mb.queue[1:]
		delete(r.sessions, dropped.id)
	}
	mb.queue = append(mb.queue, sess)
	r.sessions[id] = sess
	select {
	case mb.notify <- struct{}{}:
	default:
	}
	r.mu.Unlock()
	return id, nil
}

func (r *Rendezvous) WaitPending(ctx context.Context, hostID string, timeout time.Duration) *protocol.PendingSession {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		r.mu.Lock()
		now := r.nowFunc()
		r.pruneLocked(now)
		mb := r.mailboxLocked(hostID)
		for len(mb.queue) > 0 {
			sess := mb.queue[0]
			mb.queue = mb.queue[1:]
			if !sess.deadline.After(now) || sess.claimed {
				continue
			}
			sess.claimed = true
			out := &protocol.PendingSession{
				ID:               sess.id,
				Mode:             sess.mode,
				ClientCertSHA256: sess.clientCertSHA256,
				ICEOffer:         sess.iceOffer,
				Relay:            sess.relayHostTicket,
			}
			r.mu.Unlock()
			return out
		}
		notifyCh := mb.notify
		r.mu.Unlock()

		select {
		case <-waitCtx.Done():
			return nil
		case <-notifyCh:
		}
	}
}

func (r *Rendezvous) SubmitAnswer(hostID, sessionID string, req protocol.SessionAnswerRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.nowFunc()
	sess, ok := r.sessions[sessionID]
	if !ok || sess.hostID != hostID || !sess.deadline.After(now) {
		return errors.New("session not found or expired")
	}
	if sess.mode == protocol.SessionModeICE {
		if req.ICEAnswer == nil {
			return errors.New("missing ice_answer")
		}
		if sess.iceAnswer != nil {
			return errors.New("session already answered")
		}
		sess.iceAnswer = req.ICEAnswer
	} else {
		if req.RelayAnswer == nil {
			return errors.New("missing relay_answer")
		}
		if sess.relayAnswer != nil {
			return errors.New("session already answered")
		}
		sess.relayAnswer = req.RelayAnswer
	}
	close(sess.answeredCh)
	return nil
}

func (r *Rendezvous) WaitAnswer(ctx context.Context, hostID, clientCertSHA256, sessionID string, wait time.Duration) protocol.SessionStatusResponse {
	r.mu.Lock()
	now := r.nowFunc()
	sess, ok := r.sessions[sessionID]
	if !ok || sess.hostID != hostID || sess.clientCertSHA256 != clientCertSHA256 || !sess.deadline.After(now) {
		r.mu.Unlock()
		return protocol.SessionStatusResponse{Status: "expired"}
	}
	if resp, ready := sessionAnsweredResponse(sess); ready {
		r.mu.Unlock()
		return resp
	}
	ch := sess.answeredCh
	mode := sess.mode
	r.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return protocol.SessionStatusResponse{Status: "pending", Mode: mode}
	case <-timer.C:
	case <-ch:
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	sess, ok = r.sessions[sessionID]
	if !ok || !sess.deadline.After(r.nowFunc()) {
		return protocol.SessionStatusResponse{Status: "expired"}
	}
	if resp, ready := sessionAnsweredResponse(sess); ready {
		return resp
	}
	return protocol.SessionStatusResponse{Status: "pending", Mode: sess.mode}
}

func sessionAnsweredResponse(sess *signalingSession) (protocol.SessionStatusResponse, bool) {
	if sess.mode == protocol.SessionModeICE && sess.iceAnswer != nil {
		return protocol.SessionStatusResponse{
			Status:    "answered",
			Mode:      sess.mode,
			ICEAnswer: sess.iceAnswer,
		}, true
	}
	if sess.mode == protocol.SessionModeRelay && sess.relayAnswer != nil {
		return protocol.SessionStatusResponse{
			Status:      "answered",
			Mode:        sess.mode,
			RelayAnswer: sess.relayAnswer,
		}, true
	}
	return protocol.SessionStatusResponse{}, false
}

func (r *Rendezvous) mailboxLocked(hostID string) *hostMailbox {
	mb, ok := r.mailboxes[hostID]
	if !ok {
		mb = &hostMailbox{notify: make(chan struct{}, 1)}
		r.mailboxes[hostID] = mb
	}
	return mb
}

func (r *Rendezvous) pruneLocked(now time.Time) {
	for id, sess := range r.sessions {
		if !sess.deadline.After(now) {
			delete(r.sessions, id)
		}
	}
}
