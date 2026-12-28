package coreaudio

import (
	"fmt"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ironpark/ggau/internal/driver"
)

const (
	unitVoice = 'v'<<24 | 'p'<<16 | 'i'<<8 | 'o'

	unitGlobal = 0 // scopes
	unitInput  = 1
	unitOutput = 2

	busOutput = 0 // elements
	busInput  = 1

	unitFormat         = 8
	unitLatency        = 12
	unitMaxFrames      = 14
	unitRenderCallback = 23
	unitDevice         = 2000
	unitInputCallback  = 2005
	unitBypass         = 2100
	unitDucking        = 2108

	duckLeast = 10

	minFrames = 4096 // of the buffers, whatever limit the unit reports

	laneOutput = 0
	laneInput  = 1
)

// duplex runs microphone and speaker through a VoiceProcessingIO unit. Its
// callbacks are on real-time threads, the two directions possibly at once.
type duplex struct {
	control
	sys    *system
	unit   uintptr
	handle uintptr
	echo   atomic.Int32
	watch  *watcher
	ends   [2]*endpoint // guarded by mu

	render  driver.RenderFunc
	ch      int  // channels of render
	mixes   bool // render is stereo but the unit takes only mono
	mix     []float32
	delay   atomic.Int64
	outWait int64 // latency of the unit and the speaker

	capture driver.CaptureFunc
	args    scratch
	mic     []float32
	list    bufferList
	line    timeline
	inAge   time.Duration // latency of the microphone
	failed  int           // frames in a row that could not be read
}

