package wasapi

import (
	"math"
	"testing"
	"time"
)

func TestScale(t *testing.T) {
	for _, c := range []struct{ v, num, den, want uint64 }{
		{3, 10, 4, 7},
		{math.MaxUint64, 5, 5, math.MaxUint64},
		{24_000_000 * 86400 * 365, 10_000_000, 24_000_000, 86400 * 365 * 10_000_000}, // a year of uptime
		{1, 1, 0, 0},
	} {
		if got := scale(c.v, c.num, c.den); got != c.want {
			t.Errorf("scale(%d, %d, %d) = %d, want %d", c.v, c.num, c.den, got, c.want)
		}
	}
}

func TestBuffers(t *testing.T) {
	const period = 10 * int64(time.Millisecond/tick)
	for _, c := range []struct {
		want    time.Duration
		granted uint32
		target  uint32
	}{
		{100 * time.Millisecond, 4800, 4800},
		{50 * time.Millisecond, 3000, 2400}, // more was granted than asked
		{5 * time.Millisecond, 1056, 960},   // two periods
		{0, 4800, 4800},
		{100 * time.Millisecond, 1000, 1000},
	} {
		if got := queueTarget(bufferLength(c.want, period), c.granted); got != c.target {
			t.Errorf("%v of %d frames = %d, want %d", c.want, c.granted, got, c.target)
		}
	}
}

func TestPlayoutLatency(t *testing.T) {
	const ms = int64(time.Millisecond / tick)
	base := playout{written: 48000, padding: 4800, freq: 384000, pos: 384000 * 88 / 100,
		at: 1000 * ms, now: 1000 * ms, hardware: 10 * ms}
	for _, c := range []struct {
		name string
		edit func(*playout)
		want time.Duration
	}{
		{"clock", func(*playout) {}, 120 * time.Millisecond},
		{"clock read earlier", func(p *playout) { p.now += 5 * ms }, 115 * time.Millisecond},
		{"no clock", func(p *playout) { p.freq = 0 }, 110 * time.Millisecond},
		{"not playing yet", func(p *playout) { p.pos = 0 }, 110 * time.Millisecond},
		{"clock ahead", func(p *playout) { p.pos = 384000 * 2 }, 100 * time.Millisecond},
		{"clock stuck", func(p *playout) { p.pos, p.written = 1, 48000*60 }, 110 * time.Millisecond},
		{"counter unrelated", func(p *playout) { p.at = -1 << 50 }, 120 * time.Millisecond},
	} {
		p := base
		c.edit(&p)
		if got := p.latency(); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestWallClock(t *testing.T) {
	t0 := time.Now()
	w := wallClock{t0, 5000}
	if got := w.time(5000 + ticksPerSec).Sub(t0); got != time.Second {
		t.Errorf("a second later = %v", got)
	}
	if got := w.time(5000 - 10).Sub(t0); got != -time.Microsecond {
		t.Errorf("a microsecond earlier = %v", got)
	}
}

func TestBelievable(t *testing.T) {
	const now = 100 * ticksPerSec
	for at, want := range map[ticks]bool{
		now: true, now - ticksPerSec/50: true, now + 10: true,
		0: false, now - 3*ticksPerSec: false, now + 2*ticksPerSec: false,
	} {
		if believable(at, now) != want {
			t.Errorf("believable(%d) = %v", at-now, !want)
		}
	}
}

func TestGaps(t *testing.T) {
	const ms = int64(time.Millisecond / tick)
	type step struct {
		p    packet
		want int64
	}
	for _, c := range []struct {
		name  string
		steps []step
	}{
		{"contiguous", []step{
			{packet{480, bufferDiscontinuity, 9600, 1000 * ms}, 0}, // the first is always flagged
			{packet{480, 0, 10080, 1010 * ms}, 0},
			{packet{448, 0, 10560, 1020 * ms}, 0},
			{packet{480, 0, 11008, 1030 * ms}, 0},
		}},
		{"position jumps", []step{
			{packet{480, 0, 0, 1000 * ms}, 0},
			{packet{480, 0, 480, 1010 * ms}, 0},
			{packet{480, bufferDiscontinuity, 1920, 1040 * ms}, 960},
			{packet{480, 0, 2400, 1050 * ms}, 0},
			{packet{480, 0, 3360, 1070 * ms}, 480}, // unflagged, but large
			{packet{480, 0, 3850, 1080 * ms}, 0},   // rounding
			{packet{480, bufferDiscontinuity, 4340, 1090 * ms}, 10},
		}},
		{"positions in another unit", []step{ // 44.1 kHz device frames
			{packet{480, 0, 441, 1000 * ms}, 0},
			{packet{480, 0, 882, 1010 * ms}, 0},
			{packet{480, bufferDiscontinuity, 2205, 1040 * ms}, 960},
			{packet{480, 0, 2646, 1050 * ms}, 0},
		}},
		{"no positions", []step{
			{packet{480, 0, 0, 1000 * ms}, 0},
			{packet{480, 0, 0, 1010 * ms}, 0},
			{packet{480, bufferDiscontinuity, 0, 1040 * ms}, 960},
		}},
		{"split packet repeats its position", []step{
			{packet{480, 0, 480, 1000 * ms}, 0},
			{packet{480, 0, 960, 1010 * ms}, 0},
			{packet{480, 0, 960, 1010 * ms}, 0},
			{packet{480, 0, 1920, 1030 * ms}, 0},
		}},
		{"flag without a gap", []step{
			{packet{480, 0, 0, 1000 * ms}, 0},
			{packet{480, 0, 480, 1010 * ms}, 0},
			{packet{480, bufferDiscontinuity, 960, 1020 * ms}, 0},
		}},
		{"bad timestamps", []step{
			{packet{480, bufferTimestampError, 441, 0}, 0},
			{packet{480, bufferTimestampError | bufferDiscontinuity, 2205, 7}, 0},
			{packet{480, bufferDiscontinuity, 4410, 1050 * ms}, 0},
		}},
	} {
		var g gapCounter
		for i, s := range c.steps {
			if got := g.add(s.p); got != s.want {
				t.Errorf("%s: packet %d follows a gap of %d, want %d", c.name, i, got, s.want)
			}
		}
	}
}
