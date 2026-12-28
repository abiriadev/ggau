//go:build darwin

package coreaudio

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/ironpark/ggau/internal/driver"
)

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got error %v, want %v", err, want)
	}
}

// lost returns a LostFunc and the channel it reports on.
func lost() (driver.LostFunc, chan error) {
	c := make(chan error, 4)
	return func(err error) { c <- err }, c
}

func receive[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal("timed out")
		panic("unreachable")
	}
}

func TestDevices(t *testing.T) {
	f := newFake(t)
	b := f.backend()
	ctx := context.Background()
	out, err := b.Devices(ctx, driver.Output)
	check(t, err)
	want := []driver.DeviceInfo{
		{ID: "speaker", Name: "The speaker", Kind: driver.Output, Default: true},
		{ID: "usb", Name: "The usb", Kind: driver.Output},
	}
	if !slices.Equal(out, want) {
		t.Errorf("outputs %+v", out)
	}
	in, err := b.Devices(ctx, driver.Input)
	check(t, err)
	if want := []driver.DeviceInfo{{ID: "usb", Name: "The usb", Kind: driver.Input, Default: true}}; !slices.Equal(in, want) {
		t.Errorf("inputs %+v", in)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = b.Devices(canceled, driver.Input)
	wantErr(t, err, context.Canceled)
	check(t, b.Close())
	_, err = b.Devices(ctx, driver.Input)
	wantErr(t, err, driver.ErrClosed)
}

func TestReferenceStreams(t *testing.T) {
	f := newFake(t)
	// What the voice unit adds: to a device of unknown type, and to a headset.
	f.stream(speaker, scopeInput, 90, termUnknown, 2)
	f.stream(usb, scopeInput, 91, termHeadphones, 2)
	if n := f.sys.hal.channels(speaker, driver.Input); n != 2 {
		t.Errorf("before a voice unit: %d channels, want 2", n)
	}
	f.sys.hal.voice.Store(true)
	if n := f.sys.hal.channels(speaker, driver.Input); n != 0 {
		t.Errorf("the speaker has %d input channels", n)
	}
	if n := f.sys.hal.channels(usb, driver.Input); n != 1 {
		t.Errorf("the microphone has %d channels, want 1", n)
	}
}

func TestWatch(t *testing.T) {
	f := newFake(t)
	n := 0
	stop, err := f.backend().Watch(func() { n++ })
	check(t, err)
	f.changed(systemObject, propDevices, scopeGlobal)
	f.changed(systemObject, propDefaultInput, scopeGlobal)
	f.changed(systemObject, propDefaultOutput, scopeGlobal)
	stop()
	stop()
	f.changed(systemObject, propDevices, scopeGlobal)
	if n != 3 {
		t.Errorf("%d calls, want 3", n)
	}
}

func TestSplit(t *testing.T) {
	for _, c := range []struct {
		want         time.Duration
		cycle        int
		count, total int
	}{
		{0, 512, 4, 4800},
		{100 * time.Millisecond, 512, 4, 4800},
		{50 * time.Millisecond, 512, 4, 2400},
		{time.Millisecond, 512, 4, 1536},
		{time.Millisecond, 0, 4, 768},
		{200 * time.Millisecond, 512, 8, 9600},
		{time.Hour, 512, 16, 96000},
	} {
		n, size := split(c.want, c.cycle)
		if n != c.count || n*size != c.total {
			t.Errorf("%v, %d: %d x %d", c.want, c.cycle, n, size)
		}
	}
}

func TestOutput(t *testing.T) {
	f := newFake(t)
	renders := 0
	o := f.output(t, driver.OutputConfig{DeviceID: "usb", Buffer: 100 * time.Millisecond, Render: func(d []float32) {
		if len(d) != 2400 {
			t.Errorf("render of %d samples", len(d))
		}
		renders++
	}})
	if f.selected != "usb" {
		t.Errorf("queue on device %q", f.selected)
	}
	if d, ok := o.Latency(); !ok || d != 101*time.Millisecond {
		t.Errorf("latency before start %v %v", d, ok)
	}
	check(t, o.Start())
	check(t, o.Start())
	if renders != 4 || f.starts.Load() != 1 {
		t.Fatalf("%d renders, %d starts", renders, f.starts.Load())
	}
	f.played(1200)
	if d, _ := o.Latency(); renders != 5 || d.Round(time.Microsecond) != 76*time.Millisecond {
		t.Errorf("%d renders, latency %v, want 75ms of queue and 1ms of device", renders, d)
	}
	check(t, o.Stop())
	check(t, o.Stop())
	f.call(func() { onQueueOutput(f.handle, 1, f.bufs[0]) })
	if renders != 5 {
		t.Error("rendered after Stop")
	}
	check(t, o.Start())
	if renders != 9 {
		t.Errorf("%d renders after a restart, want 9", renders)
	}
	check(t, o.Close())
	check(t, o.Close())
	check(t, o.Stop())
	wantErr(t, o.Start(), driver.ErrClosed)
	if f.disposals.Load() != 1 {
		t.Errorf("%d disposals", f.disposals.Load())
	}
}

// A queue that ran dry skips what comes too late, so nothing may be rendered
// until it has caught up.
func TestOutputUnderrun(t *testing.T) {
	f := newFake(t)
	renders := 0
	o := f.output(t, driver.OutputConfig{Render: func(d []float32) {
		renders++
		for i := range d {
			d[i] = 1
		}
	}})
	check(t, o.Start())
	f.played(1200)
	f.played(14400) // the callback was away for 300ms
	if renders != 5 {
		t.Fatalf("%d renders, want 5", renders)
	}
	f.mu.Lock()
	last := f.queued[len(f.queued)-1]
	f.mu.Unlock()
	if d := last.samples(2400); d[0] != 0 || d[2399] != 0 {
		t.Error("the late buffer is not silent")
	}
	n := 0
	for ; renders == 5 && n < 100; n++ {
		f.played(0)
	}
	if n < 5 || n > 12 {
		t.Errorf("rendered again after %d buffers", n)
	}
}

func TestOpenErrors(t *testing.T) {
	f := newFake(t)
	b, ctx := f.backend(), context.Background()
	_, err := b.OpenOutput(ctx, driver.OutputConfig{DeviceID: "none", Channels: 2})
	wantErr(t, err, driver.ErrNoDevice)
	_, err = b.OpenInput(ctx, driver.InputConfig{DeviceID: "speaker", Channels: 1})
	wantErr(t, err, driver.ErrNoDevice)
	_, err = b.OpenOutput(ctx, driver.OutputConfig{Channels: 3})
	wantErr(t, err, driver.ErrUnsupported)
	f.u32s(systemObject, propDefaultInput, scopeGlobal, 0)
	_, err = b.OpenDuplex(ctx, driver.DuplexConfig{OutputChannels: 1})
	wantErr(t, err, driver.ErrNoDevice)

	o := f.output(t, driver.OutputConfig{})
	f.startStatus.Store(errPermissions)
	wantErr(t, o.Start(), driver.ErrBusy)
	f.startStatus.Store(0)
	check(t, o.Start())
}

func TestStopFromRender(t *testing.T) {
	for _, at := range []int{2, 6} { // while Start fills the queue, and later
		f := newFake(t)
		var o *output
		renders := 0
		o = f.output(t, driver.OutputConfig{Render: func([]float32) {
			if renders++; renders == at {
				check(t, o.Stop())
				wantErr(t, o.Start(), errInside)
				check(t, o.Close())
			}
		}})
		check(t, o.Start())
		for range 4 {
			f.played(1200)
		}
		check(t, o.Close()) // waits for the Close from Render
		if renders != at || f.disposals.Load() != 1 {
			t.Errorf("%d renders, want %d; %d disposals", renders, at, f.disposals.Load())
		}
	}
}

func TestCloseWaitsForRender(t *testing.T) {
	f := newFake(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	var done atomic.Bool
	o := f.output(t, driver.OutputConfig{Render: func([]float32) {
		if calls.Add(1) == 5 {
			close(entered)
			<-release
			done.Store(true)
		}
	}})
	check(t, o.Start())
	go f.played(1200)
	<-entered
	closed := make(chan struct{})
	go func() {
		o.Close()
		if !done.Load() {
			t.Error("Close returned during Render")
		}
		close(closed)
	}()
	close(release)
	receive(t, closed)
}

func TestDeviceRemoved(t *testing.T) {
	f := newFake(t)
	var o *output
	gone := make(chan error, 4)
	o = f.output(t, driver.OutputConfig{DeviceID: "usb", OnLost: func(err error) {
		o.Close()
		gone <- err
	}})
	check(t, o.Start())
	f.u32s(usb, propAlive, scopeGlobal, 0)
	f.changed(usb, propAlive, scopeGlobal)
	f.changed(usb, propAlive, scopeGlobal)
	wantErr(t, receive(t, gone), driver.ErrNoDevice)
	wantErr(t, o.Start(), driver.ErrClosed)
	if len(gone) != 0 {
		t.Error("lost twice")
	}
}

// The owner of a stopped stream learns of the loss when it starts it again.
func TestDeviceRemovedWhileStopped(t *testing.T) {
	f := newFake(t)
	onLost, c := lost()
	o := f.output(t, driver.OutputConfig{DeviceID: "usb", OnLost: onLost})
	f.u32s(usb, propAlive, scopeGlobal, 0)
	o.locked(o.check)
	for { // the loss is recorded by another goroutine
		o.mu.Lock()
		err := o.lost
		o.mu.Unlock()
		if err != nil {
			break
		}
		runtime.Gosched()
	}
	wantErr(t, o.Start(), driver.ErrNoDevice)
	if len(c) != 0 {
		t.Error("a stopped stream was reported lost")
	}
}

func TestDefaultMoves(t *testing.T) {
	for _, c := range []struct {
		name    string
		resumes bool
		running uint32
		lost    bool
	}{
		{"follows", true, 1, false},
		{"goes quiet", false, 1, true},
		{"stays behind", true, 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFake(t)
			onLost, gone := lost()
			o := f.output(t, driver.OutputConfig{OnLost: onLost})
			check(t, o.Start())
			f.u32s(systemObject, propDefaultOutput, scopeGlobal, usb)
			f.u32s(usb, propRunning, scopeGlobal, c.running)
			f.changed(systemObject, propDefaultOutput, scopeGlobal)
			guard := receive(t, f.guards)
			if c.resumes {
				f.played(1200)
			}
			guard()
			if c.lost {
				wantErr(t, receive(t, gone), driver.ErrDeviceChanged)
				return
			}
			o.mu.Lock()
			dev, losing := o.end.dev, o.losing.Load()
			o.mu.Unlock()
			if dev != usb || losing {
				t.Errorf("on device %d, lost %v", dev, losing)
			}
			// The listeners moved along.
			f.rate(usb, 44100)
			f.changed(usb, propRate, scopeGlobal)
			receive(t, f.guards)
			guard() // stopped, but too late to matter
			if o.losing.Load() {
				t.Error("an old timer ended the stream")
			}
		})
	}
}

func TestQueueFailure(t *testing.T) {
	f := newFake(t)
	onLost, gone := lost()
	o := f.output(t, driver.OutputConfig{OnLost: onLost})
	check(t, o.Start())
	f.enqueueStatus.Store(errQueueInvalidated)
	f.played(1200)
	wantErr(t, receive(t, gone), driver.ErrDeviceChanged)
	wantErr(t, o.Start(), driver.ErrDeviceChanged)
}

func TestInput(t *testing.T) {
	f := newFake(t)
	var got []driver.Captured
	s, err := f.backend().OpenInput(context.Background(), driver.InputConfig{Channels: 2, Capture: func(c driver.Captured) {
		c.Samples = slices.Clone(c.Samples)
		got = append(got, c)
	}})
	check(t, err)
	defer s.Close()
	if _, ok := s.Latency(); ok {
		t.Error("latency before any input")
	}
	check(t, s.Start())
	f.recorded(0, 0.5)
	f.pass(480)
	f.recorded(480, 0.5)
	f.pass(480 + 960)
	f.recorded(960+960, 0.5)
	if len(got) != 3 || got[0].Gap != 0 || got[1].Gap != 0 || got[2].Gap != 960 {
		t.Fatalf("%d blocks, gaps %d %d %d", len(got), got[0].Gap, got[1].Gap, got[2].Gap)
	}
	if len(got[0].Samples) != 960 || got[0].Samples[0] != 0.5 || got[0].Samples[959] != 0.5 {
		t.Error("the mono microphone is not on both channels")
	}
	if age := time.Since(got[2].Time); age < 22*time.Millisecond || age > 5*time.Second {
		t.Errorf("captured %v ago", age)
	}
	// 20ms in the queue and 2ms in the device.
	if d, ok := s.Latency(); !ok || d != 22*time.Millisecond {
		t.Errorf("latency %v %v", d, ok)
	}
}

func TestTimeline(t *testing.T) {
	const n = 480
	at := func(sample float64, ms int) *timeStamp {
		return &timeStamp{sample: sample, host: uint64(1e9 + ms*1e6), flags: stampSampleValid | stampHostValid}
	}
	var l timeline
	for i, c := range []struct {
		t    *timeStamp
		want int64
	}{
		{at(5000, 0), 0},
		{at(5480, 10), 0},
		{at(5961, 20), 0},   // rounding
		{at(7401, 50), 960}, // 20ms lost
		{at(0, 160), 4800},  // the clock started over after 100ms
		{at(480, 170), 0},   //
		{at(1e9, 180), 0},   // jumped, but no time passed
		{&timeStamp{}, 0},   // no information
		{&timeStamp{sample: 1e9 + n + 10, flags: stampSampleValid}, 10},
	} {
		if g := l.gap(c.t, n, 1); g != c.want {
			t.Errorf("%d: gap %d, want %d", i, g, c.want)
		}
	}
}

func TestRemix(t *testing.T) {
	if got := remix(make([]float32, 8), []float32{1, 2}, 1); !slices.Equal(got, []float32{1, 1, 2, 2}) {
		t.Error("to stereo:", got)
	}
	if got := remix(make([]float32, 8), []float32{1, 0, 0.5, 0.5}, 2); !slices.Equal(got, []float32{0.5, 0.5}) {
		t.Error("to mono:", got)
	}
}

func (f *fake) unitOut(n int, channels uint32) []float32 {
	d := make([]float32, n*int(channels))
	l := &bufferList{n: 1, buf: audioBuffer{channels: channels, size: uint32(len(d) * 4), data: unsafe.Pointer(&d[0])}}
	t := &timeStamp{host: f.host.Load() + uint64(10*time.Millisecond), flags: stampHostValid}
	f.call(func() { onUnitOutput(f.handle, nil, t, busOutput, uint32(n), l) })
	return d
}

func (f *fake) unitIn(sample float64, n uint32) {
	t := &timeStamp{sample: sample, host: f.host.Load() + uint64(duration(sample)), flags: stampSampleValid | stampHostValid}
	flags := new(uint32)
	f.call(func() { onUnitInput(f.handle, flags, t, busInput, n, nil) })
}

func TestDuplex(t *testing.T) {
	f := newFake(t)
	var got []driver.Captured
	d := f.duplex(t, driver.DuplexConfig{Capture: func(c driver.Captured) { got = append(got, c) },
		Render: func(d []float32) {
			for i := range d {
				d[i] = 0.5
			}
		}})
	if f.unitProps[unitDevice] == 0 || f.unitProps[propBufferFrames] != 480 {
		t.Errorf("unit properties %v", f.unitProps)
	}
	if out := f.unitOut(100, 1); out[0] != 0 {
		t.Error("sound before Start")
	}
	check(t, d.Start())
	for _, n := range []int{1, 480, 511, minFrames} {
		if out := f.unitOut(n, 1); out[0] != 0.5 || out[n-1] != 0.5 {
			t.Errorf("block of %d frames is not filled", n)
		}
	}
	// 10ms to the device, 2ms in the unit, 1ms in the device.
	if l, ok := d.Latency(); !ok || l != 13*time.Millisecond {
		t.Errorf("latency %v %v", l, ok)
	}
	f.unitIn(0, 480)
	f.unitIn(480, 511)
	f.unitIn(991, minFrames+1) // more than fits
	f.renderStatus.Store(-1)
	f.unitIn(991+minFrames+1, 512)
	f.renderStatus.Store(0)
	f.unitIn(991+minFrames+1+512, 480)
	if len(got) != 3 || len(got[1].Samples) != 511 || got[1].Gap != 0 {
		t.Fatalf("%d blocks", len(got))
	}
	if got[2].Gap != minFrames+1+512 {
		t.Errorf("gap %d", got[2].Gap)
	}
	check(t, d.Close())
	f.unitIn(0, 480)
	if out := f.unitOut(100, 1); out[0] != 0 || len(got) != 3 {
		t.Error("callbacks after Close reached the owner")
	}
}

func TestDuplexMixdown(t *testing.T) {
	f := newFake(t)
	f.stereoStatus.Store(-10868)
	d := f.duplex(t, driver.DuplexConfig{OutputChannels: 2, Render: func(d []float32) {
		for i := range d {
			d[i] = float32(i % 2)
		}
	}})
	check(t, d.Start())
	for _, v := range f.unitOut(minFrames, 1) {
		if v != 0.5 {
			t.Fatalf("sample %v, want 0.5", v)
		}
	}
}

func TestEcho(t *testing.T) {
	for _, c := range []struct {
		mode driver.EchoMode
		want driver.EchoState
	}{{driver.EchoPreferred, driver.EchoOn}, {driver.EchoRequired, driver.EchoOn}, {driver.EchoOff, driver.EchoDisabled}} {
		f := newFake(t)
		if got := f.duplex(t, driver.DuplexConfig{Echo: c.mode}).Echo(); got != c.want {
			t.Errorf("mode %v: %v, want %v", c.mode, got, c.want)
		}
	}
	f := newFake(t)
	f.unitProps[unitBypass] = 1 // the system bypasses it regardless
	_, err := f.backend().OpenDuplex(context.Background(), driver.DuplexConfig{OutputChannels: 1, Echo: driver.EchoRequired})
	wantErr(t, err, driver.ErrUnsupported)
	if f.disposals.Load() != 1 {
		t.Error("the unit was not disposed of")
	}
	if got := f.duplex(t, driver.DuplexConfig{}).Echo(); got != driver.EchoDisabled {
		t.Errorf("echo %v", got)
	}
}

func TestDuplexLost(t *testing.T) {
	for _, c := range []struct {
		name string
		cfg  driver.DuplexConfig
		do   func(*fake)
		want error
	}{
		{"default output moves", driver.DuplexConfig{}, func(f *fake) {
			f.u32s(systemObject, propDefaultOutput, scopeGlobal, usb)
			f.changed(systemObject, propDefaultOutput, scopeGlobal)
		}, driver.ErrDeviceChanged},
		{"default input removed", driver.DuplexConfig{}, func(f *fake) {
			f.u32s(usb, propAlive, scopeGlobal, 0)
			f.changed(usb, propAlive, scopeGlobal)
		}, driver.ErrDeviceChanged},
		{"chosen input removed", driver.DuplexConfig{InputID: "usb"}, func(f *fake) {
			f.u32s(usb, propAlive, scopeGlobal, 0)
			f.changed(usb, propAlive, scopeGlobal)
		}, driver.ErrNoDevice},
		{"rate changes", driver.DuplexConfig{OutputID: "speaker"}, func(f *fake) {
			f.rate(speaker, 24000)
			f.changed(speaker, propRate, scopeGlobal)
		}, driver.ErrDeviceChanged},
		{"input fails for a second", driver.DuplexConfig{}, func(f *fake) {
			f.renderStatus.Store(-10863)
			for i := range 100 {
				f.unitIn(float64(480*i), 480)
			}
		}, driver.ErrDeviceChanged},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFake(t)
			onLost, gone := lost()
			c.cfg.OnLost = onLost
			d := f.duplex(t, c.cfg)
			check(t, d.Start())
			f.changed(speaker, propRate, scopeGlobal) // nothing really changed
			c.do(f)
			wantErr(t, receive(t, gone), c.want)
			if f.stops.Load() != 1 {
				t.Errorf("%d stops before OnLost", f.stops.Load())
			}
		})
	}
}

