package core

import (
	"context"
	"errors"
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

func (a *Agent) applyTunnel(cfg HostConfig, family string) error {
	if err := a.tunnel.EnsureTunnel(cfg.tunnelConfig(family)); err != nil {
		return err
	}
	return a.tunnel.EnsureFirewall(cfg.WGServerIP, cfg.ApolloHTTPPort)
}

func (a *Agent) wgLoop(ctx context.Context, cfg HostConfig) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	family := cfg.WGEndpointFamily
	if family == "auto" {
		family = "ipv4"
		if cfg.WGEndpointIPv4 == "" {
			family = "ipv6"
		}
	}
	selectedAt := time.Now()
	lastTick := selectedAt
	lastHealth := time.Time{}
	serverOnline := false
	remote := protocol.HostStatusResponse{}
	for {
		now := time.Now()
		gap := now.Round(0).Sub(lastTick.Round(0))
		if gap > 30*time.Second || gap < 0 {
			selectedAt = now
			lastHealth = time.Time{}
			serverOnline = false
		}
		lastTick = now
		var status wg.TunnelStatus
		if cfg.WGPrivateKey == "" {
			status.Error = "Register again with the upgraded control plane to activate WireGuard"
		} else {
			a.tunnelMu.Lock()
			err := a.applyTunnel(cfg, family)
			status = a.tunnel.Status()
			if err != nil {
				status.Error = SanitizeLogMessage(err.Error())
			}
			if status.Connected {
				selectedAt = time.Now()
			}
			a.tunnelMu.Unlock()
		}
		switchDue := cfg.WGPrivateKey != "" && cfg.WGEndpointFamily == "auto" &&
			cfg.WGEndpointIPv4 != "" && cfg.WGEndpointIPv6 != "" &&
			!status.Connected && time.Since(selectedAt) >= 45*time.Second
		if time.Since(lastHealth) >= 30*time.Second || (switchDue && serverOnline) {
			healthCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			rtt, err := a.ProbeServerHealth(healthCtx)
			cancel()
			lastHealth = time.Now()
			serverOnline = err == nil
			if switchDue && serverOnline {
				if family == "ipv4" {
					family = "ipv6"
				} else {
					family = "ipv4"
				}
				selectedAt = lastHealth
			}
			a.mu.Lock()
			a.serverOnline, a.serverErr, a.serverRTTMs = err == nil, "", rtt
			if err != nil {
				a.serverErr = SanitizeLogMessage(err.Error())
			}
			a.mu.Unlock()
			statusCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			remote = protocol.HostStatusResponse{}
			_ = a.doJSON(statusCtx, a.httpClient, "GET", cfg.ServerURL+"/api/v2/hosts/"+cfg.HostID+"/status", cfg.HostToken, nil, &remote)
			cancel()
		}
		a.mu.Lock()
		a.tunnelStatus, a.serverWG = status, remote
		a.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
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
	previousFamily := cfg.WGEndpointFamily
	previousEndpoint := a.tunnel.Status().Endpoint
	if previousFamily == "auto" && previousEndpoint == cfg.WGEndpointIPv6 && previousEndpoint != "" {
		previousFamily = "ipv6"
	}
	if candidate.tunnelConfig(family).Endpoint == cfg.tunnelConfig(previousFamily).Endpoint {
		if err := a.tunnel.RemoveTunnel(); err != nil {
			return PublicConfig{}, err
		}
	}
	if err := a.applyTunnel(candidate, family); err != nil {
		return PublicConfig{}, errors.Join(err, a.applyTunnel(cfg, previousFamily))
	}
	if err := SaveConfig(a.opts.ConfigPath, candidate); err != nil {
		return PublicConfig{}, errors.Join(err, a.applyTunnel(cfg, previousFamily))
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
	if resp.WGEndpointIPv4 == "" && resp.WGEndpointIPv6 == "" {
		return errors.New("server returned no WireGuard endpoints")
	}
	for i, raw := range []string{resp.WGEndpointIPv4, resp.WGEndpointIPv6} {
		if raw == "" {
			continue
		}
		ep, err := netip.ParseAddrPort(raw)
		if err != nil || ep.Addr().Is4() != (i == 0) || ep.Addr().Is4In6() || ep.Port() == 0 {
			return errors.New("server returned an invalid WireGuard endpoint family")
		}
	}
	return nil
}
