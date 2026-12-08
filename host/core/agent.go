package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"audesk/host/lan"
	hostwg "audesk/host/wg"
	"audesk/protocol"
	"audesk/transport"
)

type AgentStatus struct {
	WireGuard       hostwg.TunnelStatus         `json:"wireguard"`
	ServerWireGuard protocol.HostStatusResponse `json:"server_wireguard"`
	Config          PublicConfig                `json:"config"`
	ConfigVersion   uint64                      `json:"config_version"`
	ServerOnline    bool                        `json:"server_online"`
	ServerRTTMs     int64                       `json:"server_rtt_ms"`
	ServerError     string                      `json:"server_error,omitempty"`
	LAN             lan.Status                  `json:"lan"`
	SandboxMode     bool                        `json:"sandbox_mode"`
}

type AgentOptions struct {
	TunnelManager          hostwg.Manager
	ConfigPath             string
	LogPath                string
	LANProbePort           int
	AllowHTTPForTest       bool
	SandboxMode            bool
	EnableP2P              bool
	CursorSource           transport.CursorSource
	RelaySessionVerifier   RelaySessionVerifier
	ProbeLocalStreamActive        func() bool
	RelayCursorMinInterval        time.Duration
	RelayCursorKeepalive          time.Duration
	RelayCursorActivePollInterval time.Duration
}

type Agent struct {
	tunnel        hostwg.Manager
	tunnelMu      sync.Mutex
	tunnelStatus  hostwg.TunnelStatus
	serverWG      protocol.HostStatusResponse
	opts          AgentOptions
	logs          *LogBuffer
	httpClient    *http.Client
	lanPub            *lan.Publisher
	statusWake        chan struct{}
	lanStreamChange   chan struct{}
	relayDemandCh     chan protocol.RelayCursorDemand
	relayCursorActive atomic.Bool
	lanCursorActive   atomic.Bool

	streamProbeMu     sync.Mutex
	streamProbeEpoch  uint64
	streamProbeValid  bool
	streamProbeActive bool
	streamProbeAt     time.Time

	cfgWriteMu sync.Mutex // Serializes config mutations + disk persistence + worker restart (#18)

	mu           sync.RWMutex
	cfg          HostConfig
	cfgVersion   uint64
	serverOnline bool
	serverRTTMs  int64
	serverErr    string

	loopMu     sync.Mutex
	stopped    bool
	rootCtx    context.Context
	rootCancel context.CancelFunc
	runCancel  context.CancelFunc
	wg         sync.WaitGroup
}

func NewAgent(opts AgentOptions) (*Agent, error) {
	opts.SandboxMode = opts.SandboxMode || opts.TunnelManager == nil
	if opts.ConfigPath == "" {
		if opts.SandboxMode {
			base, err := os.UserConfigDir()
			if err != nil {
				return nil, fmt.Errorf("locate sandbox data directory: %w", err)
			}
			opts.ConfigPath = filepath.Join(base, "AuDeskHostSandbox", DefaultConfigFileName)
		} else {
			opts.ConfigPath = DefaultConfigPath()
		}
	}
	if opts.SandboxMode {
		root, err := filepath.Abs(DefaultDataDir)
		if err != nil {
			return nil, err
		}
		for _, path := range []string{opts.ConfigPath, opts.LogPath} {
			if path == "" {
				continue
			}
			absolute, err := filepath.Abs(path)
			if err != nil {
				return nil, err
			}
			if strings.EqualFold(absolute, root) || strings.HasPrefix(strings.ToLower(absolute), strings.ToLower(root)+string(os.PathSeparator)) {
				return nil, errors.New("sandbox cannot use the AuDesk service data directory")
			}
		}
	}
	if opts.LANProbePort == 0 {
		opts.LANProbePort = protocol.DefaultProbePort
		if opts.SandboxMode {
			opts.LANProbePort = 49117
		}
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
		opts:            opts,
		logs:            logs,
		cfg:             cfg,
		cfgVersion:      1,
		rootCtx:         rootCtx,
		rootCancel:      rootCancel,
		statusWake:      make(chan struct{}, 1),
		lanStreamChange: make(chan struct{}, 1),
		relayDemandCh:   make(chan protocol.RelayCursorDemand, 1),
		httpClient: &http.Client{
			Transport:     baseTransport,
			Timeout:       12 * time.Second,
			CheckRedirect: noRedirect,
		},
	}

	a.tunnel = opts.TunnelManager
	if opts.SandboxMode {
		a.tunnel = hostwg.NewDryRun(filepath.Dir(CredentialsPathFor(opts.ConfigPath)))
	}
	var lanStreamProbe func() bool
	if opts.ProbeLocalStreamActive != nil {
		lanStreamProbe = a.probeLocalStreamActive
	}
	a.lanPub = lan.NewPublisherWithCursor(opts.LANProbePort, cfg.WlanAlias, a.publishLAN, func(level, msg string) {
		a.logs.Log(level, "lan", "%s", msg)
	}, lan.CursorConfig{
		CursorSource:    opts.CursorSource,
		IsStreamActive:  lanStreamProbe,
		OnActiveChanged: a.lanCursorActive.Store,
		StreamChange:    a.lanStreamChange,
	})
	return a, nil
}

