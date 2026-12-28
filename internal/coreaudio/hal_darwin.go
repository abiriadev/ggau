package coreaudio

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"unsafe"

	"github.com/ironpark/ggau/internal/driver"
)

const (
	systemObject = 1

	scopeGlobal = 'g'<<24 | 'l'<<16 | 'o'<<8 | 'b'
	scopeOutput = 'o'<<24 | 'u'<<16 | 't'<<8 | 'p'
	scopeInput  = 'i'<<24 | 'n'<<16 | 'p'<<8 | 't'

	propDevices       = 'd'<<24 | 'e'<<16 | 'v'<<8 | '#'
	propDefaultOutput = 'd'<<24 | 'O'<<16 | 'u'<<8 | 't'
	propDefaultInput  = 'd'<<24 | 'I'<<16 | 'n'<<8 | ' '
	propUID           = 'u'<<24 | 'i'<<16 | 'd'<<8 | ' '
	propName          = 'l'<<24 | 'n'<<16 | 'a'<<8 | 'm'
	propAlive         = 'l'<<24 | 'i'<<16 | 'v'<<8 | 'n'
	propRunning       = 'g'<<24 | 'o'<<16 | 'i'<<8 | 'n' // in this process
	propRate          = 'n'<<24 | 's'<<16 | 'r'<<8 | 't'
	propFormat        = 's'<<24 | 'f'<<16 | 'm'<<8 | 't' // of a stream
	propTerminal      = 't'<<24 | 'e'<<16 | 'r'<<8 | 'm' // of a stream
	propLatency       = 'l'<<24 | 't'<<16 | 'n'<<8 | 'c'
	propStreams       = 's'<<24 | 't'<<16 | 'm'<<8 | '#'
	propBufferFrames  = 'f'<<24 | 's'<<16 | 'i'<<8 | 'z'

	termUnknown     = 0
	termSpeaker     = 's'<<24 | 'p'<<16 | 'k'<<8 | 'r'
	termHeadphones  = 'h'<<24 | 'd'<<16 | 'p'<<8 | 'h'
	termLFE         = 'l'<<24 | 'f'<<16 | 'e'<<8 | 's'
	termReceiver    = 'r'<<24 | 's'<<16 | 'p'<<8 | 'k'
	termHDMI        = 'h'<<24 | 'd'<<16 | 'm'<<8 | 'i'
	termDisplayPort = 'd'<<24 | 'p'<<16 | 'r'<<8 | 't'
	termUSBOutput   = 3 // high byte of the USB terminal types 0x03xx
)

// property is one property of an audio object, always its main element.
type property struct{ object, selector, scope uint32 }

// hal reads and observes CoreAudio's objects.
type hal struct {
	data     func(p property) ([]byte, error)
	text     func(p property) (string, error)
	listen   func(p property, handle uintptr) error
	unlisten func(p property, handle uintptr)

	voice *atomic.Bool // whether this process has used the voice unit
}

type cfStrings struct {
	create  func(alloc uintptr, b *byte, n int, enc uint32, external bool) uintptr
	utf8    func(ref uintptr, b *byte, n int, enc uint32) bool
	length  func(ref uintptr) int
	release func(ref uintptr)
}

func loadStrings() (*cfStrings, error) {
	lib, s := library(frameworkCoreFoundation), &cfStrings{}
	lib.bind(&s.create, "CFStringCreateWithBytes")
	lib.bind(&s.utf8, "CFStringGetCString")
	lib.bind(&s.length, "CFStringGetLength")
	lib.bind(&s.release, "CFRelease")
	return s, lib.err
}

func (s *cfStrings) make(v string) uintptr {
	b := append([]byte(v), 0)
	return s.create(0, &b[0], len(v), kCFStringEncodingUTF8, false)
}

// take converts ref to a string and releases it.
func (s *cfStrings) take(ref uintptr) string {
	if ref == 0 {
		return ""
	}
	defer s.release(ref)
	b := make([]byte, 4*s.length(ref)+1)
	if !s.utf8(ref, &b[0], len(b), kCFStringEncodingUTF8) {
		return ""
	}
	v, _, _ := strings.Cut(string(b), "\x00")
	return v
}

