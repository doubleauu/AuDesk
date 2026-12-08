package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"audesk/protocol"
)

const (
	defaultRelayCursorMinInterval   = 50 * time.Millisecond
	defaultRelayCursorKeepalive     = 2 * time.Second
	defaultRelayCursorActivePoll    = 2 * time.Second
	defaultLocalStreamProbeCacheTTL = 500 * time.Millisecond
)

// RelaySessionCheck identifies a client intent requesting relay cursor sync.
type RelaySessionCheck struct {
	ClientCertSHA256 string
	Route            string
	StreamID         string
}

// RelaySessionDecision reports whether the host verified an active relay session.
type RelaySessionDecision struct {
	Verified      bool
	HostSessionID string
	Mode          string
}

// RelaySessionVerifier checks host-local evidence before granting relay cursor sync.
type RelaySessionVerifier interface {
	VerifyRelaySession(ctx context.Context, check RelaySessionCheck, wgConnected bool) RelaySessionDecision
}

func (a *Agent) relayCursorEnabled() bool {
	return a.opts.CursorSource != nil && a.opts.RelaySessionVerifier != nil
}

// Media sockets can appear after the start hook. Probe locally at 0.5, 1.5 and 3s.
var streamProbeDelays = [...]time.Duration{defaultLocalStreamProbeCacheTTL, time.Second, 1500 * time.Millisecond}

// probeLocalStreamActive coalesces redundant host-local stream-activity probes
// (wgLoop, LAN 1s sweep, LAN 2s renew) within a short window while staying
// immediately invalidated whenever NotifyStreamActivity() reports a hook edge.
func (a *Agent) probeLocalStreamActive() bool {
	if a.opts.ProbeLocalStreamActive == nil {
		return false
	}
	a.streamProbeMu.Lock()
	if a.streamProbeValid && time.Since(a.streamProbeAt) < defaultLocalStreamProbeCacheTTL {
		active := a.streamProbeActive
		a.streamProbeMu.Unlock()
		return active
	}
	epoch := a.streamProbeEpoch
	a.streamProbeMu.Unlock()

	active := a.opts.ProbeLocalStreamActive()

	a.streamProbeMu.Lock()
	if a.streamProbeEpoch == epoch {
		a.streamProbeActive = active
		a.streamProbeAt = time.Now()
		a.streamProbeValid = true
	}
	a.streamProbeMu.Unlock()
	return active
}

// NotifyStreamActivity invalidates the cached stream-activity probe, notifies
// the LAN cursor loop for prompt stream-end cleanup, and wakes the WireGuard
// status loop so a newly started relay stream discovers pending cursor demand
// within ~1-2 seconds instead of waiting for the 30-second idle status cadence.
func (a *Agent) NotifyStreamActivity() {
	a.streamProbeMu.Lock()
	a.streamProbeEpoch++
	a.streamProbeValid = false
	a.streamProbeMu.Unlock()

	if a.lanStreamChange != nil {
		select {
		case a.lanStreamChange <- struct{}{}:
		default:
		}
	}
	if a.statusWake == nil {
		return
	}
	select {
	case a.statusWake <- struct{}{}:
	default:
	}
}

func (a *Agent) notifyRelayCursorDemand(demand protocol.RelayCursorDemand) {
	if !a.relayCursorEnabled() || a.relayDemandCh == nil || len(demand.Intents) == 0 || demand.ServerEpoch == "" {
		return
	}
	// Replace any older queued demand so the publisher always sees the latest set.
	select {
	case <-a.relayDemandCh:
	default:
	}
	select {
	case a.relayDemandCh <- demand:
	default:
	}
}

func (a *Agent) relayCursorMinInterval() time.Duration {
	if a.opts.RelayCursorMinInterval > 0 {
		return a.opts.RelayCursorMinInterval
	}
	return defaultRelayCursorMinInterval
}

func (a *Agent) relayCursorKeepalive() time.Duration {
	if a.opts.RelayCursorKeepalive > 0 {
		return a.opts.RelayCursorKeepalive
	}
	return defaultRelayCursorKeepalive
}

func (a *Agent) relayCursorActivePollInterval() time.Duration {
	if a.opts.RelayCursorActivePollInterval > 0 {
		return a.opts.RelayCursorActivePollInterval
	}
	return defaultRelayCursorActivePoll
}

