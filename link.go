package ggau

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/ironpark/ggau/internal/driver"
)

// link keeps one driver stream alive. It opens the stream when it is wanted,
// opens it again after a loss, and moves it when other devices are asked for.
// All of that happens in one goroutine.
type link struct {
	eng    *Engine
	origin Origin
	hooks

	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}
	done   chan struct{}
	result chan opened
	first  chan error // receives the outcome of the first open, if set

	mu      sync.Mutex
	cond    sync.Cond
	uses    []use
	moved   bool   // uses was replaced
	lostID  uint64 // attempt that was lost
	lostErr error
	asked   uint64 // counts nudges, and how many have been dealt with
	dealt   uint64
	over    bool

	// st is guarded by stMu so that its latency is not read while it closes.
	stMu    sync.RWMutex
	st      driver.Stream
	lagMu   sync.Mutex
	lastLag time.Duration
	lagOK   bool

	// Only run uses these.
	started bool
	opening context.CancelFunc
	attempt uint64
	epoch   int // streams started so far
	tries   int
	retryAt time.Time
	since   time.Time // when the stream started
	broken  bool      // tell when it runs again
	told    string    // last error reported
	why     error     // last error
	seen    uint64    // version of the device lists
}

// hooks is what differs between kinds of streams. Only open is required.
type hooks struct {
	// open runs in a goroutine of its own. epoch counts the streams started.
	open func(ctx context.Context, epoch int, uses []use, lost driver.LostFunc) (driver.Stream, error)
	// tick runs whenever something may have changed, and again after the
	// time it returns, if that is not zero.
	tick  func() time.Duration
	wants func() bool          // whether the stream should run
	delay func() time.Duration // how long to put off the start; asked again on every wake
	flow  func(bool)           // called before it starts and after it stopped
	// rest runs before the stream stops, so that nothing more is consumed. It
	// may refuse unless the stream must stop.
	rest  func(must bool) bool
	waits func(error) // it cannot be opened now
	gone  func(error) // it stopped and will not come back by itself
	lasts bool        // the link outlives gone, because it can be wanted again
}

// use is one device a stream needs.
type use struct {
	kind driver.Kind
	id   string // empty for the default, which the driver follows
}

type opened struct {
	id  uint64
	st  driver.Stream
	err error
}

func newLink(e *Engine, origin Origin, uses []use, h hooks) *link {
	l := &link{
		eng: e, origin: origin, uses: uses, hooks: h,
		wake: make(chan struct{}, 1), done: make(chan struct{}), result: make(chan opened),
	}
	l.cond.L = &l.mu
	l.ctx, l.cancel = context.WithCancel(e.ctx)
	return l
}

// connect starts the link and waits for its stream to run. ctx only limits
// this first attempt.
func (l *link) connect(ctx context.Context) error {
	first := make(chan error, 1)
	l.first = first
	if err := l.eng.addLink(l); err != nil {
		l.abandon()
		return err
	}
	go l.run()
	select {
	case err := <-first:
		if err != nil {
			l.close()
		}
		return err
	case <-ctx.Done():
		l.close()
		if l.why != nil {
			return fmt.Errorf("%w, after: %w", ctx.Err(), l.why)
		}
		return ctx.Err()
	case <-l.done:
	}
	select {
	case err := <-first:
		return err
	default:
		return ErrClosed
	}
}

// abandon stands in for a goroutine that never starts.
func (l *link) abandon() {
	l.setOver()
	close(l.done)
}

func (l *link) close() {
	l.cancel()
	<-l.done
}

// nudge makes the link look at the world again. In synchronous mode it waits
// until the link has acted on it.
func (l *link) nudge() {
	l.mu.Lock()
	l.asked++
	mine := l.asked
	l.mu.Unlock()
	signal(l.wake)
	if l.eng.sync {
		l.mu.Lock()
		defer l.mu.Unlock()
		for l.dealt < mine && !l.over {
			l.cond.Wait()
		}
	}
}

// retarget changes the devices.
func (l *link) retarget(uses []use) {
	l.mu.Lock()
	l.uses, l.moved = uses, true
	l.mu.Unlock()
}

