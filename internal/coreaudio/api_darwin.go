package coreaudio

import (
	"fmt"
	"structs"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/ironpark/ggau/internal/driver"
)

const (
	frameworkCoreAudio      = "/System/Library/Frameworks/CoreAudio.framework/CoreAudio"
	frameworkAudioToolbox   = "/System/Library/Frameworks/AudioToolbox.framework/AudioToolbox"
	frameworkCoreFoundation = "/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation"
	librarySystem           = "/usr/lib/libSystem.B.dylib"

	kCFStringEncodingUTF8 = 0x08000100
)

const (
	formatLinearPCM = 'l'<<24 | 'p'<<16 | 'c'<<8 | 'm'
	flagFloat       = 1 << 0
	flagPacked      = 1 << 3

	stampSampleValid = 1 << 0
	stampHostValid   = 1 << 1
)

const (
	errQueueInvalidDevice = -66680
	errQueueBufferInQueue = -66679
	errQueuePermissions   = -66676
	errQueueInvalidated   = -66671
	errQueueDuringReset   = -66632

	errBadDevice   = '!'<<24 | 'd'<<16 | 'e'<<8 | 'v'
	errBadObject   = '!'<<24 | 'o'<<16 | 'b'<<8 | 'j'
	errPermissions = '!'<<24 | 'h'<<16 | 'o'<<8 | 'g'
)

type streamFormat struct {
	_               structs.HostLayout
	rate            float64
	id, flags       uint32
	bytesPerPacket  uint32
	framesPerPacket uint32
	bytesPerFrame   uint32
	channels        uint32
	bitsPerChannel  uint32
	reserved        uint32
}

func floatFormat(channels int) *streamFormat {
	return &streamFormat{
		rate: driver.SampleRate, id: formatLinearPCM, flags: flagFloat | flagPacked,
		bytesPerPacket: uint32(4 * channels), framesPerPacket: 1, bytesPerFrame: uint32(4 * channels),
		channels: uint32(channels), bitsPerChannel: 32,
	}
}

type timeStamp struct {
	_        structs.HostLayout
	sample   float64
	host     uint64
	rate     float64
	word     uint64
	smpte    [24]byte
	flags    uint32
	reserved uint32
}

func (t *timeStamp) has(flags uint32) bool { return t.flags&flags == flags }

// queueBuffer is an AudioQueueBuffer. The OS allocates it.
type queueBuffer struct {
	_        structs.HostLayout
	capacity uint32
	data     unsafe.Pointer
	size     uint32
	user     uintptr
	packets  uint32
	_        uintptr
	_        uint32
}

func (b *queueBuffer) samples(n int) []float32 { return unsafe.Slice((*float32)(b.data), n) }

type audioBuffer struct {
	_              structs.HostLayout
	channels, size uint32
	data           unsafe.Pointer
}

// bufferList is an AudioBufferList of one buffer, enough for interleaved audio.
type bufferList struct {
	_   structs.HostLayout
	n   uint32
	buf audioBuffer
}

type component struct {
	_                                        structs.HostLayout
	kind, subtype, manufacturer, flags, mask uint32
}

type unitCallback struct {
	_          structs.HostLayout
	proc, user uintptr
}

// system is what the driver needs from macOS. Tests replace the functions.
type system struct {
	hal    hal
	queues queueAPI
	units  unitAPI
	mic    *microphone

	ticks   func() uint64 // mach_absolute_time
	perTick float64       // nanoseconds
	after   func(time.Duration, func()) (stop func())
}

// scratch holds the arguments of a call made from a callback. purego would
// allocate a slice for them otherwise.
type scratch [10]uintptr

// queueAPI is AudioQueue. The functions with a scratch run in callbacks and do
// not allocate.
type queueAPI struct {
	newOutput func(f *streamFormat, handle uintptr) (q uintptr, status int32)
	newInput  func(f *streamFormat, handle uintptr) (q uintptr, status int32)
	setDevice func(q uintptr, uid string) int32
	allocate  func(q uintptr, size uint32) (*queueBuffer, int32)
	enqueue   func(a *scratch, q uintptr, b *queueBuffer) int32
	enqueueAt func(a *scratch, q uintptr, b *queueBuffer, start *timeStamp) int32 // reports when b will play
	now       func(a *scratch, q uintptr, t *timeStamp) int32
	start     func(q uintptr) int32
	stop      func(q uintptr) int32
	dispose   func(q uintptr) int32
}

// unitAPI is the audio unit API. render runs in callbacks and does not allocate.
type unitAPI struct {
	open       func(subtype uint32) (unit uintptr, status int32)
	set        func(unit uintptr, prop, scope, elem uint32, data unsafe.Pointer, size uint32) int32
	get        func(unit uintptr, prop, scope, elem uint32, data unsafe.Pointer, size uint32) int32
	callbacks  func(unit, handle uintptr) int32
	initialize func(unit uintptr) int32
	start      func(unit uintptr) int32
	stop       func(unit uintptr) int32
	dispose    func(unit uintptr)
	render     func(a *scratch, unit uintptr, flags *uint32, t *timeStamp, bus, n uint32, l *bufferList) int32
}

