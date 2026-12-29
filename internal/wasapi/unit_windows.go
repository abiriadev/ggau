package wasapi

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ggstaxx/ggau/internal/driver"
)

// idleCheck is how long a running device may be silent before it is asked
// whether it is still there. A lost device usually signals its event, but that
// is not promised.
const idleCheck = 500 // milliseconds

// loopbackCheck is that for a loopback, which gets no events before Windows 10
// version 1703 and must be read before its buffer is full.
const loopbackCheck = 50 // milliseconds

// unit is the device of a stream: an output, an input or both, serviced by the
// one thread that opened them.
type unit struct {
	out    *renderer
	in     *capturer
	echo   *echo // set for a call
	task   string
	broken func()        // called when the audio service or a device went away
	delay  *atomic.Int64 // the latency to report, in ticks plus one
	leave  func()
	revert func()

	events [3]windows.Handle // signal, then those of out and in
	halves [3]half
	count  uint32
	due    uint32 // the index of the event that ended the last wait

	mu     sync.Mutex
	signal windows.Handle // zero once closed
}

// half is one direction of a unit.
type half interface {
	open(e *iEnumerator, event windows.Handle) error
	start() error
	stop() error
	service(halted *atomic.Bool) error
	close()
}

func newUnit(out *renderer, in *capturer) *unit {
	u := &unit{out: out, in: in, task: "Audio"}
	if out != nil {
		u.delay = &out.delay
	} else {
		u.delay = &in.delay
	}
	return u
}

func newEvent() (windows.Handle, error) {
	h, err := windows.CreateEventEx(nil, nil, 0, windows.EVENT_ALL_ACCESS)
	if err != nil {
		return 0, fmt.Errorf("wasapi: CreateEventEx: %w", err)
	}
	return h, nil
}

// endpoints returns the devices in use. It must not be called while u is opening.
func (u *unit) endpoints() []endpoint {
	var ends []endpoint
	if u.out != nil {
		ends = append(ends, u.out.endpoint)
	}
	if u.in != nil {
		ends = append(ends, u.in.endpoint)
	}
	return ends
}

// lost turns an error from a device into the one to report.
func (u *unit) lost(err error) error {
	if !deviceGone(err) {
		return err
	}
	u.broken()
	// All devices are asked about: one that is gone for good matters more than
	// another that failed first. If the OS cannot say, it is worth another try.
	now, lookErr := look(u.endpoints())
	return lostError(err, lookErr == nil && errors.Is(now.lost(u.endpoints()), driver.ErrNoDevice))
}

func (u *unit) open() error { return u.lost(u.openAll()) }

func (u *unit) openAll() (err error) {
	if u.leave, err = joinCOM(); err != nil {
		return err
	}
	signal, err := newEvent()
	if err != nil {
		return err
	}
	u.events[0], u.count = signal, 1
	u.mu.Lock()
	u.signal = signal
	u.mu.Unlock()

	e, err := newEnumerator()
	if err != nil {
		return err
	}
	defer release(&e)
	if u.out != nil {
		if err := u.add(e, u.out); err != nil {
			return err
		}
	}
	if u.in != nil {
		if err := u.add(e, u.in); err != nil {
			return err
		}
	}
	if u.echo != nil {
		if err := u.echo.open(u.in.client.iClient, u.out.id, u.wake); err != nil {
			return err
		}
	}
	u.revert = boost(u.task)
	return nil
}

func (u *unit) add(e *iEnumerator, h half) error {
	event, err := newEvent()
	if err != nil {
		return err
	}
	u.events[u.count], u.halves[u.count] = event, h
	u.count++
	return h.open(e, event)
}

func (u *unit) close() {
	if u.echo != nil {
		u.echo.close()
	}
	for _, h := range u.halves {
		if h != nil {
			h.close()
		}
	}
	u.mu.Lock()
	u.signal = 0
	u.mu.Unlock()
	for i := range u.count {
		windows.CloseHandle(u.events[i])
	}
	u.count = 0
	if u.revert != nil {
		u.revert()
	}
	if u.leave != nil {
		u.leave()
	}
}

func (u *unit) wake() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.signal != 0 {
		windows.SetEvent(u.signal)
	}
}

func (u *unit) start() error {
	for _, h := range u.halves {
		if h == nil {
			continue
		}
		if err := h.start(); err != nil {
			return u.lost(err)
		}
	}
	if u.echo != nil {
		u.echo.update() // some effects are known only once the stream runs
	}
	return nil
}

func (u *unit) stop() error {
	var first error
	for _, h := range u.halves {
		if h == nil {
			continue
		}
		if err := h.stop(); err != nil && first == nil {
			first = err
		}
	}
	return u.lost(first)
}

func (u *unit) wait(running bool) error {
	n, timeout := u.count, uint32(idleCheck)
	if u.in != nil && u.in.loopback {
		timeout = loopbackCheck
	}
	if !running {
		n, timeout = 1, windows.INFINITE
	}
	r, err := windows.WaitForMultipleObjects(u.events[:n], false, timeout)
	switch {
	case err != nil:
		return fmt.Errorf("wasapi: WaitForMultipleObjects: %w", err)
	case r == uint32(windows.WAIT_TIMEOUT):
		u.due = n
	case r < n: // WAIT_OBJECT_0 is zero
		u.due = r
	default:
		return fmt.Errorf("wasapi: WaitForMultipleObjects returned %#x", r)
	}
	if u.due == 0 && u.echo != nil {
		u.echo.refresh()
	}
	return nil
}

func (u *unit) service(halted *atomic.Bool) error {
	for i := uint32(1); i < u.count; i++ {
		if u.due != i && u.due != u.count {
			continue
		}
		h := u.halves[i]
		if err := h.service(halted); err != nil {
			return u.lost(err)
		}
	}
	return nil
}