func loadHAL(cf *cfStrings) (hal, error) {
	type address struct{ selector, scope, element uint32 }
	var (
		size   func(obj uint32, a *address, qualSize uint32, qual uintptr, size *uint32) int32
		get    func(obj uint32, a *address, qualSize uint32, qual uintptr, size *uint32, data unsafe.Pointer) int32
		add    func(obj uint32, a *address, proc, user uintptr) int32
		remove func(obj uint32, a *address, proc, user uintptr) int32
	)
	lib := library(frameworkCoreAudio)
	lib.bind(&size, "AudioObjectGetPropertyDataSize")
	lib.bind(&get, "AudioObjectGetPropertyData")
	lib.bind(&add, "AudioObjectAddPropertyListener")
	lib.bind(&remove, "AudioObjectRemovePropertyListener")
	return hal{
		voice: new(atomic.Bool),
		data: func(p property) ([]byte, error) {
			a := address{p.selector, p.scope, 0}
			var n uint32
			if st := size(p.object, &a, 0, 0, &n); st != 0 {
				return nil, failure("read "+p.String(), st)
			}
			if n == 0 {
				return nil, nil
			}
			b := make([]byte, n)
			if st := get(p.object, &a, 0, 0, &n, unsafe.Pointer(&b[0])); st != 0 {
				return nil, failure("read "+p.String(), st)
			}
			return b[:n], nil
		},
		text: func(p property) (string, error) {
			var ref uintptr
			n := uint32(unsafe.Sizeof(ref))
			if st := get(p.object, &address{p.selector, p.scope, 0}, 0, 0, &n, unsafe.Pointer(&ref)); st != 0 {
				return "", failure("read "+p.String(), st)
			}
			return cf.take(ref), nil
		},
		listen: func(p property, h uintptr) error {
			return failure("watch "+p.String(), add(p.object, &address{p.selector, p.scope, 0}, propertyProc(), h))
		},
		unlisten: func(p property, h uintptr) {
			// Fails for a device that is gone, which took its listeners along.
			remove(p.object, &address{p.selector, p.scope, 0}, propertyProc(), h)
		},
	}, lib.err
}

func (p property) String() string { return code(int32(p.selector))[len("status "):] }

func (h *hal) u32(object, selector, scope uint32) (uint32, error) {
	p := property{object, selector, scope}
	b, err := h.data(p)
	if err == nil && len(b) < 4 {
		err = fmt.Errorf("coreaudio: read %v: %d bytes", p, len(b))
	}
	if err != nil {
		return 0, err
	}
	return binary.NativeEndian.Uint32(b), nil
}

func (h *hal) u32s(object, selector, scope uint32) ([]uint32, error) {
	b, err := h.data(property{object, selector, scope})
	v := make([]uint32, len(b)/4)
	for i := range v {
		v[i] = binary.NativeEndian.Uint32(b[4*i:])
	}
	return v, err
}

func scopeOf(kind driver.Kind) uint32 {
	if kind == driver.Input {
		return scopeInput
	}
	return scopeOutput
}

// channels is how many channels the device has in one direction.
func (h *hal) channels(dev uint32, kind driver.Kind) int {
	streams, _ := h.u32s(dev, propStreams, scopeOf(kind))
	n := 0
	for _, s := range streams {
		if kind == driver.Input && h.reference(dev, s) {
			continue
		}
		f, err := h.data(property{s, propFormat, scopeGlobal})
		if at := int(unsafe.Offsetof(streamFormat{}.channels)); err == nil && len(f) >= at+4 {
			n += int(binary.NativeEndian.Uint32(f[at:]))
		}
	}
	return n
}

// reference reports input streams that carry what the device plays. The voice
// unit adds one to every output device, and they stay for a while after it.
func (h *hal) reference(dev, stream uint32) bool {
	term, _ := h.u32(stream, propTerminal, scopeGlobal)
	switch term {
	case termSpeaker, termHeadphones, termLFE, termReceiver, termHDMI, termDisplayPort:
		return true
	case termUnknown:
		// Some drivers of real inputs do not tell the type either.
		out, _ := h.u32s(dev, propStreams, scopeOutput)
		return h.voice.Load() && len(out) > 0
	}
	return term>>8 == termUSBOutput
}