// The callbacks are shared by all streams because purego never frees one.
// Each gets a handle as its user data, which finds the stream in streams.
var (
	outputProc   = sync.OnceValue(func() uintptr { return purego.NewCallback(onQueueOutput) })
	inputProc    = sync.OnceValue(func() uintptr { return purego.NewCallback(onQueueInput) })
	unitOutProc  = sync.OnceValue(func() uintptr { return purego.NewCallback(onUnitOutput) })
	unitInProc   = sync.OnceValue(func() uintptr { return purego.NewCallback(onUnitInput) })
	propertyProc = sync.OnceValue(func() uintptr { return purego.NewCallback(onProperty) })
)

var threadSelf = sync.OnceValue(func() uintptr {
	sym, err := purego.Dlsym(purego.RTLD_DEFAULT, "pthread_self")
	if err != nil {
		panic(err) // part of every libSystem
	}
	return sym
})

// thread identifies the calling OS thread.
func thread() uintptr {
	t, _, _ := purego.SyscallN(threadSelf())
	return t
}

type symbols struct {
	lib uintptr
	err error
}

func library(path string) *symbols {
	lib, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	return &symbols{lib, err}
}

func (s *symbols) addr(name string) uintptr {
	if s.err != nil {
		return 0
	}
	sym, err := purego.Dlsym(s.lib, name)
	if err != nil {
		s.err = fmt.Errorf("coreaudio: %w", err)
	}
	return sym
}

func (s *symbols) bind(fptr any, name string) {
	if sym := s.addr(name); sym != 0 {
		purego.RegisterFunc(fptr, sym)
	}
}

var loadSystem = sync.OnceValues(func() (*system, error) {
	libs := library(librarySystem)
	ticks := libs.addr("mach_absolute_time")
	var timebase func(*[2]uint32) int32
	libs.bind(&timebase, "mach_timebase_info")
	if libs.err != nil {
		return nil, libs.err
	}
	var tb [2]uint32
	if st := timebase(&tb); st != 0 {
		return nil, fmt.Errorf("coreaudio: mach_timebase_info: status %d", st)
	}

	cf, err := loadStrings()
	if err != nil {
		return nil, err
	}
	hal, err := loadHAL(cf)
	if err != nil {
		return nil, err
	}
	at := library(frameworkAudioToolbox)
	queues, units := loadQueues(at, cf), loadUnits(at)
	if at.err != nil {
		return nil, at.err
	}
	return &system{
		hal: hal, queues: queues, units: units,
		mic: &microphone{load: loadCapture},
		ticks: func() uint64 {
			t, _, _ := purego.SyscallN(ticks)
			return uint64(t)
		},
		perTick: float64(tb[0]) / float64(tb[1]),
		after: func(d time.Duration, fn func()) func() {
			t := time.AfterFunc(d, fn)
			return func() { t.Stop() }
		},
	}, nil
})

func loadQueues(at *symbols, cf *cfStrings) queueAPI {
	var (
		newQueue [2]func(f *streamFormat, proc, user, loop, mode uintptr, flags uint32, q *uintptr) int32
		set      func(q uintptr, prop uint32, data unsafe.Pointer, size uint32) int32
		allocate func(q uintptr, size uint32, b **queueBuffer) int32
		start    func(q uintptr, at *timeStamp) int32
		stop     func(q uintptr, now bool) int32
		dispose  func(q uintptr, now bool) int32
	)
	at.bind(&newQueue[0], "AudioQueueNewOutput")
	at.bind(&newQueue[1], "AudioQueueNewInput")
	at.bind(&set, "AudioQueueSetProperty")
	at.bind(&allocate, "AudioQueueAllocateBuffer")
	at.bind(&start, "AudioQueueStart")
	at.bind(&stop, "AudioQueueStop")
	at.bind(&dispose, "AudioQueueDispose")
	enqueue := at.addr("AudioQueueEnqueueBuffer")
	enqueueAt := at.addr("AudioQueueEnqueueBufferWithParameters")
	now := at.addr("AudioQueueGetCurrentTime")

	return queueAPI{
		newOutput: func(f *streamFormat, h uintptr) (q uintptr, st int32) {
			st = newQueue[0](f, outputProc(), h, 0, 0, 0, &q)
			return q, st
		},
		newInput: func(f *streamFormat, h uintptr) (q uintptr, st int32) {
			st = newQueue[1](f, inputProc(), h, 0, 0, 0, &q)
			return q, st
		},
		setDevice: func(q uintptr, uid string) int32 {
			ref := cf.make(uid)
			defer cf.release(ref)
			return set(q, 'a'<<24|'q'<<16|'c'<<8|'d', unsafe.Pointer(&ref), uint32(unsafe.Sizeof(ref)))
		},
		allocate: func(q uintptr, size uint32) (b *queueBuffer, st int32) {
			st = allocate(q, size, &b)
			return b, st
		},
		enqueue: func(a *scratch, q uintptr, b *queueBuffer) int32 {
			*a = scratch{q, uintptr(unsafe.Pointer(b))}
			st, _, _ := purego.SyscallN(enqueue, a[:4]...)
			return int32(st)
		},
		enqueueAt: func(a *scratch, q uintptr, b *queueBuffer, t *timeStamp) int32 {
			*a = scratch{0: q, 1: uintptr(unsafe.Pointer(b)), 9: uintptr(unsafe.Pointer(t))}
			st, _, _ := purego.SyscallN(enqueueAt, a[:]...)
			return int32(st)
		},
		now: func(a *scratch, q uintptr, t *timeStamp) int32 {
			*a = scratch{0: q, 2: uintptr(unsafe.Pointer(t))}
			st, _, _ := purego.SyscallN(now, a[:4]...)
			return int32(st)
		},
		start:   func(q uintptr) int32 { return start(q, nil) },
		stop:    func(q uintptr) int32 { return stop(q, true) },
		dispose: func(q uintptr) int32 { return dispose(q, true) },
	}
}

