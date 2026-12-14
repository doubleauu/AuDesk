package api

import (
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"audesk/protocol"
	"audesk/server/gost"
	"audesk/server/ops"
	"audesk/server/store"
	"audesk/server/version"
	"audesk/server/web"
	"audesk/server/wg"
)

const (
	adminCookieName = "audesk_admin_session"
	adminSessionTTL = 24 * time.Hour
	adminCSRFHeader = "X-Audesk-Admin"
)

type adminPortMapping struct {
	Name      string `json:"name"`
	Network   string `json:"network"`
	HostPort  int    `json:"host_port"`
	RelayPort int    `json:"relay_port"`
}

type adminHostView struct {
	HostID            string                   `json:"host_id"`
	Name              string                   `json:"name"`
	ApolloCertSHA256  string                   `json:"apollo_cert_sha256"`
	WGPublicKey       string                   `json:"wg_public_key,omitempty"`
	WGIP              string                   `json:"wg_ip,omitempty"`
	PortSlot          int                      `json:"port_slot"`
	RelayPortOffset   int                      `json:"relay_port_offset"`
	ApolloHTTPPort    int                      `json:"apollo_http_port"`
	Ports             []adminPortMapping       `json:"ports"`
	WGConnected       bool                     `json:"wg_connected"`
	WGLatestHandshake int64                    `json:"wg_latest_handshake,omitempty"`
	WGRxBytes         uint64                   `json:"wg_rx_bytes"`
	WGTxBytes         uint64                   `json:"wg_tx_bytes"`
	LANAvailable      bool                     `json:"lan_available"`
	LANIPv4           string                   `json:"lan_ipv4,omitempty"`
	LANIPv6           string                   `json:"lan_ipv6,omitempty"`
	P2PReady          bool                     `json:"p2p_ready"`
	ActiveStreams     int                      `json:"active_streams"`
	CreatedAt         int64                    `json:"created_at"`
	LastSeenAt        int64                    `json:"last_seen_at,omitempty"`
	Clients           []protocol.ClientSummary `json:"clients"`
}

type adminFirewallSummary struct {
	HTTPSTCP     int   `json:"https_tcp"`
	ACMETCP      int   `json:"acme_tcp,omitempty"`
	WGUDP        int   `json:"wg_udp"`
	RelayTCP     []int `json:"relay_tcp"`
	RelayUDP     []int `json:"relay_udp"`
	AllTCP       []int `json:"all_tcp"`
	AllUDP       []int `json:"all_udp"`
	BlockedPorts []int `json:"blocked_ports"`
}

type adminServerInfo struct {
	HistoryDays            int      `json:"history_days"`
	Version                string   `json:"version"`
	Revision               string   `json:"revision"`
	UptimeSec              int64    `json:"uptime_sec"`
	PublicURL              string   `json:"public_url"`
	RelayIPv4              string   `json:"relay_ipv4,omitempty"`
	RelayIPv6              string   `json:"relay_ipv6,omitempty"`
	WGInterface            string   `json:"wg_interface"`
	WGPort                 int      `json:"wg_port"`
	WGSubnet               string   `json:"wg_subnet"`
	WGServerIP             string   `json:"wg_server_ip"`
	WGServerPublicKey      string   `json:"wg_server_public_key"`
	WGStatsAvailable       bool     `json:"wg_stats_available"`
	P2PEnabled             bool     `json:"p2p_enabled"`
	P2PSTUN                []string `json:"p2p_stun"`
	AllowEnroll            bool     `json:"allow_enroll"`
	DefaultPairTTL         int      `json:"default_pair_ttl"`
	EnrollTokenEnvOverride bool     `json:"enroll_token_env_override"`
	InitialPasswordFile    bool     `json:"initial_password_file"`
	PasswordEnvOverride    bool     `json:"password_env_override"`
	OpsAvailable           bool     `json:"ops_available"`
}

