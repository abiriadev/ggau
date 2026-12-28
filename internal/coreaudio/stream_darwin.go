package coreaudio

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/ironpark/ggau/internal/driver"
)

// handles maps the user data of the shared callbacks to Go values. Lookups
// take no lock because audio callbacks make them.
var handles registry

type registry struct {
	mu   sync.Mutex
	last uintptr
	m    atomic.Pointer[map[uintptr]any] // replaced, never changed
}

func (r *registry) add(v any) uintptr {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.last++
	h := r.last
	r.edit(func(m map[uintptr]any) { m[h] = v })
	return h
}

func (r *registry) remove(h uintptr) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.edit(func(m map[uintptr]any) { delete(m, h) })
}

func (r *registry) edit(fn func(map[uintptr]any)) {
	next := map[uintptr]any{}
	if m := r.m.Load(); m != nil {
		maps.Copy(next, *m)
	}
	fn(next)
	r.m.Store(&next)
}

func (r *registry) get(h uintptr) any {
	if m := r.m.Load(); m != nil {
		return (*m)[h]
	}
	return nil
}

// gate admits callbacks while a stream runs. It knows which threads are in a
// callback, so that a stream can tell when it is stopped from one. A purego
// callback keeps its goroutine on the thread, so the thread identifies it.
type gate struct {
	open  atomic.Bool
	lanes [2]atomic.Uintptr // thread in each kind of callback, or 0
	left  chan struct{}
}

func (g *gate) enter(lane int) bool {
	if !g.lanes[lane].CompareAndSwap(0, thread()) {
		return false
	}
	if !g.open.Load() {
		g.leave(lane)
		return false
	}
	return true
}

func (g *gate) leave(lane int) {
	g.lanes[lane].Store(0)
	if !g.open.Load() {
		select {
		case g.left <- struct{}{}:
		default:
		}
	}
}

func (g *gate) inside() bool {
	t := thread()
	return g.lanes[0].Load() == t || g.lanes[1].Load() == t
}

// wait returns once no callback runs. The gate must be closed.
func (g *gate) wait() {
	for i := range g.lanes {
		for g.lanes[i].Load() != 0 {
			<-g.left
		}
	}
}

// machine is the OS side of a stream. control serializes the calls.
type machine interface {
	reset() // before a start, while no callback is let in
	start() error
	halt() // no callback starts after it returns
	dispose()
}

const (
	wantStop = 1 << iota
	wantClose
)

var errInside = errors.New("coreaudio: Start called from the stream's own callback")

// control implements the life of a stream around a machine. A callback never
// takes mu, so waiting for callbacks with mu held cannot deadlock: what a
// callback asks for is left in pending, for whoever holds mu next.
type control struct {
	gate
	m      machine
	onLost driver.LostFunc

	mu      sync.Mutex
	running bool
	closed  bool
	lost    error
	pending atomic.Int32
	losing  atomic.Bool
}

func (c *control) init(m machine, onLost driver.LostFunc) {
	c.m, c.onLost, c.left = m, onLost, make(chan struct{}, 1)
}

