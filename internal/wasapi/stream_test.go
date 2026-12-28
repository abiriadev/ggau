package wasapi

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggau/internal/driver"
)

// goid stands in for a thread id: a stream locks its goroutine to its thread.
func goid() uint32 {
	var b [64]byte
	f := bytes.Fields(b[:runtime.Stack(b[:], false)])
	n, _ := strconv.Atoi(string(f[1]))
	return uint32(n)
}

// fakeDevice delivers audio whenever the test sends on due.
type fakeDevice struct {
	t        *testing.T
	callback func()
	due      chan struct{}
	signal   chan struct{}
	errs     chan error // next result of service

	opening  chan struct{} // if set, open receives twice: on entry and before it returns
	openErr  error
	startErr error

	thread  uint32
	active  atomic.Bool
	starts  atomic.Int32
	stops   atomic.Int32
	calls   atomic.Int32
	closed  atomic.Bool
	pending bool
}

func newFake(t *testing.T) *fakeDevice {
	return &fakeDevice{t: t, due: make(chan struct{}), signal: make(chan struct{}, 1), errs: make(chan error, 1)}
}

func (d *fakeDevice) onThread(op string) {
	if goid() != d.thread {
		d.t.Errorf("%s ran off the stream's thread", op)
	}
	if d.closed.Load() {
		d.t.Errorf("%s after close", op)
	}
}

func (d *fakeDevice) open() error {
	d.thread = goid()
	if d.opening != nil {
		<-d.opening
		<-d.opening
	}
	return d.openErr
}

func (d *fakeDevice) start() error {
	d.onThread("start")
	if d.active.Load() {
		d.t.Error("started twice")
	}
	d.starts.Add(1)
	if d.startErr != nil {
		return d.startErr
	}
	d.active.Store(true)
	return nil
}

func (d *fakeDevice) stop() error {
	d.onThread("stop")
	d.stops.Add(1)
	d.active.Store(false)
	return nil
}

func (d *fakeDevice) wait(running bool) error {
	d.onThread("wait")
	if running != d.active.Load() {
		d.t.Errorf("wait(%v) while active is %v", running, d.active.Load())
	}
	due := d.due
	if !running {
		due = nil
	}
	select {
	case <-d.signal:
	case <-due:
		d.pending = true
	}
	return nil
}

func (d *fakeDevice) service(halted *atomic.Bool) error {
	d.onThread("service")
	select {
	case err := <-d.errs:
		return err
	default:
	}
	if !d.pending {
		return nil
	}
	d.pending = false
	// Two callbacks are due, as when packets have piled up.
	for range 2 {
		if halted.Load() {
			break
		}
		d.calls.Add(1)
		if d.callback != nil {
			d.callback()
		}
	}
	return nil
}

func (d *fakeDevice) close() {
	d.onThread("close")
	d.closed.Store(true)
}

func (d *fakeDevice) wake() {
	select {
	case d.signal <- struct{}{}:
	default:
	}
}

func (d *fakeDevice) latency() (time.Duration, bool) { return time.Millisecond, true }

func openFake(t *testing.T, d *fakeDevice, onLost driver.LostFunc) *stream {
	t.Helper()
	s, err := openStream(context.Background(), d, onLost, nil, goid)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestStreamCycles(t *testing.T) {
	d := newFake(t)
	s := openFake(t, d, func(err error) { t.Errorf("lost: %v", err) })
	must(t, s.Stop()) // before any start
	for range 20 {
		must(t, s.Start())
		must(t, s.Start())
		d.due <- struct{}{}
		must(t, s.Stop())
		if d.active.Load() {
			t.Fatal("running after Stop")
		}
		must(t, s.Stop())
	}
	if n := d.starts.Load(); n != 20 {
		t.Errorf("%d starts, want 20", n)
	}
	must(t, s.Close())
	must(t, s.Close())
	if !d.closed.Load() {
		t.Error("the device is open after Close")
	}
	if err := s.Start(); !errors.Is(err, driver.ErrClosed) {
		t.Errorf("Start after Close = %v", err)
	}
	must(t, s.Stop())
	if !s.isGone() {
		t.Error("a closed stream is not gone")
	}
	if _, ok := s.Latency(); ok {
		t.Error("a closed stream has a latency")
	}
}

func TestStreamCallsFromCallback(t *testing.T) {
	for _, c := range []struct {
		name   string
		act    func(*stream)
		closed bool
		starts int32
	}{
		{"stop", func(s *stream) { s.Stop() }, false, 1},
		{"close", func(s *stream) { s.Close() }, true, 1},
		{"stop and close", func(s *stream) { s.Stop(); s.Close(); s.Stop() }, true, 1},
		{"restart", func(s *stream) { s.Stop(); s.Start() }, false, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := newFake(t)
			var s *stream
			acted := make(chan struct{}, 2)
			d.callback = func() {
				c.act(s)
				acted <- struct{}{}
			}
			s = openFake(t, d, func(err error) { t.Errorf("lost: %v", err) })
			must(t, s.Start())
			d.due <- struct{}{}
			<-acted
			if c.closed {
				<-s.ended
			}
			// A Stop that comes first rightly makes the restart needless.
			for end := time.Now().Add(10 * time.Second); d.starts.Load() < c.starts && time.Now().Before(end); {
				time.Sleep(10 * time.Microsecond)
			}
			must(t, s.Stop())
			// Of the two callbacks due, the second must not have happened.
			if n := d.calls.Load(); n != 1 {
				t.Errorf("%d callbacks, want 1", n)
			}
			if n := d.starts.Load(); n != c.starts {
				t.Errorf("%d starts, want %d", n, c.starts)
			}
			must(t, s.Close())
		})
	}
}

