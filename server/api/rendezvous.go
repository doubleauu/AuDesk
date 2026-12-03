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
	rendezvousGCInterval = 20 * time.Second
	revocationRetention  = 5 * time.Minute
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
	terminalStatus   string // "", "answered", "busy", "cancelled", "expired"
	deadline         time.Time
	claimed          bool
	doneCh           chan struct{}
}

type hostEvent struct {
	seq       uint64
	clientFP  string
	sessionID string
	expiresAt time.Time
}

type hostMailbox struct {
	notify  chan struct{}
	waiters int
	queue   []*signalingSession
	events  []hostEvent
}

type Rendezvous struct {
	mu        sync.Mutex
	lan       map[string]lanEntry
	mailboxes map[string]*hostMailbox
	sessions  map[string]*signalingSession
	onRelease func(relaySessionID string)
	nowFunc   func() time.Time
	closed    chan struct{}
	closeOnce sync.Once
	eventSeq  uint64
}

func NewRendezvous(onRelease func(relaySessionID string)) *Rendezvous {
	r := &Rendezvous{
		lan:       make(map[string]lanEntry),
		mailboxes: make(map[string]*hostMailbox),
		sessions:  make(map[string]*signalingSession),
		onRelease: onRelease,
		nowFunc:   time.Now,
		closed:    make(chan struct{}),
		eventSeq:  uint64(time.Now().UnixNano()),
	}
	go r.gcLoop()
	return r
}

func (r *Rendezvous) Close() {
	r.closeOnce.Do(func() {
		close(r.closed)
	})
}

func (r *Rendezvous) gcLoop() {
	ticker := time.NewTicker(rendezvousGCInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.closed:
			return
		case <-ticker.C:
			r.mu.Lock()
			r.pruneLocked(r.nowFunc())
			r.mu.Unlock()
		}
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
		doneCh:           make(chan struct{}),
	}

	var releaseID string
	r.mu.Lock()
	r.pruneLocked(now)
	mb := r.mailboxLocked(hostID)
	if len(mb.queue) >= maxSessionsPerHost {
		dropped := mb.queue[0]
		mb.queue = mb.queue[1:]
		if dropped.terminalStatus == "" {
			dropped.terminalStatus = "busy"
			close(dropped.doneCh)
		}
		if dropped.relayHostTicket != nil {
			releaseID = dropped.relayHostTicket.SessionID
		}
		// Retain dropped session record until deadline so WaitAnswer reports "busy" instead of "expired" (#30).
	}
	mb.queue = append(mb.queue, sess)
	r.sessions[id] = sess
	r.signalMailboxLocked(mb)
	r.mu.Unlock()

	if releaseID != "" && r.onRelease != nil {
		r.onRelease(releaseID)
	}
	return id, nil
}

// RevokeClient immediately cancels any pending sessions for clientFP, releases
// their relay allocations, and enqueues an acknowledged-delivery revocation event
// so the Host closes active ICE/Relay tunnels even if a single poll response drops (#07).
func (r *Rendezvous) RevokeClient(hostID, clientFP string) {
	var toRelease []string
	r.mu.Lock()
	now := r.nowFunc()
	for _, sess := range r.sessions {
		if sess.hostID == hostID && sess.clientCertSHA256 == clientFP {
			if sess.terminalStatus == "" {
				sess.terminalStatus = "cancelled"
				close(sess.doneCh)
			}
			if sess.relayHostTicket != nil {
				toRelease = append(toRelease, sess.relayHostTicket.SessionID)
			}
		}
	}
	mb := r.mailboxLocked(hostID)
	kept := mb.queue[:0]
	for _, s := range mb.queue {
		if s.clientCertSHA256 != clientFP {
			kept = append(kept, s)
		}
	}
	mb.queue = kept
	r.eventSeq++
	mb.events = append(mb.events, hostEvent{
		seq:       r.eventSeq,
		clientFP:  clientFP,
		expiresAt: now.Add(revocationRetention),
	})
	r.signalMailboxLocked(mb)
	r.mu.Unlock()

	if r.onRelease != nil {
		for _, rid := range toRelease {
			r.onRelease(rid)
		}
	}
}

