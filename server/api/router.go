package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"audesk/protocol"
	"audesk/server/relay"
	"audesk/server/store"
)

type Config struct {
	PublicURL         string
	Revision          string
	STUNPort          int
	RelayPort         int
	RelayIPv4         string
	RelayIPv6         string
	TrustedProxyCIDRs []netip.Prefix
	HostPollWait      time.Duration
	ClientAnswerWait  time.Duration
}

type Server struct {
	cfg         Config
	store       *store.Store
	relay       *relay.Server
	rendezvous  *Rendezvous
	replay      *protocol.ReplayCache
	pairLimit   *ipRateLimiter
	sessionGate sync.RWMutex // Serializes session creation against concurrent client revocation (#07)
	mux         *http.ServeMux
	nowFunc     func() time.Time
}

func NewServer(cfg Config, st *store.Store, rel *relay.Server) *Server {
	if cfg.STUNPort == 0 {
		cfg.STUNPort = protocol.DefaultSTUNPort
	}
	if cfg.RelayPort == 0 {
		cfg.RelayPort = protocol.DefaultRelayPort
	}
	if cfg.HostPollWait <= 0 {
		cfg.HostPollWait = 18 * time.Second
	}
	if cfg.ClientAnswerWait <= 0 {
		cfg.ClientAnswerWait = 3 * time.Second
	}
	var releaseFn func(string)
	if rel != nil {
		releaseFn = rel.Release
	}
	s := &Server{
		cfg:        cfg,
		store:      st,
		relay:      rel,
		rendezvous: NewRendezvous(releaseFn),
		replay:     protocol.NewReplayCache(protocol.MaxReplayEntries, 2*protocol.TimeWindowSeconds+1),
		pairLimit:  newIPRateLimiter(12, time.Minute, 4096),
		mux:        http.NewServeMux(),
		nowFunc:    time.Now,
	}
	s.registerRoutes()
	return s
}

func (s *Server) Close() {
	s.rendezvous.Close()
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("POST /api/v2/hosts/enroll", s.handleEnrollHost)
	s.mux.HandleFunc("POST /api/v2/hosts/{hostId}/rotate", s.handleRotateHost)
	s.mux.HandleFunc("POST /api/v2/hosts/{hostId}/pair-codes", s.handleCreatePairCode)
	s.mux.HandleFunc("POST /api/v2/pair/claim", s.handleClaimPair)
	s.mux.HandleFunc("GET /api/v2/hosts/{hostId}/clients", s.handleListClients)
	s.mux.HandleFunc("DELETE /api/v2/hosts/{hostId}/clients/{clientId}", s.handleRevokeClient)
	s.mux.HandleFunc("DELETE /api/v2/hosts/{hostId}/clients/self", s.handleRevokeSelf)
	s.mux.HandleFunc("PUT /api/v2/hosts/{hostId}/lan", s.handlePublishLAN)
	s.mux.HandleFunc("GET /api/v2/hosts/{hostId}/lan", s.handleGetLAN)
	s.mux.HandleFunc("POST /api/v2/hosts/{hostId}/sessions", s.handleCreateSession)
	s.mux.HandleFunc("GET /api/v2/hosts/{hostId}/sessions/pending", s.handleWaitPending)
	s.mux.HandleFunc("POST /api/v2/hosts/{hostId}/sessions/{sessionId}/answer", s.handleSubmitAnswer)
	s.mux.HandleFunc("POST /api/v2/hosts/{hostId}/sessions/{sessionId}/reject", s.handleRejectSession)
	s.mux.HandleFunc("GET /api/v2/hosts/{hostId}/sessions/{sessionId}", s.handleGetSession)
	s.mux.HandleFunc("DELETE /api/v2/hosts/{hostId}/sessions/{sessionId}", s.handleCancelSession)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, protocol.HealthResponse{
		Status:    "ok",
		Version:   protocol.Version,
		Revision:  s.cfg.Revision,
		STUNPort:  s.cfg.STUNPort,
		RelayPort: s.cfg.RelayPort,
	})
}

func (s *Server) handleEnrollHost(w http.ResponseWriter, r *http.Request) {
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
	host, hostToken, err := s.store.EnrollHost(req.Name, req.ApolloCertSHA256)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, protocol.EnrollHostResponse{
		HostID:    host.HostID,
		HostToken: hostToken,
		STUNPort:  s.cfg.STUNPort,
		RelayPort: s.cfg.RelayPort,
		RelayIPv4: s.cfg.RelayIPv4,
		RelayIPv6: s.cfg.RelayIPv6,
	})
}

func (s *Server) handleRotateHost(w http.ResponseWriter, r *http.Request) {
	hostID := r.PathValue("hostId")
	curToken := bearerToken(r)
	var req protocol.RotateHostRequest
	if _, err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	host, newToken, err := s.store.RotateHost(hostID, curToken, req.Name, req.ApolloCertSHA256)
	if err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "unauthorized") {
			code = http.StatusUnauthorized
		}
		writeError(w, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, protocol.EnrollHostResponse{
		HostID:    host.HostID,
		HostToken: newToken,
		STUNPort:  s.cfg.STUNPort,
		RelayPort: s.cfg.RelayPort,
		RelayIPv4: s.cfg.RelayIPv4,
		RelayIPv6: s.cfg.RelayIPv6,
	})
}

