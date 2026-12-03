package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"audesk/host/lan"
	"audesk/protocol"
	"audesk/transport"

	"github.com/quic-go/quic-go"
)

type ActiveTunnel struct {
	SessionID        string `json:"session_id"`
	Mode             string `json:"mode"` // "ice" or "relay"
	Path             string `json:"path"`
	ClientCertPrefix string `json:"client_cert_prefix"`
	StartedAt        int64  `json:"started_at"`
}

const (
	maxConnectingTunnels  = 8
	maxEstablishedTunnels = 4
)

type managedTunnel struct {
	ctx         context.Context
	done        chan struct{}
	established bool
	info        ActiveTunnel
	clientFP    string
	cancelFunc  context.CancelFunc
}

type AgentStatus struct {
	Config         PublicConfig   `json:"config"`
	ConfigVersion  uint64         `json:"config_version"`
	ServerOnline   bool           `json:"server_online"`
	ServerRTTMs    int64          `json:"server_rtt_ms"`
	ServerError    string         `json:"server_error,omitempty"`
	LAN            lan.Status     `json:"lan"`
	ActiveTunnels  []ActiveTunnel `json:"active_tunnels"`
	LastRouteLabel string         `json:"last_route_label,omitempty"`
	LastSessionAt  int64          `json:"last_session_at,omitempty"`
	SandboxMode    bool           `json:"sandbox_mode"`
}

type AgentOptions struct {
	ConfigPath        string
	LogPath           string
	LANProbePort      int
	AllowHTTPForTest  bool
	AllowLoopbackICE  bool
	SandboxMode       bool
	ServeConnOverride func(conn *quic.Conn) error
}

type Agent struct {
	opts       AgentOptions
	logs       *LogBuffer
	httpClient *http.Client
	pollClient *http.Client
	lanPub     *lan.Publisher

	cfgWriteMu sync.Mutex // Serializes config mutations + disk persistence + worker restart (#18)

	mu             sync.RWMutex
	cfg            HostConfig
	cfgVersion     uint64
	serverOnline   bool
	serverRTTMs    int64
	serverErr      string
	activeTunnels  map[string]*managedTunnel
	lastRouteLabel string
	lastSessionAt  int64

	loopMu     sync.Mutex
	stopped    bool
	rootCtx    context.Context
	rootCancel context.CancelFunc
	runCancel  context.CancelFunc
	wg         sync.WaitGroup
}

func NewAgent(opts AgentOptions) (*Agent, error) {
	if opts.ConfigPath == "" {
		opts.ConfigPath = DefaultConfigPath()
	}
	if opts.LANProbePort == 0 {
		opts.LANProbePort = protocol.DefaultProbePort
	}
	cfg, err := LoadConfig(opts.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("load host config: %w", err)
	}

	baseTransport := http.DefaultTransport.(*http.Transport).Clone()
	baseTransport.Proxy = nil

	noRedirect := func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	logs := NewLogBuffer(300, opts.LogPath)
	rootCtx, rootCancel := context.WithCancel(context.Background())

	a := &Agent{
		opts:          opts,
		logs:          logs,
		cfg:           cfg,
		cfgVersion:    1,
		activeTunnels: make(map[string]*managedTunnel),
		rootCtx:       rootCtx,
		rootCancel:    rootCancel,
		httpClient: &http.Client{
			Transport:     baseTransport,
			Timeout:       12 * time.Second,
			CheckRedirect: noRedirect,
		},
		pollClient: &http.Client{
			Transport:     baseTransport,
			Timeout:       26 * time.Second,
			CheckRedirect: noRedirect,
		},
	}

	a.lanPub = lan.NewPublisher(opts.LANProbePort, cfg.WlanAlias, a.publishLAN, func(level, msg string) {
		a.logs.Log(level, "lan", "%s", msg)
	})
	return a, nil
}

func (a *Agent) Start() {
	a.restartWorkers()
}

func (a *Agent) Stop() {
	a.loopMu.Lock()
	a.stopped = true
	a.rootCancel()
	if a.runCancel != nil {
		a.runCancel()
		a.runCancel = nil
	}
	a.loopMu.Unlock()
	a.wg.Wait()
	a.logs.Close()
}