func openDuplex(sys *system, cfg driver.DuplexConfig) (driver.Duplex, error) {
	sys.hal.voice.Store(true)
	d := &duplex{sys: sys, render: cfg.Render, capture: cfg.Capture, ch: cfg.OutputChannels}
	for i, uid := range []string{cfg.OutputID, cfg.InputID} {
		end, err := sys.hal.endpoint(uid, driver.Kind(i))
		if err != nil {
			return nil, err
		}
		d.ends[i] = end
	}
	d.init(d, cfg.OnLost)
	var st int32
	if d.unit, st = sys.units.open(unitVoice); st != 0 {
		return nil, failure("open voice unit", st)
	}
	d.handle = duplexHandles.add(d)
	if err := d.setup(cfg.Echo); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func (d *duplex) setup(echo driver.EchoMode) error {
	for _, e := range d.ends {
		elem := uint32(busOutput)
		if e.kind == driver.Input {
			elem = busInput
		}
		if err := d.setU32("select device", unitDevice, elem, e.dev); err != nil {
			return err
		}
	}
	if err := d.setFormats(); err != nil {
		return err
	}
	// The unit works in blocks of 10ms. With the device's usual 512 frames it
	// skips every third input callback while processing is bypassed. This is the
	// block size of this process only.
	block := uint32(d.ends[0].rate / 100)
	d.sys.units.set(d.unit, propBufferFrames, unitGlobal, 0, unsafe.Pointer(&block), 4)
	// The app decides how loud its other sounds are. Absent before macOS 14.
	duck := [2]uint32{0, duckLeast}
	d.sys.units.set(d.unit, unitDucking, unitGlobal, 0, unsafe.Pointer(&duck), uint32(unsafe.Sizeof(duck)))
	if echo == driver.EchoOff {
		if err := d.setU32("bypass voice processing", unitBypass, 0, 1); err != nil {
			return err
		}
	}
	if st := d.sys.units.callbacks(d.unit, d.handle); st != 0 {
		return failure("set callbacks", st)
	}
	if st := d.sys.units.initialize(d.unit); st != 0 {
		return failure("AudioUnitInitialize", st)
	}
	// Raising the limit would make the unit work in blocks of that size.
	limit, st := d.getU32(unitMaxFrames)
	if st != 0 {
		return failure("read frame limit", st)
	}
	limit = max(limit, minFrames)
	d.mic = make([]float32, limit)
	if d.mixes {
		d.mix = make([]float32, 2*limit)
	}
	d.readEcho()
	if s := d.Echo(); echo == driver.EchoRequired && s != driver.EchoOn {
		return fmt.Errorf("coreaudio: echo cancellation is not active: %w", driver.ErrUnsupported)
	}
	return d.observe()
}

func (d *duplex) setFormats() error {
	size := uint32(unsafe.Sizeof(streamFormat{}))
	set := func(scope, bus uint32, f *streamFormat) int32 {
		return d.sys.units.set(d.unit, unitFormat, scope, bus, unsafe.Pointer(f), size)
	}
	if st := set(unitOutput, busInput, floatFormat(1)); st != 0 {
		return failure("set input format", st)
	}
	st := set(unitInput, busOutput, floatFormat(d.ch))
	if st != 0 && d.ch == 2 {
		d.mixes = true
		st = set(unitInput, busOutput, floatFormat(1))
	}
	return failure("set output format", st)
}

func (d *duplex) setU32(what string, prop, elem, v uint32) error {
	return failure(what, d.sys.units.set(d.unit, prop, unitGlobal, elem, unsafe.Pointer(&v), 4))
}

func (d *duplex) getU32(prop uint32) (v uint32, st int32) {
	st = d.sys.units.get(d.unit, prop, unitGlobal, 0, unsafe.Pointer(&v), 4)
	return v, st
}

func (d *duplex) readEcho() {
	s := driver.EchoUnknown
	if v, st := d.getU32(unitBypass); st == 0 {
		s = driver.EchoOn
		if v != 0 {
			s = driver.EchoDisabled
		}
	}
	d.echo.Store(int32(s))
}

func (d *duplex) Echo() driver.EchoState { return driver.EchoState(d.echo.Load()) }

func (d *duplex) observe() error {
	w, err := d.sys.watch(func() { go d.locked(d.check) },
		append(d.ends[0].properties(), d.ends[1].properties()...)...)
	d.watch = w
	if err == nil {
		d.check() // for what changed before the listeners were in place
	}
	return err
}

// check looks at the devices after a property changed. mu is held. The unit
// was told its devices, so it does not follow the defaults.
func (d *duplex) check() {
	if d.closed || d.lost != nil {
		return
	}
	for _, e := range d.ends {
		switch d.sys.hal.inspect(e) {
		case moved:
			d.lose(lostDevice("default device moved", driver.ErrDeviceChanged))
		case gone:
			if e.uid == "" { // the default moves next
				d.lose(lostDevice("default device removed", driver.ErrDeviceChanged))
			} else {
				d.lose(lostDevice("device removed", driver.ErrNoDevice))
			}
		case reformatted:
			if d.running {
				d.lose(lostDevice("device format changed", driver.ErrDeviceChanged))
			}
		}
	}
}

func (d *duplex) reset() {
	d.line, d.failed = timeline{}, 0
	var unit float64
	d.sys.units.get(d.unit, unitLatency, unitGlobal, 0, unsafe.Pointer(&unit), 8)
	out, in := d.ends[0], d.ends[1]
	d.outWait = int64((unit + d.sys.hal.latency(out.dev, out.kind)) * float64(time.Second))
	d.inAge = time.Duration(d.sys.hal.latency(in.dev, in.kind) * float64(time.Second))
}

func (d *duplex) start() error {
	if st := d.sys.units.start(d.unit); st != 0 {
		return failure("AudioOutputUnitStart", st)
	}
	// Starting may have changed the formats, as a Bluetooth headset does.
	for _, e := range d.ends {
		d.sys.hal.bind(e, e.dev)
	}
	d.readEcho()
	return nil
}

func (d *duplex) halt() {
	d.sys.units.stop(d.unit)
	d.delay.Store(0)
}

func (d *duplex) dispose() {
	if d.watch != nil {
		d.watch.stop()
	}
	d.sys.units.dispose(d.unit)
	duplexHandles.remove(d.handle)
}

func (d *duplex) Latency() (time.Duration, bool) {
	v := d.delay.Load()
	return time.Duration(v), v != 0
}

func onUnitOutput(handle uintptr, _ *uint32, t *timeStamp, _, n uint32, l *bufferList) int32 {
	if l == nil || l.n == 0 || l.buf.data == nil {
		return 0
	}
	dst := unsafe.Slice((*float32)(l.buf.data), l.buf.size/4)
	d := duplexHandles.get(handle)
	if d == nil || !d.enter(laneOutput) {
		clear(dst)
		return 0
	}
	d.play(dst, int(n))
	if t.has(stampHostValid) {
		d.delay.Store(int64(d.sys.span(d.sys.ticks(), t.host)) + d.outWait)
	}
	d.leave(laneOutput)
	return 0
}

func (d *duplex) play(dst []float32, n int) {
	if !d.mixes {
		dst = dst[:min(len(dst), n*d.ch)]
		d.render(dst)
		return
	}
	for n = min(n, len(dst)); n > 0; {
		k := min(n, len(d.mix)/2)
		d.render(d.mix[:2*k])
		remix(dst, d.mix[:2*k], 2)
		dst, n = dst[k:], n-k
	}
}

func onUnitInput(handle uintptr, flags *uint32, t *timeStamp, bus, n uint32, _ *bufferList) int32 {
	d := duplexHandles.get(handle)
	if d == nil || !d.enter(laneInput) {
		return 0
	}
	d.record(flags, t, bus, n)
	d.leave(laneInput)
	return 0
}

func (d *duplex) record(flags *uint32, t *timeStamp, bus, n uint32) {
	if int(n) > len(d.mic) || n == 0 {
		return // the next block's time stamp shows the gap
	}
	d.list = bufferList{n: 1, buf: audioBuffer{channels: 1, size: n * 4, data: unsafe.Pointer(&d.mic[0])}}
	if st := d.sys.units.render(&d.args, d.unit, flags, t, bus, n, &d.list); st != 0 {
		if d.failed += int(n); d.failed >= driver.SampleRate && d.open.Load() {
			d.lose(lostDevice("AudioUnitRender: "+code(st), driver.ErrDeviceChanged))
		}
		return
	}
	d.failed = 0
	c := driver.Captured{Samples: d.mic[:n], Gap: d.line.gap(t, int(n), d.sys.perTick)}
	if t.has(stampHostValid) {
		c.Time = d.sys.timeOf(t.host).Add(-d.inAge)
	}
	d.capture(c)
}
