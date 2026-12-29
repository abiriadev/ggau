// Package ggautest runs ggau without audio hardware. A [World] has virtual
// speakers and microphones and a clock that moves only when told to, so tests
// can compare what is played and recorded sample by sample.
//
//	w := ggautest.NewWorld()
//	eng := w.Engine(ggau.Config{})
//	defer eng.Close()
//	eng.Play(clip)
//	w.Advance(100 * time.Millisecond)
//	heard := w.Speaker("").Take()
//
// Engine makes output independent of goroutine timing: Advance waits for the
// sources of playing players and for the sinks of recordings, so these must
// not block forever. AsyncEngine behaves as on real hardware instead. Use it
// inside a testing/synctest bubble with [World.Run] to keep such tests fast and
// deterministic too.
package ggautest

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/internal/bridge"
	"github.com/ggstaxx/ggau/internal/driver"
)

// Rate is the sample rate of everything in a World.
const Rate = driver.SampleRate

// World is a set of virtual devices with a common clock. Its methods may be
// called from any goroutine, but Advance only from one at a time.
type World struct {
	advance sync.Mutex

	mu       sync.Mutex
	begin    time.Time
	frames   int64 // clock
	rest     time.Duration
	blocks   []int
	turn     int
	devices  []*device
	streams  []*stream
	watchers map[int]func()
	watchID  int
	noWatch  bool
	moves    bool // streams follow the default device
	denied   bool
	failures []error
	held     chan struct{}
	echo     driver.EchoState
}

type device struct {
	kind   driver.Kind
	id     string
	normal bool
	gone   bool
	opens  int

	// Speakers.
	heard   []float32 // stereo
	latency time.Duration
	blind   bool // latency is unknown

	// Microphones.
	input []float32 // mono, yet to be heard
	drop  int       // frames to lose
}

// NewWorld returns a world with a speaker "speaker" and a microphone
// "microphone", both the default of their kind.
func NewWorld() *World {
	w := &World{
		begin:    time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		blocks:   []int{480},
		watchers: map[int]func(){},
		echo:     driver.EchoOn,
	}
	w.AddSpeaker("speaker")
	w.AddMicrophone("microphone")
	return w
}

// Engine returns an engine on this world whose results do not depend on
// goroutine timing.
func (w *World) Engine(c ggau.Config) *ggau.Engine {
	return bridge.NewEngine(c, bridge.Options{Backend: (*backend)(w), Synchronous: true}).(*ggau.Engine)
}

// AsyncEngine returns an engine that never waits for sources and sinks.
func (w *World) AsyncEngine(c ggau.Config) *ggau.Engine {
	return bridge.NewEngine(c, bridge.Options{Backend: (*backend)(w)}).(*ggau.Engine)
}

// SetBlocks sets how many frames the callbacks handle, in turn. The default is
// always 480.
func (w *World) SetBlocks(frames ...int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.blocks, w.turn = slices.Clone(frames), 0
}

// Now is the world's time, which captured audio is stamped with.
func (w *World) Now() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.now()
}

func (w *World) now() time.Time { return w.begin.Add(duration(w.frames)) }

func duration(frames int64) time.Duration {
	return time.Duration(frames/Rate)*time.Second + time.Duration(frames%Rate)*time.Second/Rate
}

// Advance lets the time d pass on all devices. Fractions of a frame are kept
// for the next call.
func (w *World) Advance(d time.Duration) {
	w.mu.Lock()
	d += w.rest
	n := int64(d/time.Second)*Rate + int64(d%time.Second)*Rate/int64(time.Second)
	w.rest = d - duration(n)
	w.mu.Unlock()
	w.AdvanceFrames(int(n))
}

// AdvanceFrames is Advance for a number of frames.
func (w *World) AdvanceFrames(n int) {
	w.advance.Lock()
	defer w.advance.Unlock()
	for n > 0 {
		w.mu.Lock()
		k := min(n, max(w.blocks[w.turn%len(w.blocks)], 1))
		w.turn++
		w.mu.Unlock()
		w.step(k)
		n -= k
	}
}

