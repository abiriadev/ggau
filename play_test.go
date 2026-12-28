package ggau_test

import (
	"context"
	"errors"
	"io"
	"math"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/ggau"
	"github.com/ironpark/ggau/ggautest"
)

func TestClipIsExact(t *testing.T) {
	for _, blocks := range [][]int{{480}, {1}, {37, 512, 4096, 5}, {48000}} {
		w := ggautest.NewWorld()
		w.SetBlocks(blocks...)
		eng := w.Engine(ggau.Config{})
		n := 3000
		if blocks[0] == 1 {
			n = 300
		}
		in := count(1, 2*n)
		eng.Play(clip(t, in, stereo))
		w.AdvanceFrames(n + 200)
		same(t, "stereo clip", w.Speaker("").Take(), append(in, make([]float32, 400)...))
		eng.Close()
	}
}

func TestClipsMixAndClamp(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	a, b := constant(0.7, 2000), constant(0.5, 1000)
	eng.Play(clip(t, a, mono))
	w.AdvanceFrames(100)
	eng.Play(clip(t, b, mono), ggau.WithVolume(0.5))
	eng.Play(clip(t, constant(-0.6, 300), mono))
	w.AdvanceFrames(1000)
	eng.Play(clip(t, b, mono))
	w.AdvanceFrames(500)
	want := constant(0.7, 1600)
	for i := range want {
		if i >= 100 && i < 1100 {
			want[i] += 0.25
		}
		if i >= 100 && i < 400 {
			want[i] -= 0.6
		}
		if i >= 1100 {
			want[i] = 1
		}
	}
	same(t, "mix", w.Speaker("").Take(), double(want))
}

func TestPlayerIsExact(t *testing.T) {
	w := ggautest.NewWorld()
	w.SetBlocks(333, 1024, 7)
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	in := count(1, 60000)
	p := eng.NewPlayer(clip(t, in, mono).Source())
	defer p.Close()
	w.AdvanceFrames(500)
	p.Play()
	w.AdvanceFrames(61000)
	got := w.Speaker("").Take()
	want := append(make([]float32, 1000), double(in)...)
	same(t, "player", got, append(want, make([]float32, 2000)...))
	<-p.Done()
	if p.Err() != nil || p.State() != ggau.Ended {
		t.Fatalf("ended with %v, %v", p.Err(), p.State())
	}
	if d, ok := p.Duration(); !ok || d != 1250*ms {
		t.Fatalf("duration %v, %v", d, ok)
	}
	if pos := p.Position(); pos != 1250*ms {
		t.Fatalf("position at the end is %v", pos)
	}
}

func TestPauseRamps(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	p := eng.NewPlayer(clip(t, constant(0.5, 20000), mono).Source())
	p.Play()
	w.AdvanceFrames(1000)
	p.Pause()
	w.AdvanceFrames(1000)
	if pos := p.Position(); pos != time.Duration(1000+ramp)*time.Second/rate {
		t.Fatalf("paused at %v", pos)
	}
	p.Play()
	w.AdvanceFrames(1000)
	want := constant(0.5, 3000)
	for i := range ramp {
		want[1000+i] = 0.5 * float32(ramp-1-i) / ramp
		want[2000+i] = 0.5 * float32(i+1) / ramp
	}
	clear(want[1000+ramp : 2000])
	same(t, "pause", w.Speaker("").Take(), double(want))
}

func TestVolumeRamps(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	p := eng.NewPlayer(endless(0.5))
	p.SetVolume(0)
	p.FadeTo(1, 1000*time.Second/rate) // fades in when it starts
	p.Play()
	w.AdvanceFrames(1500)
	p.SetVolume(0.5)
	w.AdvanceFrames(1000)
	p.FadeTo(0, 2000*time.Second/rate)
	w.AdvanceFrames(2500)
	want := make([]float32, 5000)
	for i := range want {
		switch {
		case i < 1000:
			want[i] = 0.5 * float32(i+1) / 1000
		case i < 1500:
			want[i] = 0.5
		case i < 1500+ramp:
			want[i] = 0.5 - 0.25*float32(i-1500+1)/ramp
		case i < 2500:
			want[i] = 0.25
		case i < 4500:
			want[i] = 0.25 - 0.25*float32(i-2500+1)/2000
		}
	}
	same(t, "volume", w.Speaker("").Take(), double(want))
	if p.Volume() != 0 {
		t.Fatal("volume is", p.Volume())
	}
	p.SetVolume(math.NaN())
	p.SetVolume(-1)
	if p.Volume() != 0 {
		t.Fatal("bad volume is", p.Volume())
	}
}

