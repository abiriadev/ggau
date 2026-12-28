package ggau

import (
	"math"
	"time"
)

// rampFrames is the 5 ms over which sound starts, stops and changes volume, so
// that it does not click.
const rampFrames = 240

// fade is a volume change on its way to the audio side. It is immutable.
type fade struct {
	seq      uint64
	vol      float64 // unmuted target volume
	muted    bool
	from, to float64 // effective endpoints; to is 0 while muted
	frames   int
	jump     bool // no ramp is needed if nothing is heard
}

func newFade(volume float64) *fade {
	v := cleanVolume(volume)
	return &fade{seq: 1, vol: v, from: v, to: v, jump: true}
}

func (f *fade) withVolume(volume float64) *fade {
	v := cleanVolume(volume)
	to := v
	if f.muted {
		to = 0
	}
	return &fade{seq: f.seq, vol: v, muted: f.muted, from: to, to: to, jump: true}
}

func (f *fade) withMuted(muted bool) *fade {
	to := f.vol
	if muted {
		to = 0
	}
	return &fade{seq: f.seq, vol: f.vol, muted: muted, from: to, to: to, jump: true}
}

func (f *fade) then(volume float64, d time.Duration) *fade {
	v := cleanVolume(volume)
	to := v
	if f.muted {
		to = 0
	}
	frames := min(max(toFrames(d), 0), int64(math.MaxInt))
	n := &fade{seq: f.seq + 1, vol: v, muted: f.muted, from: f.to, to: to, frames: int(frames)}
	if n.frames < rampFrames {
		n.frames, n.jump = rampFrames, true
	}
	return n
}

func (f *fade) mute(muted bool) *fade {
	if f.muted == muted {
		return f
	}
	to := f.vol
	if muted {
		to = 0
	}
	return &fade{seq: f.seq + 1, vol: f.vol, muted: muted, from: f.to, to: to, frames: rampFrames, jump: true}
}

func cleanVolume(v float64) float64 {
	if !(v > 0) { // also NaN
		return 0
	}
	return min(v, 1e6) // with clean, no sum can overflow
}

// clean replaces what is not a number, or absurdly loud, by silence. One such
// sample would otherwise spoil everything it is mixed with.
func clean(s []float32) {
	for i, v := range s {
		if !(v > -1e9 && v < 1e9) {
			s[i] = 0
		}
	}
}

// ramp is a volume on the audio side.
type ramp struct {
	seq     uint64
	cur, to float64
	step    float64
	left    int
}

// follow takes up f if it is new. silent means nothing is being heard.
func (r *ramp) follow(f *fade, silent bool) {
	if f.seq == r.seq {
		return
	}
	r.seq = f.seq
	r.to = f.to
	if silent {
		r.cur = f.from
		if f.jump {
			r.cur, r.left = f.to, 0
			return
		}
	}
	r.left = f.frames
	r.step = (r.to - r.cur) / float64(r.left)
}

// settle takes up f as if it had been completed.
func (r *ramp) settle(f *fade) { r.seq, r.cur, r.to, r.left = f.seq, f.to, f.to, 0 }

func (r *ramp) next() float32 {
	if r.left > 0 {
		r.left--
		r.cur += r.step
		if r.left == 0 {
			r.cur = r.to
		}
	}
	return float32(r.cur)
}

// tail fades out from the last frame heard when audio runs dry.
type tail struct {
	from [2]float32
	left int
}

func (t *tail) start(l, r float32) {
	t.from, t.left = [2]float32{l, r}, rampFrames
}

// add mixes the tail into stereo dst.
func (t *tail) add(dst []float32) {
	for i := 0; i+1 < len(dst) && t.left > 0; i += 2 {
		t.left--
		g := float32(t.left) / rampFrames
		dst[i] += t.from[0] * g
		dst[i+1] += t.from[1] * g
	}
}
