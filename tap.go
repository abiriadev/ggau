package ggau

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/ggau/internal/driver"
	"github.com/ironpark/ggau/internal/mix"
)

// tap carries captured audio from a driver's callback to a Sink. The callback
// never waits: what does not fit into the ring is counted as lost.
type tap struct {
	sink  Sink
	out   Format      // what the sink gets; the callback delivers 48 kHz
	gate  *gate       // set in synchronous mode: push waits for the sink
	fail  func(error) // a write failed
	ended func()      // the sink was closed, after a good start
	ring  *mix.Ring
	pkts  [1024]packet
	put   atomic.Uint64 // packets
	taken atomic.Uint64
	lost  atomic.Int64 // frames not yet reported with a packet

	wake  chan struct{}
	drain chan struct{} // closed to finish after what is in the ring
	abort chan struct{} // closed to finish now
	done  chan struct{} // closed when the sink is closed
	stop  sync.Once
	kill  sync.Once

	// Only the goroutine uses these.
	conv  *converter
	buf   []float32
	in    int64     // end of the audio seen, on the 48 kHz timeline
	epoch int       // of the last packet
	next  time.Time // when the last packet ended
	some  bool      // a packet was seen
	gap   int64     // to go with the next block
	cur   packet
	curAt int64 // where cur starts

	mu    sync.Mutex
	err   error // first error of the sink
	stats RecordStats
}

// packet describes one run of samples in the ring.
type packet struct {
	frames int
	gap    int64
	time   time.Time // when it was captured, or a guess
	timed  bool      // time is not a guess
	epoch  int
}

func newTap(s Sink, f Format, g *gate) *tap {
	return &tap{
		sink: s, out: f, gate: g,
		ring: mix.NewRing(rate * f.Channels),
		wake: make(chan struct{}, 1), drain: make(chan struct{}),
		abort: make(chan struct{}), done: make(chan struct{}),
		conv:  newConverter(f.Channels, rate, f.SampleRate),
		stats: RecordStats{Format: f},
	}
}

// push is called from the driver's callback.
func (t *tap) push(c driver.Captured, epoch int) {
	frames := len(c.Samples) / t.out.Channels
	gap := c.Gap + t.lost.Load() // only push changes it
	put := t.put.Load()
	full := len(c.Samples) > t.ring.Cap()-t.ring.Len() || put-t.taken.Load() == uint64(len(t.pkts))
	if frames == 0 || full {
		t.lost.Store(gap + int64(frames))
		return
	}
	t.lost.Store(0)
	p := packet{frames: frames, gap: gap, time: c.Time, timed: !c.Time.IsZero(), epoch: epoch}
	if !p.timed {
		p.time = time.Now().Add(-toTime(int64(frames)))
	}
	t.ring.Write(c.Samples)
	t.pkts[put%uint64(len(t.pkts))] = p
	t.put.Store(put + 1)
	if t.gate != nil {
		t.sync(put + 1)
	}
}

// sync waits until the sink has taken everything, in synchronous mode.
func (t *tap) sync(put uint64) {
	signal(t.wake)
	t.gate.wait(func() bool {
		return t.taken.Load() == put || isClosed(t.abort) || isClosed(t.drain) || isClosed(t.done)
	})
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// run starts the sink, reports how that went, and serves it until the end.
func (t *tap) run(started chan<- error) {
	defer t.gate.open()
	defer close(t.done)
	err := t.sink.Start(t.out)
	if err != nil {
		t.setErr(err)
	}
	started <- err
	if err == nil {
		t.serve()
		t.flush()
	}
	if err := t.sink.Close(); err != nil {
		t.setErr(err)
	}
	if err == nil {
		t.ended()
	}
}

func (t *tap) serve() {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		drained := isClosed(t.drain) // before looking for the last packet
		for t.failure() == nil && !isClosed(t.abort) && t.deliver() {
		}
		if drained || t.failure() != nil {
			return
		}
		select {
		case <-t.wake:
		case <-tick.C:
		case <-t.drain:
		case <-t.abort:
			return
		}
	}
}

// deliver hands one packet to the sink.
func (t *tap) deliver() bool {
	taken := t.taken.Load()
	if taken == t.put.Load() {
		return false
	}
	p := t.pkts[taken%uint64(len(t.pkts))]
	n := p.frames * t.out.Channels
	t.buf = slices.Grow(t.buf[:0], n)[:n]
	t.ring.Read(t.buf)

	gap := p.gap
	if t.some && p.epoch != t.epoch {
		gap = max(gap, toFrames(p.time.Sub(t.next)))
	}
	if gap > 0 || p.epoch != t.epoch {
		t.conv.drain(t.write) // still part of the audio before
		t.conv.reset()
	}
	t.cur, t.epoch, t.some = p, p.epoch, true
	t.next = p.time.Add(toTime(int64(p.frames)))
	if gap > 0 {
		t.skip(gap)
	}
	t.curAt = t.in
	t.conv.convert(t.buf, t.write)
	t.in += int64(p.frames)

	t.taken.Store(taken + 1)
	t.gate.open()
	return true
}

// skip moves the timeline over lost audio.
func (t *tap) skip(gap int64) {
	t.in += gap
	t.mu.Lock()
	defer t.mu.Unlock()
	if g := rescale(t.in, rate, t.out.SampleRate) - t.stats.Frames; g > 0 {
		t.stats.Gaps = append(t.stats.Gaps, Gap{Frame: t.stats.Frames, Frames: g, Epoch: t.epoch})
		t.stats.Frames += g
		t.gap += g
	}
}

func (t *tap) write(s []float32) {
	if t.failure() != nil {
		return
	}
	at := t.stats.Frames // only this goroutine changes it
	b := Block{Samples: s, Frame: at, Gap: t.gap, Epoch: t.epoch}
	if t.cur.timed {
		b.Time = t.cur.time.Add(timeAt(at, t.out.SampleRate) - toTime(t.curAt))
	}
	if err := t.sink.WriteBlock(b); err != nil {
		t.setErr(err)
		t.fail(err)
		return
	}
	t.gap = 0
	t.mu.Lock()
	t.stats.Frames += int64(len(s) / t.out.Channels)
	t.mu.Unlock()
}

// flush ends the timeline once no more audio comes.
func (t *tap) flush() {
	if !isClosed(t.abort) {
		t.conv.drain(t.write)
	}
	if n := t.lost.Load(); n > 0 {
		t.mu.Lock()
		t.stats.Gaps = append(t.stats.Gaps, Gap{
			Frame: t.stats.Frames, Frames: rescale(n, rate, t.out.SampleRate), Epoch: t.epoch,
		})
		t.mu.Unlock()
	}
}

func (t *tap) setErr(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.err == nil {
		t.err = err
	}
}

func (t *tap) failure() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

func (t *tap) snapshot() RecordStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.stats
	s.Gaps = slices.Clone(s.Gaps)
	return s
}

// finish lets the sink take what is left. What the callback adds after it may
// be lost.
func (t *tap) finish() {
	t.stop.Do(func() { close(t.drain) })
	t.gate.open()
}

// discard gives up what is left.
func (t *tap) discard() {
	t.kill.Do(func() { close(t.abort) })
	t.gate.open()
}

// leave waits for the sink to be closed, but not for one that is stuck. The
// goroutine closes that one when it comes back.
func (t *tap) leave() {
	limit := time.NewTimer(grace)
	defer limit.Stop()
	select {
	case <-t.done:
	case <-limit.C:
	}
}
