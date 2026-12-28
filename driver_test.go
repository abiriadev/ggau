package ggau_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/ggau"
	"github.com/ironpark/ggau/ggautest"
	"github.com/ironpark/ggau/internal/bridge"
	"github.com/ironpark/ggau/internal/driver"
)

// shim changes what a World's driver does. Fields that are nil change nothing.
type shim struct {
	driver.Backend
	devices func(context.Context, driver.Kind) ([]driver.DeviceInfo, error)
	watch   func(func()) (func(), error)
	start   func(lost driver.LostFunc) error // before a stream starts
	stop    func(driver.RenderFunc)          // before an output stops
	opened  func(lost driver.LostFunc)       // before an open returns
}

func newShim(w *ggautest.World) *shim {
	s := &shim{}
	make := bridge.NewEngine
	bridge.NewEngine = func(c any, o bridge.Options) any {
		s.Backend = o.Backend
		return make(c, o)
	}
	w.AsyncEngine(ggau.Config{}).Close()
	bridge.NewEngine = make
	return s
}

func (b *shim) engine(c ggau.Config, sync bool) *ggau.Engine {
	return bridge.NewEngine(c, bridge.Options{Backend: b, Synchronous: sync}).(*ggau.Engine)
}

func (b *shim) Devices(ctx context.Context, k driver.Kind) ([]driver.DeviceInfo, error) {
	if b.devices != nil {
		return b.devices(ctx, k)
	}
	return b.Backend.Devices(ctx, k)
}

func (b *shim) Watch(fn func()) (func(), error) {
	if b.watch != nil {
		return b.watch(fn)
	}
	return b.Backend.Watch(fn)
}

func (b *shim) OpenOutput(ctx context.Context, c driver.OutputConfig) (driver.Stream, error) {
	s, err := b.Backend.OpenOutput(ctx, c)
	return b.wrap(s, err, c.OnLost, c.Render)
}

func (b *shim) OpenInput(ctx context.Context, c driver.InputConfig) (driver.Stream, error) {
	s, err := b.Backend.OpenInput(ctx, c)
	return b.wrap(s, err, c.OnLost, nil)
}

func (b *shim) OpenDuplex(ctx context.Context, c driver.DuplexConfig) (driver.Duplex, error) {
	d, err := b.Backend.OpenDuplex(ctx, c)
	s, err := b.wrap(d, err, c.OnLost, c.Render)
	if err != nil {
		return nil, err
	}
	return shimDuplex{s, d}, nil
}

func (b *shim) wrap(s driver.Stream, err error, lost driver.LostFunc, r driver.RenderFunc) (driver.Stream, error) {
	if err != nil {
		return nil, err
	}
	if b.opened != nil {
		b.opened(lost)
	}
	return &shimStream{s, b, lost, r}, nil
}

type shimStream struct {
	driver.Stream
	b      *shim
	lost   driver.LostFunc
	render driver.RenderFunc
}

func (s *shimStream) Start() error {
	if s.b.start != nil {
		if err := s.b.start(s.lost); err != nil {
			return err
		}
	}
	return s.Stream.Start()
}

func (s *shimStream) Stop() error {
	if s.b.stop != nil {
		s.b.stop(s.render)
	}
	return s.Stream.Stop()
}

type shimDuplex struct {
	driver.Stream
	d driver.Duplex
}

func (s shimDuplex) Echo() driver.EchoState { return s.d.Echo() }

// once returns err the first time.
func once(err error) func(driver.LostFunc) error {
	var n atomic.Int32
	return func(driver.LostFunc) error {
		if n.Add(1) == 1 {
			return err
		}
		return nil
	}
}

func peak(s []float32) float32 { return max(slices.Max(s), -slices.Min(s)) }

// quiet fails if an event other than DevicesChanged was sent. Everything must
// be at rest.
func (l eventLog) quiet(t *testing.T) {
	t.Helper()
	for len(l) > 0 {
		if e := <-l; e != (ggau.DevicesChanged{}) {
			t.Fatalf("unexpected event %T %+v", e, e)
		}
	}
}

