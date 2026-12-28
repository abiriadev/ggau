package mix

import (
	"math"
	"sync"
)

const (
	stopband         = 92.0    // dB of attenuation the window is designed for
	minPhases        = 256     // filter phases per frame of the lower rate
	maxTable         = 1 << 16 // coefficients; rate pairs that need more interpolate
	maxDrift         = 0.02
	driftRate        = 0.02 // drift change per second
	maxCachedFilters = 32
)

type filterKey struct{ num, den int }

type filterSpec struct {
	half, taps, phases int
	table              []float32
}

var (
	filterCacheMu sync.RWMutex
	filterCache   = map[filterKey]filterSpec{}
	filterOrder   []filterKey
)

func cachedFilter(num, den int) filterSpec {
	key := filterKey{num, den}
	filterCacheMu.RLock()
	spec, ok := filterCache[key]
	filterCacheMu.RUnlock()
	if ok {
		return spec
	}
	low := min(1, float64(den)/float64(num)) // lower Nyquist over the input's
	// Other rates cut off fully at the lower Nyquist frequency. Equal rates
	// center the slope on it instead, which makes phase 0 a single 1 and so
	// lets a drift begin without a step. Only the top tenth can then alias.
	cutoff, width := 0.95*low, 0.1*low
	if num == 1 && den == 1 {
		cutoff, width = 1, 0.2
	}
	half := int(math.Ceil((stopband - 7.95) / (2.285 * math.Pi * width) / 2))
	taps := 2 * half

	least := int(math.Ceil(minPhases * low))
	phases := least
	if p := den * ((least + den - 1) / den); p*taps <= maxTable {
		phases = p // every position without drift falls on a row
	}
	spec = filterSpec{half: half, taps: taps, phases: phases, table: filter(half, phases, cutoff)}

	filterCacheMu.Lock()
	if existing, ok := filterCache[key]; ok {
		filterCacheMu.Unlock()
		return existing
	}
	if len(filterOrder) >= maxCachedFilters {
		delete(filterCache, filterOrder[0])
		copy(filterOrder, filterOrder[1:])
		filterOrder[len(filterOrder)-1] = key
	} else {
		filterOrder = append(filterOrder, key)
	}
	filterCache[key] = spec
	filterCacheMu.Unlock()
	return spec
}

// Resampler converts interleaved audio between sample rates. It keeps state
// between calls and is not safe for concurrent use.
//
// It is a polyphase Kaiser-windowed sinc, flat to 0.9 of the lower Nyquist
// frequency. The output does not depend on how the audio is split into calls.
// Equal rates give an exact copy until a drift is set.
type Resampler struct {
	ch   int
	copy bool // equal rates: a whole position is an exact copy

	taps   int
	half   int       // taps/2, the frames needed after the current one
	phases int       // rows of table, not counting the extra last one
	table  []float32 // phases+1 rows of taps coefficients
	scale  float64   // phases per 1/den of a frame

	// One output is num/den input frames after the last. The position is
	// start+half-1 whole frames into buf plus (pos+rem)/den, where rem in
	// [0, 1) is not zero only once a drift has been applied.
	den, whole, part int // num = whole*den + part
	num              float64
	pos              int
	rem              float64

	drift, target, slew float64

	buf   [2][]float32 // one per channel
	start int          // first frame under the filter
	n     int          // frames in buf
}

// NewResampler converts from one rate to another for 1 or 2 channels. It
// panics if an argument is out of range. The filter grows with from/to, so
// check rates that come from a file before passing them.
func NewResampler(channels, from, to int) *Resampler {
	if channels < 1 || channels > 2 || from <= 0 || to <= 0 {
		panic("mix: invalid resampler format")
	}
	g := gcd(from, to)
	num, den := from/g, to/g
	spec := cachedFilter(num, den)
	r := &Resampler{
		ch: channels, copy: from == to,
		taps: spec.taps, half: spec.half, phases: spec.phases,
		table: spec.table,
		scale: float64(spec.phases) / float64(den),
		den:   den, whole: num / den, part: num % den, num: float64(num),
		slew: driftRate / float64(to),
	}
	bufSize := spec.taps + max(spec.taps, 512)
	backing := make([]float32, channels*bufSize)
	for c := range channels {
		r.buf[c] = backing[c*bufSize : (c+1)*bufSize]
	}
	r.Reset()
	return r
}

// SetDrift speeds up consumption of the input by the fraction d, such as
// 0.001 for 0.1%, to follow a clock that runs fast. It takes effect smoothly,
// at 0.02 per second, and is limited to 0.02 either way.
func (r *Resampler) SetDrift(d float64) {
	if d == d {
		r.target = max(-maxDrift, min(maxDrift, d))
	}
}

