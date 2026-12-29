package denoise

import (
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ggstaxx/ggau"
)

const rate = 48000

// sink keeps what it gets and checks that the timeline is whole.
type sink struct {
	t       *testing.T
	format  ggau.Format
	samples []float32
	gaps    []ggau.Gap
	next    int64
	origin  time.Time // of frame 0
	fail    error
	closes  int
	refuse  error // from Start
}

func (s *sink) Start(f ggau.Format) error { s.format = f; return s.refuse }
func (s *sink) Close() error              { s.closes++; return nil }

func (s *sink) WriteBlock(b ggau.Block) error {
	if s.fail != nil {
		return s.fail
	}
	if b.Gap > 0 {
		s.gaps = append(s.gaps, ggau.Gap{Frame: b.Frame - b.Gap, Frames: b.Gap, Epoch: b.Epoch})
	}
	if b.Frame != s.next+b.Gap {
		s.t.Errorf("a block at %d with a gap of %d, want %d", b.Frame, b.Gap, s.next)
	}
	want := s.origin.Add(time.Duration(b.Frame) * time.Second / time.Duration(s.format.SampleRate))
	if s.origin.IsZero() != b.Time.IsZero() || !b.Time.IsZero() && b.Time.Sub(want).Abs() > time.Microsecond {
		s.t.Errorf("frame %d has the time %v, want %v", b.Frame, b.Time, want)
	}
	s.samples = append(s.samples, b.Samples...)
	s.next = b.Frame + int64(len(b.Samples)/s.format.Channels)
	return nil
}