func (a *Agent) Logs() []LogEntry {
	return a.logs.Entries()
}

func (a *Agent) LogBuffer() *LogBuffer {
	return a.logs
}

func (a *Agent) Config() HostConfig {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cfg
}

func (a *Agent) Snapshot() AgentStatus {
	a.mu.RLock()
	tunnels := make([]ActiveTunnel, 0, len(a.activeTunnels))
	for _, t := range a.activeTunnels {
		tunnels = append(tunnels, t.info)
	}
	status := AgentStatus{
		Config:         a.cfg.Public(),
		ConfigVersion:  a.cfgVersion,
		ServerOnline:   a.serverOnline,
		ServerRTTMs:    a.serverRTTMs,
		ServerError:    a.serverErr,
		LAN:            a.lanPub.Status(),
		ActiveTunnels:  tunnels,
		LastRouteLabel: a.lastRouteLabel,
		LastSessionAt:  a.lastSessionAt,
		SandboxMode:    a.opts.SandboxMode,
	}
	a.mu.RUnlock()
	return status
}

func (a *Agent) Enroll(ctx context.Context, serverURL, enrollToken, hostName, apolloCertSHA256 string) (PublicConfig, error) {
	cleanURL, err := a.validateServerURL(serverURL)
	if err != nil {
		return PublicConfig{}, err
	}
	cleanName, err := protocol.SanitizeLabel(hostName, protocol.MaxHostNameLen)
	if err != nil {
		return PublicConfig{}, err
	}
	cleanCert, err := protocol.NormalizeFingerprint(apolloCertSHA256)
	if err != nil {
		return PublicConfig{}, err
	}
	enrollToken = strings.TrimSpace(enrollToken)
	if len(enrollToken) < 16 {
		return PublicConfig{}, errors.New("enroll token is too short")
	}

	a.cfgWriteMu.Lock()
	defer a.cfgWriteMu.Unlock()

	var resp protocol.EnrollHostResponse
	err = a.doJSON(ctx, a.httpClient, "POST", cleanURL+"/api/v2/hosts/enroll", enrollToken, protocol.EnrollHostRequest{
		Name:             cleanName,
		ApolloCertSHA256: cleanCert,
	}, &resp)
	if err != nil {
		a.logs.Error("enroll", "Host enrollment failed: %v", err)
		return PublicConfig{}, err
	}
	if !protocol.IsHexID(resp.HostID, 16) || strings.TrimSpace(resp.HostToken) == "" ||
		resp.STUNPort <= 0 || resp.STUNPort > 65535 || resp.RelayPort <= 0 || resp.RelayPort > 65535 {
		return PublicConfig{}, errors.New("server returned incomplete enrollment response")
	}

	candidate := a.Config()
	candidate.ServerURL = cleanURL
	candidate.HostID = resp.HostID
	candidate.HostName = cleanName
	candidate.HostToken = resp.HostToken
	candidate.ApolloCertSHA256 = cleanCert
	candidate.STUNPort = resp.STUNPort
	candidate.RelayPort = resp.RelayPort
	candidate.RelayIPv4 = resp.RelayIPv4
	candidate.RelayIPv6 = resp.RelayIPv6

	// Persist atomically BEFORE committing to memory or switching workers (#18).
	if err := SaveConfig(a.opts.ConfigPath, candidate); err != nil {
		return PublicConfig{}, fmt.Errorf("save host config: %w", err)
	}

	a.mu.Lock()
	a.cfg = candidate
	a.cfgVersion++
	a.serverOnline = false
	a.serverRTTMs = 0
	a.mu.Unlock()

	a.logs.Info("enroll", "Enrolled host %s (%s) with server", candidate.HostName, candidate.HostID)
	a.restartWorkers()
	return candidate.Public(), nil
}

