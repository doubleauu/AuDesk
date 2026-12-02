package store

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"audesk/protocol"
)

const (
	maxPairCodesPerHost = 5
	minPairTTL          = 60 * time.Second
	maxPairTTL          = 600 * time.Second
	defaultPairTTL      = 300 * time.Second
)

type ClientRecord struct {
	CertSHA256 string `json:"cert_sha256"`
	CertPEM    string `json:"cert_pem"`
	DeviceName string `json:"device_name"`
	PairedAt   int64  `json:"paired_at"`
	LastSeenAt int64  `json:"last_seen_at,omitempty"`
}

type HostRecord struct {
	HostID           string                   `json:"host_id"`
	Name             string                   `json:"name"`
	ApolloCertSHA256 string                   `json:"apollo_cert_sha256"`
	TokenSHA256      string                   `json:"token_sha256"`
	CreatedAt        int64                    `json:"created_at"`
	LastSeenAt       int64                    `json:"last_seen_at,omitempty"`
	Clients          map[string]*ClientRecord `json:"clients"`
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
	mu               sync.RWMutex
	dataDir          string
	statePath        string
	enrollTokenHash  string
	generatedToken   bool
	hosts            map[string]*HostRecord
	parsedCerts      map[string]*x509.Certificate // certSHA256 -> parsed cert
	pairTickets      map[string]pairTicket        // codeSHA256 -> ticket
	nowFunc          func() time.Time
}

