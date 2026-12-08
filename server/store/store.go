package store

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"audesk/protocol"
)

const (
	stateFormatVersion   = 2
	maxPairCodesPerHost  = 5
	minPairTTL           = 60 * time.Second
	maxPairTTL           = 600 * time.Second
	defaultPairTTL       = 300 * time.Second
	hostRotationRetryTTL = 15 * time.Minute
)

type ClientRecord struct {
	CertSHA256 string `json:"cert_sha256"`
	CertPEM    string `json:"cert_pem"`
	DeviceName string `json:"device_name"`
	PairedAt   int64  `json:"paired_at"`
	LastSeenAt int64  `json:"last_seen_at,omitempty"`
	stream     *protocol.ClientStreamReport
}

type HostRecord struct {
	WGPublicKey            string                   `json:"wg_public_key,omitempty"`
	WGIP                   string                   `json:"wg_ip,omitempty"`
	PortSlot               int                      `json:"port_slot"`
	ApolloHTTPPort         int                      `json:"apollo_http_port"`
	HostID                 string                   `json:"host_id"`
	Name                   string                   `json:"name"`
	ApolloCertSHA256       string                   `json:"apollo_cert_sha256"`
	TokenSHA256            string                   `json:"token_sha256"`
	PreviousTokenHash      string                   `json:"previous_token_sha256,omitempty"`
	PreviousTokenExpiresAt int64                    `json:"previous_token_expires_at,omitempty"`
	CreatedAt              int64                    `json:"created_at"`
	LastSeenAt             int64                    `json:"last_seen_at,omitempty"`
	Clients                map[string]*ClientRecord `json:"clients"`
}

type diskState struct {
	Version int                    `json:"version"`
	Hosts   map[string]*HostRecord `json:"hosts"`
}

type pairTicket struct {
	CodeSHA256 string
	HostID     string
	ExpiresAt  int64
}

type Store struct {
	subnet          netip.Prefix
	reserved        ReservedPorts
	mutationMu      sync.Mutex // Serializes durable host mutations while network I/O runs without mu.
	mu              sync.RWMutex
	closed          bool
	dataDir         string
	statePath       string
	runtimePath     string
	lockFile        *os.File
	envEnrollToken  bool
	enrollTokenHash string
	generatedToken  bool
	runtimeCfg      RuntimeConfig
	hosts           map[string]*HostRecord
	parsedCerts     map[string]*x509.Certificate // certSHA256 -> parsed cert
	pairTickets     map[string]pairTicket        // codeSHA256 -> ticket
	nowFunc         func() time.Time
}

func Open(dataDir, envEnrollToken string) (*Store, error) {
	return OpenWithSubnet(dataDir, envEnrollToken, netip.MustParsePrefix(DefaultWGSubnet), ReservedPorts{})
}

