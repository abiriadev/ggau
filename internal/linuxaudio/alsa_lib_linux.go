package linuxaudio

import (
	"fmt"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ironpark/ggau/internal/driver"
	"golang.org/x/sys/unix"
)

const (
	sndPlayback      = 0
	sndCapture       = 1
	sndNonblock      = 1
	sndInterleaved   = 3 // SND_PCM_ACCESS_RW_INTERLEAVED
	sndFloatLE       = 14
	sndFloatBE       = 15
	sndResample      = 1
	sndAllCards      = -1
	sndPollMs        = 20
	sndDefaultDevice = "default"
)

// alsaLib is the part of libasound that the driver calls. Tests put their own
// functions in.
type alsaLib struct {
	strerror func(int32) string
	open     func(pcm *uintptr, name string, stream, mode int32) int32
	close    func(pcm uintptr) int32
	prepare  func(pcm uintptr) int32
	start    func(pcm uintptr) int32
	drop     func(pcm uintptr) int32
	resume   func(pcm uintptr) int32
	wait     func(pcm uintptr, ms int32) int32
	avail    func(pcm uintptr) int
	delay    func(pcm uintptr, frames *int) int32
	writei   func(pcm uintptr, buf []float32, frames uint) int
	readi    func(pcm uintptr, buf []float32, frames uint) int

	hwMalloc    func(p *uintptr) int32
	hwFree      func(p uintptr)
	hwAny       func(pcm, p uintptr) int32
	hwAccess    func(pcm, p uintptr, v uint32) int32
	hwFormat    func(pcm, p uintptr, v int32) int32
	hwChannels  func(pcm, p uintptr, v uint32) int32
	hwResample  func(pcm, p uintptr, v uint32) int32
	hwRate      func(pcm, p uintptr, v *uint32, dir *int32) int32
	hwBuffer    func(pcm, p uintptr, v *uint) int32
	hwPeriod    func(pcm, p uintptr, v *uint, dir *int32) int32
	hwInstall   func(pcm, p uintptr) int32
	swMalloc    func(p *uintptr) int32
	swFree      func(p uintptr)
	swCurrent   func(pcm, p uintptr) int32
	swThreshold func(pcm, p uintptr, v uint) int32
	swAvailMin  func(pcm, p uintptr, v uint) int32
	swInstall   func(pcm, p uintptr) int32

	hint     func(card int32, iface string, hints *unsafe.Pointer) int32
	freeHint func(hints unsafe.Pointer) int32
	getHint  func(hint unsafe.Pointer, id string) unsafe.Pointer
	free     func(unsafe.Pointer)
}

// loadALSA loads libasound the first time it is needed.
var loadALSA = sync.OnceValues(func() (lib *alsaLib, err error) {
	h, err := purego.Dlopen("libasound.so.2", purego.RTLD_LAZY|purego.RTLD_LOCAL)
	if err != nil {
		return nil, err
	}
	// RegisterLibFunc panics when a symbol is missing.
	defer func() {
		if r := recover(); r != nil {
			lib, err = nil, fmt.Errorf("libasound: %v", r)
		}
	}()
	l := new(alsaLib)
	for name, fn := range map[string]any{
		"snd_strerror":                           &l.strerror,
		"snd_pcm_open":                           &l.open,
		"snd_pcm_close":                          &l.close,
		"snd_pcm_prepare":                        &l.prepare,
		"snd_pcm_start":                          &l.start,
		"snd_pcm_drop":                           &l.drop,
		"snd_pcm_resume":                         &l.resume,
		"snd_pcm_wait":                           &l.wait,
		"snd_pcm_avail_update":                   &l.avail,
		"snd_pcm_delay":                          &l.delay,
		"snd_pcm_writei":                         &l.writei,
		"snd_pcm_readi":                          &l.readi,
		"snd_pcm_hw_params_malloc":               &l.hwMalloc,
		"snd_pcm_hw_params_free":                 &l.hwFree,
		"snd_pcm_hw_params_any":                  &l.hwAny,
		"snd_pcm_hw_params_set_access":           &l.hwAccess,
		"snd_pcm_hw_params_set_format":           &l.hwFormat,
		"snd_pcm_hw_params_set_channels":         &l.hwChannels,
		"snd_pcm_hw_params_set_rate_resample":    &l.hwResample,
		"snd_pcm_hw_params_set_rate_near":        &l.hwRate,
		"snd_pcm_hw_params_set_buffer_size_near": &l.hwBuffer,
		"snd_pcm_hw_params_set_period_size_near": &l.hwPeriod,
		"snd_pcm_hw_params":                      &l.hwInstall,
		"snd_pcm_sw_params_malloc":               &l.swMalloc,
		"snd_pcm_sw_params_free":                 &l.swFree,
		"snd_pcm_sw_params_current":              &l.swCurrent,
		"snd_pcm_sw_params_set_start_threshold":  &l.swThreshold,
		"snd_pcm_sw_params_set_avail_min":        &l.swAvailMin,
		"snd_pcm_sw_params":                      &l.swInstall,
		"snd_device_name_hint":                   &l.hint,
		"snd_device_name_free_hint":              &l.freeHint,
		"snd_device_name_get_hint":               &l.getHint,
		"free":                                   &l.free, // libc's, through libasound's dependencies
	} {
		purego.RegisterLibFunc(fn, h, name)
	}
	return l, nil
})