func TestAuthorize(t *testing.T) {
	const none = -1
	for _, c := range []struct {
		name           string
		status, answer int // answer: 1 yes, 0 no
		asker          asker
		want           error
	}{
		{"allowed", micAllowed, none, asker{}, nil},
		{"denied", micDenied, none, asker{}, driver.ErrPermission},
		{"restricted", micRestricted, none, asker{}, driver.ErrPermission},
		{"granted now", micUndecided, 1, asker{bundled: true, explains: true}, nil},
		{"refused now", micUndecided, 0, asker{bundled: true, explains: true}, driver.ErrPermission},
		{"app without a description", micUndecided, none, asker{path: "/A.app", bundled: true}, driver.ErrPermission},
		{"in Terminal", micUndecided, 1, asker{path: "/System/Applications/Utilities/Terminal.app", bundled: true}, nil},
		{"plain program", micUndecided, 1, asker{path: "/usr/bin/tool"}, nil},
	} {
		m := &microphone{load: func() (*captureAPI, error) {
			return &captureAPI{
				status: func() int { return c.status },
				asker:  func() asker { return c.asker },
				request: func(answer func(bool)) {
					if c.answer == none {
						t.Errorf("%s: asked", c.name)
					}
					go answer(c.answer == 1)
				},
			}, nil
		}}
		if err := m.authorize(context.Background()); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
}

func TestAuthorizeCanceled(t *testing.T) {
	f := newFake(t)
	ctx, cancel := context.WithCancel(context.Background())
	var answer func(bool)
	f.sys.mic.load = func() (*captureAPI, error) {
		return &captureAPI{
			status:  func() int { return micUndecided },
			asker:   func() asker { return asker{} },
			request: func(fn func(bool)) { answer = fn; cancel() },
		}, nil
	}
	_, err := f.backend().OpenInput(ctx, driver.InputConfig{Channels: 1})
	wantErr(t, err, context.Canceled)
	answer(true) // the user answers after all
	if f.handle != 0 {
		t.Error("a queue was opened")
	}
}

type closer struct {
	driver.Stream
	closed chan struct{}
}

func (c closer) Close() error { close(c.closed); return nil }

func TestLateOpenIsClosed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	release, s := make(chan struct{}), closer{closed: make(chan struct{})}
	cancel()
	got, err := open(ctx, func() (driver.Stream, error) {
		<-release
		return s, nil
	})
	wantErr(t, err, context.Canceled)
	if got != nil {
		t.Error("returned a stream")
	}
	close(release)
	receive(t, s.closed)
}