func (a *Agent) SetRelaySessionVerifier(verifier RelaySessionVerifier) {
	a.loopMu.Lock()
	a.opts.RelaySessionVerifier = verifier
	a.loopMu.Unlock()
}

func (a *Agent) Start() {
	a.restartWorkers()
}

func (a *Agent) Stop() {
	a.loopMu.Lock()
	a.stopped = true
	a.rootCancel()
	a.stopWorkersLocked()
	a.loopMu.Unlock()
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
	status := AgentStatus{
		Config:          a.cfg.Public(),
		ConfigVersion:   a.cfgVersion,
		ServerOnline:    a.serverOnline,
		ServerRTTMs:     a.serverRTTMs,
		ServerError:     a.serverErr,
		LAN:             a.lanPub.Status(),
		WireGuard:       a.tunnelStatus,
		ServerWireGuard: a.serverWG,
		SandboxMode:     a.opts.SandboxMode,
	}
	a.mu.RUnlock()
	return status
}

func (a *Agent) Enroll(ctx context.Context, serverURL, enrollToken, hostName, apolloCertSHA256 string, apolloHTTPPort int) (PublicConfig, error) {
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
	if apolloHTTPPort == 0 {
		apolloHTTPPort = protocol.DefaultApolloHTTPPort
	}
	if _, err := protocol.ApolloPorts(apolloHTTPPort); err != nil {
		return PublicConfig{}, err
	}
	a.cfgWriteMu.Lock()
	defer a.cfgWriteMu.Unlock()

	candidate := a.Config()
	rotating := candidate.IsEnrolled()
	if rotating && candidate.ServerURL != cleanURL {
		return PublicConfig{}, errors.New("unenroll before changing the server")
	}
	enrollToken = strings.TrimSpace(enrollToken)
	if !rotating && len(enrollToken) < 16 {
		return PublicConfig{}, errors.New("enroll token is too short")
	}
	if candidate.WGPrivateKey == "" {
		candidate.WGPrivateKey, candidate.WGPublicKey, err = hostwg.GenerateKeyPair()
	} else {
		candidate.WGPublicKey, err = hostwg.PublicKey(candidate.WGPrivateKey)
	}
	if err != nil {
		return PublicConfig{}, err
	}
	// Save a newly generated key before the network call so a failed deployment can be retried.
	if !rotating && a.Config().WGPrivateKey == "" {
		baseline := a.Config()
		baseline.WGPrivateKey, baseline.WGPublicKey = candidate.WGPrivateKey, candidate.WGPublicKey
		if err := SaveConfig(a.opts.ConfigPath, baseline); err != nil {
			return PublicConfig{}, err
		}
		a.setConfig(baseline)
	}

	var resp protocol.EnrollHostResponse
	if rotating {
		err = a.doJSON(ctx, a.httpClient, "POST", cleanURL+"/api/v2/hosts/"+candidate.HostID+"/rotate", candidate.HostToken,
			protocol.RotateHostRequest{Name: cleanName, ApolloCertSHA256: cleanCert, WGPublicKey: candidate.WGPublicKey, ApolloHTTPPort: apolloHTTPPort}, &resp)
	} else {
		err = a.doJSON(ctx, a.httpClient, "POST", cleanURL+"/api/v2/hosts/enroll", enrollToken,
			protocol.EnrollHostRequest{Name: cleanName, ApolloCertSHA256: cleanCert, WGPublicKey: candidate.WGPublicKey, ApolloHTTPPort: apolloHTTPPort}, &resp)
	}
	if err != nil {
		return PublicConfig{}, err
	}
	if err := validateAssignment(resp, apolloHTTPPort); err != nil {
		return PublicConfig{}, err
	}
	if rotating && resp.HostID != candidate.HostID {
		return PublicConfig{}, errors.New("rotation returned a different host")
	}

	candidate.ServerURL, candidate.HostID, candidate.HostName, candidate.HostToken = cleanURL, resp.HostID, cleanName, resp.HostToken
	candidate.ApolloCertSHA256, candidate.ApolloHTTPPort = cleanCert, resp.ApolloHTTPPort
	candidate.WGServerPublicKey, candidate.WGServerIP = resp.WGServerPublicKey, resp.WGServerIP
	candidate.WGEndpointIPv4, candidate.WGEndpointIPv6 = resp.WGEndpointIPv4, resp.WGEndpointIPv6
	candidate.WGAssignedIP, candidate.WGMTU = resp.WGAssignedIP, resp.WGMTU
	candidate.RelayIPv4, candidate.RelayIPv6, candidate.RelayPortOffset = resp.RelayIPv4, resp.RelayIPv6, resp.RelayPortOffset
	if candidate.tunnelConfig(candidate.WGEndpointFamily).Endpoint == "" {
		candidate.WGEndpointFamily = "auto"
	}
	if _, err := hostwg.RenderConfig(candidate.tunnelConfig(candidate.WGEndpointFamily)); err != nil {
		return PublicConfig{}, err
	}

	// Keep the last persisted credential in memory until both config files
	// have been saved. The server accepts that credential for rotation retries.
	if err := SaveConfig(a.opts.ConfigPath, candidate); err != nil {
		if !rotating {
			cleanup, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			err = errors.Join(err, a.doJSON(cleanup, a.httpClient, "DELETE", cleanURL+"/api/v2/hosts/"+candidate.HostID, candidate.HostToken, nil, nil))
		}
		return PublicConfig{}, fmt.Errorf("save host config: %w", err)
	}
	a.setConfig(candidate)
	a.restartWorkers()
	a.logs.Info("enroll", "Saved WireGuard enrollment for %s", candidate.HostName)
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
	a.logs.Warn("pair", "Revoked control-plane device %s", shortID(cleanFP, 12))
	return nil
}