type adminOverviewResponse struct {
	Server        adminServerInfo      `json:"server"`
	ReservedPorts store.ReservedPorts  `json:"reserved_ports"`
	Hosts         []adminHostView      `json:"hosts"`
	Firewall      adminFirewallSummary `json:"firewall"`
	Ops           ops.OpsStatus        `json:"ops"`
}

func (s *Server) registerAdminRoutes() {
	s.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusFound)
	})
	s.mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusMovedPermanently)
	})
	s.mux.HandleFunc("GET /admin/", s.handleAdminIndex)
	s.mux.HandleFunc("GET /admin/assets/{file}", s.handleAdminAsset)

	s.mux.HandleFunc("GET /admin/api/session", s.handleAdminSession)
	s.mux.HandleFunc("POST /admin/api/login", s.handleAdminLogin)
	s.mux.HandleFunc("POST /admin/api/logout", s.handleAdminLogout)
	s.mux.HandleFunc("POST /admin/api/password", s.requireAdmin(true, s.handleAdminChangePassword))

	s.mux.HandleFunc("GET /admin/api/history", s.requireAdmin(false, s.handleHistory))
	s.mux.HandleFunc("GET /admin/api/maintenance", s.requireAdmin(false, s.handleMaintenance))
	s.mux.HandleFunc("POST /admin/api/backups", s.requireAdmin(true, s.handleMaintenance))
	s.mux.HandleFunc("POST /admin/api/backups/{id}/restore", s.requireAdmin(true, s.handleMaintenance))
	s.mux.HandleFunc("GET /admin/api/overview", s.requireAdmin(false, s.handleAdminOverview))
	s.mux.HandleFunc("POST /admin/api/sync", s.requireAdmin(true, s.handleAdminSyncNetwork))
	s.mux.HandleFunc("PATCH /admin/api/hosts/{hostId}", s.requireAdmin(true, s.handleAdminUpdateHost))
	s.mux.HandleFunc("POST /admin/api/hosts/swap-slots", s.requireAdmin(true, s.handleAdminSwapSlots))
	s.mux.HandleFunc("DELETE /admin/api/hosts/{hostId}", s.requireAdmin(true, s.handleAdminDeleteHost))
	s.mux.HandleFunc("DELETE /admin/api/hosts/{hostId}/clients/{clientId}", s.requireAdmin(true, s.handleAdminRevokeClient))

	s.mux.HandleFunc("PUT /admin/api/runtime-config", s.requireAdmin(true, s.handleAdminUpdateRuntimeConfig))
	s.mux.HandleFunc("POST /admin/api/enroll-token/rotate", s.requireAdmin(true, s.handleAdminRotateEnrollToken))

	s.mux.HandleFunc("GET /admin/api/deploy-config", s.requireAdmin(false, s.handleAdminGetDeployConfig))
	s.mux.HandleFunc("POST /admin/api/deploy-config/apply", s.requireAdmin(true, s.handleAdminApplyDeployConfig))
	s.mux.HandleFunc("GET /admin/api/upgrade/check", s.requireAdmin(false, s.handleAdminCheckUpgrade))
	s.mux.HandleFunc("POST /admin/api/upgrade/start", s.requireAdmin(true, s.handleAdminStartUpgrade))
	s.mux.HandleFunc("GET /admin/api/ops/status", s.requireAdmin(false, s.handleAdminOpsStatus))
}

func setAdminPageHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data:; frame-ancestors 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func (s *Server) handleAdminIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/admin/" {
		http.NotFound(w, r)
		return
	}
	data, err := fs.ReadFile(web.FS, "dist/index.html")
	if err != nil {
		http.Error(w, "admin panel unavailable", http.StatusInternalServerError)
		return
	}
	setAdminPageHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleAdminAsset(w http.ResponseWriter, r *http.Request) {
	file := path.Base(r.PathValue("file"))
	var contentType string
	switch file {
	case "app.css":
		contentType = "text/css; charset=utf-8"
	case "app.js":
		contentType = "application/javascript; charset=utf-8"
	default:
		http.NotFound(w, r)
		return
	}
	data, err := fs.ReadFile(web.FS, "dist/"+file)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	setAdminPageHeaders(w)
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func (s *Server) setAdminCookie(w http.ResponseWriter, r *http.Request, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName,
		Value:    token,
		Path:     "/admin",
		HttpOnly: true,
		Secure:   s.requestIsHTTPS(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   maxAge,
	})
}

