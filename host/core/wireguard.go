package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"time"

	"audesk/host/wg"
	"audesk/protocol"
)

func (c HostConfig) tunnelConfig(family string) wg.TunnelConfig {
	endpoint := c.WGEndpointIPv4
	if family == "ipv6" || (family == "auto" && endpoint == "") {
		endpoint = c.WGEndpointIPv6
	}
	return wg.TunnelConfig{
		PrivateKey: c.WGPrivateKey, ServerPublicKey: c.WGServerPublicKey, Endpoint: endpoint,
		AssignedIP: c.WGAssignedIP, ServerIP: c.WGServerIP, MTU: c.WGMTU,
	}
}

func (a *Agent) applyTunnel(cfg wg.TunnelConfig, apolloHTTPPort int) (wg.TunnelStatus, error) {
	if err := a.tunnel.EnsureTunnel(cfg); err != nil {
		status := a.tunnel.Status()
		status.Error = SanitizeLogMessage(err.Error())
		return status, err
	}
	if err := a.tunnel.EnsureFirewall(cfg.ServerIP, apolloHTTPPort); err != nil {
		if removeErr := a.tunnel.RemoveTunnel(); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("withdraw WireGuard tunnel: %w", removeErr))
		}
		stopped := a.tunnel.Status()
		if stopped.Running || stopped.Connected {
			err = errors.Join(err, errors.New("WireGuard tunnel is still running after firewall failure"))
		} else if stopped.Error != "" {
			err = errors.Join(err, fmt.Errorf("cannot confirm WireGuard tunnel stopped: %s", stopped.Error))
		}
		status := wg.TunnelStatus{Error: SanitizeLogMessage(err.Error())}
		a.mu.Lock()
		a.tunnelStatus = status
		a.mu.Unlock()
		return status, err
	}
	return a.tunnel.Status(), nil
}