// Run advances in real time, or in the bubble's time inside a
// testing/synctest bubble, so that goroutines with timers keep up.
func (w *World) Run(d time.Duration) {
	const step = 10 * time.Millisecond
	for ; d > 0; d -= step {
		w.Advance(min(d, step))
		time.Sleep(min(d, step))
	}
}

// step moves the clock by one callback.
func (w *World) step(n int) {
	w.mu.Lock()
	type job struct {
		s       *stream
		in      *driver.Captured
		speaker *device // where s was when the callback began
	}
	at := w.now()
	mics := map[*device][]float32{}
	speakers := map[*device][]float32{}
	for _, d := range w.devices {
		if d.kind == driver.Output {
			speakers[d] = make([]float32, 2*n)
			continue
		}
		in := make([]float32, n)
		d.input = d.input[copy(in, d.input):]
		lost := min(d.drop, n)
		d.drop -= lost
		mics[d] = in[lost:]
	}
	var jobs []job
	for _, s := range w.streams {
		if !s.running || s.lost || s.unplugged() {
			continue
		}
		j := job{s: s, speaker: s.speaker}
		if s.mic != nil {
			in := mics[s.mic]
			lost := n - len(in)
			s.gap += int64(lost)
			if len(in) > 0 {
				j.in = &driver.Captured{Samples: in, Gap: s.gap, Time: at.Add(duration(int64(lost)))}
				if s.channels == 2 {
					j.in.Samples = double(in)
				}
				s.gap = 0
			}
		}
		jobs = append(jobs, j)
	}
	w.mu.Unlock()

	for _, j := range jobs {
		var out []float32
		if j.s.loop {
			continue // until all have played
		}
		if j.speaker != nil {
			out = make([]float32, 2*n)
		}
		if j.s.call(j.in, out) && j.speaker != nil {
			for i, v := range out {
				speakers[j.speaker][i] += v
			}
		}
	}

	for _, j := range jobs {
		if j.s.loop {
			x := slices.Clone(speakers[j.speaker])
			if j.s.channels == 1 {
				for i := range n {
					x[i] = (x[2*i] + x[2*i+1]) / 2
				}
				x = x[:n]
			}
			j.s.call(&driver.Captured{Samples: x, Time: at}, nil)
		}
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	w.frames += int64(n)
	for d, out := range speakers {
		d.heard = append(d.heard, out...)
	}
}

func double(mono []float32) []float32 {
	s := make([]float32, 0, 2*len(mono))
	for _, v := range mono {
		s = append(s, v, v)
	}
	return s
}

// AddSpeaker plugs in a speaker. The first becomes the default.
func (w *World) AddSpeaker(id string) *Speaker {
	return &Speaker{w, w.plug(driver.Output, id)}
}

// AddMicrophone plugs in a microphone. The first becomes the default.
func (w *World) AddMicrophone(id string) *Microphone {
	return &Microphone{w, w.plug(driver.Input, id)}
}

func (w *World) plug(kind driver.Kind, id string) *device {
	w.mu.Lock()
	d := &device{kind: kind, id: id, normal: w.normal(kind) == nil}
	w.devices = append(w.devices, d)
	w.mu.Unlock()
	w.notify()
	return d
}

// Remove unplugs a device. Its streams end, and another device of the same
// kind, if any, becomes the default.
func (w *World) Remove(id string) {
	w.mu.Lock()
	var victims []*stream
	for i, d := range w.devices {
		if d.id != id {
			continue
		}
		w.devices = slices.Delete(w.devices, i, i+1)
		d.gone = true
		victims = w.on(d)
		if next := w.first(d.kind); d.normal && next != nil {
			next.normal = true
		}
		break
	}
	w.mu.Unlock()
	lose(victims, fmt.Errorf("%s was removed: %w", id, driver.ErrNoDevice))
	w.notify()
}

// SetDefault makes a device the default of its kind.
func (w *World) SetDefault(id string) {
	w.mu.Lock()
	var stale []*stream
	if d := w.find(id); d != nil {
		if old := w.normal(d.kind); old != nil && old != d {
			old.normal = false
			stale = slices.DeleteFunc(w.on(old), func(s *stream) bool { return !s.follows[d.kind] })
			if w.moves && !old.gone {
				for _, s := range stale {
					s.move(d)
				}
				stale = nil
			}
		}
		d.normal = true
	}
	w.mu.Unlock()
	lose(stale, driver.ErrDeviceChanged)
	w.notify()
}

// Break makes the streams on a device fail with err, though it stays present.
func (w *World) Break(id string, err error) {
	w.mu.Lock()
	var victims []*stream
	if d := w.find(id); d != nil {
		victims = w.on(d)
	}
	w.mu.Unlock()
	lose(victims, err)
}

// DenyMicrophone makes opening a microphone fail with ggau.ErrPermission.
func (w *World) DenyMicrophone(deny bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.denied = deny
}

// FailOpens makes the next attempts to open a stream fail with these errors,
// one each.
func (w *World) FailOpens(errs ...error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.failures = append(w.failures, errs...)
}

// HoldOpens makes attempts to open a stream wait until release is called or
// they are canceled, like a permission prompt. Use it with AsyncEngine.
func (w *World) HoldOpens() (release func()) {
	held := make(chan struct{})
	w.mu.Lock()
	w.held = held
	w.mu.Unlock()
	return sync.OnceFunc(func() {
		w.mu.Lock()
		if w.held == held {
			w.held = nil
		}
		w.mu.Unlock()
		close(held)
	})
}

// SetEcho sets the state that sessions report from now on. The default is
// ggau.EchoActive, unless a session turns echo cancellation off.
func (w *World) SetEcho(s ggau.EchoState) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.echo = driver.EchoState(s)
}

