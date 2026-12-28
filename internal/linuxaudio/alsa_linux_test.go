package linuxaudio

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/ggstaxx/ggau/internal/driver"
	"golang.org/x/sys/unix"
)

// fakePCM is an ALSA device whose every answer the test decides.
type fakePCM struct {
	mu       sync.Mutex
	avail    []int // answers in order; the last one repeats
	resume   []int32
	openErr  int32
	openErrs map[string]int32 // instead, by name
	cards    []string
	names    []string
	prepares int
	drops    int
	closes   int
	written  int
	read     int
}

func (f *fakePCM) lib() *alsaLib {
	ok := func(uintptr) int32 { return 0 }
	ok2 := func(_, _ uintptr) int32 { return 0 }
	count := func(n *int) func(uintptr) int32 {
		return func(uintptr) int32 {
			f.mu.Lock()
			defer f.mu.Unlock()
			*n++
			return 0
		}
	}
	return &alsaLib{
		strerror: func(int32) string { return "fake error" },
		open: func(h *uintptr, name string, _, _ int32) int32 {
			f.names = append(f.names, name)
			*h = 1
			if f.openErrs != nil {
				return f.openErrs[name]
			}
			return f.openErr
		},
		close: count(&f.closes), prepare: count(&f.prepares), drop: count(&f.drops), start: ok,
		resume: func(uintptr) int32 {
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.resume) == 0 {
				return 0
			}
			r := f.resume[0]
			f.resume = f.resume[1:]
			return r
		},
		wait: func(uintptr, int32) int32 { return 1 },
		avail: func(uintptr) int {
			f.mu.Lock()
			defer f.mu.Unlock()
			n := f.avail[0]
			if len(f.avail) > 1 {
				f.avail = f.avail[1:]
			}
			return n
		},
		delay:  func(_ uintptr, d *int) int32 { *d = 480; return 0 },
		writei: func(_ uintptr, _ []float32, n uint) int { f.written += int(n); return int(n) },
		readi:  func(_ uintptr, _ []float32, n uint) int { f.read += int(n); return int(n) },

		hwMalloc: func(*uintptr) int32 { return 0 }, hwFree: func(uintptr) {}, hwAny: ok2,
		hwAccess:   func(_, _ uintptr, _ uint32) int32 { return 0 },
		hwFormat:   func(_, _ uintptr, _ int32) int32 { return 0 },
		hwChannels: func(_, _ uintptr, _ uint32) int32 { return 0 },
		hwResample: func(_, _ uintptr, _ uint32) int32 { return 0 },
		hwRate:     func(_, _ uintptr, _ *uint32, _ *int32) int32 { return 0 },
		hwBuffer:   func(_, _ uintptr, _ *uint) int32 { return 0 },
		hwPeriod:   func(_, _ uintptr, _ *uint, _ *int32) int32 { return 0 },
		hwInstall:  ok2,
		swMalloc:   func(*uintptr) int32 { return 0 }, swFree: func(uintptr) {}, swCurrent: ok2,
		swThreshold: func(_, _ uintptr, _ uint) int32 { return 0 },
		swAvailMin:  func(_, _ uintptr, _ uint) int32 { return 0 },
		swInstall:   ok2,
		hint: func(_ int32, _ string, list *unsafe.Pointer) int32 {
			hints := make([]unsafe.Pointer, len(f.cards)+1) // ends with nil
			for i, name := range f.cards {
				hints[i] = unsafe.Pointer(unsafe.StringData(name + "\x00"))
			}
			*list = unsafe.Pointer(&hints[0])
			return 0
		},
		getHint: func(hint unsafe.Pointer, id string) unsafe.Pointer {
			if id == "NAME" {
				return hint
			}
			return nil
		},
		freeHint: func(unsafe.Pointer) int32 { return 0 },
		free:     func(unsafe.Pointer) {},
	}
}

