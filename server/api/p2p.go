package api

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strconv"
	"sync"
	"time"

	"audesk/protocol"
)

type p2pTicket struct {
	created      int64
	host, client string
	expires      time.Time
	value        protocol.P2PSession
}

type p2pDirectory struct {
	mu       sync.Mutex
	ready    map[string]time.Time
	tickets  map[string]*p2pTicket
	changed  chan struct{}
	revision uint64
}

func newP2PDirectory() *p2pDirectory {
	return &p2pDirectory{
		ready: make(map[string]time.Time), tickets: make(map[string]*p2pTicket),
		changed: make(chan struct{}), revision: 1,
	}
}

func (p *p2pDirectory) notify() {
	close(p.changed)
	p.changed = make(chan struct{})
	p.revision++
}

func (p *p2pDirectory) expire(now time.Time) {
	for id, expiry := range p.ready {
		if !expiry.After(now) {
			delete(p.ready, id)
		}
	}
	for id, ticket := range p.tickets {
		if !ticket.expires.After(now) {
			delete(p.tickets, id)
		}
	}
}

func (p *p2pDirectory) revoke(host, client string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if client == "" {
		delete(p.ready, host)
	}
	for id, ticket := range p.tickets {
		if ticket.host == host && (client == "" || ticket.client == client) {
			delete(p.tickets, id)
		}
	}
	p.notify()
}

func (s *Server) effectiveP2PSTUN() []string {
	rc := s.store.RuntimeConfig()
	if rc.P2PEnabled != nil {
		if !*rc.P2PEnabled {
			return nil
		}
		if len(rc.P2PSTUN) == 2 {
			return rc.P2PSTUN
		}
		if len(s.cfg.P2PSTUN) == 2 {
			return s.cfg.P2PSTUN
		}
		if len(s.cfg.DefaultP2PSTUN) == 2 {
			return s.cfg.DefaultP2PSTUN
		}
		return []string{"stun:stun.cloudflare.com:3478", "stun:global.stun.twilio.com:3478"}
	}
	if len(s.cfg.P2PSTUN) != 2 {
		return nil
	}
	if len(rc.P2PSTUN) == 2 {
		return rc.P2PSTUN
	}
	return s.cfg.P2PSTUN
}

func (s *Server) handleP2PInbox(w http.ResponseWriter, r *http.Request) {
	stun := s.effectiveP2PSTUN()
	if len(stun) != 2 {
		http.NotFound(w, r)
		return
	}
	host, ok := s.authHost(w, r)
	if !ok {
		return
	}
	p := s.p2p
	p.mu.Lock()
	now := s.nowFunc()
	p.expire(now)
	p.ready[host.HostID] = now.Add(25 * time.Second)
	changed := p.changed
	wait := r.URL.Query().Get("after") == strconv.FormatUint(p.revision, 10)
	p.mu.Unlock()

	if wait {
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-changed:
		case <-timer.C:
		case <-r.Context().Done():
			return
		}
	}
	p.mu.Lock()
	p.expire(s.nowFunc())
	inbox := protocol.P2PInbox{Revision: p.revision, STUN: s.effectiveP2PSTUN()}
	for _, ticket := range p.tickets {
		if ticket.host == host.HostID {
			value := ticket.value
			if value.Answer != nil || value.Rejected {
				value.Offer = nil
			}
			value.Answer = nil
			inbox.Sessions = append(inbox.Sessions, value)
		}
	}
	p.mu.Unlock()
	writeJSON(w, http.StatusOK, inbox)
}

