package ggau_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/ggautest"
)

var errBroken = errors.New("broken")

func TestDevices(t *testing.T) {
	w := ggautest.NewWorld()
	w.AddMicrophone("usb")
	log := newEventLog()
	eng := log.of(w.Engine(ggau.Config{}))
	defer eng.Close()
	list, err := eng.Devices(context.Background(), ggau.Input)
	ds := list.Devices
	if err != nil || len(ds) != 2 || !ds[0].Default || ds[1].Default || ds[1].ID != "usb" || ds[1].Kind != ggau.Input {
		t.Fatal(list, err)
	}
	if def, ok := list.Default(); !ok || def.ID != ds[0].ID {
		t.Fatal(def, ok)
	}
	w.SetDefault("usb")
	if e, ok := (<-log).(ggau.DevicesChanged); !ok {
		t.Fatal(e)
	}
	if w.Microphone("").Opens() != 0 {
		t.Fatal("listing opened a microphone")
	}
}

// TestPlaybackMoves loses the device in different ways. Playback pauses
// meanwhile, so nothing of the file is skipped.
func TestPlaybackMoves(t *testing.T) {
	for name, c := range map[string]struct {
		quiet bool
		move  func(w *ggautest.World)
		event bool // an error is reported first
		to    string
	}{
		"default changed":            {false, func(w *ggautest.World) { w.SetDefault("b") }, false, "b"},
		"default changed, unwatched": {true, func(w *ggautest.World) { w.SetDefault("b") }, false, "b"},
		"removed":                    {false, func(w *ggautest.World) { w.Remove("speaker") }, true, "b"},
		"broken":                     {false, func(w *ggautest.World) { w.Break("speaker", errBroken) }, true, "speaker"},
	} {
		t.Run(name, func(t *testing.T) {
			w := ggautest.NewWorld()
			w.SetNotify(!c.quiet)
			w.AddSpeaker("b")
			log := newEventLog()
			eng := log.of(w.Engine(ggau.Config{}))
			defer eng.Close()
			in := count(1, 20000)
			p := eng.NewPlayer(clip(t, in, mono).Source())
			p.Play()
			w.AdvanceFrames(1000)
			w.Speaker("b").Take()
			same(t, "before", w.Speaker("speaker").Take(), double(in[:1000]))
			c.move(w)
			if c.event {
				if e := want[ggau.StreamError](t, log); !e.Retrying || e.Origin != eng {
					t.Fatalf("%+v", e)
				}
			}
			if e := want[ggau.StreamReopened](t, log); e.Origin != eng {
				t.Fatalf("%+v", e)
			}
			if !w.Speaker(c.to).Running() {
				t.Fatal("not running on", c.to)
			}
			w.AdvanceFrames(1000)
			next := append([]float32(nil), in[1000:2000]...)
			for i := range ramp {
				next[i] *= float32(i+1) / ramp
			}
			same(t, "after", w.Speaker(c.to).Take(), double(next))
			opens := 1
			if c.to == "speaker" {
				opens = 2
			}
			if n := w.Speaker(c.to).Opens(); n != opens {
				t.Fatalf("opened %d times", n)
			}
		})
	}
}

// TestPlaybackFollows leaves a stream alone that the system moved.
func TestPlaybackFollows(t *testing.T) {
	w := ggautest.NewWorld()
	w.SetFollow(true)
	w.AddSpeaker("b")
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	in := count(1, 20000)
	p := eng.NewPlayer(clip(t, in, mono).Source())
	p.Play()
	w.AdvanceFrames(1000)
	w.Speaker("b").Take()
	w.SetDefault("b")
	w.AdvanceFrames(1000)
	same(t, "after", w.Speaker("b").Take(), double(in[1000:2000]))
	if n := w.Speaker("b").Opens(); n != 0 {
		t.Fatalf("opened %d times", n)
	}
}