// TestNewDeviceUnannounced uses a device that was plugged in on a system that
// does not tell.
func TestNewDeviceUnannounced(t *testing.T) {
	for _, list := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			w := ggautest.NewWorld()
			w.SetNotify(false)
			log := newEventLog()
			eng := w.Engine(ggau.Config{OnEvent: log.add})
			defer eng.Close()
			p := eng.NewPlayer(endless(0.5))
			p.Play()
			w.Advance(100 * ms)
			usb := w.AddSpeaker("usb")
			if list {
				if ds, err := eng.Devices(ctx, ggau.Output); err != nil || len(ds) != 2 {
					t.Fatal(ds, err)
				}
				if e := <-log; e != (ggau.DevicesChanged{}) {
					t.Fatalf("%+v", e)
				}
			}
			eng.SetOutput("usb")
			w.Run(100 * ms)
			if p.State() != ggau.Playing || !usb.Running() || usb.Opens() != 1 {
				t.Fatal(p.State(), usb.Running(), usb.Opens())
			}
			want[ggau.StreamReopened](t, log)
			synctest.Wait()
			log.quiet(t)
		})
	}
}

// TestUnlistedDevice uses devices that work but are in no list, like monitors
// and ALSA names, while others come and go.
func TestUnlistedDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		w.AddSpeaker("hidden speaker")
		w.AddMicrophone("hidden microphone")
		b := newShim(w)
		b.devices = func(ctx context.Context, k driver.Kind) ([]driver.DeviceInfo, error) {
			l, err := b.Backend.Devices(ctx, k)
			return slices.DeleteFunc(l, func(d driver.DeviceInfo) bool { return d.ID[:3] == "hid" }), err
		}
		log := newEventLog()
		eng := b.engine(ggau.Config{OnEvent: log.add, Output: "hidden speaker"}, true)
		defer eng.Close()
		p := eng.NewPlayer(endless(0.5))
		p.Play()
		r := record(t, eng, &sink{}, ggau.RecordConfig{Device: "hidden microphone"})
		w.Advance(100 * ms)
		w.AddSpeaker("other speaker")
		w.AddMicrophone("other microphone")
		w.Advance(100 * ms)
		if p.State() != ggau.Playing {
			t.Fatal("playback was given up")
		}
		// A failure that is not ErrNoDevice does not mean that it is gone.
		w.Break("hidden speaker", driver.ErrDeviceChanged)
		want[ggau.StreamReopened](t, log)
		w.Break("hidden speaker", errBroken)
		want[ggau.StreamError](t, log)
		time.Sleep(time.Second)
		want[ggau.StreamReopened](t, log)
		if stats, err := r.Stop(); err != nil || stats.Duration() != 200*ms {
			t.Fatal(stats, err)
		}
		w.Remove("hidden speaker")
		if e := want[ggau.DeviceLost](t, log); e.Device != "hidden speaker" {
			t.Fatalf("%+v", e)
		}
	})
}

// TestWhichDeviceWasLost removes one of two devices that a session was given.
func TestWhichDeviceWasLost(t *testing.T) {
	for _, id := range []string{"microphone", "speaker"} {
		w := ggautest.NewWorld()
		log := newEventLog()
		eng := w.AsyncEngine(ggau.Config{OnEvent: log.add})
		session(t, eng, ggau.SessionConfig{Input: "microphone", Output: "speaker"})
		w.Remove(id)
		if e := want[ggau.DeviceLost](t, log); e.Device != id || !errors.Is(e.Err, ggau.ErrNoDevice) {
			t.Fatalf("removed %s: %+v", id, e)
		}
		eng.Close()
	}
}

