package ggau_test

import (
	"context"
	"errors"
	"math"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/ggau"
	"github.com/ironpark/ggau/ggautest"
)

func session(t *testing.T, eng *ggau.Engine, c ggau.SessionConfig) *ggau.Session {
	t.Helper()
	c.KeepProcs = true
	s, err := eng.OpenSession(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSessionIsExact(t *testing.T) {
	w := ggautest.NewWorld()
	w.SetBlocks(480, 1023, 64)
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	call := session(t, eng, ggau.SessionConfig{})
	a, b := &sink{}, &sink{}
	if err := call.Capture(a); err != nil {
		t.Fatal(err)
	}
	in := count(1, 20000)
	w.Microphone("").Feed(in)
	p := call.NewPlayer(clip(t, in, mono).Source())
	p.Play()
	w.AdvanceFrames(5000)
	if err := call.Capture(b); err != nil {
		t.Fatal(err)
	}
	w.AdvanceFrames(5000)
	same(t, "speaker", w.Speaker("").Take(), double(in[:10000]))
	if l := call.OutputLevel(); l.Peak[0] == 0 {
		t.Fatal("output level", l)
	}
	call.Close()
	call.Close()
	same(t, "first sink", a.samples, in[:10000])
	same(t, "second sink", b.samples, in[5000:10000])
	if b.blocks[0].Frame != 0 || a.closes != 1 || b.closes != 1 || a.format != mono {
		t.Fatal("sinks", b.blocks[0].Frame, a.closes, b.closes, a.format)
	}
	<-p.Done()
	if p.Err() != ggau.ErrClosed || w.Speaker("").Running() || w.Microphone("").Running() {
		t.Fatal("still open")
	}
	late := &sink{}
	if err := call.Capture(late); !errors.Is(err, ggau.ErrClosed) || late.closes != 1 {
		t.Fatal(err, late.closes)
	}
}

func TestMute(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	call := session(t, eng, ggau.SessionConfig{})
	s := &sink{}
	call.Capture(s)
	w.Microphone("").Feed(constant(0.5, 10000))
	w.SetBlocks(1200)
	w.AdvanceFrames(1200)
	call.SetMuted(true)
	w.AdvanceFrames(1200)
	if l := call.InputLevel(); l.Peak[0] != 0.5 || !call.Muted() {
		t.Fatal("input level", l)
	}
	w.Microphone("").Lose(100)
	w.AdvanceFrames(1300)
	call.SetMuted(false)
	w.AdvanceFrames(1200)
	want := constant(0.5, 4800)
	clear(want[1200:3600])
	for i := range ramp {
		want[1200+i] = 0.5 * float32(ramp-1-i) / ramp
		want[3600+i] = 0.5 * float32(i+1) / ramp
	}
	same(t, "muted", s.samples, want)
	if gaps, _ := s.timeline(t); len(gaps) != 1 || gaps[0].Frames != 100 {
		t.Fatal(gaps)
	}
	if call.Stats().Lost != 100*time.Second/rate {
		t.Fatal(call.Stats())
	}
}

func TestEcho(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		log := newEventLog()
		eng := w.Engine(ggau.Config{OnEvent: log.add})
		defer eng.Close()
		off := session(t, eng, ggau.SessionConfig{Echo: ggau.EchoOff})
		if off.Echo() != ggau.EchoDisabled {
			t.Fatal(off.Echo())
		}
		off.Close()
		call := session(t, eng, ggau.SessionConfig{})
		if call.Echo() != ggau.EchoOn {
			t.Fatal(call.Echo())
		}
		w.SetEcho(ggau.EchoUnavailable)
		time.Sleep(2 * time.Second)
		if e := want[ggau.EchoChanged](t, log); e.Session != call || e.State != ggau.EchoUnavailable {
			t.Fatalf("%+v", e)
		}
		if _, err := eng.OpenSession(ctx, ggau.SessionConfig{Echo: ggau.EchoRequired, KeepProcs: true}); !errors.Is(err, ggau.ErrUnsupported) {
			t.Fatal(err)
		}
		// A session that needs echo cancellation ends when a new device has none.
		w.SetEcho(ggau.EchoOn)
		strict := session(t, eng, ggau.SessionConfig{Echo: ggau.EchoRequired})
		call.Close()
		w.SetEcho(ggau.EchoUnavailable)
		w.Break("speaker", errBroken)
		for {
			e := log.next(t)
			if e, ok := e.(ggau.StreamError); ok && !e.Retrying {
				if !errors.Is(e.Err, ggau.ErrUnsupported) || e.Origin != any(strict) {
					t.Fatalf("%+v", e)
				}
				break
			}
		}
		if w.Microphone("").Running() {
			t.Fatal("still listening")
		}
	})
}

