package ggau

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/ironpark/ggau/internal/mix"
)

const (
	readAhead  = rate / 2  // frames kept ready for a source that is not live
	readFirst  = rate / 20 // frames wanted before it starts to sound
	readFrames = 1024      // most frames asked of a source at once
)

// feeder is the goroutine side of a player: it reads the source ahead of the
// mixer.
type feeder struct {
	p     *Player
	seg   *segment
	prev  *segment // segment before seg in a loop, until the mixer leaves it
	conv  *converter
	in    []float32
	two   []float32 // stereo copy of mono audio
	idle  time.Time // since when nobody listens to a live source
	timer *time.Timer
	dull  int   // empty reads in a row
	wrote int64 // frames written to seg
	atEOF bool  // seg reached EOF and is waiting to chain the next loop
}

func (p *Player) feed() {
	f := &feeder{
		p:    p,
		conv: newConverter(p.form.Channels, p.form.SampleRate, rate),
		in:   make([]float32, readFrames*p.form.Channels),
	}
	defer func() {
		if f.timer != nil {
			f.timer.Stop()
		}
	}()
	for {
		p.mu.Lock()
		c, ctx, over := p.ctl.Load(), p.ctx, p.retire()
		p.mu.Unlock()
		if over {
			return
		}
		if f.seg == nil || f.seg.gen != c.gen {
			f.turn(ctx, c)
			continue
		}
		if p.live && (!c.playing || !p.m.flowing.Load()) {
			f.skip(ctx)
			continue
		}
		f.idle = time.Time{}
		if !f.fill(ctx) {
			<-p.wake
		}
	}
}

// turn begins the generation that c asks for.
func (f *feeder) turn(ctx context.Context, c *control) {
	p := f.p
	f.conv.reset()
	f.dull, f.prev, f.wrote, f.atEOF = 0, nil, 0, false
	s := &segment{gen: c.gen, start: rescale(c.seek, p.form.SampleRate, rate)}
	f.seg = s
	if c.gen > 0 {
		if err := p.seeker.SeekFrame(ctx, c.seek); err != nil {
			s.end.Store(&ending{err})
			if p.ctl.Load().gen == c.gen {
				p.finish(c.gen, fmt.Errorf("seek: %w", err))
			}
			return
		}
	}
	if !p.live {
		s.ready = readFirst
	}
	s.ring = mix.NewRing[float32](p.ringCap())
	p.fillSeg.Store(s)
	p.seg.Store(s)
	p.m.changed()
}

func (p *Player) ringCap() int {
	if p.live {
		return 2 * (max(p.ahead, 2*readFrames) + 2*readFrames)
	}
	return 2 * (readAhead + 8*readFrames)
}

// limit is how many frames to have ready.
func (p *Player) limit() int {
	switch {
	case !p.live:
		return readAhead
	case p.m.gate != nil:
		return int(p.demand.Load()) // only what is due, to be deterministic
	default:
		return min(max(p.ahead, int(p.m.quantum.Load())), readAhead)
	}
}

// refill wakes the reading goroutine when it is time to read more.
func (p *Player) refill() {
	s := p.fillSeg.Load()
	if s == nil || s.ring == nil || s.end.Load() != nil {
		return
	}
	low := p.limit()
	if !p.live {
		low /= 2
	}
	if s.ring.Len()/2 < low {
		p.signal()
	}
}

// fill reads once and reports false if there is nothing to do.
func (f *feeder) fill(ctx context.Context) bool {
	s := f.seg
	if s.end.Load() != nil {
		return false
	}
	if f.atEOF {
		return f.chain(ctx)
	}
	free := f.p.limit() - s.ring.Len()/2
	if free <= 0 {
		return false
	}
	got, err := f.read(ctx, int(rescale(int64(free), rate, f.p.form.SampleRate)))
	if f.p.ctl.Load().gen != s.gen {
		return true // it was read before a seek
	}
	f.conv.convert(got, f.write)
	if err != nil {
		if err == io.EOF {
			f.conv.drain(f.write)
			if f.p.loop.Load() && !f.p.live && f.p.seeker != nil && f.wrote > 0 {
				f.atEOF = true
				return f.chain(ctx)
			}
			err = nil
		}
		s.end.Store(&ending{err})
	}
	f.p.m.changed()
	return true
}

// chain attaches the next loop segment once the mixer has moved past prev.
func (f *feeder) chain(ctx context.Context) bool {
	s := f.seg
	if !f.p.loop.Load() {
		f.atEOF = false
		s.end.Store(&ending{})
		f.p.m.changed()
		return true
	}
	if f.prev != nil && !f.prev.done.Load() {
		return false
	}
	f.atEOF = false
	f.conv.reset()
	f.dull = 0
	if err := f.p.seeker.SeekFrame(ctx, 0); err != nil {
		if f.p.ctl.Load().gen != s.gen {
			return true
		}
		s.end.Store(&ending{fmt.Errorf("seek: %w", err)})
		f.p.m.changed()
		return true
	}
	if f.p.ctl.Load().gen != s.gen {
		return true
	}
	var ring *mix.Ring[float32]
	if f.prev != nil {
		ring = f.prev.ring
		ring.Discard(ring.Len())
	} else {
		ring = mix.NewRing[float32](f.p.ringCap())
	}
	next := &segment{gen: s.gen, loop: s.loop + 1, ring: ring}
	s.next.Store(next)
	s.end.Store(&ending{})
	f.prev, f.seg, f.wrote = s, next, 0
	f.p.fillSeg.Store(next)
	f.p.m.changed()
	return true
}

func (f *feeder) read(ctx context.Context, frames int) ([]float32, error) {
	ch := f.p.form.Channels
	frames = min(max(frames, 1), readFrames)
	n, err := f.p.src.ReadFrames(ctx, f.in[:frames*ch])
	if n < 0 || n > frames {
		return nil, errors.New("audio source returned an invalid frame count")
	}
	f.p.measure()
	if n > 0 {
		f.dull = 0
	} else if f.dull++; f.dull == 100 && err == nil {
		err = io.ErrNoProgress
	}
	clean(f.in[:n*ch])
	return f.in[:n*ch], err
}

func (f *feeder) write(s []float32) {
	if f.p.form.Channels == 1 {
		f.two = f.two[:0]
		for _, v := range s {
			f.two = append(f.two, v, v)
		}
		s = f.two
	}
	f.wrote += int64(len(s) / 2)
	f.seg.ring.Write(s) // fits: the ring has room for one read beyond limit
}

// skip keeps a live source moving in real time while it is not heard, so that
// nothing piles up in it.
func (f *feeder) skip(ctx context.Context) {
	if f.idle.IsZero() {
		f.idle = time.Now()
	}
	if f.timer == nil {
		f.timer = time.NewTimer(20 * time.Millisecond)
	} else {
		f.timer.Reset(20 * time.Millisecond)
	}
	select {
	case <-f.p.wake:
		f.timer.Stop()
		return
	case <-f.timer.C:
	}
	r := f.p.form.SampleRate
	for f.seg.end.Load() == nil && ctx.Err() == nil {
		due := framesAt(time.Since(f.idle), r)
		if due == 0 {
			return
		}
		got, err := f.read(ctx, int(due))
		f.idle = f.idle.Add(timeAt(int64(len(got)/f.p.form.Channels), r))
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			f.seg.end.Store(&ending{err})
			f.p.m.changed()
		}
	}
}
