package voice_test

import (
	"bytes"
	"context"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/ggau"
	"github.com/ironpark/ggau/ggautest"
	"github.com/ironpark/ggau/voice"
)

// call sends what a hears to b, delayed by the network.
func call(t *testing.T, a, b *ggau.Session, delay time.Duration) *voice.Receiver {
	t.Helper()
	far := voice.NewReceiver(voice.ReceiverConfig{})
	send := voice.NewSender(voice.SenderConfig{}, func(p voice.Packet) {
		p.Payload = bytes.Clone(p.Payload)
		time.AfterFunc(delay, func() { far.Push(p, time.Now()) })
	})
	b.NewPlayer(far).Play()
	if _, err := a.Record(t.Context(), send); err != nil {
		t.Fatal(err)
	}
	return far
}

func tone(hz float64, n int) []float32 {
	s := make([]float32, n)
	for i := range s {
		s[i] = float32(0.3 * math.Sin(2*math.Pi*hz*float64(i)/ggautest.Rate))
	}
	return s
}

// level is the amplitude of hz in the left channel of s.
func level(s []float32, hz float64) float64 {
	var re, im float64
	for i := 0; i < len(s); i += 2 {
		sin, cos := math.Sincos(2 * math.Pi * hz * float64(i/2) / ggautest.Rate)
		re += float64(s[i]) * cos
		im += float64(s[i]) * sin
	}
	return 2 * math.Hypot(re, im) / float64(len(s)/2)
}

// TestCall holds a call between two virtual computers, through the engine and
// Opus, and loses the devices of one of them halfway.
func TestCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wa, wb := ggautest.NewWorld(), ggautest.NewWorld()
		open := func(w *ggautest.World) *ggau.Session {
			e := w.AsyncEngine(ggau.Config{})
			t.Cleanup(func() { e.Close() })
			s, err := e.OpenSession(context.Background(), ggau.SessionConfig{Echo: ggau.EchoRequired})
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		a, b := open(wa), open(wb)
		toB, toA := call(t, a, b, 40*time.Millisecond), call(t, b, a, 40*time.Millisecond)
		run := func(d time.Duration) {
			for ; d > 0; d -= 10 * time.Millisecond {
				go wa.Run(10 * time.Millisecond)
				wb.Run(10 * time.Millisecond)
				synctest.Wait()
			}
		}
		hear := func(when string) {
			t.Helper()
			wa.Microphone("").Feed(tone(400, 2*ggautest.Rate))
			wb.Microphone("").Feed(tone(700, 2*ggautest.Rate))
			run(time.Second)
			wa.Speaker("").Take()
			wb.Speaker("").Take()
			run(500 * time.Millisecond)
			atA, atB := wa.Speaker("").Take(), wb.Speaker("").Take()
			if l, own := level(atB, 400), level(atB, 700); l < 0.27 || l > 0.33 || own > 0.01 {
				t.Errorf("%s: b hears a at %.3f, itself at %.3f", when, l, own)
			}
			if l, own := level(atA, 700), level(atA, 400); l < 0.27 || l > 0.33 || own > 0.01 {
				t.Errorf("%s: a hears b at %.3f, itself at %.3f", when, l, own)
			}
			run(time.Second)
		}
		hear("at first")
		wa.Break("speaker", ggau.ErrBusy)
		run(time.Second)
		hear("after a was cut off")
		for name, r := range map[string]*voice.Receiver{"a to b": toB, "b to a": toA} {
			if st := r.Stats(); st.Received == 0 || st.Lost != 0 || st.Late > 2 {
				t.Errorf("%s: %+v", name, st)
			}
		}
		for name, s := range map[string]*ggau.Session{"a": a, "b": b} {
			t.Logf("%s: %+v", name, s.Stats())
		}
	})
}

// tally counts what a microphone delivers and keeps none of it.
type tally struct{ frames, gaps, blocks atomic.Int64 }

func (*tally) Start(ggau.Format) error { return nil }
func (c *tally) Close() error          { return nil }
func (c *tally) WriteBlock(b ggau.Block) error {
	c.blocks.Add(1)
	c.frames.Add(int64(len(b.Samples)))
	c.gaps.Add(b.Gap)
	return nil
}