func fakeBackend(t *testing.T, f *fakePCM) driver.Backend {
	t.Setenv("PULSE_SERVER", "unix:"+filepath.Join(t.TempDir(), "none"))
	b := newBackend(func() (*alsaLib, error) { return f.lib(), nil })
	t.Cleanup(func() { b.Close() })
	return b
}

func TestFakeALSALost(t *testing.T) {
	f := &fakePCM{avail: []int{4800, 4800, -int(unix.EPIPE), 4800, -int(unix.ENODEV)}}
	b := fakeBackend(t, f)
	lost, ch := lostChan(t)
	calls := 0
	s, err := b.OpenOutput(context.Background(), driver.OutputConfig{
		Channels: 2, Render: func([]float32) { calls++ }, OnLost: lost,
	})
	check(t, err)
	check(t, s.Start())
	waitLost(t, ch, driver.ErrNoDevice)
	if calls != 3 || f.prepares != 2 {
		t.Errorf("%d renders, %d prepares", calls, f.prepares)
	}
	if err := s.Start(); !errors.Is(err, driver.ErrClosed) {
		t.Errorf("Start after the loss: %v", err)
	}
	check(t, s.Stop())
	check(t, s.Close())
	check(t, s.Close())
	if f.closes != 1 {
		t.Errorf("closed %d times", f.closes)
	}
	if b.Name() != "alsa" {
		t.Error(b.Name())
	}
}

// Only an error that says so means that the device is gone.
func TestFakeALSALostReason(t *testing.T) {
	for errno, want := range map[unix.Errno]error{
		unix.ENODEV: driver.ErrNoDevice, unix.ENXIO: driver.ErrNoDevice, unix.ENOENT: driver.ErrNoDevice,
		unix.EIO: driver.ErrDeviceChanged, unix.EBADFD: driver.ErrDeviceChanged, unix.EBUSY: driver.ErrDeviceChanged,
	} {
		for _, input := range []bool{false, true} {
			f := &fakePCM{avail: []int{4800, -int(errno)}}
			b := fakeBackend(t, f)
			lost, ch := lostChan(t)
			open := func() (driver.Stream, error) {
				if input {
					return b.OpenInput(context.Background(), driver.InputConfig{
						DeviceID: "hw:1", Channels: 1, Capture: func(driver.Captured) {}, OnLost: lost,
					})
				}
				return b.OpenOutput(context.Background(), driver.OutputConfig{
					DeviceID: "hw:1", Channels: 1, Render: func([]float32) {}, OnLost: lost,
				})
			}
			s, err := open()
			check(t, err)
			check(t, s.Start())
			err = <-ch
			if !errors.Is(err, want) || want == driver.ErrDeviceChanged && errors.Is(err, driver.ErrNoDevice) {
				t.Errorf("%v: %v, want %v", errno, err, want)
			}
			check(t, s.Close())
			f.openErr = -int32(unix.ENOENT)
			if _, err := open(); !errors.Is(err, driver.ErrNoDevice) {
				t.Errorf("open after %v: %v", errno, err)
			}
		}
	}
}

func TestFakeALSAGap(t *testing.T) {
	for name, f := range map[string]*fakePCM{
		"overrun": {avail: []int{960, -int(unix.EPIPE), 960}},
		"suspend": {avail: []int{960, -int(unix.ESTRPIPE), 960},
			resume: []int32{-int32(unix.EAGAIN), -int32(unix.EAGAIN), -int32(unix.ENOSYS)}},
		"resume": {avail: []int{960, -int(unix.ESTRPIPE), 960},
			resume: []int32{-int32(unix.EAGAIN), 0}},
	} {
		t.Run(name, func(t *testing.T) {
			b := fakeBackend(t, f)
			lost, ch := lostChan(t)
			blocks := make(chan driver.Captured, 1)
			s, err := b.OpenInput(context.Background(), driver.InputConfig{
				Channels: 1, OnLost: lost,
				Capture: func(c driver.Captured) {
					select {
					case blocks <- c:
						// The device makes no progress meanwhile.
						time.Sleep(70 * time.Millisecond)
					default:
					}
				},
			})
			check(t, err)
			check(t, s.Start())
			first := <-blocks
			second := <-blocks
			check(t, s.Close())
			if first.Gap != 0 || second.Gap < timeFrames(45*time.Millisecond) {
				t.Errorf("gaps %d and %d", first.Gap, second.Gap)
			}
			want := frameTime(int64(len(first.Samples)) + second.Gap)
			if d := second.Time.Sub(first.Time) - want; d.Abs() > time.Millisecond {
				t.Errorf("times are off by %v", d)
			}
			notLost(t, ch)
		})
	}
}

