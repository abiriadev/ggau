package linuxaudio

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
	"github.com/jfreymuth/pulse/proto"
)

func TestServerTone(t *testing.T) {
	startServer(t)
	b := testBackend(t)
	for _, buffer := range []time.Duration{100 * time.Millisecond, 50 * time.Millisecond} {
		for ch := 1; ch <= 2; ch++ {
			t.Run(fmt.Sprintf("%v/%dch", buffer, ch), func(t *testing.T) {
				// Without realtime scheduling, which containers and CI machines
				// lack, the server itself drops out at times.
				for try := 1; ; try++ {
					breaks := playTone(t, b, ch, buffer)
					if breaks == 0 {
						return
					}
					t.Logf("try %d: %d breaks", try, breaks)
					if try == 3 {
						t.Fatal("the tone was never continuous")
					}
				}
			})
		}
	}
}

// playTone plays 3 s of a tone, records it from the sink's monitor and returns
// the number of discontinuities.
func playTone(t *testing.T, b driver.Backend, ch int, buffer time.Duration) int {
	in, rec, inLost := openIn(t, b, "out.monitor", ch)
	defer in.Close()
	eventually(t, "the recording to run", func() bool { return rec.len() > testRate/5 })
	out, _, outLost := openOut(t, b, "out", ch, buffer)
	defer out.Close()
	rec.clear()
	eventually(t, "3 s of audio", func() bool { return rec.len() > 3*testRate })
	ol, ook := out.Latency()
	il, iok := in.Latency()
	s := rec.analyze()
	t.Logf("%s: %+v, gap %d, latency out %v in %v", b.Name(), s, rec.gaps(), ol, il)
	level := toneLevel / math.Sqrt2
	if b.Name() == "pipewire" && ch == 1 && s.rms > 0.4 {
		level *= math.Sqrt2 // PipeWire 0.3 mixes two channels to one with a gain of 0.7 each
	}
	if math.Abs(s.rms-level) > 0.01 {
		t.Errorf("rms %v, want %v", s.rms, level)
	}
	if rec.gaps() > 0 {
		t.Errorf("gap %d", rec.gaps())
	}
	if math.Abs(s.rate-testRate) > 0.01*testRate {
		t.Errorf("rate %v", s.rate)
	}
	if s.silent > testRate/2 {
		t.Errorf("tone started after %d frames", s.silent)
	}
	if !ook || ol < buffer/4 || ol > buffer+100*time.Millisecond || !iok || il > 200*time.Millisecond {
		t.Errorf("latency out %v %v, in %v %v", ol, ook, il, iok)
	}
	notLost(t, inLost)
	notLost(t, outLost)
	return s.breaks
}

func TestServerStopStart(t *testing.T) {
	startServer(t)
	b := testBackend(t)
	_, rec, _ := openIn(t, b, "out.monitor", 2)
	out, o, lost := openOut(t, b, "", 2, 100*time.Millisecond)
	for range 10 {
		n := o.count()
		eventually(t, "rendering", func() bool { return o.count() > n+testRate/10 })
		check(t, out.Stop())
		check(t, out.Stop())
		n = o.count()
		mark := rec.len()
		eventually(t, "a pause", func() bool { return rec.len() > mark+testRate/5 })
		if o.count() != n {
			t.Fatal("rendered after Stop")
		}
		// The queue was dropped: the end of the pause is silent.
		rec.mu.Lock()
		for _, v := range rec.samples[len(rec.samples)-480:] {
			if v != 0 {
				t.Fatal("audio during the pause")
			}
		}
		rec.mu.Unlock()
		check(t, out.Start())
	}
	eventually(t, "a latency", func() bool { _, ok := out.Latency(); return ok })
	d, _ := out.Latency()
	n := o.count()
	eventually(t, "rendering", func() bool { return o.count() > n+testRate })
	d2, _ := out.Latency()
	t.Logf("latency %v, then %v", d, d2)
	if d2 > 200*time.Millisecond {
		t.Errorf("latency grew to %v", d2)
	}
	notLost(t, lost)
}

