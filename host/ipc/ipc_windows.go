//go:build windows

package ipc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"audesk/host/core"
	"audesk/host/lan"
	"audesk/host/syswin"
	"audesk/protocol"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const (
	DefaultPipeName = `\\.\pipe\audesk-host-ipc`
	SandboxPipeName = `\\.\pipe\audesk-host-sandbox-ipc`
	// Default elevated SDDL grants access strictly to SYSTEM + Built-in Administrators (#05).
	// Never grants broad Interactive Users (IU); an optional single verified user SID may be appended.
	adminOnlyPipeSDDL = "D:P(A;;GA;;;SY)(A;;GA;;;BA)"
)

var validUserSID = regexp.MustCompile(`^S-1-5-21-[0-9]+-[0-9]+-[0-9]+-[0-9]+$`)

func BuildPipeSDDL(operatorSID string) string {
	sid := strings.TrimSpace(operatorSID)
	if !validUserSID.MatchString(sid) {
		return adminOnlyPipeSDDL
	}
	winSID, err := windows.StringToSid(sid)
	if err != nil {
		return adminOnlyPipeSDDL
	}
	// Verify via LSA that the SID actually belongs to a single user account (not a group/alias, #05).
	if _, _, accType, err := winSID.LookupAccount(""); err != nil || accType != windows.SidTypeUser {
		return adminOnlyPipeSDDL
	}
	return adminOnlyPipeSDDL + "(A;;GA;;;" + sid + ")"
}

type StatusPayload struct {
	Agent         core.AgentStatus    `json:"agent"`
	Apollo        syswin.ApolloStatus `json:"apollo"`
	LANInterfaces []string            `json:"lan_interfaces"`
	ServicePID    int                 `json:"service_pid"`
	PipeName      string              `json:"pipe_name"`
	ApolloRestart RestartStatus       `json:"apollo_restart"`
}

type EnrollPayload struct {
	ApolloHTTPPort   int    `json:"apollo_http_port,omitempty"`
	ServerURL        string `json:"server_url"`
	EnrollToken      string `json:"enroll_token"`
	HostName         string `json:"host_name"`
	ApolloCertSHA256 string `json:"apollo_cert_sha256"`
}

type SettingsPayload struct {
	WlanAlias         string `json:"wlan_alias"`
	EnableSmallCursor bool   `json:"enable_small_cursor"`
	EnableAutoLock    bool   `json:"enable_auto_lock"`
	AutoLockDelaySec  int    `json:"auto_lock_delay_sec"`
}

type ActionOptions struct {
	Force    bool `json:"force"`
	WaitIdle bool `json:"wait_idle"`
}

type HookEventPayload struct {
	Event   string `json:"event"`
	Message string `json:"message,omitempty"`
}

type Server struct {
	pipeName      string
	agent         *core.Agent
	listener      net.Listener
	httpSrv       *http.Server
	apollo        syswin.ApolloWebSession
	actionMu      sync.Mutex
	restart       RestartStatus
	cancelRestart context.CancelFunc
	pairMu        sync.Mutex
}

func StartServer(pipeName string, agent *core.Agent) (*Server, error) {
	return StartServerWithOperator(pipeName, "", "", agent)
}