func TestFakeALSAOpenErrors(t *testing.T) {
	for errno, want := range map[unix.Errno]error{
		unix.EBUSY: driver.ErrBusy, unix.ENOENT: driver.ErrNoDevice, unix.EACCES: driver.ErrPermission,
	} {
		b := fakeBackend(t, &fakePCM{openErr: -int32(errno)})
		_, err := b.OpenOutput(context.Background(), driver.OutputConfig{Channels: 1})
		if !errors.Is(err, want) {
			t.Errorf("%v: %v", errno, err)
		}
	}
}

// Another card stands in for the default device only when there is none.
func TestFakeALSAOpenDefault(t *testing.T) {
	const card = "sysdefault:CARD=Webcam"
	for _, c := range []struct {
		errs map[string]int32
		want error
		// names is what may be opened.
		names []string
	}{
		{map[string]int32{"default": -int32(unix.EBUSY)}, driver.ErrBusy, []string{"default"}},
		{map[string]int32{"default": -int32(unix.EAGAIN)}, driver.ErrBusy, []string{"default"}},
		{map[string]int32{"default": -int32(unix.EACCES)}, driver.ErrPermission, []string{"default"}},
		{map[string]int32{"default": -int32(unix.ENOENT)}, nil, []string{"default", card}},
		{map[string]int32{"default": -int32(unix.ENOENT), card: -int32(unix.EBUSY)}, driver.ErrBusy, []string{"default", card}},
		{map[string]int32{"default": -int32(unix.EINVAL)}, nil, []string{"default", "plug:'default'"}},
		{map[string]int32{"default": -int32(unix.ENOENT), card: -int32(unix.ENODEV)}, driver.ErrNoDevice, []string{"default", card}},
	} {
		for kind := range 2 {
			f := &fakePCM{openErrs: c.errs, cards: []string{card}, avail: []int{0}}
			b := fakeBackend(t, f)
			var s driver.Stream
			var err error
			if kind == 0 {
				s, err = b.OpenInput(context.Background(), driver.InputConfig{Channels: 1})
			} else {
				s, err = b.OpenOutput(context.Background(), driver.OutputConfig{Channels: 1})
			}
			if err == nil {
				s.Close()
			}
			if !errors.Is(err, c.want) {
				t.Errorf("%v: %v, want %v", c.errs, err, c.want)
			}
			equal(t, f.names, c.names)
		}
	}

	// An error that says nothing about the device does not lead elsewhere.
	f := &fakePCM{openErrs: map[string]int32{"default": -int32(unix.EINVAL), "plug:'default'": -int32(unix.EINVAL)}, cards: []string{card}}
	if _, err := fakeBackend(t, f).OpenInput(context.Background(), driver.InputConfig{Channels: 1}); err == nil || errors.Is(err, driver.ErrNoDevice) {
		t.Error(err)
	}
	equal(t, f.names, []string{"default", "plug:'default'"})
}