// TestSystemCall records for two seconds and then calls itself for four, with
// the speaker muted: GGAU_DEVICE_TEST=1 GGAU_MIC_TEST=1. It keeps no audio.
func TestSystemCall(t *testing.T) {
	if os.Getenv("GGAU_DEVICE_TEST") == "" || os.Getenv("GGAU_MIC_TEST") == "" {
		t.Skip("set GGAU_DEVICE_TEST=1 and GGAU_MIC_TEST=1 to use the real microphone")
	}
	ctx := context.Background()
	eng := ggau.New(ggau.Config{})
	eng.Subscribe(func(e ggau.Event) { t.Logf("event %T %+v", e, e) })
	defer eng.Close()

	var c tally
	begin := time.Now()
	rec, err := eng.Record(ctx, &c, ggau.RecordConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("recording after %v", time.Since(begin).Round(time.Millisecond))
	time.Sleep(2 * time.Second)
	t.Logf("level %+v", rec.Level())
	st, err := rec.Stop()
	t.Logf("recorded %+v, err %v; sink got %d frames in %d blocks", st, err, c.frames.Load(), c.blocks.Load())
	if err != nil || st.Frames < 80000 || len(st.Gaps) != 0 {
		t.Error("bad recording")
	}

	begin = time.Now()
	s, err := eng.OpenSession(ctx, ggau.SessionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	t.Logf("session after %v, echo cancellation %v", time.Since(begin).Round(time.Millisecond), s.Echo())
	far := voice.NewReceiver(voice.ReceiverConfig{})
	p := s.NewPlayer(far)
	p.SetVolume(0)
	p.Play()
	if _, err := s.Record(ctx, voice.NewSender(voice.SenderConfig{}, func(p voice.Packet) {
		p.Payload = bytes.Clone(p.Payload)
		far.Push(p, time.Now())
	})); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		time.Sleep(time.Second)
		t.Logf("in %+v session %+v voice %+v", s.InputLevel(), s.Stats(), far.Stats())
	}
	if v := far.Stats(); v.Received < 150 || v.Lost > 0 {
		t.Error("bad call")
	}
}

// packets encodes a tone of the given length.
func packets(t *testing.T, seconds int) (ps []voice.Packet) {
	t.Helper()
	s := voice.NewSender(voice.SenderConfig{}, func(p voice.Packet) {
		p.Payload = bytes.Clone(p.Payload)
		ps = append(ps, p)
	})
	if err := s.Start(ggau.Format{SampleRate: ggautest.Rate, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteBlock(ggau.Block{Samples: tone(400, seconds*ggautest.Rate)}); err != nil {
		t.Fatal(err)
	}
	return ps
}

// TestHostilePeer checks that a volume holds against packets made to be loud.
func TestHostilePeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		e := w.AsyncEngine(ggau.Config{})
		defer e.Close()
		s, err := e.OpenSession(context.Background(), ggau.SessionConfig{})
		if err != nil {
			t.Fatal(err)
		}
		far := voice.NewReceiver(voice.ReceiverConfig{})
		p := s.NewPlayer(far)
		p.SetVolume(0.01)
		p.Play()
		rng := rand.New(rand.NewPCG(1, 1))
		for k := range 200 {
			b := make([]byte, 80)
			for i := range b {
				b[i] = byte(rng.Uint32())
			}
			b[0] = 0xf8
			far.Push(voice.Packet{Sequence: uint16(k), Timestamp: uint32(k * 960), Payload: b}, time.Now())
			w.Run(20 * time.Millisecond)
			synctest.Wait()
		}
		var most float32
		for _, v := range w.Speaker("").Take() {
			most = max(most, v, -v)
		}
		if most > 0.015 || most == 0 {
			t.Errorf("peak %v at a volume of 0.01", most)
		}
	})
}

// TestHold closes the player while the talker pauses and opens it later, as an
// app does for a call on hold.
func TestHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		e := w.AsyncEngine(ggau.Config{})
		defer e.Close()
		s, err := e.OpenSession(context.Background(), ggau.SessionConfig{})
		if err != nil {
			t.Fatal(err)
		}
		far := voice.NewReceiver(voice.ReceiverConfig{})
		ps := packets(t, 9)
		seq, k := ps[0].Sequence, 0
		run := func(n int, talk bool) {
			for range n {
				if talk {
					p := ps[k]
					p.Sequence = seq
					seq++
					far.Push(p, time.Now())
				}
				k++
				w.Run(20 * time.Millisecond)
				synctest.Wait()
			}
		}
		p := s.NewPlayer(far)
		p.Play()
		run(100, true)
		run(50, false)
		p.Close()
		run(100, false)
		s.NewPlayer(far).Play()
		w.Speaker("").Take()
		run(50, true)
		out := w.Speaker("").Take()
		first := slices.IndexFunc(out, func(v float32) bool { return v > 0.1 })
		if at := time.Duration(first/2) * time.Second / ggautest.Rate; first < 0 || at > 200*time.Millisecond {
			t.Errorf("speech heard after %v; %+v", at, far.Stats())
		}
	})
}