func (s *Server) currentAdminSession(r *http.Request) (string, bool) {
	cookie, err := r.Cookie(adminCookieName)
	if err != nil || cookie.Value == "" {
		return "", false
	}
	if !s.cfg.AdminAuth.VerifySession(cookie.Value, s.nowFunc(), adminSessionTTL) {
		return "", false
	}
	return cookie.Value, true
}

func (s *Server) createAdminSession() (string, error) {
	return s.cfg.AdminAuth.CreateSession(s.nowFunc(), adminSessionTTL)
}

func (s *Server) requireAdmin(mutate bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.currentAdminSession(r); !ok {
			writeError(w, http.StatusUnauthorized, "请先登录管理面板")
			return
		}
		if mutate && r.Header.Get(adminCSRFHeader) != "1" {
			writeError(w, http.StatusForbidden, "缺少管理请求校验头")
			return
		}
		if mutate && s.cfg.History != nil {
			aw := &actionWriter{w, 200}
			next(aw, r)
			s.cfg.History.audit(r.Context(), s.nowFunc().Unix(), r.Pattern, aw.status)
			return
		}
		next(w, r)
	}
}

func (s *Server) handleAdminSession(w http.ResponseWriter, r *http.Request) {
	_, authed := s.currentAdminSession(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated":         authed,
		"initial_password_file": s.cfg.AdminAuth.HasInitialPasswordFile(),
		"password_env_override": s.cfg.AdminAuth.EnvOverride(),
		"version":               version.Current,
		"revision":              s.cfg.Revision,
	})
}

func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	if !s.adminLimit.Allow(s.clientIP(r), s.nowFunc()) {
		writeError(w, http.StatusTooManyRequests, "登录尝试过于频繁，请稍后再试")
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if _, err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.cfg.AdminAuth.Verify(req.Password) {
		writeError(w, http.StatusUnauthorized, "管理员密码错误")
		return
	}
	token, err := s.createAdminSession()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "无法创建登录会话")
		return
	}
	s.setAdminCookie(w, r, token, int(adminSessionTTL.Seconds()))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                    true,
		"initial_password_file": s.cfg.AdminAuth.HasInitialPasswordFile(),
		"password_env_override": s.cfg.AdminAuth.EnvOverride(),
	})
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(adminCookieName); err == nil && cookie.Value != "" {
		s.cfg.AdminAuth.DeleteSession(cookie.Value)
	}
	s.setAdminCookie(w, r, "", -1)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAdminChangePassword(w http.ResponseWriter, r *http.Request) {
	currentToken, _ := s.currentAdminSession(r)
	var req struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if _, err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.cfg.AdminAuth.ChangePassword(req.CurrentPassword, req.NewPassword); err != nil {
		if errors.Is(err, store.ErrUnauthorized) {
			writeError(w, http.StatusUnauthorized, "当前密码不正确")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Revoke all other admin sessions.
	s.cfg.AdminAuth.RevokeOtherSessions(currentToken)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                    true,
		"initial_password_file": s.cfg.AdminAuth.HasInitialPasswordFile(),
	})
}