func (a *Agent) UpdateSettings(wlanAlias string, enableSmallCursor, enableAutoLock bool, autoLockDelaySec int) (PublicConfig, error) {
	if autoLockDelaySec < 0 || autoLockDelaySec > 300 {
		return PublicConfig{}, errors.New("auto_lock_delay_sec must be 0..300")
	}
	a.cfgWriteMu.Lock()
	defer a.cfgWriteMu.Unlock()

	candidate := a.Config()
	candidate.WlanAlias = strings.TrimSpace(wlanAlias)
	candidate.EnableSmallCursor = enableSmallCursor
	candidate.EnableAutoLock = enableAutoLock
	candidate.AutoLockDelaySec = autoLockDelaySec

	if err := SaveConfig(a.opts.ConfigPath, candidate); err != nil {
		return PublicConfig{}, err
	}

	a.mu.Lock()
	a.cfg = candidate
	a.cfgVersion++
	a.mu.Unlock()

	a.lanPub.SetPreferredAlias(candidate.WlanAlias)
	a.logs.Info("config", "Updated host settings (small_cursor=%v, auto_lock=%v, delay=%ds)", enableSmallCursor, enableAutoLock, autoLockDelaySec)
	return candidate.Public(), nil
}

func (a *Agent) CreatePairCode(ctx context.Context, ttlSeconds int) (protocol.CreatePairCodeResponse, error) {
	cfg := a.Config()
	if !cfg.IsEnrolled() {
		return protocol.CreatePairCodeResponse{}, errors.New("host is not enrolled with a server")
	}
	var resp protocol.CreatePairCodeResponse
	err := a.doJSON(ctx, a.httpClient, "POST",
		cfg.ServerURL+"/api/v2/hosts/"+cfg.HostID+"/pair-codes",
		cfg.HostToken,
		protocol.CreatePairCodeRequest{TTLSeconds: ttlSeconds},
		&resp,
	)
	if err != nil {
		return protocol.CreatePairCodeResponse{}, err
	}
	if resp.PairCode == "" {
		return protocol.CreatePairCodeResponse{}, errors.New("server returned empty pair_code")
	}
	if resp.PairURI == "" && strings.HasPrefix(cfg.ServerURL, "https://") {
		if uri, err := protocol.FormatPairURI(protocol.PairURI{
			ServerURL:        cfg.ServerURL,
			HostID:           cfg.HostID,
			HostName:         cfg.HostName,
			ApolloCertSHA256: cfg.ApolloCertSHA256,
			PairCode:         resp.PairCode,
		}); err == nil {
			resp.PairURI = uri
		}
	}
	a.logs.Info("pair", "Generated one-time pairing code (expires %s)", time.Unix(resp.ExpiresAt, 0).Format("15:04:05"))
	return resp, nil
}

func (a *Agent) ListClients(ctx context.Context) ([]protocol.ClientSummary, error) {
	cfg := a.Config()
	if !cfg.IsEnrolled() {
		return nil, errors.New("host is not enrolled")
	}
	var resp protocol.ListClientsResponse
	err := a.doJSON(ctx, a.httpClient, "GET",
		cfg.ServerURL+"/api/v2/hosts/"+cfg.HostID+"/clients",
		cfg.HostToken, nil, &resp,
	)
	if err != nil {
		return nil, err
	}
	return resp.Clients, nil
}

func (a *Agent) RevokeClient(ctx context.Context, clientCertSHA256 string) error {
	cfg := a.Config()
	if !cfg.IsEnrolled() {
		return errors.New("host is not enrolled")
	}
	cleanFP, err := protocol.NormalizeFingerprint(clientCertSHA256)
	if err != nil {
		return err
	}
	if err := a.doJSON(ctx, a.httpClient, "DELETE",
		cfg.ServerURL+"/api/v2/hosts/"+cfg.HostID+"/clients/"+cleanFP,
		cfg.HostToken, nil, nil,
	); err != nil {
		return err
	}
	disconnected := a.disconnectClient(cleanFP)
	a.logs.Warn("pair", "Revoked client %s (closed %d active tunnel(s))", shortID(cleanFP, 12), disconnected)
	return nil
}

// disconnectClient immediately terminates all active ICE/Relay tunnels belonging to clientFP (#07).
func (a *Agent) disconnectClient(clientFP string) int {
	cleanFP := strings.ToLower(strings.TrimSpace(clientFP))
	var cancels []context.CancelFunc
	a.mu.RLock()
	for _, t := range a.activeTunnels {
		if t.clientFP == cleanFP && t.cancelFunc != nil {
			cancels = append(cancels, t.cancelFunc)
		}
	}
	a.mu.RUnlock()
	for _, fn := range cancels {
		fn()
	}
	return len(cancels)
}