func (s *Server) handleCreatePairCode(w http.ResponseWriter, r *http.Request) {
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
	switch s.replay.CheckAndMarkForOwner("pair:"+certFP, "pair:"+certFP+":"+nonce, s.nowFunc()) {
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
		STUNPort:         s.cfg.STUNPort,
		RelayPort:        s.cfg.RelayPort,
		RelayIPv4:        s.cfg.RelayIPv4,
		RelayIPv6:        s.cfg.RelayIPv6,
	})
}

func (s *Server) handleListClients(w http.ResponseWriter, r *http.Request) {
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
	host, clientFP, _, ok := s.authClientWithMissingStatus(w, r, http.StatusNotFound)
	if ok {
		s.revokeClient(w, host.HostID, clientFP)
	}
}

func (s *Server) revokeClient(w http.ResponseWriter, hostID, clientID string) {
	// Exclude concurrent allocation and enqueue for this client.
	s.sessionGate.Lock()
	defer s.sessionGate.Unlock()
	removed, err := s.store.RevokeClient(hostID, clientID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !removed {
		writeError(w, http.StatusNotFound, "client not found")
		return
	}
	// Immediately terminate active relay tunnels, cancel pending signaling, and alert Host to close ICE tunnels.
	if s.relay != nil {
		s.relay.RevokeClient(hostID, clientID)
	}
	s.rendezvous.RevokeClient(hostID, clientID)
	writeJSON(w, http.StatusOK, map[string]bool{"revoked": true})
}

func (s *Server) handlePublishLAN(w http.ResponseWriter, r *http.Request) {
	host, ok := s.authHost(w, r)
	if !ok {
		return
	}
	var req protocol.LanRoutePublish
	if _, err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.rendezvous.PublishLAN(host.HostID, req); err != nil {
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
	resp := protocol.LanRouteResponse{
		Available: false,
		STUNPort:  s.cfg.STUNPort,
		RelayPort: s.cfg.RelayPort,
		RelayIPv4: s.cfg.RelayIPv4,
		RelayIPv6: s.cfg.RelayIPv6,
	}
	if entry, found := s.rendezvous.GetLAN(host.HostID); found {
		remaining := int(math.Ceil(time.Until(entry.expiresAt).Seconds()))
		if remaining < 1 {
			remaining = 1
		}
		resp.Available = true
		resp.IPv4 = entry.ipv4
		resp.Prefix = entry.prefix
		resp.UDPPort = entry.udpPort
		resp.ProbeKey = entry.probeKey
		resp.IPv6 = entry.ipv6
		resp.ExpiresIn = remaining
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	host, clientFP, body, ok := s.authClient(w, r)
	if !ok {
		return
	}
	var req protocol.CreateSessionRequest
	if err := decodeStrictJSON(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	switch req.Mode {
	case protocol.SessionModeICE:
		if err := validateICEDescription(req.ICEOffer); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.sessionGate.RLock()
		if !s.store.HasAuthorizedClient(host.HostID, clientFP) {
			s.sessionGate.RUnlock()
			writeError(w, http.StatusForbidden, "client revoked")
			return
		}
		id, err := s.rendezvous.EnqueueSession(host.HostID, clientFP, protocol.SessionModeICE, req.ICEOffer, nil)
		s.sessionGate.RUnlock()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to create ICE session")
			return
		}
		writeJSON(w, http.StatusOK, protocol.CreateSessionResponse{ID: id, Mode: protocol.SessionModeICE})

	case protocol.SessionModeRelay:
		if s.relay == nil {
			writeError(w, http.StatusServiceUnavailable, "relay server disabled")
			return
		}
		if req.RelayOffer == nil {
			writeError(w, http.StatusBadRequest, "missing relay_offer")
			return
		}
		clientQuicFP, err := protocol.NormalizeFingerprint(req.RelayOffer.Fingerprint)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid relay_offer fingerprint")
			return
		}
		s.sessionGate.RLock()
		if !s.store.HasAuthorizedClient(host.HostID, clientFP) {
			s.sessionGate.RUnlock()
			writeError(w, http.StatusForbidden, "client revoked")
			return
		}
		sessionIDHex, hostTok, clientTok, err := s.relay.AllocateFor(host.HostID, clientFP, relay.DefaultIdleTimeout)
		if err != nil {
			s.sessionGate.RUnlock()
			writeError(w, http.StatusTooManyRequests, err.Error())
			return
		}
		hostTicket := &protocol.RelayTicket{
			SessionID:       sessionIDHex,
			Token:           hostTok,
			Port:            s.cfg.RelayPort,
			IPv4:            s.cfg.RelayIPv4,
			IPv6:            s.cfg.RelayIPv6,
			PeerFingerprint: clientQuicFP,
		}
		clientTicket := &protocol.RelayTicket{
			SessionID: sessionIDHex,
			Token:     clientTok,
			Port:      s.cfg.RelayPort,
			IPv4:      s.cfg.RelayIPv4,
			IPv6:      s.cfg.RelayIPv6,
		}
		id, err := s.rendezvous.EnqueueSession(host.HostID, clientFP, protocol.SessionModeRelay, nil, hostTicket)
		s.sessionGate.RUnlock()
		if err != nil {
			s.relay.Release(sessionIDHex)
			writeError(w, http.StatusInternalServerError, "failed to create relay session")
			return
		}
		writeJSON(w, http.StatusOK, protocol.CreateSessionResponse{
			ID:    id,
			Mode:  protocol.SessionModeRelay,
			Relay: clientTicket,
		})

	default:
		writeError(w, http.StatusBadRequest, "mode must be 'ice' or 'relay'")
	}
}

func (s *Server) handleWaitPending(w http.ResponseWriter, r *http.Request) {
	host, ok := s.authHost(w, r)
	if !ok {
		return
	}
	s.store.TouchHost(host.HostID)
	var ackSeq uint64
	if rawAck := strings.TrimSpace(r.URL.Query().Get("ack_revoked")); rawAck != "" {
		if parsed, err := strconv.ParseUint(rawAck, 10, 64); err == nil {
			ackSeq = parsed
		}
	}
	writeJSON(w, http.StatusOK, s.rendezvous.WaitPending(r.Context(), host.HostID, s.cfg.HostPollWait, ackSeq))
}

func (s *Server) handleSubmitAnswer(w http.ResponseWriter, r *http.Request) {
	host, ok := s.authHost(w, r)
	if !ok {
		return
	}
	sessionID := r.PathValue("sessionId")
	if !protocol.IsHexID(sessionID, 32) {
		writeError(w, http.StatusBadRequest, "invalid session_id")
		return
	}
	var req protocol.SessionAnswerRequest
	if _, err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.ICEAnswer != nil {
		if err := validateICEDescription(req.ICEAnswer); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.RelayAnswer != nil {
		cleanFP, err := protocol.NormalizeFingerprint(req.RelayAnswer.Fingerprint)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid relay_answer fingerprint")
			return
		}
		req.RelayAnswer.Fingerprint = cleanFP
	}
	if err := s.rendezvous.SubmitAnswer(host.HostID, sessionID, req); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleRejectSession(w http.ResponseWriter, r *http.Request) {
	host, ok := s.authHost(w, r)
	if !ok {
		return
	}
	sessionID := r.PathValue("sessionId")
	if !protocol.IsHexID(sessionID, 32) {
		writeError(w, http.StatusBadRequest, "invalid session_id")
		return
	}
	var req protocol.SessionRejectRequest
	body, err := readBody(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := decodeStrictJSON(body, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if err := s.rendezvous.RejectSession(host.HostID, sessionID, req.Reason); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	host, clientFP, _, ok := s.authClient(w, r)
	if !ok {
		return
	}
	sessionID := r.PathValue("sessionId")
	if !protocol.IsHexID(sessionID, 32) {
		writeError(w, http.StatusBadRequest, "invalid session_id")
		return
	}
	resp := s.rendezvous.WaitAnswer(r.Context(), host.HostID, clientFP, sessionID, s.cfg.ClientAnswerWait)
	if resp.Status == "expired" {
		writeJSON(w, http.StatusGone, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCancelSession(w http.ResponseWriter, r *http.Request) {
	host, clientFP, _, ok := s.authClient(w, r)
	if !ok {
		return
	}
	if !s.rendezvous.CancelSession(host.HostID, clientFP, r.PathValue("sessionId")) {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"cancelled": true})
}

func (s *Server) authHost(w http.ResponseWriter, r *http.Request) (*store.HostRecord, bool) {
	hostID := r.PathValue("hostId")
	host, ok := s.store.AuthenticateHost(hostID, bearerToken(r))
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized host")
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

func validateICEDescription(d *protocol.ICEDescription) error {
	if d == nil {
		return errors.New("missing ICE description")
	}
	if len(d.Username) < 4 || len(d.Username) > 256 || len(d.Password) < 22 || len(d.Password) > 256 {
		return errors.New("invalid ICE credentials")
	}
	if _, err := protocol.NormalizeFingerprint(d.Fingerprint); err != nil {
		return errors.New("invalid ICE certificate fingerprint")
	}
	if len(d.Candidates) == 0 || len(d.Candidates) > 64 {
		return errors.New("invalid ICE candidate count")
	}
	for _, c := range d.Candidates {
		if len(c) == 0 || len(c) > 470 {
			return errors.New("invalid ICE candidate length")
		}
		for _, ch := range c {
			if ch < 32 {
				return errors.New("ICE candidate contains control characters")
			}
		}
	}
	return nil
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
	if dec.More() {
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