func TestServerRestart(t *testing.T) {
	srv := startServer(t)
	b := testBackend(t)
	changes := make(chan struct{}, 1)
	stop, err := b.Watch(func() {
		select {
		case changes <- struct{}{}:
		default:
		}
	})
	check(t, err)
	defer stop()
	_, o, outLost := openOut(t, b, "", 2, 0)
	_, rec, inLost := openIn(t, b, "vmic", 1)
	eventually(t, "audio", func() bool { return o.count() > testRate/2 && rec.len() > testRate/2 })
	select {
	case <-changes:
	default:
	}
	srv.kill()
	waitLost(t, outLost, driver.ErrDeviceChanged)
	waitLost(t, inLost, driver.ErrDeviceChanged)
	<-changes

	// An owner reopens at once; that waits for the server.
	type result struct {
		s   driver.Stream
		err error
	}
	reopened := make(chan result, 1)
	o2 := &tone{ch: 2}
	go func() {
		s, err := b.OpenOutput(context.Background(), driver.OutputConfig{Channels: 2, Render: o2.render})
		reopened <- result{s, err}
	}()
	srv.start()
	r := <-reopened
	check(t, r.err)
	defer r.s.Close()
	check(t, r.s.Start())
	eventually(t, "audio after the restart", func() bool { return o2.count() > testRate/2 })
	eventually(t, "a change after the restart", func() bool {
		select {
		case <-changes:
			return true
		default:
			return false
		}
	})
}

