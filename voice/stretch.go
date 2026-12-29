package voice

import "math"

const (
	minLag  = ms * 5 / 2
	maxLag  = ms * 15
	overlap = ms * 5
)

// similar finds the shift of at most limit samples at which x best matches its
// own beginning, usually one or more pitch periods, and how well it matches
// from -1 to 1. Shifts are in frames of ch channels.
func similar(x []float32, limit, ch int) (lag int, match float64) {
	frames := len(x) / ch
	limit = min(limit, frames-overlap)
	match = -1
	try := func(l, step int) {
		n := min(frames-l, 2*overlap)
		var ab, aa, bb float64
		for i := 0; i < n; i += step {
			for j := range ch {
				a, b := float64(x[i*ch+j]), float64(x[(l+i)*ch+j])
				ab += a * b
				aa += a * a
				bb += b * b
			}
		}
		if c := ab / math.Sqrt(aa*bb+1e-12); c > match {
			lag, match = l, c
		}
	}
	for l := minLag; l <= limit; l += 4 {
		try(l, 4)
	}
	near := lag
	match = -1
	for l := max(near-3, minLag); l <= min(near+3, limit); l++ {
		try(l, 1)
	}
	return lag, match
}

// shorten removes lag frames from x in place.
func shorten(x []float32, lag, ch int) []float32 {
	lag *= ch
	overlap := overlap * ch
	for i := range overlap {
		g := float32(i/ch) / float32(overlap/ch)
		x[i] += (x[lag+i] - x[i]) * g
	}
	copy(x[overlap:], x[lag+overlap:])
	return x[:len(x)-lag]
}

// lengthen repeats lag frames of x in place. x needs the capacity.
func lengthen(x []float32, lag, ch int) []float32 {
	lag *= ch
	overlap := overlap * ch
	n := len(x)
	x = x[:n+lag]
	copy(x[lag+overlap:], x[overlap:n])
	for i := overlap - 1; i >= 0; i-- { // backwards, as the ranges may overlap
		g := float32(i/ch) / float32(overlap/ch)
		x[lag+i] += (x[i] - x[lag+i]) * g
	}
	return x
}

// silence tells pauses from speech by level.
type silence struct{ floor float64 }

func (s *silence) check(x []float32) bool {
	var sum float64
	for _, v := range x {
		sum += float64(v) * float64(v)
	}
	level := math.Sqrt(sum / float64(len(x)))
	if s.floor *= 1.002; level < s.floor || s.floor == 0 {
		s.floor = max(level, 1e-5)
	}
	return level < 0.001 || level < min(2*s.floor, 0.01)
}