// Process converts frames from src into dst until either runs out. It returns
// the frames written and consumed. It does not allocate. It consumes no more
// than the frames written need.
func (r *Resampler) Process(dst, src []float32) (written, consumed int) {
	in, out := len(src)/r.ch, len(dst)/r.ch
	if r.copy && r.pos == 0 && r.rem == 0 && r.drift == 0 && r.target == 0 && r.start+r.half-1 <= r.n {
		return r.processCopy(dst, src, in, out)
	}
	for written < out {
		if need := r.start + r.taps - r.n; need > 0 {
			avail := in - consumed
			if avail < need {
				r.push(src[consumed*r.ch:], avail)
				return written, in
			}
			k := r.batchNeed(need, out-written, avail)
			r.push(src[consumed*r.ch:], k)
			consumed += k
		}
		r.emit(dst[written*r.ch:])
		written++
	}
	return written, consumed
}

// batchNeed returns how many input frames to push at once for remOut remaining
// output frames without consuming more than those frames will need.
func (r *Resampler) batchNeed(need, remOut, avail int) int {
	if remOut <= 1 {
		return need
	}
	maxFit := len(r.buf[0]) - (r.n - r.start)
	limit := min(avail, maxFit)
	if limit <= need {
		return need
	}
	m := remOut - 1
	if r.drift == 0 && r.target == 0 {
		adv := int64(m)*int64(r.whole) + (int64(r.pos)+int64(m)*int64(r.part))/int64(r.den)
		return int(min(int64(need)+adv, int64(limit)))
	}
	if adv := int(math.Floor(float64(m)*r.num*(1-maxDrift)/float64(r.den))) - 1; adv > 0 {
		return min(need+adv, limit)
	}
	return need
}

// processCopy handles equal rates with zero drift by copying directly from src
// into dst while keeping the filter delay line populated for a later SetDrift
// or Drain.
func (r *Resampler) processCopy(dst, src []float32, in, out int) (written, consumed int) {
	if out == 0 {
		return 0, 0
	}
	need := r.start + r.taps - r.n
	if need > 0 && in < need {
		r.push(src, in)
		return 0, in
	}
	m := min(out, 1+in-need)
	take := max(0, need+m-1)

	base := r.start + r.half - 1
	fromBuf := min(m, r.n-base)
	if fromBuf > 0 {
		if r.ch == 1 {
			copy(dst[:fromBuf], r.buf[0][base:base+fromBuf])
		} else {
			a, b := r.buf[0][base:base+fromBuf], r.buf[1][base:base+fromBuf]
			d := dst[:2*fromBuf]
			for i := range a {
				d[2*i], d[2*i+1] = a[i], b[i]
			}
		}
	}
	if fromSrc := m - fromBuf; fromSrc > 0 {
		copy(dst[fromBuf*r.ch:m*r.ch], src[:fromSrc*r.ch])
	}

	newStart := r.start + m
	if take == 0 {
		r.start = newStart
		return m, 0
	}
	if newStart < r.n {
		r.start = newStart
		r.push(src, take)
	} else {
		skip := newStart - r.n
		r.start, r.n = 0, 0
		r.push(src[skip*r.ch:], take-skip)
	}
	return m, take
}

// Drain writes the output still held in the filter once the input has ended.
// It returns 0 when nothing is left. In all, n input frames give as many
// output frames as start before input frame n.
func (r *Resampler) Drain(dst []float32) (written int) {
	for out := len(dst) / r.ch; written < out && r.start+r.half-1 < r.n; written++ {
		end := r.start + r.taps
		r.room(end - r.n)
		for c := range r.ch {
			clear(r.buf[c][r.n : r.start+r.taps]) // not counted in n
		}
		r.emit(dst[written*r.ch:])
	}
	return written
}

// Delay is the filter's delay in input frames. The first Delay frames of a
// stream are compensated, so output frame 0 lines up with input frame 0.
func (r *Resampler) Delay() float64 { return float64(r.half) }

// Reset forgets past input, for use after a seek. The drift stays.
func (r *Resampler) Reset() {
	r.start, r.pos, r.rem = 0, 0, 0
	r.n = r.half - 1 // silence before frame 0
	for c := range r.ch {
		clear(r.buf[c][:r.n])
	}
}

// ResetDrift clears both the current and target clock drift immediately.
func (r *Resampler) ResetDrift() { r.drift, r.target = 0, 0 }

// room makes space for k more frames, dropping those the filter has passed.
func (r *Resampler) room(k int) {
	if r.n+k <= len(r.buf[0]) {
		return
	}
	for c := range r.ch {
		copy(r.buf[c], r.buf[c][r.start:r.n])
	}
	r.n -= r.start
	r.start = 0
}

func (r *Resampler) push(src []float32, k int) {
	if k == 0 {
		return
	}
	r.room(k)
	if r.ch == 1 {
		copy(r.buf[0][r.n:], src[:k])
	} else {
		a, b := r.buf[0][r.n:r.n+k], r.buf[1][r.n:r.n+k]
		src = src[:2*k]
		for i := range a {
			a[i], b[i] = src[2*i], src[2*i+1]
		}
	}
	r.n += k
}