func TestNamedOutputVanishes(t *testing.T) {
	w := ggautest.NewWorld()
	w.AddSpeaker("usb")
	log := newEventLog()
	eng := log.of(w.Engine(ggau.Config{Output: "usb"}))
	defer eng.Close()
	in := count(1, 20000)
	p := eng.NewPlayer(clip(t, in, mono).Source())
	p.Play()
	w.SetDefault("speaker") // does not matter
	w.AdvanceFrames(1000)
	w.Remove("usb")
	if e := want[ggau.DeviceLost](t, log); e.Device != "usb" || !errors.Is(e.Err, ggau.ErrNoDevice) {
		t.Fatalf("%+v", e)
	}
	if p.State() != ggau.Paused || w.Speaker("").Running() {
		t.Fatal("still playing")
	}
	p.Play()
	want[ggau.DeviceLost](t, log)
	eng.SetOutput("")
	w.Speaker("").Take()
	p.Play()
	w.AdvanceFrames(1000)
	out := left(w.Speaker("").Take())
	same(t, "resumed", out[ramp:], in[1000+ramp:2000])
}

func TestSetOutput(t *testing.T) {
	w := ggautest.NewWorld()
	w.AddSpeaker("usb")
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	p := eng.NewPlayer(endless(0.5))
	p.Play()
	w.AdvanceFrames(480)
	eng.SetOutput("usb")
	if w.Speaker("speaker").Running() || !w.Speaker("usb").Running() {
		t.Fatal("did not move")
	}
	w.SetDefault("speaker")
	if !w.Speaker("usb").Running() || w.Speaker("usb").Opens() != 1 {
		t.Fatal("moved again")
	}
}

func TestIdleOutputNoticesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		w.AddSpeaker("usb")
		log := newEventLog()
		eng := log.of(w.Engine(ggau.Config{Output: "usb"}))
		defer eng.Close()
		eng.Play(clip(t, constant(0.5, 100), mono))
		w.Run(time.Second)
		synctest.Wait()
		w.Break("usb", errBroken)
		w.Remove("usb")
		synctest.Wait()
		if _, ok := (<-log).(ggau.DevicesChanged); !ok || len(log) != 0 {
			t.Fatal("told of a loss that did not matter")
		}
		eng.Play(clip(t, constant(0.5, 100), mono))
		if e := want[ggau.DeviceLost](t, log); e.Device != "usb" {
			t.Fatalf("%+v", e)
		}
	})
}

func TestOutputCannotOpen(t *testing.T) {
	w := ggautest.NewWorld()
	w.FailOpens(ggau.ErrUnsupported)
	log := newEventLog()
	eng := log.of(w.Engine(ggau.Config{}))
	defer eng.Close()
	c := clip(t, constant(0.5, 5000), mono)
	eng.Play(c)
	if e := want[ggau.StreamError](t, log); e.Retrying || !errors.Is(e.Err, ggau.ErrUnsupported) {
		t.Fatalf("%+v", e)
	}
	w.AdvanceFrames(1000)
	eng.Play(c)
	w.AdvanceFrames(100)
	same(t, "second clip only", w.Speaker("").Take(), append(make([]float32, 2000), constant(0.5, 200)...))
}

func TestBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		log := newEventLog()
		eng := log.of(w.AsyncEngine(ggau.Config{}))
		defer eng.Close()
		w.FailOpens(ggau.ErrBusy, ggau.ErrBusy, ggau.ErrBusy, errBroken)
		begin := time.Now()
		p := eng.NewPlayer(endless(0.5))
		p.Play()
		if e := want[ggau.StreamError](t, log); !e.Retrying || !errors.Is(e.Err, ggau.ErrBusy) {
			t.Fatalf("%+v", e)
		}
		if e := want[ggau.StreamError](t, log); e.Err != errBroken { // not ErrBusy again
			t.Fatalf("%+v", e)
		}
		want[ggau.StreamReopened](t, log)
		if d := time.Since(begin); d != 700*ms { // 0+100+200+400
			t.Fatal("took", d)
		}
		// With no device at all it waits for one.
		w.Remove("speaker")
		want[ggau.StreamError](t, log) // it broke
		want[ggau.StreamError](t, log) // and there is no other
		time.Sleep(20 * time.Second)
		w.AddSpeaker("new")
		begin = time.Now()
		want[ggau.StreamReopened](t, log)
		if d := time.Since(begin); d > 0 {
			t.Fatal("noticed after", d)
		}
	})
}