func TestStreamCloseWaitsForCallback(t *testing.T) {
	d := newFake(t)
	entered, leave := make(chan struct{}), make(chan struct{})
	var left atomic.Bool
	enter := sync.OnceFunc(func() { close(entered) })
	d.callback = func() {
		left.Store(false)
		enter()
		<-leave
		left.Store(true)
	}
	s := openFake(t, d, nil)
	must(t, s.Start())
	d.due <- struct{}{}
	<-entered
	done := make(chan struct{})
	go func() {
		s.Close()
		if !left.Load() {
			t.Error("Close returned during a callback")
		}
		close(done)
	}()
	close(leave)
	<-done
}

func TestStreamLost(t *testing.T) {
	broken := errors.New("unplugged")
	for _, how := range []string{"service", "fail", "fail stopped"} {
		t.Run(how, func(t *testing.T) {
			d := newFake(t)
			lost := make(chan error, 2)
			var s *stream
			s = openFake(t, d, func(err error) {
				if !d.closed.Load() {
					t.Error("OnLost came before the device was released")
				}
				s.Close() // must not deadlock
				s.Stop()
				lost <- err
			})
			if how != "fail stopped" {
				must(t, s.Start())
			}
			if how == "service" {
				d.errs <- broken
				d.due <- struct{}{}
			} else {
				s.fail(broken)
			}
			if err := <-lost; err != broken {
				t.Errorf("lost with %v", err)
			}
			if err := s.Start(); !errors.Is(err, driver.ErrClosed) || !errors.Is(err, broken) {
				t.Errorf("Start after loss = %v", err)
			}
			must(t, s.Stop())
			s.fail(broken)
			must(t, s.Close())
			if len(lost) != 0 {
				t.Error("OnLost came twice")
			}
		})
	}
}

func TestStreamStartError(t *testing.T) {
	d := newFake(t)
	d.startErr = errors.New("cannot start")
	s := openFake(t, d, func(err error) { t.Errorf("lost: %v", err) })
	if err := s.Start(); err != d.startErr {
		t.Errorf("Start = %v", err)
	}
	if d.stops.Load() == 0 {
		t.Error("a half-started device was not stopped")
	}
	must(t, s.Stop())
	must(t, s.Close())
}

func TestStreamStartErrorInCallbackIsLoss(t *testing.T) {
	d := newFake(t)
	lost := make(chan error, 1)
	cannot := errors.New("cannot start")
	var s *stream
	d.callback = func() {
		d.startErr = cannot
		s.Stop()
		s.Start()
	}
	s = openFake(t, d, func(err error) { lost <- err })
	must(t, s.Start())
	d.due <- struct{}{}
	if err := <-lost; err != cannot {
		t.Errorf("lost with %v", err)
	}
	must(t, s.Close())
}

func TestStreamOpen(t *testing.T) {
	d := newFake(t)
	d.openErr = driver.ErrPermission
	ended := false
	_, err := openStream(context.Background(), d, func(error) { t.Error("OnLost after a failed open") },
		func() { ended = true }, goid)
	if err != driver.ErrPermission || !d.closed.Load() || !ended {
		t.Errorf("open = %v, closed %v, ended %v", err, d.closed.Load(), ended)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d = newFake(t)
	if _, err := openStream(ctx, d, nil, nil, goid); !errors.Is(err, context.Canceled) || d.thread != 0 {
		t.Errorf("open with a canceled context = %v", err)
	}
}

func TestStreamOpenAbandoned(t *testing.T) {
	d := newFake(t)
	d.opening = make(chan struct{})
	ended := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error)
	go func() {
		_, err := openStream(ctx, d, func(error) { t.Error("OnLost") }, func() { close(ended) }, goid)
		result <- err
	}()
	d.opening <- struct{}{}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Errorf("open = %v", err)
	}
	d.opening <- struct{}{}
	<-ended
	if !d.closed.Load() {
		t.Error("a stream that opened late was left open")
	}
}

func TestStreamConcurrent(t *testing.T) {
	d := newFake(t)
	s := openFake(t, d, nil)
	d.callback = func() { s.Latency() }
	quit := make(chan struct{})
	var feeder, users sync.WaitGroup
	feeder.Go(func() {
		for {
			select {
			case d.due <- struct{}{}:
			case <-quit:
				return
			}
		}
	})
	for range 4 {
		users.Go(func() {
			for range 100 {
				s.Start()
				s.Latency()
				s.Stop()
			}
		})
	}
	users.Wait()
	must(t, s.Start())
	users.Go(func() { s.Stop() })
	users.Go(func() { s.Start() })
	users.Go(func() { s.Close() })
	users.Go(func() { s.fail(driver.ErrDeviceChanged) })
	users.Wait()
	must(t, s.Close())
	close(quit)
	feeder.Wait()
}
