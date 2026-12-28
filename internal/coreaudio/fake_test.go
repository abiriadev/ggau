//go:build darwin

package coreaudio

import (
	"context"
	"encoding/binary"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/ironpark/ggau/internal/driver"
)

const (
	speaker = 10
	usb     = 20 // microphone and headphones

	speakerOut = 11
	usbIn      = 21
	usbOut     = 22
)

// fake stands in for macOS: a speaker and a USB headset, one queue or unit.
type fake struct {
	sys *system

	mu        sync.Mutex
	numbers   map[property][]byte
	texts     map[property]string
	listeners map[property][]uintptr
	bufs      []*queueBuffer
	queued    []*queueBuffer
	unitProps map[uint32]uint32
	handle    uintptr
	selected  string // device of the queue

	host     atomic.Uint64 // the clock, in nanoseconds
	position atomic.Int64  // of the queue's clock, in frames
	next     int64         // sample time of the next queued buffer

	// calling is held while a callback runs, and by a stop, which waits for the
	// callback as macOS does.
	calling sync.Mutex

	enqueueStatus, startStatus, renderStatus, stereoStatus atomic.Int32
	starts, stops, disposals                               atomic.Int32

	guards chan func() // timers the driver started
}

func newFake(t *testing.T) *fake {
	f := &fake{
		numbers: map[property][]byte{}, texts: map[property]string{}, listeners: map[property][]uintptr{},
		unitProps: map[uint32]uint32{unitMaxFrames: 512}, guards: make(chan func(), 16),
	}
	f.host.Store(uint64(time.Hour))
	f.u32s(systemObject, propDevices, scopeGlobal, speaker, usb)
	f.u32s(systemObject, propDefaultOutput, scopeGlobal, speaker)
	f.u32s(systemObject, propDefaultInput, scopeGlobal, usb)
	f.device(speaker, "speaker")
	f.device(usb, "usb")
	f.stream(speaker, scopeOutput, speakerOut, termSpeaker, 2)
	f.stream(usb, scopeInput, usbIn, 'm'<<24|'i'<<16|'c'<<8|'r', 1)
	f.stream(usb, scopeOutput, usbOut, termHeadphones, 2)
	f.sys = &system{
		hal: f.hal(), queues: f.queues(), units: f.units(), ticks: f.host.Load, perTick: 1,
		mic: &microphone{load: func() (*captureAPI, error) {
			return &captureAPI{status: func() int { return micAllowed }}, nil
		}},
		after: func(_ time.Duration, fn func()) func() {
			f.guards <- fn
			return func() {}
		},
	}
	before := handleCount()
	t.Cleanup(func() {
		if n := handleCount(); n != before {
			t.Errorf("%d handles left", n-before)
		}
		for p, l := range f.listeners {
			if len(l) != 0 {
				t.Errorf("%d listeners left on %v", len(l), p)
			}
		}
	})
	return f
}

func (f *fake) backend() *backend { return &backend{sys: f.sys} }

func (f *fake) u32s(object, sel, scope uint32, v ...uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b []byte
	for _, x := range v {
		b = binary.NativeEndian.AppendUint32(b, x)
	}
	f.numbers[property{object, sel, scope}] = b
}

func (f *fake) rate(dev uint32, r float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.numbers[property{dev, propRate, scopeGlobal}] = binary.NativeEndian.AppendUint64(nil, math.Float64bits(r))
}

func (f *fake) device(dev uint32, uid string) {
	f.texts[property{dev, propUID, scopeGlobal}] = uid
	f.texts[property{dev, propName, scopeGlobal}] = "The " + uid
	f.u32s(dev, propAlive, scopeGlobal, 1)
	f.u32s(dev, propRunning, scopeGlobal, 1)
	f.u32s(dev, propBufferFrames, scopeGlobal, 512)
	f.u32s(dev, propLatency, scopeOutput, 48)
	f.u32s(dev, propLatency, scopeInput, 96)
	f.rate(dev, 48000)
}