// SetFollow says whether streams move along when the default device changes,
// as on some systems. Otherwise they are lost and have to be opened again.
func (w *World) SetFollow(on bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.moves = on
}

// SetNotify says whether the system tells when the list of devices changes.
// Set it before using an engine.
func (w *World) SetNotify(on bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.noWatch = !on
}

func (w *World) find(id string) *device {
	for _, d := range w.devices {
		if d.id == id {
			return d
		}
	}
	return nil
}

func (w *World) first(kind driver.Kind) *device {
	for _, d := range w.devices {
		if d.kind == kind {
			return d
		}
	}
	return nil
}

func (w *World) normal(kind driver.Kind) *device {
	for _, d := range w.devices {
		if d.kind == kind && d.normal {
			return d
		}
	}
	return nil
}

// on lists the open streams of a device.
func (w *World) on(d *device) (ss []*stream) {
	for _, s := range w.streams {
		if s.mic == d || s.speaker == d {
			ss = append(ss, s)
		}
	}
	return ss
}

func (w *World) notify() {
	w.mu.Lock()
	fns := make([]func(), 0, len(w.watchers))
	for _, fn := range w.watchers {
		fns = append(fns, fn)
	}
	w.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// Speaker is a virtual output device.
type Speaker struct {
	w *World
	d *device
}

// Speaker returns the speaker with this ID, or the default one if id is empty.
// It returns nil if there is none.
func (w *World) Speaker(id string) *Speaker {
	if d := w.lookUp(driver.Output, id); d != nil {
		return &Speaker{w, d}
	}
	return nil
}

func (w *World) lookUp(kind driver.Kind, id string) *device {
	w.mu.Lock()
	defer w.mu.Unlock()
	if id == "" {
		return w.normal(kind)
	}
	if d := w.find(id); d != nil && d.kind == kind {
		return d
	}
	return nil
}

// Take returns the stereo audio since the last Take and forgets it. It covers
// all the time that passed: silence where nothing was played.
func (s *Speaker) Take() []float32 {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	h := s.d.heard
	s.d.heard = nil
	return h
}

// SetLatency sets how late the device says its sound is. It does not shift
// what Take returns. known false stands for a system that cannot tell.
func (s *Speaker) SetLatency(d time.Duration, known bool) {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	s.d.latency, s.d.blind = d, !known
}

// Running reports whether a stream is running on the device.
func (s *Speaker) Running() bool { return s.w.isRunning(s.d) }

// Opens counts the streams opened on the device so far.
func (s *Speaker) Opens() int { return s.w.opensOf(s.d) }

// Microphone is a virtual input device. It hears silence unless fed.
type Microphone struct {
	w *World
	d *device
}

// Microphone returns the microphone with this ID, or the default one if id is
// empty. It returns nil if there is none.
func (w *World) Microphone(id string) *Microphone {
	if d := w.lookUp(driver.Input, id); d != nil {
		return &Microphone{w, d}
	}
	return nil
}

// Feed queues mono audio for the microphone to hear, whether or not anything
// is recording by then.
func (m *Microphone) Feed(samples []float32) {
	m.w.mu.Lock()
	defer m.w.mu.Unlock()
	m.d.input = append(m.d.input, samples...)
}

// Lose makes the system lose the next frames, as when it is overloaded.
func (m *Microphone) Lose(frames int) {
	m.w.mu.Lock()
	defer m.w.mu.Unlock()
	m.d.drop += frames
}

// Running reports whether a stream is running on the device.
func (m *Microphone) Running() bool { return m.w.isRunning(m.d) }

// Opens counts the streams opened on the device so far.
func (m *Microphone) Opens() int { return m.w.opensOf(m.d) }

func (w *World) isRunning(d *device) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.ContainsFunc(w.on(d), func(s *stream) bool { return s.running && !s.lost })
}