// emit writes one frame and moves the position to the next.
func (r *Resampler) emit(dst []float32) {
	if r.copy && r.pos == 0 && r.rem == 0 {
		for c := range r.ch {
			dst[c] = r.buf[c][r.start+r.half-1]
		}
	} else {
		at := (float64(r.pos) + r.rem) * r.scale
		row := min(int(at), r.phases-1)
		frac := float32(at - float64(row))
		h := r.table[row*r.taps:][:2*r.taps]
		for c := range r.ch {
			x := r.buf[c][r.start:][:r.taps]
			if frac == 0 {
				dst[c] = dot(h[:r.taps], x)
			} else {
				a, b := dot2(h[:r.taps], h[r.taps:], x)
				dst[c] = a + (b-a)*frac
			}
		}
	}
	r.advance()
}

func (r *Resampler) advance() {
	r.start += r.whole
	r.pos += r.part
	if r.drift != r.target {
		if d := r.target - r.drift; math.Abs(d) <= r.slew {
			r.drift = r.target
		} else {
			r.drift += math.Copysign(r.slew, d)
		}
	}
	if r.drift != 0 {
		r.rem += r.num * r.drift
		f := math.Floor(r.rem)
		r.pos += int(f)
		r.rem -= f
		if r.rem >= 1 { // a tiny negative rem rounds up to 1
			r.rem = 0
			r.pos++
		}
	}
	for r.pos >= r.den {
		r.pos -= r.den
		r.start++
	}
	for r.pos < 0 {
		r.pos += r.den
		r.start--
	}
}

// filter returns phases+1 rows of 2*half coefficients. Row p interpolates at
// p/phases of the way from tap half-1 to tap half. cutoff is a fraction of
// the input's Nyquist frequency.
func filter(half, phases int, cutoff float64) []float32 {
	// One side of the continuous filter, sampled at every point the rows use.
	proto := make([]float64, half*phases+1)
	beta := 0.1102 * (stopband - 8.7)
	for i := range proto {
		x := float64(i) / float64(phases)
		w := x / float64(half)
		proto[i] = cutoff * sinc(cutoff*x) * bessel(beta*math.Sqrt(max(0, 1-w*w)))
	}
	taps := 2 * half
	table := make([]float32, (phases+1)*taps)
	for p := range phases + 1 {
		at := func(k int) float64 {
			i := (k-half+1)*phases - p
			return proto[max(i, -i)]
		}
		sum := 0.0
		for k := range taps {
			sum += at(k)
		}
		row := table[p*taps:][:taps]
		for k := range row {
			row[k] = float32(at(k) / sum)
		}
	}
	return table
}

func sinc(x float64) float64 {
	if x == 0 {
		return 1
	}
	if x == math.Trunc(x) {
		return 0
	}
	return math.Sin(math.Pi*x) / (math.Pi * x)
}

// bessel is the modified Bessel function of the first kind of order 0.
func bessel(x float64) float64 {
	q := x * x / 4
	sum, term := 1.0, 1.0
	for k := 1.0; term > sum*1e-12; k++ {
		term *= q / (k * k)
		sum += term
	}
	return sum
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// dot is the sum of h[i]*x[i]. The slices have the same, even length.
func dot(h, x []float32) float32 {
	var a, b, c, d, e, f, g, i float32
	for len(h) >= 8 && len(x) >= 8 {
		a += h[0] * x[0]
		b += h[1] * x[1]
		c += h[2] * x[2]
		d += h[3] * x[3]
		e += h[4] * x[4]
		f += h[5] * x[5]
		g += h[6] * x[6]
		i += h[7] * x[7]
		h, x = h[8:], x[8:]
	}
	for len(h) >= 2 && len(x) >= 2 {
		a += h[0] * x[0]
		b += h[1] * x[1]
		h, x = h[2:], x[2:]
	}
	return ((a + e) + (b + f)) + ((c + g) + (d + i))
}

// dot2 is dot for two rows at once.
func dot2(h, k, x []float32) (float32, float32) {
	var a, b, c, d, e, f, g, i float32
	for len(h) >= 4 && len(k) >= 4 && len(x) >= 4 {
		a += h[0] * x[0]
		b += h[1] * x[1]
		c += h[2] * x[2]
		d += h[3] * x[3]
		e += k[0] * x[0]
		f += k[1] * x[1]
		g += k[2] * x[2]
		i += k[3] * x[3]
		h, k, x = h[4:], k[4:], x[4:]
	}
	for len(h) >= 2 && len(k) >= 2 && len(x) >= 2 {
		a += h[0] * x[0]
		b += h[1] * x[1]
		e += k[0] * x[0]
		f += k[1] * x[1]
		h, k, x = h[2:], k[2:], x[2:]
	}
	return (a + c) + (b + d), (e + g) + (f + i)
}
