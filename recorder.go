package ggau

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/ggau/internal/driver"
)

// RecordConfig configures a recording.
type RecordConfig struct {
	// Device is the ID of the microphone, or empty for the default one, which
	// is followed when it changes.
	Device string
	// Format is what the Sink receives. A zero SampleRate means 48 kHz and
	// zero Channels means mono.
	Format Format
}

// RecordStats describes a recording.
type RecordStats struct {
	Format Format
	// Frames is the length at Format's rate. It includes all gaps but one at
	// the very end, whose Frame equals Frames.
	Frames int64
	Gaps   []Gap
}

// Duration is the length as time.
func (s RecordStats) Duration() time.Duration {
	if s.Format.SampleRate == 0 {
		return 0
	}
	return timeAt(s.Frames, s.Format.SampleRate)
}

// Gap is a stretch of audio that was lost because the Sink was too slow, the
// system skipped it, or the device was away.
type Gap struct {
	Frame  int64 // where it starts
	Frames int64
	Epoch  int // of the audio after it; see Block
}

// Recorder is a recording in progress.
type Recorder struct {
	eng   *Engine
	tap   *tap
	link  *link
	level meter
	begun atomic.Bool // the sink was started

	mu       sync.Mutex
	gone     error // why the device stopped for good
	closed   bool
	stopping bool
	finished chan struct{} // closed when Stop has its result
}

// Record opens a microphone and writes to sink until Stop or Close. ctx only
// limits the opening, which can take long while the user is asked for
// permission. The sink is the recorder's from here on: it is closed exactly
// once, even if Record fails, and even without a Start if the device could not
// be opened.
func (e *Engine) Record(ctx context.Context, sink Sink, c RecordConfig) (*Recorder, error) {
	f := c.Format
	if f.SampleRate == 0 {
		f.SampleRate = rate
	}
	if f.Channels == 0 {
		f.Channels = 1
	}
	if err := f.check(); err != nil {
		sink.Close()
		return nil, fmt.Errorf("record: %w", err)
	}
	r := &Recorder{eng: e, finished: make(chan struct{})}
	r.tap = newTap(sink, f, e.syncGate(), r.sinkFailed)
	r.link = newLink(e, r, []use{{kind: driver.Input, id: c.Device}}, hooks{
		open: r.open, flow: r.flow, gone: r.lost,
	})
	err := e.own(r)
	if err == nil {
		err = r.link.connect(ctx)
	} else {
		r.link.abandon()
	}
	if err != nil {
		e.disown(r)
		r.tap.discard()
		if r.begun.CompareAndSwap(false, true) {
			sink.Close()
		} else {
			r.tap.leave()
		}
		return nil, fmt.Errorf("record: %w", err)
	}
	return r, nil
}

func (e *Engine) syncGate() *gate {
	if e.sync {
		return newGate()
	}
	return nil
}

func (r *Recorder) open(ctx context.Context, epoch int, uses []use, lost driver.LostFunc) (driver.Stream, error) {
	b, err := r.eng.backend()
	if err != nil {
		return nil, err
	}
	st, err := b.OpenInput(ctx, driver.InputConfig{
		DeviceID: uses[0].id,
		Channels: r.tap.out.Channels,
		OnLost:   lost,
		Capture: func(c driver.Captured) {
			r.level.add(c.Samples, r.tap.out.Channels)
			r.tap.push(c, epoch)
		},
	})
	if err != nil {
		return nil, err
	}
	if err := r.begin(ctx); err != nil {
		st.Close()
		return nil, err
	}
	return st, nil
}

// begin starts the sink, once there is a device.
func (r *Recorder) begin(ctx context.Context) error {
	if !r.begun.CompareAndSwap(false, true) {
		return nil
	}
	return r.tap.begin(ctx)
}

// begin starts the tap's goroutine and waits for the sink's Start.
func (t *tap) begin(ctx context.Context) error {
	started := make(chan error, 1)
	go t.run(started)
	select {
	case err := <-started:
		return err
	case <-ctx.Done():
		t.discard()
		return ctx.Err()
	}
}

func (r *Recorder) flow(on bool) {
	if !on {
		r.level.clear()
	}
}

func (r *Recorder) lost(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gone = err
}

// sinkFailed runs on the tap's goroutine.
func (r *Recorder) sinkFailed(err error) {
	r.eng.events.emit(SinkFailed{Origin: r, Sink: r.tap.sink, Err: err})
	r.link.cancel() // no use keeping the microphone open
}

// Level is the loudness of what is being recorded.
func (r *Recorder) Level() Level { return r.level.level() }

// Stats describes the recording so far.
func (r *Recorder) Stats() RecordStats { return r.tap.snapshot() }

// Stop closes the microphone, writes what is left and closes the sink. The
// stats are valid even with an error, which is the sink's, or else the reason
// why the device stopped before. Stop waits for the sink as long as it takes,
// unless Close is called meanwhile.
func (r *Recorder) Stop() (RecordStats, error) {
	r.link.close()
	r.mu.Lock()
	first := !r.stopping
	r.stopping = true
	if !r.closed {
		r.tap.finish()
	}
	r.mu.Unlock()
	if first {
		go func() {
			<-r.tap.done
			r.eng.disown(r)
			close(r.finished)
		}()
	}
	select {
	case <-r.finished:
	case <-r.tap.abort:
		r.tap.leave()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	err := r.tap.failure()
	if err == nil && r.closed {
		err = ErrClosed
	}
	if err == nil {
		err = r.gone
	}
	if err != nil {
		err = fmt.Errorf("record: %w", err)
	}
	return r.tap.snapshot(), err
}

// Close ends the recording and discards what was not written yet. The sink is
// still closed. After Stop it does nothing.
func (r *Recorder) Close() error {
	r.mu.Lock()
	r.closed = r.closed || !isClosed(r.tap.done)
	r.mu.Unlock()
	r.tap.discard()
	r.link.close()
	r.tap.leave()
	r.eng.disown(r)
	if err := r.tap.failure(); err != nil {
		return fmt.Errorf("record: %w", err)
	}
	return nil
}
