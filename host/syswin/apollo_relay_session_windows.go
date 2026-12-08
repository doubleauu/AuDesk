//go:build windows

package syswin

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"audesk/host/core"
	"audesk/protocol"
)

// ApolloRelaySessionVerifier implements Strategy B relay session verification:
//   - When the host is signed in to Apollo's local management API, it requires
//     an exact certificate-fingerprint match against Apollo's live connected
//     client list (strong per-client binding, never downgraded on mismatch).
//   - When the host is NOT signed in to Apollo's local management API, it falls
//     back to verifying that this host has both an active local Apollo media
//     stream (owned by the verified sunshine.exe engine) and an active WireGuard
//     relay tunnel. An idle host always rejects relay cursor authorization.
type ApolloRelaySessionVerifier struct {
	web           *ApolloWebSession
	probeActivity func() (StreamActivity, []uint16, error)
	engineStarted func() time.Time
	nowFunc       func() time.Time

	mu                 sync.Mutex
	cachedAt           time.Time
	cachedSignedIn     bool
	cachedExact        bool
	cachedConnectedFPs map[string]string
	cachedWebErr       error
}

func NewApolloRelaySessionVerifier(web *ApolloWebSession) *ApolloRelaySessionVerifier {
	return &ApolloRelaySessionVerifier{
		web:           web,
		probeActivity: ProbeStreamActivity,
		engineStarted: apolloEngineStarted,
		nowFunc:       time.Now,
	}
}

func (v *ApolloRelaySessionVerifier) VerifyRelaySession(ctx context.Context, check core.RelaySessionCheck, wgConnected bool) core.RelaySessionDecision {
	if !wgConnected || !protocol.IsRelayRoute(check.Route) {
		return core.RelaySessionDecision{}
	}
	cleanFP, err := protocol.NormalizeFingerprint(check.ClientCertSHA256)
	if err != nil {
		return core.RelaySessionDecision{}
	}

	engineTag := "0"
	if v.engineStarted != nil {
		if started := v.engineStarted(); !started.IsZero() {
			engineTag = strconv.FormatInt(started.UnixNano(), 16)
		}
	}

	// Priority 1: Strong Apollo per-certificate binding whenever signed in.
	if v.web != nil && v.web.SignedIn() {
		connectedFPs, exact, webErr := v.queryConnectedFPs(ctx)
		if webErr == nil {
			if !exact {
				// Refusing to guess when Apollo pairing index disagrees with live list.
				return core.RelaySessionDecision{}
			}
			if uuid, ok := connectedFPs[cleanFP]; ok && uuid != "" {
				return core.RelaySessionDecision{
					Verified:      true,
					HostSessionID: trimSessionID("apollo-" + uuid + "-" + engineTag),
					Mode:          "apollo_fingerprint",
				}
			}
			// Strong evidence confirms this specific paired client is NOT connected.
			return core.RelaySessionDecision{}
		}
		// Only fall back to Strategy B if the local Apollo session expired/logged out.
		if !errors.Is(webErr, ErrApolloLoginRequired) {
			return core.RelaySessionDecision{}
		}
	}

	// Priority 2 (Strategy B fallback when local Apollo management API is not signed in):
	// Require verified active Apollo media UDP sockets AND active WireGuard relay tunnel.
	if v.probeActivity == nil {
		return core.RelaySessionDecision{}
	}
	state, ports, probeErr := v.probeActivity()
	if probeErr != nil || state != StreamActive || len(ports) == 0 {
		return core.RelaySessionDecision{}
	}
	return core.RelaySessionDecision{
		Verified:      true,
		HostSessionID: trimSessionID("stream-" + engineTag + "-" + check.Route),
		Mode:          "active_stream_fallback",
	}
}

func trimSessionID(raw string) string {
	if len(raw) <= 64 {
		return raw
	}
	return raw[:64]
}

func (v *ApolloRelaySessionVerifier) queryConnectedFPs(ctx context.Context) (map[string]string, bool, error) {
	now := v.nowFunc()
	v.mu.Lock()
	if v.cachedSignedIn && now.Sub(v.cachedAt) < 750*time.Millisecond {
		fps := v.cachedConnectedFPs
		exact := v.cachedExact
		err := v.cachedWebErr
		v.mu.Unlock()
		return fps, exact, err
	}
	v.mu.Unlock()

	fps, exact, err := v.web.ConnectedClientFingerprints(ctx)

	v.mu.Lock()
	v.cachedAt = v.nowFunc()
	v.cachedSignedIn = err == nil
	v.cachedConnectedFPs = fps
	v.cachedExact = exact
	v.cachedWebErr = err
	v.mu.Unlock()
	return fps, exact, err
}
