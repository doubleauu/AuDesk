package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"audesk/protocol"
	"audesk/server/gost"
	"audesk/server/ops"
	"audesk/server/store"
	"audesk/server/version"
	"audesk/server/wg"
)

type Config struct {
	History           *History
	PublicURL         string
	Revision          string
	WGPort            int
	WGInterface       string
	WGServerPublicKey string
	WGSubnet          netip.Prefix
	RelayIPv4         string
	RelayIPv6         string
	TrustedProxyCIDRs []netip.Prefix
	P2PSTUN           []string
	DefaultP2PSTUN    []string
	AdminAuth         *store.AdminAuth
	Ops               *ops.Manager
}

type Server struct {
	runtimeMu   sync.Mutex
	cfg         Config
	startedAt   time.Time
	store       *store.Store
	wg          wg.Controller
	forwarder   gost.Forwarder
	replay      *protocol.ReplayCache
	pairReplay  *protocol.ReplayCache
	pairLimit   *ipRateLimiter
	adminLimit  *ipRateLimiter
	p2p         *p2pDirectory
	relayCursor *relayCursorDirectory
	hostMu      sync.RWMutex
	lanMu       sync.RWMutex
	lan         map[string]lanEntry
	mux         *http.ServeMux
	nowFunc     func() time.Time
}

func NewServer(cfg Config, st *store.Store, wgController wg.Controller, forwarder gost.Forwarder) *Server {
	if cfg.WGPort == 0 {
		cfg.WGPort = protocol.DefaultWGPort
	}
	if cfg.WGInterface == "" {
		cfg.WGInterface = "wg-audesk"
	}
	if !cfg.WGSubnet.IsValid() {
		cfg.WGSubnet = netip.MustParsePrefix(store.DefaultWGSubnet)
	}
	s := &Server{
		cfg: cfg, startedAt: time.Now(), store: st, wg: wgController, forwarder: forwarder,
		replay:      protocol.NewReplayCache(protocol.MaxReplayEntries, 2*protocol.TimeWindowSeconds+1),
		pairReplay:  protocol.NewReplayCache(protocol.MaxReplayEntries, 2*protocol.TimeWindowSeconds+1),
		pairLimit:   newIPRateLimiter(12, time.Minute, 4096),
		adminLimit:  newIPRateLimiter(10, time.Minute, 1024),
		p2p:         newP2PDirectory(),
		relayCursor: newRelayCursorDirectory(),
		lan:         make(map[string]lanEntry), mux: http.NewServeMux(), nowFunc: time.Now,
	}
	s.registerRoutes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("DELETE /api/v2/hosts/{hostId}", s.handleDeleteHost)
	s.mux.HandleFunc("GET /api/v2/hosts/{hostId}/status", s.handleHostStatus)
	s.mux.HandleFunc("POST /api/v2/hosts/enroll", s.handleEnrollHost)
	s.mux.HandleFunc("POST /api/v2/hosts/{hostId}/rotate", s.handleRotateHost)
	s.mux.HandleFunc("POST /api/v2/hosts/{hostId}/pair-codes", s.handleCreatePairCode)
	s.mux.HandleFunc("POST /api/v2/pair/claim", s.handleClaimPair)
	s.mux.HandleFunc("GET /api/v2/hosts/{hostId}/clients", s.handleListClients)
	s.mux.HandleFunc("DELETE /api/v2/hosts/{hostId}/clients/{clientId}", s.handleRevokeClient)
	s.mux.HandleFunc("DELETE /api/v2/hosts/{hostId}/clients/self", s.handleRevokeSelf)
	s.mux.HandleFunc("PUT /api/v2/hosts/{hostId}/clients/self/stream", s.handleReportClientStream)
	s.mux.HandleFunc("POST /api/v2/hosts/{hostId}/clients/self/cursor/poll", s.handleRelayCursorPoll)
	s.mux.HandleFunc("PUT /api/v2/hosts/{hostId}/cursor/producer", s.handleRelayCursorProducer)
	s.mux.HandleFunc("PUT /api/v2/hosts/{hostId}/lan", s.handlePublishLAN)
	s.mux.HandleFunc("GET /api/v2/hosts/{hostId}/lan", s.handleGetLAN)
	s.mux.HandleFunc("GET /api/v2/hosts/{hostId}/p2p/inbox", s.handleP2PInbox)
	s.mux.HandleFunc("POST /api/v2/hosts/{hostId}/p2p", s.handleP2PCreate)
	s.mux.HandleFunc("POST /api/v2/hosts/{hostId}/p2p/{sid}/answer", s.handleP2PAnswer)
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		s.mux.HandleFunc(method+" /api/v2/hosts/{hostId}/p2p/{sid}", s.handleP2PClientSession)
	}
	if s.cfg.AdminAuth != nil {
		s.registerAdminRoutes()
	}
}