func StartServerWithOperator(pipeName, operatorSID, apolloSessionPath string, agent *core.Agent) (*Server, error) {
	sandbox := agent.Snapshot().SandboxMode
	if pipeName == "" {
		pipeName = DefaultPipeName
		if sandbox {
			pipeName = SandboxPipeName
		}
	}
	if sandbox && strings.EqualFold(pipeName, DefaultPipeName) {
		return nil, errors.New("sandbox mode cannot use the production IPC pipe")
	}
	pipeCfg := &winio.PipeConfig{
		InputBufferSize:  65536,
		OutputBufferSize: 65536,
		MessageMode:      false,
	}
	if sandbox || !syswin.IsElevated() {
		user, err := windows.GetCurrentProcessToken().GetTokenUser()
		if err != nil {
			return nil, fmt.Errorf("identify IPC user: %w", err)
		}
		pipeCfg.SecurityDescriptor = "D:P(A;;GA;;;" + user.User.Sid.String() + ")"
	} else {
		pipeCfg.SecurityDescriptor = BuildPipeSDDL(operatorSID)
	}
	ln, err := winio.ListenPipe(pipeName, pipeCfg)
	if err != nil {
		return nil, fmt.Errorf("listen IPC pipe %s: %w", pipeName, err)
	}

	s := &Server{
		pipeName: pipeName,
		agent:    agent,
		listener: ln,
	}
	if !sandbox && apolloSessionPath != "" {
		if err := s.apollo.Restore(apolloSessionPath); err != nil {
			agent.LogBuffer().Warn("apollo", "Could not restore the saved Apollo management session")
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", s.handleStatus)
	mux.HandleFunc("GET /logs", s.handleLogs)
	mux.HandleFunc("POST /enroll", s.handleEnroll)
	mux.HandleFunc("POST /wireguard/reconnect", s.handleReconnect)
	mux.HandleFunc("DELETE /enroll", s.handleUnenroll)
	mux.HandleFunc("POST /settings", s.handleSettings)
	mux.HandleFunc("POST /pair-code", s.handlePairCode)
	mux.HandleFunc("GET /clients", s.handleClients)
	mux.HandleFunc("GET /devices", s.handleDevices)
	mux.HandleFunc("DELETE /clients/{id}", s.handleRevokeClient)
	mux.HandleFunc("POST /apollo/session", s.handleApolloLogin)
	mux.HandleFunc("DELETE /apollo/session", s.handleApolloLogout)
	mux.HandleFunc("POST /actions/probe-server", s.handleProbeServer)
	mux.HandleFunc("POST /actions/restart-apollo", s.handleRestartApollo)
	mux.HandleFunc("DELETE /actions/restart-apollo", s.handleCancelApolloRestart)
	mux.HandleFunc("POST /actions/reset-vdd", s.handleResetVDD)
	mux.HandleFunc("POST /actions/recover-display", s.handleRecoverDisplay)
	mux.HandleFunc("POST /events/hook", s.handleHookEvent)

	s.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		_ = s.httpSrv.Serve(ln)
	}()
	return s, nil
}

func (s *Server) ApolloSession() *syswin.ApolloWebSession {
	return &s.apollo
}

func (s *Server) Close() error {
	s.cancelPendingRestart()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.httpSrv.Shutdown(ctx)
	return s.listener.Close()
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	cands, _ := lan.ListCandidates()
	names := make([]string, 0, len(cands))
	seen := make(map[string]bool)
	for _, c := range cands {
		if !seen[c.Name] {
			seen[c.Name] = true
			names = append(names, c.Name)
		}
	}
	status := s.agent.Snapshot()
	ctx, cancel := context.WithTimeout(r.Context(), 1300*time.Millisecond)
	defer cancel()
	var web *syswin.ApolloWebSession
	if !status.SandboxMode {
		web = &s.apollo
	}
	writeJSON(w, http.StatusOK, StatusPayload{
		Agent:         status,
		Apollo:        syswin.ReadApolloStatus(ctx, web, status.SandboxMode),
		LANInterfaces: names,
		PipeName:      s.pipeName,
		ApolloRestart: s.restartSnapshot(),
	})
}

func (s *Server) handleLogs(w http.ResponseWriter, _ *http.Request) {
	entries := s.agent.Logs()
	if !s.agent.Snapshot().SandboxMode {
		native, err := syswin.ReadApolloLog(syswin.ApolloInstallDir())
		if err == nil {
			entries = append(entries, native...)
			sort.SliceStable(entries, func(i, j int) bool { return entries[i].Timestamp < entries[j].Timestamp })
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	var req EnrollPayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 32768)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid enroll JSON")
		return
	}
	s.pairMu.Lock()
	defer s.pairMu.Unlock()
	if strings.TrimSpace(req.ApolloCertSHA256) == "" {
		if fp, err := syswin.ReadApolloCertFingerprint("", s.agent.Snapshot().SandboxMode); err == nil {
			req.ApolloCertSHA256 = fp
		}
	}
	if req.ApolloHTTPPort == 0 {
		req.ApolloHTTPPort = syswin.ApolloHTTPPort(syswin.ApolloInstallDir())
	}
	pub, err := s.agent.Enroll(r.Context(), req.ServerURL, req.EnrollToken, req.HostName, req.ApolloCertSHA256, req.ApolloHTTPPort)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, pub)
}

type ReconnectPayload struct {
	Family string `json:"family"`
}