func (a *Agent) ProbeServerHealth(ctx context.Context) (int64, error) {
	cfg := a.Config()
	if cfg.ServerURL == "" {
		return 0, errors.New("server URL not configured")
	}
	start := time.Now()
	var resp protocol.HealthResponse
	if err := a.doJSON(ctx, a.httpClient, "GET", cfg.ServerURL+"/healthz", "", nil, &resp); err != nil {
		return 0, err
	}
	rtt := time.Since(start).Milliseconds()
	if rtt < 1 {
		rtt = 1
	}
	a.mu.Lock()
	a.serverRTTMs = rtt
	a.mu.Unlock()
	return rtt, nil
}

func (a *Agent) restartWorkers() {
	a.loopMu.Lock()
	if a.stopped || a.rootCtx.Err() != nil {
		a.loopMu.Unlock()
		return
	}
	if a.runCancel != nil {
		a.runCancel()
		a.runCancel = nil
	}
	a.loopMu.Unlock()
	// Wait for LAN worker, polling worker, AND all active handlePending tunnels to exit (#17)!
	a.wg.Wait()

	a.loopMu.Lock()
	if a.stopped || a.rootCtx.Err() != nil {
		a.loopMu.Unlock()
		return
	}
	cfg := a.Config()
	if !cfg.IsEnrolled() {
		a.loopMu.Unlock()
		a.logs.Info("agent", "Host not yet enrolled; waiting for server onboarding")
		return
	}

	runCtx, cancel := context.WithCancel(a.rootCtx)
	a.runCancel = cancel
	// Increment WaitGroup WHILE holding loopMu so Stop() cannot race past Wait() (#17).
	a.wg.Add(2)
	a.loopMu.Unlock()

	go func() {
		defer a.wg.Done()
		a.lanPub.Run(runCtx)
	}()
	go func() {
		defer a.wg.Done()
		a.pollLoop(runCtx)
	}()
}

func (a *Agent) publishLAN(ctx context.Context, req protocol.LanRoutePublish) error {
	cfg := a.Config()
	if !cfg.IsEnrolled() {
		return nil
	}
	return a.doJSON(ctx, a.httpClient, "PUT", cfg.ServerURL+"/api/v2/hosts/"+cfg.HostID+"/lan", cfg.HostToken, req, nil)
}

