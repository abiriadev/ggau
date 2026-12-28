package coreaudio

import (
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ironpark/ggau/internal/driver"
)

const (
	defaultBuffer = 100 * time.Millisecond
	maxBuffer     = 2 * time.Second
	bufferLength  = 25 * time.Millisecond // of one of the buffers the queue is made of
	minBuffers    = 4
	maxBuffers    = 16

	inputFrames  = driver.SampleRate / 100
	inputBuffers = 16

	// moveTime is how long a queue may take to resume after its device changed.
	moveTime = 3 * time.Second
)

// queue is what AudioQueue output and input share. AudioQueue converts to the
// device's format, and a queue without a device tracks the default one.
type queue struct {
	control
	sys    *system
	q      uintptr
	handle uintptr
	bufs   []*queueBuffer
	ch     int

	// Guarded by mu.
	end   *endpoint
	watch *watcher
	guard func() // stops the timer that checks for signs of life
	life  int    // tells that timer from one stopped too late

	args    scratch
	beats   atomic.Uint64 // counts callbacks
	device  atomic.Int64  // the device's own latency
	latency atomic.Int64  // measured in the last callback, 0 before the first
}

// prepare finishes a queue that newOutput or newInput made.
func (q *queue) prepare(size, count int) error {
	if q.end.uid != "" {
		if st := q.sys.queues.setDevice(q.q, q.end.uid); st != 0 {
			return failure("select device", st)
		}
	}
	for range count {
		b, st := q.sys.queues.allocate(q.q, uint32(size*q.ch*4))
		if st != 0 {
			return failure("AudioQueueAllocateBuffer", st)
		}
		b.size = uint32(size * q.ch * 4)
		q.bufs = append(q.bufs, b)
	}
	if err := q.follow(q.end.dev); err != nil {
		return err
	}
	q.check() // for what changed before the listeners were in place
	return nil
}

// follow observes dev from now on. mu is held, or the queue is still private.
func (q *queue) follow(dev uint32) error {
	if q.watch != nil {
		q.watch.stop()
		q.watch = nil
	}
	q.sys.hal.bind(q.end, dev)
	q.device.Store(int64(q.sys.hal.latency(dev, q.end.kind) * float64(time.Second)))
	w, err := q.sys.watch(func() { go q.locked(q.check) }, q.end.properties()...)
	q.watch = w
	return err
}

// check looks at the device after a property changed. mu is held.
func (q *queue) check() {
	if q.closed || q.lost != nil {
		return
	}
	switch q.sys.hal.inspect(q.end) {
	case moved:
		if dev := q.sys.hal.defaultDevice(q.end.kind); dev != 0 {
			q.follow(dev) // without listeners the next move goes unseen, but the queue still tracks it
		}
		q.expectLife()
	case reformatted:
		q.follow(q.end.dev)
		q.expectLife()
	case gone:
		if q.end.uid != "" {
			q.lose(lostDevice("device removed", driver.ErrNoDevice))
			return
		}
		q.expectLife() // the default moves next
	}
}

// expectLife gives up on the queue unless it keeps running on the new device.
func (q *queue) expectLife() {
	if !q.running {
		return
	}
	q.calm()
	seen, life := q.beats.Load(), q.life
	q.guard = q.sys.after(moveTime, func() {
		q.locked(func() {
			if !q.running || q.life != life {
				return
			}
			q.calm()
			if q.beats.Load() == seen || !q.onDevice() {
				q.lose(lostDevice("queue did not resume", driver.ErrDeviceChanged))
			}
		})
	})
}

// onDevice reports whether this process plays or records on the device.
func (q *queue) onDevice() bool {
	v, err := q.sys.hal.u32(q.end.dev, propRunning, scopeGlobal)
	return err == nil && v != 0
}

func (q *queue) calm() {
	q.life++
	if q.guard != nil {
		q.guard()
		q.guard = nil
	}
}