func (s *Server) handleReportClientStream(w http.ResponseWriter, r *http.Request) {
	host, fingerprint, body, ok := s.authClient(w, r)
	if !ok {
		return
	}
	var report protocol.ClientStreamReport
	if len(body) > 512 || json.Unmarshal(body, &report) != nil ||
		(report.Route != "p2p" && report.Route != "direct" && report.Route != "relay_ipv4" && report.Route != "relay_ipv6") ||
		(report.FrameLossBP != nil && (*report.FrameLossBP < 0 || *report.FrameLossBP > 10000)) ||
		(report.ControlRTTMS != nil && (*report.ControlRTTMS < 0 || *report.ControlRTTMS > 60000)) ||
		(report.CursorStreamID != "" && (!protocol.IsRelayRoute(report.Route) || !protocol.IsRelayCursorID(report.CursorStreamID))) {
		writeError(w, http.StatusBadRequest, "invalid stream sample")
		return
	}
	cursorStreamID := report.CursorStreamID
	if !s.store.ReportClientStream(host.HostID, fingerprint, report) {
		writeError(w, http.StatusUnauthorized, "client authorization not found")
		return
	}
	s.relayCursor.RecordStreamReport(host.HostID, fingerprint, report.Route, cursorStreamID, s.nowFunc())
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, protocol.HealthResponse{
		Status:      "ok",
		Version:     version.Current,
		Revision:    s.cfg.Revision,
		WGPort:      s.cfg.WGPort,
		WGInterface: s.cfg.WGInterface,
	})
}

func (s *Server) handleEnrollHost(w http.ResponseWriter, r *http.Request) {
	if !s.store.RuntimeConfig().EnrollAllowed() {
		writeError(w, http.StatusForbidden, "host enrollment is currently disabled")
		return
	}
	token := bearerToken(r)
	if !s.store.VerifyEnrollToken(token) {
		writeError(w, http.StatusUnauthorized, "invalid enroll token")
		return
	}
	var req protocol.EnrollHostRequest
	if _, err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	host, hostToken, err := s.store.EnrollHost(req, s.changeNetwork)
	if err != nil {
		s.writeHostMutationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.enrollResponse(host, hostToken))

}

func (s *Server) handleRotateHost(w http.ResponseWriter, r *http.Request) {
	hostID := r.PathValue("hostId")
	curToken := bearerToken(r)
	var req protocol.RotateHostRequest
	if _, err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	host, newToken, err := s.store.RotateHost(hostID, curToken, req, s.changeNetwork)
	if err != nil {
		s.writeHostMutationError(w, err)
		return
	}
	s.relayCursor.RevokeHost(hostID)
	writeJSON(w, http.StatusOK, s.enrollResponse(host, newToken))

}