func (s *Server) handleReconnect(w http.ResponseWriter, r *http.Request) {
	var payload ReconnectPayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&payload); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid reconnect JSON")
		return
	}
	out, err := s.agent.Reconnect(payload.Family)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleUnenroll(w http.ResponseWriter, r *http.Request) {
	s.pairMu.Lock()
	defer s.pairMu.Unlock()
	if err := s.agent.Unenroll(r.Context(), r.URL.Query().Get("force") == "1"); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	var req SettingsPayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 16384)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid settings JSON")
		return
	}
	pub, err := s.agent.UpdateSettings(req.WlanAlias, req.EnableSmallCursor, req.EnableAutoLock, req.AutoLockDelaySec)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, pub)
}

func (s *Server) handlePairCode(w http.ResponseWriter, r *http.Request) {
	var req protocol.CreatePairCodeRequest
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
	resp, err := s.agent.CreatePairCode(r.Context(), req.TTLSeconds)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleClients(w http.ResponseWriter, r *http.Request) {
	clients, err := s.agent.ListClients(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.agent.Snapshot().SandboxMode {
		fingerprints := make([]string, 0, len(clients))
		for _, client := range clients {
			fingerprints = append(fingerprints, client.ClientCertSHA256)
		}
		pairs, _ := s.apollo.ClientPairs(r.Context(), fingerprints)
		for i := range clients {
			clients[i].ApolloPairing = pairs[clients[i].ClientCertSHA256]
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"clients": clients})
}

func (s *Server) handleRevokeClient(w http.ResponseWriter, r *http.Request) {
	if s.agent.Snapshot().SandboxMode {
		writeErr(w, http.StatusForbidden, "Apollo device management is disabled in sandbox mode")
		return
	}
	fingerprint, err := protocol.NormalizeFingerprint(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid client certificate fingerprint")
		return
	}
	s.pairMu.Lock()
	defer s.pairMu.Unlock()
	clients, err := s.agent.ListClients(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "could not confirm AuDesk device authorization")
		return
	}
	authorized := false
	for _, client := range clients {
		if client.ClientCertSHA256 == fingerprint {
			authorized = true
			break
		}
	}
	if !authorized {
		writeErr(w, http.StatusNotFound, "device is no longer authorized by AuDesk")
		return
	}
	if err := s.apollo.RevokeClient(r.Context(), fingerprint); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err := s.agent.RevokeClient(r.Context(), fingerprint); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"revoked": true})
}

func (s *Server) handleProbeServer(w http.ResponseWriter, r *http.Request) {
	rtt, err := s.agent.ProbeServerHealth(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"rtt_ms": rtt})
}

func (s *Server) handleResetVDD(w http.ResponseWriter, r *http.Request) {
	if s.agent.Snapshot().SandboxMode {
		writeErr(w, http.StatusForbidden, "Apollo and display actions are disabled in sandbox mode")
		return
	}
	var opt ActionOptions
	if !decodeAction(w, r, &opt) {
		return
	}
	s.actionMu.Lock()
	defer s.actionMu.Unlock()
	if s.restart.State == "running" {
		writeErr(w, http.StatusConflict, "Apollo restart is in progress")
		return
	}
	if err := syswin.CheckApolloAction(r.Context(), &s.apollo, opt.Force); err != nil {
		writeApolloActionError(w, err)
		return
	}
	if err := syswin.RestartSudoVDA(r.Context()); err != nil {
		writeApolloActionError(w, err)
		return
	}
	s.agent.LogBuffer().Info("display", "SudoMaker virtual display adapter restarted")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleRecoverDisplay(w http.ResponseWriter, _ *http.Request) {
	writeErr(w, http.StatusForbidden, "display recovery must run in the interactive AuDesk window")
}

func (s *Server) handleHookEvent(w http.ResponseWriter, r *http.Request) {
	var ev HookEventPayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&ev); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid hook event")
		return
	}
	allowed := map[string]bool{
		"cursor_small": true, "cursor_restore": true,
		"lock_pause": true, "lock_end": true, "lock_cancel": true,
		"display_recover": true,
	}
	if !allowed[ev.Event] {
		writeErr(w, http.StatusBadRequest, "unsupported hook event")
		return
	}
	s.agent.LogBuffer().Info("hook", "%s: %s", ev.Event, core.SanitizeLogMessage(ev.Message))
	if ev.Event == "lock_cancel" {
		s.agent.NotifyStreamActivity()
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// Client communicates with audesk-host-service over the local Named Pipe.
type Client struct {
	pipeName string
	http     *http.Client
}

func NewClient(pipeName string) *Client {
	if pipeName == "" {
		pipeName = DefaultPipeName
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			timeout := 2 * time.Second
			return winio.DialPipe(pipeName, &timeout)
		},
	}
	return &Client{
		pipeName: pipeName,
		http:     &http.Client{Transport: transport, Timeout: 45 * time.Second},
	}
}