func TestServerGoneForGood(t *testing.T) {
	srv := startServer(t)
	b := testBackend(t)
	_, err := b.Devices(context.Background(), driver.Output)
	check(t, err)
	srv.kill()
	start := time.Now()
	_, err = b.OpenOutput(context.Background(), driver.OutputConfig{Channels: 2})
	if !errors.Is(err, driver.ErrNoDevice) {
		t.Errorf("open: %v", err)
	}
	if d := time.Since(start); d < serverReturn {
		t.Errorf("gave up after %v", d)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := b.OpenOutput(ctx, driver.OutputConfig{Channels: 2}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("open with a deadline: %v", err)
	}
}

func TestServerFrozen(t *testing.T) {
	srv := startServer(t)
	b := testBackend(t)
	_, o, lost := openOut(t, b, "", 2, 0)
	eventually(t, "audio", func() bool { return o.count() > testRate/4 })
	for _, p := range srv.procs {
		check(t, p.Process.Signal(syscall.SIGSTOP))
	}
	waitLost(t, lost, driver.ErrDeviceChanged)
}

func TestServerDefaultChange(t *testing.T) {
	srv := startServer(t)
	b := testBackend(t)
	_, rec, _ := openIn(t, b, "other.monitor", 2)
	s, _, lost := openOut(t, b, "", 2, 0)
	srv.eventually("the stream on out", func() bool { return len(srv.streams("sink", "out")) == 1 })
	srv.pactl("set-default-sink", "other")
	if !s.(*pulseStream).conn.follows {
		waitLost(t, lost, driver.ErrDeviceChanged) // PulseAudio before 14
		return
	}
	srv.eventually("the stream on other", func() bool { return len(srv.streams("sink", "other")) == 1 })
	eventually(t, "the tone on other", func() bool { return rec.analyze().rms > 0.3 })
	eventually(t, "the driver to notice", func() bool { d, ok := s.Latency(); return ok && d < 300*time.Millisecond })
	notLost(t, lost)

	list, err := b.Devices(context.Background(), driver.Output)
	check(t, err)
	for _, d := range list {
		if d.Default != (d.ID == "other") {
			t.Errorf("%+v", d)
		}
	}
}

func TestServerMove(t *testing.T) {
	srv := startServer(t)
	b := testBackend(t)
	_, rec, _ := openIn(t, b, "other.monitor", 2)
	s, _, lost := openOut(t, b, "out", 2, 0)
	var id []string
	srv.eventually("the stream on out", func() bool { id = srv.streams("sink", "out"); return len(id) == 1 })
	srv.move("sink", id[0], "other")
	eventually(t, "the tone on other", func() bool { return rec.analyze().rms > 0.3 })
	eventually(t, "the latency there", func() bool { _, ok := s.Latency(); return ok })
	notLost(t, lost)
}

func TestServerMoveInput(t *testing.T) {
	srv := startServer(t)
	b := testBackend(t)
	in, rec, lost := openIn(t, b, "vmic", 1)
	eventually(t, "audio", func() bool { return rec.len() > testRate/2 })
	srv.move("source", fmt.Sprint(in.(*pulseStream).in.output), "out.monitor")
	_, _, outLost := openOut(t, b, "out", 2, 0)
	eventually(t, "the tone", func() bool { return rec.analyze().rms > 0.2 })
	rec.checkSpan(t)
	notLost(t, lost)
	notLost(t, outLost)
}

func TestServerDeviceRemoved(t *testing.T) {
	srv := startServer(t)
	index := srv.load("module-null-sink sink_name=usb" + nullArgs)
	b := testBackend(t)
	srv.eventually("usb", func() bool { s, _ := srv.try("list", "short", "sinks"); return strings.Contains(s, "\tusb\t") })
	_, _, lost := openOut(t, b, "usb", 2, 0)
	_, _, recLost := openIn(t, b, "usb.monitor", 2)
	srv.pactl("set-default-sink", "usb")
	srv.eventually("usb as default", func() bool { return strings.Contains(srv.pactl("info"), "Default Sink: usb\n") })
	_, o, defLost := openOut(t, b, "", 2, 0)
	srv.eventually("two streams", func() bool { return len(srv.streams("sink", "usb")) == 2 })
	srv.pactl("unload-module", index)
	waitLost(t, lost, driver.ErrNoDevice)
	waitLost(t, recLost, driver.ErrNoDevice)
	n := o.count()
	eventually(t, "the default stream to go on", func() bool { return o.count() > n+testRate/2 })
	notLost(t, defLost)

	_, err := b.OpenOutput(context.Background(), driver.OutputConfig{DeviceID: "usb", Channels: 2})
	if !errors.Is(err, driver.ErrNoDevice) {
		t.Errorf("open: %v", err)
	}
	_, err = b.OpenInput(context.Background(), driver.InputConfig{DeviceID: strings.Repeat("x", 2000), Channels: 1})
	if !errors.Is(err, driver.ErrNoDevice) {
		t.Errorf("open: %v", err)
	}
}

func TestServerDevices(t *testing.T) {
	srv := startServer(t)
	b := testBackend(t)
	changes := make(chan struct{}, 100)
	stop, err := b.Watch(func() { changes <- struct{}{} })
	check(t, err)
	in, err := b.Devices(context.Background(), driver.Input)
	check(t, err)
	if len(in) != 1 || in[0].ID != "vmic" || !in[0].Default || in[0].Kind != driver.Input {
		t.Errorf("inputs %+v", in)
	}
	out, err := b.Devices(context.Background(), driver.Output)
	check(t, err)
	t.Logf("%+v", out)
	if len(out) != 3 {
		t.Errorf("outputs %+v", out)
	}
	srv.load("module-null-sink sink_name=new")
	select {
	case <-changes:
	case <-time.After(5 * time.Second):
		t.Fatal("no change reported")
	}
	stop()
}

func TestServerNoMicrophone(t *testing.T) {
	srv := startServer(t)
	b := testBackend(t)
	_, rec, lost := openIn(t, b, "", 1)
	eventually(t, "audio", func() bool { return rec.len() > testRate/5 })
	srv.unload("module-remap-source")
	waitLost(t, lost, driver.ErrNoDevice)
	_, err := b.OpenInput(context.Background(), driver.InputConfig{Channels: 1})
	if !errors.Is(err, driver.ErrNoDevice) {
		t.Errorf("open without a microphone: %v", err)
	}
}

func openDuplex(t *testing.T, b driver.Backend, cfg driver.DuplexConfig) (driver.Duplex, *tone, *tape, chan error, error) {
	t.Helper()
	o, r := &tone{ch: 2}, &tape{ch: 1}
	lost, ch := lostChan(t)
	cfg.OutputChannels, cfg.Render, cfg.Capture, cfg.OnLost = 2, o.render, r.capture, lost
	d, err := b.OpenDuplex(context.Background(), cfg)
	if err == nil {
		t.Cleanup(func() { d.Close() })
	}
	return d, o, r, ch, err
}

func TestServerDuplexWithoutEcho(t *testing.T) {
	startServer(t)
	b := testBackend(t)
	if _, _, _, _, err := openDuplex(t, b, driver.DuplexConfig{Echo: driver.EchoRequired}); !errors.Is(err, driver.ErrUnsupported) {
		t.Errorf("EchoRequired: %v", err)
	}
	for mode, want := range map[driver.EchoMode]driver.EchoState{
		driver.EchoPreferred: driver.EchoUnavailable, driver.EchoOff: driver.EchoDisabled,
	} {
		d, o, r, lost, err := openDuplex(t, b, driver.DuplexConfig{Echo: mode})
		check(t, err)
		if d.Echo() != want {
			t.Errorf("mode %v: echo %v", mode, d.Echo())
		}
		check(t, d.Start())
		eventually(t, "audio both ways", func() bool { return o.count() > testRate && r.len() > testRate })
		l, ok := d.Latency()
		st := r.analyze()
		t.Logf("latency %v %v, capture rate %v, gap %d", l, ok, st.rate, r.gaps())
		if !ok || l > 200*time.Millisecond {
			t.Errorf("latency %v %v", l, ok)
		}
		r.checkSpan(t)
		notLost(t, lost)
		check(t, d.Close())
	}
}

const echoModule = "module-echo-cancel sink_master=out source_master=vmic"

func TestServerDuplexWithEcho(t *testing.T) {
	srv := startServer(t, echoModule)
	b := testBackend(t)
	srv.eventually("the echo canceller", func() bool {
		s, _ := srv.try("list", "short", "sources")
		return strings.Count(s, "echo-cancel") >= 2
	})
	if v := srv.pactl("info"); strings.Contains(v, "Server Version: 11.") || strings.Contains(v, "Server Version: 13.") {
		t.Skip("before version 14 the canceller never runs for streams created stopped on null sinks")
	}
	d, o, r, lost, err := openDuplex(t, b, driver.DuplexConfig{Echo: driver.EchoRequired})
	check(t, err)
	if d.Echo() != driver.EchoOn {
		t.Errorf("echo %v", d.Echo())
	}
	check(t, d.Start())
	eventually(t, "audio both ways", func() bool { return o.count() > testRate && r.len() > testRate })
	l, ok := d.Latency()
	t.Logf("latency %v %v, gap %d", l, ok, r.gaps())
	if d.Echo() != driver.EchoOn {
		t.Errorf("running: echo %v", d.Echo())
	}
	notLost(t, lost)

	// With both devices named, only those are used.
	named, _, _, _, err := openDuplex(t, b, driver.DuplexConfig{InputID: "vmic", OutputID: "out"})
	check(t, err)
	if named.Echo() != driver.EchoUnavailable {
		t.Errorf("named devices: echo %v", named.Echo())
	}
	named.Close()
	if _, _, _, _, err := openDuplex(t, b, driver.DuplexConfig{InputID: "vmic", Echo: driver.EchoRequired}); !errors.Is(err, driver.ErrUnsupported) {
		t.Errorf("named microphone: %v", err)
	}

	preferred, _, r2, prefLost, err := openDuplex(t, b, driver.DuplexConfig{})
	check(t, err)
	check(t, preferred.Start())
	// Without the canceller the server moves the streams to the defaults.
	srv.unload("module-echo-cancel")
	waitLost(t, lost, driver.ErrDeviceChanged)
	eventually(t, "the echo state to change", func() bool { return preferred.Echo() == driver.EchoUnavailable })
	n := r2.len()
	eventually(t, "the call to go on", func() bool { return r2.len() > n+testRate/2 })
	notLost(t, prefLost)
}

// cancellers starts a server with one canceller on out and vmic, and returns
// the names of its sink and source.
func cancellers(t *testing.T) (srv *server, sink, source string) {
	srv = startServer(t, echoModule)
	c, err := testBackend(t).(*backend).connect(context.Background(), nil)
	check(t, err)
	defer c.fail(driver.ErrClosed)
	srv.eventually("the echo canceller", func() bool {
		pairs, err := c.echoPairs()
		check(t, err)
		if len(pairs) != 1 || pairs[0].sinkMaster != "out" || pairs[0].sourceMaster != "vmic" {
			return false
		}
		sink, source = pairs[0].sink, pairs[0].source
		return true
	})
	return srv, sink, source
}

// settled waits until the worker has nothing left to look at.
func settled(t *testing.T, s driver.Stream, lost chan error) {
	t.Helper()
	p := s.(*pulseStream)
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		notLost(t, lost)
	}
	select {
	case <-p.done:
		t.Fatal("the stream ended")
	default:
	}
}