func check(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// run sends x through d in blocks of the given numbers of frames.
func run(t testing.TB, d *Denoiser, f ggau.Format, x []float32, blocks ...int) {
	t.Helper()
	check(t, d.Start(f))
	at := 0
	for i := 0; len(x) > 0; i++ {
		n := min(blocks[i%len(blocks)]*f.Channels, len(x))
		check(t, d.WriteBlock(ggau.Block{Samples: x[:n], Frame: int64(at)}))
		x, at = x[n:], at+n/f.Channels
	}
	check(t, d.Close())
}

func noise(n int, level float64) []float32 {
	r := rand.New(rand.NewPCG(1, 2))
	x := make([]float32, n)
	for i := range x {
		x[i] = float32(level * r.NormFloat64())
	}
	return x
}

// vowels is a voice that sings vowels: a buzz through three resonances, with
// pauses.
func vowels(n int) []float32 {
	formants := [][3]float64{{730, 1090, 2440}, {270, 2290, 3010}, {300, 870, 2240}, {530, 1840, 2480}}
	x := make([]float32, n)
	var phase float64
	var y [3][2]float64
	for i := range x {
		s := float64(i) / rate
		phase += (120 + 25*math.Sin(2*math.Pi*0.7*s)) / rate
		var v float64
		if phase >= 1 {
			phase--
			v = 1
		}
		var sum float64
		for k, f := range formants[int(s*4)%len(formants)] {
			r := math.Exp(-math.Pi * 90 / rate)
			o := v + 2*r*math.Cos(2*math.Pi*f/rate)*y[k][0] - r*r*y[k][1]
			y[k][1], y[k][0] = y[k][0], o
			sum += o / float64(k+1)
		}
		x[i] = float32(0.02 * sum * max(0, math.Sin(2*math.Pi*2*s)))
	}
	return x
}

func rms(x []float32) float64 {
	var sum float64
	for _, v := range x {
		sum += float64(v) * float64(v)
	}
	return math.Sqrt(sum / float64(len(x)))
}

// Turned off, it must give back what it got, on the same frames.
func TestOffIsExact(t *testing.T) {
	for _, f := range []ggau.Format{{SampleRate: rate, Channels: 1}, {SampleRate: rate, Channels: 2}, {SampleRate: 16000, Channels: 1}, {SampleRate: 44100, Channels: 1}} {
		for _, frames := range []int{1, 479, 480, 481, 20011} {
			x := noise(frames*f.Channels, 0.1)
			s := &sink{t: t}
			d := New(s)
			d.SetEnabled(false)
			run(t, d, f, x, 480, 7, 1023)
			if s.closes != 1 || s.format != f || len(s.samples) != len(x) {
				t.Fatalf("%v: %d samples of %d, closed %d times", f, len(s.samples), len(x), s.closes)
			}
			for i := range x {
				if math.Abs(float64(s.samples[i]-x[i])) > 1e-6 {
					t.Fatalf("%v: sample %d is %v, want %v", f, i, s.samples[i], x[i])
				}
			}
		}
	}
}

func TestNoiseGoesSpeechStays(t *testing.T) {
	f := ggau.Format{SampleRate: rate, Channels: 1}
	n := noise(5*rate, 0.02)
	quiet := &sink{t: t}
	run(t, New(quiet), f, n, 480)
	if got := 20 * math.Log10(rms(quiet.samples[rate:])/rms(n)); got > -30 {
		t.Errorf("noise alone is changed by %.1f dB", got)
	}

	voice := vowels(5 * rate)
	mixed := slices.Clone(voice)
	for i := range mixed {
		mixed[i] += 3 * n[i]
	}
	s := &sink{t: t}
	d := New(s)
	run(t, d, f, mixed, 480, 100)
	before, after := distance(mixed, voice), distance(s.samples, voice)
	t.Logf("the noise is %.1f dB below the voice before, %.1f dB after", before, after)
	if after < before+6 {
		t.Errorf("the noise is %.1f dB below the voice, it was %.1f before", after, before)
	}
	if level := 20 * math.Log10(rms(s.samples)/rms(voice)); math.Abs(level) > 1.5 {
		t.Errorf("the voice is changed by %.1f dB", level)
	}
	// The clean voice is where it was. The network's high-pass filter turns the
	// phase of low sounds a little, so this cannot tell single frames apart.
	for _, lag := range []int{-960, -480, -48, 48, 480, 960} {
		a, b := s.samples[960:len(voice)-960], voice[960+lag:len(voice)-960+lag]
		if d := distance(a, b); d >= after {
			t.Errorf("the voice fits as well %d frames off: %.2f dB, %.2f in place", lag, d, after)
		}
	}
}

// Each channel is cleaned by itself, at any rate.
func TestFormats(t *testing.T) {
	for _, hz := range []int{8000, 11025, 16000, 44100, rate} {
		n := noise(3*hz, 0.02)
		mono := &sink{t: t}
		run(t, New(mono), ggau.Format{SampleRate: hz, Channels: 1}, n, 480)
		if len(mono.samples) != len(n) {
			t.Errorf("%d Hz: %d frames of %d", hz, len(mono.samples), len(n))
		}
		if got := 20 * math.Log10(rms(mono.samples[hz:])/rms(n)); got > -20 {
			t.Errorf("%d Hz: noise is changed by %.1f dB", hz, got)
		}
		// The noise on the left, and nothing on the right.
		x := make([]float32, 2*len(n))
		for i, v := range n {
			x[2*i] = v
		}
		stereo := &sink{t: t}
		run(t, New(stereo), ggau.Format{SampleRate: hz, Channels: 2}, x, 480)
		for i, v := range mono.samples {
			if l, r := stereo.samples[2*i], stereo.samples[2*i+1]; l != v || math.Abs(float64(r)) > 0.001 {
				t.Fatalf("%d Hz: frame %d is %v and %v, want %v and silence", hz, i, l, r, v)
			}
		}
	}
}

// distance is how far x's difference from the voice is below it, in dB.
func distance(x, voice []float32) float64 {
	diff := make([]float32, len(x))
	for i := range x {
		diff[i] = x[i] - voice[i]
	}
	return 20 * math.Log10(rms(voice)/rms(diff))
}

func TestSpeech(t *testing.T) {
	d := New(&sink{t: t})
	check(t, d.Start(ggau.Format{SampleRate: rate, Channels: 1}))
	d.SetEnabled(false) // it works all the same
	var at int64
	feed := func(x []float32) (highest float64) {
		for len(x) >= 480 {
			check(t, d.WriteBlock(ggau.Block{Samples: x[:480], Frame: at}))
			x, at = x[480:], at+480
			highest = max(highest, d.Speech())
		}
		return highest
	}
	if p := feed(vowels(2 * rate)); p < 0.8 {
		t.Errorf("a voice is speech by %v", p)
	}
	feed(noise(rate, 0.01))
	if p := feed(noise(rate, 0.01)); p > 0.3 {
		t.Errorf("noise is speech by %v", p)
	}
	check(t, d.Close())
	if d.Speech() != 0 {
		t.Error("speech after the end")
	}
}

// The way the audio is cut into blocks makes no difference.
func TestBlocks(t *testing.T) {
	f := ggau.Format{SampleRate: rate, Channels: 1}
	x := noise(rate, 0.05)
	a, b := &sink{t: t}, &sink{t: t}
	run(t, New(a), f, x, 480)
	run(t, New(b), f, x, 1, 5000, 13)
	if !slices.Equal(a.samples, b.samples) {
		t.Error("other blocks give another result")
	}
}

func TestGaps(t *testing.T) {
	x := noise(3000, 0.1)
	s := &sink{t: t, origin: time.Unix(1000, 0)}
	d := New(s)
	d.SetEnabled(false)
	check(t, d.Start(ggau.Format{SampleRate: rate, Channels: 1}))
	write := func(from, to, frame, gap int64, epoch int) {
		check(t, d.WriteBlock(ggau.Block{
			Samples: x[from:to], Frame: frame, Gap: gap, Epoch: epoch,
			Time: s.origin.Add(time.Duration(frame) * time.Second / rate),
		}))
	}
	write(0, 700, 50, 50, 0) // it starts with one
	write(700, 1000, 750, 0, 0)
	write(1000, 1010, 2050, 1000, 0) // shorter than the delay
	write(1010, 2000, 2060, 0, 1)    // the device was reopened, and nothing lost
	write(2000, 3000, 3150, 100, 2)
	check(t, d.Close())
	want := []ggau.Gap{{Frame: 0, Frames: 50}, {Frame: 1050, Frames: 1000}, {Frame: 3050, Frames: 100, Epoch: 2}}
	if !slices.Equal(s.gaps, want) {
		t.Errorf("gaps %v, want %v", s.gaps, want)
	}
	for i := range s.samples {
		if math.Abs(float64(s.samples[i]-x[i])) > 1e-6 {
			t.Fatalf("sample %d is %v, want %v", i, s.samples[i], x[i])
		}
	}
	if len(s.samples) != len(x) {
		t.Errorf("%d samples of %d", len(s.samples), len(x))
	}
}

// Turning it on and off must not click.
func TestToggle(t *testing.T) {
	x := make([]float32, 2*rate)
	for i := range x {
		x[i] = float32(0.3 * math.Sin(2*math.Pi*200*float64(i)/rate))
	}
	s := &sink{t: t}
	d := New(s)
	check(t, d.Start(ggau.Format{SampleRate: rate, Channels: 1}))
	for i := 0; i < len(x); i += 480 {
		d.SetEnabled(i/4800%2 == 0)
		check(t, d.WriteBlock(ggau.Block{Samples: x[i:][:480], Frame: int64(i)}))
	}
	check(t, d.Close())
	for i := 1; i < len(s.samples); i++ {
		if step := math.Abs(float64(s.samples[i] - s.samples[i-1])); step > 0.02 {
			t.Fatalf("a step of %v at %d", step, i)
		}
	}
}

func TestBadSamples(t *testing.T) {
	x := noise(rate, 0.05)
	x[100], x[101], x[102], x[103] = float32(math.NaN()), float32(math.Inf(1)), float32(math.Inf(-1)), 1e30
	s := &sink{t: t}
	run(t, New(s), ggau.Format{SampleRate: rate, Channels: 1}, x, 480)
	for i, v := range s.samples {
		if !(v > -2 && v < 2) {
			t.Fatalf("sample %d is %v", i, v)
		}
	}
	if l := rms(s.samples[rate/2:]); l > 0.005 {
		t.Errorf("the noise is at %v afterwards", l)
	}
}

func TestErrors(t *testing.T) {
	s := &sink{t: t}
	d := New(s)
	for _, hz := range []int{4000, 8050} {
		if err := d.Start(ggau.Format{SampleRate: hz, Channels: 1}); !errors.Is(err, ggau.ErrUnsupported) {
			t.Errorf("%d Hz: %v", hz, err)
		}
	}
	if err := d.Start(ggau.Format{SampleRate: rate}); !errors.Is(err, ggau.ErrUnsupported) {
		t.Errorf("no channels: %v", err)
	}
	if d.WriteBlock(ggau.Block{Samples: make([]float32, 480)}) == nil {
		t.Error("a block is taken before the start")
	}
	check(t, d.Close())
	if s.closes != 1 {
		t.Errorf("closed %d times", s.closes)
	}

	s = &sink{t: t, fail: errors.New("full")}
	d = New(s)
	check(t, d.Start(ggau.Format{SampleRate: rate, Channels: 1}))
	if err := d.WriteBlock(ggau.Block{Samples: make([]float32, 4800)}); !errors.Is(err, s.fail) {
		t.Errorf("got %v", err)
	}
	if err := d.Close(); err != nil || s.closes != 1 {
		t.Errorf("%v, closed %d times", err, s.closes)
	}
}

// Nothing goes to a sink that has not started, or is not there.
func TestNoSink(t *testing.T) {
	f := ggau.Format{SampleRate: rate, Channels: 1}
	x := ggau.Block{Samples: make([]float32, 4800)}
	s := &sink{t: t, refuse: errors.New("no")}
	d := New(s)
	if err := d.Start(f); !errors.Is(err, s.refuse) {
		t.Errorf("got %v", err)
	}
	if d.WriteBlock(x) == nil || len(s.samples) != 0 {
		t.Errorf("%d samples went to a sink that did not start", len(s.samples))
	}
	check(t, d.Close())
	d = New(nil)
	if d.Start(f) == nil || d.WriteBlock(x) == nil {
		t.Error("it works without a sink")
	}
	check(t, d.Close())
}

type discard struct{}

func (discard) Start(ggau.Format) error     { return nil }
func (discard) WriteBlock(ggau.Block) error { return nil }
func (discard) Close() error                { return nil }

func BenchmarkSecond(b *testing.B) {
	x := noise(rate, 0.05) // on silence the network rests
	d := New(discard{})
	check(b, d.Start(ggau.Format{SampleRate: rate, Channels: 1}))
	b.ReportAllocs()
	var at int64
	for b.Loop() {
		check(b, d.WriteBlock(ggau.Block{Samples: x, Frame: at}))
		at += rate
	}
}

// Sound beyond full scale is only limited for the network.
func TestOffKeepsLoud(t *testing.T) {
	x := noise(rate/10, 1)
	s := &sink{t: t}
	d := New(s)
	d.SetEnabled(false)
	run(t, d, ggau.Format{SampleRate: rate, Channels: 1}, x, 480)
	for i := range x {
		if s.samples[i] != x[i] {
			t.Fatalf("sample %d is %v, want %v", i, s.samples[i], x[i])
		}
	}
}

// Where the sound ends or goes digitally silent, the noise must not come
// through again.
func TestQuietEnds(t *testing.T) {
	f := ggau.Format{SampleRate: rate, Channels: 1}
	for _, level := range []float64{0.0003, 0.001, 0.005} {
		for extra := 0; extra < 480; extra += 80 {
			for _, silence := range []int{0, rate / 10} {
				s := &sink{t: t}
				x := noise(rate/2+extra, level)
				run(t, New(s), f, append(x, make([]float32, silence)...), 480)
				for at := rate / 4; at+240 <= len(s.samples); at += 240 {
					if got := rms(s.samples[at:][:240]); got > level/5 {
						t.Fatalf("noise of %v and %d frames, %d of silence: %v at %d", level, len(x), silence, got, at)
					}
				}
			}
		}
	}
}

// When a device is lost, nothing comes for a while and nobody speaks.
func TestSpeechGoesStale(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := New(discard{})
		check(t, d.Start(ggau.Format{SampleRate: rate, Channels: 1}))
		x := vowels(2 * rate)[:rate/4]
		check(t, d.WriteBlock(ggau.Block{Samples: x}))
		if p := d.Speech(); p < 0.5 {
			t.Fatalf("a voice is speech by %v", p)
		}
		time.Sleep(time.Second)
		if p := d.Speech(); p != 0 {
			t.Errorf("speech by %v a second later", p)
		}
		check(t, d.WriteBlock(ggau.Block{Samples: x, Frame: int64(len(x))}))
		if p := d.Speech(); p < 0.5 {
			t.Errorf("speech by %v when the voice is back", p)
		}
	})
}

