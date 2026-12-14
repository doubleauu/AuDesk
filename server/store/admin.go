package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"audesk/protocol"
)

var ErrNotFound = errors.New("host not found")

func (rc RuntimeConfig) RetentionDays() int {
	if rc.HistoryDays == 0 {
		return 30
	}
	return rc.HistoryDays
}

type RuntimeConfig struct {
	HistoryDays    int      `json:"history_days,omitempty"`
	AllowEnroll    *bool    `json:"allow_enroll,omitempty"`
	P2PEnabled     *bool    `json:"p2p_enabled,omitempty"`
	P2PSTUN        []string `json:"p2p_stun,omitempty"`
	DefaultPairTTL int      `json:"default_pair_ttl,omitempty"`
}

func (rc RuntimeConfig) Clone() RuntimeConfig {
	out := RuntimeConfig{
		HistoryDays: rc.HistoryDays, DefaultPairTTL: rc.DefaultPairTTL,
		P2PSTUN: slices.Clone(rc.P2PSTUN),
	}
	if rc.AllowEnroll != nil {
		v := *rc.AllowEnroll
		out.AllowEnroll = &v
	}
	if rc.P2PEnabled != nil {
		v := *rc.P2PEnabled
		out.P2PEnabled = &v
	}
	return out
}

func (rc RuntimeConfig) EnrollAllowed() bool {
	if rc.AllowEnroll == nil {
		return true
	}
	return *rc.AllowEnroll
}

type AdminHostSnapshot struct {
	Host    HostRecord
	Clients []protocol.ClientSummary
}

type HostUpdate struct {
	Name           *string
	PortSlot       *int
	ApolloHTTPPort *int
}

func (s *Store) loadRuntimeConfig() error {
	raw, err := os.ReadFile(s.runtimePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read runtime config: %w", err)
	}
	var rc RuntimeConfig
	if err := json.Unmarshal(raw, &rc); err != nil {
		return fmt.Errorf("parse runtime config: %w", err)
	}
	clean, err := sanitizeRuntimeConfig(rc)
	if err != nil {
		return fmt.Errorf("invalid runtime config: %w", err)
	}
	s.runtimeCfg = clean
	return nil
}

func ValidateRuntimeConfig(rc RuntimeConfig) error {
	_, err := sanitizeRuntimeConfig(rc)
	return err
}

func sanitizeRuntimeConfig(rc RuntimeConfig) (RuntimeConfig, error) {
	out := rc.Clone()
	if out.RetentionDays() < 7 || out.RetentionDays() > 365 {
		return RuntimeConfig{}, errors.New("统计保留期须为 7 至 365 天")
	}
	if out.DefaultPairTTL != 0 {
		if out.DefaultPairTTL < int(minPairTTL.Seconds()) || out.DefaultPairTTL > int(maxPairTTL.Seconds()) {
			return RuntimeConfig{}, fmt.Errorf("default_pair_ttl must be between %d and %d", int(minPairTTL.Seconds()), int(maxPairTTL.Seconds()))
		}
	}
	if len(out.P2PSTUN) > 0 {
		joined := strings.Join(out.P2PSTUN, ",")
		parsed, err := protocol.ParseP2PSTUN(joined)
		if err != nil {
			return RuntimeConfig{}, err
		}
		out.P2PSTUN = parsed
	} else {
		out.P2PSTUN = nil
	}
	return out, nil
}

func (s *Store) RuntimeConfig() RuntimeConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.runtimeCfg.Clone()
}

func (s *Store) UpdateRuntimeConfig(next RuntimeConfig) (RuntimeConfig, error) {
	clean, err := sanitizeRuntimeConfig(next)
	if err != nil {
		return RuntimeConfig{}, err
	}
	encoded, err := json.MarshalIndent(clean, "", "  ")
	if err != nil {
		return RuntimeConfig{}, err
	}
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return RuntimeConfig{}, errors.New("store is closed")
	}
	if err := atomicWriteFile(s.runtimePath, encoded, 0600); err != nil {
		return RuntimeConfig{}, err
	}
	s.runtimeCfg = clean
	return clean.Clone(), nil
}