func (a *Agent) wgLoop(ctx context.Context, cfg HostConfig) {
	now := time.Now()
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	family := cfg.WGEndpointFamily
	if family == "auto" {
		family = "ipv4"
		if cfg.WGEndpointIPv4 == "" {
			family = "ipv6"
		}
	}
	selectedAt := now
	lastTick := selectedAt
	tunnelSyncDue := true
	lastHealth := time.Time{}
	lastWakeCheck := time.Time{}
	activePollInterval := a.relayCursorActivePollInterval()
	minWakeGap := min(1500*time.Millisecond, activePollInterval)
	wakeRemaining := 0
	wakeFired := false
	var wakeTimer *time.Timer
	var wakeC <-chan time.Time
	var probeC <-chan time.Time
	probeIndex := 0
	defer func() {
		if wakeTimer != nil {
			wakeTimer.Stop()
		}
	}()
	resetWakeTimer := func(d time.Duration) {
		if d < 0 {
			d = 0
		}
		if wakeTimer == nil {
			wakeTimer = time.NewTimer(d)
		} else {
			if !wakeTimer.Stop() {
				select {
				case <-wakeTimer.C:
				default:
				}
			}
			wakeTimer.Reset(d)
		}
		wakeC = wakeTimer.C
	}
	armStreamWake := func() {
		if !a.relayCursorEnabled() || a.relayCursorActive.Load() || a.lanCursorActive.Load() || wakeRemaining > 0 {
			return
		}
		if a.opts.ProbeLocalStreamActive != nil && !a.probeLocalStreamActive() {
			return
		}
		// Bounded 3-shot probe window (~0.8s, ~2.8s, ~5.8s) so a newly started
		// relay stream discovers Android's cursor intent within ~1-2s while idle
		// hosts still send zero extra status requests.
		wakeRemaining = 3
		wakeFired = false
		delay := min(800*time.Millisecond, activePollInterval)
		if since := time.Since(lastWakeCheck); since < minWakeGap {
			if wait := minWakeGap - since; wait > delay {
				delay = wait
			}
		}
		resetWakeTimer(delay)
	}
	prevStreamActive := false
	serverOnline := false
	status := wg.TunnelStatus{}
	remote := protocol.HostStatusResponse{}
	var applied wg.TunnelConfig
	for {
		gap := now.Round(0).Sub(lastTick.Round(0))
		if gap > 30*time.Second || gap < 0 {
			selectedAt = now
			lastHealth = time.Time{}
			tunnelSyncDue = true
			serverOnline = false
		}
		lastTick = now
		if cfg.WGPrivateKey == "" {
			status = wg.TunnelStatus{Error: "Register again with the upgraded control plane to activate WireGuard"}
		} else if tunnelSyncDue || !status.Connected {
			tunnelSyncDue = false
			a.tunnelMu.Lock()
			desired := cfg.tunnelConfig(family)
			// A refreshed endpoint or MTU takes effect on recovery or an explicit reconnect.
			if applied.Endpoint != "" && applied != desired && a.tunnel.Status().Connected {
				desired = applied
			}
			var err error
			status, err = a.applyTunnel(desired, cfg.ApolloHTTPPort)
			if err == nil {
				applied = desired
			}
			if status.Connected {
				selectedAt = time.Now()
			}
			a.tunnelMu.Unlock()
		}
		localStreamActive := false
		if a.opts.ProbeLocalStreamActive != nil {
			localStreamActive = a.probeLocalStreamActive()
			if localStreamActive {
				probeC = nil
			}
			if localStreamActive && !prevStreamActive {
				armStreamWake()
			}
			prevStreamActive = localStreamActive
		}
		activeStreamFastPoll := a.relayCursorEnabled() && localStreamActive &&
			status.Running && status.Connected && !a.relayCursorActive.Load() && !a.lanCursorActive.Load()
		switchDue := cfg.WGPrivateKey != "" && cfg.WGEndpointFamily == "auto" &&
			cfg.WGEndpointIPv4 != "" && cfg.WGEndpointIPv6 != "" &&
			!status.Connected && time.Since(selectedAt) >= 45*time.Second
		eventStatusDue := wakeFired && (wakeRemaining > 0 || activeStreamFastPoll)
		wakeFired = false
		if a.relayCursorActive.Load() || a.lanCursorActive.Load() {
			wakeRemaining = 0
			wakeC = nil
			eventStatusDue = false
		}
		fullRefreshDue := time.Since(lastHealth) >= 30*time.Second || (switchDue && serverOnline)
		var pendingDemand *protocol.RelayCursorDemand
		if fullRefreshDue || eventStatusDue {
			if fullRefreshDue {
				healthCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
				rtt, err := a.ProbeServerHealth(healthCtx)
				cancel()
				lastHealth = now
				serverOnline = err == nil
				a.mu.Lock()
				a.serverOnline, a.serverErr, a.serverRTTMs = err == nil, "", rtt
				if err != nil {
					a.serverErr = SanitizeLogMessage(err.Error())
				}
				a.mu.Unlock()
			}
			lastWakeCheck = time.Now()
			statusCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			remote = protocol.HostStatusResponse{}
			var statusHeaders map[string]string
			if a.relayCursorEnabled() {
				statusHeaders = map[string]string{protocol.HeaderRelayCursorCap: "1"}
			}
			err := a.doJSONWithHeaders(statusCtx, a.httpClient, "GET", cfg.ServerURL+"/api/v2/hosts/"+cfg.HostID+"/status", cfg.HostToken, statusHeaders, nil, &remote)
			cancel()
			if err == nil {
				cfg = a.syncEndpoints(ctx, cfg, remote)
				if remote.RelayCursor != nil && len(remote.RelayCursor.Intents) > 0 {
					copied := *remote.RelayCursor
					pendingDemand = &copied
				}
				// Strip transient cursor intent metadata before publishing serverWG to local IPC /status.
				remote.RelayCursor = nil
			} else {
				remote = protocol.HostStatusResponse{}
			}
			if fullRefreshDue {
				switch {
				case cfg.tunnelConfig(family).Endpoint == "":
					family = "ipv4"
					if cfg.WGEndpointIPv4 == "" {
						family = "ipv6"
					}
					selectedAt = time.Now()
				case switchDue && serverOnline && cfg.WGEndpointIPv4 != "" && cfg.WGEndpointIPv6 != "":
					if family == "ipv4" {
						family = "ipv6"
					} else {
						family = "ipv4"
					}
					selectedAt = time.Now()
				}
			}
			if wakeRemaining > 0 {
				if a.relayCursorActive.Load() {
					wakeRemaining = 0
					wakeC = nil
				} else {
					wakeRemaining--
					if wakeRemaining > 0 {
						delay := activePollInterval
						if wakeRemaining == 1 && delay < 3*time.Second {
							delay = max(activePollInterval, 2*time.Second)
						}
						resetWakeTimer(delay)
					} else {
						wakeC = nil
					}
				}
			}
		}
		// While an Apollo stream is actively running over WireGuard and relay cursor is
		// not yet active, keep discovering mid-stream toggles (e.g., enabling soft cursor
		// or closing the in-stream menu) within ~2s. Idle hosts remain on the 30s cadence.
		if activeStreamFastPoll && wakeC == nil {
			delay := activePollInterval
			if since := time.Since(lastWakeCheck); since < delay {
				delay -= since
			}
			resetWakeTimer(delay)
		} else if !activeStreamFastPoll && wakeRemaining == 0 && wakeC != nil {
			if wakeTimer != nil {
				wakeTimer.Stop()
			}
			wakeC = nil
		}
		// Publish fresh local WG + server status BEFORE delivering relay cursor demand
		// so isWGConnectedForRelay() always sees the current tick's local tunnel state.
		a.mu.Lock()
		a.tunnelStatus, a.serverWG = status, remote
		a.mu.Unlock()
		if pendingDemand != nil {
			a.notifyRelayCursorDemand(*pendingDemand)
		}
		for {
			select {
			case <-ctx.Done():
				return
			case now = <-ticker.C:
				tunnelSyncDue = true
			case <-a.statusWake:
				now = time.Now()
				if a.relayCursorEnabled() && a.opts.ProbeLocalStreamActive != nil && !a.probeLocalStreamActive() {
					probeIndex = 0
					probeC = time.After(streamProbeDelays[0])
				} else {
					armStreamWake()
				}
			case <-probeC:
				probeC = nil
				if !a.probeLocalStreamActive() {
					probeIndex++
					if probeIndex < len(streamProbeDelays) {
						probeC = time.After(streamProbeDelays[probeIndex])
					}
					// Stay in the local wait loop without syncing the tunnel or calling /status.
					continue
				}
				now = time.Now()
			case <-wakeC:
				now = time.Now()
				wakeC = nil
				wakeFired = true
			}
			break
		}
	}
}