func (s *Server) handleP2PCreate(w http.ResponseWriter, r *http.Request) {
	if len(s.effectiveP2PSTUN()) != 2 {
		http.NotFound(w, r)
		return
	}
	host, client, body, ok := s.authClient(w, r)
	if !ok {
		return
	}
	var offer protocol.P2POffer
	if decodeStrictJSON(body, &offer) != nil || !offer.Description.Valid() {
		writeError(w, http.StatusBadRequest, "invalid P2P offer")
		return
	}
	if len(body) > protocol.MaxP2PDescriptionBytes {
		writeError(w, http.StatusBadRequest, "P2P offer is too large")
		return
	}
	p := s.p2p
	p.mu.Lock()
	defer p.mu.Unlock()
	now := s.nowFunc()
	p.expire(now)
	if !p.ready[host.HostID].After(now) || !s.store.HasAuthorizedClient(host.HostID, client) {
		writeError(w, http.StatusServiceUnavailable, "P2P host unavailable")
		return
	}
	count := 0
	for _, ticket := range p.tickets {
		if ticket.host == host.HostID {
			count++
			if ticket.client == client {
				writeError(w, http.StatusConflict, "P2P session already exists")
				return
			}
		}
	}
	if count >= 8 || len(p.tickets) >= 256 {
		writeError(w, http.StatusTooManyRequests, "P2P capacity reached")
		return
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		writeError(w, http.StatusInternalServerError, "P2P session unavailable")
		return
	}
	value := protocol.P2PSession{ID: hex.EncodeToString(id[:]), Offer: &offer}
	expiry := now.Add(6 * time.Second)
	if offer.Deep {
		expiry = now.Add(35 * time.Second)
	}
	p.tickets[value.ID] = &p2pTicket{now.Unix(), host.HostID, client, expiry, value}
	s.cfg.History.signal(host.HostID, now.Unix(), false)
	p.notify()
	writeJSON(w, http.StatusCreated, protocol.P2PSession{ID: value.ID})
}

func (s *Server) handleP2PAnswer(w http.ResponseWriter, r *http.Request) {
	if len(s.effectiveP2PSTUN()) != 2 {
		http.NotFound(w, r)
		return
	}
	host, ok := s.authHost(w, r)
	if !ok {
		return
	}
	var answer protocol.ICEDescription
	if body, err := readJSON(w, r, &answer); err != nil || len(body) > protocol.MaxP2PDescriptionBytes {
		writeError(w, http.StatusBadRequest, "invalid P2P answer")
		return
	}
	rejected := answer.Username == "" && answer.Password == "" && answer.Fingerprint == "" &&
		len(answer.Candidates) == 0 && len(answer.Mappings) == 0
	if !rejected && !answer.Valid() {
		writeError(w, http.StatusBadRequest, "invalid P2P answer")
		return
	}
	p := s.p2p
	p.mu.Lock()
	defer p.mu.Unlock()
	p.expire(s.nowFunc())
	ticket := p.tickets[r.PathValue("sid")]
	if ticket == nil || ticket.host != host.HostID || ticket.value.Answer != nil || ticket.value.Rejected {
		writeError(w, http.StatusNotFound, "P2P offer unavailable")
		return
	}
	ticket.value.Rejected = rejected
	if !rejected {
		ticket.value.Answer = &answer
	}
	p.notify()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleP2PClientSession(w http.ResponseWriter, r *http.Request) {
	if len(s.effectiveP2PSTUN()) != 2 {
		http.NotFound(w, r)
		return
	}
	host, client, _, ok := s.authClient(w, r)
	if !ok {
		return
	}
	p := s.p2p
	id := r.PathValue("sid")
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		p.mu.Lock()
		now := s.nowFunc()
		p.expire(now)
		ticket := p.tickets[id]
		if ticket == nil || ticket.host != host.HostID || ticket.client != client {
			p.mu.Unlock()
			writeError(w, http.StatusNotFound, "P2P session unavailable")
			return
		}
		switch r.Method {
		case http.MethodDelete:
			delete(p.tickets, id)
			p.notify()
			p.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		case http.MethodPut:
			if ticket.value.Answer == nil {
				p.mu.Unlock()
				writeError(w, http.StatusConflict, "P2P negotiation incomplete")
				return
			}
			if !ticket.value.Active {
				s.cfg.History.signal(ticket.host, ticket.created, true)
			}
			ticket.value.Active = true
			ticket.expires = now.Add(75 * time.Second)
			p.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		value, changed := ticket.value, p.changed
		p.mu.Unlock()
		value.Offer = nil
		if value.Answer != nil || value.Rejected {
			writeJSON(w, http.StatusOK, value)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
			writeJSON(w, http.StatusOK, value)
			return
		case <-changed:
		}
	}
}