func OpenWithSubnet(dataDir, envEnrollToken string, subnet netip.Prefix, reserved ReservedPorts) (*Store, error) {
	if !subnet.Addr().Is4() || subnet.Bits() > 29 || subnet != subnet.Masked() {
		return nil, errors.New("WireGuard subnet must be a canonical IPv4 network with at least eight addresses")
	}
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	lockFile, err := acquireDirLock(dataDir)
	if err != nil {
		return nil, err
	}

	enrollToken := strings.TrimSpace(envEnrollToken)
	fromEnv := enrollToken != ""
	generated := false
	tokenFile := filepath.Join(dataDir, "enroll-token.txt")
	if enrollToken == "" {
		raw, err := os.ReadFile(tokenFile)
		if err == nil {
			enrollToken = strings.TrimSpace(string(raw))
		} else if errors.Is(err, os.ErrNotExist) {
			tok, err := protocol.RandomToken(32)
			if err != nil {
				releaseDirLock(lockFile)
				return nil, fmt.Errorf("generate enroll token: %w", err)
			}
			if err := atomicWriteFile(tokenFile, []byte(tok+"\n"), 0600); err != nil {
				releaseDirLock(lockFile)
				return nil, fmt.Errorf("write enroll token: %w", err)
			}
			enrollToken = tok
			generated = true
		} else {
			releaseDirLock(lockFile)
			return nil, fmt.Errorf("read enroll token: %w", err)
		}
	}
	if len(enrollToken) < 16 {
		releaseDirLock(lockFile)
		return nil, errors.New("AUDESK_ENROLL_TOKEN must be at least 16 characters")
	}

	s := &Store{
		subnet:          subnet,
		reserved:        ReservedPorts{TCP: slices.Clone(reserved.TCP), UDP: slices.Clone(reserved.UDP)},
		dataDir:         dataDir,
		statePath:       filepath.Join(dataDir, "state.json"),
		runtimePath:     filepath.Join(dataDir, "runtime.json"),
		lockFile:        lockFile,
		envEnrollToken:  fromEnv,
		enrollTokenHash: protocol.HashSecret(enrollToken),
		generatedToken:  generated,
		hosts:           make(map[string]*HostRecord),
		parsedCerts:     make(map[string]*x509.Certificate),
		pairTickets:     make(map[string]pairTicket),
		nowFunc:         time.Now,
	}
	if err := s.load(); err != nil {
		releaseDirLock(lockFile)
		return nil, err
	}
	if err := s.loadRuntimeConfig(); err != nil {
		releaseDirLock(lockFile)
		return nil, err
	}
	if err := s.validateNetwork(); err != nil {
		releaseDirLock(lockFile)
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() {
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	s.mu.Lock()
	s.closed = true
	lf := s.lockFile
	s.lockFile = nil
	s.mu.Unlock()
	releaseDirLock(lf)
}

func (s *Store) GeneratedEnrollToken() bool {
	return s.generatedToken
}

func (s *Store) DataDir() string {
	return s.dataDir
}

func (s *Store) ReservedPorts() ReservedPorts {
	return ReservedPorts{
		TCP: slices.Clone(s.reserved.TCP),
		UDP: slices.Clone(s.reserved.UDP),
	}
}

func (s *Store) EnrollTokenEnvOverride() bool {
	return s.envEnrollToken
}

func (s *Store) EnrollTokenFilePath() string {
	return filepath.Join(s.dataDir, "enroll-token.txt")
}

func (s *Store) VerifyEnrollToken(token string) bool {
	if token == "" {
		return false
	}
	s.mu.RLock()
	hash := s.enrollTokenHash
	s.mu.RUnlock()
	return protocol.ConstantTimeSecretMatch(token, hash)
}

// EnrollHost always creates a brand-new host record with a unique host_id.
// Shared enroll tokens cannot overwrite an existing host's credentials.
func (s *Store) EnrollHost(req protocol.EnrollHostRequest, change NetworkChange) (*HostRecord, string, error) {
	cleanName, err := protocol.SanitizeLabel(req.Name, protocol.MaxHostNameLen)
	if err != nil {
		return nil, "", fmt.Errorf("host name: %w", err)
	}
	cleanCert, err := protocol.NormalizeFingerprint(req.ApolloCertSHA256)
	if err != nil {
		return nil, "", fmt.Errorf("apollo_cert_sha256: %w", err)
	}
	if req.ApolloHTTPPort == 0 {
		req.ApolloHTTPPort = protocol.DefaultApolloHTTPPort
	}
	if err := protocol.ValidateWGPublicKey(req.WGPublicKey); err != nil {
		return nil, "", err
	}
	if _, err := protocol.ApolloPorts(req.ApolloHTTPPort); err != nil {
		return nil, "", err
	}

	newToken, err := protocol.RandomToken(32)
	if err != nil {
		return nil, "", err
	}

	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, "", errors.New("store is closed")
	}

	now := s.nowFunc().Unix()
	var hostID string
	for {
		candidate, err := protocol.RandomHex(8)
		if err != nil {
			return nil, "", err
		}
		if _, exists := s.hosts[candidate]; !exists {
			hostID = candidate
			break
		}
	}

	candidateHosts := maps.Clone(s.hosts)
	rec := &HostRecord{
		WGPublicKey:      req.WGPublicKey,
		ApolloHTTPPort:   req.ApolloHTTPPort,
		HostID:           hostID,
		Name:             cleanName,
		ApolloCertSHA256: cleanCert,
		TokenSHA256:      protocol.HashSecret(newToken),
		CreatedAt:        now,
		LastSeenAt:       now,
		Clients:          make(map[string]*ClientRecord),
	}
	if err := s.allocateNetworkLocked(rec); err != nil {
		return nil, "", err
	}
	candidateHosts[hostID] = rec
	if err := s.commitNetworkLocked(candidateHosts, nil, rec, change); err != nil {
		return nil, "", err
	}
	return cloneHost(rec), newToken, nil
}

// RotateHost updates name/cert and rotates host_token only after proving ownership of the current host_token.
func (s *Store) RotateHost(hostID, currentToken string, req protocol.RotateHostRequest, change NetworkChange) (*HostRecord, string, error) {
	if !protocol.IsHexID(hostID, 16) || currentToken == "" {
		return nil, "", ErrUnauthorized
	}
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, "", errors.New("store is closed")
	}

	existing, ok := s.hosts[hostID]
	if !ok {
		return nil, "", ErrUnauthorized
	}
	usingCurrent := protocol.ConstantTimeSecretMatch(currentToken, existing.TokenSHA256)
	now := s.nowFunc()
	if !usingCurrent && (now.Unix() >= existing.PreviousTokenExpiresAt ||
		!protocol.ConstantTimeSecretMatch(currentToken, existing.PreviousTokenHash)) {
		return nil, "", ErrUnauthorized
	}
	var cleanName string
	if strings.TrimSpace(req.Name) != "" {
		var err error
		cleanName, err = protocol.SanitizeLabel(req.Name, protocol.MaxHostNameLen)
		if err != nil {
			if !usingCurrent {
				return nil, "", ErrUnauthorized
			}
			return nil, "", fmt.Errorf("host name: %w", err)
		}
	}
	var cleanCert string
	if strings.TrimSpace(req.ApolloCertSHA256) != "" {
		var err error
		cleanCert, err = protocol.NormalizeFingerprint(req.ApolloCertSHA256)
		if err != nil {
			if !usingCurrent {
				return nil, "", ErrUnauthorized
			}
			return nil, "", fmt.Errorf("apollo_cert_sha256: %w", err)
		}
	}
	// Omitted parameters retain their staged values, as in an initial rotation.
	// A retry may reissue a credential, but cannot change the staged host.
	if !usingCurrent &&
		((cleanName != "" && cleanName != existing.Name) ||
			(cleanCert != "" && cleanCert != existing.ApolloCertSHA256) ||
			(req.WGPublicKey != "" && req.WGPublicKey != existing.WGPublicKey) ||
			(req.ApolloHTTPPort != 0 && req.ApolloHTTPPort != existing.ApolloHTTPPort)) {
		return nil, "", ErrUnauthorized
	}
	candidateHosts := maps.Clone(s.hosts)
	updated := *existing
	rec := &updated
	candidateHosts[hostID] = rec
	if usingCurrent {
		if cleanName != "" {
			rec.Name = cleanName
		}
		if cleanCert != "" {
			rec.ApolloCertSHA256 = cleanCert
		}
		if req.WGPublicKey != "" {
			if err := protocol.ValidateWGPublicKey(req.WGPublicKey); err != nil {
				return nil, "", err
			}
			rec.WGPublicKey = req.WGPublicKey
		}
		if req.ApolloHTTPPort != 0 {
			if _, err := protocol.ApolloPorts(req.ApolloHTTPPort); err != nil {
				return nil, "", err
			}
			rec.ApolloHTTPPort = req.ApolloHTTPPort
		}
		if rec.WGPublicKey != "" {
			if err := s.allocateNetworkLocked(rec); err != nil {
				return nil, "", err
			}
		}

		// Retain the caller's credential until confirmation or the retry deadline.
		rec.PreviousTokenHash = existing.TokenSHA256
		rec.PreviousTokenExpiresAt = now.Add(hostRotationRetryTTL).Unix()
	} else {
		// The first rotation already applied the staged network assignment.
		change = nil
	}
	newToken, err := protocol.RandomToken(32)
	if err != nil {
		return nil, "", err
	}
	rec.TokenSHA256 = protocol.HashSecret(newToken)
	rec.LastSeenAt = now.Unix()

	if err := s.commitNetworkLocked(candidateHosts, existing, rec, change); err != nil {
		return nil, "", err
	}
	return cloneHost(rec), newToken, nil
}

