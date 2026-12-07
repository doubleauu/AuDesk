package core

import (
	"sync"

	"audesk/protocol"
)

// CursorHub assigns positions for the service lifetime and fans out to P2P
// readers. A sampler from a revoked generation cannot change current state.
type CursorHub struct {
	mu          sync.Mutex
	snapshot    protocol.CursorSnapshot
	sampling    bool
	subscribers map[chan protocol.CursorSnapshot]struct{}
	demand      chan struct{}
}

func NewCursorHub() *CursorHub {
	return &CursorHub{
		snapshot: protocol.CursorSnapshot{
			Version: protocol.CursorVersion, Generation: 1, Seq: 1, CursorState: protocol.UnknownCursor(),
		},
		subscribers: make(map[chan protocol.CursorSnapshot]struct{}),
		demand:      make(chan struct{}),
	}
}

func (h *CursorHub) SubscribeCursor() (<-chan protocol.CursorSnapshot, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	updates := make(chan protocol.CursorSnapshot, 1)
	updates <- h.snapshot
	h.subscribers[updates] = struct{}{}
	if len(h.subscribers) == 1 {
		h.signalDemand()
	}
	return updates, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, present := h.subscribers[updates]; !present {
			return
		}
		delete(h.subscribers, updates)
		close(updates)
		if len(h.subscribers) == 0 {
			h.sampling = false
			h.advance()
			h.signalDemand()
		}
	}
}

// CursorDemand returns the current demand and a notification of future changes.
func (h *CursorHub) CursorDemand() (bool, <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subscribers) != 0, h.demand
}

func (h *CursorHub) signalDemand() {
	close(h.demand)
	h.demand = make(chan struct{})
}

func (h *CursorHub) BeginCursorSampling() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subscribers) == 0 {
		return 0
	}
	h.advance()
	h.sampling = true
	return h.snapshot.Generation
}

func (h *CursorHub) ReportCursor(generation uint64, state protocol.CursorState) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.sampling || generation != h.snapshot.Generation || !state.Valid() {
		return false
	}
	if state != h.snapshot.CursorState {
		h.snapshot.Seq++
		h.snapshot.CursorState = state
		h.publish()
	}
	return true
}

func (h *CursorHub) EndCursorSampling(generation uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sampling && generation == h.snapshot.Generation {
		h.sampling = false
		h.advance()
	}
}

func (h *CursorHub) advance() {
	h.snapshot.Generation++
	h.snapshot.Seq = 1
	h.snapshot.CursorState = protocol.UnknownCursor()
	h.publish()
}

func (h *CursorHub) publish() {
	for updates := range h.subscribers {
		select {
		case <-updates:
		default:
		}
		updates <- h.snapshot
	}
}