func (l *alsaLib) error(op string, code int32) error {
	var kind error
	switch unix.Errno(-code) {
	case unix.EBUSY, unix.EAGAIN:
		kind = driver.ErrBusy
	case unix.EACCES, unix.EPERM:
		kind = driver.ErrPermission
	case unix.ENOENT, unix.ENODEV, unix.ENXIO:
		kind = driver.ErrNoDevice
	default:
		return fmt.Errorf("ALSA %s: %s", op, l.strerror(code))
	}
	return fmt.Errorf("%w: ALSA %s: %s", kind, op, l.strerror(code))
}

type alsaHint struct{ name, desc, io string }

func (l *alsaLib) hints() []alsaHint {
	var list unsafe.Pointer
	if l.hint(sndAllCards, "pcm", &list) != 0 || list == nil {
		return nil
	}
	defer l.freeHint(list)
	get := func(hint unsafe.Pointer, id string) string {
		p := l.getHint(hint, id)
		if p == nil {
			return ""
		}
		defer l.free(p)
		return unix.BytePtrToString((*byte)(p))
	}
	var hints []alsaHint
	for i := 0; ; i++ {
		h := *(*unsafe.Pointer)(unsafe.Add(list, i*int(unsafe.Sizeof(list))))
		if h == nil {
			return hints
		}
		hints = append(hints, alsaHint{get(h, "NAME"), get(h, "DESC"), get(h, "IOID")})
	}
}

// alsaPlugins are PCMs that libasound's own configuration defines next to the
// devices. They are not devices.
var alsaPlugins = map[string]bool{
	"null": true, "lavrate": true, "samplerate": true, "speexrate": true, "jack": true, "oss": true,
	"pulse": true, "pipewire": true, "speex": true, "upmix": true, "vdownmix": true, "usbstream": true,
}

// pickHints reduces the names ALSA offers, a dozen for each card, to one for
// each device: the shared one for a card's first device, plughw for the others,
// and whatever the user defined.
func pickHints(hints []alsaHint, kind driver.Kind) []driver.DeviceInfo {
	skip := "Input"
	if kind == driver.Input {
		skip = "Output"
	}
	shared := make(map[string]bool)
	for _, h := range hints {
		if card, ok := strings.CutPrefix(h.name, "sysdefault:"); ok && h.io != skip {
			shared[card] = true
		}
	}
	var list []driver.DeviceInfo
	for _, h := range hints {
		prefix, rest, isDevice := strings.Cut(h.name, ":")
		switch {
		case h.name == "" || h.io == skip || alsaPlugins[prefix]:
			continue
		case prefix == "plughw":
			if card, ok := strings.CutSuffix(rest, ",DEV=0"); ok && shared[card] {
				continue
			}
		case isDevice && prefix != "sysdefault", prefix == "sysdefault" && !isDevice:
			continue
		}
		name := strings.ReplaceAll(h.desc, "\n", ", ")
		if name == "" {
			name = h.name
		}
		list = append(list, driver.DeviceInfo{
			ID: h.name, Name: name, Kind: kind, Default: h.name == sndDefaultDevice,
		})
	}
	return list
}

func (l *alsaLib) devices(kind driver.Kind) []driver.DeviceInfo { return pickHints(l.hints(), kind) }
