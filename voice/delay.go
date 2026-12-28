package voice

import "math"

// extent is the range of a value over a sliding window of time. Pauses do not
// age it: the window only counts periods in which values arrive.
type extent struct {
	width  float64 // of one bucket
	lo, hi [8]float64
	i      int
	bucket float64
}

func newExtent(window float64) extent {
	e := extent{width: window / 8}
	e.reset()
	return e
}

func (e *extent) reset() {
	for i := range e.lo {
		e.lo[i], e.hi[i] = math.Inf(1), math.Inf(-1)
	}
	e.i = 0
	e.bucket = math.Inf(-1)
}

func (e *extent) add(t, v float64) {
	if b := math.Floor(t / e.width); b > e.bucket {
		e.bucket = b
		e.i = (e.i + 1) % len(e.lo)
		e.lo[e.i], e.hi[e.i] = v, v
		return
	}
	e.lo[e.i], e.hi[e.i] = min(e.lo[e.i], v), max(e.hi[e.i], v)
}

func (e *extent) min() float64 {
	m := e.lo[0]
	for _, v := range e.lo[1:] {
		m = min(m, v)
	}
	return m
}

func (e *extent) max() float64 {
	m := e.hi[0]
	for _, v := range e.hi[1:] {
		m = max(m, v)
	}
	return m
}

const (
	binSize = 2 * ms
	// forget gives the histogram a memory of about 500 frames, or 10 s.
	forget = 0.998
	// covered is the share of packets the target delay waits for.
	covered = 0.98
)

// histogram estimates how late packets are, compared with the fastest ones.
type histogram struct {
	bins          [256]float64
	total, weight float64
	top           int
	cached        float64
	dirty         bool
}

// newHistogram expects the given lateness until about 2 s of packets have
// shown otherwise.
func newHistogram(first float64) histogram {
	h := histogram{weight: 1}
	h.add(first, 2)
	h.weight = 1
	return h
}

// add records a packet that is the given number of 20 ms frames long.
func (h *histogram) add(late, frames float64) {
	if math.IsNaN(late) || math.IsNaN(frames) || frames <= 0 {
		return
	}
	i := int(min(max(late/binSize, 0), float64(len(h.bins)-1)))
	h.bins[i] += h.weight * frames
	h.total += h.weight * frames
	if i > h.top {
		h.top = i
	}
	h.dirty = true
	// Growing the weight of new values is the same as fading all old ones.
	if h.weight *= 1 + (1/forget-1)*frames; h.weight > 1e9 {
		for j := 0; j <= h.top; j++ {
			h.bins[j] /= h.weight
		}
		h.total /= h.weight
		h.weight = 1
	}
}

// need is the delay that covers the wanted share of packets.
func (h *histogram) need() float64 {
	if !h.dirty {
		return h.cached
	}
	rest := (1 - covered) * h.total
	res := float64(binSize)
	for i := h.top; i > 0; i-- {
		if h.bins[i] > rest {
			res = (float64(i+1) - rest/h.bins[i]) * binSize
			break
		}
		rest -= h.bins[i]
	}
	h.cached, h.dirty = res, false
	return res
}