func (s *Store) AuthenticateHost(hostID, bearerToken string) (*HostRecord, error) {
	if !protocol.IsHexID(hostID, 16) || bearerToken == "" {
		return nil, ErrUnauthorized
	}
	s.mu.RLock()
	rec := s.hosts[hostID]
	if s.closed || rec == nil || !protocol.ConstantTimeSecretMatch(bearerToken, rec.TokenSHA256) {
		s.mu.RUnlock()
		return nil, ErrUnauthorized
	}
	if rec.PreviousTokenHash == "" {
		cloned := cloneHost(rec)
		s.mu.RUnlock()
		return cloned, nil
	}
	s.mu.RUnlock()

	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	rec = s.hosts[hostID]
	if s.closed || rec == nil || !protocol.ConstantTimeSecretMatch(bearerToken, rec.TokenSHA256) {
		return nil, ErrUnauthorized
	}
	if rec.PreviousTokenHash != "" {
		confirmed := *rec
		confirmed.PreviousTokenHash = ""
		confirmed.PreviousTokenExpiresAt = 0
		candidate := maps.Clone(s.hosts)
		candidate[hostID] = &confirmed
		if err := s.saveHostsLocked(candidate); err != nil {
			return nil, fmt.Errorf("confirm host credential rotation: %w", err)
		}
		s.hosts = candidate
		rec = &confirmed
	}
	return cloneHost(rec), nil
}