func TestBundleOf(t *testing.T) {
	for exe, want := range map[string]string{
		"/Applications/A.app/Contents/MacOS/A":                        "/Applications/A.app",
		"/Applications/A.app/Contents/Helpers/B.app/Contents/MacOS/B": "/Applications/A.app/Contents/Helpers/B.app",
		"/usr/local/bin/tool":                                         "",
		"":                                                            "",
	} {
		if got, ok := bundleOf(exe); got != want || ok != (want != "") {
			t.Errorf("%s: %q %v", exe, got, ok)
		}
	}
}

func TestFailure(t *testing.T) {
	for st, want := range map[int32]error{
		errBadDevice: driver.ErrNoDevice, errQueueInvalidDevice: driver.ErrNoDevice, errPermissions: driver.ErrBusy,
		errQueuePermissions: driver.ErrPermission, errQueueInvalidated: driver.ErrDeviceChanged,
	} {
		wantErr(t, failure("x", st), want)
	}
	if s := failure("x", 'n'<<24|'o'<<16|'p'<<8|'e').Error(); s != "coreaudio: x: status 'nope'" {
		t.Error(s)
	}
	if s := failure("x", -50).Error(); s != "coreaudio: x: status -50" {
		t.Error(s)
	}
	if failure("x", 0) != nil {
		t.Error("status 0 is an error")
	}
}

