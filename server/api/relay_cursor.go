package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"audesk/protocol"
)

const (
	relayCursorMaxHosts          = 32
	relayCursorMaxIntentsPerHost = 2
	relayCursorMaxGlobalWaiters  = 64
	relayCursorShortConcurrency  = 16
	relayCursorPollWait          = 8 * time.Second
	relayCursorStreamTTL         = 15 * time.Second
	relayCursorSubTTL            = 16 * time.Second
	relayCursorProducerTTL       = 6 * time.Second
	relayCursorReplayEntries     = 12288
	relayCursorReplayTTL         = 2*protocol.TimeWindowSeconds + 1
)

type relayCursorIntent struct {
	intentID        string
	clientFP        string
	streamID        string
	route           string
	streamExpiresAt time.Time
	subExpiresAt    time.Time
	pollActive      bool
	granted         bool
	grantExpiresAt  time.Time
	hostSessionID   string
	sourceEpoch     string
	minDeliverySeq  uint64
	waitCancel      chan struct{}
}

type relayCursorHost struct {
	intents           map[string]*relayCursorIntent // keyed by clientFP
	producerID        string
	lastOpSeq         uint64
	producerExpiresAt time.Time
	inFlightProducer  bool
	snapshot          *protocol.CursorSnapshot
	snapshotExpiresAt time.Time
	deliverySeq       uint64
	changed           chan struct{}
}

func newRelayCursorHost() *relayCursorHost {
	return &relayCursorHost{
		intents: make(map[string]*relayCursorIntent, relayCursorMaxIntentsPerHost),
		changed: make(chan struct{}),
	}
}

func (h *relayCursorHost) notifyLocked() {
	close(h.changed)
	h.changed = make(chan struct{})
}

func (h *relayCursorHost) clearProducerLocked() {
	h.producerID = ""
	h.lastOpSeq = 0
	h.producerExpiresAt = time.Time{}
	h.snapshot = nil
	h.snapshotExpiresAt = time.Time{}
}

type relayCursorDirectory struct {
	mu              sync.Mutex
	serverEpoch     string
	pollWait        time.Duration
	hosts           map[string]*relayCursorHost
	activeWaiters   int
	shortSem        chan struct{}
	ipLimit         *ipRateLimiter
	subLimit        *ipRateLimiter
	prodLimit       *ipRateLimiter
	globalPollLimit *ipRateLimiter
	globalProdLimit *ipRateLimiter
	replay          *protocol.ReplayCache
}