func (a *Agent) syncEndpoints(ctx context.Context, cfg HostConfig, remote protocol.HostStatusResponse) HostConfig {
	if remote.WGEndpointIPv4 == "" && remote.WGEndpointIPv6 == "" {
		return cfg // Older servers return handshake status only.
	}
	if err := validateEndpoints(remote.WGEndpointIPv4, remote.WGEndpointIPv6); err != nil {
		a.logs.Warn("config", "%s", err)
		return cfg
	}
	for i, raw := range []string{remote.RelayIPv4, remote.RelayIPv6} {
		if raw == "" {
			continue
		}
		ip, err := netip.ParseAddr(raw)
		if err != nil || ip.Is4() != (i == 0) || ip.Is4In6() || ip.Zone() != "" {
			a.logs.Warn("config", "Server returned an invalid relay address")
			return cfg
		}
	}
	if remote.RelayPortOffset < 0 || remote.RelayPortOffset%protocol.PortSlotStride != 0 ||
		(remote.WGMTU != 0 && !wg.ValidMTU(remote.WGMTU)) {
		a.logs.Warn("config", "Server returned an invalid relay port offset or WireGuard MTU")
		return cfg
	}
	// Foreground config changes can hold cfgWriteMu while waiting for this worker to stop.
	if !a.cfgWriteMu.TryLock() {
		return cfg
	}
	defer a.cfgWriteMu.Unlock()
	latest := a.Config()
	if ctx.Err() != nil || !latest.IsEnrolled() || latest.HostID != cfg.HostID {
		return cfg
	}
	if _, err := protocol.RelayPorts(latest.ApolloHTTPPort, remote.RelayPortOffset/protocol.PortSlotStride); err != nil {
		a.logs.Warn("config", "Server returned an invalid relay port assignment")
		return cfg
	}

	next := latest
	next.WGEndpointIPv4, next.WGEndpointIPv6 = remote.WGEndpointIPv4, remote.WGEndpointIPv6
	next.RelayIPv4, next.RelayIPv6, next.RelayPortOffset = remote.RelayIPv4, remote.RelayIPv6, remote.RelayPortOffset
	if remote.WGMTU > 0 {
		next.WGMTU = remote.WGMTU
	}
	if next.tunnelConfig(next.WGEndpointFamily).Endpoint == "" {
		next.WGEndpointFamily = "auto"
	}
	if next == latest {
		return latest
	}
	if err := SaveConfig(a.opts.ConfigPath, next); err != nil {
		a.logs.Warn("config", "Could not persist refreshed WireGuard endpoints: %v", err)
		return cfg
	}
	a.mu.Lock()
	a.cfg = next
	a.cfgVersion++
	a.mu.Unlock()
	return next
}