func loadUnits(at *symbols) unitAPI {
	var (
		find       func(after uintptr, d *component) uintptr
		instance   func(comp uintptr, unit *uintptr) int32
		free       func(unit uintptr) int32
		uninit     func(unit uintptr) int32
		getUnit    func(unit uintptr, prop, scope, elem uint32, data unsafe.Pointer, size *uint32) int32
		api        unitAPI
		renderUnit = at.addr("AudioUnitRender")
	)
	at.bind(&find, "AudioComponentFindNext")
	at.bind(&instance, "AudioComponentInstanceNew")
	at.bind(&free, "AudioComponentInstanceDispose")
	at.bind(&uninit, "AudioUnitUninitialize")
	at.bind(&getUnit, "AudioUnitGetProperty")
	at.bind(&api.set, "AudioUnitSetProperty")
	at.bind(&api.initialize, "AudioUnitInitialize")
	at.bind(&api.start, "AudioOutputUnitStart")
	at.bind(&api.stop, "AudioOutputUnitStop")

	api.open = func(subtype uint32) (unit uintptr, st int32) {
		c := find(0, &component{
			kind: 'a'<<24 | 'u'<<16 | 'o'<<8 | 'u', subtype: subtype,
			manufacturer: 'a'<<24 | 'p'<<16 | 'p'<<8 | 'l',
		})
		if c == 0 {
			return 0, errBadObject
		}
		st = instance(c, &unit)
		return unit, st
	}
	api.get = func(unit uintptr, prop, scope, elem uint32, data unsafe.Pointer, size uint32) int32 {
		return getUnit(unit, prop, scope, elem, data, &size)
	}
	api.callbacks = func(unit, h uintptr) int32 {
		c := unitCallback{proc: unitOutProc(), user: h}
		if st := api.set(unit, unitRenderCallback, unitInput, busOutput, unsafe.Pointer(&c), uint32(unsafe.Sizeof(c))); st != 0 {
			return st
		}
		c.proc = unitInProc()
		return api.set(unit, unitInputCallback, unitGlobal, 0, unsafe.Pointer(&c), uint32(unsafe.Sizeof(c)))
	}
	api.dispose = func(unit uintptr) {
		uninit(unit)
		free(unit)
	}
	api.render = func(a *scratch, unit uintptr, flags *uint32, t *timeStamp, bus, n uint32, l *bufferList) int32 {
		*a = scratch{unit, uintptr(unsafe.Pointer(flags)), uintptr(unsafe.Pointer(t)), uintptr(bus), uintptr(n), uintptr(unsafe.Pointer(l))}
		st, _, _ := purego.SyscallN(renderUnit, a[:6]...)
		return int32(st)
	}
	return api
}

// timeOf converts a host time to a time.Time.
func (s *system) timeOf(host uint64) time.Time {
	return time.Now().Add(s.span(s.ticks(), host))
}

// span is the time from one host time to another.
func (s *system) span(from, to uint64) time.Duration {
	return time.Duration(float64(int64(to-from)) * s.perTick)
}

// failure describes a failed call. It wraps a driver error where one fits.
func failure(call string, status int32) error {
	switch status {
	case 0:
		return nil
	case errBadDevice, errBadObject, errQueueInvalidDevice:
		return fmt.Errorf("coreaudio: %s: %w (%s)", call, driver.ErrNoDevice, code(status))
	case errPermissions:
		return fmt.Errorf("coreaudio: %s: %w (%s)", call, driver.ErrBusy, code(status))
	case errQueuePermissions:
		return fmt.Errorf("coreaudio: %s: %w (%s)", call, driver.ErrPermission, code(status))
	case errQueueInvalidated, errQueueDuringReset:
		return fmt.Errorf("coreaudio: %s: %w (%s)", call, driver.ErrDeviceChanged, code(status))
	}
	return fmt.Errorf("coreaudio: %s: %s", call, code(status))
}

// code prints a status the way Apple's headers name it.
func code(status int32) string {
	b := []byte{byte(status >> 24), byte(status >> 16), byte(status >> 8), byte(status)}
	for _, c := range b {
		if c < ' ' || c > '~' {
			return fmt.Sprintf("status %d", status)
		}
	}
	return fmt.Sprintf("status '%s'", b)
}