func TestSeekDropsStaleAudio(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	in := count(1, 200000)
	p := eng.NewPlayer(clip(t, in, mono).Source())
	p.Play()
	w.AdvanceFrames(1000)
	for _, d := range []time.Duration{time.Second, 3 * time.Second, 2 * time.Second} {
		if err := p.Seek(d); err != nil {
			t.Fatal(err)
		}
	}
	if pos := p.Position(); pos != 2*time.Second {
		t.Fatalf("position right after the seek is %v", pos)
	}
	w.AdvanceFrames(1000)
	want := append([]float32(nil), in[:1000+ramp]...)
	want = append(want, in[2*rate:2*rate+1000-ramp]...)
	for i := range ramp {
		want[1000+i] *= float32(ramp-1-i) / ramp
		want[1000+ramp+i] *= float32(i+1) / ramp
	}
	same(t, "seek", w.Speaker("").Take(), double(want))
	if pos := p.Position(); pos != 2*time.Second+(1000-ramp)*time.Second/rate {
		t.Fatalf("position after the seek is %v", pos)
	}

	// While paused, nothing old is heard after resuming.
	p.Pause()
	w.AdvanceFrames(480)
	w.Speaker("").Take()
	p.Seek(time.Second)
	w.AdvanceFrames(480)
	p.Play()
	w.AdvanceFrames(480)
	want = append(make([]float32, 480), in[rate:rate+480]...)
	for i := range ramp {
		want[480+i] *= float32(i+1) / ramp
	}
	same(t, "seek while paused", w.Speaker("").Take(), double(want))
}

func TestSeekAfterEndPlaysAgain(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	in := count(1, 1000)
	p := eng.NewPlayer(clip(t, in, mono).Source())
	p.Play()
	w.AdvanceFrames(1000)
	w.AdvanceFrames(1)
	first := p.Done()
	<-first
	w.Speaker("").Take()
	p.Play() // starts over
	if p.Done() == first || p.State() != ggau.Playing {
		t.Fatal("not playing again")
	}
	w.AdvanceFrames(1200)
	same(t, "second time", w.Speaker("").Take(), double(append(in, make([]float32, 200)...)))
	<-p.Done()
	p.Seek(time.Hour) // is the end
	p.Play()
	w.AdvanceFrames(10)
	<-p.Done()
	if p.Err() != nil {
		t.Fatal(p.Err())
	}
}

func TestDoneWaitsUntilHeard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		eng := w.Engine(ggau.Config{})
		defer eng.Close()
		spk := w.Speaker("")
		spk.SetLatency(100*ms, true)
		p := eng.NewPlayer(clip(t, constant(0.1, rate/2), mono).Source())
		p.Play()
		if pos := p.Position(); pos != 0 {
			t.Fatal("position before the start", pos)
		}
		w.Advance(300 * ms)
		if pos := p.Position(); pos != 200*ms {
			t.Fatal("position", pos)
		}
		p.Pause()
		w.Advance(50 * ms)
		if pos := p.Position(); pos != 250*ms {
			t.Fatal("position while the pause is not heard yet", pos)
		}
		w.Advance(200 * ms)
		if pos := p.Position(); pos != 305*ms {
			t.Fatal("position while paused", pos)
		}
		p.Play()
		w.Advance(200 * ms)
		synctest.Wait()
		if isDone(p.Done()) {
			t.Fatal("done before the end was heard")
		}
		w.Advance(95 * ms)
		synctest.Wait()
		if !isDone(p.Done()) {
			t.Fatal("not done after the end was heard")
		}
		spk.SetLatency(0, false)
		p.Play()
		w.Advance(200 * ms)
		if pos := p.Position(); pos != 100*ms {
			t.Fatal("position with unknown latency", pos)
		}
	})
}