func (w *World) opensOf(d *device) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return d.opens
}

// backend is the driver side of a World.
type backend World

func (b *backend) world() *World { return (*World)(b) }

func (b *backend) Name() string { return "ggautest" }

func (b *backend) Close() error { return nil }

func (b *backend) Devices(_ context.Context, kind driver.Kind) ([]driver.DeviceInfo, error) {
	w := b.world()
	w.mu.Lock()
	defer w.mu.Unlock()
	var infos []driver.DeviceInfo
	for _, d := range w.devices {
		if d.kind == kind {
			infos = append(infos, driver.DeviceInfo{ID: d.id, Name: d.id, Kind: kind, Default: d.normal})
		}
	}
	return infos, nil
}

func (b *backend) Watch(fn func()) (func(), error) {
	w := b.world()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.noWatch {
		return nil, driver.ErrUnsupported
	}
	id := w.watchID
	w.watchID++
	w.watchers[id] = fn
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(w.watchers, id)
	}, nil
}

func (b *backend) OpenOutput(ctx context.Context, c driver.OutputConfig) (driver.Stream, error) {
	s := &stream{render: c.Render, onLost: c.OnLost, channels: c.Channels}
	return s, b.open(ctx, s, nil, &c.DeviceID)
}

func (b *backend) OpenInput(ctx context.Context, c driver.InputConfig) (driver.Stream, error) {
	s := &stream{capture: c.Capture, onLost: c.OnLost, channels: c.Channels, loop: c.Loopback}
	if c.Loopback {
		return s, b.open(ctx, s, nil, &c.DeviceID)
	}
	return s, b.open(ctx, s, &c.DeviceID, nil)
}