// VerifyHostTokenReadOnly checks the host's current bearer token under a read lock
// without cloning host records or triggering rotation persistence on disk.
func (s *Store) VerifyHostTokenReadOnly(hostID, bearerToken string) bool {
	if !protocol.IsHexID(hostID, 16) || bearerToken == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec := s.hosts[hostID]
	return !s.closed && rec != nil && protocol.ConstantTimeSecretMatch(bearerToken, rec.TokenSHA256)
}

func (s *Store) TouchHost(hostID string) {
	now := s.nowFunc().Unix()
	s.mu.Lock()
	if rec, ok := s.hosts[hostID]; ok {
		rec.LastSeenAt = now
	}
	s.mu.Unlock()
}

func (s *Store) CreatePairCode(hostID string, ttl time.Duration) (string, int64, *HostRecord, error) {
	if ttl <= 0 {
		ttl = defaultPairTTL
	}
	if ttl < minPairTTL {
		ttl = minPairTTL
	}
	if ttl > maxPairTTL {
		ttl = maxPairTTL
	}
	code, err := protocol.RandomToken(32)
	if err != nil {
		return "", 0, nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", 0, nil, errors.New("store is closed")
	}

	host, ok := s.hosts[hostID]
	if !ok {
		return "", 0, nil, errors.New("host not found")
	}
	now := s.nowFunc().Unix()
	s.prunePairTicketsLocked(now)

	var hostTickets []pairTicket
	for _, t := range s.pairTickets {
		if t.HostID == hostID {
			hostTickets = append(hostTickets, t)
		}
	}
	if len(hostTickets) >= maxPairCodesPerHost {
		sort.Slice(hostTickets, func(i, j int) bool { return hostTickets[i].ExpiresAt < hostTickets[j].ExpiresAt })
		for i := 0; i <= len(hostTickets)-maxPairCodesPerHost; i++ {
			delete(s.pairTickets, hostTickets[i].CodeSHA256)
		}
	}

	expiresAt := now + int64(ttl.Seconds())
	codeHash := protocol.HashSecret(code)
	s.pairTickets[codeHash] = pairTicket{
		CodeSHA256: codeHash,
		HostID:     hostID,
		ExpiresAt:  expiresAt,
	}
	return code, expiresAt, cloneHost(host), nil
}