func (u *unit) latency() (time.Duration, bool) {
	d := u.delay.Load()
	return time.Duration(d-1) * tick, d != 0
}

// renderer is the output half.
type renderer struct {
	endpoint
	channels int
	category int32
	length   func(period ticks) ticks
	render   driver.RenderFunc
	delay    atomic.Int64

	client client
	buffer *iRender
	clock  *iClock
	target uint32 // frames to keep queued
	play   playout
}

func (o *renderer) open(e *iEnumerator, event windows.Handle) error {
	d, err := o.find(e)
	if err != nil {
		return err
	}
	defer release(&d)
	o.client, err = openClient(d, clientConfig{channels: o.channels, category: o.category, length: o.length})
	if err != nil {
		return outputError(err)
	}
	if err := o.client.setEvent(event); err != nil {
		return err
	}
	if o.buffer, err = service[iRender](o.client.iClient, &iidIAudioRenderClient, "IAudioRenderClient"); err != nil {
		return err
	}
	o.target = queueTarget(o.client.length, o.client.frames)
	// Without a clock the latency is less exact, nothing more.
	if c, err := service[iClock](o.client.iClient, &iidIAudioClock, "IAudioClock"); err == nil {
		o.clock = c
	}
	return nil
}

func (o *renderer) close() {
	if o.client.iClient != nil {
		o.client.stop()
	}
	// The services go before the client they belong to, on the same thread.
	release(&o.clock)
	release(&o.buffer)
	release(&o.client.iClient)
}

func (o *renderer) start() error {
	o.play = playout{hardware: o.client.streamLatency()}
	if o.clock != nil {
		o.play.freq = o.clock.frequency()
	}
	// The queue is filled first, so that the device does not begin with a gap.
	if err := o.fill(); err != nil {
		return err
	}
	return o.client.start()
}

func (o *renderer) stop() error { return o.client.stop() }

func (o *renderer) service(halted *atomic.Bool) error {
	if halted.Load() {
		return nil
	}
	return o.fill()
}

func (o *renderer) fill() error {
	padding, err := o.client.padding()
	if err != nil {
		return err
	}
	if padding >= o.target {
		return nil
	}
	frames := o.target - padding
	p, err := o.buffer.buffer(frames)
	if err != nil {
		return err
	}
	o.render(unsafe.Slice(p, int(frames)*o.channels))
	if err := o.buffer.release(frames); err != nil {
		return err
	}
	o.play.written += int64(frames)
	o.play.padding = padding + frames
	o.measure()
	return nil
}

func (o *renderer) measure() {
	o.play.pos = 0
	if o.play.freq != 0 {
		if pos, at, ok := o.clock.position(); ok {
			o.play.pos, o.play.at = pos, at
		}
	}
	o.play.now = counter()
	o.delay.Store(int64(o.play.latency()/tick) + 1)
}

// capturer is the input half.
type capturer struct {
	endpoint
	channels int
	category int32
	raw      bool
	loopback bool // record what an output device plays
	capture  driver.CaptureFunc
	delay    atomic.Int64

	client  client
	buffer  *iCapture
	silence []float32
	gaps    gapCounter
	clock   wallClock
	extra   ticks // GetStreamLatency
}

func (c *capturer) open(e *iEnumerator, event windows.Handle) error {
	d, err := c.find(e)
	if err != nil {
		return err
	}
	defer release(&d)
	cfg := clientConfig{
		channels: c.channels,
		category: c.category,
		raw:      c.raw,
		length:   func(period ticks) ticks { return bufferLength(captureBuffer, period) },
	}
	if c.loopback {
		cfg.flags = streamLoopback
	}
	if c.client, err = openClient(d, cfg); err != nil {
		if c.loopback {
			err = outputError(err) // it is an output that was opened
		}
		return err
	}
	if err := c.client.setEvent(event); err != nil {
		return err
	}
	c.buffer, err = service[iCapture](c.client.iClient, &iidIAudioCaptureClient, "IAudioCaptureClient")
	if err != nil {
		return err
	}
	c.silence = make([]float32, int(c.client.frames)*c.channels)
	return nil
}

func (c *capturer) close() {
	if c.client.iClient != nil {
		c.client.stop()
	}
	release(&c.buffer)
	release(&c.client.iClient)
}

func (c *capturer) start() error {
	c.gaps = gapCounter{}
	c.extra = c.client.streamLatency()
	c.clock = wallClock{time.Now(), counter()}
	return c.client.start()
}

func (c *capturer) stop() error { return c.client.stop() }

func (c *capturer) service(halted *atomic.Bool) error {
	for !halted.Load() {
		p, k, err := c.buffer.buffer()
		if err != nil || k.frames == 0 {
			return err
		}
		c.deliver(p, k)
		if err := c.buffer.release(k.frames); err != nil {
			return err
		}
	}
	return nil
}

func (c *capturer) deliver(p *float32, k packet) {
	n := int(k.frames) * c.channels
	var samples []float32
	if k.flags&bufferSilent != 0 || p == nil {
		// The buffer's content is undefined then.
		if n > len(c.silence) {
			c.silence = make([]float32, n)
		}
		samples = c.silence[:n]
		clear(samples) // the last callback may have written to it
	} else {
		samples = unsafe.Slice(p, n)
	}
	now := counter()
	if !believable(k.at, now) {
		k.flags |= bufferTimestampError
	}
	out := driver.Captured{Samples: samples, Gap: c.gaps.add(k)}
	delay := framesToTicks(int64(k.frames)) + c.extra
	if k.flags&bufferTimestampError == 0 {
		out.Time = c.clock.time(k.at)
		delay = max(now-k.at, 0)
	}
	c.delay.Store(delay + 1)
	c.capture(out)
}