func TestResampledPlayer(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	f := ggau.Format{SampleRate: 44100, Channels: 1}
	in := make([]float32, 44100)
	for i := range in {
		in[i] = 0.5 * float32(math.Sin(2*math.Pi*440*float64(i)/44100))
	}
	n := 0
	src := &source{f: f, read: func(_ context.Context, dst []float32) (int, error) {
		k := copy(dst, in[n:])
		n += k
		if k == 0 {
			return 0, io.EOF
		}
		return k, nil
	}}
	p := eng.NewPlayer(src)
	p.Play()
	w.Advance(500 * ms)
	if pos := p.Position(); pos != 500*ms {
		t.Fatal("position", pos)
	}
	w.Advance(600 * ms)
	<-p.Done()
	if pos := p.Position(); pos < 998*ms || pos > 1002*ms {
		t.Fatal("length", pos)
	}
	out := left(w.Speaker("").Take())
	for i := 1000; i < 40000; i++ {
		want := 0.5 * math.Sin(2*math.Pi*440*float64(i)/rate)
		if math.Abs(float64(out[i])-want) > 0.01 {
			t.Fatalf("frame %d is %v, want %v", i, out[i], want)
		}
	}
}

func TestPlayerErrors(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	broken := errors.New("broken")

	left := 700
	p := eng.NewPlayer(&source{f: mono, read: func(_ context.Context, dst []float32) (int, error) {
		n := copy(dst, constant(0.25, left))
		if left -= n; left == 0 {
			return n, broken
		}
		return n, nil
	}})
	if err := p.Seek(0); !errors.Is(err, ggau.ErrNotSeekable) {
		t.Fatal("seek:", err)
	}
	p.Play()
	w.AdvanceFrames(1000)
	<-p.Done()
	if p.Err() != broken {
		t.Fatal("read error:", p.Err())
	}
	same(t, "audio before the error", w.Speaker("").Take(), double(append(constant(0.25, 700), make([]float32, 300)...)))

	s := endless(0.1)
	s.seek = func(int64) error { return broken }
	p = eng.NewPlayer(seekable{s})
	p.Seek(time.Second)
	<-p.Done()
	if !errors.Is(p.Err(), broken) {
		t.Fatal("seek error:", p.Err())
	}

	p = eng.NewPlayer(&source{f: ggau.Format{SampleRate: 48000, Channels: 6}})
	p.Play()
	<-p.Done()
	if !errors.Is(p.Err(), ggau.ErrFormat) {
		t.Fatal("format error:", p.Err())
	}

	p = eng.NewPlayer(&source{f: mono, read: func(_ context.Context, dst []float32) (int, error) { return 0, nil }})
	p.Play()
	w.AdvanceFrames(10)
	<-p.Done()
	if p.Err() != io.ErrNoProgress {
		t.Fatal("no progress:", p.Err())
	}

	p = eng.NewPlayer(&source{f: mono, read: func(_ context.Context, dst []float32) (int, error) { return len(dst) + 1, nil }})
	p.Play()
	w.AdvanceFrames(10)
	<-p.Done()
	if p.Err() == nil {
		t.Fatal("an impossible frame count passed")
	}

	p = eng.NewPlayer(endless(0.1))
	p.Close()
	p.Close()
	<-p.Done()
	if p.Err() != ggau.ErrClosed || p.State() != ggau.Closed || p.Seek(0) != ggau.ErrClosed {
		t.Fatal("closed player:", p.Err(), p.State())
	}
	p.Play()
	p.Pause()
}

func TestCloseFades(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	p := eng.NewPlayer(endless(0.5))
	p.Play()
	w.AdvanceFrames(1000)
	p.Close()
	w.AdvanceFrames(1000)
	out := w.Speaker("").Take()
	smooth(t, out[2:], 0.5/ramp+1e-6)
	if out[len(out)-1] != 0 {
		t.Fatal("still playing")
	}
}

func TestIdleOutputStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		eng := w.Engine(ggau.Config{})
		defer eng.Close()
		spk := w.Speaker("")
		p := eng.NewPlayer(endless(0.1))
		if spk.Opens() != 0 {
			t.Fatal("opened too early")
		}
		p.Play()
		if !spk.Running() {
			t.Fatal("not running")
		}
		w.Advance(5 * time.Second)
		synctest.Wait()
		if !spk.Running() {
			t.Fatal("stopped while playing")
		}
		p.Pause()
		w.Advance(400 * ms)
		synctest.Wait()
		if !spk.Running() {
			t.Fatal("stopped at once")
		}
		w.Advance(200 * ms)
		time.Sleep(50 * ms)
		synctest.Wait()
		if spk.Running() {
			t.Fatal("still running")
		}
		spk.Take()
		p.Play()
		w.AdvanceFrames(1000)
		if out := left(spk.Take()); out[0] == 0 || out[999] != 0.1 {
			t.Fatal("did not resume at once")
		}
		if spk.Opens() != 1 {
			t.Fatal("opened again")
		}
	})
}