// ClaimPairCode transactionally persists client authorization BEFORE consuming
// the pair code or publishing in-memory state, preventing memory/disk divergence.
func (s *Store) ClaimPairCode(pairCode, deviceName, clientCertPEM string) (*HostRecord, *ClientRecord, error) {
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	if !protocol.IsBase64URL(pairCode, 32, 64) {
		return nil, nil, errors.New("invalid pair code")
	}
	cleanDevice, err := protocol.SanitizeLabel(deviceName, protocol.MaxDeviceNameLen)
	if err != nil {
		return nil, nil, fmt.Errorf("device_name: %w", err)
	}
	cert, certFP, err := protocol.ParseCertificatePEM(clientCertPEM)
	if err != nil {
		return nil, nil, err
	}

	codeHash := protocol.HashSecret(pairCode)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, nil, errors.New("store is closed")
	}

	now := s.nowFunc().Unix()
	s.prunePairTicketsLocked(now)
	ticket, ok := s.pairTickets[codeHash]
	if !ok || ticket.ExpiresAt < now {
		return nil, nil, errors.New("pair code invalid or expired")
	}
	if _, ok := s.hosts[ticket.HostID]; !ok {
		delete(s.pairTickets, codeHash)
		return nil, nil, errors.New("host no longer exists")
	}

	candidateHosts := cloneHostMap(s.hosts)
	host := candidateHosts[ticket.HostID]
	if host.Clients == nil {
		host.Clients = make(map[string]*ClientRecord)
	}
	clientRec := &ClientRecord{
		CertSHA256: certFP,
		CertPEM:    strings.TrimSpace(clientCertPEM),
		DeviceName: cleanDevice,
		PairedAt:   now,
		LastSeenAt: now,
	}
	host.Clients[certFP] = clientRec

	// Persist first; if disk write fails, ticket and memory remain untouched!
	if err := s.saveHostsLocked(candidateHosts); err != nil {
		return nil, nil, err
	}
	delete(s.pairTickets, codeHash)
	s.hosts = candidateHosts
	s.parsedCerts[certFP] = cert

	copiedClient := *clientRec
	return cloneHost(host), &copiedClient, nil
}

func (s *Store) GetAuthorizedClient(hostID, clientCertSHA256 string) (*x509.Certificate, *HostRecord, bool) {
	cleanFP, err := protocol.NormalizeFingerprint(clientCertSHA256)
	if err != nil || !protocol.IsHexID(hostID, 16) {
		return nil, nil, false
	}
	s.mu.RLock()
	host, ok := s.hosts[hostID]
	if !ok {
		s.mu.RUnlock()
		return nil, nil, false
	}
	clientRec, ok := host.Clients[cleanFP]
	if !ok || clientRec == nil {
		s.mu.RUnlock()
		return nil, nil, false
	}
	cert := s.parsedCerts[cleanFP]
	clonedHost := cloneHost(host)
	certPEM := clientRec.CertPEM
	s.mu.RUnlock()

	if cert != nil {
		return cert, clonedHost, true
	}
	parsed, parsedFP, err := protocol.ParseCertificatePEM(certPEM)
	if err != nil || parsedFP != cleanFP {
		return nil, nil, false
	}
	s.mu.Lock()
	s.parsedCerts[cleanFP] = parsed
	s.mu.Unlock()
	return parsed, clonedHost, true
}

