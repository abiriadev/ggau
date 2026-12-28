package wasapi

import (
	"maps"
	"slices"
	"sync"
)

// hub passes device changes on to the functions that watch for them, from one
// goroutine and never from the caller of poke. Changes that arrive while it is
// busy become one.
type hub struct {
	pending chan struct{}
	stop    chan struct{}

	mu   sync.Mutex
	next int
	subs map[int]func()
}

// newHub starts a hub that calls after, following the subscribers, on every
// change.
func newHub(after func()) *hub {
	h := &hub{pending: make(chan struct{}, 1), stop: make(chan struct{}), subs: map[int]func(){}}
	go h.run(after)
	return h
}

func (h *hub) run(after func()) {
	for {
		select {
		case <-h.stop:
			return
		case <-h.pending:
		}
		h.mu.Lock()
		ids := slices.Sorted(maps.Keys(h.subs))
		h.mu.Unlock()
		for _, id := range ids {
			h.mu.Lock()
			fn := h.subs[id] // gone if an earlier one removed it
			h.mu.Unlock()
			if fn != nil {
				fn()
			}
		}
		after()
	}
}

// poke reports a change. It never blocks.
func (h *hub) poke() {
	select {
	case h.pending <- struct{}{}:
	default:
	}
}

// add subscribes fn. The returned function may be called from fn, and does not
// wait for a call in progress.
func (h *hub) add(fn func()) (remove func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	id := h.next
	h.next++
	h.subs[id] = fn
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.subs, id)
	}
}

// close ends the goroutine once it is idle. It must be called once.
func (h *hub) close() { close(h.stop) }