// A canceller that is not the default device is no reason to open again.
func TestServerEchoNotDefault(t *testing.T) {
	srv, _, _ := cancellers(t)
	b := testBackend(t)
	d, _, _, lost, err := openDuplex(t, b, driver.DuplexConfig{Echo: driver.EchoRequired})
	check(t, err)
	check(t, d.Start())
	settled(t, d, lost)
	srv.load("module-null-sink sink_name=new" + nullArgs) // makes the driver look again
	settled(t, d, lost)
	if d.Echo() != driver.EchoOn {
		t.Errorf("echo %v", d.Echo())
	}
}

// The canceller belongs to out and vmic, so it is right only while those are
// the default devices.
func TestServerEchoFollowsDefault(t *testing.T) {
	for _, kind := range []string{"sink", "source"} {
		t.Run(kind, func(t *testing.T) {
			srv, _, _ := cancellers(t)
			srv.load("module-remap-source source_name=vmic2 master=mic.monitor rate=48000 channels=2")
			srv.eventually("vmic2", func() bool { return srv.has("sources", "vmic2") })
			b := testBackend(t)
			d, _, _, lost, err := openDuplex(t, b, driver.DuplexConfig{})
			check(t, err)
			check(t, d.Start())
			if d.Echo() != driver.EchoOn {
				t.Errorf("echo %v", d.Echo())
			}
			settled(t, d, lost)
			was, next := "out", "other"
			if kind == "source" {
				was, next = "vmic", "vmic2"
			}
			srv.setDefault(kind, next)
			waitLost(t, lost, driver.ErrDeviceChanged)
			d.Close()

			d, _, _, lost, err = openDuplex(t, b, driver.DuplexConfig{})
			check(t, err)
			check(t, d.Start())
			settled(t, d, lost)
			if d.Echo() != driver.EchoUnavailable {
				t.Errorf("on other devices: echo %v", d.Echo())
			}
			srv.eventually("the stream on "+next, func() bool {
				p := d.(*pulseStream)
				id := map[string]uint32{"sink": p.out.input, "source": p.in.output}[kind]
				return slices.Contains(srv.streams(kind, next), fmt.Sprint(id))
			})
			if _, _, _, _, err := openDuplex(t, b, driver.DuplexConfig{Echo: driver.EchoRequired}); !errors.Is(err, driver.ErrUnsupported) {
				t.Errorf("EchoRequired: %v", err)
			}

			// Back to the devices with a canceller.
			srv.setDefault(kind, was)
			waitLost(t, lost, driver.ErrDeviceChanged)
			d.Close()
			d, _, _, lost, err = openDuplex(t, b, driver.DuplexConfig{Echo: driver.EchoRequired})
			check(t, err)
			settled(t, d, lost)
		})
	}
}