func TestCloseWhileOpening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		release := w.HoldOpens()
		defer release()
		eng := w.AsyncEngine(ggau.Config{})
		p := eng.NewPlayer(endless(0.5))
		p.Play()
		synctest.Wait()

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		s := &sink{}
		if _, err := eng.Record(ctx, s, ggau.RecordConfig{}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if _, err := eng.OpenSession(ctx, ggau.SessionConfig{}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if s.closed() != 1 || s.starts != 0 {
			t.Fatalf("sink was started %d and closed %d times", s.starts, s.closed())
		}
		begin := time.Now()
		eng.Close()
		if d := time.Since(begin); d != 0 {
			t.Fatal("Close took", d)
		}
		if w.Microphone("").Opens() != 0 {
			t.Fatal("opened a microphone")
		}
	})
}

func TestEventsInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		var got []string
		eng := w.AsyncEngine(ggau.Config{})
		eng.Subscribe(func(e ggau.Event) {
			switch e := e.(type) {
			case ggau.StreamError:
				got = append(got, e.Err.Error())
				time.Sleep(time.Second) // slow handlers hold nothing up
			case ggau.StreamReopened:
				got = append(got, "reopened")
				if len(got) == 6 {
					eng.Close() // allowed in here
				}
			}
		})
		p := eng.NewPlayer(endless(0.5))
		p.Play()
		synctest.Wait()
		for _, s := range []string{"1", "2", "3"} {
			w.Break("speaker", errors.New(s))
			w.Run(time.Second)
			if out := w.Speaker("").Take(); out[len(out)-1] != 0.5 {
				t.Fatal("not playing after", s)
			}
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if len(got) != 6 || got[0] != "1" || got[1] != "reopened" || got[4] != "3" {
			t.Fatal(got)
		}
	})
}

// TestLiveDropsWhatPiledUp checks that a call's audio stays current when the
// device was away.
func TestLiveDropsWhatPiledUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		log := newEventLog()
		eng := log.of(w.AsyncEngine(ggau.Config{}))
		defer eng.Close()
		src := &live{ahead: 20 * ms}
		p := eng.NewPlayer(src)
		p.Play()
		synctest.Wait()
		w.Run(time.Second)
		w.Remove("speaker")
		time.Sleep(3 * time.Second)
		w.AddSpeaker("new")
		synctest.Wait()
		w.Run(100 * ms)
		out := left(w.Speaker("").Take())
		if pos := out[len(out)-1] * (1 << 20) / rate; pos < 4 || pos > 4.2 {
			t.Fatalf("plays second %v of the source", pos)
		}
	})
}

func TestClosedEngine(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	p := eng.NewPlayer(endless(0.5))
	eng.Close()
	eng.Close()
	p.Play()
	<-p.Done()
	if p.Err() != ggau.ErrClosed {
		t.Fatal(p.Err())
	}
	eng.Play(clip(t, constant(1, 10), mono))
	eng.SetOutput("x")
	s := &sink{}
	if _, err := eng.Record(context.Background(), s, ggau.RecordConfig{}); !errors.Is(err, ggau.ErrClosed) || s.closes != 1 {
		t.Fatal(err, s.closes)
	}
	if _, err := eng.OpenSession(context.Background(), ggau.SessionConfig{}); !errors.Is(err, ggau.ErrClosed) {
		t.Fatal(err)
	}
}

