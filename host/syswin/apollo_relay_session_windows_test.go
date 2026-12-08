//go:build windows

package syswin

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"audesk/host/core"
)

func TestApolloRelaySessionVerifierStrategyB(t *testing.T) {
	fp := strings.Repeat("ab", 32)
	engineStart := time.Unix(1700000000, 123456)
	streamState := StreamIdle
	var streamPorts []uint16
	var probeErr error

	v := &ApolloRelaySessionVerifier{
		probeActivity: func() (StreamActivity, []uint16, error) {
			return streamState, streamPorts, probeErr
		},
		engineStarted: func() time.Time { return engineStart },
		nowFunc:       time.Now,
	}

	check := core.RelaySessionCheck{
		ClientCertSHA256: fp,
		Route:            "relay_ipv4",
		StreamID:         "stream_0123456789abcd",
	}

	// Idle host MUST reject even when WG is connected.
	if dec := v.VerifyRelaySession(context.Background(), check, true); dec.Verified {
		t.Fatalf("expected idle host to reject, got %+v", dec)
	}

	// Active stream with disconnected WG MUST reject.
	streamState = StreamActive
	streamPorts = []uint16{47998, 47999, 48000}
	if dec := v.VerifyRelaySession(context.Background(), check, false); dec.Verified {
		t.Fatalf("expected disconnected WG to reject, got %+v", dec)
	}

	// Non-relay route MUST reject.
	p2pCheck := check
	p2pCheck.Route = "p2p"
	if dec := v.VerifyRelaySession(context.Background(), p2pCheck, true); dec.Verified {
		t.Fatalf("expected non-relay route to reject, got %+v", dec)
	}

	// Active stream + connected WG without Apollo Web login -> Strategy B fallback approves!
	dec1 := v.VerifyRelaySession(context.Background(), check, true)
	if !dec1.Verified || dec1.Mode != "active_stream_fallback" || dec1.HostSessionID == "" {
		t.Fatalf("expected Strategy B fallback approval, got %+v", dec1)
	}

	// Engine restart changes HostSessionID so control plane establishes a fresh epoch.
	engineStart = engineStart.Add(10 * time.Second)
	dec2 := v.VerifyRelaySession(context.Background(), check, true)
	if !dec2.Verified || dec2.HostSessionID == dec1.HostSessionID {
		t.Fatalf("expected fresh HostSessionID after engine restart: %+v vs %+v", dec1, dec2)
	}

	// Probe error / StreamUnknown MUST reject.
	probeErr = errors.New("udp table error")
	if dec := v.VerifyRelaySession(context.Background(), check, true); dec.Verified {
		t.Fatalf("expected probe error to reject, got %+v", dec)
	}
	probeErr = nil
	streamState = StreamUnknown
	if dec := v.VerifyRelaySession(context.Background(), check, true); dec.Verified {
		t.Fatalf("expected StreamUnknown to reject, got %+v", dec)
	}
}
