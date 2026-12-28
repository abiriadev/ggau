package peaks

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"math/rand/v2"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/ironpark/ggau"
)

var ctx = context.Background()

func noise(n int, seed uint64) []float32 {
	rnd := rand.New(rand.NewPCG(seed, 1))
	s := make([]float32, n)
	for i := range s {
		// A level that wanders, so that columns differ.
		s[i] = (rnd.Float32()*2 - 1) * float32(0.55+0.45*math.Sin(float64(i)/3000))
	}
	return s
}

func fromSamples(t testing.TB, res, ch int, s []float32) *Peaks {
	t.Helper()
	p := New(Config{Resolution: res})
	if err := errors.Join(p.Start(ggau.Format{SampleRate: 48000, Channels: ch}),
		p.WriteBlock(ggau.Block{Samples: s}), p.Close()); err != nil {
		t.Fatal(err)
	}
	return p
}

// direct computes a peak from the samples of frames [a, b).
func direct(s []float32, ch, channel, a, b int) Peak {
	lo, hi, sum, n := float32(1), float32(-1), 0.0, 0
	for i := a; i < min(b, len(s)/ch); i++ {
		for c := range ch {
			if channel == Mix || channel == c {
				v := s[i*ch+c]
				lo, hi = min(lo, v), max(hi, v)
				sum += float64(v) * float64(v)
				n++
			}
		}
	}
	return Peak{lo, hi, float32(math.Sqrt(sum / float64(n)))}
}

func near(a, b Peak) bool {
	const e = 1.0 / 32000
	d := func(x, y float32) float64 { return math.Abs(float64(x - y)) }
	return d(a.Min, b.Min) < e && d(a.Max, b.Max) < e && d(a.RMS, b.RMS) < 2*e &&
		a.Min <= b.Min+1e-6 && a.Max >= b.Max-1e-6
}

// Whatever the zoom and position, columns on bucket edges must equal what the
// samples themselves give, including the partial bucket at the end.
func TestReadMatchesSamples(t *testing.T) {
	const res = 16
	for _, ch := range []int{1, 2} {
		s := noise(ch*(res*5000+7), 1)
		frames := len(s) / ch
		p := fromSamples(t, res, ch, s)
		if p.Frames() != int64(frames) || !p.Complete() {
			t.Fatalf("Frames = %d, want %d", p.Frames(), frames)
		}
		rnd := rand.New(rand.NewPCG(5, 5))
		for range 500 {
			per := 1 + rnd.IntN(1<<rnd.IntN(12)) // buckets in a column
			cols := 1 + rnd.IntN(20)
			from := rnd.IntN(5001)
			dst := make([]Peak, cols)
			channel := rnd.IntN(ch+1) - 1
			p.Read(dst, channel, int64(from*res), int64((from+per*cols)*res))
			for i, got := range dst {
				a := (from + i*per) * res
				want := Peak{}
				if a < frames {
					want = direct(s, ch, channel, a, a+per*res)
				}
				if !near(got, want) {
					t.Fatalf("%d ch, channel %d, frames %d+%d: got %v, want %v", ch, channel, a, per*res, got, want)
				}
			}
		}
	}
}

// Drawing the whole file must show every peak exactly once at any width.
func TestNoPeakLost(t *testing.T) {
	s := make([]float32, 512*300+100)
	spikes := []int{0, 5000, 77777, 512 * 200, len(s) - 1}
	for _, i := range spikes {
		s[i] = 1
	}
	p := fromSamples(t, 0, 1, s)
	for cols := 40; cols <= 300; cols++ {
		dst := make([]Peak, cols)
		p.Read(dst, 0, 0, p.Frames())
		n := 0
		for _, v := range dst {
			if v.Max == 1 {
				n++
			}
		}
		if n != len(spikes) {
			t.Errorf("%d columns show %d spikes, want %d", cols, n, len(spikes))
		}
	}
}

