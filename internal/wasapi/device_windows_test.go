package wasapi

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ggstaxx/ggau/internal/driver"
)

// These tests use the real devices. Build them anywhere and run the result on
// Windows; it needs nothing else:
//
//	GOOS=windows go test -c -o wasapi.test.exe ./internal/wasapi
//	wasapi.test.exe -test.v
//
// Set these to 1 for more than the tests without a device:
//
//	GGAU_DEVICE_TEST   output and loopback, all silent
//	GGAU_MIC_TEST      also recording and calls
//	GGAU_SWITCH_TEST   also a test that waits for you to change the default output
//
// GGAU_TEST_INPUT picks the device to record from by its ID or a part of its
// name, such as "Stereo Mix"; otherwise it is the default one.
//
// GGAU_LOSS_TEST=removed waits for you to disable an output device, and
// GGAU_LOSS_TEST=changed to restart the audio service ("net stop audiosrv" and
// "net start audiosrv" as administrator) or change the device's format.
// GGAU_TEST_OUTPUT picks that device in the way of GGAU_TEST_INPUT.
//
// A test without the endpoint it needs is skipped. All print levels, counts and
// times, never samples.

func TestMain(m *testing.M) {
	flag.Parse()
	if os.Getenv("GGAU_DEVICE_TEST") == "1" {
		describeSystem()
	}
	os.Exit(m.Run())
}

// describeSystem prints what the results depend on.
func describeSystem() {
	v := windows.RtlGetVersion()
	fmt.Printf("Windows %d.%d build %d, %s\n", v.MajorVersion, v.MinorVersion, v.BuildNumber, runtime.GOARCH)
	b, err := New()
	if err != nil {
		fmt.Println(err)
		return
	}
	defer b.Close()
	for kind, name := range []string{driver.Output: "output", driver.Input: "input"} {
		list, err := b.Devices(context.Background(), driver.Kind(kind))
		if err != nil {
			fmt.Printf("%s endpoints: %v\n", name, err)
			continue
		}
		fmt.Printf("%d %s endpoints\n", len(list), name)
		for _, d := range list {
			mark := " "
			if d.Default {
				mark = "*"
			}
			fmt.Printf("  %s %s  %s\n", mark, d.Name, d.ID)
		}
	}
}

func needDevice(t *testing.T, more ...string) *backend {
	t.Helper()
	for _, v := range append([]string{"GGAU_DEVICE_TEST"}, more...) {
		if os.Getenv(v) != "1" {
			t.Skipf("set %s=1 to run", v)
		}
	}
	b, err := New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return b.(*backend)
}