func TestBus(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	music := ggau.NewBus("music")
	music.SetVolume(0.5)
	p := eng.NewPlayer(endless(0.4), ggau.OnBus(music))
	q := eng.NewPlayer(endless(0.2), ggau.OnBus(music), ggau.WithVolume(0.5))
	r := eng.NewPlayer(endless(0.1))
	p.Play()
	q.Play()
	r.Play()
	w.AdvanceFrames(1920)
	same(t, "bus", w.Speaker("").Take(), constant(0.35, 2*1920))
	near := func(got, want float32) bool { return math.Abs(float64(got-want)) < 1e-4 }
	if l := music.Level(); !near(l.Peak[0], 0.25) || !near(l.RMS[1], 0.25) {
		t.Fatal("bus level", l)
	}
	if l := eng.Level(); !near(l.Peak[1], 0.35) || !near(l.RMS[0], 0.35) {
		t.Fatal("engine level", l)
	}
	music.FadeTo(0, 480*time.Second/rate)
	w.AdvanceFrames(600)
	want := constant(0.1, 600)
	for i := range 480 {
		want[i] += 0.25 * (1 - float32(i+1)/480)
	}
	same(t, "bus fade", w.Speaker("").Take(), double(want))
	if music.Name() != "music" || music.Volume() != 0 {
		t.Fatal(music.Name(), music.Volume())
	}
}

func TestStuckSourceHoldsNobodyUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		eng := w.AsyncEngine(ggau.Config{})
		src, entered, release := blocked()
		defer release()
		stuck := eng.NewPlayer(src)
		stuck.Play()
		<-entered
		p := eng.NewPlayer(clip(t, constant(0.3, rate/2), mono).Source())
		p.Play()
		synctest.Wait()
		w.Run(700 * ms)
		if !isDone(p.Done()) {
			t.Fatal("the other player was held up")
		}
		begin := time.Now()
		stuck.Close()
		if d := time.Since(begin); d > 200*ms {
			t.Fatal("Close took", d)
		}
		other := eng.NewPlayer(src)
		other.Play()
		synctest.Wait()
		begin = time.Now()
		eng.Close()
		if d := time.Since(begin); d > 300*ms {
			t.Fatal("Engine.Close took", d)
		}
	})
}

// TestLateSource checks that a source which stalls does not click and goes on
// where it was.
func TestLateSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		eng := w.AsyncEngine(ggau.Config{})
		defer eng.Close()
		n := 0
		p := eng.NewPlayer(&source{f: mono, read: func(ctx context.Context, dst []float32) (int, error) {
			if n >= rate/4 && n < rate/4+1024 {
				time.Sleep(time.Second)
			}
			n += len(dst)
			return copy(dst, constant(0.5, len(dst))), nil
		}})
		p.Play()
		synctest.Wait()
		w.Run(2 * time.Second)
		out := w.Speaker("").Take()
		smooth(t, out[2:], 0.5/ramp+1e-6)
		silent := 0
		for _, v := range left(out) {
			if v == 0 {
				silent++
			}
		}
		if d := time.Duration(silent) * time.Second / rate; d < 700*ms || d > 900*ms {
			t.Fatal("silent for", d)
		}
	})
}

func TestLiveReadAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		eng := w.AsyncEngine(ggau.Config{})
		defer eng.Close()
		src := &live{ahead: 20 * ms}
		p := eng.NewPlayer(src)
		p.Play()
		synctest.Wait()
		w.Run(time.Second)
		w.Speaker("").Take()
		w.Run(100 * ms)
		out := left(w.Speaker("").Take())
		last := int64(math.Round(float64(out[len(out)-1]) * (1 << 20)))
		if ahead := src.pos.Load() - last; ahead > 2*960 {
			t.Fatalf("read %d frames ahead", ahead)
		}
		// While paused it is read in real time and what was read is not heard.
		p.Pause()
		w.Run(time.Second)
		p.Play()
		w.Run(100 * ms)
		out = left(w.Speaker("").Take())
		now := int64(math.Round(float64(out[len(out)-1]) * (1 << 20)))
		if d := now - last; d < rate || d > rate*12/10 {
			t.Fatalf("resumed %d frames later", d)
		}
	})
}

