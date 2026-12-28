package ggau

import (
	"reflect"
	"slices"
	"sync"
)

// Origin is the stream owner named in [DeviceLost], [StreamError] and
// [StreamReopened]: the [*Engine] for its output, a [*Recorder] or a [*Session].
type Origin interface{ origin() }

func (*Engine) origin()   {}
func (*Recorder) origin() {}
func (*Session) origin()  {}

// Event is what Engine.Subscribe delivers: [DevicesChanged], [DeviceLost],
// [StreamError], [StreamReopened], [EchoChanged] or [SinkFailed].
type Event interface{ event() }

// DevicesChanged reports that a device or a default device came, went or
// changed. Events begin with the first use of a device or call of Devices.
type DevicesChanged struct{}

// DeviceLost reports that the device a stream was told to use is gone. That
// ends a recorder or session; see their Done. Players on the engine's output
// are paused and may be played again, on this device if it came back or after
// SetOutput.
type DeviceLost struct {
	Origin Origin
	Device string // ID
	Err    error
}

// StreamError reports that a stream could not be opened or broke. While
// Retrying is true ggau keeps trying; otherwise it has given up, with the same
// effects as [DeviceLost].
type StreamError struct {
	Origin   Origin
	Err      error
	Retrying bool
}

// StreamReopened reports that a stream runs again after an error, or moved to
// the new default device.
type StreamReopened struct{ Origin Origin }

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
	return e.events.subscribe(nil, fn)
}

// On subscribes to events of type E only. Events of other types are not queued
// for fn. It otherwise behaves like [Engine.Subscribe].
func On[E Event](e *Engine, fn func(E)) (cancel func()) {
	if fn == nil {
		return func() {}
	}
	var filter reflect.Type
	if t := reflect.TypeFor[E](); t.Kind() != reflect.Interface {
		filter = t
	}
	return e.events.subscribe(filter, func(ev Event) {
		if typed, ok := ev.(E); ok {
			fn(typed)
		}
	})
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
	filter  reflect.Type // nil matches every Event
	handle  func(Event)
	queue   []Event
	running bool
}

func (q *events) subscribe(filter reflect.Type, fn func(Event)) (cancel func()) {
	if fn == nil {
		return func() {}
	}
	s := &subscriber{filter: filter, handle: fn}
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
	var evType reflect.Type
	for _, s := range q.subs {
		if s.filter != nil {
			if evType == nil {
				evType = reflect.TypeOf(ev)
			}
			if evType != s.filter {
				continue
			}
		}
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

// orderedQueue delivers values to handle one at a time in order, keeping no
// goroutine while empty.
type orderedQueue[T any] struct {
	mu      sync.Mutex
	handle  func(T)
	queue   []T
	running bool
}

func (q *orderedQueue[T]) push(v T) {
	q.mu.Lock()
	q.queue = append(q.queue, v)
	if !q.running {
		q.running = true
		go q.run()
	}
	q.mu.Unlock()
}

func (q *orderedQueue[T]) run() {
	for {
		q.mu.Lock()
		if len(q.queue) == 0 {
			if cap(q.queue) > 64 {
				q.queue = nil
			} else {
				q.queue = q.queue[:0]
			}
			q.running = false
			q.mu.Unlock()
			return
		}
		v := q.queue[0]
		var zero T
		q.queue[0] = zero
		q.queue = q.queue[1:]
		if len(q.queue) == 0 && cap(q.queue) <= 64 {
			q.queue = q.queue[:0]
		}
		q.mu.Unlock()
		q.handle(v)
	}
}