func (l *link) run() {
	defer l.end()
	l.eng.devs.start()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		l.mu.Lock()
		asked := l.asked
		l.mu.Unlock()
		wait := l.step()
		if wait > 0 && l.opening == nil {
			l.mu.Lock()
			l.dealt = asked
			l.cond.Broadcast()
			l.mu.Unlock()
		}
		timer.Reset(wait)
		select {
		case <-l.ctx.Done():
			return
		case <-l.wake:
		case <-timer.C:
		case r := <-l.result:
			l.settle(r)
		}
		if l.isOver() {
			return
		}
	}
}

func (l *link) end() {
	l.drop()
	l.setOver()
	l.eng.removeLink(l)
	close(l.done)
}

func (l *link) isOver() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.over
}

func (l *link) setOver() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.over = true
	l.cond.Broadcast()
}

const never = time.Hour

// step compares what is with what should be and returns when to look again. 0
// means that there is more to do right now.
func (l *link) step() time.Duration {
	if err := l.takeLost(); err != nil {
		idle := l.idle()
		l.drop()
		if !idle {
			l.failed(err)
		}
		return 0
	}
	if l.follow() {
		return 0
	}
	if l.waits != nil && l.st == nil && l.opening == nil && time.Now().Before(l.retryAt) {
		l.waits(l.why)
	}
	wait := never
	if l.tick != nil {
		if d := l.tick(); d > 0 {
			wait = d
		}
	}
	want := l.wants == nil || l.wants()
	switch {
	case l.opening != nil:
	case !want && l.st == nil: // whoever comes next starts from scratch
		l.calm()
	case want && l.st == nil:
		d := time.Until(l.retryAt)
		if d <= 0 {
			l.begin()
			return wait
		}
		return min(wait, d)
	case want && !l.started:
		if l.delay != nil {
			if d := l.delay(); d > 0 {
				return min(wait, d)
			}
		}
		return l.start()
	case !want && l.started:
		if l.rest != nil && !l.rest(false) {
			return time.Millisecond
		}
		if err := l.st.Stop(); err != nil {
			l.drop()
		}
		l.stopped()
	}
	return wait
}

// idle reports whether losing the stream would not be noticed.
func (l *link) idle() bool { return l.lasts && !l.wants() }

func (l *link) takeLost() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lostErr == nil || l.lostID == l.attempt && l.opening != nil {
		return nil
	}
	err := l.lostErr
	l.lostErr = nil
	if l.lostID != l.attempt || l.st == nil {
		return nil // an older stream
	}
	return err
}

// follow reacts to changes of the device lists and of uses. It reports whether
// it dropped the stream.
func (l *link) follow() bool {
	l.mu.Lock()
	moved := l.moved
	l.moved = false
	l.mu.Unlock()
	if moved {
		return l.move()
	}
	if seq := l.eng.devs.version(); seq != l.seen {
		l.seen = seq
		l.retryAt = time.Time{} // it may work now
	}
	return false
}

// move opens the stream anew, on what is now the right device.
func (l *link) move() bool {
	l.calm()
	if l.st == nil && l.opening == nil {
		return false
	}
	l.broken = l.broken || l.started
	l.drop()
	return true
}

// calm forgets failures.
func (l *link) calm() {
	l.tries, l.retryAt, l.told = 0, time.Time{}, ""
}

// begin opens the stream in another goroutine, because drivers may take
// seconds and might ignore ctx.
func (l *link) begin() {
	l.attempt++
	id, epoch := l.attempt, l.epoch
	ctx, cancel := context.WithCancel(l.ctx)
	l.opening = cancel
	uses := l.devices()
	lost := func(err error) {
		if err == nil {
			err = errors.New("audio stream stopped")
		}
		l.mu.Lock()
		l.lostID, l.lostErr = id, err
		l.mu.Unlock()
		l.nudge()
	}
	l.eng.opens.Add(1)
	go func() {
		defer l.eng.opens.Done()
		st, err := l.open(ctx, epoch, uses, lost)
		select {
		case l.result <- opened{id, st, err}:
		case <-l.done:
			if err == nil {
				st.Close()
			}
		}
	}()
}

// devices returns a copy of uses.
func (l *link) devices() []use {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]use(nil), l.uses...)
}