func TestSubscribe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		eng := w.AsyncEngine(ggau.Config{})
		var a, b int
		var cancelA func()
		cancelA = eng.Subscribe(func(ggau.Event) {
			a++
			cancelA() // allowed in here
		})
		hold := make(chan struct{})
		eng.Subscribe(func(ggau.Event) { <-hold }) // holds up nobody else
		cancelB := eng.Subscribe(func(ggau.Event) { b++ })
		eng.Devices(ctx, ggau.Output)
		for i, name := range []string{"x", "y", "z"} {
			if i == 2 {
				cancelB()
				cancelB()
			}
			w.AddSpeaker(name)
			time.Sleep(time.Second)
			synctest.Wait()
		}
		if a != 1 || b != 2 {
			t.Fatal(a, b)
		}
		eng.Close()
		eng.Subscribe(func(ggau.Event) { t.Error("event after Close") })()
		close(hold)
	})
}

func TestOnEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		w.AddSpeaker("usb")
		eng := w.AsyncEngine(ggau.Config{Output: "usb"})
		defer eng.Close()

		var lost []ggau.DeviceLost
		cancelLost := ggau.On(eng, func(e ggau.DeviceLost) { lost = append(lost, e) })
		defer cancelLost()

		var changes int
		cancelChanges := ggau.On(eng, func(ggau.DevicesChanged) { changes++ })
		defer cancelChanges()

		// Nil handlers must be safe no-ops.
		ggau.On[ggau.DevicesChanged](eng, nil)()
		eng.Subscribe(nil)()

		p := eng.NewPlayer(endless(0.2))
		p.Play()
		w.Run(50 * ms)
		w.AddSpeaker("extra")
		w.Run(50 * ms)
		synctest.Wait()
		if len(lost) != 0 || changes == 0 {
			t.Fatalf("lost=%d changes=%d", len(lost), changes)
		}

		w.Remove("usb")
		w.Run(50 * ms)
		synctest.Wait()
		if len(lost) != 1 || lost[0].Device != "usb" || lost[0].Origin != eng {
			t.Fatalf("unexpected lost: %+v", lost)
		}
	})
}

func TestFormatHelpers(t *testing.T) {
	f := ggau.Format{SampleRate: 44100, Channels: 2}
	if !f.Valid() {
		t.Fatal("valid format reported invalid")
	}
	if got := f.Frames(time.Second); got != 44100 {
		t.Fatalf("Frames(1s) = %d", got)
	}
	if got := f.Frames(-500 * ms); got != -22050 {
		t.Fatalf("Frames(-500ms) = %d", got)
	}
	if got := f.Duration(22050); got != 500*ms {
		t.Fatalf("Duration(22050) = %v", got)
	}
	var zero ggau.Format
	if zero.Valid() || zero.Frames(time.Second) != 0 || zero.Duration(100) != 0 {
		t.Fatalf("zero format unexpected: %v %d %v", zero.Valid(), zero.Frames(time.Second), zero.Duration(100))
	}
}

func TestBlockedOutputAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		w.FailOpens(ggau.ErrBlocked)
		eng := w.AsyncEngine(ggau.Config{})
		defer eng.Close()

		var errs []ggau.StreamError
		cancel := ggau.On(eng, func(e ggau.StreamError) { errs = append(errs, e) })
		defer cancel()

		p := eng.NewPlayer(endless(0.5))
		defer p.Close()
		p.Play()
		w.Run(50 * ms)
		synctest.Wait()

		if len(errs) != 1 || !errors.Is(errs[0].Err, ggau.ErrBlocked) || errs[0].Retrying || errs[0].Origin != eng {
			t.Fatalf("unexpected StreamError: %+v", errs)
		}
		if p.State() != ggau.Paused {
			t.Fatalf("expected player paused when blocked, got %v", p.State())
		}

		// User interaction unblocks playback: calling Play again succeeds.
		p.Play()
		w.Run(100 * ms)
		synctest.Wait()
		if p.State() != ggau.Playing {
			t.Fatalf("expected player playing after retry, got %v", p.State())
		}
		heard := w.Speaker("").Take()
		if len(heard) == 0 || heard[len(heard)-1] != 0.5 {
			t.Fatalf("expected audible output after unblock, last=%v", heard)
		}
	})
}