func newRelayCursorDirectory() *relayCursorDirectory {
	epoch, err := protocol.RandomHex(8)
	if err != nil {
		epoch = strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return &relayCursorDirectory{
		serverEpoch:     epoch,
		pollWait:        relayCursorPollWait,
		hosts:           make(map[string]*relayCursorHost),
		shortSem:        make(chan struct{}, relayCursorShortConcurrency),
		ipLimit:         newIPRateLimiter(32, time.Second, 4096),
		subLimit:        newIPRateLimiter(8, time.Second, 256),
		prodLimit:       newIPRateLimiter(20, time.Second, 128),
		globalPollLimit: newIPRateLimiter(80, time.Second, 1),
		globalProdLimit: newIPRateLimiter(80, time.Second, 1),
		replay:          protocol.NewReplayCache(relayCursorReplayEntries, relayCursorReplayTTL),
	}
}

func (d *relayCursorDirectory) acquireShort() bool {
	select {
	case d.shortSem <- struct{}{}:
		return true
	default:
		return false
	}
}

func (d *relayCursorDirectory) releaseShort() {
	<-d.shortSem
}

func (d *relayCursorDirectory) expireLocked(now time.Time) {
	for hostID, h := range d.hosts {
		changed := false
		grantedCount := 0
		for fp, intent := range h.intents {
			streamDead := !intent.streamExpiresAt.After(now)
			subDead := intent.pollActive && !intent.subExpiresAt.After(now)
			if streamDead || subDead {
				if intent.waitCancel != nil {
					close(intent.waitCancel)
					intent.waitCancel = nil
				}
				delete(h.intents, fp)
				changed = true
				continue
			}
			if intent.granted && !intent.grantExpiresAt.After(now) {
				intent.granted = false
				intent.hostSessionID = ""
				intent.grantExpiresAt = time.Time{}
				changed = true
			}
			if intent.granted {
				grantedCount++
			}
		}
		if h.snapshot != nil && !h.snapshotExpiresAt.After(now) {
			h.snapshot = nil
			h.snapshotExpiresAt = time.Time{}
			changed = true
		}
		if grantedCount == 0 || (h.producerID != "" && !h.producerExpiresAt.After(now)) {
			if h.producerID != "" || h.snapshot != nil {
				h.clearProducerLocked()
				changed = true
			}
			for _, intent := range h.intents {
				if intent.granted {
					intent.granted = false
					intent.hostSessionID = ""
					intent.grantExpiresAt = time.Time{}
					changed = true
				}
			}
		}
		if changed {
			h.notifyLocked()
		}
		if len(h.intents) == 0 && !h.inFlightProducer && h.producerID == "" && h.snapshot == nil {
			delete(d.hosts, hostID)
		}
	}
}

func (d *relayCursorDirectory) Sweep(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.expireLocked(now)
}

func (d *relayCursorDirectory) RecordStreamReport(hostID, clientFP, route, streamID string, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.expireLocked(now)

	h := d.hosts[hostID]
	if streamID == "" || !protocol.IsRelayRoute(route) {
		if h == nil {
			return
		}
		if existing, ok := h.intents[clientFP]; ok {
			if existing.waitCancel != nil {
				close(existing.waitCancel)
				existing.waitCancel = nil
			}
			delete(h.intents, clientFP)
			d.clearIfNoGrantsLocked(h)
			h.notifyLocked()
			if len(h.intents) == 0 && !h.inFlightProducer && h.producerID == "" && h.snapshot == nil {
				delete(d.hosts, hostID)
			}
		}
		return
	}

	if h == nil {
		if len(d.hosts) >= relayCursorMaxHosts {
			return
		}
		h = newRelayCursorHost()
		d.hosts[hostID] = h
	}
	existing := h.intents[clientFP]
	if existing != nil && existing.streamID == streamID && existing.route == route {
		existing.streamExpiresAt = now.Add(relayCursorStreamTTL)
		return
	}
	if existing == nil && len(h.intents) >= relayCursorMaxIntentsPerHost {
		return
	}
	if existing != nil && existing.waitCancel != nil {
		close(existing.waitCancel)
		existing.waitCancel = nil
	}
	intentID, err := protocol.RandomHex(8)
	if err != nil {
		return
	}
	h.intents[clientFP] = &relayCursorIntent{
		intentID:        intentID,
		clientFP:        clientFP,
		streamID:        streamID,
		route:           route,
		streamExpiresAt: now.Add(relayCursorStreamTTL),
	}
	d.clearIfNoGrantsLocked(h)
	h.notifyLocked()
}

func (d *relayCursorDirectory) clearIfNoGrantsLocked(h *relayCursorHost) {
	for _, intent := range h.intents {
		if intent.granted {
			return
		}
	}
	h.clearProducerLocked()
}

func (d *relayCursorDirectory) RevokeClient(hostID, clientFP string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.hosts[hostID]
	if h == nil {
		return
	}
	if intent, ok := h.intents[clientFP]; ok {
		if intent.waitCancel != nil {
			close(intent.waitCancel)
			intent.waitCancel = nil
		}
		delete(h.intents, clientFP)
		d.clearIfNoGrantsLocked(h)
		h.notifyLocked()
		if len(h.intents) == 0 && !h.inFlightProducer && h.producerID == "" && h.snapshot == nil {
			delete(d.hosts, hostID)
		}
	}
}

func (d *relayCursorDirectory) RevokeHost(hostID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.hosts[hostID]
	if h == nil {
		return
	}
	for fp, intent := range h.intents {
		if intent.waitCancel != nil {
			close(intent.waitCancel)
			intent.waitCancel = nil
		}
		delete(h.intents, fp)
	}
	h.clearProducerLocked()
	h.notifyLocked()
	if !h.inFlightProducer {
		delete(d.hosts, hostID)
	}
}

func (d *relayCursorDirectory) PendingDemand(hostID string, now time.Time) *protocol.RelayCursorDemand {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.expireLocked(now)
	h := d.hosts[hostID]
	if h == nil {
		return nil
	}
	intents := d.collectIntentsLocked(h, now)
	if len(intents) == 0 {
		return nil
	}
	return &protocol.RelayCursorDemand{
		ServerEpoch: d.serverEpoch,
		Intents:     intents,
	}
}

func (d *relayCursorDirectory) collectIntentsLocked(h *relayCursorHost, now time.Time) []protocol.RelayCursorIntent {
	out := make([]protocol.RelayCursorIntent, 0, len(h.intents))
	for _, intent := range h.intents {
		if !intent.pollActive || !intent.streamExpiresAt.After(now) || !intent.subExpiresAt.After(now) {
			continue
		}
		expiry := intent.streamExpiresAt
		if intent.subExpiresAt.Before(expiry) {
			expiry = intent.subExpiresAt
		}
		remMS := expiry.Sub(now).Milliseconds()
		if remMS <= 0 {
			continue
		}
		out = append(out, protocol.RelayCursorIntent{
			IntentID:         intent.intentID,
			ClientCertSHA256: intent.clientFP,
			StreamID:         intent.streamID,
			Route:            intent.route,
			RemainingMS:      remMS,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].IntentID < out[j].IntentID })
	if len(out) > relayCursorMaxIntentsPerHost {
		out = out[:relayCursorMaxIntentsPerHost]
	}
	return out
}

func (s *Server) RunRelayCursorSweeper(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.relayCursor.Sweep(s.nowFunc())
		}
	}
}

