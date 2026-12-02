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
	"strings"
	"sync"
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

type AgentStatus struct {
	Config         PublicConfig   `json:"config"`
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

	mu             sync.RWMutex
	cfg            HostConfig
	serverOnline   bool
	serverRTTMs    int64
	serverErr      string
	activeTunnels  map[string]ActiveTunnel
	lastRouteLabel string
	lastSessionAt  int64

	loopMu     sync.Mutex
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
	baseTransport.Proxy = nil // Never hijack local/relay signaling through system proxies.

	noRedirect := func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	logs := NewLogBuffer(300, opts.LogPath)
	rootCtx, rootCancel := context.WithCancel(context.Background())

	a := &Agent{
		opts:          opts,
		logs:          logs,
		cfg:           cfg,
		activeTunnels: make(map[string]ActiveTunnel),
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
	a.rootCancel()
	a.loopMu.Lock()
	if a.runCancel != nil {
		a.runCancel()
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
		tunnels = append(tunnels, t)
	}
	status := AgentStatus{
		Config:         a.cfg.Public(),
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

	a.mu.RLock()
	existingID := a.cfg.HostID
	a.mu.RUnlock()

	var resp protocol.EnrollHostResponse
	err = a.doJSON(ctx, a.httpClient, "POST", cleanURL+"/api/v2/hosts/enroll", enrollToken, protocol.EnrollHostRequest{
		HostID:           existingID,
		Name:             cleanName,
		ApolloCertSHA256: cleanCert,
	}, &resp)
	if err != nil {
		a.logs.Error("enroll", "Host enrollment failed: %v", err)
		return PublicConfig{}, err
	}

	a.mu.Lock()
	a.cfg.ServerURL = cleanURL
	a.cfg.HostID = resp.HostID
	a.cfg.HostName = cleanName
	a.cfg.HostToken = resp.HostToken
	a.cfg.ApolloCertSHA256 = cleanCert
	a.cfg.STUNPort = resp.STUNPort
	a.cfg.RelayPort = resp.RelayPort
	a.cfg.RelayIPv4 = resp.RelayIPv4
	a.cfg.RelayIPv6 = resp.RelayIPv6
	newCfg := a.cfg
	a.mu.Unlock()

	if err := SaveConfig(a.opts.ConfigPath, newCfg); err != nil {
		return PublicConfig{}, fmt.Errorf("save host config: %w", err)
	}
	a.logs.Info("enroll", "Enrolled host %s (%s) with server", newCfg.HostName, newCfg.HostID)
	a.restartWorkers()
	return newCfg.Public(), nil
}

func (a *Agent) UpdateSettings(wlanAlias string, enableSmallCursor, enableAutoLock bool, autoLockDelaySec int) (PublicConfig, error) {
	if autoLockDelaySec < 0 || autoLockDelaySec > 300 {
		return PublicConfig{}, errors.New("auto_lock_delay_sec must be 0..300")
	}
	a.mu.Lock()
	a.cfg.WlanAlias = strings.TrimSpace(wlanAlias)
	a.cfg.EnableSmallCursor = enableSmallCursor
	a.cfg.EnableAutoLock = enableAutoLock
	a.cfg.AutoLockDelaySec = autoLockDelaySec
	newCfg := a.cfg
	a.mu.Unlock()

	if err := SaveConfig(a.opts.ConfigPath, newCfg); err != nil {
		return PublicConfig{}, err
	}
	a.lanPub.SetPreferredAlias(newCfg.WlanAlias)
	a.logs.Info("config", "Updated host settings (small_cursor=%v, auto_lock=%v, delay=%ds)", enableSmallCursor, enableAutoLock, autoLockDelaySec)
	return newCfg.Public(), nil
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
	a.logs.Warn("pair", "Revoked client %s...", cleanFP[:12])
	return nil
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
	a.mu.Lock()
	a.serverRTTMs = rtt
	a.mu.Unlock()
	return rtt, nil
}

func (a *Agent) restartWorkers() {
	a.loopMu.Lock()
	if a.runCancel != nil {
		a.runCancel()
	}
	a.loopMu.Unlock()
	a.wg.Wait()

	cfg := a.Config()
	if !cfg.IsEnrolled() {
		a.logs.Info("agent", "Host not yet enrolled; waiting for server onboarding")
		return
	}

	runCtx, cancel := context.WithCancel(a.rootCtx)
	a.loopMu.Lock()
	a.runCancel = cancel
	a.loopMu.Unlock()

	a.wg.Add(2)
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
	slots := make(chan struct{}, 2)
	a.logs.Info("signal", "Connected signaling worker for host %s", a.Config().HostID)
	wasOffline := false

	for {
		if ctx.Err() != nil {
			return
		}
		cfg := a.Config()
		start := time.Now()
		var resp protocol.PendingSessionResponse
		err := a.doJSON(ctx, a.pollClient, "GET", cfg.ServerURL+"/api/v2/hosts/"+cfg.HostID+"/sessions/pending", cfg.HostToken, nil, &resp)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			a.mu.Lock()
			a.serverOnline = false
			a.serverErr = err.Error()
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
		if resp.Pending != nil {
			a.serverRTTMs = time.Since(start).Milliseconds()
		}
		a.mu.Unlock()
		if wasOffline {
			a.logs.Info("signal", "Server signaling restored")
			wasOffline = false
		}
		// Measure quick health RTT on first connect if not yet measured.
		if a.Snapshot().ServerRTTMs == 0 {
			go func() {
				pCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				_, _ = a.ProbeServerHealth(pCtx)
			}()
		}

		if resp.Pending == nil {
			continue
		}
		select {
		case slots <- struct{}{}:
			pending := resp.Pending
			go func() {
				defer func() { <-slots }()
				a.handlePending(ctx, cfg, pending)
			}()
		default:
			a.logs.Warn("signal", "Ignoring incoming session %s: both bridge slots busy", resp.Pending.ID[:8])
		}
	}
}

func (a *Agent) handlePending(ctx context.Context, cfg HostConfig, pending *protocol.PendingSession) {
	shortClient := pending.ClientCertSHA256
	if len(shortClient) > 12 {
		shortClient = shortClient[:12]
	}
	a.logs.Info("bridge", "Incoming %s session %s from client %s", pending.Mode, pending.ID[:8], shortClient)

	var (
		conn      *quic.Conn
		pathLabel string
		closeFn   func()
		err       error
	)

	switch pending.Mode {
	case protocol.SessionModeICE:
		conn, pathLabel, closeFn, err = a.acceptICE(ctx, cfg, pending)
	case protocol.SessionModeRelay:
		conn, pathLabel, closeFn, err = a.acceptRelay(ctx, cfg, pending)
	default:
		a.logs.Warn("bridge", "Unsupported session mode %q", pending.Mode)
		return
	}
	if err != nil {
		a.logs.Warn("bridge", "Session %s (%s) failed: %v", pending.ID[:8], pending.Mode, err)
		return
	}
	defer closeFn()

	tunnel := ActiveTunnel{
		SessionID:        pending.ID,
		Mode:             pending.Mode,
		Path:             pathLabel,
		ClientCertPrefix: shortClient,
		StartedAt:        time.Now().Unix(),
	}
	a.mu.Lock()
	a.activeTunnels[pending.ID] = tunnel
	a.lastRouteLabel = pathLabel
	a.lastSessionAt = tunnel.StartedAt
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.activeTunnels, pending.ID)
		a.mu.Unlock()
	}()

	a.logs.Info("bridge", "Session %s established via %s", pending.ID[:8], pathLabel)
	serveFn := transport.ServeHost
	if a.opts.ServeConnOverride != nil {
		serveFn = a.opts.ServeConnOverride
	}
	if err := serveFn(conn); err != nil && ctx.Err() == nil {
		a.logs.Info("bridge", "Session %s ended: %v", pending.ID[:8], err)
	}
}