func (f *fake) stream(dev, scope, id, term uint32, channels int) {
	f.mu.Lock()
	p := property{dev, propStreams, scope}
	f.numbers[p] = binary.NativeEndian.AppendUint32(f.numbers[p], id)
	format := *floatFormat(channels)
	f.numbers[property{id, propFormat, scopeGlobal}] = append([]byte(nil), unsafe.Slice((*byte)(unsafe.Pointer(&format)), unsafe.Sizeof(format))...)
	f.mu.Unlock()
	f.u32s(id, propTerminal, scopeGlobal, term)
}

func (f *fake) hal() hal {
	return hal{
		voice: new(atomic.Bool),
		data: func(p property) ([]byte, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if b, ok := f.numbers[p]; ok {
				return b, nil
			}
			return nil, failure("read", errBadObject)
		},
		text: func(p property) (string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if s, ok := f.texts[p]; ok {
				return s, nil
			}
			return "", failure("read", errBadObject)
		},
		listen: func(p property, h uintptr) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.listeners[p] = append(f.listeners[p], h)
			return nil
		},
		unlisten: func(p property, h uintptr) {
			f.mu.Lock()
			defer f.mu.Unlock()
			l := f.listeners[p]
			for i := range l {
				if l[i] == h {
					f.listeners[p] = append(append([]uintptr(nil), l[:i]...), l[i+1:]...)
					return
				}
			}
		},
	}
}

// changed tells the listeners of a property, as CoreAudio's thread does.
func (f *fake) changed(object, sel, scope uint32) {
	f.mu.Lock()
	l := f.listeners[property{object, sel, scope}]
	f.mu.Unlock()
	for _, h := range l {
		onProperty(object, 1, nil, h)
	}
}

func (f *fake) queues() queueAPI {
	create := func(_ *streamFormat, h uintptr) (uintptr, int32) {
		f.handle = h
		return 1, 0
	}
	push := func(b *queueBuffer) {
		f.mu.Lock()
		f.queued = append(f.queued, b)
		f.mu.Unlock()
	}
	return queueAPI{
		newOutput: create,
		newInput:  create,
		setDevice: func(_ uintptr, uid string) int32 { f.selected = uid; return 0 },
		allocate: func(_ uintptr, size uint32) (*queueBuffer, int32) {
			data := make([]float32, size/4)
			b := &queueBuffer{capacity: size, data: unsafe.Pointer(&data[0])}
			f.bufs = append(f.bufs, b)
			return b, 0
		},
		enqueue: func(_ *scratch, _ uintptr, b *queueBuffer) int32 {
			if st := f.enqueueStatus.Load(); st != 0 {
				return st
			}
			push(b)
			return 0
		},
		enqueueAt: func(_ *scratch, _ uintptr, b *queueBuffer, t *timeStamp) int32 {
			if st := f.enqueueStatus.Load(); st != 0 {
				return st
			}
			*t = timeStamp{sample: float64(f.next), flags: stampSampleValid}
			if f.starts.Load() > f.stops.Load() {
				t.host = uint64(int64(f.host.Load()) + (f.next-f.position.Load())*int64(time.Second)/48000)
				t.flags |= stampHostValid
			}
			f.next += int64(b.size / 8)
			push(b)
			return 0
		},
		now: func(_ *scratch, _ uintptr, t *timeStamp) int32 {
			*t = timeStamp{sample: float64(f.position.Load()), host: f.host.Load(), flags: stampSampleValid | stampHostValid}
			return 0
		},
		start: func(uintptr) int32 {
			if st := f.startStatus.Load(); st != 0 {
				return st
			}
			f.starts.Add(1)
			return 0
		},
		stop: func(uintptr) int32 {
			f.calling.Lock()
			defer f.calling.Unlock()
			f.stops.Add(1)
			f.mu.Lock()
			f.queued = nil
			f.mu.Unlock()
			f.next = 0
			f.position.Store(0)
			return 0
		},
		dispose: func(uintptr) int32 { f.disposals.Add(1); return 0 },
	}
}