// GetAuthorizedClientCertReadOnly returns the authorized client's parsed X.509 certificate
// without cloning the host record or updating LastSeenAt.
func (s *Store) GetAuthorizedClientCertReadOnly(hostID, clientCertSHA256 string) (*x509.Certificate, bool) {
	cleanFP, err := protocol.NormalizeFingerprint(clientCertSHA256)
	if err != nil || !protocol.IsHexID(hostID, 16) {
		return nil, false
	}
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, false
	}
	host, ok := s.hosts[hostID]
	if !ok {
		s.mu.RUnlock()
		return nil, false
	}
	clientRec, ok := host.Clients[cleanFP]
	if !ok || clientRec == nil {
		s.mu.RUnlock()
		return nil, false
	}
	cert := s.parsedCerts[cleanFP]
	certPEM := clientRec.CertPEM
	s.mu.RUnlock()

	if cert != nil {
		return cert, true
	}
	parsed, parsedFP, err := protocol.ParseCertificatePEM(certPEM)
	if err != nil || parsedFP != cleanFP {
		return nil, false
	}
	s.mu.Lock()
	if !s.closed {
		s.parsedCerts[cleanFP] = parsed
	}
	s.mu.Unlock()
	return parsed, true
}

func (s *Store) TouchClient(hostID, clientCertSHA256 string) {
	now := s.nowFunc().Unix()
	s.mu.Lock()
	if host, ok := s.hosts[hostID]; ok {
		if c, ok := host.Clients[strings.ToLower(clientCertSHA256)]; ok && c != nil {
			c.LastSeenAt = now
		}
	}
	s.mu.Unlock()
}

func (s *Store) ListClients(hostID string) ([]protocol.ClientSummary, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	host, ok := s.hosts[hostID]
	if !ok {
		return nil, errors.New("host not found")
	}
	out := make([]protocol.ClientSummary, 0, len(host.Clients))
	minObservedAt := s.nowFunc().Add(-15 * time.Second).Unix()
	for _, c := range host.Clients {
		if c == nil {
			continue
		}
		summary := protocol.ClientSummary{
			ClientCertSHA256: c.CertSHA256,
			DeviceName:       c.DeviceName,
			PairedAt:         c.PairedAt,
			LastSeenAt:       c.LastSeenAt,
		}
		if c.stream != nil && c.stream.ObservedAt >= minObservedAt {
			summary.Stream = c.stream
		}
		out = append(out, summary)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PairedAt > out[j].PairedAt })
	return out, nil
}

func (s *Store) ReportClientStream(hostID, fingerprint string, report protocol.ClientStreamReport) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	host := s.hosts[hostID]
	if host == nil || host.Clients[fingerprint] == nil {
		return false
	}
	report.CursorStreamID = ""
	report.ObservedAt = s.nowFunc().Unix()
	host.Clients[fingerprint].stream = &report
	return true
}

// HasAuthorizedClient performs a fast read-locked authorization check under sessionGate (#07).
func (s *Store) HasAuthorizedClient(hostID, clientCertSHA256 string) bool {
	cleanFP, err := protocol.NormalizeFingerprint(clientCertSHA256)
	if err != nil || !protocol.IsHexID(hostID, 16) {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return false
	}
	host, ok := s.hosts[hostID]
	if !ok {
		return false
	}
	c, ok := host.Clients[cleanFP]
	return ok && c != nil
}

func (s *Store) RevokeClient(hostID, clientCertSHA256 string) (bool, error) {
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	cleanFP, err := protocol.NormalizeFingerprint(clientCertSHA256)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, errors.New("store is closed")
	}

	host, ok := s.hosts[hostID]
	if !ok {
		return false, errors.New("host not found")
	}
	if _, exists := host.Clients[cleanFP]; !exists {
		return false, nil
	}

	candidateHosts := cloneHostMap(s.hosts)
	delete(candidateHosts[hostID].Clients, cleanFP)
	if err := s.saveHostsLocked(candidateHosts); err != nil {
		return false, err
	}
	s.hosts = candidateHosts
	return true, nil
}

func (s *Store) prunePairTicketsLocked(now int64) {
	for k, t := range s.pairTickets {
		if t.ExpiresAt < now {
			delete(s.pairTickets, k)
		}
	}
}

