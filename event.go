package ggau

import (
	"slices"
	"sync"
)

// Event is what Engine.Subscribe delivers: [DevicesChanged], [DeviceLost],
// [StreamError], [StreamReopened], [EchoChanged] or [SinkFailed].
//
// Origin fields hold the *Engine for its output, a *Recorder or a *Session.
type Event interface{ event() }

// DevicesChanged reports that a device or a default device came, went or
// changed. Events begin with the first use of a device or call of Devices.
type DevicesChanged struct{}

// DeviceLost reports that the device a stream was told to use is gone. That
// ends a recorder or session; see their Done. Players on the engine's output
// are paused and may be played again, on this device if it came back or after
// SetOutput.
type DeviceLost struct {
	Origin any
	Device string // ID
	Err    error
}

// StreamError reports that a stream could not be opened or broke. While
// Retrying is true ggau keeps trying; otherwise it has given up, with the same
// effects as [DeviceLost].
type StreamError struct {
	Origin   any
	Err      error
	Retrying bool
}

// StreamReopened reports that a stream runs again after an error, or moved to
// the new default device.
type StreamReopened struct{ Origin any }

// EchoChanged reports a new state of a session's echo cancellation.
type EchoChanged struct {
	Session *Session
	State   EchoState
}

// SinkFailed reports that writing to a Sink failed, which ends its recorder. A
// session goes on.
type SinkFailed struct {
	Recorder *Recorder
	Err      error
}

func (DevicesChanged) event() {}
func (DeviceLost) event()     {}
func (StreamError) event()    {}
func (StreamReopened) event() {}
func (EchoChanged) event()    {}
func (SinkFailed) event()     {}

// Subscribe calls fn with every event from now on, one at a time and in order.
// Subscribe before the first use of a device to miss nothing. fn runs in a
// goroutine of its own, so it may take its time and call into the engine.
//
// cancel ends that. It does not wait for a call of fn that is in progress, and
// may be called more than once. Closing the engine cancels all subscriptions.
func (e *Engine) Subscribe(fn func(Event)) (cancel func()) {
	return e.events.subscribe(fn)
}

// events hands events to its subscribers.
type events struct {
	mu     sync.Mutex
	subs   []*subscriber
	closed bool
}

// subscriber has a queue, so that a slow one does not hold up the others. Its
// goroutine exists only while something is queued.
type subscriber struct {
	handle  func(Event)
	queue   []Event
	running bool
}

func (q *events) subscribe(fn func(Event)) (cancel func()) {
	s := &subscriber{handle: fn}
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.closed {
		q.subs = append(q.subs, s)
	}
	return func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		s.queue = nil
		q.subs = slices.DeleteFunc(q.subs, func(o *subscriber) bool { return o == s })
	}
}

func (q *events) emit(ev Event) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, s := range q.subs {
		s.queue = append(s.queue, ev)
		if !s.running {
			s.running = true
			go q.run(s)
		}
	}
}

func (q *events) run(s *subscriber) {
	for {
		q.mu.Lock()
		if len(s.queue) == 0 {
			if cap(s.queue) > 64 {
				s.queue = nil
			} else {
				s.queue = s.queue[:0]
			}
			s.running = false
			q.mu.Unlock()
			return
		}
		ev := s.queue[0]
		s.queue[0] = nil
		s.queue = s.queue[1:]
		if len(s.queue) == 0 && cap(s.queue) <= 64 {
			s.queue = s.queue[:0]
		}
		q.mu.Unlock()
		s.handle(ev)
	}
}

// close drops what is queued. It does not wait, since a handler itself may be
// closing the engine.
func (q *events) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, s := range q.subs {
		s.queue = nil
	}
	q.subs, q.closed = nil, true
}
