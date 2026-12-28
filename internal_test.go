package ggau

import (
	"context"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
)

func TestProcRaiser(t *testing.T) {
	const normal = 8
	for name, c := range map[string]struct {
		start  int
		meddle int // what the app sets meanwhile, if not 0
		after  int
		normal bool // ended by reset
	}{
		"default":           {normal, 0, normal, true},
		"app's choice":      {4, 0, 4, false},
		"changed meanwhile": {normal, 3, 3, false},
	} {
		now, wasReset := c.start, false
		r := procRaiser{
			get:   func() int { return now },
			set:   func(n int) { now, wasReset = n, false },
			reset: func() { now, wasReset = normal, true },
		}
		first, second := r.raise(), r.raise()
		if now != c.start+extraProcs {
			t.Fatalf("%s: raised to %d", name, now)
		}
		if c.meddle != 0 {
			now = c.meddle
		}
		first()
		first() // counts once
		if c.meddle == 0 && now != c.start+extraProcs {
			t.Fatalf("%s: lowered too early", name)
		}
		second()
		if now != c.after || wasReset != c.normal {
			t.Fatalf("%s: ended with %d, reset %v", name, now, wasReset)
		}
	}
}

func TestUnusedEngineOpensNothing(t *testing.T) {
	e := newEngine(Config{}, func() (driver.Backend, error) {
		t.Error("the backend was opened")
		return nil, ErrUnsupported
	})
	e.out = newOutput(e)
	NewBus("bus")
	e.NewPlayer(&clipSource{clip: &Clip{channels: 1}})
	e.Close()
	if _, err := e.Devices(t.Context(), Output); err != ErrClosed {
		t.Fatal(err)
	}
}

type fakeIncompleteBackend struct {
	incomplete atomic.Bool
}

func (*fakeIncompleteBackend) Name() string { return "fake" }
func (*fakeIncompleteBackend) Close() error { return nil }
func (b *fakeIncompleteBackend) Devices(ctx context.Context, kind driver.Kind) ([]driver.DeviceInfo, error) {
	list, _, err := b.ListDevices(ctx, kind)
	return list, err
}
func (b *fakeIncompleteBackend) ListDevices(_ context.Context, kind driver.Kind) ([]driver.DeviceInfo, bool, error) {
	if b.incomplete.Load() {
		return nil, true, nil
	}
	return []driver.DeviceInfo{{ID: "def", Name: "Default", Kind: kind, Default: true}}, false, nil
}
func (*fakeIncompleteBackend) Watch(func()) (func(), error) { return nil, driver.ErrUnsupported }
func (*fakeIncompleteBackend) OpenOutput(context.Context, driver.OutputConfig) (driver.Stream, error) {
	return nil, driver.ErrUnsupported
}
func (*fakeIncompleteBackend) OpenInput(context.Context, driver.InputConfig) (driver.Stream, error) {
	return nil, driver.ErrUnsupported
}
func (*fakeIncompleteBackend) OpenDuplex(context.Context, driver.DuplexConfig) (driver.Duplex, error) {
	return nil, driver.ErrUnsupported
}

func TestDeviceListIncomplete(t *testing.T) {
	fb := &fakeIncompleteBackend{}
	fb.incomplete.Store(true)
	e := newEngine(Config{}, func() (driver.Backend, error) { return fb, nil })
	e.sync = true
	e.out = newOutput(e)
	defer e.Close()

	list, err := e.Devices(t.Context(), Output)
	if err != nil || !list.Incomplete || len(list.Devices) != 0 {
		t.Fatalf("incomplete list = %+v, err=%v", list, err)
	}
	fb.incomplete.Store(false)
	list, err = e.Devices(t.Context(), Output)
	if err != nil || list.Incomplete || len(list.Devices) != 1 {
		t.Fatalf("complete list = %+v, err=%v", list, err)
	}
	def, ok := list.Default()
	if !ok || def.ID != "def" {
		t.Fatalf("Default = (%+v, %v)", def, ok)
	}
}

// TestCallbacksDoNotAllocate calls the callbacks as a driver would, with all
// kinds of work going on.
func TestCallbacksDoNotAllocate(t *testing.T) {
	e := New(Config{})
	c, _ := NewClip(make([]float32, 100*rate), Format{SampleRate: rate, Channels: 1})
	bus := NewBus("bus")

	m := e.out.mixer
	m.kick = func() {} // no device
	m.fed = make(chan struct{}, 1)
	m.flow(true)
	p := e.NewPlayer(c.Source(), OnBus(bus))
	p.Play()
	e.Play(c, WithVolume(0.5))
	for p.seg.Load() == nil || p.seg.Load().waiting(0) < readAhead {
		<-m.fed
	}
	out := make([]float32, 2*512)
	n := 0
	step := func() {
		n++
		e.out.render(out)
	}
	if a := testing.AllocsPerRun(200, step); a != 0 { // runs dry on the way
		t.Errorf("render allocates %v times", a)
	}
	p.Pause()
	bus.SetVolume(0.5)
	if a := testing.AllocsPerRun(5, step); a != 0 {
		t.Errorf("render allocates %v times while pausing", a)
	}

	s := &Session{eng: e, mixer: newMixer(false)}
	s.out.init()
	recs := []*Recorder{
		newRecorder(e, nil, Format{SampleRate: rate, Channels: 1}),
		newRecorder(e, nil, Format{SampleRate: 16000, Channels: 1}),
	}
	s.recs.store(recs)
	in := driver.Captured{Samples: make([]float32, 512), Time: time.Now(), Gap: 1}
	if a := testing.AllocsPerRun(200, func() { // overflows on the way
		s.muted.Store(n%7 < 3)
		n++
		s.capture(in, 0)
		s.render(out)
		if n%3 == 0 {
			s.out.ring.Write(out)
		}
	}); a != 0 {
		t.Errorf("session callbacks allocate %v times", a)
	}
	p.Close()
}

