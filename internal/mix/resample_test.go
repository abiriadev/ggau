package mix

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
)

var rates = []int{8000, 11025, 16000, 22050, 24000, 32000, 44100, 48000, 88200, 96000, 192000}

func eachPair(t *testing.T, fn func(t *testing.T, from, to int)) {
	t.Run("pairs", func(t *testing.T) { // returns once the parallel tests end
		for _, from := range rates {
			for _, to := range rates {
				t.Run(fmt.Sprintf("%d-%d", from, to), func(t *testing.T) {
					t.Parallel()
					fn(t, from, to)
				})
			}
		}
	})
}

// worst keeps the largest value seen by parallel tests.
type worst struct {
	mu sync.Mutex
	v  float64
	at string
}

func newWorst() *worst { return &worst{v: math.Inf(-1)} }

func (w *worst) add(t *testing.T, v float64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if v > w.v {
		w.v, w.at = v, t.Name()
	}
}

func (w *worst) String() string { return fmt.Sprintf("%.4g dB in %s", w.v, w.at) }

func sine(freq float64, rate, n int) []float32 {
	s := make([]float32, n)
	for i := range s {
		s[i] = float32(math.Sin(2*math.Pi*freq*float64(i)/float64(rate) + 0.3))
	}
	return s
}

func noise(n int, seed uint64) []float32 {
	rnd := rand.New(rand.NewPCG(seed, 1))
	s := make([]float32, n)
	for i := range s {
		s[i] = rnd.Float32()*2 - 1
	}
	return s
}

func db(ratio float64) float64 { return 20 * math.Log10(max(ratio, 1e-12)) }

func rms(s []float32) float64 {
	sum := 0.0
	for _, v := range s {
		sum += float64(v) * float64(v)
	}
	return math.Sqrt(sum / float64(len(s)))
}

// all resamples src in one go, including the tail.
func all(r *Resampler, src []float32) []float32 {
	return split(r, src, func() (int, int) { return 4096, 4096 })
}

// split resamples src with call sizes from next.
func split(r *Resampler, src []float32, next func() (in, out int)) []float32 {
	var dst []float32
	buf := make([]float32, 8192)
	for {
		in, out := next()
		in, out = min(in*r.ch, len(src)), out*r.ch
		w, c := r.Process(buf[:out], src[:in])
		dst = append(dst, buf[:w*r.ch]...)
		src = src[c*r.ch:]
		if len(src) == 0 && w == 0 {
			break
		}
	}
	for {
		_, out := next()
		w := r.Drain(buf[:max(out, 1)*r.ch])
		if w == 0 {
			return dst
		}
		dst = append(dst, buf[:w*r.ch]...)
	}
}

// inner drops the edges, where the filter sees the silence around the input.
func inner(r *Resampler, from, to int, out []float32) []float32 {
	edge := int(2*r.Delay()*float64(to)/float64(from)) + 2
	return out[edge : len(out)-edge]
}

func length(r *Resampler, from, to int) int {
	return max(3*r.taps, 6*r.half) + 1500*from/min(from, to)
}

// Tones up to 0.9 of the lower Nyquist frequency must come out as the same
// tone sampled at the new rate. The error covers level, alignment and images.
func TestPassband(t *testing.T) {
	level, residue := newWorst(), newWorst()
	eachPair(t, func(t *testing.T, from, to int) {
		r := NewResampler(1, from, to)
		for _, f := range []float64{0.01, 0.25, 0.5, 0.75, 0.85, 0.9} {
			freq := f * float64(min(from, to)) / 2
			r.Reset()
			out := all(r, sine(freq, from, length(r, from, to)))
			want := sine(freq, to, len(out))
			got, want := inner(r, from, to, out), inner(r, from, to, want)
			diff := make([]float32, len(got))
			for i := range diff {
				diff[i] = got[i] - want[i]
			}
			d := db(rms(got) / rms(want))
			level.add(t, math.Abs(d))
			if math.Abs(d) > 0.1 {
				t.Errorf("%.2f of Nyquist: level %+.3f dB", f, d)
			}
			d = db(rms(diff) / rms(want))
			residue.add(t, d)
			if d > -80 {
				t.Errorf("%.2f of Nyquist: error %.1f dB", f, d)
			}
		}
	})
	t.Logf("worst level error %v; worst residue %v", level, residue)
}