func list(t *testing.T, b *backend, kind driver.Kind) []driver.DeviceInfo {
	t.Helper()
	l, err := b.Devices(context.Background(), kind)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func needOutput(t *testing.T, b *backend) []driver.DeviceInfo {
	t.Helper()
	l := list(t, b, driver.Output)
	if len(l) == 0 {
		t.Skip("there is no output endpoint, as in a disconnected Remote Desktop session")
	}
	return l
}

// needInput returns the ID of the device to record from, "" for the default.
func needInput(t *testing.T, b *backend) string {
	t.Helper()
	l := list(t, b, driver.Input)
	if len(l) == 0 {
		t.Skip("there is no input endpoint; enabling Stereo Mix would do")
	}
	return pick(t, l, "GGAU_TEST_INPUT")
}

// pick returns the ID of the device that the variable names.
func pick(t *testing.T, l []driver.DeviceInfo, variable string) string {
	t.Helper()
	want := os.Getenv(variable)
	if want == "" {
		return ""
	}
	var names []string
	for _, d := range l {
		if d.ID == want || strings.Contains(strings.ToLower(d.Name), strings.ToLower(want)) {
			t.Logf("%s: %s", variable, d.Name)
			return d.ID
		}
		names = append(names, d.Name)
	}
	t.Fatalf("%s=%q matches none of %q", variable, want, names)
	return ""
}

// settle waits for goroutines that Close does not wait for.
func settle(goroutines int) int {
	runtime.GC()
	for end := time.Now().Add(3 * time.Second); runtime.NumGoroutine() > goroutines && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	return runtime.NumGoroutine()
}

func countSinks() int {
	n := 0
	sinks.Range(func(any, any) bool { n++; return true })
	return n
}

// noLeak runs f a few times to load libraries and start the audio service's
// threads, and then checks that repeating it leaves nothing behind.
func noLeak(t *testing.T, f func()) {
	t.Helper()
	// The runtime and COM open handles of their own for a while: seen were 16
	// more in the first 20 rounds, and none after 180.
	const warm, rounds = 10, 20
	for range warm {
		f()
	}
	objects := countSinks()
	goroutines, handles := settle(0), processHandles()
	for range rounds {
		f()
	}
	g, h, o := settle(goroutines), processHandles(), countSinks()
	t.Logf("%d times: goroutines %d to %d, handles %d to %d, notification clients %d to %d",
		rounds, goroutines, g, handles, h, objects, o)
	if g > goroutines || h >= handles+rounds || o > objects {
		t.Error("goroutines, handles or objects leak")
	}
}

// silentOutput counts the frames rendered and tells reached at every goal.
type silentOutput struct {
	frames  atomic.Int64
	most    atomic.Int64 // frames asked for at once, but for the first time
	goal    int64
	reached chan struct{}
	after   func()
}

func newSilent(goal time.Duration) *silentOutput {
	return &silentOutput{goal: durationFrames(goal), reached: make(chan struct{}, 1)}
}

func (o *silentOutput) render(channels int) driver.RenderFunc {
	return func(dst []float32) {
		clear(dst)
		n := int64(len(dst) / channels)
		if o.frames.Load() > 0 && n > o.most.Load() {
			o.most.Store(n)
		}
		if total := o.frames.Add(n); total >= o.goal && total-n < o.goal {
			o.reached <- struct{}{}
		}
		if o.after != nil {
			o.after()
		}
	}
}

func await[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func notLost(t *testing.T) driver.LostFunc {
	return func(err error) { t.Errorf("lost: %v", err) }
}

func processHandles() uint32 {
	var n uint32
	p := kernel32.NewProc("GetProcessHandleCount")
	syscall.SyscallN(p.Addr(), uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&n)))
	return n
}

func TestDevicesList(t *testing.T) {
	b := needDevice(t)
	for _, kind := range []driver.Kind{driver.Output, driver.Input} {
		defaults := 0
		l := list(t, b, kind)
		for _, d := range l {
			if d.ID == "" || d.Name == "" || d.Name == d.ID || d.Kind != kind {
				t.Errorf("incomplete device %+v", d)
			}
			if d.Default {
				defaults++
			}
		}
		if len(l) > 0 && defaults != 1 {
			t.Errorf("kind %d: %d defaults, want 1", kind, defaults)
		}
	}
}

// TestNoEndpoints runs where an input, an output or both are missing.
func TestNoEndpoints(t *testing.T) {
	b := needDevice(t)
	noOutput := len(list(t, b, driver.Output)) == 0
	noInput := len(list(t, b, driver.Input)) == 0
	if !noOutput && !noInput {
		t.Skip("there are both input and output endpoints")
	}
	t.Logf("no output: %v, no input: %v", noOutput, noInput)
	onLost := func(err error) { t.Errorf("lost: %v", err) }
	expect := func(what string, s driver.Stream, err error) {
		t.Helper()
		if err == nil {
			s.Close()
		}
		if !errors.Is(err, driver.ErrNoDevice) || errors.Is(err, driver.ErrDeviceChanged) {
			t.Errorf("%s = %v, want ErrNoDevice", what, err)
		}
	}
	noLeak(t, func() {
		b, err := New()
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		stop, err := b.Watch(func() {})
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		for _, id := range []string{"", noSuchID} {
			if noOutput {
				s, err := b.OpenOutput(context.Background(), driver.OutputConfig{DeviceID: id, Channels: 2,
					Render: func(dst []float32) { clear(dst) }, OnLost: onLost})
				expect("OpenOutput", s, err)
			}
			if noInput {
				s, err := b.OpenInput(context.Background(), driver.InputConfig{DeviceID: id, Channels: 1,
					Capture: func(driver.Captured) {}, OnLost: onLost})
				expect("OpenInput", s, err)
			}
			d, err := b.OpenDuplex(context.Background(), driver.DuplexConfig{InputID: id, OutputID: id, OutputChannels: 2,
				Render: func(dst []float32) { clear(dst) }, Capture: func(driver.Captured) {}, OnLost: onLost})
			expect("OpenDuplex", d, err)
		}
	})
}

