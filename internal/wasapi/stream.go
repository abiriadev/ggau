package wasapi

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/ggau/internal/driver"
)

// device is what a stream drives. All methods but wake and latency run on the
// stream's thread.
type device interface {
	open() error
	// start begins from an empty queue. After an error stop is called.
	start() error
	// stop drops what is queued. It may be called on a stopped device.
	stop() error
	// wait blocks until wake is called or, when running, audio is due.
	wait(running bool) error
	// service runs the callbacks that are due. It makes no further one once
	// halted is set.
	service(halted *atomic.Bool) error
	close()

	wake()
	latency() (time.Duration, bool)
}

type state int

const (
	stopped state = iota
	running
	closed
)

// stream runs a device on a thread of its own. Start, Stop and Close hand the
// thread the state they want and wait until it is reached, except inside a
// callback: that is the thread itself, which acts once the callback returns.
type stream struct {
	dev      device
	onLost   driver.LostFunc
	onEnd    func()
	threadID func() uint32

	thread atomic.Uint32 // zero when there is none
	halted atomic.Bool   // no further callback
	ended  chan struct{}

	mu       sync.Mutex
	want     state
	restart  bool // stopped since the thread last looked
	inline   bool // started from a callback, so nobody waits for the result
	calls    []call
	failure  error // set by fail
	gone     bool
	goneWith error
}

type call struct {
	start bool
	done  chan error
}

// openStream returns once dev is open, or early when ctx is canceled; the
// device is then closed as soon as it has opened. onEnd is called when the
// device is released, also after a failure to open.
func openStream(ctx context.Context, dev device, onLost driver.LostFunc, onEnd func(), threadID func() uint32) (*stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := &stream{dev: dev, onLost: onLost, onEnd: onEnd, threadID: threadID, ended: make(chan struct{})}
	opened := make(chan error, 1)
	go s.run(opened)
	select {
	case err := <-opened:
		if err != nil {
			<-s.ended
			return nil, err
		}
		return s, nil
	case <-ctx.Done():
		s.request(closed)
		return nil, ctx.Err()
	}
}

func (s *stream) Start() error { return s.request(running) }
func (s *stream) Stop() error  { return s.request(stopped) }

func (s *stream) Close() error {
	s.request(closed)
	if !s.onThread() {
		<-s.ended
	}
	return nil
}

func (s *stream) Latency() (time.Duration, bool) {
	s.mu.Lock()
	gone := s.gone || s.want == closed
	s.mu.Unlock()
	if gone {
		return 0, false
	}
	return s.dev.latency()
}

// fail makes the stream end as lost.
func (s *stream) fail(err error) {
	s.mu.Lock()
	if s.failure == nil {
		s.failure = err
	}
	s.mu.Unlock()
	s.dev.wake()
}

func (s *stream) isGone() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gone
}

func (s *stream) onThread() bool { return s.thread.Load() == s.threadID() }

func (s *stream) request(want state) error {
	inline := s.onThread()
	s.mu.Lock()
	if s.gone || s.want == closed {
		gone, err := s.gone, s.goneError()
		s.mu.Unlock()
		switch {
		case want == running:
			return err
		case want == stopped && !gone && !inline:
			<-s.ended // a Close from a callback has yet to happen
		}
		return nil
	}
	s.want = want
	if want != running {
		s.restart = true
		s.halted.Store(true)
	}
	var c call
	switch {
	case want == closed: // Close waits for the end of the thread
	case inline:
		s.inline = want == running
	default:
		c = call{start: want == running, done: make(chan error, 1)}
		s.calls = append(s.calls, c)
	}
	s.mu.Unlock()
	s.dev.wake()
	if c.done == nil {
		return nil
	}
	return <-c.done
}

func (s *stream) goneError() error {
	if s.goneWith != nil {
		return fmt.Errorf("%w: %w", driver.ErrClosed, s.goneWith)
	}
	return driver.ErrClosed
}

func (s *stream) run(opened chan<- error) {
	// The thread's id tells a call from a callback, so it must be this
	// goroutine's alone. COM and MMCSS want one thread as well.
	runtime.LockOSThread()
	s.thread.Store(s.threadID())

	err := s.dev.open()
	failed := err != nil
	if !failed {
		opened <- nil
		err = s.loop()
	}
	s.dev.close()

	s.mu.Lock()
	lost := err != nil && s.want != closed && !failed
	s.gone, s.goneWith = true, err
	calls := s.calls
	s.calls = nil
	gone := s.goneError()
	s.mu.Unlock()
	reply(calls, gone)
	if s.onEnd != nil {
		s.onEnd()
	}
	if lost && s.onLost != nil {
		s.onLost(err)
	}

	s.thread.Store(0)
	runtime.UnlockOSThread()
	close(s.ended)
	if failed {
		opened <- err
	}
}

// loop returns nil when the stream was closed, or why it was lost.
func (s *stream) loop() error {
	active := false
	for {
		s.mu.Lock()
		want, restart, inline, calls, failure := s.want, s.restart, s.inline, s.calls, s.failure
		s.restart, s.inline, s.calls = false, false, nil
		if want != closed && failure == nil {
			s.halted.Store(false)
		}
		s.mu.Unlock()

		if want == closed || failure != nil {
			if active {
				s.dev.stop()
			}
			reply(calls, orClosed(failure))
			return failure
		}

		if active && (want == stopped || restart) {
			active = false
			if err := s.dev.stop(); err != nil {
				reply(calls, err)
				return err
			}
		}
		var err error
		if want == running && !active {
			if err = s.dev.start(); err == nil {
				active = true
			} else {
				s.dev.stop()
				s.mu.Lock()
				if s.want == running && len(s.calls) == 0 && !s.inline {
					s.want = stopped
				}
				s.mu.Unlock()
			}
		}
		reply(calls, err)
		if err != nil && inline {
			return err
		}

		if err := s.dev.wait(active); err != nil {
			return err
		}
		if active {
			if err := s.dev.service(&s.halted); err != nil {
				return err
			}
		}
	}
}

func orClosed(err error) error {
	if err == nil {
		return driver.ErrClosed
	}
	return err
}

// reply answers the calls that were waiting. A stream that broke did stop.
func reply(calls []call, err error) {
	for _, c := range calls {
		if c.start {
			c.done <- err
		} else {
			c.done <- nil
		}
	}
}
