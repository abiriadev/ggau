package ggau

import (
	"sync/atomic"

	"github.com/ironpark/ggau/internal/mix"
)

// segment is the audio of a player from one seek to the next, in 48 kHz frames.
type segment struct {
	gen   uint64
	loop  uint64    // iteration within gen, when looping
	start int64     // position in the source
	ring  *mix.Ring[float32] // stereo, filled by the player's goroutine
	clip  *Clip     // instead of ring
	ready int       // frames wanted before sound starts
	next  atomic.Pointer[segment]
	done  atomic.Bool // mixer moved on from this segment
	end   atomic.Pointer[ending]
}

// ending is set once no more audio will be added.
type ending struct{ err error }

// waiting is the number of frames that can be read, at frame pos of the segment.
func (s *segment) waiting(pos int64) int {
	if s.clip != nil {
		return int(int64(s.clip.frames()) - pos)
	}
	return s.ring.Len() / 2
}

func (s *segment) read(dst []float32, pos int64) (frames int) {
	if s.clip != nil {
		return s.clip.read(dst, pos)
	}
	return s.ring.Read(dst) / 2
}

// voice is the mixing side of a player. Only the mixer touches it.
type voice struct {
	seg    *segment
	pos    int64 // frames read from seg
	fresh  bool  // seg starts at the source's beginning and has not been heard
	over   bool  // seg was played to its end
	hungry bool  // waiting for seg to fill up
	paused bool
	moving bool // position advances
	gate   int  // 0 is silent, rampFrames is open
	gain   ramp
	tail   tail
	last   [2]float32
	starts uint64
}

// mix adds the player's next frames to stereo out and reports whether it was
// heard. at is the mixer's clock.
func (p *Player) mix(m *mixer, out []float32, at int64) bool {
	c, v := p.ctl.Load(), &p.v
	if n := m.starts.Load(); n != v.starts {
		v.starts = n
		p.restart(at)
	}
	v.gain.follow(c.fade, v.gate == 0)
	heard := v.gate > 0 || v.tail.left > 0
	v.tail.add(out)
	n := len(out) / 2
	for i := 0; i < n; {
		if v.gate == 0 {
			p.take(m, c)
		}
		on := c.playing && v.seg != nil && v.seg.gen == c.gen && !v.over
		if on && v.paused {
			v.paused = false
			p.skipStale()
		}
		if on && m.gate != nil {
			on = p.await(m, c, n-i)
		}
		if v.gate == 0 && (!on || !p.begin(m, at+int64(i))) {
			break
		}
		heard = true
		got, more := p.play(m, out[2*i:], on)
		i += got
		if on && !more {
			p.dry(at+int64(i), out[2*i:])
		} else if !on && !more {
			v.tail.start(v.last[0], v.last[1])
			v.tail.add(out[2*i:])
			v.gate = 0
		}
		if v.gate == 0 {
			p.stand(at + int64(i))
		}
	}
	if !c.playing && v.gate == 0 {
		v.paused = true
		p.quiet.Store(v.tail.left == 0)
	} else {
		p.quiet.Store(false)
	}
	return heard
}

// restart runs when the device was away: what it cut off resumes with a ramp,
// and live audio that waited is dropped.
func (p *Player) restart(at int64) {
	v := &p.v
	v.tail.left = 0
	if v.gate > 0 {
		v.gate = 0
		p.stand(at)
	}
	p.skipStale()
}

// skipStale drops live audio that waited while nobody listened.
func (p *Player) skipStale() {
	if v := &p.v; p.live && v.seg != nil {
		v.pos += int64(v.seg.ring.Discard(v.seg.ring.Len()) / 2)
		v.hungry = true
	}
}

// take moves to the segment that c asks for, once it exists.
func (p *Player) take(m *mixer, c *control) {
	if m.gate != nil && c.playing {
		m.gate.wait(func() bool {
			s, now := p.seg.Load(), p.ctl.Load()
			return s != nil && s.gen == c.gen || !now.playing || now.gen != c.gen
		})
	}
	s, v := p.seg.Load(), &p.v
	if s == nil || s.gen != c.gen || (v.seg != nil && v.seg.gen == c.gen) {
		return
	}
	v.seg, v.pos, v.over, v.hungry = s, 0, false, true
	v.fresh = s.start == 0
}

// begin starts sound if enough audio waits.
func (p *Player) begin(m *mixer, now int64) bool {
	v := &p.v
	s := v.seg
	if v.hungry {
		end := s.end.Load() != nil
		if n := s.waiting(v.pos); !end && (n == 0 || m.gate == nil && n < s.ready) {
			return false
		}
		v.hungry = false
	}
	v.last = [2]float32{}
	if v.fresh {
		v.fresh, v.gate = false, rampFrames // keep the attack
	}
	v.moving = true
	p.marks.add(now, s.start+v.pos, s.gen, s.loop, true)
	return true
}