const noSuchID = "{0.0.0.00000000}.{00000000-0000-0000-0000-000000000000}"

func TestOutput(t *testing.T) {
	b := needDevice(t)
	outputs := needOutput(t, b)
	type output struct {
		name, id string
		channels int
		buffer   time.Duration
	}
	tests := []output{
		{"default stereo 100ms", "", 2, 100 * time.Millisecond},
		{"default mono 50ms", "", 1, 50 * time.Millisecond},
	}
	for _, d := range outputs {
		tests = append(tests, output{d.Name, d.ID, 2, 100 * time.Millisecond})
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			out := newSilent(c.buffer + time.Second)
			s, err := b.OpenOutput(context.Background(), driver.OutputConfig{
				DeviceID: c.id, Channels: c.channels, Buffer: c.buffer, Render: out.render(c.channels), OnLost: notLost(t),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if _, ok := s.Latency(); ok {
				t.Error("latency is known before Start")
			}
			start := time.Now()
			must(t, s.Start())
			await(t, out.reached, "a second of output")
			took := time.Since(start)
			d, ok := s.Latency()
			r := b.unitOf(s).out
			t.Logf("granted %d frames, keeping %d; a second took %v; latency %v (clock %v, padding %d, hardware %v)",
				r.client.frames, r.target, took, d, r.play.freq != 0, r.play.padding, time.Duration(r.play.hardware)*tick)
			// Asking for the whole queue means that it had run dry. That is audible.
			left := int64(r.target) - out.most.Load()
			t.Logf("least left in the queue: %v", time.Duration(left)*time.Second/driver.SampleRate)
			if left <= 0 {
				t.Error("the output ran dry")
			}
			if took < 900*time.Millisecond || took > 1300*time.Millisecond {
				t.Errorf("a second of audio took %v", took)
			}
			// Bluetooth can be far above this; a wired device should not be.
			if !ok || d < c.buffer/2 || d > c.buffer+500*time.Millisecond {
				t.Errorf("latency = %v, %v", d, ok)
			}
		})
	}
}

// unitOf gives the tests access to what a stream was granted. The fields the
// thread writes are only read for logging.
func (b *backend) unitOf(s driver.Stream) *unit {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.streams[s.(*stream)]
}

func TestOutputCycles(t *testing.T) {
	b := needDevice(t)
	needOutput(t, b)
	must(t, <-b.watch.ask(false)) // or it might be made while leaks are counted
	noLeak(t, func() {
		out := newSilent(150 * time.Millisecond)
		s, err := b.OpenOutput(context.Background(), driver.OutputConfig{
			Channels: 2, Buffer: 50 * time.Millisecond, Render: out.render(2), OnLost: notLost(t),
		})
		if err != nil {
			t.Fatal(err)
		}
		for i := range 3 {
			must(t, s.Start())
			if i == 1 {
				await(t, out.reached, "output")
			}
			must(t, s.Stop())
			n := out.frames.Load()
			time.Sleep(20 * time.Millisecond) // two periods in which nothing may happen
			if out.frames.Load() != n {
				t.Error("rendered after Stop")
			}
			must(t, s.Stop())
		}
		must(t, s.Close())
	})
}

func TestOutputStopAndCloseInCallback(t *testing.T) {
	b := needDevice(t)
	needOutput(t, b)
	for _, name := range []string{"stop", "close", "restart"} {
		t.Run(name, func(t *testing.T) {
			var s driver.Stream
			var calls atomic.Int32
			acted := make(chan struct{})
			out := newSilent(time.Hour)
			out.after = func() {
				if calls.Add(1) != 3 {
					return
				}
				switch name {
				case "stop":
					s.Stop()
				case "close":
					s.Close()
				case "restart":
					s.Stop()
					s.Start()
				}
				close(acted)
			}
			var err error
			s, err = b.OpenOutput(context.Background(), driver.OutputConfig{
				Channels: 2, Buffer: 50 * time.Millisecond, Render: out.render(2), OnLost: notLost(t),
			})
			if err != nil {
				t.Fatal(err)
			}
			must(t, s.Start())
			await(t, acted, "the callback")
			if name == "restart" {
				for deadline := time.Now().Add(5 * time.Second); calls.Load() < 10; runtime.Gosched() {
					if time.Now().After(deadline) {
						t.Fatal("no callbacks after a restart")
					}
				}
			} else {
				must(t, s.Stop())
				if n := calls.Load(); n != 3 {
					t.Errorf("%d callbacks, want 3", n)
				}
			}
			must(t, s.Close())
		})
	}
}

