package ggau

import "sync"

// Event is what Config.OnEvent receives: [DevicesChanged], [DeviceLost],
// [StreamError], [StreamReopened], [EchoChanged] or [SinkFailed].
//
// Origin fields hold the *Engine for its output, a *Recorder or a *Session.
type Event interface{ event() }

// DevicesChanged reports that a device or a default device came, went or
// changed. Events begin with the first use of a device or call of Devices.
type DevicesChanged struct{}

// DeviceLost reports that the device a stream was told to use is gone. The
// stream has stopped. Players on the engine's output are paused and may be
// played again, on this device if it came back or after SetOutput.
type DeviceLost struct {
	Origin any
	Device string // ID
	Err    error
}

// StreamError reports that a stream could not be opened or broke. While
// Retrying is true ggau keeps trying; otherwise the stream has stopped, and
// players on the engine's output are paused.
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

// SinkFailed reports that a Sink returned an error and was closed. A recorder
// stops with it; a session goes on.
type SinkFailed struct {
	Origin any
	Sink   Sink
	Err    error
}

func (DevicesChanged) event() {}
func (DeviceLost) event()     {}
func (StreamError) event()    {}
func (StreamReopened) event() {}
func (EchoChanged) event()    {}
func (SinkFailed) event()     {}

// events hands events to one handler in order. Its goroutine exists only while
// something is queued.
type events struct {
	handle func(Event)

	mu      sync.Mutex
	queue   []Event
	running bool
	closed  bool
}

func (q *events) emit(ev Event) {
	if q.handle == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.queue = append(q.queue, ev)
	if !q.running {
		q.running = true
		go q.run()
	}
}

func (q *events) run() {
	for {
		q.mu.Lock()
		if len(q.queue) == 0 {
			q.running = false
			q.mu.Unlock()
			return
		}
		ev := q.queue[0]
		q.queue = q.queue[1:]
		q.mu.Unlock()
		q.handle(ev)
	}
}

// close drops what is queued. It does not wait, since the handler itself may
// be closing the engine.
func (q *events) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed, q.queue = true, nil
}