// Tones above the lower Nyquist frequency must vanish.
func TestAlias(t *testing.T) {
	alias := newWorst()
	eachPair(t, func(t *testing.T, from, to int) {
		if from <= to {
			t.Skip("no input above the output's Nyquist frequency")
		}
		r := NewResampler(1, from, to)
		lo, hi := float64(to)/2, float64(from)/2
		for _, f := range []float64{0, 0.01, 0.03, 0.1, 0.3, 0.6, 0.95} {
			r.Reset()
			in := sine(lo+(hi-lo)*f, from, length(r, from, to))
			out := inner(r, from, to, all(r, in))
			d := db(rms(out) / rms(in))
			alias.add(t, d)
			if d > -80 {
				t.Errorf("%.0f Hz: %.1f dB", lo+(hi-lo)*f, d)
			}
		}
	})
	t.Logf("worst alias %v", alias)
}

func TestSplit(t *testing.T) {
	for _, ch := range []int{1, 2} {
		t.Run(fmt.Sprint(ch), func(t *testing.T) {
			eachPair(t, func(t *testing.T, from, to int) {
				src := noise(ch*(1000+NewResampler(ch, from, to).taps), 7)
				if ch*to/from > 4 {
					src = src[:ch*600]
				}
				fresh := func() *Resampler {
					r := NewResampler(ch, from, to)
					r.SetDrift(0.003)
					return r
				}
				want := all(fresh(), src)
				rnd := rand.New(rand.NewPCG(uint64(from), uint64(to)))
				for name, next := range map[string]func() (int, int){
					"one by one": func() (int, int) { return 1, 1 },
					"one in":     func() (int, int) { return 1, 1000 },
					"one out":    func() (int, int) { return 1000, 1 },
					"random":     func() (int, int) { return 1 + rnd.IntN(700), 1 + rnd.IntN(700) },
				} {
					if got := split(fresh(), src, next); !slices.Equal(got, want) {
						t.Errorf("%s: output differs", name)
					}
				}
			})
		})
	}
}

func TestLength(t *testing.T) {
	eachPair(t, func(t *testing.T, from, to int) {
		r := NewResampler(1, from, to)
		for _, n := range []int{0, 1, 2, 77, 1000} {
			r.Reset()
			want := (n*to + from - 1) / from
			if got := len(all(r, make([]float32, n))); got != want {
				t.Errorf("%d frames gave %d, want %d", n, got, want)
			}
		}
	})
}

func TestStereoKeepsChannelsApart(t *testing.T) {
	left, right := noise(3000, 1), noise(3000, 2)
	both := make([]float32, 6000)
	for i := range left {
		both[2*i], both[2*i+1] = left[i], right[i]
	}
	for _, to := range []int{44100, 48000, 96000} {
		out := all(NewResampler(2, 44100, to), both)
		l, r := all(NewResampler(1, 44100, to), left), all(NewResampler(1, 44100, to), right)
		for i := range l {
			if out[2*i] != l[i] || out[2*i+1] != r[i] {
				t.Fatalf("to %d: frame %d differs from mono", to, i)
			}
		}
	}
}

func TestEqualRatesCopy(t *testing.T) {
	src := noise(5000, 3)
	src[10], src[11] = float32(math.Copysign(0, -1)), float32(math.Inf(1))
	for _, ch := range []int{1, 2} {
		out := all(NewResampler(ch, 48000, 48000), src)
		same := slices.EqualFunc(out, src, func(a, b float32) bool {
			return math.Float32bits(a) == math.Float32bits(b)
		})
		if !same {
			t.Errorf("%d channels: not an exact copy", ch)
		}
	}
}