func (a *Agent) pollLoop(ctx context.Context) {
	a.logs.Info("signal", "Connected signaling worker for host %s", a.Config().HostID)
	wasOffline := false
	var (
		ackRevokedSeq   uint64
		rttMeasuredAt   atomic.Int64
		rttProbeRunning atomic.Bool
	)

	for {
		if ctx.Err() != nil {
			return
		}
		cfg := a.Config()
		pollURL := cfg.ServerURL + "/api/v2/hosts/" + cfg.HostID + "/sessions/pending"
		if ackRevokedSeq > 0 {
			pollURL += "?ack_revoked=" + strconv.FormatUint(ackRevokedSeq, 10)
		}
		var resp protocol.PendingSessionResponse
		err := a.doJSON(ctx, a.pollClient, "GET", pollURL, cfg.HostToken, nil, &resp)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			a.mu.Lock()
			a.serverOnline = false
			a.serverErr = SanitizeLogMessage(err.Error())
			a.mu.Unlock()
			if !wasOffline {
				a.logs.Warn("signal", "Server signaling unavailable: %v", err)
				wasOffline = true
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}

		a.mu.Lock()
		a.serverOnline = true
		a.serverErr = ""
		a.mu.Unlock()
		if wasOffline {
			a.logs.Info("signal", "Server signaling restored")
			wasOffline = false
			rttMeasuredAt.Store(0)
		}
		// Measure genuine RTT via independent /healthz probe; retry on failure or after 60s (#40).
		nowSec := time.Now().Unix()
		lastRTT := rttMeasuredAt.Load()
		if (lastRTT == 0 || nowSec-lastRTT >= 60) && rttProbeRunning.CompareAndSwap(false, true) {
			go func() {
				defer rttProbeRunning.Store(false)
				pCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				if _, probeErr := a.ProbeServerHealth(pCtx); probeErr == nil {
					rttMeasuredAt.Store(time.Now().Unix())
				}
			}()
		}

		// Handle server-pushed client revocations immediately and advance ack cursor ONLY after processing (#07).
		for _, revokedFP := range resp.RevokedClients {
			if cleanFP, err := protocol.NormalizeFingerprint(revokedFP); err == nil {
				if n := a.disconnectClient(cleanFP); n > 0 {
					a.logs.Warn("bridge", "Disconnected %d active tunnel(s) for revoked client %s", n, shortID(cleanFP, 12))
				}
			}
		}
		for _, sessionID := range resp.CancelledSessions {
			a.mu.Lock()
			if tunnel := a.activeTunnels[sessionID]; tunnel != nil {
				tunnel.cancelFunc()
			}
			a.mu.Unlock()
		}
		if resp.RevokedSeq > ackRevokedSeq {
			ackRevokedSeq = resp.RevokedSeq
		}

		if resp.Pending == nil {
			continue
		}
		if !protocol.IsHexID(resp.Pending.ID, 32) {
			a.logs.Warn("signal", "Ignoring malformed pending session id")
			continue
		}
		pending := resp.Pending
		tunnel := a.reserveTunnel(ctx, pending)
		if tunnel == nil {
			if ctx.Err() != nil {
				return
			}
			a.logs.Warn("signal", "Rejecting session %s: bridge at capacity", shortID(pending.ID, 8))
			go func() {
				rCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				_ = a.doJSON(rCtx, a.httpClient, "POST",
					cfg.ServerURL+"/api/v2/hosts/"+cfg.HostID+"/sessions/"+pending.ID+"/reject",
					cfg.HostToken, protocol.SessionRejectRequest{Reason: "busy"}, nil)
			}()
			continue
		}
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			defer a.finishTunnel(tunnel)
			a.handlePending(tunnel, cfg, pending)
		}()
	}
}

// Reserve in signaling order so a late-starting worker cannot supersede a newer probe.
func (a *Agent) reserveTunnel(parent context.Context, pending *protocol.PendingSession) *managedTunnel {
	fp := strings.ToLower(strings.TrimSpace(pending.ClientCertSHA256))
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, old := range a.activeTunnels {
		if old.clientFP == fp && !old.established {
			// Promotion checks the context under the same lock. Wait for cleanup
			// without holding it so even a full handshake pool can take this fallback.
			old.cancelFunc()
			a.mu.Unlock()
			select {
			case <-old.done:
			case <-parent.Done():
			}
			a.mu.Lock()
			break // At most one connecting tunnel per client.
		}
	}
	established := a.establishedCountLocked()
	if parent.Err() != nil || established >= maxEstablishedTunnels ||
		len(a.activeTunnels)-established >= maxConnectingTunnels {
		return nil
	}
	ctx, cancel := context.WithCancel(parent)
	tunnel := &managedTunnel{
		info: ActiveTunnel{
			SessionID: pending.ID, Mode: pending.Mode, Path: "connecting...",
			ClientCertPrefix: shortID(fp, 12), StartedAt: time.Now().Unix(),
		},
		clientFP: fp, ctx: ctx, cancelFunc: cancel, done: make(chan struct{}),
	}
	a.activeTunnels[pending.ID] = tunnel
	return tunnel
}

func (a *Agent) establishedCountLocked() int {
	count := 0
	for _, tunnel := range a.activeTunnels {
		if tunnel.established {
			count++
		}
	}
	return count
}

func (a *Agent) finishTunnel(tunnel *managedTunnel) {
	tunnel.cancelFunc()
	a.mu.Lock()
	delete(a.activeTunnels, tunnel.info.SessionID)
	close(tunnel.done)
	a.mu.Unlock()
}

func (a *Agent) establishTunnel(tunnel *managedTunnel, pathLabel string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if tunnel.ctx.Err() != nil || a.establishedCountLocked() >= maxEstablishedTunnels {
		return false
	}
	tunnel.established = true
	tunnel.info.Path = pathLabel
	tunnel.info.StartedAt = time.Now().Unix()
	a.lastRouteLabel = pathLabel
	a.lastSessionAt = tunnel.info.StartedAt
	return true
}

