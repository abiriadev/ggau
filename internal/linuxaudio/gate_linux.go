package linuxaudio

import (
	"sync"
	"sync/atomic"
)

const (
	gateClosed int32 = iota
	gateOpen
	gateShut // for good
)

// gate lets a stream's callback through only while the stream runs. All its
// callbacks come from one goroutine.
type gate struct {
	mu    sync.Mutex // held during a callback
	state atomic.Int32
	owner atomic.Uint64 // goroutine of the callbacks
}

// enter returns false when no callback may run now. Otherwise leave must follow.
func (g *gate) enter() bool {
	g.mu.Lock()
	if g.state.Load() != gateOpen {
		g.mu.Unlock()
		return false
	}
	if g.owner.Load() == 0 {
		g.owner.Store(goid())
	}
	return true
}

func (g *gate) leave() { g.mu.Unlock() }

func (g *gate) open() bool { return g.state.CompareAndSwap(gateClosed, gateOpen) }

// close lets no more callbacks in; wait then waits for a running one.
func (g *gate) close() { g.state.CompareAndSwap(gateOpen, gateClosed) }
func (g *gate) shut()  { g.state.Store(gateShut) }

func (g *gate) wait() {
	g.mu.Lock()
	//lint:ignore SA2001 waiting for the holder is the point
	g.mu.Unlock()
}