func (a *Agent) isWGConnectedForRelay() bool {
	st := a.Snapshot()
	return st.WireGuard.Running && st.WireGuard.Connected
}

func (a *Agent) verifyRelayIntents(ctx context.Context, intents []protocol.RelayCursorIntent) []protocol.RelayCursorGrant {
	if a.opts.RelaySessionVerifier == nil || len(intents) == 0 {
		return nil
	}
	wgConnected := a.isWGConnectedForRelay()
	grants := make([]protocol.RelayCursorGrant, 0, len(intents))
	for _, intent := range intents {
		if !protocol.IsHexID(intent.IntentID, 16) || !protocol.IsRelayRoute(intent.Route) {
			continue
		}
		verifyCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
		decision := a.opts.RelaySessionVerifier.VerifyRelaySession(verifyCtx, RelaySessionCheck{
			ClientCertSHA256: intent.ClientCertSHA256,
			Route:            intent.Route,
			StreamID:         intent.StreamID,
		}, wgConnected)
		cancel()
		if !decision.Verified || decision.HostSessionID == "" {
			continue
		}
		grants = append(grants, protocol.RelayCursorGrant{
			IntentID:      intent.IntentID,
			HostSessionID: decision.HostSessionID,
		})
	}
	return grants
}

func (a *Agent) runRelayCursor(ctx context.Context, cfg HostConfig) {
	if !a.relayCursorEnabled() || cfg.ServerURL == "" || cfg.HostID == "" || cfg.HostToken == "" {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case demand := <-a.relayDemandCh:
			if len(demand.Intents) == 0 || demand.ServerEpoch == "" {
				continue
			}
			a.driveRelayCursorSession(ctx, cfg, demand)
		}
	}
}