type acceptedBridge struct {
	conn    *quic.Conn
	path    string
	close   func()
	traffic func() transport.OuterTraffic
}

func (a *Agent) handlePending(tunnel *managedTunnel, cfg HostConfig, pending *protocol.PendingSession) {
	tunnelCtx := tunnel.ctx
	shortSess := shortID(pending.ID, 8)
	a.logs.Info("bridge", "Incoming %s session %s from client %s", pending.Mode, shortSess, tunnel.info.ClientCertPrefix)

	var (
		bridge acceptedBridge
		err    error
	)

	switch pending.Mode {
	case protocol.SessionModeICE:
		bridge, err = a.acceptICE(tunnelCtx, cfg, pending)
	case protocol.SessionModeRelay:
		bridge, err = a.acceptRelay(tunnelCtx, cfg, pending)
	default:
		a.logs.Warn("bridge", "Unsupported session mode %q", pending.Mode)
		return
	}
	if err != nil {
		if tunnelCtx.Err() == nil {
			switch {
			case errors.Is(err, transport.ErrRelayBindFailed):
				a.logs.Warn("bridge", "Session %s (%s) failed during relay bind", shortSess, pending.Mode)
			case errors.Is(err, context.DeadlineExceeded):
				a.logs.Warn("bridge", "Session %s (%s) timed out", shortSess, pending.Mode)
			default:
				a.logs.Warn("bridge", "Session %s (%s) handshake failed (%T)", shortSess, pending.Mode, err)
			}
		}
		return
	}
	if !a.establishTunnel(tunnel, bridge.path) {
		bridge.close()
		return
	}

	a.serveBridge(tunnelCtx, shortSess, pending.Mode, bridge)
}

func (a *Agent) serveBridge(ctx context.Context, id, mode string, bridge acceptedBridge) {
	start := time.Now()
	alpn := bridge.conn.ConnectionState().TLS.NegotiatedProtocol
	media := "QUIC"
	if transport.IsDirectMedia(bridge.conn) {
		media = "Direct AEAD"
	}
	a.logs.Info("bridge", "Session %s established mode=%s path=%q media=%q alpn=%s", id, mode, bridge.path, media, alpn)
	serveFn := transport.ServeHost
	if a.opts.ServeConnOverride != nil {
		serveFn = a.opts.ServeConnOverride
	}
	outcome := "closed"
	err := serveFn(bridge.conn)
	duration := time.Since(start).Round(time.Millisecond)
	if ctx.Err() != nil {
		outcome = "cancelled"
	} else if err != nil {
		outcome = fmt.Sprintf("error (%T)", err)
	}
	bridge.close()
	stats := bridge.traffic()
	a.logs.Info("bridge", "Session %s ended mode=%s path=%q media=%q alpn=%s duration=%s outer_rx_bytes=%d outer_tx_bytes=%d outer_rx_packets=%d outer_tx_packets=%d outcome=%q",
		id, mode, bridge.path, media, alpn, duration, stats.RxBytes, stats.TxBytes, stats.RxPackets, stats.TxPackets, outcome)
}

func (a *Agent) acceptICE(ctx context.Context, cfg HostConfig, pending *protocol.PendingSession) (acceptedBridge, error) {
	if pending.ICEOffer == nil {
		return acceptedBridge{}, errors.New("missing ICE offer")
	}
	stunURL := ""
	if !a.opts.AllowLoopbackICE {
		if u, err := url.Parse(cfg.ServerURL); err == nil && u.Hostname() != "" {
			port := cfg.STUNPort
			if port <= 0 {
				port = protocol.DefaultSTUNPort
			}
			stunURL = "stun:" + net.JoinHostPort(u.Hostname(), fmt.Sprintf("%d", port))
		}
	}
	sess, err := transport.NewICESessionContext(ctx, stunURL, a.opts.AllowLoopbackICE)
	if err != nil {
		return acceptedBridge{}, err
	}
	answer, err := sess.Gather(4 * time.Second)
	if err != nil {
		sess.Close()
		return acceptedBridge{}, fmt.Errorf("ICE gather: %w", err)
	}
	ansCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	err = a.doJSON(ansCtx, a.httpClient, "POST",
		cfg.ServerURL+"/api/v2/hosts/"+cfg.HostID+"/sessions/"+pending.ID+"/answer",
		cfg.HostToken,
		protocol.SessionAnswerRequest{ICEAnswer: &answer},
		nil,
	)
	cancel()
	if err != nil {
		sess.Close()
		return acceptedBridge{}, fmt.Errorf("submit ICE answer: %w", err)
	}
	conn, err := sess.Connect(*pending.ICEOffer, false, 10*time.Second)
	if err != nil {
		sess.Close()
		return acceptedBridge{}, err
	}
	return acceptedBridge{conn, "ICE P2P", sess.Close, sess.OuterTraffic}, nil
}