func TestNoSuchDevice(t *testing.T) {
	b := needDevice(t)
	for _, id := range []string{"nonsense", noSuchID, "a\x00b"} {
		_, err := b.OpenOutput(context.Background(), driver.OutputConfig{DeviceID: id, Channels: 2, Render: func([]float32) {}})
		if !errors.Is(err, driver.ErrNoDevice) {
			t.Errorf("open %q = %v, want ErrNoDevice", id, err)
		}
	}
}

// TestCanceledOpen needs no endpoint: nothing may be opened.
func TestCanceledOpen(t *testing.T) {
	b := needDevice(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := b.OpenOutput(ctx, driver.OutputConfig{Channels: 2, Render: func([]float32) {}})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("open with a canceled context = %v", err)
	}
	must(t, b.Close())
	_, err = b.OpenOutput(context.Background(), driver.OutputConfig{Channels: 2, Render: func([]float32) {}})
	if !errors.Is(err, driver.ErrClosed) {
		t.Errorf("open after Close = %v", err)
	}
}

// TestWatchRegistration needs no endpoint either.
func TestWatchRegistration(t *testing.T) {
	needDevice(t)
	i := 0
	noLeak(t, func() {
		d, err := New()
		if err != nil {
			t.Fatal(err)
		}
		b := d.(*backend)
		stop, err := b.Watch(func() {})
		if err != nil {
			t.Fatal(err)
		}
		// Watch does not report a failure that may pass, so ask.
		must(t, <-b.watch.ask(false))
		for range 3 {
			must(t, <-b.watch.ask(true)) // as after a loss
		}
		if i++; i%2 == 0 {
			stop() // before Close or not at all
		}
		must(t, b.Close())
		must(t, b.Close())
		if _, err := b.Watch(func() {}); !errors.Is(err, driver.ErrClosed) {
			t.Errorf("Watch after Close = %v", err)
		}
	})
	if n := countSinks(); n != 0 {
		t.Errorf("%d notification clients could not be unregistered", n)
	}
}

// recording checks what a capture stream delivers.
type recording struct {
	t        *testing.T
	channels int
	frames   int64
	gaps     int64
	blocks   int
	untimed  int
	oldest   time.Duration // greatest age of a block
	jump     time.Duration // greatest disagreement between a block's time and the frames before it
	peak     float32
	last     time.Time
	lastLen  int64
	goal     int64
	done     chan struct{}
}

func (r *recording) capture(c driver.Captured) {
	if r.frames >= r.goal {
		return
	}
	n := int64(len(c.Samples) / r.channels)
	for _, s := range c.Samples {
		r.peak = max(r.peak, s, -s)
	}
	if c.Time.IsZero() {
		r.untimed++
	} else {
		r.oldest = max(r.oldest, time.Since(c.Time))
		if !r.last.IsZero() {
			expected := r.last.Add(time.Duration(framesToTicks(r.lastLen+c.Gap)) * tick)
			r.jump = max(r.jump, c.Time.Sub(expected).Abs())
		}
		r.last, r.lastLen = c.Time, n
	}
	r.blocks++
	r.gaps += c.Gap
	r.frames += n
	if r.frames >= r.goal {
		close(r.done)
	}
}

func record(t *testing.T, channels int, length time.Duration) *recording {
	return &recording{t: t, channels: channels, goal: durationFrames(length), done: make(chan struct{})}
}