func (b *backend) OpenDuplex(ctx context.Context, c driver.DuplexConfig) (driver.Duplex, error) {
	s := &stream{render: c.Render, capture: c.Capture, onLost: c.OnLost, channels: 1, echoOff: c.Echo == driver.EchoOff}
	return s, b.open(ctx, s, &c.InputID, &c.OutputID)
}

func (b *backend) open(ctx context.Context, s *stream, mic, speaker *string) error {
	w := b.world()
	w.mu.Lock()
	held := w.held
	w.mu.Unlock()
	if held != nil {
		select {
		case <-held:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.failures) > 0 {
		err := w.failures[0]
		w.failures = w.failures[1:]
		return err
	}
	if mic != nil && w.denied {
		return driver.ErrPermission
	}
	pick := func(kind driver.Kind, id *string) (*device, error) {
		d := w.normal(kind)
		if s.follows[kind] = *id == ""; *id != "" {
			d = w.find(*id)
		}
		if d == nil || d.kind != kind {
			return nil, driver.ErrNoDevice
		}
		return d, nil
	}
	var err error
	if mic != nil {
		if s.mic, err = pick(driver.Input, mic); err != nil {
			return err
		}
	}
	if speaker != nil {
		if s.speaker, err = pick(driver.Output, speaker); err != nil {
			return err
		}
	}
	for _, d := range []*device{s.mic, s.speaker} {
		if d != nil {
			d.opens++
		}
	}
	s.w = w
	w.streams = append(w.streams, s)
	return nil
}

// stream is an open stream of any kind.
type stream struct {
	w            *World
	mic, speaker *device
	follows      [2]bool // the default device, by kind
	channels     int     // of capture
	render       driver.RenderFunc
	capture      driver.CaptureFunc
	onLost       driver.LostFunc
	echoOff      bool
	loop         bool // it captures what speaker plays

	calling sync.Mutex // held during callbacks

	// Guarded by w.mu.
	running, lost, closed bool
	gap                   int64
}

// move puts the stream on d. w.mu is held.
func (s *stream) move(d *device) {
	if d.kind == driver.Input {
		s.mic = d
	} else {
		s.speaker = d
	}
}

// unplugged reports whether a device is gone, though onLost may not have been
// called yet.
func (s *stream) unplugged() bool {
	return s.mic != nil && s.mic.gone || s.speaker != nil && s.speaker.gone
}

// call runs the callbacks unless the stream was stopped by now.
func (s *stream) call(in *driver.Captured, out []float32) bool {
	s.calling.Lock()
	defer s.calling.Unlock()
	s.w.mu.Lock()
	ok := s.running && !s.lost
	s.w.mu.Unlock()
	if !ok {
		return false
	}
	if in != nil {
		s.capture(*in)
	}
	if out != nil {
		s.render(out)
	}
	return true
}

func lose(ss []*stream, err error) {
	for _, s := range ss {
		s.calling.Lock() // no callback comes after OnLost
		s.w.mu.Lock()
		first := !s.lost && !s.closed
		s.lost = true
		s.w.mu.Unlock()
		s.calling.Unlock()
		if first {
			s.onLost(err)
		}
	}
}

func (s *stream) Start() error {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	if s.closed || s.lost {
		return driver.ErrClosed
	}
	s.running = true
	return nil
}

func (s *stream) Stop() error {
	s.w.mu.Lock()
	s.running = false
	s.w.mu.Unlock()
	s.calling.Lock() // wait for a callback
	defer s.calling.Unlock()
	return nil
}

func (s *stream) Close() error {
	s.Stop()
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	s.closed = true
	s.w.streams = slices.DeleteFunc(s.w.streams, func(o *stream) bool { return o == s })
	return nil
}

func (s *stream) Latency() (time.Duration, bool) {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	if s.speaker == nil {
		return 0, true
	}
	return s.speaker.latency, !s.speaker.blind
}

func (s *stream) Echo() driver.EchoState {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	if s.echoOff {
		return driver.EchoDisabled
	}
	return s.w.echo
}