func TestMarks(t *testing.T) {
	var q marks
	if _, _, ok := q.find(0, 0); ok {
		t.Fatal("found nothing")
	}
	for i := range int64(100) {
		q.add(i*10, i*10, 1, 0, i%2 == 0) // moves for 10, then stands and skips 10
	}
	for _, c := range []struct{ now, pos int64 }{{985, 985}, {995, 990}, {2000, 990}, {0, 690}} {
		if pos, _, ok := q.find(c.now, 1); !ok || pos < c.pos-10 || pos > c.pos {
			t.Errorf("at %d: %d %v, want %d", c.now, pos, ok, c.pos)
		}
	}
	if _, _, ok := q.find(5000, 2); ok {
		t.Fatal("found a generation that was not heard")
	}
}

func TestLongTimes(t *testing.T) {
	const year = 365 * 24 * time.Hour
	if n := toFrames(year); toTime(n) != year || n != 365*24*3600*rate {
		t.Fatal(n, toTime(n))
	}
	for _, n := range []int64{1, 7, 47999, 1<<40 + 1} {
		if framesAt(timeAt(n, 44100), 44100) != n {
			t.Fatal(n)
		}
	}
	if n := rescale(1<<40, 44100, 48000); n != 1196747349960 {
		t.Fatal(n)
	}
}

// TestBusesAreForgotten checks that mixing does not get slower with every bus
// ever used, and that a bus is the same when it is used again.
func TestBusesAreForgotten(t *testing.T) {
	e := New(Config{})
	m := e.out.mixer
	m.kick = func() {} // no device
	m.flow(true)
	c, _ := NewClip(make([]float32, 100), Format{SampleRate: rate, Channels: 1})
	one := c.samples
	for i := range one {
		one[i] = 0.5
	}
	bus := NewBus("bus")
	out := make([]float32, 2*480)
	play := func(b *Bus) {
		e.Play(c, OnBus(b))
		m.mix(out)
	}
	rest := func() {
		for range 3 {
			m.tick()
			m.mix(out)
		}
		m.tick()
	}
	for range 100 {
		play(NewBus("scene"))
	}
	play(bus)
	bus.FadeTo(0.5, time.Minute)
	rest()
	if n := len(m.strips.load()); n != 1 {
		t.Fatalf("%d strips are left", n)
	}
	if len(bus.strips) != 0 || bus.Level() != (Level{}) {
		t.Fatal("the bus still knows its strip")
	}
	play(bus)
	if out[0] != 0.25 || out[199] != 0.25 {
		t.Fatalf("volume of the bus is %v, then %v", out[0]/0.5, out[199]/0.5)
	}
}

// TestNothingOldAfterStop stops and starts a session's output while its mixer
// is at work.
func TestNothingOldAfterStop(t *testing.T) {
	s := &Session{mixer: newMixer(false)}
	s.mixer.fed = make(chan struct{}, 1)
	s.out.init()
	quit := make(chan struct{})
	mixing := make(chan struct{})
	go func() {
		defer close(mixing)
		for !isClosed(quit) {
			s.fill(time.Now())
			runtime.Gosched()
		}
	}()
	for range 500 {
		s.flow(true)
		for s.out.ring.Len() == 0 {
			runtime.Gosched()
		}
		s.flow(false)
		runtime.Gosched()
		if n := s.out.ring.Len(); n > 0 {
			t.Fatalf("%d old samples are left", n)
		}
	}
	close(quit)
	<-mixing
}

func TestEventQueueReclaimsMemory(t *testing.T) {
	var q events
	gate := make(chan struct{})
	seen := make(chan struct{}, 100)
	cancel := q.subscribe(nil, func(Event) {
		<-gate
		seen <- struct{}{}
	})
	defer cancel()
	q.emit(DevicesChanged{})
	for range 80 {
		q.emit(DevicesChanged{})
	}
	close(gate)
	for range 81 {
		<-seen
	}
	q.mu.Lock()
	s := q.subs[0]
	for s.running {
		q.mu.Unlock()
		runtime.Gosched()
		q.mu.Lock()
	}
	if len(s.queue) != 0 || cap(s.queue) > 64 {
		t.Fatalf("queue not reclaimed: len=%d cap=%d", len(s.queue), cap(s.queue))
	}
	q.mu.Unlock()
}