// Making the canceller itself the default, or no longer, changes nothing.
func TestServerEchoIsDefault(t *testing.T) {
	srv, sink, source := cancellers(t)
	b := testBackend(t)
	d, _, _, lost, err := openDuplex(t, b, driver.DuplexConfig{Echo: driver.EchoRequired})
	check(t, err)
	check(t, d.Start())
	srv.setDefault("sink", sink)
	srv.setDefault("source", source)
	settled(t, d, lost)
	for range 2 {
		d, _, _, lost, err = openDuplex(t, b, driver.DuplexConfig{Echo: driver.EchoRequired})
		check(t, err)
		check(t, d.Start())
		settled(t, d, lost)
	}
	// Servers may move the streams along with the default, off the canceller.
	srv.setDefault("sink", "out")
	select {
	case err := <-lost:
		if !errors.Is(err, driver.ErrDeviceChanged) {
			t.Error(err)
		}
		d, _, _, lost, err = openDuplex(t, b, driver.DuplexConfig{Echo: driver.EchoRequired})
		check(t, err)
		check(t, d.Start())
	case <-time.After(time.Second):
	}
	settled(t, d, lost)
	if d.Echo() != driver.EchoOn {
		t.Errorf("echo %v", d.Echo())
	}
}

// The default changes while the stream is being opened, after it was read.
func TestServerDefaultChangeWhileOpening(t *testing.T) {
	srv := startServer(t)
	s := newPulseStream(streamConfig{out: &outConfig{
		channels: 2, buffer: defaultBuffer, period: 20 * time.Millisecond, render: func(p []float32) { clear(p) },
	}, echo: driver.EchoOff})
	changes := make(chan struct{}, 100)
	c, err := testBackend(t).(*backend).connect(context.Background(), func(msg any) {
		s.event(msg)
		if e, ok := msg.(*proto.SubscribeEvent); ok && e.Event.GetFacility() == proto.EventServer {
			changes <- struct{}{}
		}
	})
	check(t, err)
	defer c.fail(driver.ErrClosed)
	check(t, s.open(c))
	first := s.out.device
	s.opened.Store(false) // as at the end of open
	srv.setDefault("sink", "other")
	<-changes
	s.opened.Store(true)
	select {
	case <-s.wake:
	default:
		t.Fatal("the change was dropped")
	}
	// This goroutine stands in for the worker.
	if !c.follows {
		if err := s.step(false); !errors.Is(err, driver.ErrDeviceChanged) {
			t.Errorf("got %v", err)
		}
		return
	}
	for i := 0; s.out.device == first; i++ {
		if i == 4 {
			t.Fatal("the driver still takes the old device for the stream's")
		}
		check(t, s.step(i > 0))
		time.Sleep(reportInterval)
	}
}