func TestReadRanges(t *testing.T) {
	s := make([]float32, 1000)
	for i := range s {
		s[i] = 0.5
	}
	p := fromSamples(t, 100, 1, s)
	dst := make([]Peak, 4)
	p.Read(dst, 0, -500, 1500)
	if dst[0] != (Peak{}) || dst[3] != (Peak{}) || !near(dst[1], Peak{0.5, 0.5, 0.5}) || !near(dst[2], Peak{0.5, 0.5, 0.5}) {
		t.Errorf("around the audio: %v", dst)
	}
	p.Read(dst, 0, 10, 14) // finer than a bucket
	for _, v := range dst {
		if !near(v, Peak{0.5, 0.5, 0.5}) {
			t.Errorf("zoomed in: %v", dst)
		}
	}
	for _, r := range [][3]int64{{1, 0, 1000}, {-2, 0, 1000}, {0, 10, 10}, {0, 10, 5}, {0, math.MaxInt64 - 1, math.MaxInt64}, {0, math.MinInt64, 0}} {
		dst[0] = Peak{1, 1, 1}
		p.Read(dst, int(r[0]), r[1], r[2])
		if dst[0] != (Peak{}) {
			t.Errorf("channel %d, %d to %d: %v", r[0], r[1], r[2], dst[0])
		}
	}
	p.Read(nil, 0, 0, 1000)
	p.Read(dst, 0, math.MinInt64, math.MaxInt64)
	New(Config{}).Read(dst, Mix, 0, 10)
}

func TestOddValues(t *testing.T) {
	nan, inf := float32(math.NaN()), float32(math.Inf(1))
	for _, c := range []struct {
		s    []float32
		want Peak
	}{
		{[]float32{nan, nan}, Peak{}},
		{[]float32{nan, 0.5}, Peak{0.5, 0.5, 0.5 / math.Sqrt2}},
		{[]float32{inf, -3}, Peak{-1, 1, 1}},
		{[]float32{1e-9, -1e-9}, Peak{-1. / 32767, 1. / 32767, 0}},
	} {
		dst := make([]Peak, 1)
		fromSamples(t, 2, 1, c.s).Read(dst, 0, 0, 2)
		if !near(dst[0], c.want) {
			t.Errorf("%v gave %v, want %v", c.s, dst[0], c.want)
		}
	}
}