func (q *queue) halt() {
	q.calm()
	q.sys.queues.stop(q.q)
	q.latency.Store(0)
}

func (q *queue) dispose() {
	if q.watch != nil {
		q.watch.stop()
	}
	q.sys.queues.dispose(q.q)
}

// output plays through an AudioQueue. Ported from oto, see FORK.md.
type output struct {
	queue
	render driver.RenderFunc
	frames int       // per buffer
	at     timeStamp // when the last buffer plays
	now    timeStamp
}

func openOutput(sys *system, cfg driver.OutputConfig) (driver.Stream, error) {
	end, err := sys.hal.endpoint(cfg.DeviceID, driver.Output)
	if err != nil {
		return nil, err
	}
	cycle, _ := sys.hal.u32(end.dev, propBufferFrames, scopeGlobal)
	count, size := split(cfg.Buffer, int(cycle))
	o := &output{render: cfg.Render, frames: size}
	o.sys, o.ch, o.end = sys, cfg.Channels, end
	o.init(o, cfg.OnLost)
	o.handle = outputHandles.add(o)
	var st int32
	if o.q, st = sys.queues.newOutput(floatFormat(cfg.Channels), o.handle); st != 0 {
		outputHandles.remove(o.handle)
		return nil, failure("AudioQueueNewOutput", st)
	}
	if err := o.prepare(size, count); err != nil {
		o.Close()
		return nil, err
	}
	return o, nil
}

// split divides the wanted length into buffers. A queue shorter than three
// cycles of the device runs dry.
func split(want time.Duration, cycle int) (count, size int) {
	if want <= 0 {
		want = defaultBuffer
	}
	total := max(frames(min(want, maxBuffer)), 3*cycle, 3*256)
	count = clamp(total/frames(bufferLength), minBuffers, maxBuffers)
	return count, (total + count - 1) / count
}

func (o *output) reset() { o.at = timeStamp{} }

func (o *output) dispose() {
	o.queue.dispose()
	outputHandles.remove(o.handle)
}

func (o *output) start() (err error) {
	onThread(func() {
		for !o.enter(0) {
			if !o.open.Load() {
				return
			}
			runtime.Gosched() // a callback from before the last Stop is leaving
		}
		defer o.leave(0)
		for _, b := range o.bufs {
			if !o.open.Load() {
				return // stopped from Render
			}
			if err = o.fill(b); err != nil {
				return
			}
		}
	})
	if err != nil || !o.open.Load() {
		return err
	}
	return failure("AudioQueueStart", o.sys.queues.start(o.q))
}

// fill renders the next buffer and queues it.
func (o *output) fill(b *queueBuffer) error {
	d := b.samples(o.frames * o.ch)
	if o.late() {
		// The queue ran dry and is ahead of us. It would drop what we render, so
		// catch up with silence.
		clear(d)
	} else {
		o.render(d)
	}
	done := o.sys.ticks()
	b.size = uint32(len(d) * 4)
	if !o.open.Load() {
		return nil
	}
	if st := o.sys.queues.enqueueAt(&o.args, o.q, b, &o.at); st != 0 {
		return enqueueFailure(st)
	}
	if o.at.has(stampHostValid) {
		wait := o.sys.span(done, o.at.host)
		// A queue that moves to another device may start its clock over.
		if wait > 0 && wait < maxBuffer+moveTime {
			o.latency.Store(int64(wait) + o.device.Load())
		}
	}
	return nil
}

func (o *output) late() bool {
	return o.at.has(stampHostValid) &&
		o.sys.queues.now(&o.args, o.q, &o.now) == 0 && o.now.has(stampSampleValid) &&
		o.at.sample+float64(o.frames) < o.now.sample
}

func (o *output) Latency() (time.Duration, bool) {
	if d := o.latency.Load(); d != 0 {
		return time.Duration(d), true
	}
	return duration(float64(len(o.bufs)*o.frames)) + time.Duration(o.device.Load()), true
}