// Turned off or on while nothing comes, it does not fade.
func TestSwitchInGap(t *testing.T) {
	s := &sink{t: t}
	d := New(s)
	check(t, d.Start(ggau.Format{SampleRate: rate, Channels: 1}))
	x := noise(4800, 0.1)
	check(t, d.WriteBlock(ggau.Block{Samples: x}))
	d.SetEnabled(false)
	check(t, d.WriteBlock(ggau.Block{Samples: x, Frame: 4900, Gap: 100}))
	check(t, d.Close())
	// The end of the first block is still inside when it is turned off.
	for i, v := range s.samples[4800:] {
		if v != x[i] {
			t.Fatalf("sample %d is %v, want %v", i, v, x[i])
		}
	}
}

// Each frame keeps the time it came with, whatever comes after it.
func TestTimes(t *testing.T) {
	origin := time.Unix(1000, 0)
	at := func(frame int64, late time.Duration) time.Time {
		return origin.Add(time.Duration(frame)*time.Second/rate + late)
	}
	var got []ggau.Block
	d := New(sinkFunc(func(b ggau.Block) { got = append(got, b) }))
	check(t, d.Start(ggau.Format{SampleRate: rate, Channels: 1}))
	x := make([]float32, 4800)
	check(t, d.WriteBlock(ggau.Block{Samples: x, Time: at(0, 0)}))
	check(t, d.WriteBlock(ggau.Block{Frame: 4800})) // has no time
	check(t, d.WriteBlock(ggau.Block{Samples: x, Frame: 4800, Time: at(4800, 5*time.Millisecond)}))
	check(t, d.Close())
	for _, b := range got {
		late := time.Duration(0)
		if b.Frame >= 4800 {
			late = 5 * time.Millisecond
		}
		if off := b.Time.Sub(at(b.Frame, late)); off.Abs() > time.Microsecond {
			t.Errorf("the time of frame %d is off by %v", b.Frame, off)
		}
	}
}

