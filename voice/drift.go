package voice

import "math"

const (
	maxDrift = 0.001
	// maxSlew limits how fast the pitch moves, per second.
	maxSlew = 20e-6
	// expected is how far apart two sound cards' clocks usually are at most.
	expected = 200e-6

	driftBlock = 5 * sampleRate
	driftSpan  = 120 // blocks, 10 minutes
)

// drift estimates how much faster the sender's clock runs than ours, from the
// slope of a line through one point per block. Each point uses the fastest
// packet of its block, so late packets do not move it. Sudden steps, such as a
// new network route, are removed instead of being taken for a trend.
type drift struct {
	est float64

	t, y [driftSpan]float64
	n    int // points so far
	step bool
	off  float64

	start float64 // of the current block
	fast  float64
	clock float64 // sum
	count int
}

// jump tells that the next point does not continue the line.
func (d *drift) jump() { d.step, d.count = true, 0 }

// add records a packet: its arrival, arrival minus media time, and arrival
// minus output time. noise is the size of one read, which quantizes the last.
func (d *drift) add(at, media, output, noise float64) {
	if d.count == 0 {
		d.start, d.fast, d.clock = at, media, 0
	}
	if at-d.start >= driftBlock {
		if d.count >= 50 {
			d.point(d.start+driftBlock/2, d.clock/float64(d.count)-d.fast, noise)
		}
		d.start, d.fast, d.clock, d.count = at, media, 0, 0
	}
	d.fast = min(d.fast, media)
	d.clock += output
	d.count++
}

func (d *drift) point(t, y, noise float64) {
	if d.n > 0 {
		last := (d.n - 1) % driftSpan
		want := d.y[last] + d.est*(t-d.t[last])
		if d.step || math.Abs(y-d.off-want) > 15*ms+noise {
			d.off = y - want
		}
	} else {
		d.off = y
	}
	d.step = false
	d.t[d.n%driftSpan], d.y[d.n%driftSpan] = t, y-d.off
	d.n++
	d.fit()
}

func (d *drift) fit() {
	n := min(d.n, driftSpan)
	if n < 4 {
		return
	}
	var mt, my float64
	for i := range n {
		mt += d.t[i]
		my += d.y[i]
	}
	mt /= float64(n)
	my /= float64(n)
	var tt, ty, yy float64
	for i := range n {
		t, y := d.t[i]-mt, d.y[i]-my
		tt += t * t
		ty += t * y
		yy += y * y
	}
	if !(tt > 0) || math.IsInf(tt, 0) {
		return
	}
	slope := ty / tt
	// Lean toward zero while the slope is uncertain. Neighboring points share
	// most of their error, so six of them count as one.
	noise := max(yy-slope*ty, 0)/float64(n) + ms*ms
	slope *= expected * expected / (expected*expected + 6*noise/tt)
	if !math.IsNaN(slope) {
		d.est = min(max(slope, -maxDrift), maxDrift)
	}
}