// report must follow the end of the stream.
func (r *recording) report(took time.Duration) {
	r.t.Helper()
	r.t.Logf("%d frames in %d blocks over %v; %d lost, %d blocks without a time, oldest %v, jump %v, peak %.4f",
		r.frames, r.blocks, took, r.gaps, r.untimed, r.oldest, r.jump, r.peak)
	want := time.Duration(framesToTicks(r.goal)) * tick
	if took < want*8/10 || took > want+time.Second {
		r.t.Errorf("%v of audio took %v", want, took)
	}
	if r.gaps != 0 {
		r.t.Errorf("%d frames lost", r.gaps)
	}
	if r.untimed != 0 {
		r.t.Errorf("%d blocks have no time", r.untimed)
	}
	if r.oldest > time.Second || r.jump > 20*time.Millisecond {
		r.t.Errorf("times are off: oldest %v, jump %v", r.oldest, r.jump)
	}
}

// TestLoopback captures what the default output plays, which is this test's
// silence and whatever else is playing. It exercises the capture path without
// a microphone.
func TestLoopback(t *testing.T) {
	b := needDevice(t)
	needOutput(t, b)
	for channels := 1; channels <= 2; channels++ {
		// Without a stream playing, loopback delivers nothing.
		o := playSilence(t, b)

		r := record(t, channels, 2*time.Second)
		in, err := b.OpenInput(context.Background(), driver.InputConfig{
			Loopback: true, Channels: channels, Capture: r.capture, OnLost: notLost(t),
		})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		must(t, in.Start())
		await(t, r.done, "loopback audio")
		took := time.Since(start)
		d, ok := in.Latency()
		if !ok || d < 0 || d > time.Second {
			t.Errorf("latency = %v, %v", d, ok)
		}
		must(t, in.Close())
		must(t, o.Close())
		t.Logf("%d channels, latency %v", channels, d)
		r.report(took)
	}
}