type sinkFunc func(ggau.Block)

func (sinkFunc) Start(ggau.Format) error         { return nil }
func (f sinkFunc) WriteBlock(b ggau.Block) error { f(b); return nil }
func (sinkFunc) Close() error                    { return nil }

// A frame without all its channels is left out.
func TestPartOfFrame(t *testing.T) {
	x := noise(2*rate/10, 0.1)
	for _, n := range []int{1, 3, 961, 2*rate/10 - 1} {
		s := &sink{t: t}
		d := New(s)
		check(t, d.Start(ggau.Format{SampleRate: rate, Channels: 2}))
		check(t, d.WriteBlock(ggau.Block{Samples: x[:n]}))
		check(t, d.Close())
		if len(s.samples) != n/2*2 {
			t.Errorf("%d samples of %d", len(s.samples), n)
		}
	}
}

// A gap that comes with no samples counts too.
func TestEmptyGap(t *testing.T) {
	s := &sink{t: t}
	d := New(s)
	check(t, d.Start(ggau.Format{SampleRate: rate, Channels: 1}))
	x := noise(1000, 0.1)
	check(t, d.WriteBlock(ggau.Block{Samples: x}))
	check(t, d.WriteBlock(ggau.Block{Frame: 1100, Gap: 100}))
	check(t, d.WriteBlock(ggau.Block{Samples: x, Frame: 1300, Gap: 200}))
	check(t, d.Close())
	if want := []ggau.Gap{{Frame: 1000, Frames: 300}}; !slices.Equal(s.gaps, want) {
		t.Errorf("gaps %v, want %v", s.gaps, want)
	}

	// Also at the end.
	s = &sink{t: t}
	d = New(s)
	check(t, d.Start(ggau.Format{SampleRate: rate, Channels: 1}))
	check(t, d.WriteBlock(ggau.Block{Samples: x}))
	check(t, d.WriteBlock(ggau.Block{Frame: 1100, Gap: 100, Epoch: 1}))
	check(t, d.Close())
	if want := []ggau.Gap{{Frame: 1000, Frames: 100, Epoch: 1}}; !slices.Equal(s.gaps, want) || len(s.samples) != len(x) {
		t.Errorf("gaps %v, want %v, and %d samples", s.gaps, want, len(s.samples))
	}
}