func (a *Agent) acceptRelay(ctx context.Context, cfg HostConfig, pending *protocol.PendingSession) (acceptedBridge, error) {
	if pending.Relay == nil {
		return acceptedBridge{}, errors.New("missing relay ticket")
	}
	rt := pending.Relay
	sess, err := transport.NewRelaySessionContext(ctx)
	if err != nil {
		return acceptedBridge{}, err
	}
	ansCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	err = a.doJSON(ansCtx, a.httpClient, "POST",
		cfg.ServerURL+"/api/v2/hosts/"+cfg.HostID+"/sessions/"+pending.ID+"/answer",
		cfg.HostToken,
		protocol.SessionAnswerRequest{
			RelayAnswer: &protocol.RelayAnswer{Fingerprint: sess.Fingerprint()},
		},
		nil,
	)
	cancel()
	if err != nil {
		sess.Close()
		return acceptedBridge{}, fmt.Errorf("submit relay answer: %w", err)
	}

	targets := candidateRelayTargets(cfg.ServerURL, rt)
	if len(targets) == 0 {
		sess.Close()
		return acceptedBridge{}, errors.New("no relay UDP address available")
	}

	var lastErr error
	for _, target := range targets {
		if ctx.Err() != nil {
			lastErr = ctx.Err()
			break
		}
		conn, err := sess.Connect(target, rt.SessionID, rt.Token, rt.PeerFingerprint, protocol.RelayRoleHost, 6*time.Second)
		if err == nil {
			label := "UDP Relay (IPv4)"
			if strings.Contains(sess.SelectedPath(), "udp6") {
				label = "UDP Relay (IPv6)"
			}
			return acceptedBridge{conn, label, sess.Close, sess.OuterTraffic}, nil
		}
		lastErr = err
		if !errors.Is(err, transport.ErrRelayBindFailed) {
			// A post-bind failure closes the shared ticket across both address families.
			break
		}
	}
	sess.Close()
	return acceptedBridge{}, lastErr
}

func candidateRelayTargets(serverURL string, rt *protocol.RelayTicket) []string {
	port := rt.Port
	if port <= 0 {
		port = protocol.DefaultRelayPort
	}
	portStr := fmt.Sprintf("%d", port)
	var out []string
	if strings.TrimSpace(rt.IPv4) != "" {
		out = append(out, net.JoinHostPort(strings.TrimSpace(rt.IPv4), portStr))
	}
	if strings.TrimSpace(rt.IPv6) != "" {
		out = append(out, net.JoinHostPort(strings.TrimSpace(rt.IPv6), portStr))
	}
	if len(out) == 0 {
		if u, err := url.Parse(serverURL); err == nil && u.Hostname() != "" {
			out = append(out, net.JoinHostPort(u.Hostname(), portStr))
		}
	}
	return out
}

func shortID(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

func (a *Agent) validateServerURL(raw string) (string, error) {
	if a.opts.AllowHTTPForTest {
		trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
		if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
			return trimmed, nil
		}
		return "", errors.New("invalid test server URL")
	}
	return protocol.ValidateHTTPSURL(raw)
}

func (a *Agent) doJSON(ctx context.Context, client *http.Client, method, targetURL, bearer string, reqBody any, out any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, protocol.MaxBodyBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errBody struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &errBody) == nil && errBody.Error != "" {
			return fmt.Errorf("HTTP %d: %s", resp.StatusCode, errBody.Error)
		}
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if out != nil {
		if len(bytes.TrimSpace(raw)) == 0 {
			return errors.New("unexpected empty JSON response body")
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}