func TestFakeALSACloseInCallback(t *testing.T) {
	b := fakeBackend(t, &fakePCM{avail: []int{4800}})
	closed := make(chan struct{})
	var once sync.Once
	var s driver.Duplex
	s, err := b.OpenDuplex(context.Background(), driver.DuplexConfig{
		OutputChannels: 1,
		Render: func([]float32) {
			once.Do(func() { s.Close(); close(closed) })
		},
		Capture: func(driver.Captured) {},
	})
	check(t, err)
	if s.Echo() != driver.EchoUnavailable {
		t.Error(s.Echo())
	}
	if err := s.Start(); err != nil && !errors.Is(err, driver.ErrClosed) {
		t.Fatal(err)
	}
	<-closed
	check(t, s.Close())
	_, err = b.OpenDuplex(context.Background(), driver.DuplexConfig{OutputChannels: 1, Echo: driver.EchoRequired})
	if !errors.Is(err, driver.ErrUnsupported) {
		t.Errorf("EchoRequired: %v", err)
	}
}

func TestPickHints(t *testing.T) {
	hints := []alsaHint{
		{"null", "Discard all samples", ""},
		{"pulse", "PulseAudio Sound Server", ""},
		{"default", "Default Audio Device", ""},
		{"sysdefault:CARD=PCH", "HDA Intel PCH, ALC257 Analog\nDefault Audio Device", ""},
		{"front:CARD=PCH,DEV=0", "HDA Intel PCH, ALC257 Analog\nFront output", "Output"},
		{"hw:CARD=PCH,DEV=0", "Direct", ""},
		{"plughw:CARD=PCH,DEV=0", "HDA Intel PCH, ALC257 Analog\nHardware device", ""},
		{"plughw:CARD=HDMI,DEV=3", "HDA ATI HDMI, HDMI 0\nHardware device", "Output"},
		{"plughw:CARD=Mic,DEV=0", "USB Mic", "Input"},
		{"studio", "", ""},
	}
	ids := func(kind driver.Kind) (s []string) {
		for _, d := range pickHints(hints, kind) {
			if d.Default != (d.ID == "default") || d.Kind != kind || d.Name == "" {
				t.Errorf("%+v", d)
			}
			s = append(s, d.ID)
		}
		return s
	}
	equal(t, ids(driver.Output), []string{"default", "sysdefault:CARD=PCH", "plughw:CARD=HDMI,DEV=3", "studio"})
	equal(t, ids(driver.Input), []string{"default", "sysdefault:CARD=PCH", "plughw:CARD=Mic,DEV=0", "studio"})
}

// The tests below use the real libasound with the devices of testdata/asoundrc.

func alsaBackend(t *testing.T) driver.Backend {
	t.Helper()
	if os.Getenv("GGAU_ALSA_TEST") == "" {
		t.Skip("GGAU_ALSA_TEST is not set")
	}
	lib, err := loadALSA()
	check(t, err)
	return noServerBackend(t, lib)
}

// noServerBackend uses ALSA even while a server runs for ALSA's own plugin.
func noServerBackend(t *testing.T, lib *alsaLib) driver.Backend {
	b := newBackend(func() (*alsaLib, error) { return lib, nil })
	b.servers = func() []address { return nil }
	t.Cleanup(func() { b.Close() })
	return b
}

func TestALSANull(t *testing.T) {
	b := alsaBackend(t)
	start := time.Now()
	_, o, outLost := openOut(t, b, "gg_null", 2, 0)
	_, rec, inLost := openIn(t, b, "gg_null", 1)
	eventually(t, "a second each way", func() bool { return o.count() > testRate && rec.len() > testRate })
	// The null device has no clock; the driver has to hold it back.
	if d := time.Since(start); d < 700*time.Millisecond || d > 3*time.Second {
		t.Errorf("a second took %v", d)
	}
	notLost(t, outLost)
	notLost(t, inLost)
}