// newlyNamed opens an output on a device that the server does not have.
func newlyNamed(b driver.Backend, id string) chan error {
	ch := make(chan error, 1)
	go func() {
		s, err := b.OpenOutput(context.Background(), driver.OutputConfig{DeviceID: id, Channels: 2, Render: func(p []float32) { clear(p) }})
		if err == nil {
			err = s.Close()
		}
		ch <- err
	}()
	return ch
}

// After a restart a device may turn up later than the server.
func TestServerRestartDeviceLate(t *testing.T) {
	for _, end := range []string{"killed", "quit", "device first"} {
		t.Run(end, func(t *testing.T) {
			srv := startServer(t)
			b := testBackend(t)
			const usb = "module-null-sink sink_name=usb" + nullArgs
			index := srv.load(usb)
			srv.eventually("usb", func() bool { return srv.has("sinks", "usb") })
			_, o, lost := openOut(t, b, "usb", 2, 0)
			_, _, recLost := openIn(t, b, "usb.monitor", 2)
			eventually(t, "audio", func() bool { return o.count() > testRate/4 })
			switch end {
			case "killed":
				srv.kill()
			case "quit":
				srv.quit()
			case "device first": // a session manager may stop before the server
				srv.pactl("unload-module", index)
				srv.quit()
			}
			waitLost(t, lost, driver.ErrDeviceChanged)
			waitLost(t, recLost, driver.ErrDeviceChanged)

			opened := newlyNamed(b, "usb")
			srv.start()
			eventually(t, "the driver to find the server", b.(*backend).settling)
			select {
			case err := <-opened:
				t.Fatalf("did not wait for the device: %v", err)
			case <-time.After(3 * pollInterval):
			}
			srv.load(usb)
			check(t, <-opened)
		})
	}
}

func TestServerRestartDeviceGone(t *testing.T) {
	srv := startServer(t)
	b := testBackend(t)
	_, err := b.Devices(context.Background(), driver.Output)
	check(t, err)
	if err := <-newlyNamed(b, "usb"); !errors.Is(err, driver.ErrNoDevice) {
		t.Errorf("before a restart: %v", err)
	}
	srv.kill()
	srv.start()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = b.OpenOutput(ctx, driver.OutputConfig{DeviceID: "usb", Channels: 2})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("with a deadline: %v", err)
	}
	if err := <-newlyNamed(b, "usb"); !errors.Is(err, driver.ErrDeviceChanged) || errors.Is(err, driver.ErrNoDevice) {
		t.Errorf("after a restart: %v", err)
	}
	if err := <-newlyNamed(b, "usb"); !errors.Is(err, driver.ErrNoDevice) {
		t.Errorf("later: %v", err)
	}
}