func TestDecode(t *testing.T) {
	ctx := context.Background()
	in := count(1, 9000)
	c, err := ggau.Decode(ctx, clip(t, in, stereo).Source())
	if err != nil || c.Format() != stereo || c.Duration() != 4500*time.Second/rate {
		t.Fatal(err, c)
	}
	var got []float32
	buf := make([]float32, 1000)
	src := c.Source()
	for {
		n, err := src.ReadFrames(ctx, buf)
		got = append(got, buf[:2*n]...)
		if err == io.EOF {
			break
		}
	}
	same(t, "decoded", got, in)

	half := ggau.Format{SampleRate: 24000, Channels: 1}
	c, err = ggau.NewClip(constant(0.5, 24000), half)
	if err != nil || c.Duration() < 999*ms || c.Duration() > 1001*ms {
		t.Fatal("resampled clip is", c.Duration(), err)
	}
	broken := errors.New("broken")
	if _, err := ggau.Decode(ctx, &source{f: mono, read: func(context.Context, []float32) (int, error) { return 0, broken }}); !errors.Is(err, broken) {
		t.Fatal(err)
	}
	if _, err := ggau.Decode(ctx, &source{}); !errors.Is(err, ggau.ErrFormat) {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ggau.Decode(canceled, endless(0)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// fixed is a Seeker that cannot seek after all, such as a file in a pipe.
type fixed struct{ seekable }

func (fixed) CanSeek() bool { return false }

func TestCannotSeek(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	p := eng.NewPlayer(fixed{seekable{endless(0.5)}})
	p.Play()
	w.AdvanceFrames(960)
	if err := p.Seek(time.Second); err != ggau.ErrNotSeekable || p.CanSeek() {
		t.Fatal(err, p.CanSeek())
	}
	w.Speaker("").Take()
	w.AdvanceFrames(960)
	same(t, "goes on", w.Speaker("").Take(), constant(0.5, 2*960))
	if p.State() != ggau.Playing || !eng.NewPlayer(clip(t, count(1, 10), mono).Source()).CanSeek() {
		t.Fatal(p.State())
	}
}

// TestEndedPlayersHoldNothing forgets players after they ended, without Close.
func TestEndedPlayersHoldNothing(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.AsyncEngine(ggau.Config{})
	defer eng.Close()
	c := clip(t, count(1, 100), mono)
	var ps []*ggau.Player
	play := func() {
		for _, p := range ps {
			p.Play()
		}
		for _, p := range ps {
			for !isDone(p.Done()) {
				w.Advance(10 * ms)
				time.Sleep(100 * time.Microsecond)
			}
			if p.Err() != nil {
				t.Fatal(p.Err())
			}
		}
	}
	ps = append(ps, eng.NewPlayer(c.Source()))
	play() // the engine's own goroutines run now
	before := runtime.NumGoroutine()
	for range 50 {
		ps = append(ps, eng.NewPlayer(c.Source()))
	}
	for range 3 { // again and again
		play()
	}
	for range 1000 {
		if runtime.NumGoroutine() <= before {
			return
		}
		time.Sleep(ms)
	}
	t.Fatal(runtime.NumGoroutine()-before, "goroutines more")
}

func TestPlayNilAndEnumStrings(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	eng.Play(nil)
	w.AdvanceFrames(480)
	if w.Speaker("").Running() {
		t.Fatal("nil clip started output")
	}
	if s := ggau.PlayerState(99).String(); s == "" {
		t.Fatal("empty PlayerState string")
	}
	if s := ggau.EchoState(99).String(); s == "" {
		t.Fatal("empty EchoState string")
	}
	if s := ggau.DeviceKind(99).String(); s != "DeviceKind(99)" {
		t.Fatalf("unexpected DeviceKind string %q", s)
	}
}

func TestLoopingPlayer(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	in := count(1, 1000)
	c := clip(t, in, mono)
	p := eng.NewPlayer(c.Source(), ggau.WithLoop(true))
	defer p.Close()
	if !p.Loop() {
		t.Fatal("Loop should be true")
	}
	p.Play()
	w.AdvanceFrames(2500)
	want := make([]float32, 0, 2500)
	want = append(want, in...)
	want = append(want, in...)
	want = append(want, in[:500]...)
	same(t, "gapless loop", w.Speaker("").Take(), double(want))
	if pos := p.Position(); pos != time.Duration(500)*time.Second/rate {
		t.Fatalf("wrapped position = %v", pos)
	}
	p.SetLoop(false)
	w.AdvanceFrames(1000)
	<-p.Done()
	if p.Err() != nil || p.State() != ggau.Ended {
		t.Fatalf("end after SetLoop(false): %v %v", p.State(), p.Err())
	}
}

func TestMuteAndEngineMaster(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()

	// Engine Output getter + SetOutput.
	if eng.Output() != "" {
		t.Fatalf("initial Output = %q", eng.Output())
	}
	w.AddSpeaker("usb")
	eng.SetOutput("usb")
	if eng.Output() != "usb" {
		t.Fatalf("Output = %q", eng.Output())
	}
	eng.SetOutput("")

	// Engine master volume and mute.
	eng.SetVolume(0.5)
	if eng.Volume() != 0.5 || eng.Muted() {
		t.Fatalf("engine vol=%v muted=%v", eng.Volume(), eng.Muted())
	}
	bus := ggau.NewBus("sfx")
	p := eng.NewPlayer(endless(0.8), ggau.OnBus(bus), ggau.WithVolume(0.5), ggau.WithMuted(true))
	defer p.Close()
	if p.Volume() != 0.5 || !p.Muted() {
		t.Fatalf("player vol=%v muted=%v", p.Volume(), p.Muted())
	}
	p.Play()
	w.AdvanceFrames(480)
	same(t, "muted player", w.Speaker("").Take(), make([]float32, 2*480))

	p.SetMuted(false)
	w.AdvanceFrames(480)
	out := left(w.Speaker("").Take())
	// After 240-frame ramp: 0.8 * 0.5 (player) * 0.5 (master) = 0.2
	same(t, "unmuted steady", out[ramp:], constant(0.2, 480-ramp))

	bus.SetMuted(true)
	if !bus.Muted() || bus.Volume() != 1 {
		t.Fatalf("bus vol=%v muted=%v", bus.Volume(), bus.Muted())
	}
	w.AdvanceFrames(480)
	same(t, "bus muted steady", left(w.Speaker("").Take())[ramp:], make([]float32, 480-ramp))

	bus.SetMuted(false)
	eng.SetMuted(true)
	w.AdvanceFrames(480)
	same(t, "master muted steady", left(w.Speaker("").Take())[ramp:], make([]float32, 480-ramp))
	if eng.Volume() != 0.5 || !eng.Muted() {
		t.Fatalf("master vol=%v muted=%v", eng.Volume(), eng.Muted())
	}
}

func TestPlayerOnState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		w.AddSpeaker("usb")
		eng := w.AsyncEngine(ggau.Config{Output: "usb"})
		defer eng.Close()

		var states []ggau.PlayerState
		var p *ggau.Player
		p = eng.NewPlayer(clip(t, constant(0.2, rate/5), mono).Source(), ggau.OnState(func(s ggau.PlayerState) {
			_ = p.State() // must not deadlock
			states = append(states, s)
		}))
		p.Play()
		w.Run(50 * ms)
		w.Remove("usb") // forces automatic pause
		w.Run(50 * ms)
		eng.SetOutput("")
		p.Play()
		w.Run(400 * ms)
		p.Close()
		synctest.Wait()

		want := []ggau.PlayerState{ggau.Playing, ggau.Paused, ggau.Playing, ggau.Ended, ggau.Closed}
		if !slices.Equal(states, want) {
			t.Fatalf("states = %v, want %v", states, want)
		}
	})
}

func TestClipReadFramesAt(t *testing.T) {
	in := count(1, 20) // 10 stereo frames
	c := clip(t, in, stereo)
	if c.Frames() != 10 {
		t.Fatalf("Frames = %d", c.Frames())
	}
	dst := make([]float32, 7) // odd length -> truncates to 3 stereo frames
	if n := c.ReadFramesAt(dst, 4); n != 3 {
		t.Fatalf("ReadFramesAt = %d", n)
	}
	same(t, "ReadFramesAt", dst[:6], in[8:14])
	if n := c.ReadFramesAt(dst, -1); n != 0 {
		t.Fatalf("negative frame returned %d", n)
	}
	if n := c.ReadFramesAt(dst, 10); n != 0 {
		t.Fatalf("past end returned %d", n)
	}
}