func (a *Agent) driveRelayCursorSession(ctx context.Context, cfg HostConfig, initial protocol.RelayCursorDemand) {
	producerID, err := protocol.RandomHex(12)
	if err != nil {
		return
	}
	serverEpoch := initial.ServerEpoch
	currentIntents := initial.Intents
	var opSeq uint64

	// Step 1: Confirm verified grants BEFORE subscribing to CursorHub (zero sampling if denied).
	grants := a.verifyRelayIntents(ctx, currentIntents)
	if len(grants) == 0 {
		return
	}
	opSeq++
	reqStart := time.Now()
	resp, statusCode, err := a.putRelayCursorProducer(ctx, cfg, protocol.RelayCursorProducerRequest{
		ServerEpoch: serverEpoch,
		ProducerID:  producerID,
		OpSeq:       opSeq,
		Grants:      grants,
	})
	if err != nil {
		if statusCode == http.StatusConflict && resp.ServerEpoch != "" && len(resp.Intents) > 0 {
			a.notifyRelayCursorDemand(protocol.RelayCursorDemand{
				ServerEpoch: resp.ServerEpoch,
				Intents:     resp.Intents,
			})
		}
		return
	}
	if resp.LeaseMS <= 0 {
		return
	}
	leaseDeadline := reqStart.Add(time.Duration(resp.LeaseMS) * time.Millisecond)
	currentIntents = resp.Intents
	a.relayCursorActive.Store(true)
	defer func() {
		a.relayCursorActive.Store(false)
		// Re-evaluate active-stream fast discovery in case the stream is still running
		// (e.g., user toggled soft cursor off/on or closed the in-stream menu).
		a.NotifyStreamActivity()
	}()

	// Step 2: Lease confirmed by control plane -> subscribe to shared CursorHub.
	updates, unsubscribe := a.opts.CursorSource.SubscribeCursor()
	defer unsubscribe()

	minInterval := a.relayCursorMinInterval()
	keepalive := a.relayCursorKeepalive()
	var latestSnap *protocol.CursorSnapshot
	dirty := false
	lastSendStart := reqStart
	lastKeepalive := reqStart
	retryBackoff := 250 * time.Millisecond
	var nextRetryAt time.Time

	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()

	resetTimer := func(d time.Duration) {
		if d < 0 {
			d = 0
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(d)
	}

	for ctx.Err() == nil {
		now := time.Now()
		if !leaseDeadline.After(now) {
			return
		}
		// Compute next wakeup: dirty send (after minInterval), retry backoff, keepalive, or lease expiry.
		nextWake := leaseDeadline
		if !nextRetryAt.IsZero() && nextRetryAt.Before(nextWake) {
			nextWake = nextRetryAt
		} else if dirty {
			sendAt := lastSendStart.Add(minInterval)
			if sendAt.Before(nextWake) {
				nextWake = sendAt
			}
		} else {
			keepAt := lastKeepalive.Add(keepalive)
			if keepAt.Before(nextWake) {
				nextWake = keepAt
			}
		}
		resetTimer(time.Until(nextWake))

		select {
		case <-ctx.Done():
			return
		case newDemand := <-a.relayDemandCh:
			if newDemand.ServerEpoch != "" && newDemand.ServerEpoch != serverEpoch {
				a.notifyRelayCursorDemand(newDemand)
				return
			}
			if len(newDemand.Intents) > 0 {
				currentIntents = newDemand.Intents
				dirty = true
			}
			continue
		case snap, open := <-updates:
			if !open {
				return
			}
			snapCopy := snap
			latestSnap = &snapCopy
			dirty = true
			continue
		case <-timer.C:
		}

		// Drain any coalesced snapshot already waiting in the channel before sending.
		select {
		case snap, open := <-updates:
			if !open {
				return
			}
			snapCopy := snap
			latestSnap = &snapCopy
			dirty = true
		default:
		}

		now = time.Now()
		if !leaseDeadline.After(now) {
			return
		}

		verifiedGrants := a.verifyRelayIntents(ctx, currentIntents)
		if len(verifiedGrants) == 0 {
			// Best-effort revoke grants on VPS so waiting clients drop back to arrow immediately.
			opSeq++
			clearCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			_, _, _ = a.putRelayCursorProducer(clearCtx, cfg, protocol.RelayCursorProducerRequest{
				ServerEpoch: serverEpoch,
				ProducerID:  producerID,
				OpSeq:       opSeq,
				Grants:      []protocol.RelayCursorGrant{},
			})
			cancel()
			return
		}

		var wireSnap *protocol.RelayCursorSnapshot
		if latestSnap != nil {
			if converted, err := protocol.RelayCursorSnapshotFrom(*latestSnap); err == nil {
				wireSnap = &converted
			}
		}

		opSeq++
		reqStart = time.Now()
		lastSendStart = reqStart
		resp, statusCode, err := a.putRelayCursorProducer(ctx, cfg, protocol.RelayCursorProducerRequest{
			ServerEpoch: serverEpoch,
			ProducerID:  producerID,
			OpSeq:       opSeq,
			Grants:      verifiedGrants,
			Snapshot:    wireSnap,
		})
		if err != nil {
			switch statusCode {
			case http.StatusUnauthorized, http.StatusNotFound, http.StatusMethodNotAllowed:
				return
			case http.StatusConflict:
				if resp.ServerEpoch != "" && len(resp.Intents) > 0 {
					a.notifyRelayCursorDemand(protocol.RelayCursorDemand{
						ServerEpoch: resp.ServerEpoch,
						Intents:     resp.Intents,
					})
				}
				return
			default:
				// Transient network / 5xx / 429: retry with bounded backoff until leaseDeadline.
				nextRetryAt = time.Now().Add(retryBackoff)
				retryBackoff = min(retryBackoff*2, time.Second)
				continue
			}
		}

		nextRetryAt = time.Time{}
		retryBackoff = 250 * time.Millisecond
		dirty = false
		lastKeepalive = reqStart
		currentIntents = resp.Intents
		if resp.LeaseMS <= 0 {
			return
		}
		leaseDeadline = reqStart.Add(time.Duration(resp.LeaseMS) * time.Millisecond)
	}
}

func (a *Agent) putRelayCursorProducer(
	ctx context.Context,
	cfg HostConfig,
	reqBody protocol.RelayCursorProducerRequest,
) (protocol.RelayCursorProducerResponse, int, error) {
	putCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	var resp protocol.RelayCursorProducerResponse
	err := a.doJSONWithHeaders(
		putCtx,
		a.httpClient,
		http.MethodPut,
		cfg.ServerURL+"/api/v2/hosts/"+cfg.HostID+"/cursor/producer",
		cfg.HostToken,
		nil,
		reqBody,
		&resp,
	)
	if err == nil {
		return resp, http.StatusOK, nil
	}
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		if len(statusErr.rawBody) > 0 {
			_ = json.Unmarshal(statusErr.rawBody, &resp)
		}
		return resp, statusErr.code, err
	}
	return resp, 0, err
}
