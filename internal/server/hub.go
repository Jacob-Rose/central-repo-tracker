package server

import (
	"context"
	"sync"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// Hub fans out in-process events: "something changed" to open UI pages (SSE),
// and rescan hints to agents long-polling /v1/agent/events.
type Hub struct {
	mu      sync.Mutex
	ui      map[chan struct{}]struct{}
	waiters map[string][]chan proto.Hint
	pending map[string]*proto.Hint
}

func NewHub() *Hub {
	return &Hub{
		ui:      map[chan struct{}]struct{}{},
		waiters: map[string][]chan proto.Hint{},
		pending: map[string]*proto.Hint{},
	}
}

func (h *Hub) SubscribeUI() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	h.ui[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.ui, ch)
		h.mu.Unlock()
	}
}

// NotifyUI never blocks; a page that is already due to refresh is skipped.
func (h *Hub) NotifyUI() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.ui {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Hint queues a rescan hint for a device, delivering it to a waiting long-poll
// if there is one.
func (h *Hub) Hint(deviceID string, hint proto.Hint) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ws := h.waiters[deviceID]; len(ws) > 0 {
		for _, w := range ws {
			w <- hint
		}
		delete(h.waiters, deviceID)
		return
	}
	p := h.pending[deviceID]
	if p == nil {
		p = &proto.Hint{}
		h.pending[deviceID] = p
	}
	p.All = p.All || hint.All
	p.Rescan = append(p.Rescan, hint.Rescan...)
}

// WaitHint blocks until a hint arrives, the timeout passes, or ctx ends.
func (h *Hub) WaitHint(ctx context.Context, deviceID string, timeout time.Duration) *proto.Hint {
	h.mu.Lock()
	if p := h.pending[deviceID]; p != nil {
		delete(h.pending, deviceID)
		h.mu.Unlock()
		return p
	}
	ch := make(chan proto.Hint, 1)
	h.waiters[deviceID] = append(h.waiters[deviceID], ch)
	h.mu.Unlock()

	remove := func() {
		h.mu.Lock()
		ws := h.waiters[deviceID]
		for i, w := range ws {
			if w == ch {
				h.waiters[deviceID] = append(ws[:i], ws[i+1:]...)
				break
			}
		}
		h.mu.Unlock()
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case hint := <-ch:
		return &hint
	case <-t.C:
		remove()
	case <-ctx.Done():
		remove()
	}
	// A hint may have raced in between the timeout and remove().
	select {
	case hint := <-ch:
		return &hint
	default:
		return nil
	}
}

// UICount is the number of open UI event streams.
func (h *Hub) UICount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.ui)
}
