// Package events is a tiny in-process fan-out hub. The PC service pushes a
// "state changed" signal whenever background work finishes; the management
// page listens over SSE and refreshes itself. No polling, no manual refresh.
package events

import "sync"

type Hub struct {
	mu   sync.Mutex
	subs map[chan struct{}]struct{}
}

func New() *Hub { return &Hub{subs: make(map[chan struct{}]struct{})} }

// Subscribe returns a buffered channel and an unsubscribe function. Drops are
// safe: a subscriber that is behind will still see the latest state on its
// next refresh, so notifications never block the background worker.
func (h *Hub) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

func (h *Hub) Notify() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