// TestFirstOpenRetries has the default device change while a stream opens.
func TestFirstOpenRetries(t *testing.T) {
	for name, set := range map[string]func(*ggautest.World, *shim){
		"open fails":  func(w *ggautest.World, _ *shim) { w.FailOpens(driver.ErrDeviceChanged, driver.ErrDeviceChanged) },
		"start fails": func(_ *ggautest.World, b *shim) { b.start = once(driver.ErrDeviceChanged) },
		"lost before the start": func(_ *ggautest.World, b *shim) {
			fail := once(driver.ErrDeviceChanged)
			b.opened = func(lost driver.LostFunc) {
				if err := fail(nil); err != nil {
					go lost(err)
					synctest.Wait()
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := ggautest.NewWorld()
				b := newShim(w)
				log := newEventLog()
				eng := b.engine(ggau.Config{OnEvent: log.add}, false)
				defer eng.Close()
				set(w, b)
				session(t, eng, ggau.SessionConfig{}).Close()
				b.start, b.opened = nil, nil
				set(w, b)
				s := &sink{}
				r := record(t, eng, s, ggau.RecordConfig{})
				w.Run(100 * ms)
				stats, err := r.Stop()
				if err != nil || stats.Frames != rate/10 || len(stats.Gaps) != 0 || s.starts != 1 || s.closes != 1 {
					t.Fatal(stats, err, s.starts, s.closes)
				}
				if s.blocks[0].Epoch != 0 {
					t.Fatal("first epoch is", s.blocks[0].Epoch)
				}
				synctest.Wait()
				log.quiet(t)
			})
		})
	}
}

func TestFirstOpenRetriesUntilCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		b := newShim(w)
		b.start = func(driver.LostFunc) error { return driver.ErrDeviceChanged }
		eng := b.engine(ggau.Config{}, false)
		defer eng.Close()
		for _, open := range []func(context.Context) error{
			func(c context.Context) error {
				s := &sink{}
				_, err := eng.Record(c, s, ggau.RecordConfig{})
				if s.closed() != 1 {
					t.Error("sink closed", s.closed(), "times")
				}
				return err
			},
			func(c context.Context) error {
				_, err := eng.OpenSession(c, ggau.SessionConfig{KeepProcs: true})
				return err
			},
		} {
			opens := w.Microphone("").Opens()
			short, cancel := context.WithTimeout(ctx, time.Second)
			begin := time.Now()
			err := open(short)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ggau.ErrDeviceChanged) || time.Since(begin) != time.Second {
				t.Fatal(err, time.Since(begin))
			}
			// At 0, 0, 100, 300 and 700 ms.
			if n := w.Microphone("").Opens() - opens; n != 5 {
				t.Fatal("tried", n, "times")
			}
		}
	})
}

// TestSlowDeviceList checks that nothing waits for a system that takes forever
// to list its devices, whether or not it minds its context.
func TestSlowDeviceList(t *testing.T) {
	for _, polite := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			w := ggautest.NewWorld()
			b := newShim(w)
			free := make(chan struct{})
			b.devices = func(c context.Context, k driver.Kind) ([]driver.DeviceInfo, error) {
				if polite {
					<-c.Done()
					return nil, c.Err()
				}
				<-free
				return nil, errBroken
			}
			eng := b.engine(ggau.Config{}, false)
			begin := time.Now()
			took := func(what string, limit time.Duration) {
				t.Helper()
				if d := time.Since(begin); d > limit {
					t.Fatal(what, "took", d)
				}
				begin = time.Now()
			}
			record(t, eng, &sink{}, ggau.RecordConfig{Device: "microphone"})
			took("Record", 0)
			short, cancel := context.WithTimeout(ctx, 100*ms)
			defer cancel()
			if _, err := eng.Devices(short, ggau.Output); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			took("Devices", 100*ms)

			release := w.HoldOpens()
			short, cancel = context.WithTimeout(ctx, 100*ms)
			defer cancel()
			if _, err := eng.OpenSession(short, ggau.SessionConfig{KeepProcs: true}); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			took("OpenSession", 100*ms)
			release()
			eng.NewPlayer(endless(0.5)).Play()
			synctest.Wait()
			if !w.Speaker("").Running() {
				t.Fatal("not playing")
			}
			begin = time.Now()
			eng.Close()
			took("Close", 100*ms)
			close(free)
		})
	}
}

// TestCloseDuringWatch closes the engine while the driver sets up its
// notifications. They must not outlive it.
func TestCloseDuringWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newShim(ggautest.NewWorld())
		free := make(chan struct{})
		stopped := false
		b.watch = func(func()) (func(), error) {
			<-free
			return func() { stopped = true }, nil
		}
		eng := b.engine(ggau.Config{}, false)
		if _, err := eng.Devices(ctx, ggau.Output); err != nil {
			t.Fatal(err)
		}
		eng.Close()
		close(free)
		synctest.Wait()
		if !stopped {
			t.Fatal("the watch goes on")
		}
	})
}