func (s *Server) handleAdminOverview(w http.ResponseWriter, _ *http.Request) {
	now := s.nowFunc()
	peerStats, wgErr := s.wg.PeerStats()
	wgOK := wgErr == nil
	if peerStats == nil {
		peerStats = map[string]wg.PeerStats{}
	}

	snapshots := s.store.ListAdminHosts()
	rc := s.store.RuntimeConfig()
	effectiveSTUN := s.effectiveP2PSTUN()

	displaySTUN := effectiveSTUN
	if len(displaySTUN) == 0 {
		displaySTUN = rc.P2PSTUN
		if len(displaySTUN) == 0 {
			displaySTUN = s.cfg.P2PSTUN
		}
	}
	defaultPairTTL := 300
	if rc.DefaultPairTTL > 0 {
		defaultPairTTL = rc.DefaultPairTTL
	}

	hosts := make([]adminHostView, 0, len(snapshots))
	relayTCPSet := map[int]bool{}
	relayUDPSet := map[int]bool{}
	blockedSet := map[int]bool{protocol.DefaultApolloHTTPPort + 1: true}

	s.lanMu.RLock()
	lanCopy := make(map[string]lanEntry, len(s.lan))
	for k, v := range s.lan {
		lanCopy[k] = v
	}
	s.lanMu.RUnlock()

	s.p2p.mu.Lock()
	p2pReadyCopy := make(map[string]time.Time, len(s.p2p.ready))
	for k, v := range s.p2p.ready {
		p2pReadyCopy[k] = v
	}
	s.p2p.mu.Unlock()

	for _, snap := range snapshots {
		h := snap.Host
		localPorts, localErr := protocol.ApolloPorts(h.ApolloHTTPPort)
		relayPorts, relayErr := protocol.RelayPorts(h.ApolloHTTPPort, h.PortSlot)
		mappings := make([]adminPortMapping, 0, 6)
		if localErr == nil && relayErr == nil && h.WGPublicKey != "" {
			blockedSet[h.ApolloHTTPPort+1] = true
			for i := range relayPorts {
				mappings = append(mappings, adminPortMapping{
					Name:      relayPorts[i].Name,
					Network:   relayPorts[i].Network,
					HostPort:  localPorts[i].Port,
					RelayPort: relayPorts[i].Port,
				})
				if relayPorts[i].Network == "tcp" {
					relayTCPSet[relayPorts[i].Port] = true
				} else {
					relayUDPSet[relayPorts[i].Port] = true
				}
			}
		}

		view := adminHostView{
			HostID:           h.HostID,
			Name:             h.Name,
			ApolloCertSHA256: h.ApolloCertSHA256,
			WGPublicKey:      h.WGPublicKey,
			WGIP:             h.WGIP,
			PortSlot:         h.PortSlot,
			RelayPortOffset:  h.PortSlot * protocol.PortSlotStride,
			ApolloHTTPPort:   h.ApolloHTTPPort,
			Ports:            mappings,
			CreatedAt:        h.CreatedAt,
			LastSeenAt:       h.LastSeenAt,
			Clients:          snap.Clients,
		}
		for _, c := range snap.Clients {
			if c.Stream != nil {
				view.ActiveStreams++
			}
		}
		if st, ok := peerStats[h.WGPublicKey]; ok {
			if !st.LatestHandshake.IsZero() {
				view.WGLatestHandshake = st.LatestHandshake.Unix()
				view.WGConnected = now.Sub(st.LatestHandshake) < 3*time.Minute
			}
			view.WGRxBytes = st.RxBytes
			view.WGTxBytes = st.TxBytes
		}
		if entry, ok := lanCopy[h.HostID]; ok && entry.expiresAt.After(now) {
			view.LANAvailable = true
			view.LANIPv4 = entry.IPv4
			view.LANIPv6 = entry.IPv6
		}
		if len(effectiveSTUN) == 2 {
			if readyUntil, ok := p2pReadyCopy[h.HostID]; ok && readyUntil.After(now) {
				view.P2PReady = true
			}
		}
		hosts = append(hosts, view)
	}

	httpsPort := parseHTTPSPort(s.cfg.PublicURL)
	acmePort := 0
	opsStatus := ops.OpsStatus{State: "idle"}
	opsAvailable := false
	if s.cfg.Ops != nil {
		opsStatus = s.cfg.Ops.Status()
		opsAvailable = opsStatus.Available
		if deployCfg, _, err := s.cfg.Ops.ReadDeployConfig(); err == nil && deployCfg.HTTPSMode == "caddy" {
			acmePort = 80
		}
	}

	allTCPSet := map[int]bool{httpsPort: true}
	if acmePort > 0 {
		allTCPSet[acmePort] = true
	}
	for p := range relayTCPSet {
		allTCPSet[p] = true
	}
	allUDPSet := map[int]bool{s.cfg.WGPort: true}
	for p := range relayUDPSet {
		allUDPSet[p] = true
	}

	uptime := int64(now.Sub(s.startedAt).Seconds())
	if uptime < 0 {
		uptime = 0
	}

	writeJSON(w, http.StatusOK, adminOverviewResponse{
		Server: adminServerInfo{
			Version:                version.Current,
			Revision:               s.cfg.Revision,
			UptimeSec:              uptime,
			PublicURL:              s.cfg.PublicURL,
			RelayIPv4:              s.cfg.RelayIPv4,
			RelayIPv6:              s.cfg.RelayIPv6,
			WGInterface:            s.cfg.WGInterface,
			WGPort:                 s.cfg.WGPort,
			WGSubnet:               s.cfg.WGSubnet.String(),
			WGServerIP:             s.cfg.WGSubnet.Addr().Next().String(),
			WGServerPublicKey:      s.cfg.WGServerPublicKey,
			WGStatsAvailable:       wgOK,
			P2PEnabled:             len(effectiveSTUN) == 2,
			HistoryDays:            rc.RetentionDays(),
			P2PSTUN:                displaySTUN,
			AllowEnroll:            rc.EnrollAllowed(),
			DefaultPairTTL:         defaultPairTTL,
			EnrollTokenEnvOverride: s.store.EnrollTokenEnvOverride(),
			InitialPasswordFile:    s.cfg.AdminAuth.HasInitialPasswordFile(),
			PasswordEnvOverride:    s.cfg.AdminAuth.EnvOverride(),
			OpsAvailable:           opsAvailable,
		},
		ReservedPorts: s.store.ReservedPorts(),
		Hosts:         hosts,
		Firewall: adminFirewallSummary{
			HTTPSTCP:     httpsPort,
			ACMETCP:      acmePort,
			WGUDP:        s.cfg.WGPort,
			RelayTCP:     sortedKeys(relayTCPSet),
			RelayUDP:     sortedKeys(relayUDPSet),
			AllTCP:       sortedKeys(allTCPSet),
			AllUDP:       sortedKeys(allUDPSet),
			BlockedPorts: sortedKeys(blockedSet),
		},
		Ops: opsStatus,
	})
}