func writeRateLimited(w http.ResponseWriter, retryAfterSec int, msg string) {
	if retryAfterSec <= 0 {
		retryAfterSec = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(retryAfterSec))
	writeError(w, http.StatusTooManyRequests, msg)
}

func readBoundedBody(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	limited := http.MaxBytesReader(w, r.Body, maxBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, errors.New("request body unreadable or too large")
	}
	return body, nil
}

func (s *Server) authRelayCursorClient(w http.ResponseWriter, r *http.Request, now time.Time) (string, string, []byte, bool) {
	hostID := r.PathValue("hostId")
	if !protocol.IsHexID(hostID, 16) {
		writeError(w, http.StatusUnauthorized, "invalid host id")
		return "", "", nil, false
	}
	clientFP, err := protocol.NormalizeFingerprint(r.Header.Get(protocol.HeaderClient))
	if err != nil {
		writeError(w, http.StatusUnauthorized, "missing or invalid client header")
		return "", "", nil, false
	}
	ts := r.Header.Get(protocol.HeaderTime)
	nonce := r.Header.Get(protocol.HeaderNonce)
	sig := r.Header.Get(protocol.HeaderSignature)
	if err := protocol.ParseAndCheckTimestamp(ts, now); err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return "", "", nil, false
	}
	body, err := readBoundedBody(w, r, protocol.RelayCursorMaxBodyBytes)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return "", "", nil, false
	}
	cert, ok := s.store.GetAuthorizedClientCertReadOnly(hostID, clientFP)
	if !ok {
		writeError(w, http.StatusUnauthorized, "client authorization not found")
		return "", "", nil, false
	}
	if err := protocol.VerifyRequest(cert, r.Method, r.URL.Path, ts, nonce, sig, body); err != nil {
		writeError(w, http.StatusUnauthorized, "invalid client signature")
		return "", "", nil, false
	}
	switch s.relayCursor.replay.CheckAndMarkForOwner(clientFP, hostID+":"+clientFP+":"+nonce, now) {
	case protocol.ReplayDuplicate:
		writeError(w, http.StatusUnauthorized, "replayed request nonce")
		return "", "", nil, false
	case protocol.ReplayCapacityFull:
		writeRateLimited(w, 5, "cursor replay protection capacity reached")
		return "", "", nil, false
	}
	if !s.relayCursor.subLimit.Allow(hostID+":"+clientFP, now) {
		writeRateLimited(w, 1, "cursor subscriber rate limit exceeded")
		return "", "", nil, false
	}
	return hostID, clientFP, body, true
}

