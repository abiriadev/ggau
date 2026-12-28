//go:build darwin

package coreaudio

import (
	"context"
	"math"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggau/internal/driver"
)

// These tests use the real devices. Output is all zeros. Recorded samples are
// only measured, never kept.

func needOutput(t *testing.T) driver.Backend {
	if os.Getenv("GGAU_DEVICE_TEST") != "1" {
		t.Skip("set GGAU_DEVICE_TEST=1 to use the audio devices")
	}
	b, err := New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

func needMic(t *testing.T) driver.Backend {
	b := needOutput(t)
	if os.Getenv("GGAU_MIC_TEST") != "1" {
		t.Skip("set GGAU_MIC_TEST=1 to use the microphone")
	}
	return b
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func unexpected(t *testing.T) driver.LostFunc {
	return func(err error) { t.Errorf("stream lost: %v", err) }
}

// play counts silent frames and signals when it has made want of them.
type play struct {
	frames, calls atomic.Int64
	ch            int
	want          int64
	done          chan struct{}
}

func newPlay(ch int, d time.Duration) *play {
	return &play{ch: ch, want: int64(frames(d)), done: make(chan struct{})}
}

func (p *play) render(dst []float32) {
	clear(dst)
	p.calls.Add(1)
	n := int64(len(dst) / p.ch)
	if after := p.frames.Add(n); after >= p.want && after-n < p.want {
		close(p.done)
	}
}

// meter measures captured blocks.
type meter struct {
	blocks, frames, gaps, lost int64
	smallest, largest          int
	power                      [2]float64
	first, last                time.Time
	lastFrames                 int
	ch                         int
	want                       int64
	done                       chan struct{}
	jitter                     time.Duration
}

func newMeter(ch int, d time.Duration) *meter {
	return &meter{ch: ch, want: int64(frames(d)), done: make(chan struct{}), smallest: math.MaxInt}
}

func (m *meter) capture(c driver.Captured) {
	n := len(c.Samples) / m.ch
	if m.blocks == 0 {
		m.first = c.Time
	}
	m.blocks++
	if c.Gap != 0 {
		m.gaps++
		m.lost += c.Gap
	}
	at := m.first.Add(duration(float64(m.frames + m.lost)))
	if d := c.Time.Sub(at).Abs(); d > m.jitter {
		m.jitter = d
	}
	before := m.frames
	m.frames += int64(n)
	m.last, m.lastFrames = c.Time, n
	m.smallest, m.largest = min(m.smallest, n), max(m.largest, n)
	for i, v := range c.Samples {
		m.power[i%m.ch] += float64(v) * float64(v)
	}
	if before < m.want && m.frames >= m.want {
		close(m.done)
	}
}

func (m *meter) report(t *testing.T) {
	t.Logf("%d blocks of %d..%d frames, %d frames, %d gaps losing %d, time stamps within %v of the frame count, level %.0f/%.0f dBFS",
		m.blocks, m.smallest, m.largest, m.frames, m.gaps, m.lost, m.jitter,
		10*math.Log10(m.power[0]/float64(m.frames)+1e-15), 10*math.Log10(m.power[1]/float64(m.frames)+1e-15))
}

func await(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func handleCount() int {
	return outputHandles.len() + inputHandles.len() + duplexHandles.len() + watcherHandles.len()
}

func TestDeviceList(t *testing.T) {
	b := needOutput(t)
	for _, kind := range []driver.Kind{driver.Output, driver.Input} {
		l, err := b.Devices(context.Background(), kind)
		check(t, err)
		defaults := 0
		for _, d := range l {
			t.Logf("%d %+v", kind, d)
			if d.Default {
				defaults++
			}
		}
		if len(l) > 0 && defaults != 1 {
			t.Errorf("%d default devices", defaults)
		}
	}
	stop, err := b.Watch(func() {})
	check(t, err)
	stop()
	stop()
}

func TestDeviceOutput(t *testing.T) {
	b := needOutput(t)
	l, err := b.Devices(context.Background(), driver.Output)
	check(t, err)
	ids := []string{""}
	for _, d := range l {
		if d.Default {
			ids = append(ids, d.ID)
		}
	}
	for _, id := range ids {
		for _, want := range []time.Duration{100 * time.Millisecond, 50 * time.Millisecond, 20 * time.Millisecond} {
			p := newPlay(2, time.Second)
			s, err := b.OpenOutput(context.Background(), driver.OutputConfig{DeviceID: id, Channels: 2, Buffer: want, Render: p.render, OnLost: unexpected(t)})
			check(t, err)
			nominal, _ := s.Latency()
			began := time.Now()
			check(t, s.Start())
			await(t, "a second of output", p.done)
			took := time.Since(began)
			o := s.(*output)
			lat, ok := s.Latency()
			if !ok || lat < want/2 || lat > want+200*time.Millisecond {
				t.Errorf("latency %v, %v", lat, ok)
			}
			if !o.onDevice() {
				t.Error("the queue is not running on the device")
			}
			t.Logf("id %q buffer %v: %d x %d frames, nominal latency %v, measured %v, 1s took %v", id, want, len(o.bufs), o.frames, nominal, lat, took)
			check(t, s.Stop())
			n := p.calls.Load()
			time.Sleep(50 * time.Millisecond)
			if p.calls.Load() != n {
				t.Error("rendered after Stop")
			}
			check(t, s.Close())
			check(t, s.Close())
		}
	}
	if _, err := b.OpenOutput(context.Background(), driver.OutputConfig{DeviceID: "no such device", Channels: 2, Render: func([]float32) {}}); err == nil {
		t.Error("opened a missing device")
	}
}

func TestDeviceTwoOutputs(t *testing.T) {
	b := needOutput(t)
	var ps [2]*play
	var ss [2]driver.Stream
	for i := range ss {
		ps[i] = newPlay(i+1, time.Second)
		s, err := b.OpenOutput(context.Background(), driver.OutputConfig{Channels: i + 1, Render: ps[i].render, OnLost: unexpected(t)})
		check(t, err)
		defer s.Close()
		check(t, s.Start())
		ss[i] = s
	}
	for i := range ss {
		await(t, "output", ps[i].done)
	}
	check(t, ss[0].Close())
	n := ps[1].calls.Load()
	time.Sleep(200 * time.Millisecond)
	if ps[1].calls.Load() == n {
		t.Error("closing one stream stopped the other")
	}
}

func TestDeviceCycles(t *testing.T) {
	b := needOutput(t)
	cycle := func() {
		started := make(chan struct{}, 1)
		s, err := b.OpenOutput(context.Background(), driver.OutputConfig{Channels: 2, Buffer: 50 * time.Millisecond, OnLost: unexpected(t),
			Render: func(d []float32) {
				clear(d)
				select {
				case started <- struct{}{}:
				default:
				}
			}})
		check(t, err)
		for range 2 {
			check(t, s.Start())
			<-started
			check(t, s.Stop())
		}
		check(t, s.Start())
		check(t, s.Close())
	}
	for range 10 {
		cycle()
	}
	th, gr, hs := numThreads(), runtime.NumGoroutine(), handleCount()
	for range 120 {
		cycle()
	}
	time.Sleep(200 * time.Millisecond)
	t.Logf("threads %d to %d, goroutines %d to %d, handles %d to %d", th, numThreads(), gr, runtime.NumGoroutine(), hs, handleCount())
	if numThreads() > th+5 || runtime.NumGoroutine() > gr+2 || handleCount() != hs {
		t.Error("leak")
	}
}

func TestDeviceCloseFromCallback(t *testing.T) {
	b := needOutput(t)
	for range 20 {
		var s driver.Stream
		var calls atomic.Int64
		closed := make(chan struct{})
		s, err := b.OpenOutput(context.Background(), driver.OutputConfig{Channels: 1, Buffer: 50 * time.Millisecond, OnLost: unexpected(t),
			Render: func(d []float32) {
				clear(d)
				if calls.Add(1) == 8 {
					s.Stop()
					s.Close()
					close(closed)
				}
			}})
		check(t, err)
		check(t, s.Start())
		await(t, "the callback", closed)
		check(t, s.Close())
		if n := calls.Load(); n != 8 {
			t.Errorf("%d calls, want 8", n)
		}
	}
}

func TestDeviceInput(t *testing.T) {
	b := needMic(t)
	for _, ch := range []int{1, 2} {
		m := newMeter(ch, 2*time.Second)
		began := time.Now()
		s, err := b.OpenInput(context.Background(), driver.InputConfig{Channels: ch, Capture: m.capture, OnLost: unexpected(t)})
		check(t, err)
		opened := time.Since(began)
		check(t, s.Start())
		await(t, "input", m.done)
		lat, ok := s.Latency()
		check(t, s.Close())
		t.Logf("%d channels, opened in %v, latency %v %v", ch, opened, lat, ok)
		m.report(t)
		if m.gaps != 0 || m.jitter > 5*time.Millisecond {
			t.Error("bad time stamps")
		}
		if ch == 2 && math.Abs(m.power[0]-m.power[1]) > m.power[0]/100 {
			t.Error("the channels of a mono microphone differ")
		}
	}
}

// Microphone and voice streams, started again and closed from their callbacks.
func TestDeviceMicCycles(t *testing.T) {
	b := needMic(t)
	ctx := context.Background()
	cycle := func(voice bool) {
		var s driver.Stream
		var err error
		var blocks atomic.Int64
		first, closed := make(chan struct{}, 1), make(chan struct{})
		capture := func(driver.Captured) {
			switch blocks.Add(1) {
			case 1, 6:
				first <- struct{}{}
			case 12:
				s.Close()
				close(closed)
			}
		}
		if voice {
			s, err = b.OpenDuplex(ctx, driver.DuplexConfig{OutputChannels: 2, Render: func(d []float32) { clear(d) }, Capture: capture, OnLost: unexpected(t)})
		} else {
			s, err = b.OpenInput(ctx, driver.InputConfig{Channels: 1, Capture: capture, OnLost: unexpected(t)})
		}
		check(t, err)
		check(t, s.Start())
		<-first
		check(t, s.Stop())
		for blocks.Load() < 6 { // Stop may come after more than one block
			check(t, s.Start())
			await(t, "input", first)
		}
		check(t, s.Start())
		await(t, "Close from Capture", closed)
		check(t, s.Close())
		if n := blocks.Load(); n != 12 {
			t.Errorf("%d blocks after Close, want 12", n)
		}
	}
	for _, c := range []struct {
		voice bool
		n     int
	}{{false, 30}, {true, 5}} {
		cycle(c.voice)
		th, gr, hs := numThreads(), runtime.NumGoroutine(), handleCount()
		for range c.n {
			cycle(c.voice)
		}
		time.Sleep(200 * time.Millisecond)
		t.Logf("voice %v: threads %d to %d, goroutines %d to %d, handles %d to %d", c.voice, th, numThreads(), gr, runtime.NumGoroutine(), hs, handleCount())
		if numThreads() > th+5 || runtime.NumGoroutine() > gr+2 || handleCount() != hs {
			t.Error("leak")
		}
	}
}

// A recording and a playback go on while a voice unit comes and goes.
func TestDeviceAllAtOnce(t *testing.T) {
	b := needMic(t)
	ctx := context.Background()
	p, m := newPlay(2, 5*time.Second), newMeter(1, 5*time.Second)
	o, err := b.OpenOutput(ctx, driver.OutputConfig{Channels: 2, Render: p.render, OnLost: unexpected(t)})
	check(t, err)
	defer o.Close()
	i, err := b.OpenInput(ctx, driver.InputConfig{Channels: 1, Capture: m.capture, OnLost: unexpected(t)})
	check(t, err)
	defer i.Close()
	check(t, o.Start())
	check(t, i.Start())
	v := newMeter(1, time.Second)
	d, err := b.OpenDuplex(ctx, driver.DuplexConfig{OutputChannels: 1, Render: func(d []float32) { clear(d) }, Capture: v.capture, OnLost: unexpected(t)})
	check(t, err)
	check(t, d.Start())
	await(t, "voice", v.done)
	check(t, d.Close())
	await(t, "output", p.done)
	await(t, "input", m.done)
	check(t, i.Close())
	v.report(t)
	m.report(t)
	if m.gaps != 0 {
		t.Error("the recording has gaps")
	}
}

func TestDeviceDuplex(t *testing.T) {
	b := needMic(t)
	for _, c := range []struct {
		echo driver.EchoMode
		ch   int
		out  string
		want driver.EchoState
	}{
		{driver.EchoRequired, 2, "", driver.EchoOn},
		{driver.EchoOff, 1, "", driver.EchoDisabled},
		{driver.EchoRequired, 2, other(t, b), driver.EchoOn},
	} {
		m, p := newMeter(1, 3*time.Second), newPlay(c.ch, 3*time.Second)
		began := time.Now()
		s, err := b.OpenDuplex(context.Background(), driver.DuplexConfig{OutputID: c.out, OutputChannels: c.ch, Echo: c.echo, Render: p.render, Capture: m.capture, OnLost: unexpected(t)})
		check(t, err)
		opened := time.Since(began)
		check(t, s.Start())
		started := time.Since(began)
		await(t, "duplex output", p.done)
		await(t, "duplex input", m.done)
		lat, ok := s.Latency()
		if s.Echo() != c.want {
			t.Errorf("echo %v, want %v", s.Echo(), c.want)
		}
		began = time.Now()
		check(t, s.Close())
		t.Logf("output %q, echo %v, open %v, started %v, closed in %v, latency %v %v, mixdown %v, output %d calls",
			c.out, s.Echo(), opened, started, time.Since(began), lat, ok, s.(*duplex).mixes, p.calls.Load())
		m.report(t)
		if m.gaps != 0 || m.jitter > 5*time.Millisecond {
			t.Error("bad time stamps")
		}
	}
}

// other returns an output that is not on the default device.
func other(t *testing.T, b driver.Backend) string {
	l, err := b.Devices(context.Background(), driver.Output)
	check(t, err)
	for _, d := range l {
		if !d.Default && strings.HasPrefix(d.ID, "BuiltIn") {
			return d.ID
		}
	}
	return ""
}

// Finding out who would ask for the microphone neither asks nor opens it.
func TestDeviceAsker(t *testing.T) {
	needOutput(t)
	api, err := loadCapture()
	check(t, err)
	t.Logf("authorization %d, asked for by %+v", api.status(), api.asker())
}