// CancelSession releases an abandoned client's ticket even if the host already
// answered it. Only that session is affected.
func (r *Rendezvous) CancelSession(hostID, clientFP, sessionID string) bool {
	var relayID string
	r.mu.Lock()
	now := r.nowFunc()
	sess := r.sessions[sessionID]
	if sess == nil || sess.hostID != hostID || sess.clientCertSHA256 != clientFP || !sess.deadline.After(now) {
		r.mu.Unlock()
		return false
	}
	if sess.terminalStatus == "" || sess.terminalStatus == "answered" {
		if sess.terminalStatus == "" {
			close(sess.doneCh)
		}
		sess.terminalStatus = "cancelled"
		if sess.relayHostTicket != nil {
			relayID = sess.relayHostTicket.SessionID
		}
		if sess.claimed {
			mb := r.mailboxLocked(hostID)
			r.eventSeq++
			mb.events = append(mb.events, hostEvent{seq: r.eventSeq, sessionID: sessionID, expiresAt: sess.deadline})
			r.signalMailboxLocked(mb)
		}
	}
	r.mu.Unlock()
	if relayID != "" && r.onRelease != nil {
		r.onRelease(relayID)
	}
	return true
}

// WaitPending delivers queued offers and events. The host acknowledges events
// on its next poll so a lost response does not lose a cancellation or revocation.
func (r *Rendezvous) WaitPending(ctx context.Context, hostID string, timeout time.Duration, ackSeq uint64) protocol.PendingSessionResponse {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		r.mu.Lock()
		now := r.nowFunc()
		r.pruneLocked(now)
		mb := r.mailboxLocked(hostID)

		var response protocol.PendingSessionResponse
		keptEvents := mb.events[:0]
		for _, ev := range mb.events {
			if ev.seq <= ackSeq {
				continue
			}
			keptEvents = append(keptEvents, ev)
			if ev.sessionID != "" {
				response.CancelledSessions = append(response.CancelledSessions, ev.sessionID)
			} else {
				response.RevokedClients = append(response.RevokedClients, ev.clientFP)
			}
			response.RevokedSeq = ev.seq
		}
		mb.events = keptEvents

		for len(mb.queue) > 0 {
			sess := mb.queue[0]
			mb.queue = mb.queue[1:]
			if !sess.deadline.After(now) || sess.claimed || sess.terminalStatus != "" {
				continue
			}
			sess.claimed = true
			response.Pending = &protocol.PendingSession{
				ID:               sess.id,
				Mode:             sess.mode,
				ClientCertSHA256: sess.clientCertSHA256,
				ICEOffer:         sess.iceOffer,
				Relay:            sess.relayHostTicket,
			}
			break
		}
		if response.Pending != nil || response.RevokedSeq != 0 {
			r.mu.Unlock()
			return response
		}

		// Pin mailbox while waiting so pruneLocked can NEVER delete notifyCh out from under us (P0 fix!).
		mb.waiters++
		notifyCh := mb.notify
		r.mu.Unlock()

		var timedOut bool
		select {
		case <-waitCtx.Done():
			timedOut = true
		case <-notifyCh:
		}

		r.mu.Lock()
		mb.waiters--
		r.mu.Unlock()

		if timedOut {
			return protocol.PendingSessionResponse{}
		}
	}
}

func (r *Rendezvous) SubmitAnswer(hostID, sessionID string, req protocol.SessionAnswerRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.nowFunc()
	sess, ok := r.sessions[sessionID]
	if !ok || sess.hostID != hostID || !sess.deadline.After(now) || sess.terminalStatus != "" {
		return errors.New("session not found, expired, or already completed")
	}
	if sess.mode == protocol.SessionModeICE {
		if req.ICEAnswer == nil {
			return errors.New("missing ice_answer")
		}
		sess.iceAnswer = req.ICEAnswer
	} else {
		if req.RelayAnswer == nil {
			return errors.New("missing relay_answer")
		}
		sess.relayAnswer = req.RelayAnswer
	}
	sess.terminalStatus = "answered"
	close(sess.doneCh)
	return nil
}