func (s *Server) handleRelayCursorPoll(w http.ResponseWriter, r *http.Request) {
	d := s.relayCursor
	now := s.nowFunc()
	if !d.acquireShort() {
		writeRateLimited(w, 1, "cursor control plane busy")
		return
	}
	shortHeld := true
	releaseShort := func() {
		if shortHeld {
			shortHeld = false
			d.releaseShort()
		}
	}
	defer releaseShort()

	if !d.ipLimit.Allow(s.clientIP(r), now) || !d.globalPollLimit.Allow("global", now) {
		writeRateLimited(w, 1, "cursor rate limit exceeded")
		return
	}
	hostID, clientFP, body, ok := s.authRelayCursorClient(w, r, now)
	if !ok {
		return
	}
	var req protocol.RelayCursorPollRequest
	if decodeStrictJSON(body, &req) != nil || !protocol.IsRelayCursorID(req.StreamID) || len(req.After) > 64 {
		writeError(w, http.StatusBadRequest, "invalid cursor poll payload")
		return
	}
	// Release short-processing slot before entering any bounded long-poll wait.
	releaseShort()

	waitBudget := d.pollWait
	deadline := s.nowFunc().Add(waitBudget)
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	var myCancel chan struct{}
	var waitHost *relayCursorHost
	var waitIntent *relayCursorIntent
	registeredWaiter := false
	cleanupWaiter := func() {
		if !registeredWaiter {
			return
		}
		registeredWaiter = false
		d.mu.Lock()
		d.activeWaiters--
		if waitIntent != nil && waitIntent.waitCancel == myCancel {
			waitIntent.waitCancel = nil
		}
		d.mu.Unlock()
	}
	defer cleanupWaiter()

	for {
		now = s.nowFunc()
		if !s.store.HasAuthorizedClient(hostID, clientFP) {
			cleanupWaiter()
			writeError(w, http.StatusUnauthorized, "client authorization revoked")
			return
		}

		d.mu.Lock()
		d.expireLocked(now)
		h := d.hosts[hostID]
		var intent *relayCursorIntent
		if h != nil {
			intent = h.intents[clientFP]
		}
		if intent == nil || intent.streamID != req.StreamID || !intent.streamExpiresAt.After(now) {
			d.mu.Unlock()
			cleanupWaiter()
			writeJSON(w, http.StatusOK, protocol.RelayCursorPollResponse{
				State: protocol.RelayCursorStateUnavailable,
			})
			return
		}
		// Refresh subscription lease on active poll.
		if !intent.pollActive {
			intent.pollActive = true
			h.notifyLocked()
		}
		intent.subExpiresAt = now.Add(relayCursorSubTTL)

		// Decide whether there is an immediate response to commit or we should wait.
		if intent.granted && intent.grantExpiresAt.After(now) &&
			h.snapshot != nil && h.snapshotExpiresAt.After(now) &&
			h.deliverySeq >= intent.minDeliverySeq {
			cursor := fmt.Sprintf("a:%s:%s:%d", d.serverEpoch, intent.sourceEpoch, h.deliverySeq)
			if req.After != cursor {
				snapCopy := *h.snapshot
				sourceEpoch := intent.sourceEpoch
				d.mu.Unlock()
				cleanupWaiter()
				if !s.store.HasAuthorizedClient(hostID, clientFP) {
					writeError(w, http.StatusUnauthorized, "client authorization revoked")
					return
				}
				wireSnap, err := protocol.RelayCursorSnapshotFrom(snapCopy)
				if err != nil {
					writeJSON(w, http.StatusOK, protocol.RelayCursorPollResponse{
						State: protocol.RelayCursorStateUnavailable,
					})
					return
				}
				writeJSON(w, http.StatusOK, protocol.RelayCursorPollResponse{
					State:       protocol.RelayCursorStateActive,
					After:       cursor,
					SourceEpoch: sourceEpoch,
					Snapshot:    &wireSnap,
				})
				return
			}
		} else {
			pendingCursor := fmt.Sprintf("p:%s:%s", d.serverEpoch, intent.intentID)
			if req.After != pendingCursor {
				d.mu.Unlock()
				cleanupWaiter()
				writeJSON(w, http.StatusOK, protocol.RelayCursorPollResponse{
					State: protocol.RelayCursorStatePending,
					After: pendingCursor,
				})
				return
			}
		}

		remaining := deadline.Sub(now)
		if remaining <= 0 {
			d.mu.Unlock()
			cleanupWaiter()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !registeredWaiter {
			if intent.waitCancel != nil {
				close(intent.waitCancel)
				intent.waitCancel = nil
			}
			if d.activeWaiters >= relayCursorMaxGlobalWaiters {
				d.mu.Unlock()
				writeRateLimited(w, 1, "cursor waiter capacity reached")
				return
			}
			myCancel = make(chan struct{})
			intent.waitCancel = myCancel
			waitHost = h
			waitIntent = intent
			d.activeWaiters++
			registeredWaiter = true
		} else if waitHost != h || waitIntent != intent {
			// Intent was replaced under our feet; drop out cleanly.
			d.mu.Unlock()
			cleanupWaiter()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		changed := h.changed
		d.mu.Unlock()

		if timer == nil {
			timer = time.NewTimer(remaining)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(remaining)
		}

		select {
		case <-r.Context().Done():
			return
		case <-myCancel:
			cleanupWaiter()
			if !s.store.HasAuthorizedClient(hostID, clientFP) {
				writeError(w, http.StatusUnauthorized, "client authorization revoked")
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		case <-timer.C:
			cleanupWaiter()
			w.WriteHeader(http.StatusNoContent)
			return
		case <-changed:
		}
	}
}

func (s *Server) handleRelayCursorProducer(w http.ResponseWriter, r *http.Request) {
	d := s.relayCursor
	now := s.nowFunc()
	if !d.acquireShort() {
		writeRateLimited(w, 1, "cursor control plane busy")
		return
	}
	defer d.releaseShort()

	if !d.ipLimit.Allow(s.clientIP(r), now) || !d.globalProdLimit.Allow("global", now) {
		writeRateLimited(w, 1, "cursor producer rate limit exceeded")
		return
	}
	hostID := r.PathValue("hostId")
	token := bearerToken(r)
	if !s.store.VerifyHostTokenReadOnly(hostID, token) {
		writeError(w, http.StatusUnauthorized, "unauthorized host")
		return
	}
	if !d.prodLimit.Allow(hostID, now) {
		writeRateLimited(w, 1, "host cursor rate limit exceeded")
		return
	}
	body, err := readBoundedBody(w, r, protocol.RelayCursorMaxBodyBytes)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var req protocol.RelayCursorProducerRequest
	if decodeStrictJSON(body, &req) != nil ||
		!protocol.IsRelayCursorID(req.ProducerID) ||
		req.OpSeq == 0 ||
		len(req.Grants) > relayCursorMaxIntentsPerHost {
		writeError(w, http.StatusBadRequest, "invalid cursor producer payload")
		return
	}

	grantByIntent := make(map[string]string, len(req.Grants))
	for _, g := range req.Grants {
		if !protocol.IsHexID(g.IntentID, 16) {
			writeError(w, http.StatusBadRequest, "invalid intent_id in grant")
			return
		}
		cleanSess, err := protocol.SanitizeLabel(g.HostSessionID, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid host_session_id in grant")
			return
		}
		if _, dup := grantByIntent[g.IntentID]; dup {
			writeError(w, http.StatusBadRequest, "duplicate intent_id in grants")
			return
		}
		grantByIntent[g.IntentID] = cleanSess
	}

	var parsedSnap *protocol.CursorSnapshot
	if req.Snapshot != nil {
		snap, err := req.Snapshot.ToCursorSnapshot()
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid cursor snapshot")
			return
		}
		parsedSnap = &snap
	}

	// Re-verify host token under hostMu.RLock (same lock order as rotate/delete: hostMu -> d.mu)
	// so an in-flight old-token producer can never read post-rotation intents or mutate state.
	s.hostMu.RLock()
	if !s.store.VerifyHostTokenReadOnly(hostID, token) {
		s.hostMu.RUnlock()
		writeError(w, http.StatusUnauthorized, "unauthorized host")
		return
	}
	now = s.nowFunc()
	d.mu.Lock()
	d.expireLocked(now)
	h := d.hosts[hostID]
	if h != nil && h.inFlightProducer {
		d.mu.Unlock()
		s.hostMu.RUnlock()
		writeRateLimited(w, 1, "concurrent cursor producer request")
		return
	}
	if req.ServerEpoch != d.serverEpoch {
		var intents []protocol.RelayCursorIntent
		if h != nil {
			intents = d.collectIntentsLocked(h, now)
		}
		epoch := d.serverEpoch
		d.mu.Unlock()
		s.hostMu.RUnlock()
		writeJSON(w, http.StatusConflict, protocol.RelayCursorProducerResponse{
			ServerEpoch: epoch,
			LeaseMS:     0,
			Intents:     intents,
		})
		return
	}
	if h == nil {
		epoch := d.serverEpoch
		d.mu.Unlock()
		s.hostMu.RUnlock()
		writeJSON(w, http.StatusOK, protocol.RelayCursorProducerResponse{
			ServerEpoch: epoch,
			LeaseMS:     0,
		})
		return
	}
	h.inFlightProducer = true
	defer func() {
		d.mu.Lock()
		h.inFlightProducer = false
		if len(h.intents) == 0 && h.producerID == "" && h.snapshot == nil {
			delete(d.hosts, hostID)
		}
		d.mu.Unlock()
	}()

	// Enforce single producer per host & monotonic op_seq.
	producerChanged := false
	if h.producerID != "" && h.producerExpiresAt.After(now) {
		if h.producerID != req.ProducerID {
			intents := d.collectIntentsLocked(h, now)
			epoch := d.serverEpoch
			d.mu.Unlock()
			s.hostMu.RUnlock()
			writeJSON(w, http.StatusConflict, protocol.RelayCursorProducerResponse{
				ServerEpoch: epoch,
				LeaseMS:     0,
				Intents:     intents,
			})
			return
		}
		if req.OpSeq <= h.lastOpSeq {
			intents := d.collectIntentsLocked(h, now)
			epoch := d.serverEpoch
			d.mu.Unlock()
			s.hostMu.RUnlock()
			writeJSON(w, http.StatusConflict, protocol.RelayCursorProducerResponse{
				ServerEpoch: epoch,
				LeaseMS:     0,
				Intents:     intents,
			})
			return
		}
	} else if len(grantByIntent) > 0 {
		producerChanged = true
		h.snapshot = nil
		h.snapshotExpiresAt = time.Time{}
	}

	// Validate snapshot monotonicity atomically BEFORE mutating grants or producer state.
	snapshotNewer := false
	if parsedSnap != nil && !producerChanged && h.snapshot != nil && h.snapshotExpiresAt.After(now) && len(grantByIntent) > 0 {
		cur := *h.snapshot
		switch {
		case parsedSnap.NewerThan(cur):
			snapshotNewer = true
		case parsedSnap.Generation == cur.Generation && parsedSnap.Seq == cur.Seq:
			if parsedSnap.CursorState != cur.CursorState {
				intents := d.collectIntentsLocked(h, now)
				epoch := d.serverEpoch
				d.mu.Unlock()
				s.hostMu.RUnlock()
				writeJSON(w, http.StatusConflict, protocol.RelayCursorProducerResponse{
					ServerEpoch: epoch,
					LeaseMS:     0,
					Intents:     intents,
				})
				return
			}
		default:
			intents := d.collectIntentsLocked(h, now)
			epoch := d.serverEpoch
			d.mu.Unlock()
			s.hostMu.RUnlock()
			writeJSON(w, http.StatusConflict, protocol.RelayCursorProducerResponse{
				ServerEpoch: epoch,
				LeaseMS:     0,
				Intents:     intents,
			})
			return
		}
	}

	var maxGrantExpiry time.Time
	grantedCount := 0
	newlyGranted := 0
	changed := false

	for _, intent := range h.intents {
		if !intent.pollActive || !intent.streamExpiresAt.After(now) || !intent.subExpiresAt.After(now) {
			continue
		}
		hostSessID, wantGrant := grantByIntent[intent.intentID]
		if !wantGrant {
			if intent.granted {
				intent.granted = false
				intent.hostSessionID = ""
				intent.grantExpiresAt = time.Time{}
				changed = true
			}
			continue
		}
		subDeadline := intent.streamExpiresAt
		if intent.subExpiresAt.Before(subDeadline) {
			subDeadline = intent.subExpiresAt
		}
		grantDeadline := now.Add(relayCursorProducerTTL)
		if subDeadline.Before(grantDeadline) {
			grantDeadline = subDeadline
		}
		if !grantDeadline.After(now) {
			continue
		}
		needNewEpoch := !intent.granted || producerChanged || intent.hostSessionID != hostSessID || intent.sourceEpoch == ""
		intent.granted = true
		intent.hostSessionID = hostSessID
		intent.grantExpiresAt = grantDeadline
		if needNewEpoch {
			if ep, err := protocol.RandomHex(8); err == nil {
				intent.sourceEpoch = ep
			} else {
				intent.sourceEpoch = strconv.FormatInt(now.UnixNano(), 16)
			}
			intent.minDeliverySeq = h.deliverySeq + 1
			newlyGranted++
			changed = true
		}
		grantedCount++
		if grantDeadline.After(maxGrantExpiry) {
			maxGrantExpiry = grantDeadline
		}
	}

	if grantedCount == 0 {
		if h.producerID != "" || h.snapshot != nil {
			h.clearProducerLocked()
			changed = true
		}
		if changed {
			h.notifyLocked()
		}
		intents := d.collectIntentsLocked(h, now)
		epoch := d.serverEpoch
		d.mu.Unlock()
		s.hostMu.RUnlock()
		writeJSON(w, http.StatusOK, protocol.RelayCursorProducerResponse{
			ServerEpoch: epoch,
			LeaseMS:     0,
			Intents:     intents,
		})
		return
	}

	if parsedSnap != nil {
		if producerChanged || h.snapshot == nil || !h.snapshotExpiresAt.After(now) || snapshotNewer {
			snapCopy := *parsedSnap
			h.snapshot = &snapCopy
			h.snapshotExpiresAt = maxGrantExpiry
			h.deliverySeq++
			changed = true
		} else {
			// Idempotent snapshot refresh at the same (generation, seq) and state.
			h.snapshotExpiresAt = maxGrantExpiry
			if newlyGranted > 0 {
				// Deliver this confirmed post-grant snapshot to newly granted intents.
				h.deliverySeq++
				changed = true
			}
		}
	} else if h.snapshot != nil && h.snapshotExpiresAt.After(now) && !producerChanged {
		h.snapshotExpiresAt = maxGrantExpiry
	}

	h.producerID = req.ProducerID
	h.lastOpSeq = req.OpSeq
	h.producerExpiresAt = maxGrantExpiry

	if changed {
		h.notifyLocked()
	}
	leaseMS := maxGrantExpiry.Sub(now).Milliseconds()
	if leaseMS < 0 {
		leaseMS = 0
	}
	intents := d.collectIntentsLocked(h, now)
	epoch := d.serverEpoch
	d.mu.Unlock()
	s.hostMu.RUnlock()

	writeJSON(w, http.StatusOK, protocol.RelayCursorProducerResponse{
		ServerEpoch: epoch,
		LeaseMS:     leaseMS,
		Intents:     intents,
	})
}