// play mixes until out is full, the gate has moved all the way or audio runs
// out, in which case more is false.
func (p *Player) play(m *mixer, out []float32, on bool) (n int, more bool) {
	v := &p.v
	n = len(out) / 2
	step := 0
	switch {
	case !on:
		n, step = min(n, v.gate), -1
	case v.gate < rampFrames:
		n, step = min(n, rampFrames-v.gate), 1
	}
	buf := m.voice[:2*n]
	got := v.seg.read(buf, v.pos)
	buf = buf[:2*got]
	if step == 0 && v.gate == rampFrames && v.gain.left == 0 {
		switch g := float32(v.gain.cur); g {
		case 1:
			for i, s := range buf {
				out[i] += s
			}
			if got > 0 {
				v.last = [2]float32{buf[2*got-2], buf[2*got-1]}
			}
		case 0:
			if got > 0 {
				v.last = [2]float32{}
			}
		default:
			for i, s := range buf {
				out[i] += s * g
			}
			if got > 0 {
				v.last = [2]float32{buf[2*got-2] * g, buf[2*got-1] * g}
			}
		}
	} else {
		for i := 0; i < len(buf); i += 2 {
			v.gate += step
			g := v.gain.next()
			if v.gate < rampFrames {
				g *= float32(v.gate) / rampFrames
			}
			buf[i] *= g
			buf[i+1] *= g
			out[i] += buf[i]
			out[i+1] += buf[i+1]
		}
		if got > 0 {
			v.last = [2]float32{buf[2*got-2], buf[2*got-1]}
		}
	}
	v.pos += int64(got)
	return got, got == n
}

// dry handles the end of the audio at hand: the end of the source, or a source
// that is late.
func (p *Player) dry(now int64, rest []float32) {
	v := &p.v
	if end := v.seg.end.Load(); end != nil {
		if v.seg.waiting(v.pos) > 0 {
			return // it was added after the read
		}
		if end.err == nil && p.loop.Load() {
			if next := v.seg.next.Load(); next != nil {
				old := v.seg
				v.seg, v.pos = next, 0
				old.done.Store(true)
				p.marks.add(now, next.start, next.gen, next.loop, true)
				p.signal()
				return
			}
		}
		v.over, v.gate = true, 0
		p.endOut.Store(end)
		p.endAt.Store(now)
		p.endGen.Store(v.seg.gen + 1)
		return
	}
	v.tail.start(v.last[0], v.last[1])
	v.tail.add(rest)
	v.gate, v.hungry = 0, true
}

// stand records that the position stopped.
func (p *Player) stand(now int64) {
	v := &p.v
	if v.moving {
		v.moving = false
		p.marks.add(now, v.seg.start+v.pos, v.seg.gen, v.seg.loop, false)
	}
}

// await blocks a synchronous mixer until n frames of the wanted segment are
// there. It reports whether the player still wants to be heard.
func (p *Player) await(m *mixer, c *control, n int) bool {
	need := n
	if !p.live {
		need += rampFrames // so that a pause has something to fade
	}
	on := true
	m.gate.wait(func() bool {
		if now := p.ctl.Load(); !now.playing || now.gen != c.gen {
			on = false
			return true
		}
		if p.v.seg.end.Load() != nil || p.v.seg.waiting(p.v.pos) >= need {
			return true
		}
		p.demand.Store(int64(need))
		p.signal()
		return false
	})
	p.demand.Store(0)
	return on
}

// short reports whether the player is being heard and has too little audio.
func (p *Player) short(n int) bool {
	v := &p.v
	return v.gate > 0 && p.ctl.Load().playing && v.seg.ring != nil &&
		v.seg.end.Load() == nil && v.seg.waiting(v.pos) < n
}

// marks remembers where on the mixer's clock a player's position started and
// stopped moving, so that readers can tell what is heard now.
type marks struct {
	n atomic.Uint64
	m [32]mark
}

type mark struct {
	at, pos atomic.Int64
	loop    atomic.Uint64
	tag     atomic.Uint64 // generation, and whether it moves in the lowest bit
}

func (q *marks) add(at, pos int64, gen, loop uint64, moving bool) {
	n := q.n.Load()
	m := &q.m[n%uint64(len(q.m))]
	m.at.Store(at)
	m.pos.Store(pos)
	m.loop.Store(loop)
	tag := gen << 1
	if moving {
		tag |= 1
	}
	m.tag.Store(tag)
	q.n.Store(n + 1)
}

// find returns the position at time now, or ok false if gen never moved.
func (q *marks) find(now int64, gen uint64) (pos int64, loop uint64, ok bool) {
	size := uint64(len(q.m))
	for {
		n := q.n.Load()
		pos, loop, ok = 0, 0, false
		for i := n; i > 0 && n-i < size-1; i-- {
			m := &q.m[(i-1)%size]
			at, p, lp, tag := m.at.Load(), m.pos.Load(), m.loop.Load(), m.tag.Load()
			if tag>>1 != gen {
				break
			}
			pos, loop, ok = p, lp, true
			if at <= now {
				if tag&1 != 0 {
					pos += now - at
				}
				break
			}
		}
		if q.n.Load() == n {
			return pos, loop, ok
		}
	}
}