func (c *Client) Do(ctx context.Context, method, path string, reqBody any, out any) error {
	var body io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://audesk.local"+path, body)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var eb struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &eb) == nil && eb.Error != "" {
			return errors.New(eb.Error)
		}
		return fmt.Errorf("IPC HTTP %d", resp.StatusCode)
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (c *Client) GetStatus(ctx context.Context) (StatusPayload, error) {
	var out StatusPayload
	err := c.Do(ctx, "GET", "/status", nil, &out)
	return out, err
}

// CursorStreamPorts returns only the media ports the service attributed to
// Apollo. The interactive hook may lack access to the engine process.
func (c *Client) CursorStreamPorts() []uint16 {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	st, err := c.GetStatus(ctx)
	if err != nil || st.Agent.SandboxMode || !st.Agent.Config.EnableSmallCursor ||
		st.Apollo.StreamState != syswin.StreamActive || !st.Apollo.StreamActive {
		return nil
	}
	return st.Apollo.ActiveUDPPorts
}

func (c *Client) GetLogs(ctx context.Context) ([]core.LogEntry, error) {
	var out struct {
		Entries []core.LogEntry `json:"entries"`
	}
	err := c.Do(ctx, "GET", "/logs", nil, &out)
	return out.Entries, err
}

func (c *Client) ReconnectWireGuard(ctx context.Context, family string) error {
	return c.Do(ctx, "POST", "/wireguard/reconnect", ReconnectPayload{Family: family}, nil)
}

func (c *Client) Unenroll(ctx context.Context, forceLocal bool) error {
	path := "/enroll"
	if forceLocal {
		path += "?force=1"
	}
	return c.Do(ctx, "DELETE", path, nil, nil)
}

func (c *Client) Enroll(ctx context.Context, req EnrollPayload) (core.PublicConfig, error) {
	var out core.PublicConfig
	err := c.Do(ctx, "POST", "/enroll", req, &out)
	return out, err
}

func (c *Client) UpdateSettings(ctx context.Context, req SettingsPayload) (core.PublicConfig, error) {
	var out core.PublicConfig
	err := c.Do(ctx, "POST", "/settings", req, &out)
	return out, err
}

func (c *Client) CreatePairCode(ctx context.Context, ttlSeconds int) (protocol.CreatePairCodeResponse, error) {
	var out protocol.CreatePairCodeResponse
	err := c.Do(ctx, "POST", "/pair-code", protocol.CreatePairCodeRequest{TTLSeconds: ttlSeconds}, &out)
	return out, err
}

func (c *Client) ListClients(ctx context.Context) ([]protocol.ClientSummary, error) {
	var out struct {
		Clients []protocol.ClientSummary `json:"clients"`
	}
	err := c.Do(ctx, "GET", "/clients", nil, &out)
	return out.Clients, err
}

func (c *Client) RevokeClient(ctx context.Context, certSHA256 string) error {
	return c.Do(ctx, "DELETE", "/clients/"+certSHA256, nil, nil)
}

func (c *Client) ProbeServer(ctx context.Context) (int64, error) {
	var out struct {
		RTTMs int64 `json:"rtt_ms"`
	}
	err := c.Do(ctx, "POST", "/actions/probe-server", nil, &out)
	return out.RTTMs, err
}

func (c *Client) RestartApollo(ctx context.Context, force, waitIdle bool) error {
	return c.Do(ctx, "POST", "/actions/restart-apollo", ActionOptions{Force: force, WaitIdle: waitIdle}, nil)
}

func (c *Client) ResetVDD(ctx context.Context, force bool) error {
	return c.Do(ctx, "POST", "/actions/reset-vdd", ActionOptions{Force: force}, nil)
}

func (c *Client) RecoverDisplay(ctx context.Context) error {
	return c.Do(ctx, "POST", "/actions/recover-display", nil, nil)
}

func (c *Client) ReportHookEvent(ctx context.Context, event, message string) error {
	return c.Do(ctx, "POST", "/events/hook", HookEventPayload{Event: event, Message: message}, nil)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