func (s *Store) RotateEnrollToken() (string, error) {
	if s.envEnrollToken {
		return "", errors.New("AUDESK_ENROLL_TOKEN environment variable overrides enroll-token.txt")
	}
	tok, err := protocol.RandomToken(32)
	if err != nil {
		return "", fmt.Errorf("generate enroll token: %w", err)
	}
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", errors.New("store is closed")
	}
	if err := atomicWriteFile(s.EnrollTokenFilePath(), []byte(tok+"\n"), 0600); err != nil {
		return "", fmt.Errorf("write enroll token: %w", err)
	}
	s.enrollTokenHash = protocol.HashSecret(tok)
	return tok, nil
}

func (s *Store) ListAdminHosts() []AdminHostSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	minObservedAt := s.nowFunc().Add(-15 * time.Second).Unix()
	out := make([]AdminHostSnapshot, 0, len(s.hosts))
	for _, h := range s.hosts {
		clients := make([]protocol.ClientSummary, 0, len(h.Clients))
		for _, c := range h.Clients {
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
				streamCopy := *c.stream
				summary.Stream = &streamCopy
			}
			clients = append(clients, summary)
		}
		sort.Slice(clients, func(i, j int) bool {
			if clients[i].PairedAt != clients[j].PairedAt {
				return clients[i].PairedAt > clients[j].PairedAt
			}
			return clients[i].ClientCertSHA256 < clients[j].ClientCertSHA256
		})
		out = append(out, AdminHostSnapshot{
			Host:    *cloneHost(h),
			Clients: clients,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Host.PortSlot != out[j].Host.PortSlot {
			return out[i].Host.PortSlot < out[j].Host.PortSlot
		}
		if out[i].Host.CreatedAt != out[j].Host.CreatedAt {
			return out[i].Host.CreatedAt < out[j].Host.CreatedAt
		}
		return out[i].Host.HostID < out[j].Host.HostID
	})
	return out
}

var ErrStreaming = errors.New("主机正在串流，请结束串流后再调整端口")

func (s *Store) streamingLocked(h *HostRecord) bool {
	since := s.nowFunc().Unix() - 15
	for _, c := range h.Clients {
		if c != nil && c.stream != nil && c.stream.ObservedAt >= since {
			return true
		}
	}
	return false
}

func (s *Store) AdminUpdateHost(hostID string, update HostUpdate, change NetworkChange) (*HostRecord, error) {
	if !protocol.IsHexID(hostID, 16) {
		return nil, ErrNotFound
	}
	var cleanName string
	if update.Name != nil {
		var err error
		cleanName, err = protocol.SanitizeLabel(*update.Name, protocol.MaxHostNameLen)
		if err != nil {
			return nil, fmt.Errorf("host name: %w", err)
		}
	}
	if update.ApolloHTTPPort != nil {
		if _, err := protocol.ApolloPorts(*update.ApolloHTTPPort); err != nil {
			return nil, err
		}
	}
	if update.PortSlot != nil {
		if *update.PortSlot < 0 || *update.PortSlot > protocol.MaxRelayPort/protocol.PortSlotStride {
			return nil, errors.New("invalid relay slot")
		}
	}

	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("store is closed")
	}
	existing, ok := s.hosts[hostID]
	if !ok {
		return nil, ErrNotFound
	}

	if (update.PortSlot != nil && *update.PortSlot != existing.PortSlot || update.ApolloHTTPPort != nil && *update.ApolloHTTPPort != existing.ApolloHTTPPort) && s.streamingLocked(existing) {
		return nil, ErrStreaming
	}
	updated := *cloneHost(existing)
	if update.Name != nil {
		updated.Name = cleanName
	}
	if update.PortSlot != nil {
		updated.PortSlot = *update.PortSlot
	}
	if update.ApolloHTTPPort != nil {
		updated.ApolloHTTPPort = *update.ApolloHTTPPort
	}

	networkChanged := updated.PortSlot != existing.PortSlot || updated.ApolloHTTPPort != existing.ApolloHTTPPort
	if updated.WGPublicKey != "" && networkChanged {
		usedSlots := make(map[int]bool)
		usedPorts := make(map[int]bool)
		for _, h := range s.hosts {
			if h.HostID == hostID || h.WGPublicKey == "" {
				continue
			}
			usedSlots[h.PortSlot] = true
			ports, _ := protocol.RelayPorts(h.ApolloHTTPPort, h.PortSlot)
			for _, p := range ports {
				usedPorts[p.Port] = true
			}
		}
		if usedSlots[updated.PortSlot] {
			return nil, fmt.Errorf("slot %d is already occupied by another host", updated.PortSlot)
		}
		if !s.relayPortsAvailable(updated.ApolloHTTPPort, updated.PortSlot, usedPorts) {
			return nil, fmt.Errorf("relay ports for slot %d conflict with reserved or existing ports", updated.PortSlot)
		}
	}

	candidate := maps.Clone(s.hosts)
	candidate[hostID] = &updated
	var applyChange NetworkChange
	if networkChanged && updated.WGPublicKey != "" {
		applyChange = change
	}
	if err := s.commitNetworkLocked(candidate, existing, &updated, applyChange); err != nil {
		return nil, err
	}
	return cloneHost(&updated), nil
}