func (s *Server) handleAdminSyncNetwork(w http.ResponseWriter, _ *http.Request) {
	if err := s.SyncNetwork(); err != nil {
		writeError(w, http.StatusServiceUnavailable, "对账失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAdminUpdateHost(w http.ResponseWriter, r *http.Request) {
	hostID := r.PathValue("hostId")
	var req struct {
		Name     *string `json:"name,omitempty"`
		PortSlot *int    `json:"port_slot,omitempty"`
	}
	if _, err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Name == nil && req.PortSlot == nil {
		writeError(w, http.StatusBadRequest, "没有可更新的字段")
		return
	}

	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	updated, err := s.store.AdminUpdateHost(hostID, store.HostUpdate{
		Name:     req.Name,
		PortSlot: req.PortSlot,
	}, s.changeNetwork)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "主机不存在")
			return
		}
		s.writeHostMutationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"host_id":           updated.HostID,
		"name":              updated.Name,
		"port_slot":         updated.PortSlot,
		"relay_port_offset": updated.PortSlot * protocol.PortSlotStride,
		"apollo_http_port":  updated.ApolloHTTPPort,
	})
}

func (s *Server) handleAdminSwapSlots(w http.ResponseWriter, r *http.Request) {
	var req struct {
		HostIDA string `json:"host_id_a"`
		HostIDB string `json:"host_id_b"`
	}
	if _, err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	err := s.store.AdminSwapHostSlots(req.HostIDA, req.HostIDB, func(all []store.HostRecord) error {
		specs := make([]gost.HostForwardSpec, 0, len(all))
		for i := range all {
			specs = append(specs, forwardSpec(&all[i]))
		}
		return s.forwarder.SyncHosts(specs)
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "指定的主机不存在")
			return
		}
		s.writeHostMutationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAdminDeleteHost(w http.ResponseWriter, r *http.Request) {
	hostID := r.PathValue("hostId")
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	if err := s.store.AdminDeleteHost(hostID, s.changeNetwork); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "主机不存在")
			return
		}
		s.writeHostMutationError(w, err)
		return
	}
	s.lanMu.Lock()
	delete(s.lan, hostID)
	s.lanMu.Unlock()
	s.p2p.revoke(hostID, "")
	s.relayCursor.RevokeHost(hostID)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAdminRevokeClient(w http.ResponseWriter, r *http.Request) {
	hostID := r.PathValue("hostId")
	clientID, err := protocol.NormalizeFingerprint(r.PathValue("clientId"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	s.revokeClient(w, hostID, clientID)
}

func (s *Server) handleAdminUpdateRuntimeConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AllowEnroll    *bool    `json:"allow_enroll,omitempty"`
		P2PEnabled     *bool    `json:"p2p_enabled,omitempty"`
		P2PSTUN        []string `json:"p2p_stun,omitempty"`
		HistoryDays    *int     `json:"history_days,omitempty"`
		DefaultPairTTL *int     `json:"default_pair_ttl,omitempty"`
	}
	if _, err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	next := s.store.RuntimeConfig()
	if req.HistoryDays != nil {
		if *req.HistoryDays == 0 {
			writeError(w, 400, "保留天数必须为 7 至 365")
			return
		}
		next.HistoryDays = *req.HistoryDays
	}
	if req.AllowEnroll != nil {
		v := *req.AllowEnroll
		next.AllowEnroll = &v
	}
	if req.P2PEnabled != nil {
		v := *req.P2PEnabled
		next.P2PEnabled = &v
	}
	if req.P2PSTUN != nil {
		cleaned := make([]string, 0, len(req.P2PSTUN))
		for _, item := range req.P2PSTUN {
			if t := strings.TrimSpace(item); t != "" {
				cleaned = append(cleaned, t)
			}
		}
		next.P2PSTUN = cleaned
	}
	if req.DefaultPairTTL != nil {
		next.DefaultPairTTL = *req.DefaultPairTTL
	}
	s.applyRuntime(w, next)
}