func (h *hal) rate(dev uint32) float64 {
	b, err := h.data(property{dev, propRate, scopeGlobal})
	if err != nil || len(b) < 8 {
		return 0
	}
	return math.Float64frombits(binary.NativeEndian.Uint64(b))
}

func (h *hal) alive(dev uint32) bool {
	v, err := h.u32(dev, propAlive, scopeGlobal)
	return err == nil && v != 0
}

// latency is the delay the device and its first stream add, in seconds.
func (h *hal) latency(dev uint32, kind driver.Kind) float64 {
	rate := h.rate(dev)
	if rate <= 0 {
		return 0
	}
	n, _ := h.u32(dev, propLatency, scopeOf(kind))
	if s, err := h.u32s(dev, propStreams, scopeOf(kind)); err == nil && len(s) > 0 {
		more, _ := h.u32(s[0], propLatency, scopeGlobal)
		n += more
	}
	return float64(n) / rate
}

func (h *hal) defaultDevice(kind driver.Kind) uint32 {
	sel := uint32(propDefaultOutput)
	if kind == driver.Input {
		sel = propDefaultInput
	}
	dev, _ := h.u32(systemObject, sel, scopeGlobal)
	return dev
}

// find returns the device with the ID, or the default device for an empty one.
func (h *hal) find(uid string, kind driver.Kind) (uint32, error) {
	if uid == "" {
		if dev := h.defaultDevice(kind); dev != 0 {
			return dev, nil
		}
		return 0, fmt.Errorf("coreaudio: no default device: %w", driver.ErrNoDevice)
	}
	devs, err := h.u32s(systemObject, propDevices, scopeGlobal)
	if err != nil {
		return 0, err
	}
	for _, dev := range devs {
		if id, err := h.text(property{dev, propUID, scopeGlobal}); err == nil && id == uid && h.channels(dev, kind) > 0 {
			return dev, nil
		}
	}
	return 0, fmt.Errorf("coreaudio: device %q: %w", uid, driver.ErrNoDevice)
}

func (s *system) devices(kind driver.Kind) ([]driver.DeviceInfo, error) {
	devs, err := s.hal.u32s(systemObject, propDevices, scopeGlobal)
	if err != nil {
		return nil, err
	}
	def := s.hal.defaultDevice(kind)
	var list []driver.DeviceInfo
	for _, dev := range devs {
		uid, err := s.hal.text(property{dev, propUID, scopeGlobal})
		if err != nil || uid == "" || internalDevice(uid) || s.hal.channels(dev, kind) == 0 {
			continue // also a device that left while listing
		}
		name, _ := s.hal.text(property{dev, propName, scopeGlobal})
		list = append(list, driver.DeviceInfo{ID: uid, Name: name, Kind: kind, Default: dev == def})
	}
	return list, nil
}

// internalDevice reports devices the OS makes for its own streams in this
// process, such as the one that joins a voice unit's microphone and speaker.
func internalDevice(uid string) bool {
	return strings.HasPrefix(uid, "VPAUAggregateAudioDevice") || strings.HasPrefix(uid, "CADefaultDeviceAggregate")
}

// watcher calls fn when one of its properties changes.
type watcher struct {
	sys    *system
	fn     func()
	handle uintptr
	props  []property
}

// watch calls fn on a CoreAudio thread, so fn must not block.
func (s *system) watch(fn func(), props ...property) (*watcher, error) {
	w := &watcher{sys: s, fn: fn}
	w.handle = watcherHandles.add(w)
	for _, p := range props {
		if slices.Contains(w.props, p) { // one device in both directions
			continue
		}
		if err := s.hal.listen(p, w.handle); err != nil {
			w.stop()
			return nil, err
		}
		w.props = append(w.props, p)
	}
	return w, nil
}

// stop may be repeated, but not concurrently.
func (w *watcher) stop() {
	watcherHandles.remove(w.handle)
	for _, p := range w.props {
		w.sys.hal.unlisten(p, w.handle)
	}
	w.props = nil
}

func onProperty(_, _ uint32, _ unsafe.Pointer, handle uintptr) int32 {
	if w := watcherHandles.get(handle); w != nil {
		w.fn()
	}
	return 0
}