// A tone under a changing drift must stay a clean tone: its position follows
// the integral of the drift, and nothing steps.
func TestDrift(t *testing.T) {
	const n = 60000
	for i := range 6 {
		const to = 48000
		from := []int{48000, 44100, 11025}[i/2]
		r := NewResampler(1, from, to)
		freq := []float64{0.4, 0.89}[i%2] * float64(min(from, to)) / 2
		src := sine(freq, from, n)
		var out, want []float32
		pos, d := 0.0, 0.0
		buf := make([]float32, 1)
		for i := 0; ; i++ {
			switch i {
			case 1000:
				r.SetDrift(0.005)
			case 20000:
				r.SetDrift(-0.005)
			case 45000:
				r.SetDrift(0)
			}
			w, c := r.Process(buf, src)
			if w == 0 {
				break
			}
			src = src[c:]
			out = append(out, buf[0])
			want = append(want, float32(math.Sin(2*math.Pi*freq*pos/float64(from)+0.3)))
			d += max(-r.slew, min(r.slew, r.target-d))
			pos += float64(from) / to * (1 + d)
		}
		out, want = out[500:], want[500:]
		for i := range out {
			if e := math.Abs(float64(out[i] - want[i])); e > 1e-4 {
				t.Fatalf("from %d: frame %d is off by %g", from, i, e)
			}
		}
	}
}

func TestDriftRate(t *testing.T) {
	for _, d := range []float64{0.005, -0.005, 0.001} {
		r := NewResampler(1, 48000, 48000)
		r.SetDrift(d)
		dst, src := make([]float32, 48000), make([]float32, 60000)
		r.Process(dst, src) // reaches the drift
		_, c := r.Process(dst, src)
		if want := 48000 * (1 + d); math.Abs(float64(c)-want) > 2 {
			t.Errorf("drift %g consumed %d, want %.0f", d, c, want)
		}
	}
	r := NewResampler(1, 48000, 48000)
	r.SetDrift(math.NaN())
	r.SetDrift(5)
	if r.target != maxDrift {
		t.Errorf("drift is not limited: %g", r.target)
	}
}

func TestProcessAfterDrain(t *testing.T) {
	r := NewResampler(1, 48000, 48000)
	src := noise(1000, 4)
	out := append(all(r, src[:400]), all(r, src[400:])...)
	if !slices.Equal(out, src) {
		t.Error("the time line broke after Drain")
	}
}

func TestReset(t *testing.T) {
	r := NewResampler(2, 44100, 48000)
	src := noise(4000, 5)
	want := all(r, src)
	all(r, noise(998, 6))
	r.Reset()
	if !slices.Equal(all(r, src), want) {
		t.Error("Reset left something behind")
	}
}

func TestProcessDoesNotAllocate(t *testing.T) {
	r := NewResampler(2, 44100, 48000)
	r.SetDrift(0.001)
	src, dst := noise(882, 8), make([]float32, 960)
	if n := testing.AllocsPerRun(100, func() { r.Process(dst, src); r.Drain(dst[:2]) }); n != 0 {
		t.Errorf("%v allocations", n)
	}
}

// BenchmarkResample reports how many times faster than real time it runs.
func BenchmarkResample(b *testing.B) {
	for _, c := range []struct {
		ch, from, to int
		drift        float64
	}{
		{2, 44100, 48000, 0}, {2, 48000, 44100, 0}, {1, 44100, 48000, 0},
		{2, 11025, 48000, 0}, {2, 192000, 48000, 0}, {2, 192000, 11025, 0},
		{2, 48000, 48000, 0}, {1, 48000, 48000, 0.001},
	} {
		b.Run(fmt.Sprintf("%dch-%d-%d-drift%g", c.ch, c.from, c.to, c.drift), func(b *testing.B) {
			r := NewResampler(c.ch, c.from, c.to)
			r.SetDrift(c.drift)
			src, dst := noise(c.ch*c.from/50, 9), make([]float32, c.ch*c.to/50)
			b.ReportAllocs()
			frames := 0
			for b.Loop() {
				w, _ := r.Process(dst, src)
				frames += w
			}
			b.ReportMetric(float64(frames)/float64(c.to)/b.Elapsed().Seconds(), "x-realtime")
		})
	}
}

func BenchmarkNewResampler(b *testing.B) {
	for _, p := range [][2]int{{44100, 48000}, {48000, 48000}, {11025, 16000}, {192000, 8000}} {
		b.Run(fmt.Sprintf("%d-%d", p[0], p[1]), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				NewResampler(2, p[0], p[1])
			}
		})
	}
}