func (s *Store) load() error {
	raw, err := os.ReadFile(s.statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read state: %w", err)
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		return fmt.Errorf("parse state object: %w", err)
	}
	hostsRaw, hasHosts := rawMap["hosts"]
	if !hasHosts || strings.TrimSpace(string(hostsRaw)) == "null" {
		return errors.New("corrupt state: missing hosts map")
	}
	var ds diskState
	if err := json.Unmarshal(raw, &ds); err != nil {
		return fmt.Errorf("parse state: %w", err)
	}
	if ds.Version != stateFormatVersion {
		return fmt.Errorf("unsupported state version %d (expected %d)", ds.Version, stateFormatVersion)
	}
	if ds.Hosts == nil {
		return errors.New("corrupt state: nil hosts map")
	}
	for id, h := range ds.Hosts {
		if h == nil {
			return fmt.Errorf("corrupt state: nil host record for key %q", id)
		}
		if !protocol.IsHexID(id, 16) || h.HostID != id {
			return fmt.Errorf("corrupt state: host_id mismatch for key %q", id)
		}
		if !protocol.IsHexID(h.TokenSHA256, 64) {
			return fmt.Errorf("corrupt state: invalid token_sha256 for host %s", id)
		}
		if h.PreviousTokenHash != "" && !protocol.IsHexID(h.PreviousTokenHash, 64) {
			return fmt.Errorf("corrupt state: invalid previous_token_sha256 for host %s", id)
		}
		if h.PreviousTokenExpiresAt < 0 || (h.PreviousTokenHash == "") != (h.PreviousTokenExpiresAt == 0) {
			return fmt.Errorf("corrupt state: incomplete previous credential for host %s", id)
		}
		if _, err := protocol.NormalizeFingerprint(h.ApolloCertSHA256); err != nil {
			return fmt.Errorf("corrupt state: invalid apollo_cert_sha256 for host %s", id)
		}
		if h.Clients == nil {
			h.Clients = make(map[string]*ClientRecord)
		}
		for fp, c := range h.Clients {
			if c == nil {
				return fmt.Errorf("corrupt state: nil client record %q under host %s", fp, id)
			}
			cert, parsedFP, err := protocol.ParseCertificatePEM(c.CertPEM)
			if err != nil || parsedFP != fp || c.CertSHA256 != fp {
				return fmt.Errorf("corrupt state: client certificate fingerprint mismatch %q under host %s", fp, id)
			}
			s.parsedCerts[fp] = cert
		}
		s.hosts[id] = h
	}
	return nil
}

func (s *Store) saveHostsLocked(hosts map[string]*HostRecord) error {
	ds := diskState{
		Version: stateFormatVersion,
		Hosts:   hosts,
	}
	encoded, err := json.MarshalIndent(ds, "", "  ")
	if err != nil {
		return err
	}
	err = atomicWriteFile(s.statePath, encoded, 0600)
	var syncErr *directorySyncError
	if errors.As(err, &syncErr) {
		// Rename already published the candidate. Restore the last committed
		// records before reporting a directory fsync failure to the caller.
		previous, marshalErr := json.MarshalIndent(diskState{Version: stateFormatVersion, Hosts: s.hosts}, "", "  ")
		if marshalErr != nil {
			return errors.Join(err, marshalErr)
		}
		return errors.Join(err, atomicWriteFile(s.statePath, previous, 0600))
	}
	return err
}

type directorySyncError struct{ error }

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	return atomicWriteFileWithOwner(path, data, perm, "")
}

func atomicWriteFileWithOwner(path string, data []byte, perm os.FileMode, ownerDir string) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if ownerDir != "" {
		matchDirOwnership(ownerDir, tmpPath)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	if err := syncDir(dir); err != nil {
		return &directorySyncError{fmt.Errorf("sync parent directory: %w", err)}
	}
	cleanup = false
	return nil
}

func cloneHostMap(src map[string]*HostRecord) map[string]*HostRecord {
	dst := make(map[string]*HostRecord, len(src))
	for k, v := range src {
		dst[k] = cloneHost(v)
	}
	return dst
}

func cloneHost(h *HostRecord) *HostRecord {
	cp := *h
	cp.Clients = make(map[string]*ClientRecord, len(h.Clients))
	for k, v := range h.Clients {
		if v == nil {
			continue
		}
		vc := *v
		cp.Clients[k] = &vc
	}
	return &cp
}