func TestALSAFile(t *testing.T) {
	b := alsaBackend(t)
	s, o, _ := openOut(t, b, "gg_file", 1, 0)
	eventually(t, "a second", func() bool { return o.count() > testRate })
	check(t, s.Close())
	raw, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), "out.raw"))
	check(t, err)
	r := &tape{ch: 1}
	for i := 0; i+4 <= len(raw); i += 4 {
		r.samples = append(r.samples, *(*float32)(unsafe.Pointer(&raw[i])))
	}
	st := r.analyze()
	t.Logf("%d frames rendered, %d written, %+v", o.count(), len(r.samples), st)
	if st.breaks > 0 || math.Abs(st.rms-toneLevel/math.Sqrt2) > 0.01 || len(r.samples) < testRate {
		t.Errorf("%d samples, %+v", len(r.samples), st)
	}
}

func TestALSADevices(t *testing.T) {
	b := alsaBackend(t)
	for _, kind := range []driver.Kind{driver.Output, driver.Input} {
		list, err := b.Devices(context.Background(), kind)
		check(t, err)
		t.Logf("%+v", list)
		found := false
		for _, d := range list {
			found = found || d.ID == "gg_null" && d.Name == "Null for tests"
		}
		if !found {
			t.Error("gg_null is missing")
		}
	}
	if _, err := b.OpenOutput(context.Background(), driver.OutputConfig{DeviceID: "nothing", Channels: 1}); !errors.Is(err, driver.ErrNoDevice) {
		t.Errorf("open: %v", err)
	}
	if _, err := b.Watch(func() {}); !errors.Is(err, driver.ErrUnsupported) {
		t.Errorf("Watch: %v", err)
	}
}

// TestALSATone has real timing: ALSA's PulseAudio plugin on a real server.
func TestALSATone(t *testing.T) {
	b := alsaBackend(t)
	startServer(t)
	in, rec, inLost := openIn(t, b, "gg_in", 2)
	eventually(t, "the recording to run", func() bool { return rec.len() > testRate/5 })
	out, o, outLost := openOut(t, b, "gg_out", 2, 100*time.Millisecond)
	rec.clear()
	eventually(t, "3 s of audio", func() bool { return rec.len() > 3*testRate })
	ol, _ := out.Latency()
	il, _ := in.Latency()
	st := rec.analyze()
	t.Logf("%+v, gap %d, latency out %v in %v", st, rec.gaps(), ol, il)
	if st.breaks > 0 || math.Abs(st.rms-toneLevel/math.Sqrt2) > 0.01 || rec.gaps() > 0 {
		t.Errorf("%+v, gap %d", st, rec.gaps())
	}
	for range 5 {
		check(t, out.Stop())
		n := o.count()
		mark := rec.len()
		eventually(t, "a pause", func() bool { return rec.len() > mark+testRate/5 })
		if o.count() != n {
			t.Fatal("rendered after Stop")
		}
		check(t, out.Start())
		eventually(t, "rendering", func() bool { return o.count() > n+testRate/5 })
	}
	notLost(t, outLost)
	notLost(t, inLost)
}

func TestALSADuplex(t *testing.T) {
	b := alsaBackend(t)
	startServer(t)
	d, o, r, lost, err := openDuplex(t, b, driver.DuplexConfig{InputID: "gg_in", OutputID: "gg_out"})
	check(t, err)
	check(t, d.Start())
	eventually(t, "audio both ways", func() bool { return o.count() > testRate && r.len() > testRate })
	if rms := r.analyze().rms; rms < 0.3 {
		t.Errorf("rms %v", rms)
	}
	notLost(t, lost)
}

// Killing the server is the closest thing here to unplugging the device.
func TestALSAUnplugged(t *testing.T) {
	b := alsaBackend(t)
	srv := startServer(t)
	_, o, lost := openOut(t, b, "", 2, 0)
	eventually(t, "audio", func() bool { return o.count() > testRate/2 })
	srv.kill()
	waitLost(t, lost, driver.ErrDeviceChanged) // the plugin says EIO
	_, err := b.OpenOutput(context.Background(), driver.OutputConfig{Channels: 2})
	if err == nil {
		t.Error("opened without the server")
	}
	t.Log(err)
}