func (f *fake) units() unitAPI {
	return unitAPI{
		open: func(uint32) (uintptr, int32) { return 1, 0 },
		set: func(_ uintptr, prop, _, _ uint32, data unsafe.Pointer, size uint32) int32 {
			if prop == unitFormat && (*streamFormat)(data).channels == 2 {
				return f.stereoStatus.Load()
			}
			if size == 4 {
				f.unitProps[prop] = *(*uint32)(data)
			}
			return 0
		},
		get: func(_ uintptr, prop, _, _ uint32, data unsafe.Pointer, _ uint32) int32 {
			if prop == unitLatency {
				*(*float64)(data) = 0.002
				return 0
			}
			v, ok := f.unitProps[prop]
			if !ok && prop != unitBypass {
				return errBadObject
			}
			*(*uint32)(data) = v
			return 0
		},
		callbacks:  func(_, h uintptr) int32 { f.handle = h; return 0 },
		initialize: func(uintptr) int32 { return 0 },
		start: func(uintptr) int32 {
			f.starts.Add(1)
			return f.startStatus.Load()
		},
		stop: func(uintptr) int32 {
			f.calling.Lock()
			defer f.calling.Unlock()
			f.stops.Add(1)
			return 0
		},
		dispose: func(uintptr) { f.disposals.Add(1) },
		render: func(_ *scratch, _ uintptr, _ *uint32, _ *timeStamp, _, n uint32, l *bufferList) int32 {
			if st := f.renderStatus.Load(); st != 0 {
				return st
			}
			d := unsafe.Slice((*float32)(l.buf.data), n)
			for i := range d {
				d[i] = 0.25
			}
			return 0
		},
	}
}

// call runs fn as the OS runs a callback: on a thread of its own.
func (f *fake) call(fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		f.calling.Lock()
		defer f.calling.Unlock()
		fn()
	}()
	<-done
}

// played returns the oldest queued buffer to the driver, playing it first.
func (f *fake) played(advance int) {
	f.mu.Lock()
	if len(f.queued) == 0 {
		f.mu.Unlock()
		return
	}
	b := f.queued[0]
	f.queued = f.queued[1:]
	f.mu.Unlock()
	f.pass(advance)
	f.call(func() { onQueueOutput(f.handle, 1, b) })
}

func (f *fake) pass(n int) {
	f.position.Add(int64(n))
	f.host.Add(uint64(n) * uint64(time.Second) / 48000)
}

func (f *fake) recorded(sample float64, fill float32) {
	f.mu.Lock()
	b := f.queued[0]
	f.queued = f.queued[1:]
	f.mu.Unlock()
	b.size = b.capacity
	for i := range b.samples(int(b.size / 4)) {
		b.samples(int(b.size / 4))[i] = fill
	}
	t := &timeStamp{sample: sample, host: f.host.Load() - uint64(20*time.Millisecond), flags: stampSampleValid | stampHostValid}
	f.call(func() { onQueueInput(f.handle, 1, b, t, 0, nil) })
}

func (f *fake) output(t *testing.T, cfg driver.OutputConfig) *output {
	t.Helper()
	if cfg.Channels == 0 {
		cfg.Channels = 2
	}
	if cfg.Render == nil {
		cfg.Render = func([]float32) {}
	}
	s, err := f.backend().OpenOutput(context.Background(), cfg)
	check(t, err)
	t.Cleanup(func() { s.Close() })
	return s.(*output)
}

func (f *fake) duplex(t *testing.T, cfg driver.DuplexConfig) *duplex {
	t.Helper()
	if cfg.OutputChannels == 0 {
		cfg.OutputChannels = 1
	}
	if cfg.Render == nil {
		cfg.Render = func(d []float32) { clear(d) }
	}
	if cfg.Capture == nil {
		cfg.Capture = func(driver.Captured) {}
	}
	s, err := f.backend().OpenDuplex(context.Background(), cfg)
	check(t, err)
	t.Cleanup(func() { s.Close() })
	return s.(*duplex)
}