func (s *Store) AdminSwapHostSlots(hostIDA, hostIDB string, syncAll func([]HostRecord) error) error {
	if !protocol.IsHexID(hostIDA, 16) || !protocol.IsHexID(hostIDB, 16) {
		return ErrNotFound
	}
	if hostIDA == hostIDB {
		return errors.New("select two different hosts to swap slots")
	}

	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("store is closed")
	}
	first, okA := s.hosts[hostIDA]
	second, okB := s.hosts[hostIDB]
	if !okA || !okB {
		return ErrNotFound
	}
	if first.WGPublicKey == "" || second.WGPublicKey == "" {
		return errors.New("both hosts must have active WireGuard assignments")
	}
	if s.streamingLocked(first) || s.streamingLocked(second) {
		return ErrStreaming
	}
	if first.PortSlot == second.PortSlot {
		return nil
	}

	candidate := maps.Clone(s.hosts)
	nextA := cloneHost(first)
	nextB := cloneHost(second)
	nextA.PortSlot, nextB.PortSlot = second.PortSlot, first.PortSlot
	candidate[hostIDA] = nextA
	candidate[hostIDB] = nextB

	// Validate all relay ports across the candidate set (important if hosts use custom ApolloHTTPPort).
	usedPorts := make(map[int]bool)
	for _, h := range candidate {
		if h.WGPublicKey == "" {
			continue
		}
		if !s.relayPortsAvailable(h.ApolloHTTPPort, h.PortSlot, usedPorts) {
			return errors.New("swapped slot ports conflict with reserved or existing ports")
		}
		ports, _ := protocol.RelayPorts(h.ApolloHTTPPort, h.PortSlot)
		for _, p := range ports {
			usedPorts[p.Port] = true
		}
	}

	collectNetwork := func(m map[string]*HostRecord) []HostRecord {
		list := make([]HostRecord, 0, len(m))
		for _, h := range m {
			if h.WGPublicKey != "" {
				list = append(list, *cloneHost(h))
			}
		}
		return list
	}
	prevList := collectNetwork(s.hosts)
	nextList := collectNetwork(candidate)

	if syncAll != nil {
		s.mu.Unlock()
		err := syncAll(nextList)
		s.mu.Lock()
		if err != nil {
			return errors.Join(ErrApplyNetwork, err)
		}
	}
	if err := s.saveHostsLocked(candidate); err != nil {
		if syncAll != nil {
			s.mu.Unlock()
			err = errors.Join(err, syncAll(prevList))
			s.mu.Lock()
		}
		return errors.Join(ErrApplyNetwork, err)
	}
	s.hosts = candidate
	return nil
}

func (s *Store) AdminDeleteHost(hostID string, change NetworkChange) error {
	if !protocol.IsHexID(hostID, 16) {
		return ErrNotFound
	}
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("store is closed")
	}
	host := s.hosts[hostID]
	if host == nil {
		return ErrNotFound
	}
	candidate := maps.Clone(s.hosts)
	delete(candidate, hostID)
	if err := s.commitNetworkLocked(candidate, host, nil, change); err != nil {
		return err
	}
	for hash, ticket := range s.pairTickets {
		if ticket.HostID == hostID {
			delete(s.pairTickets, hash)
		}
	}
	for fp := range host.Clients {
		inUse := false
		for _, remaining := range s.hosts {
			if remaining.Clients[fp] != nil {
				inUse = true
				break
			}
		}
		if !inUse {
			delete(s.parsedCerts, fp)
		}
	}
	return nil
}