// A stream that the server ends does not mean that its device is gone.
func TestServerStreamKilled(t *testing.T) {
	startServer(t)
	b := testBackend(t)
	c, err := b.(*backend).connect(context.Background(), nil)
	check(t, err)
	defer c.fail(driver.ErrClosed)
	for _, id := range []string{"out", ""} {
		s, _, lost := openOut(t, b, id, 2, 0)
		check(t, c.request(&proto.KillSinkInput{SinkInputIndex: s.(*pulseStream).out.input}, nil))
		waitLost(t, lost, driver.ErrDeviceChanged)
	}
}

// Without OnLost having come yet, Start says the same.
func TestServerDeviceRemovedStopped(t *testing.T) {
	srv := startServer(t)
	index := srv.load("module-null-sink sink_name=usb" + nullArgs)
	srv.eventually("usb", func() bool { return srv.has("sinks", "usb") })
	b := testBackend(t)
	s, _, lost := openOut(t, b, "usb", 2, 0)
	check(t, s.Stop())
	srv.pactl("unload-module", index)
	err := s.Start()
	if err != nil && !errors.Is(err, driver.ErrNoDevice) && !errors.Is(err, driver.ErrClosed) {
		t.Errorf("Start: %v", err)
	}
	waitLost(t, lost, driver.ErrNoDevice)
}

func TestServerNullEchoCanceller(t *testing.T) {
	srv := startServer(t)
	if srv.kind != "pulseaudio" {
		t.Skip("PipeWire has no null canceller in this module")
	}
	srv.load(echoModule + " aec_method=null")
	_, _, _, _, err := openDuplex(t, testBackend(t), driver.DuplexConfig{Echo: driver.EchoRequired})
	if !errors.Is(err, driver.ErrUnsupported) {
		t.Errorf("EchoRequired: %v", err)
	}
}

// PulseAudio's default configuration has modules that load a canceller for
// streams asking for it. The driver does not ask.
func TestServerFilterModules(t *testing.T) {
	srv := startServer(t)
	if srv.kind != "pulseaudio" {
		t.Skip("PipeWire has no filter modules")
	}
	srv.load("module-filter-heuristics")
	srv.load("module-filter-apply")
	b := testBackend(t)
	d, o, r, lost, err := openDuplex(t, b, driver.DuplexConfig{})
	check(t, err)
	check(t, d.Start())
	eventually(t, "audio both ways", func() bool { return o.count() > testRate/2 && r.len() > testRate/2 })
	if d.Echo() != driver.EchoUnavailable || strings.Contains(srv.pactl("list", "short", "modules"), "echo") {
		t.Errorf("echo %v", d.Echo())
	}
	notLost(t, lost)
}

func TestServerCloseInCallback(t *testing.T) {
	startServer(t)
	b := testBackend(t)
	closed := make(chan struct{})
	var s driver.Stream
	s, err := b.OpenOutput(context.Background(), driver.OutputConfig{Channels: 2, Render: func([]float32) {
		s.Close()
		close(closed)
	}})
	check(t, err)
	// Close may run before Start has returned, which then says so.
	if err := s.Start(); err != nil && !errors.Is(err, driver.ErrClosed) {
		t.Fatal(err)
	}
	<-closed
	check(t, s.Close())

	closed = make(chan struct{})
	var in driver.Stream
	in, err = b.OpenInput(context.Background(), driver.InputConfig{DeviceID: "vmic", Channels: 2, Capture: func(driver.Captured) {
		in.Close()
		close(closed)
	}})
	check(t, err)
	if err := in.Start(); err != nil && !errors.Is(err, driver.ErrClosed) {
		t.Fatal(err)
	}
	<-closed
	check(t, in.Close())
	if err := in.Start(); !errors.Is(err, driver.ErrClosed) {
		t.Errorf("Start after Close: %v", err)
	}
}