func TestSessionReopens(t *testing.T) {
	w := ggautest.NewWorld()
	w.AddSpeaker("b")
	log := newEventLog()
	eng := w.Engine(ggau.Config{OnEvent: log.add})
	defer eng.Close()
	call := session(t, eng, ggau.SessionConfig{})
	s := &sink{}
	call.Capture(s)
	in := count(1, 20000)
	p := call.NewPlayer(clip(t, in, mono).Source())
	p.Play()
	w.AdvanceFrames(960)
	w.Remove("speaker")
	want[ggau.StreamError](t, log)
	if e := want[ggau.StreamReopened](t, log); e.Origin != any(call) {
		t.Fatalf("%+v", e)
	}
	w.Speaker("").Take()
	w.AdvanceFrames(960)
	same(t, "after", left(w.Speaker("").Take())[ramp:], in[960+ramp:1920])
	if call.Stats().Reopened != 1 {
		t.Fatal(call.Stats())
	}
	call.Close()
	if last := s.blocks[len(s.blocks)-1]; last.Epoch != 1 || last.Gap != 0 || last.Frame != 1440 {
		t.Fatalf("last block %d, gap %d, epoch %d", last.Frame, last.Gap, last.Epoch)
	}

	named := session(t, eng, ggau.SessionConfig{Input: "microphone"})
	w.Remove("microphone")
	if e := want[ggau.DeviceLost](t, log); e.Origin != any(named) || e.Device != "microphone" {
		t.Fatalf("%+v", e)
	}
	if w.Speaker("").Running() {
		t.Fatal("still running")
	}
}

func TestSessionSinks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		log := newEventLog()
		eng := w.AsyncEngine(ggau.Config{OnEvent: log.add})
		defer eng.Close()
		call := session(t, eng, ggau.SessionConfig{})
		if err := call.Capture(&sink{starting: func() error { return errBroken }}); !errors.Is(err, errBroken) {
			t.Fatal(err)
		}
		bad := &sink{before: func(b ggau.Block) error { return errBroken }}
		free := make(chan struct{})
		stuck := &sink{before: func(b ggau.Block) error { <-free; return nil }}
		good := &sink{}
		for _, s := range []*sink{bad, stuck, good} {
			if err := call.Capture(s); err != nil {
				t.Fatal(err)
			}
		}
		w.Run(3 * time.Second)
		if e := want[ggau.SinkFailed](t, log); e.Origin != any(call) || e.Sink != ggau.Sink(bad) {
			t.Fatalf("%+v", e)
		}
		begin := time.Now()
		call.Close()
		if d := time.Since(begin); d > 200*ms {
			t.Fatal("Close took", d)
		}
		if gaps, n := good.timeline(t); len(gaps) != 0 || n != 3*rate {
			t.Fatal("good sink got", n, gaps)
		}
		close(free)
		synctest.Wait()
		if bad.closes != 1 || stuck.closes != 1 || good.closes != 1 {
			t.Fatal(bad.closes, stuck.closes, good.closes)
		}
	})
}