// TestClipSurvivesChange plays a clip on a stream that went stale while it was
// stopped, which only shows when it starts.
func TestClipSurvivesChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		b := newShim(w)
		log := newEventLog()
		eng := b.engine(ggau.Config{OnEvent: log.add}, true)
		defer eng.Close()
		c := clip(t, constant(0.5, 480), mono)
		eng.Play(c)
		w.Run(time.Second)
		if w.Speaker("").Running() {
			t.Fatal("still running")
		}
		b.start = once(driver.ErrDeviceChanged)
		w.Speaker("").Take()
		eng.Play(c)
		w.AdvanceFrames(480)
		same(t, "second clip", w.Speaker("").Take(), constant(0.5, 960))
		want[ggau.StreamReopened](t, log)
		synctest.Wait()
		log.quiet(t)

		// When it keeps failing, the app hears why there is no sound, each time.
		b.start = func(driver.LostFunc) error { return driver.ErrDeviceChanged }
		for range 2 {
			w.Run(time.Second)
			eng.Play(c)
			if e := want[ggau.StreamError](t, log); !errors.Is(e.Err, ggau.ErrDeviceChanged) {
				t.Fatalf("%+v", e)
			}
		}
		b.start = nil
		w.Run(time.Second)
		if peak(w.Speaker("").Take()) != 0 {
			t.Fatal("a dropped clip was played later")
		}
	})
}

// TestChangedForever has a driver that never gets back on its feet.
func TestChangedForever(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		b := newShim(w)
		b.start = func(driver.LostFunc) error { return driver.ErrDeviceChanged }
		log := newEventLog()
		eng := b.engine(ggau.Config{OnEvent: log.add}, false)
		defer eng.Close()
		eng.NewPlayer(endless(0.5)).Play()
		time.Sleep(time.Minute)
		if e := want[ggau.StreamError](t, log); !e.Retrying || !errors.Is(e.Err, ggau.ErrDeviceChanged) {
			t.Fatalf("%+v", e)
		}
		log.quiet(t) // once is enough
	})
}

// TestClipWhileStopping plays a clip just when the idle output stops, while the
// driver still asks for audio that nobody will hear.
func TestClipWhileStopping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		b := newShim(w)
		eng := b.engine(ggau.Config{}, false)
		defer eng.Close()
		c := clip(t, constant(0.5, 960), mono)
		lost := float32(0)
		stops := 0
		b.stop = func(render driver.RenderFunc) {
			if stops++; stops > 1 {
				return
			}
			w.Speaker("").Take()
			eng.Play(c)
			buf := make([]float32, 960)
			for range 3 {
				render(buf)
				lost = max(lost, peak(buf))
			}
		}
		eng.Play(c)
		w.Run(time.Second)
		if stops == 0 {
			t.Fatal("never stopped")
		}
		heard := 0
		for _, v := range left(w.Speaker("").Take()) {
			if v == 0.5 {
				heard++
			}
		}
		if lost != 0 || heard != 960 {
			t.Fatalf("%v went into the dropped queue, %d frames were heard", lost, heard)
		}
	})
}

// TestNoClipBurst plays clips while the output waits to try again.
func TestNoClipBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		w.FailOpens(slices.Repeat([]error{ggau.ErrBusy}, 7)...)
		eng := w.AsyncEngine(ggau.Config{})
		defer eng.Close()
		eng.NewPlayer(endless(0)).Play()
		time.Sleep(3300 * ms) // the next attempt comes at 6.3 s
		c := clip(t, constant(0.1, 4800), mono)
		for range 10 {
			eng.Play(c)
			time.Sleep(200 * ms)
		}
		w.Run(4 * time.Second)
		if !w.Speaker("").Running() || peak(w.Speaker("").Take()) != 0 {
			t.Fatal("old clips are played")
		}
		eng.Play(c)
		w.Run(100 * ms)
		if peak(w.Speaker("").Take()) != 0.1 {
			t.Fatal("a new clip is not")
		}
	})
}