func (s *Server) applyRuntime(w http.ResponseWriter, next store.RuntimeConfig) bool {
	if err := store.ValidateRuntimeConfig(next); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	updated, err := s.store.UpdateRuntimeConfig(next)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "无法保存运行配置，请检查数据目录和磁盘")
		return false
	}
	effectiveSTUN := s.effectiveP2PSTUN()
	if len(effectiveSTUN) != 2 {
		// Clear pending P2P tickets if P2P was disabled.
		s.p2p.mu.Lock()
		clear(s.p2p.ready)
		clear(s.p2p.tickets)
		s.p2p.notify()
		s.p2p.mu.Unlock()
	}
	defaultTTL := 300
	if updated.DefaultPairTTL > 0 {
		defaultTTL = updated.DefaultPairTTL
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"allow_enroll":     updated.EnrollAllowed(),
		"p2p_enabled":      len(effectiveSTUN) == 2,
		"p2p_stun":         effectiveSTUN,
		"default_pair_ttl": defaultTTL, "history_days": updated.RetentionDays(),
	})
	return true
}

func (s *Server) handleAdminRotateEnrollToken(w http.ResponseWriter, _ *http.Request) {
	token, err := s.store.RotateEnrollToken()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"enroll_token": token,
	})
}

func (s *Server) handleAdminGetDeployConfig(w http.ResponseWriter, _ *http.Request) {
	if s.cfg.Ops == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"config":    ops.DeployConfig{},
			"ops":       ops.OpsStatus{State: "idle"},
		})
		return
	}
	cfg, avail, err := s.cfg.Ops.ReadDeployConfig()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available": avail,
		"config":    cfg,
		"ops":       s.cfg.Ops.Status(),
	})
}