// TestSessionMixer runs the real mixer goroutine in virtual time: no dropouts,
// little buffering, and it recovers from a hold-up.
func TestSessionMixer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		eng := w.AsyncEngine(ggau.Config{})
		defer eng.Close()
		call := session(t, eng, ggau.SessionConfig{})
		src := &live{ahead: 20 * ms}
		p := call.NewPlayer(src)
		p.Play()
		synctest.Wait()
		w.Run(200 * ms)
		w.Speaker("").Take()
		w.Run(2 * time.Second)
		out := left(w.Speaker("").Take())
		for i := 1; i < len(out); i++ {
			if d := (out[i] - out[i-1]) * (1 << 20); math.Abs(float64(d-1)) > 0.01 {
				t.Fatalf("frame %d is followed by %v", i, d)
			}
		}
		s := call.Stats()
		if s.Underruns != 0 || s.Silence != 0 || s.Buffer != 20*ms {
			t.Fatalf("%+v", s)
		}
		if ahead := float32(src.pos.Load()) - out[len(out)-1]*(1<<20); ahead > 2*960+480 {
			t.Fatalf("%v frames behind the source", ahead)
		}

		// The mixer sleeps through 60 ms of callbacks, twice.
		for range 2 {
			w.Advance(60 * ms)
			w.Run(100 * ms)
		}
		s = call.Stats()
		if s.Underruns < 2 || s.Silence < 40*ms || s.Buffer <= 20*ms || s.Buffer > 100*ms {
			t.Fatalf("%+v", s)
		}
		w.Speaker("").Take()
		w.Run(60 * time.Second)
		if after := call.Stats(); after.Underruns != s.Underruns || after.Buffer != 20*ms {
			t.Fatalf("%+v", after)
		}
	})
}

func TestStuckSourceInSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		eng := w.AsyncEngine(ggau.Config{})
		defer eng.Close()
		call := session(t, eng, ggau.SessionConfig{})
		src, entered, release := blocked()
		defer release()
		call.NewPlayer(src).Play()
		<-entered
		// This one stalls after it was heard.
		n := 0
		gone, _, let := blocked()
		defer let()
		call.NewPlayer(&source{f: mono, read: func(c context.Context, dst []float32) (int, error) {
			if n += len(dst); n > rate {
				return gone.read(c, dst)
			}
			return len(dst), nil
		}}).Play()
		p := call.NewPlayer(endless(0.5))
		p.Play()
		synctest.Wait()
		w.Run(100 * ms)
		w.Speaker("").Take()
		w.Run(2 * time.Second)
		if out := w.Speaker("").Take(); slices.Min(out) != 0.5 || call.Stats().Underruns != 0 {
			t.Fatal("dropouts:", slices.Min(out), call.Stats())
		}
		begin := time.Now()
		call.Close()
		if d := time.Since(begin); d > 200*ms {
			t.Fatal("Close took", d)
		}
	})
}

func TestSessionRaisesProcs(t *testing.T) {
	before := runtime.GOMAXPROCS(0)
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	open := func() *ggau.Session {
		s, err := eng.OpenSession(ctx, ggau.SessionConfig{})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, b := open(), open()
	if n := runtime.GOMAXPROCS(0); n != before+2 {
		t.Fatal("two sessions:", n)
	}
	a.Close()
	if n := runtime.GOMAXPROCS(0); n != before+2 {
		t.Fatal("one session:", n)
	}
	b.Close()
	if n := runtime.GOMAXPROCS(0); n != before {
		t.Fatal("no session:", n)
	}
	w.FailOpens(errBroken)
	if _, err := eng.OpenSession(ctx, ggau.SessionConfig{}); !errors.Is(err, errBroken) || runtime.GOMAXPROCS(0) != before {
		t.Fatal(err, runtime.GOMAXPROCS(0))
	}
	s := session(t, eng, ggau.SessionConfig{}) // KeepProcs
	defer s.Close()
	if n := runtime.GOMAXPROCS(0); n != before {
		t.Fatal("KeepProcs:", n)
	}
}
