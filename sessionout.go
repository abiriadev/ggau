package ggau

import (
	"sync/atomic"
	"time"

	"github.com/ironpark/ggau/internal/mix"
)

const (
	leastBuffer = rate / 50  // 20 ms
	mostBuffer  = rate / 10  // 100 ms
	mixStep     = rate / 200 // 5 ms, which is also how often the mixer looks
	calmTime    = 5 * time.Second
)

// sessionOut is the ring between a session's mixer goroutine and the driver's
// callback. The ring is kept as short as the mixer's punctuality allows.
type sessionOut struct {
	ring      *mix.Ring[float32] // stereo
	target    atomic.Int64 // frames to have ready
	underruns atomic.Int64
	silence   atomic.Int64 // frames
	block     atomic.Int64 // largest callback lately, in frames
	low       atomic.Int64 // least that a callback left behind, since looked at

	// Callback only.
	begun bool // a callback got all it wanted since the device started
	dry   bool
	gate  int // as in voice
	tail  tail
	last  [2]float32

	// Mixer only.
	seen    int64     // underruns acted upon
	calm    time.Time // when the target was last thought about
	waiting time.Time // since when a source is late
	buf     [2 * chunk]float32
}

func (o *sessionOut) init() {
	o.ring = mix.NewRing[float32](rate) // half a second
	o.target.Store(leastBuffer)
	o.low.Store(o.lowest())
	o.gate = rampFrames
}

func (o *sessionOut) lowest() int64 { return int64(o.ring.Cap()) }

// render is the driver's callback. It takes what is there and covers up what
// is not.
func (s *Session) render(dst []float32) {
	o := &s.out
	if s.eng.sync {
		for o.ring.Len() < len(dst) {
			buf := o.buf[:min(len(dst)-o.ring.Len(), len(o.buf))]
			s.mixer.mix(buf)
			o.ring.Write(buf)
		}
		signal(s.link.wake)
	}
	o.read(dst)
}

func (o *sessionOut) read(dst []float32) {
	if n := int64(len(dst) / 2); n > o.block.Load() {
		o.block.Store(n)
	}
	got := o.ring.Read(dst)
	clear(dst[got:])
	for i := 0; i < got && o.gate < rampFrames; i += 2 {
		o.gate++
		g := float32(o.gate) / rampFrames
		dst[i] *= g
		dst[i+1] *= g
	}
	if got > 0 {
		o.last = [2]float32{dst[got-2], dst[got-1]}
	}
	o.tail.add(dst)
	if got == len(dst) {
		o.begun, o.dry = true, false
		if left := int64(o.ring.Len() / 2); left < o.low.Load() {
			o.low.Store(left)
		}
		return
	}
	if !o.begun && o.last == [2]float32{} {
		// Nothing was cut off. Some devices want more at the start than ever
		// after, and at once.
		return
	}
	o.silence.Add(int64(len(dst)-got) / 2)
	if !o.dry {
		o.dry = true
		o.underruns.Add(1)
	}
	if o.gate > 0 {
		o.gate = 0
		o.tail.start(o.last[0], o.last[1])
		o.tail.add(dst[got:])
	}
}

// empty forgets what the last device did not play. No callback may be running.
// The mixer fades in what goes on, so the gate need not.
func (o *sessionOut) empty() {
	o.ring.Discard(o.ring.Len())
	o.begun, o.dry, o.tail.left, o.gate = false, false, 0, rampFrames
	o.last = [2]float32{}
}

// adapt grows the target after an underrun and shrinks it slowly when there
// was always more left than needed.
func (o *sessionOut) adapt(now time.Time) {
	target := o.target.Load()
	if n := o.underruns.Load(); n != o.seen {
		target += (n - o.seen) * 2 * mixStep
		o.seen, o.calm = n, now
		o.low.Store(o.lowest())
	} else if now.Sub(o.calm) >= calmTime {
		if low := o.low.Swap(o.lowest()); low > 2*mixStep && low < o.lowest() {
			target -= mixStep
		}
		o.block.Store(0) // the next callback tells again; the first may have been larger
		o.calm = now
	}
	least := o.block.Load() + mixStep // a callback must find all it wants
	target = min(max(target, leastBuffer, least), max(mostBuffer, least), int64(o.ring.Cap()/2))
	o.target.Store(target)
}

// mix is the session's mixer goroutine. It has no OS thread of its own: with
// one it ran later, even at a higher priority. See TestLateness.
func (s *Session) mix() {
	defer close(s.mixing)
	s.out.calm = time.Now()
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-s.quit:
			return
		case <-s.mixer.fed:
		case <-t.C:
		}
		now := time.Now()
		s.out.adapt(now)
		t.Reset(s.fill(now))
	}
}

// fill mixes until the ring holds the target and returns when to look again.
func (s *Session) fill(now time.Time) time.Duration {
	const pause = 5 * time.Millisecond
	s.filling.Lock()
	defer s.filling.Unlock()
	o := &s.out
	for s.mixer.flowing.Load() {
		n := int(o.target.Load()) - o.ring.Len()/2
		if n <= 0 {
			break
		}
		n = min(n, mixStep)
		// A source that is a moment late is worth waiting for. It wakes us.
		if s.mixer.starving(n) {
			if o.waiting.IsZero() {
				o.waiting = now
			}
			if left := pause - now.Sub(o.waiting); left > 0 {
				return left
			}
		}
		o.waiting = time.Time{}
		buf := o.buf[:2*n]
		s.mixer.mix(buf)
		o.ring.Write(buf)
	}
	return pause
}
