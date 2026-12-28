package ggau

import (
	"context"
	"sync"
	"time"

	"github.com/ironpark/ggau/internal/backend"
	"github.com/ironpark/ggau/internal/bridge"
	"github.com/ironpark/ggau/internal/driver"
)

// Config configures an Engine. The zero value plays on the default device.
type Config struct {
	// OnEvent receives what happens to devices and streams, one event at a
	// time and in order. It may take its time and may call into the engine.
	OnEvent func(Event)
	// Output is the ID of the device to play on, or empty for the default
	// device, which is followed when it changes. See also Engine.SetOutput.
	Output string
	// OutputBuffer is how much audio is queued ahead of the device: 100 ms if
	// zero, and never less than 20 ms or more than a second. Less makes sounds
	// start sooner and makes dropouts on a busy machine likelier.
	OutputBuffer time.Duration
}

// Engine plays and records. Everything runs at 48 kHz inside; devices, sources
// and sinks are converted at the edges. Several engines may exist.
type Engine struct {
	cfg    Config
	sync   bool // see bridge.Options
	events events
	devs   devices
	out    *output

	driverMu sync.Mutex
	open     func() (driver.Backend, error) // nil once it was called
	driver   driver.Backend
	openErr  error

	ctx    context.Context // canceled by Close
	cancel context.CancelFunc
	opens  sync.WaitGroup // driver open calls in progress
	reads  sync.WaitGroup // goroutines that may be reading device lists

	mu     sync.Mutex
	linked map[*link]struct{}
	closed bool
	owned  map[interface{ Close() error }]struct{} // recorders and sessions
}

func init() {
	bridge.NewEngine = func(config any, o bridge.Options) any {
		e := newEngine(config.(Config), func() (driver.Backend, error) { return o.Backend, nil })
		e.sync = o.Synchronous
		e.out = newOutput(e)
		return e
	}
}

// New returns an engine. It touches no device until one is needed, so it
// cannot fail; what goes wrong later is reported where it happens.
func New(c Config) *Engine {
	e := newEngine(c, backend.Open)
	e.out = newOutput(e)
	return e
}

func newEngine(c Config, open func() (driver.Backend, error)) *Engine {
	if c.OutputBuffer <= 0 {
		c.OutputBuffer = 100 * time.Millisecond
	}
	c.OutputBuffer = min(max(c.OutputBuffer, 20*time.Millisecond), time.Second)
	e := &Engine{
		cfg: c, open: open,
		linked: map[*link]struct{}{},
		owned:  map[interface{ Close() error }]struct{}{},
	}
	e.events.handle = c.OnEvent
	e.devs.eng, e.devs.wake = e, make(chan struct{}, 1)
	e.ctx, e.cancel = context.WithCancel(context.Background())
	return e
}

// Close stops all players, recorders and sessions, discarding what they have
// not finished, and closes the devices. Stop recorders first to keep the end
// of their recordings. No event is delivered after it.
func (e *Engine) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	var wait sync.WaitGroup
	for c := range e.owned {
		wait.Go(func() { c.Close() })
	}
	e.mu.Unlock()
	e.events.close()
	wait.Go(e.out.close)
	wait.Wait()
	e.cancel()
	e.links(func(l *link) { <-l.done })
	if within(&e.opens, time.Second) && within(&e.reads, grace) {
		return e.closeBackend()
	}
	go func() { // the driver ignores its canceled context
		e.opens.Wait()
		e.reads.Wait()
		e.closeBackend()
	}()
	return nil
}

// within reports whether w is done before the time d is over.
func within(w *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		w.Wait()
		close(done)
	}()
	limit := time.NewTimer(d)
	defer limit.Stop()
	select {
	case <-done:
		return true
	case <-limit.C:
		return false
	}
}

// backend connects to the system's audio when it is first needed. It may take
// long, so only goroutines counted in opens or reads call it.
func (e *Engine) backend() (driver.Backend, error) {
	e.driverMu.Lock()
	defer e.driverMu.Unlock()
	if e.open != nil {
		e.driver, e.openErr = e.open()
		e.open = nil
	}
	return e.driver, e.openErr
}

func (e *Engine) closeBackend() error {
	e.devs.close()
	e.driverMu.Lock()
	defer e.driverMu.Unlock()
	b := e.driver
	e.open, e.driver, e.openErr = nil, nil, ErrClosed
	if b == nil {
		return nil
	}
	return b.Close()
}

// enter adds to reads, unless the engine is closed.
func (e *Engine) enter() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.closed {
		e.reads.Add(1)
	}
	return !e.closed
}

// Play plays a clip once on the engine's output. If no device can be opened
// the clip is dropped, rather than played late, and Config.OnEvent hears why.
// While the engine is waiting to try a device again, clips are dropped too, for
// the reason given in the last StreamError.
func (e *Engine) Play(c *Clip, opts ...PlayerOption) {
	p := newShot(e.out.mixer, c, opts)
	p.state = Playing
	p.edit(func(c *control) { c.playing = true })
	e.out.add(p)
}

// NewPlayer returns a paused player of src on the engine's output. If src has
// a format that ggau cannot handle, the player ends with that error as soon as
// it is played. Close the player when done with it.
func (e *Engine) NewPlayer(src Source, opts ...PlayerOption) *Player {
	return newPlayer(e.out.mixer, src, opts)
}

// NewBus returns a bus to put players on.
func (e *Engine) NewBus(name string) *Bus { return newBus(name) }

// SetOutput moves the engine's output to another device; empty means the
// default device. What plays goes on there after a short silence.
func (e *Engine) SetOutput(id string) { e.out.setDevice(id) }

// Level is the loudness of the engine's output, sessions excluded.
func (e *Engine) Level() Level { return e.out.mixer.level.level() }

func (e *Engine) addLink(l *link) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return ErrClosed
	}
	e.linked[l] = struct{}{}
	return nil
}

func (e *Engine) removeLink(l *link) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.linked, l)
}

func (e *Engine) links(fn func(*link)) {
	e.mu.Lock()
	ls := make([]*link, 0, len(e.linked))
	for l := range e.linked {
		ls = append(ls, l)
	}
	e.mu.Unlock()
	for _, l := range ls {
		fn(l)
	}
}

// own remembers something to close with the engine.
func (e *Engine) own(c interface{ Close() error }) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return ErrClosed
	}
	e.owned[c] = struct{}{}
	return nil
}

func (e *Engine) disown(c interface{ Close() error }) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.owned, c)
}