func (a *Agent) acceptICE(ctx context.Context, cfg HostConfig, pending *protocol.PendingSession) (*quic.Conn, string, func(), error) {
	if pending.ICEOffer == nil {
		return nil, "", nil, errors.New("missing ICE offer")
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
	sess, err := transport.NewICESession(stunURL, a.opts.AllowLoopbackICE)
	if err != nil {
		return nil, "", nil, err
	}
	answer, err := sess.Gather(4 * time.Second)
	if err != nil {
		sess.Close()
		return nil, "", nil, fmt.Errorf("ICE gather: %w", err)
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
		return nil, "", nil, fmt.Errorf("submit ICE answer: %w", err)
	}
	conn, err := sess.Connect(*pending.ICEOffer, false, 10*time.Second)
	if err != nil {
		sess.Close()
		return nil, "", nil, err
	}
	return conn, "ICE " + sess.SelectedPath(), sess.Close, nil
}

func (a *Agent) acceptRelay(ctx context.Context, cfg HostConfig, pending *protocol.PendingSession) (*quic.Conn, string, func(), error) {
	if pending.Relay == nil {
		return nil, "", nil, errors.New("missing relay ticket")
	}
	rt := pending.Relay
	sess, err := transport.NewRelaySession()
	if err != nil {
		return nil, "", nil, err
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
		return nil, "", nil, fmt.Errorf("submit relay answer: %w", err)
	}

	targets := candidateRelayTargets(cfg.ServerURL, rt)
	if len(targets) == 0 {
		sess.Close()
		return nil, "", nil, errors.New("no relay UDP address available")
	}

	var lastErr error
	for _, target := range targets {
		conn, err := sess.Connect(target, rt.SessionID, rt.Token, rt.PeerFingerprint, protocol.RelayRoleHost, 6*time.Second)
		if err == nil {
			return conn, sess.SelectedPath(), sess.Close, nil
		}
		lastErr = err
	}
	sess.Close()
	return nil, "", nil, lastErr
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
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}