func Open(dataDir, envEnrollToken string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	enrollToken := strings.TrimSpace(envEnrollToken)
	generated := false
	tokenFile := filepath.Join(dataDir, "enroll-token.txt")
	if enrollToken == "" {
		raw, err := os.ReadFile(tokenFile)
		if err == nil {
			enrollToken = strings.TrimSpace(string(raw))
		} else if errors.Is(err, os.ErrNotExist) {
			tok, err := protocol.RandomToken(32)
			if err != nil {
				return nil, fmt.Errorf("generate enroll token: %w", err)
			}
			if err := atomicWriteFile(tokenFile, []byte(tok+"\n"), 0600); err != nil {
				return nil, fmt.Errorf("write enroll token: %w", err)
			}
			enrollToken = tok
			generated = true
		} else {
			return nil, fmt.Errorf("read enroll token: %w", err)
		}
	}
	if len(enrollToken) < 16 {
		return nil, errors.New("AUDESK_ENROLL_TOKEN must be at least 16 characters")
	}

	s := &Store{
		dataDir:         dataDir,
		statePath:       filepath.Join(dataDir, "state.json"),
		enrollTokenHash: protocol.HashSecret(enrollToken),
		generatedToken:  generated,
		hosts:           make(map[string]*HostRecord),
		parsedCerts:     make(map[string]*x509.Certificate),
		pairTickets:     make(map[string]pairTicket),
		nowFunc:         time.Now,
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) GeneratedEnrollToken() bool {
	return s.generatedToken
}

func (s *Store) EnrollTokenFilePath() string {
	return filepath.Join(s.dataDir, "enroll-token.txt")
}

func (s *Store) VerifyEnrollToken(token string) bool {
	if token == "" {
		return false
	}
	return protocol.ConstantTimeSecretMatch(token, s.enrollTokenHash)
}

func (s *Store) EnrollHost(hostID, name, apolloCertSHA256 string) (*HostRecord, string, error) {
	cleanName, err := protocol.SanitizeLabel(name, protocol.MaxHostNameLen)
	if err != nil {
		return nil, "", fmt.Errorf("host name: %w", err)
	}
	cleanCert, err := protocol.NormalizeFingerprint(apolloCertSHA256)
	if err != nil {
		return nil, "", fmt.Errorf("apollo_cert_sha256: %w", err)
	}
	if hostID != "" && !protocol.IsHexID(hostID, 16) {
		return nil, "", errors.New("host_id must be 16 lowercase hex characters")
	}
	newToken, err := protocol.RandomToken(32)
	if err != nil {
		return nil, "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.nowFunc().Unix()
	if hostID == "" {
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
	}
	rec, exists := s.hosts[hostID]
	if !exists {
		rec = &HostRecord{
			HostID:    hostID,
			CreatedAt: now,
			Clients:   make(map[string]*ClientRecord),
		}
		s.hosts[hostID] = rec
	}
	rec.Name = cleanName
	rec.ApolloCertSHA256 = cleanCert
	rec.TokenSHA256 = protocol.HashSecret(newToken)
	rec.LastSeenAt = now

	if err := s.saveLocked(); err != nil {
		return nil, "", err
	}
	return cloneHost(rec), newToken, nil
}

func (s *Store) AuthenticateHost(hostID, bearerToken string) (*HostRecord, bool) {
	if !protocol.IsHexID(hostID, 16) || bearerToken == "" {
		return nil, false
	}
	s.mu.RLock()
	rec, ok := s.hosts[hostID]
	if !ok || !protocol.ConstantTimeSecretMatch(bearerToken, rec.TokenSHA256) {
		s.mu.RUnlock()
		return nil, false
	}
	cloned := cloneHost(rec)
	s.mu.RUnlock()
	return cloned, true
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

	host, ok := s.hosts[hostID]
	if !ok {
		return "", 0, nil, errors.New("host not found")
	}
	now := s.nowFunc().Unix()
	s.prunePairTicketsLocked(now)

	// Cap active tickets per host by dropping oldest if needed.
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

func (s *Store) ClaimPairCode(pairCode, deviceName, clientCertPEM string) (*HostRecord, *ClientRecord, error) {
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

	now := s.nowFunc().Unix()
	s.prunePairTicketsLocked(now)
	ticket, ok := s.pairTickets[codeHash]
	if !ok || ticket.ExpiresAt < now {
		return nil, nil, errors.New("pair code invalid or expired")
	}
	host, ok := s.hosts[ticket.HostID]
	if !ok {
		delete(s.pairTickets, codeHash)
		return nil, nil, errors.New("host no longer exists")
	}
	// Consume pair code atomically.
	delete(s.pairTickets, codeHash)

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
	s.parsedCerts[certFP] = cert

	if err := s.saveLocked(); err != nil {
		return nil, nil, err
	}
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
	if !ok {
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
	parsed, _, err := protocol.ParseCertificatePEM(certPEM)
	if err != nil {
		return nil, nil, false
	}
	s.mu.Lock()
	s.parsedCerts[cleanFP] = parsed
	s.mu.Unlock()
	return parsed, clonedHost, true
}

func (s *Store) TouchClient(hostID, clientCertSHA256 string) {
	now := s.nowFunc().Unix()
	s.mu.Lock()
	if host, ok := s.hosts[hostID]; ok {
		if c, ok := host.Clients[strings.ToLower(clientCertSHA256)]; ok {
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
	for _, c := range host.Clients {
		out = append(out, protocol.ClientSummary{
			ClientCertSHA256: c.CertSHA256,
			DeviceName:       c.DeviceName,
			PairedAt:         c.PairedAt,
			LastSeenAt:       c.LastSeenAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PairedAt > out[j].PairedAt })
	return out, nil
}

func (s *Store) RevokeClient(hostID, clientCertSHA256 string) (bool, error) {
	cleanFP, err := protocol.NormalizeFingerprint(clientCertSHA256)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	host, ok := s.hosts[hostID]
	if !ok {
		return false, errors.New("host not found")
	}
	if _, exists := host.Clients[cleanFP]; !exists {
		return false, nil
	}
	delete(host.Clients, cleanFP)
	if err := s.saveLocked(); err != nil {
		return false, err
	}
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
	var ds diskState
	if err := json.Unmarshal(raw, &ds); err != nil {
		return fmt.Errorf("parse state: %w", err)
	}
	if ds.Hosts == nil {
		ds.Hosts = make(map[string]*HostRecord)
	}
	for id, h := range ds.Hosts {
		if h.Clients == nil {
			h.Clients = make(map[string]*ClientRecord)
		}
		for fp, c := range h.Clients {
			if cert, parsedFP, err := protocol.ParseCertificatePEM(c.CertPEM); err == nil && parsedFP == fp {
				s.parsedCerts[fp] = cert
			}
		}
		s.hosts[id] = h
	}
	return nil
}

func (s *Store) saveLocked() error {
	ds := diskState{
		Version: 2,
		Hosts:   s.hosts,
	}
	encoded, err := json.MarshalIndent(ds, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(s.statePath, encoded, 0600)
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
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
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func cloneHost(h *HostRecord) *HostRecord {
	cp := *h
	cp.Clients = make(map[string]*ClientRecord, len(h.Clients))
	for k, v := range h.Clients {
		vc := *v
		cp.Clients[k] = &vc
	}
	return &cp
}