func (r *Rendezvous) RejectSession(hostID, sessionID, reason string) error {
	if reason != "busy" && reason != "cancelled" {
		reason = "busy"
	}
	var releaseID string
	r.mu.Lock()
	sess, ok := r.sessions[sessionID]
	if !ok || sess.hostID != hostID || sess.terminalStatus != "" {
		r.mu.Unlock()
		return errors.New("session not found or already completed")
	}
	sess.terminalStatus = reason
	if sess.relayHostTicket != nil {
		releaseID = sess.relayHostTicket.SessionID
	}
	close(sess.doneCh)
	r.mu.Unlock()

	if releaseID != "" && r.onRelease != nil {
		r.onRelease(releaseID)
	}
	return nil
}

func (r *Rendezvous) WaitAnswer(ctx context.Context, hostID, clientCertSHA256, sessionID string, wait time.Duration) protocol.SessionStatusResponse {
	r.mu.Lock()
	now := r.nowFunc()
	sess, ok := r.sessions[sessionID]
	if !ok || sess.hostID != hostID || sess.clientCertSHA256 != clientCertSHA256 {
		r.mu.Unlock()
		return protocol.SessionStatusResponse{Status: "expired"}
	}
	if resp, done := sessionTerminalResponse(sess, now); done {
		r.mu.Unlock()
		return resp
	}
	ch := sess.doneCh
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
	if !ok {
		return protocol.SessionStatusResponse{Status: "expired"}
	}
	if resp, done := sessionTerminalResponse(sess, r.nowFunc()); done {
		return resp
	}
	return protocol.SessionStatusResponse{Status: "pending", Mode: sess.mode}
}

func sessionTerminalResponse(sess *signalingSession, now time.Time) (protocol.SessionStatusResponse, bool) {
	if sess.terminalStatus == "answered" {
		return protocol.SessionStatusResponse{
			Status:      "answered",
			Mode:        sess.mode,
			ICEAnswer:   sess.iceAnswer,
			RelayAnswer: sess.relayAnswer,
		}, true
	}
	if sess.terminalStatus != "" {
		return protocol.SessionStatusResponse{
			Status: sess.terminalStatus,
			Mode:   sess.mode,
		}, true
	}
	if !sess.deadline.After(now) {
		return protocol.SessionStatusResponse{Status: "expired", Mode: sess.mode}, true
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

func (r *Rendezvous) signalMailboxLocked(mb *hostMailbox) {
	select {
	case mb.notify <- struct{}{}:
	default:
	}
}

func (r *Rendezvous) pruneLocked(now time.Time) {
	for hostID, entry := range r.lan {
		if !entry.expiresAt.After(now) {
			delete(r.lan, hostID)
		}
	}
	for id, sess := range r.sessions {
		if !sess.deadline.After(now) {
			if sess.terminalStatus == "" {
				sess.terminalStatus = "expired"
				close(sess.doneCh)
				if sess.relayHostTicket != nil && r.onRelease != nil {
					go r.onRelease(sess.relayHostTicket.SessionID)
				}
			}
			delete(r.sessions, id)
		}
	}
	for hostID, mb := range r.mailboxes {
		kept := mb.queue[:0]
		for _, s := range mb.queue {
			if s.deadline.After(now) && s.terminalStatus == "" {
				kept = append(kept, s)
			}
		}
		mb.queue = kept

		keptEvents := mb.events[:0]
		for _, ev := range mb.events {
			if ev.expiresAt.After(now) {
				keptEvents = append(keptEvents, ev)
			}
		}
		mb.events = keptEvents

		// Never evict a mailbox while any Host goroutine is waiting on mb.notify!
		if mb.waiters == 0 && len(mb.queue) == 0 && len(mb.events) == 0 && len(mb.notify) == 0 {
			delete(r.mailboxes, hostID)
		}
	}
}