// TestBigBlocks moves a session to a device that asks for more than is ready.
func TestBigBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		bt := w.AddSpeaker("bt")
		eng := w.AsyncEngine(ggau.Config{})
		defer eng.Close()
		call := session(t, eng, ggau.SessionConfig{})
		call.NewPlayer(endless(0.5)).Play()
		w.Run(500 * ms)
		bt.Take()
		w.SetBlocks(1024)
		w.SetDefault("bt")
		synctest.Wait()
		for range 20 {
			w.AdvanceFrames(1024)
			time.Sleep(1024 * time.Second / rate)
		}
		out := bt.Take()
		smooth(t, out, 0.5/ramp+1e-6)
		if s := call.Stats(); s.Underruns != 1 || s.Silence == 0 || out[len(out)-1] != 0.5 {
			t.Fatalf("%+v", s)
		}
	})
}

// TestStartWaitsForSource starts the device when there is something to hear, or
// when that takes too long.
func TestStartWaitsForSource(t *testing.T) {
	for name, c := range map[string]struct {
		read     time.Duration
		off, run time.Duration // since Play
	}{
		"quick source": {10 * ms, 25 * ms, 40 * ms}, // three reads are enough
		"slow source":  {400 * ms, 95 * ms, 110 * ms},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := ggautest.NewWorld()
				eng := w.AsyncEngine(ggau.Config{})
				defer eng.Close()
				src := endless(0.5)
				read := src.read
				src.read = func(ctx context.Context, dst []float32) (int, error) {
					select {
					case <-time.After(c.read):
						return read(ctx, dst)
					case <-ctx.Done():
						return 0, ctx.Err()
					}
				}
				eng.NewPlayer(src).Play()
				time.Sleep(c.off)
				synctest.Wait()
				if w.Speaker("").Running() {
					t.Fatal("started with nothing to play")
				}
				time.Sleep(c.run - c.off)
				synctest.Wait()
				if !w.Speaker("").Running() {
					t.Fatal("did not start")
				}
				if name == "quick source" {
					w.AdvanceFrames(480)
					if out := w.Speaker("").Take(); out[len(out)-1] != 0.5 {
						t.Fatal("silence at the start")
					}
				}
			})
		})
	}
}

// TestBigStart opens a session, silent at first, on a device that asks for more
// at once than is ready, and then for more. Nobody can hear that.
func TestBigStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		w.SetBlocks(1440)
		eng := w.AsyncEngine(ggau.Config{})
		defer eng.Close()
		call := session(t, eng, ggau.SessionConfig{})
		synctest.Wait()
		w.AdvanceFrames(1440)
		w.SetBlocks(480)
		w.AdvanceFrames(480) // before the mixer had time to act
		w.Run(30 * time.Second)
		if s := call.Stats(); s.Underruns != 0 || s.Silence != 0 || s.Buffer != 20*ms {
			t.Fatalf("%+v", s)
		}
	})
}

func TestNotANumber(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	eng.NewPlayer(endless(0.5)).Play()
	inf := float32(math.Inf(1))
	bus := eng.NewBus("bus")
	bus.SetVolume(math.Inf(1))
	for _, v := range []float32{float32(math.NaN()), inf, -inf, math.MaxFloat32} {
		eng.NewPlayer(endless(v), ggau.On(bus)).Play()
		bad := endless(v)
		bad.f.SampleRate = 44100
		eng.NewPlayer(bad, ggau.WithVolume(math.Inf(1))).Play()
		in := constant(v, 9600)
		eng.Play(clip(t, in, mono), ggau.WithVolume(100))
		if in[0] == 0 {
			t.Fatal("NewClip changed its argument")
		}
		c, err := ggau.Decode(ctx, clip(t, in, stereo).Source())
		if err != nil {
			t.Fatal(err)
		}
		eng.Play(c)
	}
	w.Advance(100 * ms)
	same(t, "output", w.Speaker("").Take(), constant(0.5, 9600))
	if l := eng.Level(); l.Peak != [2]float32{0.5, 0.5} || l.RMS != [2]float32{0.5, 0.5} {
		t.Fatal(l)
	}
}