func onQueueOutput(handle, _ uintptr, b *queueBuffer) {
	o := outputHandles.get(handle)
	if o == nil || !o.enter(0) {
		return
	}
	o.beats.Add(1)
	if err := o.fill(b); err != nil {
		o.fail(err)
	}
	o.leave(0)
}

func enqueueFailure(st int32) error {
	if st == errQueueBufferInQueue {
		return nil // by Start, before a callback from an earlier run came in
	}
	return failure("AudioQueueEnqueueBuffer", st)
}

// fail ends the stream, unless the call failed because it is being stopped.
func (q *queue) fail(err error) {
	if err != nil && q.open.Load() {
		q.lose(err)
	}
}

// input records through an AudioQueue.
type input struct {
	queue
	capture driver.CaptureFunc
	mix     []float32 // for a channel count that differs from the queue's
	line    timeline
}

func openInput(sys *system, cfg driver.InputConfig) (driver.Stream, error) {
	end, err := sys.hal.endpoint(cfg.DeviceID, driver.Input)
	if err != nil {
		return nil, err
	}
	i := &input{capture: cfg.Capture}
	i.sys, i.end = sys, end
	i.ch = clamp(end.channels, 1, 2)
	if i.ch != cfg.Channels {
		i.mix = make([]float32, inputFrames*cfg.Channels)
	}
	i.init(i, cfg.OnLost)
	i.handle = inputHandles.add(i)
	var st int32
	if i.q, st = sys.queues.newInput(floatFormat(i.ch), i.handle); st != 0 {
		inputHandles.remove(i.handle)
		return nil, failure("AudioQueueNewInput", st)
	}
	if err := i.prepare(inputFrames, inputBuffers); err != nil {
		i.Close()
		return nil, err
	}
	return i, nil
}

func (i *input) reset() { i.line = timeline{} }

func (i *input) dispose() {
	i.queue.dispose()
	inputHandles.remove(i.handle)
}

func (i *input) start() error {
	var args scratch // a late callback may be using the other
	for _, b := range i.bufs {
		if err := enqueueFailure(i.sys.queues.enqueue(&args, i.q, b)); err != nil {
			return err
		}
	}
	return failure("AudioQueueStart", i.sys.queues.start(i.q))
}

func onQueueInput(handle, _ uintptr, b *queueBuffer, t *timeStamp, _ uint32, _ unsafe.Pointer) {
	i := inputHandles.get(handle)
	if i == nil || !i.enter(0) {
		return
	}
	i.beats.Add(1)
	i.take(b, t)
	if i.open.Load() {
		if st := i.sys.queues.enqueue(&i.args, i.q, b); st != 0 {
			i.fail(enqueueFailure(st))
		}
	}
	i.leave(0)
}

func (i *input) take(b *queueBuffer, t *timeStamp) {
	n := int(b.size) / (4 * i.ch)
	if n == 0 {
		return
	}
	c := driver.Captured{Gap: i.line.gap(t, n, i.sys.perTick), Samples: b.samples(n * i.ch)}
	if i.mix != nil {
		c.Samples = remix(i.mix, c.Samples, i.ch)
	}
	if t.has(stampHostValid) {
		age := i.sys.span(t.host, i.sys.ticks()) + time.Duration(i.device.Load())
		i.latency.Store(int64(age))
		c.Time = time.Now().Add(-age)
	}
	i.capture(c)
}

func (i *input) Latency() (time.Duration, bool) {
	d := i.latency.Load()
	return time.Duration(d), d != 0
}

// remix converts src with ch channels to the other of mono and stereo.
func remix(dst, src []float32, ch int) []float32 {
	if ch == 1 {
		for i, v := range src {
			dst[2*i], dst[2*i+1] = v, v
		}
		return dst[:2*len(src)]
	}
	for i := range len(src) / 2 {
		dst[i] = (src[2*i] + src[2*i+1]) / 2
	}
	return dst[:len(src)/2]
}