func shortID(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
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
	defer a.loopMu.Unlock()
	if a.stopped || a.rootCtx.Err() != nil {
		return
	}
	a.stopWorkersLocked()
	cfg := a.Config()
	if !cfg.IsEnrolled() {
		return
	}
	runCtx, cancel := context.WithCancel(a.rootCtx)
	a.runCancel = cancel
	a.wg.Add(2)
	go func() { defer a.wg.Done(); a.lanPub.Run(runCtx) }()
	go func() { defer a.wg.Done(); a.wgLoop(runCtx, cfg) }()
	if a.opts.EnableP2P {
		a.wg.Go(func() { a.runP2P(runCtx, cfg) })
	}
	if a.relayCursorEnabled() {
		a.wg.Go(func() { a.runRelayCursor(runCtx, cfg) })
	}
}

func (a *Agent) stopWorkersLocked() {
	if a.runCancel != nil {
		a.runCancel()
		a.runCancel = nil
	}
	a.wg.Wait()
}

func (a *Agent) publishLAN(ctx context.Context, req protocol.LanRoutePublish) error {
	cfg := a.Config()
	if !cfg.IsEnrolled() {
		return nil
	}
	return a.doJSON(ctx, a.httpClient, "PUT", cfg.ServerURL+"/api/v2/hosts/"+cfg.HostID+"/lan", cfg.HostToken, req, nil)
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

type httpStatusError struct {
	code    int
	message string
	rawBody []byte
}

func (e *httpStatusError) Error() string {
	if e.message == "" {
		return fmt.Sprintf("HTTP %d", e.code)
	}
	return fmt.Sprintf("HTTP %d: %s", e.code, e.message)
}

func (a *Agent) doJSON(ctx context.Context, client *http.Client, method, targetURL, bearer string, reqBody any, out any) error {
	return a.doJSONWithHeaders(ctx, client, method, targetURL, bearer, nil, reqBody, out)
}

func (a *Agent) doJSONWithHeaders(ctx context.Context, client *http.Client, method, targetURL, bearer string, headers map[string]string, reqBody any, out any) error {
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
	for k, v := range headers {
		req.Header.Set(k, v)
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
		_ = json.Unmarshal(raw, &errBody)
		return &httpStatusError{code: resp.StatusCode, message: errBody.Error, rawBody: raw}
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