// Calls from every side at once must neither race nor deadlock.
func TestConcurrentControl(t *testing.T) {
	f := newFake(t)
	var o *output
	var n atomic.Int32
	o = f.output(t, driver.OutputConfig{Render: func([]float32) {
		if n.Add(1)%7 == 0 {
			o.Stop()
		}
	}})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 200 {
				o.Start()
				o.Latency()
				o.Stop()
			}
		})
	}
	wg.Go(func() {
		for range 2000 {
			f.played(0)
		}
	})
	wg.Go(func() {
		for range 200 {
			f.changed(speaker, propRate, scopeGlobal)
		}
	})
	wg.Wait()
	check(t, o.Close())
	if f.disposals.Load() != 1 {
		t.Error("not disposed of once")
	}
}

// The parts of a callback that are ours do not allocate. purego's own dispatch
// into Go does.
func TestCallbacksDoNotAllocate(t *testing.T) {
	real, err := loadSystem()
	check(t, err)
	f := newFake(t)
	f.sys.ticks = real.ticks
	o := f.output(t, driver.OutputConfig{})
	o.sys.queues.enqueueAt = func(*scratch, uintptr, *queueBuffer, *timeStamp) int32 { return 0 }
	check(t, o.Start())
	b, h := f.bufs[0], f.handle
	allocs := map[string]float64{}
	allocs["output"] = testing.AllocsPerRun(100, func() { onQueueOutput(h, 1, b) })

	f = newFake(t)
	f.sys.ticks = real.ticks
	d := f.duplex(t, driver.DuplexConfig{})
	check(t, d.Start())
	buf := make([]float32, 480)
	l := &bufferList{n: 1, buf: audioBuffer{channels: 1, size: 1920, data: unsafe.Pointer(&buf[0])}}
	ts := &timeStamp{flags: stampSampleValid | stampHostValid, host: real.ticks()}
	flags := new(uint32)
	allocs["voice output"] = testing.AllocsPerRun(100, func() { onUnitOutput(f.handle, flags, ts, 0, 480, l) })
	allocs["voice input"] = testing.AllocsPerRun(100, func() { onUnitInput(f.handle, flags, ts, 1, 480, nil) })

	// The real calls made from callbacks, on a unit and a queue that do not exist.
	q, a := new(queueBuffer), new(scratch)
	allocs["system calls"] = testing.AllocsPerRun(100, func() {
		real.units.render(a, 0, flags, ts, 1, 480, l)
		real.queues.now(a, 0, ts)
		real.queues.enqueue(a, 0, q)
		real.queues.enqueueAt(a, 0, q, ts)
	})
	for name, n := range allocs {
		if n > 1 { // the race detector makes purego's sync.Pool forget at random
			t.Errorf("%s: %v allocations", name, n)
		}
	}
}

func TestHandleTable(t *testing.T) {
	var tab handleTable[int]
	if tab.get(0) != nil || tab.get(1) != nil {
		t.Fatal("empty table returned non-nil")
	}
	a, b := 1, 2
	h1 := tab.add(&a)
	if tab.get(h1) != &a || tab.len() != 1 {
		t.Fatalf("get(%d) = %v, len = %d", h1, tab.get(h1), tab.len())
	}
	tab.remove(h1)
	if tab.get(h1) != nil || tab.len() != 0 {
		t.Fatalf("removed handle still found: %v", tab.get(h1))
	}
	// Slot reuse must bump generation so h1 never resolves to b.
	h2 := tab.add(&b)
	if h2 == h1 || tab.get(h1) != nil || tab.get(h2) != &b {
		t.Fatalf("stale handle collision: h1=%#x h2=%#x get(h1)=%v get(h2)=%v", h1, h2, tab.get(h1), tab.get(h2))
	}
	if n := testing.AllocsPerRun(100, func() { _ = tab.get(h2) }); n != 0 {
		t.Fatalf("get allocated %v times", n)
	}
	tab.remove(h2)
	tab.remove(h2) // idempotent
	if tab.len() != 0 {
		t.Fatalf("len = %d", tab.len())
	}
}