// playSilence keeps the default output running.
func playSilence(t *testing.T, b *backend) driver.Stream {
	t.Helper()
	out := newSilent(100 * time.Millisecond)
	o, err := b.OpenOutput(context.Background(), driver.OutputConfig{
		Channels: 2, Render: out.render(2), OnLost: notLost(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	must(t, o.Start())
	await(t, out.reached, "output")
	return o
}

func TestMicrophone(t *testing.T) {
	b := needDevice(t, "GGAU_MIC_TEST")
	id := needInput(t, b)
	if len(list(t, b, driver.Output)) > 0 {
		// Stereo Mix may deliver nothing while nothing plays.
		defer playSilence(t, b).Close()
	}
	for channels := 1; channels <= 2; channels++ {
		r := record(t, channels, 2*time.Second)
		s, err := b.OpenInput(context.Background(), driver.InputConfig{
			DeviceID: id, Channels: channels, Capture: r.capture, OnLost: notLost(t),
		})
		if errors.Is(err, driver.ErrPermission) {
			t.Fatalf("the privacy settings forbid the microphone, reported correctly: %v", err)
		}
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		must(t, s.Start())
		await(t, r.done, "the microphone")
		took := time.Since(start)
		d, ok := s.Latency()
		must(t, s.Close())
		t.Logf("%d channels, latency %v %v", channels, d, ok)
		r.report(took)
	}
}

func TestDuplex(t *testing.T) {
	b := needDevice(t, "GGAU_MIC_TEST")
	needOutput(t, b)
	id := needInput(t, b)
	build := windows.RtlGetVersion().BuildNumber
	names := map[driver.EchoState]string{
		driver.EchoUnknown: "unknown", driver.EchoUnavailable: "unavailable",
		driver.EchoDisabled: "disabled", driver.EchoOn: "on",
	}
	for _, c := range []struct {
		name string
		mode driver.EchoMode
	}{{"preferred", driver.EchoPreferred}, {"required", driver.EchoRequired}, {"off", driver.EchoOff}} {
		t.Run(c.name, func(t *testing.T) {
			out := newSilent(time.Second)
			r := record(t, 1, 2*time.Second)
			d, err := b.OpenDuplex(context.Background(), driver.DuplexConfig{
				InputID: id, OutputChannels: 2, Echo: c.mode, Render: out.render(2), Capture: r.capture, OnLost: notLost(t),
			})
			if c.mode == driver.EchoRequired && errors.Is(err, driver.ErrUnsupported) {
				t.Logf("not available here: %v", err)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			opened := d.Echo()
			start := time.Now()
			must(t, d.Start())
			await(t, out.reached, "output")
			await(t, r.done, "the microphone")
			took := time.Since(start)
			delay, ok := d.Latency()
			t.Logf("echo %s when opened, %s after two seconds; output latency %v %v",
				names[opened], names[d.Echo()], delay, ok)
			if c.mode == driver.EchoRequired && opened != driver.EchoOn {
				t.Errorf("a required echo canceller is %s", names[opened])
			}
			if build < 22000 && opened != driver.EchoUnknown {
				t.Errorf("echo is %s on a build that cannot tell", names[opened])
			}
			must(t, d.Close())
			r.report(took)
		})
	}
}

// TestDefaultSwitch needs a hand: change the default output, or unplug it.
func TestDefaultSwitch(t *testing.T) {
	b := needDevice(t, "GGAU_SWITCH_TEST")
	needOutput(t, b)
	changed := make(chan struct{}, 100)
	stop, err := b.Watch(func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	lost := make(chan error, 1)
	var s driver.Stream
	s, err = b.OpenOutput(context.Background(), driver.OutputConfig{
		Channels: 2, Render: newSilent(time.Hour).render(2),
		OnLost: func(err error) { s.Close(); lost <- err },
	})
	if err != nil {
		t.Fatal(err)
	}
	must(t, s.Start())
	t.Log("change the default output device within 30 seconds")
	select {
	case err := <-lost:
		t.Logf("lost: %v; %d changes seen", err, len(changed))
		if !errors.Is(err, driver.ErrDeviceChanged) {
			t.Errorf("lost with %v, want ErrDeviceChanged", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("not lost; %d changes seen", len(changed))
	}
	if _, err := b.Devices(context.Background(), driver.Output); err != nil {
		t.Error(err)
	}
}

// TestNamedLoss needs a hand, see GGAU_LOSS_TEST. It holds a running and a
// stopped stream on a device chosen by its ID.
func TestNamedLoss(t *testing.T) {
	how := os.Getenv("GGAU_LOSS_TEST")
	wants := map[string]error{"removed": driver.ErrNoDevice, "changed": driver.ErrDeviceChanged}
	want := wants[how]
	if want == nil {
		t.Skip("set GGAU_LOSS_TEST to removed or changed to run")
	}
	b := needDevice(t)
	outputs := needOutput(t, b)
	id := pick(t, outputs, "GGAU_TEST_OUTPUT")
	if id == "" {
		id = outputs[0].ID
		t.Logf("using %s", outputs[0].Name)
	}
	open := func() (driver.Stream, chan error, error) {
		lost := make(chan error, 1)
		s, err := b.OpenOutput(context.Background(), driver.OutputConfig{
			DeviceID: id, Channels: 2, Render: newSilent(time.Hour).render(2), OnLost: func(err error) { lost <- err },
		})
		return s, lost, err
	}
	run, runLost, err := open()
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	idle, idleLost, err := open()
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	must(t, run.Start())
	t.Logf("waiting 60 seconds for the device to be %s", how)
	select {
	case err = <-runLost:
	case <-time.After(60 * time.Second):
		t.Fatal("not lost")
	}
	t.Logf("running stream: %v", err)
	if !errors.Is(err, want) {
		// Windows may break the stream before it lists the device as gone.
		var again error
		for end := time.Now().Add(5 * time.Second); how == "removed" && !errors.Is(again, want) && time.Now().Before(end); {
			time.Sleep(100 * time.Millisecond)
			var s driver.Stream
			if s, _, again = open(); again == nil {
				s.Close()
			}
		}
		if !errors.Is(again, want) {
			t.Errorf("lost with %v and reopened with %v, want %v", err, again, want)
		}
	}
	err = idle.Start()
	select {
	case lost := <-idleLost:
		t.Logf("stopped stream: OnLost: %v", lost)
		err = lost
	default:
		t.Logf("stopped stream: Start: %v", err)
	}
	// A format change need not break a stream that was stopped.
	if !errors.Is(err, want) && !(err == nil && how == "changed") {
		t.Errorf("stopped stream ended with %v, want %v", err, want)
	}
}