func (a *Agent) Reconnect(family string) (PublicConfig, error) {
	if family != "auto" && family != "ipv4" && family != "ipv6" {
		return PublicConfig{}, errors.New("invalid WireGuard endpoint family")
	}
	a.cfgWriteMu.Lock()
	defer a.cfgWriteMu.Unlock()
	cfg := a.Config()
	if !cfg.IsEnrolled() || cfg.WGPrivateKey == "" {
		return PublicConfig{}, errors.New("WireGuard is not configured")
	}
	candidate := cfg
	candidate.WGEndpointFamily = family
	if candidate.tunnelConfig(family).Endpoint == "" {
		return PublicConfig{}, errors.New("WireGuard endpoint is unavailable")
	}
	a.loopMu.Lock()
	a.stopWorkersLocked()
	a.loopMu.Unlock()
	defer a.restartWorkers()
	a.tunnelMu.Lock()
	defer a.tunnelMu.Unlock()
	// EnsureTunnel handles endpoint switches without removing the previous config on failure.
	// Retrying the current endpoint explicitly re-creates only the dedicated AuDesk service.
	previous := cfg.tunnelConfig(cfg.WGEndpointFamily)
	if endpoint, err := wg.ParseEndpoint(a.tunnel.Status().Endpoint); err == nil {
		previous.Endpoint = endpoint.String()
	}
	target := candidate.tunnelConfig(family)
	if endpoint, err := wg.ParseEndpoint(target.Endpoint); err == nil && endpoint.String() == previous.Endpoint {
		if err := a.tunnel.RemoveTunnel(); err != nil {
			return PublicConfig{}, err
		}
	}
	if _, err := a.applyTunnel(target, candidate.ApolloHTTPPort); err != nil {
		_, restoreErr := a.applyTunnel(previous, cfg.ApolloHTTPPort)
		return PublicConfig{}, errors.Join(err, restoreErr)
	}
	if err := SaveConfig(a.opts.ConfigPath, candidate); err != nil {
		_, restoreErr := a.applyTunnel(previous, cfg.ApolloHTTPPort)
		return PublicConfig{}, errors.Join(err, restoreErr)
	}
	a.setConfig(candidate)
	return candidate.Public(), nil
}

func (a *Agent) Unenroll(ctx context.Context, forceLocal bool) error {
	a.cfgWriteMu.Lock()
	defer a.cfgWriteMu.Unlock()
	cfg := a.Config()
	if cfg.IsEnrolled() && !forceLocal {
		if err := a.doJSON(ctx, a.httpClient, "DELETE", cfg.ServerURL+"/api/v2/hosts/"+cfg.HostID, cfg.HostToken, nil, nil); err != nil {
			var status *httpStatusError
			if !errors.As(err, &status) || (status.code != http.StatusUnauthorized && status.code != http.StatusNotFound) {
				return err
			}
		}
	}
	clean := DefaultHostConfig()
	clean.ServerURL, clean.HostName = cfg.ServerURL, cfg.HostName
	clean.WlanAlias, clean.EnableSmallCursor, clean.EnableAutoLock, clean.AutoLockDelaySec =
		cfg.WlanAlias, cfg.EnableSmallCursor, cfg.EnableAutoLock, cfg.AutoLockDelaySec
	a.loopMu.Lock()
	a.stopWorkersLocked()
	a.loopMu.Unlock()

	a.tunnelMu.Lock()
	tunnelErr := errors.Join(a.tunnel.RemoveTunnel(), a.tunnel.RemoveFirewall())
	a.tunnelMu.Unlock()
	if tunnelErr != nil {
		return tunnelErr
	}
	if err := SaveConfig(a.opts.ConfigPath, clean); err != nil {
		return err
	}
	if err := os.Remove(CredentialsPathFor(a.opts.ConfigPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	a.setConfig(clean)
	return nil
}

func (a *Agent) setConfig(cfg HostConfig) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg = cfg
	a.cfgVersion++
	a.serverOnline = false
	a.serverRTTMs = 0
	a.tunnelStatus = wg.TunnelStatus{}
	a.serverWG = protocol.HostStatusResponse{}
}

func validateAssignment(resp protocol.EnrollHostResponse, expectedPort int) error {
	if !protocol.IsHexID(resp.HostID, 16) || !protocol.IsBase64URL(resp.HostToken, 32, 64) ||
		resp.ApolloHTTPPort != expectedPort || resp.RelayPortOffset < 0 || resp.RelayPortOffset%protocol.PortSlotStride != 0 {
		return errors.New("server returned invalid host enrollment")
	}
	if _, err := protocol.RelayPorts(resp.ApolloHTTPPort, resp.RelayPortOffset/protocol.PortSlotStride); err != nil {
		return err
	}
	subnet, err := netip.ParsePrefix(resp.WGSubnetCIDR)
	host, hostErr := netip.ParsePrefix(resp.WGAssignedIP)
	server, serverErr := netip.ParseAddr(resp.WGServerIP)
	if err != nil || hostErr != nil || serverErr != nil || !subnet.Contains(host.Addr()) ||
		server != subnet.Masked().Addr().Next() || server == host.Addr() {
		return errors.New("server returned invalid WireGuard assignment")
	}
	return validateEndpoints(resp.WGEndpointIPv4, resp.WGEndpointIPv6)
}

func validateEndpoints(ipv4, ipv6 string) error {
	if ipv4 == "" && ipv6 == "" {
		return errors.New("server returned no WireGuard endpoints")
	}
	for i, raw := range []string{ipv4, ipv6} {
		if raw == "" {
			continue
		}
		ep, err := wg.ParseEndpoint(raw)
		if err != nil || ep.Addr().Is4() != (i == 0) {
			return errors.New("server returned an invalid WireGuard endpoint family")
		}
	}
	return nil
}