func (l *link) settle(r opened) {
	if r.id != l.attempt || l.opening == nil {
		if r.err == nil {
			r.st.Close()
		}
		return
	}
	l.opening()
	l.opening = nil
	if r.err != nil {
		l.failed(r.err)
		return
	}
	l.stMu.Lock()
	l.st = r.st
	l.stMu.Unlock()
}

func (l *link) start() time.Duration {
	if l.flow != nil {
		l.flow(true)
	}
	if err := l.st.Start(); err != nil {
		l.drop()
		if l.flow != nil {
			l.flow(false)
		}
		l.failed(err)
		return 0
	}
	l.started, l.since = true, time.Now()
	l.epoch++
	if l.first != nil {
		l.first <- nil
		l.first = nil
	}
	if l.broken {
		l.broken, l.told = false, ""
		l.eng.events.emit(StreamReopened{Origin: l.origin})
	}
	return time.Nanosecond // tick again, now that it runs
}

// drop closes the stream, or abandons the one being opened.
func (l *link) drop() {
	if l.opening != nil {
		l.opening()
		l.opening = nil
		l.attempt++
	}
	if l.st != nil {
		if l.rest != nil {
			l.rest(true)
		}
		l.stMu.Lock()
		l.st.Close()
		l.st = nil
		l.stMu.Unlock()
	}
	l.stopped()
}

func (l *link) stopped() {
	if l.started {
		l.started = false
		if time.Since(l.since) > 5*time.Second {
			l.tries = 0
		}
		if l.flow != nil {
			l.flow(false)
		}
	}
}

// failed decides what an error means: give up or try again later. Only the
// driver knows whether a device is gone: not all are listed, and lists are late.
func (l *link) failed(err error) {
	l.why = err
	changed := errors.Is(err, driver.ErrDeviceChanged)
	if l.first != nil && !changed {
		l.first <- err
		l.first = nil
		l.setOver()
		return
	}
	named := l.named()
	switch {
	case changed:
		l.retry(err)
	case permanent(err):
		l.giveUp(StreamError{Origin: l.origin, Err: err}, err)
	case errors.Is(err, driver.ErrNoDevice) && len(named) > 0:
		l.giveUp(DeviceLost{Origin: l.origin, Device: named[0].id, Err: err}, err)
	default:
		l.retry(err)
	}
}

// named returns the devices that were asked for by their ID.
func (l *link) named() []use {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(l.uses), func(u use) bool { return u.id == "" })
}

// retry schedules the next attempt. The first comes at once, and is not worth
// an event if the driver expects it to work.
func (l *link) retry(err error) {
	if l.first == nil {
		l.broken = true
		if text := err.Error(); text != l.told && (l.tries > 0 || !errors.Is(err, driver.ErrDeviceChanged)) {
			l.told = text
			l.eng.events.emit(StreamError{Origin: l.origin, Err: err, Retrying: true})
		}
	}
	l.retryAt = time.Now().Add(backoff(l.tries))
	l.tries++
}

// backoff is 0 the first time, then 100 ms, doubling up to 5 s.
func backoff(tries int) time.Duration {
	if tries == 0 {
		return 0
	}
	return min(100*time.Millisecond<<min(tries-1, 10), 5*time.Second)
}

func (l *link) giveUp(ev Event, err error) {
	l.drop()
	l.calm()
	l.broken = false
	if l.gone != nil {
		l.gone(err)
	}
	l.tell(ev)
	if !l.lasts {
		l.setOver()
	}
}

// tell sends an event. If a stream has two devices by name, the one that was
// lost has to be found out first.
func (l *link) tell(ev Event) {
	named := l.named()
	if lost, ok := ev.(DeviceLost); ok && len(named) > 1 {
		go func() {
			lost.Device = l.eng.devs.missing(named)
			l.eng.events.emit(lost)
		}()
		return
	}
	l.eng.events.emit(ev)
}

// lag is the driver's latency, 0 while the stream does not run.
func (l *link) lag() (time.Duration, bool) {
	if !l.stMu.TryRLock() { // it is closing
		l.lagMu.Lock()
		defer l.lagMu.Unlock()
		return l.lastLag, l.lagOK
	}
	defer l.stMu.RUnlock()
	if l.st == nil {
		return 0, true
	}
	d, ok := l.st.Latency()
	l.lagMu.Lock()
	defer l.lagMu.Unlock()
	l.lastLag, l.lagOK = d, ok
	return d, ok
}