func (c *control) Start() error {
	if c.inside() {
		return errInside
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.settle()
	switch {
	case c.closed:
		return driver.ErrClosed
	case c.lost != nil:
		return c.lost
	case c.running:
		return nil
	}
	c.m.reset()
	c.open.Store(true)
	c.running = true
	if err := c.m.start(); err != nil {
		c.halt()
		return err
	}
	c.settle()
	return nil
}

func (c *control) Stop() error { return c.end(wantStop) }

func (c *control) Close() error { return c.end(wantClose) }

func (c *control) end(want int32) error {
	c.pending.Or(want)
	if c.inside() {
		c.open.Store(false)
		go c.locked(c.settle)
		return nil
	}
	c.locked(c.settle)
	return nil
}

func (c *control) locked(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn()
}

// settle carries out pending requests. mu is held.
func (c *control) settle() {
	want := c.pending.Swap(0)
	if want != 0 && c.running {
		c.halt()
	}
	if want&wantClose != 0 && !c.closed {
		c.closed = true
		c.m.dispose()
	}
}

// halt stops the machine and waits for its callbacks. mu is held.
func (c *control) halt() {
	c.open.Store(false)
	c.m.halt()
	c.wait()
	c.running = false
}

// lose ends the stream for good. It returns at once and may be called from
// anywhere. The owner hears of it only if the stream was running; otherwise
// the next Start returns err.
func (c *control) lose(err error) {
	if !c.losing.CompareAndSwap(false, true) {
		return
	}
	c.open.Store(false)
	go func() {
		c.mu.Lock()
		c.settle()
		tell := c.running
		if tell {
			c.halt()
		}
		c.lost = err
		c.mu.Unlock()
		if tell && c.onLost != nil {
			c.onLost(err)
		}
	}()
}

// change is what happened to a device under a stream.
type change int

const (
	unchanged   change = iota
	moved              // another device is the default now
	reformatted        // the device's rate or channel count changed
	gone
)

// endpoint is a device in use by a stream.
type endpoint struct {
	kind     driver.Kind
	uid      string // empty to use the default device
	dev      uint32
	rate     float64
	channels int
}

func (h *hal) endpoint(uid string, kind driver.Kind) (*endpoint, error) {
	dev, err := h.find(uid, kind)
	if err != nil {
		return nil, err
	}
	e := &endpoint{kind: kind, uid: uid}
	h.bind(e, dev)
	return e, nil
}

func (h *hal) bind(e *endpoint, dev uint32) {
	e.dev, e.rate, e.channels = dev, h.rate(dev), h.channels(dev, e.kind)
}

func (h *hal) inspect(e *endpoint) change {
	switch {
	case e.uid == "" && h.defaultDevice(e.kind) != e.dev:
		return moved
	case !h.alive(e.dev):
		return gone
	case h.rate(e.dev) != e.rate || h.channels(e.dev, e.kind) != e.channels:
		return reformatted
	}
	return unchanged
}

// properties are the ones whose change calls for an inspect.
func (e *endpoint) properties() []property {
	p := []property{
		{e.dev, propAlive, scopeGlobal},
		{e.dev, propRate, scopeGlobal},
		{e.dev, propStreams, scopeOf(e.kind)},
	}
	if e.uid == "" {
		sel := uint32(propDefaultOutput)
		if e.kind == driver.Input {
			sel = propDefaultInput
		}
		p = append(p, property{systemObject, sel, scopeGlobal})
	}
	return p
}

func lostDevice(what string, err error) error { return fmt.Errorf("coreaudio: %s: %w", what, err) }

// timeline finds lost frames in the time stamps of captured audio.
type timeline struct {
	next    float64 // sample time after the last frame
	host    uint64  // of the last block, 0 if unknown
	frames  int     // in the last block
	started bool
}

// maxSkew is how far the two clocks of a time stamp may disagree, in frames,
// before the sample time is taken to have started over.
const maxSkew = driver.SampleRate / 10

// gap returns the frames lost between the last block and one of n frames at t.
func (l *timeline) gap(t *timeStamp, n int, perTick float64) int64 {
	if !t.has(stampSampleValid) {
		return 0
	}
	lost := t.sample - l.next
	if t.has(stampHostValid) && l.host != 0 {
		byHost := float64(int64(t.host-l.host))*perTick*driver.SampleRate/1e9 - float64(l.frames)
		if math.Abs(byHost-lost) > maxSkew {
			lost = byHost
		}
	}
	first := !l.started
	*l = timeline{next: t.sample + float64(n), frames: n, started: true}
	if t.has(stampHostValid) {
		l.host = t.host
	}
	if first || lost < 2 { // one frame is rounding by a rate converter
		return 0
	}
	return int64(math.Round(lost))
}

// onThread runs fn on one OS thread, as a callback does.
func onThread(fn func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	fn()
}