func TestServerRecordSuspended(t *testing.T) {
	srv := startServer(t)
	if srv.kind != "pulseaudio" {
		t.Skip("PipeWire ignores suspend requests for a running device")
	}
	b := testBackend(t)
	_, rec, lost := openIn(t, b, "out.monitor", 2)
	eventually(t, "audio", func() bool { return rec.len() > testRate })
	srv.pactl("suspend-sink", "out", "1")
	time.Sleep(700 * time.Millisecond) // the length of the gap
	srv.pactl("suspend-sink", "out", "0")
	n := rec.len()
	eventually(t, "audio again", func() bool { return rec.len() > n+testRate })
	if g := time.Duration(rec.gaps()) * time.Second / testRate; g < 600*time.Millisecond {
		t.Errorf("gap %v", g)
	}
	rec.checkSpan(t)
	notLost(t, lost)
}

// openLoop records what a sink plays.
func openLoop(t *testing.T, b driver.Backend, id string, ch int) (driver.Stream, *tape, chan error) {
	t.Helper()
	r := &tape{ch: ch}
	lost, lostCh := lostChan(t)
	s, err := b.OpenInput(context.Background(), driver.InputConfig{
		DeviceID: id, Loopback: true, Channels: ch, Capture: r.capture, OnLost: lost,
	})
	check(t, err)
	t.Cleanup(func() { s.Close() })
	check(t, s.Start())
	return s, r, lostCh
}

func TestServerLoopback(t *testing.T) {
	s := startServer(t)
	b := testBackend(t)
	loud := func(r *tape) func() bool {
		return func() bool {
			r.clear()
			time.Sleep(200 * time.Millisecond)
			return r.analyze().rms > 0.3
		}
	}
	for _, id := range []string{"", "out"} {
		for ch := 1; ch <= 2; ch++ {
			in, rec, lost := openLoop(t, b, id, ch)
			out, _, _ := openOut(t, b, "out", 2, 100*time.Millisecond)
			eventually(t, "the sound of the sink", loud(rec))
			notLost(t, lost)
			check(t, out.Close())
			check(t, in.Close())
		}
	}
	if _, err := b.OpenInput(context.Background(), driver.InputConfig{
		DeviceID: "none", Loopback: true, Channels: 1, Capture: (&tape{ch: 1}).capture, OnLost: func(error) {},
	}); !errors.Is(err, driver.ErrNoDevice) {
		t.Errorf("a sink that does not exist: %v", err)
	}

	// Another default sink ends the one that follows it, and no other.
	usb := s.load("module-null-sink sink_name=usb" + nullArgs)
	s.eventually("usb", func() bool { l, _ := s.try("list", "short", "sinks"); return strings.Contains(l, "\tusb\t") })
	_, _, follows := openLoop(t, b, "", 1)
	_, stays, lost := openLoop(t, b, "out", 1)
	s.pactl("set-default-sink", "usb")
	waitLost(t, follows, driver.ErrDeviceChanged)
	_, rec, _ := openLoop(t, b, "", 1)
	openOut(t, b, "usb", 2, 100*time.Millisecond)
	eventually(t, "the sound of the new default", loud(rec))
	notLost(t, lost)
	if stays.analyze().rms > 0.01 {
		t.Error("the sound of another sink was recorded")
	}

	// Without its sink it ends, and does not go on with a microphone.
	_, _, gone := openLoop(t, b, "usb", 1)
	s.pactl("unload-module", usb)
	waitLost(t, gone, driver.ErrNoDevice)

	// The one that follows the default goes on with the next, though for a
	// moment there may be none.
	usb = s.load("module-null-sink sink_name=usb" + nullArgs)
	s.eventually("usb", func() bool { l, _ := s.try("list", "short", "sinks"); return strings.Contains(l, "\tusb\t") })
	s.pactl("set-default-sink", "usb")
	s.eventually("the default", func() bool { d, _ := s.try("get-default-sink"); return strings.TrimSpace(d) == "usb" })
	_, _, next := openLoop(t, b, "", 1)
	s.pactl("unload-module", usb)
	waitLost(t, next, driver.ErrDeviceChanged)
}