func (s *Server) busy(w http.ResponseWriter) bool {
	for _, h := range s.store.ListAdminHosts() {
		for _, c := range h.Clients {
			if c.Stream != nil {
				writeError(w, 409, "当前有串流上报，请先结束串流")
				return true
			}
		}
	}
	return false
}
func (s *Server) handleAdminApplyDeployConfig(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Ops == nil {
		writeError(w, http.StatusServiceUnavailable, "VPS 运维助手未启用")
		return
	}
	var req struct {
		Config ops.DeployConfig `json:"config"`
	}
	if _, err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.busy(w) {
		return
	}
	status, err := s.cfg.Ops.EnqueueApplyConfig(req.Config)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, status)
}

func (s *Server) checkUpgrade(r *http.Request, mirror string) (ops.UpdateInfo, error) {
	releaseRepo := ops.DefaultReleaseRepo
	cnbRepo := ops.DefaultCNBRepo
	var rc *ops.ReleaseClient
	if s.cfg.Ops != nil {
		rc = s.cfg.Ops.Release
		if cfg, _, err := s.cfg.Ops.ReadDeployConfig(); err == nil {
			if mirror == "" && cfg.Mirror != "" {
				mirror = cfg.Mirror
			}
			if cfg.ReleaseRepo != "" {
				releaseRepo = cfg.ReleaseRepo
			}
			if cfg.CNBRepo != "" {
				cnbRepo = cfg.CNBRepo
			}
		}
	}
	if rc == nil {
		rc = ops.NewReleaseClient()
	}
	if mirror == "" {
		mirror = "auto"
	}
	return rc.CheckUpdate(r.Context(), version.Current, mirror, releaseRepo, cnbRepo)
}

func (s *Server) handleAdminCheckUpgrade(w http.ResponseWriter, r *http.Request) {
	info, err := s.checkUpgrade(r, strings.TrimSpace(r.URL.Query().Get("mirror")))
	if err != nil {
		writeError(w, http.StatusBadGateway, "无法获取稳定版本信息，请检查下载源或稍后重试")
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleAdminStartUpgrade(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Ops == nil {
		writeError(w, http.StatusServiceUnavailable, "VPS 运维助手未启用")
		return
	}
	var req struct {
		TargetTag string `json:"target_tag"`
		Mirror    string `json:"mirror"`
	}
	if _, err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.busy(w) {
		return
	}
	tag := strings.TrimSpace(req.TargetTag)
	if tag == "" || tag == "latest" {
		if !s.cfg.Ops.Available() {
			writeError(w, 503, "运维助手不可用")
			return
		}
		info, err := s.checkUpgrade(r, req.Mirror)
		if err != nil {
			writeError(w, 502, "查询最新稳定版失败，未提交升级")
			return
		}
		if !info.Available {
			writeError(w, 409, "没有更新的稳定版，未提交升级")
			return
		}
		tag = info.Tag
		// Checking a mirror takes time. Recheck streams before queuing the pinned version.
		if r.Context().Err() != nil || s.busy(w) {
			return
		}
	}
	status, err := s.cfg.Ops.EnqueueUpgrade(tag, req.Mirror)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, status)
}

func (s *Server) handleAdminOpsStatus(w http.ResponseWriter, _ *http.Request) {
	if s.cfg.Ops == nil {
		writeJSON(w, http.StatusOK, ops.OpsStatus{State: "idle"})
		return
	}
	writeJSON(w, http.StatusOK, s.cfg.Ops.Status())
}

func parseHTTPSPort(rawURL string) int {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Port() == "" {
		return 443
	}
	if p, err := strconv.Atoi(u.Port()); err == nil && p >= 1 && p <= 65535 {
		return p
	}
	return 443
}

func sortedKeys(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return slices.Compact(out)
}