func (s *Server) handleCreatePairCode(w http.ResponseWriter, r *http.Request) {
	s.hostMu.RLock()
	defer s.hostMu.RUnlock()
	host, ok := s.authHost(w, r)
	if !ok {
		return
	}
	var req protocol.CreatePairCodeRequest
	if body, err := readBody(w, r); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	} else if len(bytes.TrimSpace(body)) > 0 {
		if err := decodeStrictJSON(body, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	ttl := time.Duration(req.TTLSeconds) * time.Second
	if ttl == 0 {
		if def := s.store.RuntimeConfig().DefaultPairTTL; def > 0 {
			ttl = time.Duration(def) * time.Second
		}
	}
	code, expiresAt, latestHost, err := s.store.CreatePairCode(host.HostID, ttl)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	resp := protocol.CreatePairCodeResponse{
		PairCode:  code,
		ExpiresAt: expiresAt,
	}
	if s.cfg.PublicURL != "" {
		if uri, err := protocol.FormatPairURI(protocol.PairURI{
			ServerURL:        s.cfg.PublicURL,
			HostID:           latestHost.HostID,
			HostName:         latestHost.Name,
			ApolloCertSHA256: latestHost.ApolloCertSHA256,
			PairCode:         code,
		}); err == nil {
			resp.PairURI = uri
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleClaimPair(w http.ResponseWriter, r *http.Request) {
	s.hostMu.RLock()
	defer s.hostMu.RUnlock()
	if !s.pairLimit.Allow(s.clientIP(r), s.nowFunc()) {
		writeError(w, http.StatusTooManyRequests, "too many pairing attempts")
		return
	}
	var req protocol.ClaimPairRequest
	body, err := readJSON(w, r, &req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cert, certFP, err := protocol.ParseCertificatePEM(req.ClientCertPEM)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ts := r.Header.Get(protocol.HeaderTime)
	nonce := r.Header.Get(protocol.HeaderNonce)
	sig := r.Header.Get(protocol.HeaderSignature)
	if err := protocol.ParseAndCheckTimestamp(ts, s.nowFunc()); err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	if err := protocol.VerifyRequest(cert, r.Method, r.URL.Path, ts, nonce, sig, body); err != nil {
		writeError(w, http.StatusUnauthorized, "client certificate proof-of-possession failed")
		return
	}
	switch s.pairReplay.CheckAndMarkForOwner("pair:"+certFP, "pair:"+certFP+":"+nonce, s.nowFunc()) {
	case protocol.ReplayDuplicate:
		writeError(w, http.StatusUnauthorized, "replayed request nonce")
		return
	case protocol.ReplayCapacityFull:
		writeError(w, http.StatusTooManyRequests, "replay protection capacity reached")
		return
	}

	host, client, err := s.store.ClaimPairCode(req.PairCode, req.DeviceName, req.ClientCertPEM)
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, protocol.ClaimPairResponse{
		HostID:           host.HostID,
		HostName:         host.Name,
		ApolloCertSHA256: host.ApolloCertSHA256,
		ClientCertSHA256: client.CertSHA256,
		ApolloHTTPPort:   host.ApolloHTTPPort,
		RelayPortOffset:  host.PortSlot * protocol.PortSlotStride,
		RelayIPv4:        s.enrollResponse(host, "").RelayIPv4,
		RelayIPv6:        s.enrollResponse(host, "").RelayIPv6,
	})
}

func (s *Server) handleListClients(w http.ResponseWriter, r *http.Request) {
	s.hostMu.RLock()
	defer s.hostMu.RUnlock()
	host, ok := s.authHost(w, r)
	if !ok {
		return
	}
	clients, err := s.store.ListClients(host.HostID)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, protocol.ListClientsResponse{
		HostID:  host.HostID,
		Clients: clients,
	})
}

func (s *Server) handleRevokeClient(w http.ResponseWriter, r *http.Request) {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	host, ok := s.authHost(w, r)
	if !ok {
		return
	}
	clientID, err := protocol.NormalizeFingerprint(r.PathValue("clientId"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.revokeClient(w, host.HostID, clientID)
}

// Self-revoke requires an authorized signature. A missing authorization
// (including after a successful removal) returns 404.
func (s *Server) handleRevokeSelf(w http.ResponseWriter, r *http.Request) {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	host, clientFP, _, ok := s.authClientWithMissingStatus(w, r, http.StatusNotFound)
	if ok {
		s.revokeClient(w, host.HostID, clientFP)
	}
}

func (s *Server) revokeClient(w http.ResponseWriter, hostID, clientID string) {
	removed, err := s.store.RevokeClient(hostID, clientID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !removed {
		writeError(w, http.StatusNotFound, "client not found")
		return
	}
	s.p2p.revoke(hostID, clientID)
	s.relayCursor.RevokeClient(hostID, clientID)
	writeJSON(w, http.StatusOK, map[string]bool{"revoked": true})
}

func (s *Server) handlePublishLAN(w http.ResponseWriter, r *http.Request) {
	var req protocol.LanRoutePublish
	if _, err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.lanMu.Lock()
	host, ok := s.authHost(w, r)
	if !ok {
		s.lanMu.Unlock()
		return
	}
	err := s.publishLAN(host.HostID, req)
	s.lanMu.Unlock()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.store.TouchHost(host.HostID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ttl": protocol.DefaultLanTTLSecs})
}

func (s *Server) handleGetLAN(w http.ResponseWriter, r *http.Request) {
	host, _, _, ok := s.authClient(w, r)
	if !ok {
		return
	}
	network := s.enrollResponse(host, "")
	resp := protocol.LanRouteResponse{
		HostName: host.Name, ApolloHTTPPort: network.ApolloHTTPPort,
		RelayPortOffset: network.RelayPortOffset, RelayIPv4: network.RelayIPv4, RelayIPv6: network.RelayIPv6,
	}
	if stun := s.effectiveP2PSTUN(); len(stun) == 2 {
		s.p2p.mu.Lock()
		if s.p2p.ready[host.HostID].After(s.nowFunc()) {
			resp.P2PSTUN = stun
		}
		s.p2p.mu.Unlock()
	}
	s.lanMu.RLock()
	entry, ok := s.lan[host.HostID]
	s.lanMu.RUnlock()
	if ok {
		remaining := entry.expiresAt.Sub(s.nowFunc())
		if remaining > 0 {
			resp.Available = true
			resp.IPv4, resp.IPv6 = entry.IPv4, entry.IPv6
			resp.Prefix, resp.UDPPort, resp.ProbeKey = entry.Prefix, entry.UDPPort, entry.ProbeKey
			resp.ExpiresIn = int(math.Ceil(remaining.Seconds()))
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) authHost(w http.ResponseWriter, r *http.Request) (*store.HostRecord, bool) {
	hostID := r.PathValue("hostId")
	host, err := s.store.AuthenticateHost(hostID, bearerToken(r))
	if errors.Is(err, store.ErrUnauthorized) {
		writeError(w, http.StatusUnauthorized, "unauthorized host")
		return nil, false
	}
	if err != nil {
		log.Printf("host authentication persistence failed: %v", err)
		writeError(w, http.StatusServiceUnavailable, "host credential confirmation failed")
		return nil, false
	}
	return host, true
}

func (s *Server) authClient(w http.ResponseWriter, r *http.Request) (*store.HostRecord, string, []byte, bool) {
	return s.authClientWithMissingStatus(w, r, http.StatusUnauthorized)
}

func (s *Server) authClientWithMissingStatus(w http.ResponseWriter, r *http.Request, missingStatus int) (*store.HostRecord, string, []byte, bool) {
	hostID := r.PathValue("hostId")
	clientFP, err := protocol.NormalizeFingerprint(r.Header.Get(protocol.HeaderClient))
	if err != nil {
		writeError(w, http.StatusUnauthorized, "missing or invalid client header")
		return nil, "", nil, false
	}
	ts := r.Header.Get(protocol.HeaderTime)
	nonce := r.Header.Get(protocol.HeaderNonce)
	sig := r.Header.Get(protocol.HeaderSignature)
	if err := protocol.ParseAndCheckTimestamp(ts, s.nowFunc()); err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return nil, "", nil, false
	}
	body, err := readBody(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return nil, "", nil, false
	}
	cert, host, ok := s.store.GetAuthorizedClient(hostID, clientFP)
	if !ok {
		writeError(w, missingStatus, "client authorization not found")
		return nil, "", nil, false
	}
	if err := protocol.VerifyRequest(cert, r.Method, r.URL.Path, ts, nonce, sig, body); err != nil {
		writeError(w, http.StatusUnauthorized, "invalid client signature")
		return nil, "", nil, false
	}
	switch s.replay.CheckAndMarkForOwner(clientFP, hostID+":"+clientFP+":"+nonce, s.nowFunc()) {
	case protocol.ReplayDuplicate:
		writeError(w, http.StatusUnauthorized, "replayed request nonce")
		return nil, "", nil, false
	case protocol.ReplayCapacityFull:
		writeError(w, http.StatusTooManyRequests, "replay protection capacity reached")
		return nil, "", nil, false
	}
	s.store.TouchClient(hostID, clientFP)
	return host, clientFP, body, true
}

func (s *Server) clientIP(r *http.Request) string {
	remoteHost, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remoteHost = r.RemoteAddr
	}
	remoteAddr, parseErr := netip.ParseAddr(strings.Trim(remoteHost, "[]"))
	if parseErr == nil {
		remoteAddr = remoteAddr.Unmap()
		if s.isTrustedProxy(remoteAddr) {
			if forwarded := strings.TrimSpace(r.Header.Get("X-Real-IP")); forwarded != "" {
				if parsed, err := netip.ParseAddr(strings.Trim(forwarded, "[]")); err == nil {
					return parsed.Unmap().String()
				}
			}
		}
		return remoteAddr.String()
	}
	return remoteHost
}

func (s *Server) isTrustedProxy(addr netip.Addr) bool {
	for _, p := range s.cfg.TrustedProxyCIDRs {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func bearerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	limited := http.MaxBytesReader(w, r.Body, protocol.MaxBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, errors.New("request body unreadable or too large")
	}
	return body, nil
}

func readJSON(w http.ResponseWriter, r *http.Request, dst any) ([]byte, error) {
	body, err := readBody(w, r)
	if err != nil {
		return nil, err
	}
	if err := decodeStrictJSON(body, dst); err != nil {
		return nil, err
	}
	return body, nil
}

func decodeStrictJSON(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errors.New("invalid JSON payload")
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

type ipRateLimiter struct {
	mu         sync.Mutex
	max        int
	window     time.Duration
	maxBuckets int
	buckets    map[string][]time.Time
	lastSweep  time.Time
}

func newIPRateLimiter(max int, window time.Duration, maxBuckets int) *ipRateLimiter {
	if maxBuckets <= 0 {
		maxBuckets = 4096
	}
	return &ipRateLimiter{
		max:        max,
		window:     window,
		maxBuckets: maxBuckets,
		buckets:    make(map[string][]time.Time),
	}
}

func (l *ipRateLimiter) Allow(ip string, now time.Time) bool {
	cutoff := now.Add(-l.window)
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.buckets) >= l.maxBuckets && now.Sub(l.lastSweep) >= 5*time.Second {
		l.lastSweep = now
		for k, times := range l.buckets {
			if len(times) == 0 || !times[len(times)-1].After(cutoff) {
				delete(l.buckets, k)
			}
		}
	}
	times, exists := l.buckets[ip]
	if !exists && len(l.buckets) >= l.maxBuckets {
		return false // Hard cap under distributed flood.
	}
	kept := times[:0]
	for _, t := range times {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.max {
		l.buckets[ip] = kept
		return false
	}
	l.buckets[ip] = append(kept, now)
	return true
}