// Gaps must leave the same result as silence, and block sizes none at all.
func TestGapsAndBlocks(t *testing.T) {
	s := noise(2*30000, 2)
	clear(s[2*7000 : 2*19000])
	want := encode(t, fromSamples(t, 64, 2, s))

	p := New(Config{Resolution: 64})
	if err := p.Start(ggau.Format{SampleRate: 48000, Channels: 2}); err != nil {
		t.Fatal(err)
	}
	rnd := rand.New(rand.NewPCG(3, 3))
	for at := 0; at < 30000; {
		b := ggau.Block{}
		if at == 7000 {
			b.Gap = 12000
			at += 12000
		}
		end := min(at+1+rnd.IntN(500), 30000)
		if at < 7000 {
			end = min(end, 7000)
		}
		b.Samples, b.Frame = s[2*at:2*end], int64(at)
		if err := p.WriteBlock(b); err != nil {
			t.Fatal(err)
		}
		at = end
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(encode(t, p), want) {
		t.Error("the result depends on gaps or block sizes")
	}
}

func TestSinkMisuse(t *testing.T) {
	good := ggau.Format{SampleRate: 48000, Channels: 1}
	p := New(Config{})
	if p.WriteBlock(ggau.Block{}) == nil {
		t.Error("WriteBlock before Start")
	}
	if p.Start(ggau.Format{SampleRate: 48000, Channels: 6}) == nil {
		t.Error("6 channels")
	}
	if err := p.Close(); err != nil {
		t.Errorf("Close after a failed Start: %v", err)
	}
	if p.Start(good) == nil || p.WriteBlock(ggau.Block{}) == nil {
		t.Error("used after Close")
	}
	for _, res := range []int{-1, maxRes + 1} {
		if New(Config{Resolution: res}).Start(good) == nil {
			t.Errorf("resolution %d", res)
		}
	}
}

// Readers must always see a whole and correct prefix while the writer works.
func TestConcurrentReaders(t *testing.T) {
	const res, buckets = 4, 20000
	p := New(Config{Resolution: res})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			dst := make([]Peak, 50)
			for done := false; !done; {
				done = p.Complete()
				n := p.Frames()
				p.Read(dst, Mix, 0, n)
				for i, v := range dst {
					// Bucket b holds the value b/buckets.
					end := float32(int(float64(n)*float64(i+1)/50)/res-1) / buckets
					if n >= 50*res && math.Abs(float64(v.Max-end)) > 1e-4 {
						t.Errorf("column %d of %d frames: %v, want %v", i, n, v.Max, end)
						return
					}
				}
				if _, err := p.WriteTo(io.Discard); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	if err := p.Start(ggau.Format{SampleRate: 48000, Channels: 2}); err != nil {
		t.Fatal(err)
	}
	s := make([]float32, 2*res)
	for b := range buckets {
		for i := range s {
			s[i] = float32(b) / buckets
		}
		if err := p.WriteBlock(ggau.Block{Samples: s}); err != nil {
			t.Fatal(err)
		}
	}
	p.Close()
	wg.Wait()
}

func encode(t testing.TB, p *Peaks) []byte {
	t.Helper()
	var b bytes.Buffer
	if n, err := p.WriteTo(&b); err != nil || n != int64(b.Len()) {
		t.Fatalf("WriteTo = %d, %v; wrote %d", n, err, b.Len())
	}
	return b.Bytes()
}

func TestEncoding(t *testing.T) {
	for _, ch := range []int{1, 2} {
		for _, n := range []int{0, 1, 512, 100000} {
			p := fromSamples(t, 0, ch, noise(ch*n, 4))
			b := encode(t, p)
			q, err := Load(bytes.NewReader(b))
			if err != nil {
				t.Fatal(err)
			}
			if q.Format() != p.Format() || q.Frames() != p.Frames() || q.Resolution() != p.Resolution() || !q.Complete() {
				t.Errorf("%d frames: header changed", n)
			}
			for _, cols := range []int{1, 7, 500} {
				x, y := make([]Peak, cols), make([]Peak, cols)
				p.Read(x, Mix, 0, int64(n))
				q.Read(y, Mix, 0, int64(n))
				for i := range x {
					if x[i] != y[i] {
						t.Fatalf("%d frames, column %d of %d differs", n, i, cols)
					}
				}
			}
		}
	}
	if _, err := Load(bytes.NewReader(encode(t, New(Config{})))); err != nil {
		t.Errorf("before Start: %v", err)
	}
}

func TestEncodingDamage(t *testing.T) {
	b := encode(t, fromSamples(t, 0, 2, noise(20000, 5)))
	for i := range b {
		if _, err := Load(bytes.NewReader(b[:i])); !errors.Is(err, ErrInvalid) {
			t.Fatalf("cut at %d: %v", i, err)
		}
		c := bytes.Clone(b)
		c[i] ^= 0x10
		if _, err := Load(bytes.NewReader(c)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("byte %d changed: %v", i, err)
		}
	}
}

func TestLoadErrors(t *testing.T) {
	b := encode(t, fromSamples(t, 0, 1, noise(5000, 5)))
	broken := errors.New("broken")
	_, err := Load(io.MultiReader(bytes.NewReader(b[:30]), iotest.ErrReader(broken)))
	if !errors.Is(err, broken) || errors.Is(err, ErrInvalid) {
		t.Errorf("read error became %v", err)
	}
	long := append(b[:headerSize:headerSize], bytes.Repeat([]byte{0xff}, 20)...)
	if _, err := Load(bytes.NewReader(long)); !errors.Is(err, ErrInvalid) {
		t.Errorf("endless number: %v", err)
	}
}

func FuzzLoad(f *testing.F) {
	f.Add(encode(f, fromSamples(f, 0, 1, noise(3000, 6))))
	f.Add(encode(f, fromSamples(f, 1, 2, noise(20, 6))))
	f.Fuzz(func(t *testing.T, b []byte) {
		p, err := Load(bytes.NewReader(b))
		if err != nil {
			if !errors.Is(err, ErrInvalid) {
				t.Fatal(err)
			}
			return
		}
		p.Read(make([]Peak, 10), Mix, 0, p.Frames())
		q, err := Load(bytes.NewReader(encode(t, p)))
		if err != nil || q.Frames() != p.Frames() {
			t.Fatal(err)
		}
	})
}

// clip is a Source over samples in memory. After stop frames it waits for ctx
// or fails, if asked to.
type clip struct {
	format ggau.Format
	left   int
	stop   int
	ready  chan struct{}
	err    error
}

func (c *clip) Format() ggau.Format   { return c.format }
func (c *clip) Frames() (int64, bool) { return int64(c.left), true }
func (c *clip) ReadFrames(ctx context.Context, dst []float32) (int, error) {
	if c.stop > 0 && c.left <= c.stop {
		if c.err != nil {
			return 0, c.err
		}
		close(c.ready)
		<-ctx.Done()
		return 0, ctx.Err()
	}
	n := min(len(dst)/c.format.Channels, c.left, 777)
	for i := range dst[:n*c.format.Channels] {
		dst[i] = 0.25
	}
	if c.left -= n; c.left == 0 {
		return n, io.EOF
	}
	return n, nil
}

func TestBuild(t *testing.T) {
	const n = 100000
	j := Build(ctx, &clip{format: ggau.Format{SampleRate: 44100, Channels: 2}, left: n}, Config{})
	<-j.Done()
	if err := j.Err(); err != nil {
		t.Fatal(err)
	}
	if done, total, known := j.Progress(); done != n || total != n || !known {
		t.Errorf("Progress = %d, %d, %v", done, total, known)
	}
	dst := make([]Peak, 1)
	j.Peaks().Read(dst, Mix, 0, n)
	if !near(dst[0], Peak{0.25, 0.25, 0.25}) || !j.Peaks().Complete() {
		t.Errorf("got %v", dst)
	}
}

func TestBuildCancel(t *testing.T) {
	src := &clip{format: ggau.Format{SampleRate: 44100, Channels: 1}, left: 100000, stop: 50000, ready: make(chan struct{})}
	j := Build(ctx, src, Config{})
	<-src.ready
	if done, _, _ := j.Progress(); done < 40000 {
		t.Errorf("only %d frames visible while running", done)
	}
	if j.Err() != nil {
		t.Error("Err before the end")
	}
	j.Cancel()
	<-j.Done()
	if !errors.Is(j.Err(), context.Canceled) || j.Peaks().Complete() || j.Peaks().Frames() < 40000 {
		t.Errorf("after Cancel: %v", j.Err())
	}
}

func TestBuildError(t *testing.T) {
	broken := errors.New("broken")
	j := Build(ctx, &clip{format: ggau.Format{SampleRate: 44100, Channels: 1}, left: 9000, stop: 5000, err: broken}, Config{})
	<-j.Done()
	if !errors.Is(j.Err(), broken) {
		t.Error(j.Err())
	}
	j = Build(ctx, &clip{format: ggau.Format{SampleRate: 44100, Channels: 4}, left: 9}, Config{})
	<-j.Done()
	if j.Err() == nil {
		t.Error("4 channels were accepted")
	}
	for _, n := range []int{-1, 100000} {
		j = Build(ctx, badFramesSource{n: n}, Config{})
		<-j.Done()
		if j.Err() == nil {
			t.Errorf("invalid frame count %d was accepted", n)
		}
	}
}

type badFramesSource struct{ n int }

func (badFramesSource) Format() ggau.Format { return ggau.Format{SampleRate: 48000, Channels: 1} }
func (s badFramesSource) ReadFrames(context.Context, []float32) (int, error) {
	return s.n, nil
}

func (p *Peaks) memory() int {
	n := 0
	for i := range p.level {
		if list := p.level[i].chunks.Load(); list != nil {
			n += 24 * cap(*list)
			for _, c := range *list {
				n += 6 * cap(c)
			}
		}
	}
	return n
}

// Two hours of stereo at 48 kHz.
func TestMemory(t *testing.T) {
	const n = 2 * 3600 * 48000
	p := New(Config{})
	if err := p.Start(ggau.Format{SampleRate: 48000, Channels: 2}); err != nil {
		t.Fatal(err)
	}
	// Add buckets directly: the samples would take most of the test's time.
	rnd := rand.New(rand.NewPCG(1, 1))
	level := 0.0
	for at := range n / DefaultResolution {
		if at%50 == 0 {
			level = 0.02 + 0.5*rnd.Float64()*rnd.Float64()
		}
		var b [2]bucket
		for c := range b {
			v := level * (0.7 + 0.3*rnd.Float64())
			b[c] = bucket{int16(-32767 * v * (0.8 + 0.2*rnd.Float64())), int16(32767 * v), uint16(65535 * v / 3)}
		}
		p.put(b[:], true)
	}
	p.frames.Store(n)
	p.Close()
	size, file := p.memory(), len(encode(t, p))
	t.Logf("2 hours of stereo: %.1f MB in memory, %.1f MB encoded", float64(size)/1e6, float64(file)/1e6)
	if size > 12e6 {
		t.Error("too much memory")
	}
}

func BenchmarkWriteBlock(b *testing.B) {
	p := New(Config{})
	if err := p.Start(ggau.Format{SampleRate: 48000, Channels: 2}); err != nil {
		b.Fatal(err)
	}
	s := noise(2*480, 1)
	b.ReportAllocs()
	for b.Loop() {
		if err := p.WriteBlock(ggau.Block{Samples: s}); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(b.N)*0.01/b.Elapsed().Seconds(), "x-realtime")
}

func BenchmarkRead(b *testing.B) {
	p := New(Config{})
	if err := p.Start(ggau.Format{SampleRate: 48000, Channels: 2}); err != nil {
		b.Fatal(err)
	}
	p.silence(2*3600*48000, 2)
	p.Close()
	dst := make([]Peak, 1000)
	b.ReportAllocs()
	for b.Loop() {
		p.Read(dst, Mix, 12345, p.Frames()-54321)
	}
}
