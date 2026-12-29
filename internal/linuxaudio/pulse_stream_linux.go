package linuxaudio

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ggstaxx/ggau/internal/driver"
	"github.com/jfreymuth/pulse/proto"
)

const (
	firstReport    = 20 * time.Millisecond
	reportInterval = 100 * time.Millisecond
)

// pulseStream is a playback stream, a record stream or both, on a connection of
// its own. The worker goroutine renders and talks to the server; captured audio
// is handed over on the connection's reader goroutine.
//
// It does not reconnect: when the server or the device goes away it reports
// OnLost, and opening the next stream waits for the server to return.
type pulseStream struct {
	cfg  streamConfig
	conn *pulseConn
	out  *pulseOut // nil without playback
	in   *pulseIn  // nil without recording
	def  defaults  // when last looked at
	pair echoPair  // the echo canceller chosen for the streams, if any

	opened  atomic.Bool // the fields above are set and event may use them
	echo    atomic.Int32
	changed atomic.Bool // the server reported something that relocate should look at
	started atomic.Bool
	// recheck is how many more ticks of the worker look at the devices again:
	// PipeWire reports a move before or in the middle of it.
	recheck int

	ctl  sync.Mutex // serializes Start and Stop
	wake chan struct{}
	quit chan struct{}
	done chan struct{} // closed when the worker has ended
	once sync.Once     // closes quit
}

type pulseOut struct {
	cfg      *outConfig
	gate     gate
	stream   uint32
	input    uint32 // the stream's sink input
	device   uint32 // the sink it plays on
	want     atomic.Int64
	buf      []float32
	rendered time.Time // when the newest frames were rendered
	latency  atomic.Int64
}

type pulseIn struct {
	cfg     *inConfig
	gate    gate
	stream  uint32
	output  uint32 // the stream's source output
	device  uint32 // the source it records from
	buf     []float32
	clock   captureClock
	latency atomic.Int64
}

func newPulseStream(cfg streamConfig) *pulseStream {
	s := &pulseStream{
		cfg:  cfg,
		wake: make(chan struct{}, 1),
		quit: make(chan struct{}),
		done: make(chan struct{}),
	}
	if cfg.out != nil {
		s.out = &pulseOut{cfg: cfg.out, buf: make([]float32, frames(cfg.out.period)*cfg.out.channels)}
	}
	if cfg.in != nil {
		s.in = &pulseIn{cfg: cfg.in, buf: make([]float32, frames(cfg.in.period)*cfg.in.channels)}
	}
	return s
}

func frames(d time.Duration) int { return int(timeFrames(d)) }

func byteCount(d time.Duration, channels int) uint32 { return uint32(frames(d) * channels * 4) }

func asBytes(p []float32) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(p))), len(p)*4)
}

// nativeFloat is the server's name for float32 in this machine's byte order.
var nativeFloat = func() byte {
	if one := [1]float32{1}; asBytes(one[:])[0] != 0 {
		return proto.FormatFloat32BE
	}
	return proto.FormatFloat32LE
}()

func spec(channels int) (proto.SampleSpec, proto.ChannelMap, proto.ChannelVolumes) {
	s := proto.SampleSpec{Format: nativeFloat, Channels: byte(channels), Rate: driver.SampleRate}
	if channels == 1 {
		return s, proto.ChannelMap{proto.ChannelMono}, proto.ChannelVolumes{proto.VolumeNorm}
	}
	return s, proto.ChannelMap{proto.ChannelLeft, proto.ChannelRight},
		proto.ChannelVolumes{proto.VolumeNorm, proto.VolumeNorm}
}

func (s *pulseStream) duplex() bool { return s.out != nil && s.in != nil }

// cancels tells whether the stream should run on an echo canceller if it can.
func (s *pulseStream) cancels() bool { return s.duplex() && s.cfg.echo != driver.EchoOff }

// loops tells whether the stream records what a sink plays.
func (s *pulseStream) loops() bool { return s.in != nil && s.in.cfg.loopback }

func (s *pulseStream) defaults() (defaults, error) {
	return s.conn.defaults(s.out != nil || s.loops(), s.in != nil && !s.loops())
}

// monitor returns the source that has what the sink to be recorded plays.
func (s *pulseStream) monitor(def defaults) (string, error) {
	name := cmp.Or(s.in.cfg.device, def.sink)
	if name == "" {
		return "", fmt.Errorf("%w: no default sink", driver.ErrNoDevice)
	}
	sink, err := s.conn.sink(proto.Undefined, name)
	if err != nil {
		return "", err
	}
	if isDummy(sink) || sink.MonitorSourceName == "" {
		return "", fmt.Errorf("%w: sink %q has no monitor", driver.ErrNoDevice, name)
	}
	return sink.MonitorSourceName, nil
}

// present fails when a device that the stream is meant for does not exist.
func (s *pulseStream) present(def defaults) error {
	if s.out != nil && s.out.cfg.device != "" {
		// PipeWire would play on the default sink instead.
		if _, err := s.conn.sink(proto.Undefined, s.out.cfg.device); err != nil {
			return err
		}
	}
	if s.in == nil {
		return nil
	}
	if s.loops() {
		_, err := s.monitor(def)
		return err
	}
	if s.in.cfg.device == "" {
		return checkMicrophone(s.conn, def)
	}
	_, err := s.conn.source(proto.Undefined, s.in.cfg.device)
	return err
}

// explain corrects an error that says that something does not exist, which may
// be a stream or an echo canceller rather than the device asked for. A server
// that shuts down removes its devices first; that is not their end.
func (s *pulseStream) explain(err error) error {
	if !errors.Is(err, driver.ErrNoDevice) {
		return err
	}
	def, derr := s.defaults()
	if derr == nil {
		derr = s.present(def)
	}
	if derr == nil && s.out != nil && s.out.cfg.device == "" && def.sink == "" {
		derr = err
	}
	if derr == nil {
		return fmt.Errorf("%w: %v", driver.ErrDeviceChanged, err)
	}
	if !errors.Is(derr, driver.ErrNoDevice) {
		return derr
	}
	var again <-chan time.Time
	if s.loops() && s.in.cfg.device == "" {
		// PipeWire has no default sink for a moment after one was removed.
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		again = tick.C
	}
	leaving := time.After(serverLeaving)
	for {
		select {
		case <-s.quit:
			return driver.ErrClosed
		case <-s.conn.done:
			return s.conn.err
		case <-leaving:
			return derr
		case <-again:
			if def, e := s.defaults(); e == nil && s.present(def) == nil {
				return fmt.Errorf("%w: %v", driver.ErrDeviceChanged, err)
			}
		}
	}
}

// open creates the streams, stopped.
func (s *pulseStream) open(c *pulseConn) error {
	s.conn = c
	// Before looking at the devices, so that no change goes unnoticed.
	mask := proto.SubscriptionMaskSink | proto.SubscriptionMaskSource | proto.SubscriptionMaskServer |
		proto.SubscriptionMaskSinkInput | proto.SubscriptionMaskSourceInput
	if err := c.request(&proto.Subscribe{Mask: mask}, nil); err != nil {
		return err
	}
	var err error
	if s.def, err = s.defaults(); err != nil {
		return err
	}
	if err := s.present(s.def); err != nil {
		return err
	}
	if s.cancels() {
		if s.pair, err = s.pickEcho(s.def); err != nil {
			return err
		}
		if s.pair == (echoPair{}) && s.cfg.echo == driver.EchoRequired {
			return errNoEcho
		}
	}
	if s.in != nil {
		source := cmp.Or(s.pair.source, s.in.cfg.device)
		if s.loops() {
			if source, err = s.monitor(s.def); err != nil {
				return err
			}
		}
		if err := s.in.create(c, source, s.props()); err != nil {
			return err
		}
	}
	if s.out != nil {
		if err := s.out.create(c, cmp.Or(s.pair.sink, s.out.cfg.device), s.props()); err != nil {
			return err
		}
	}
	s.opened.Store(true)
	if s.duplex() {
		if err := s.updateEcho(); err != nil {
			return err
		}
		if s.cfg.echo == driver.EchoRequired && s.Echo() != driver.EchoOn {
			return errNoEcho
		}
	}
	return nil
}

func (s *pulseStream) props() proto.PropList {
	p := proto.PropList{"media.name": proto.PropListString(appName())}
	if s.duplex() {
		p["media.role"] = proto.PropListString("phone")
	}
	return p
}

// pickEcho returns the echo canceller for both sides to run on, or none.
func (s *pulseStream) pickEcho(def defaults) (echoPair, error) {
	pairs, err := s.conn.echoPairs()
	if err != nil {
		return echoPair{}, err
	}
	p, _ := choosePair(pairs, s.pair, s.out.cfg.device, s.in.cfg.device, def)
	return p, nil
}

// paired tells whether both sides are on the canceller chosen for them.
func (s *pulseStream) paired() bool {
	return s.pair != echoPair{} && s.out.device == s.pair.sinkIndex && s.in.device == s.pair.sourceIndex
}

var errNoEcho = fmt.Errorf("%w: no echo-cancel source and sink for these devices", driver.ErrUnsupported)

// updateEcho reads the echo state off the devices the streams run on.
func (s *pulseStream) updateEcho() error {
	state := driver.EchoUnavailable
	if s.cfg.echo == driver.EchoOff {
		state = driver.EchoDisabled
	}
	pairs, err := s.conn.echoPairs()
	if err != nil {
		return err
	}
	found := false
	for _, p := range pairs {
		if p.sinkIndex == s.out.device && p.sourceIndex == s.in.device {
			state = driver.EchoOn
		}
		found = found || p.same(s.pair)
	}
	if !found {
		s.pair = echoPair{}
	}
	s.echo.Store(int32(state))
	return nil
}

func (s *pulseStream) Echo() driver.EchoState { return driver.EchoState(s.echo.Load()) }

func (o *pulseOut) create(c *pulseConn, sink string, props proto.PropList) error {
	req := &proto.CreatePlaybackStream{
		SinkIndex: proto.Undefined, SinkName: sink,
		Corked:                true,
		BufferMaxLength:       proto.Undefined,
		BufferTargetLength:    byteCount(o.cfg.buffer, o.cfg.channels),
		BufferPrebufferLength: proto.Undefined,
		BufferMinimumRequest:  byteCount(o.cfg.period, o.cfg.channels),
		AdjustLatency:         true,
		Properties:            props,
	}
	req.SampleSpec, req.ChannelMap, req.ChannelVolumes = spec(o.cfg.channels)
	var r proto.CreatePlaybackStreamReply
	if err := c.request(req, &r); err != nil {
		return fmt.Errorf("playback stream: %w", err)
	}
	o.stream, o.input, o.device = r.StreamIndex, r.SinkInputIndex, r.SinkIndex
	o.want.Add(int64(r.Missing))
	return nil
}

func (i *pulseIn) create(c *pulseConn, source string, props proto.PropList) error {
	req := &proto.CreateRecordStream{
		SourceIndex: proto.Undefined, SourceName: source,
		Corked:             true,
		BufferMaxLength:    byteCount(2*time.Second, i.cfg.channels),
		BufferFragSize:     byteCount(i.cfg.period, i.cfg.channels),
		DirectOnInputIndex: proto.Undefined,
		// When the sink goes away, the server must not go on with a microphone.
		NoMove:        i.cfg.loopback,
		AdjustLatency: true,
		Properties:    props,
	}
	req.SampleSpec, req.ChannelMap, req.ChannelVolumes = spec(i.cfg.channels)
	var r proto.CreateRecordStreamReply
	if err := c.request(req, &r); err != nil {
		return fmt.Errorf("record stream: %w", err)
	}
	i.stream, i.output, i.device = r.StreamIndex, r.SourceOutputIndex, r.SourceIndex
	return nil
}

// checkMicrophone refuses the default source when it is the monitor that the
// server falls back to on a machine without a microphone. A monitor the user
// made the default is fine.
func checkMicrophone(c *pulseConn, def defaults) error {
	if def.source != "" && !def.monitor {
		return nil
	}
	ok, err := c.hasMicrophone()
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: no source other than monitors", driver.ErrNoDevice)
	}
	return nil
}

// event runs on the connection's reader goroutine.
func (s *pulseStream) event(msg any) {
	if !s.opened.Load() {
		// Requests can arrive before create has returned. For the rest, what
		// open has read may be out of date, so the worker looks again.
		switch m := msg.(type) {
		case *proto.Request:
			if s.out != nil {
				s.out.want.Add(int64(m.Length))
			}
		case *proto.DataPacket:
		default:
			s.change()
		}
		return
	}
	switch m := msg.(type) {
	case *proto.Request:
		if s.out != nil && m.StreamIndex == s.out.stream {
			s.out.want.Add(int64(m.Length))
			s.poke()
		}
	case *proto.DataPacket:
		if s.in != nil && m.StreamIndex == s.in.stream {
			s.in.data(m.Data)
			if s.in.clock.wantsReport() {
				s.poke()
			}
		}
	case *proto.RecordStreamSuspended:
		if s.in != nil {
			s.in.clock.interrupt()
		}
	case *proto.RecordStreamMoved:
		if s.in != nil {
			s.in.clock.interrupt()
		}
		s.change()
	case *proto.PlaybackStreamMoved, *proto.PlaybackStreamKilled, *proto.RecordStreamKilled:
		s.change()
	case *proto.SubscribeEvent:
		if s.concerns(m) {
			s.change()
		}
	}
}

func (s *pulseStream) concerns(e *proto.SubscribeEvent) bool {
	switch e.Event.GetFacility() {
	case proto.EventServer:
		return true
	case proto.EventSink, proto.EventSource:
		return e.Event.GetType() != proto.EventChange
	case proto.EventSinkSinkInput:
		return s.out != nil && e.Index == s.out.input
	case proto.EventSinkSourceOutput:
		return s.in != nil && e.Index == s.in.output
	}
	return false
}

func (s *pulseStream) change() {
	s.changed.Store(true)
	s.poke()
}

func (s *pulseStream) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (i *pulseIn) data(b []byte) {
	now := time.Now()
	if !i.gate.enter() {
		return
	}
	defer i.gate.leave()
	ch := i.cfg.channels
	left := len(b) / (4 * ch)
	for left > 0 && i.gate.state.Load() == gateOpen {
		n := min(left, len(i.buf)/ch)
		p := i.buf[:n*ch]
		copy(asBytes(p), b)
		b, left = b[n*ch*4:], left-n
		// The later parts of a packet arrived when its last frame did.
		gap, at := i.clock.next(n, now.Add(-frameTime(int64(left))))
		if age := now.Sub(at); age > 0 {
			i.latency.Store(int64(smooth(time.Duration(i.latency.Load()), age)))
		}
		i.cfg.capture(driver.Captured{Samples: p, Gap: gap, Time: at})
	}
}

// fill renders what the server asked for.
func (o *pulseOut) fill(c *pulseConn) error {
	frame := int64(4 * o.cfg.channels)
	for {
		n := min(o.want.Load()/frame*int64(o.cfg.channels), int64(len(o.buf)))
		if n <= 0 || !o.gate.enter() {
			return nil
		}
		o.cfg.render(o.buf[:n])
		o.rendered = time.Now()
		o.want.Add(-n * 4)
		// Still inside the gate, so Stop flushes this too.
		err := c.Send(o.stream, asBytes(o.buf[:n]))
		o.gate.leave()
		if err != nil {
			return fmt.Errorf("%w: %w", errServerGone, err)
		}
	}
}

func protoTime(t time.Time) proto.Time {
	return proto.Time{Seconds: uint32(t.Unix()), Microseconds: uint32(t.Nanosecond() / 1000)}
}

// micros converts a server's latency, taking nonsense for zero.
func micros(us proto.Microseconds) time.Duration {
	if us > math.MaxInt32 {
		return 0
	}
	return time.Duration(us) * time.Microsecond
}

func (o *pulseOut) report(c *pulseConn) error {
	sent := time.Now()
	var r proto.GetPlaybackLatencyReply
	if err := c.request(&proto.GetPlaybackLatency{StreamIndex: o.stream, Time: protoTime(sent)}, &r); err != nil {
		return err
	}
	if !r.Running || o.rendered.IsZero() {
		return nil
	}
	at := sent.Add(time.Since(sent) / 2)
	queued := max(r.WriteIndex-r.ReadIndex, 0) / int64(4*o.cfg.channels)
	heard := at.Add(frameTime(queued) + micros(r.Latency))
	if d := heard.Sub(o.rendered); d > 0 {
		o.latency.Store(int64(smooth(time.Duration(o.latency.Load()), d)))
	}
	return nil
}

func (i *pulseIn) report(c *pulseConn) error {
	sent := time.Now()
	var r proto.GetRecordLatencyReply
	if err := c.request(&proto.GetRecordLatency{StreamIndex: i.stream, Time: protoTime(sent)}, &r); err != nil {
		return err
	}
	if !r.Running {
		return nil
	}
	at := sent.Add(time.Since(sent) / 2)
	frame := int64(4 * i.cfg.channels)
	i.clock.report(at, micros(r.Latency)-micros(r.MonitorLatency), r.WriteIndex/frame, r.ReadIndex/frame)
	return nil
}

func (s *pulseStream) work() {
	defer close(s.done)
	timer := time.NewTimer(reportInterval)
	defer timer.Stop()
	for {
		due := false
		select {
		case <-s.quit:
			return
		case <-s.conn.done:
			s.lose(s.conn.err)
			return
		case <-s.wake:
		case <-timer.C:
			due = true
			timer.Reset(reportInterval)
		}
		if s.started.Swap(false) {
			timer.Reset(firstReport)
		}
		if err := s.step(due); err != nil {
			s.lose(err)
			return
		}
	}
}

func (s *pulseStream) step(due bool) error {
	if s.out != nil {
		if err := s.out.fill(s.conn); err != nil {
			return err
		}
	}
	changed := s.changed.Swap(false)
	if changed {
		s.recheck = 3
	} else if due && s.recheck > 0 {
		s.recheck--
		changed = true
	}
	if changed {
		if err := s.relocate(); err != nil {
			return err
		}
	}
	if !due && (s.in == nil || !s.in.clock.wantsReport()) {
		return nil
	}
	if s.out != nil && s.out.gate.state.Load() == gateOpen {
		if err := s.out.report(s.conn); err != nil {
			return err
		}
	}
	if s.in != nil && s.in.gate.state.Load() == gateOpen {
		return s.in.report(s.conn)
	}
	return nil
}

// locate asks which devices the streams are on, and tells whether that changed.
func (s *pulseStream) locate() (moved bool, err error) {
	if o := s.out; o != nil {
		var r proto.GetSinkInputInfoReply
		if err := s.conn.request(&proto.GetSinkInputInfo{SinkInputIndex: o.input}, &r); err != nil {
			return false, err
		}
		if r.SinkIndex == proto.Undefined {
			s.recheck = max(s.recheck, 1) // on no device, for a moment while it moves
		} else if r.SinkIndex != o.device {
			o.device, moved = r.SinkIndex, true
			o.latency.Store(0)
		}
	}
	if i := s.in; i != nil {
		var r proto.GetSourceOutputInfoReply
		if err := s.conn.request(&proto.GetSourceOutputInfo{SourceOutpuIndex: i.output}, &r); err != nil {
			return false, err
		}
		if r.SourceIndex == proto.Undefined {
			s.recheck = max(s.recheck, 1)
		} else if r.SourceIndex != i.device {
			i.device, moved = r.SourceIndex, true
			i.latency.Store(0)
		}
	}
	return moved, nil
}

// relocate follows a change of devices. It returns an error when the streams
// should not go on where they are now.
func (s *pulseStream) relocate() error {
	wasPaired := s.duplex() && s.paired()
	moved, err := s.locate()
	if err != nil {
		return err
	}
	def, err := s.defaults()
	if err != nil {
		return err
	}
	// The server lets a stream go on elsewhere when its device is gone. A stream
	// the user moved while its device exists stays.
	if err := s.present(def); err != nil {
		return err
	}
	if s.duplex() && moved {
		if err := s.updateEcho(); err != nil {
			return err
		}
		if s.cfg.echo == driver.EchoRequired && s.Echo() != driver.EchoOn {
			return fmt.Errorf("%w: the stream left the echo canceller", driver.ErrDeviceChanged)
		}
	}
	old := s.def
	s.def = def.or(old)
	if s.def == old {
		return nil
	}
	return s.follow(old, wasPaired)
}

// follow reacts to a new default device. Opening again makes the same choices
// from the same defaults, so it does not end here a second time.
func (s *pulseStream) follow(old defaults, wasPaired bool) error {
	changed := func(kind, name string) error {
		return fmt.Errorf("%w: the default %s is %q", driver.ErrDeviceChanged, kind, name)
	}
	if s.cancels() {
		p, err := s.pickEcho(s.def)
		if err != nil {
			return err
		}
		left := wasPaired && !s.paired() && p != echoPair{}
		if !p.same(s.pair) || left {
			return fmt.Errorf("%w: another echo canceller fits the default devices", driver.ErrDeviceChanged)
		}
		if s.paired() {
			return nil
		}
	}
	if o := s.out; o != nil && o.cfg.device == "" && leftBehind(s.conn.follows, o.device, old.sinkIndex, s.def.sinkIndex) {
		return changed("sink", s.def.sink)
	}
	if s.loops() {
		if s.in.cfg.device == "" && s.def.sink != old.sink {
			return changed("sink", s.def.sink) // a monitor is not followed by the server
		}
		return nil
	}
	if i := s.in; i != nil && i.cfg.device == "" && leftBehind(s.conn.follows, i.device, old.sourceIndex, s.def.sourceIndex) {
		return changed("source", s.def.source)
	}
	return nil
}

// leftBehind tells whether the default device moved and the stream did not. On
// a server that moves streams itself, one that stays was put there by the user.
func leftBehind(follows bool, device, oldDefault, newDefault uint32) bool {
	return !follows && newDefault != proto.Undefined && newDefault != oldDefault && device == oldDefault
}

func (s *pulseStream) gates() []*gate {
	var g []*gate
	if s.out != nil {
		g = append(g, &s.out.gate)
	}
	if s.in != nil {
		g = append(g, &s.in.gate)
	}
	return g
}

// cork stops or resumes the streams on the server.
func (s *pulseStream) cork(on bool) error {
	if s.out != nil {
		if err := s.conn.request(&proto.CorkPlaybackStream{StreamIndex: s.out.stream, Corked: on}, nil); err != nil {
			return err
		}
	}
	if s.in != nil {
		return s.conn.request(&proto.CorkRecordStream{StreamIndex: s.in.stream, Corked: on}, nil)
	}
	return nil
}

func (s *pulseStream) flush() error {
	if s.in != nil {
		if err := s.conn.request(&proto.FlushRecordStream{StreamIndex: s.in.stream}, nil); err != nil {
			return err
		}
	}
	if s.out != nil {
		return s.conn.request(&proto.FlushPlaybackStream{StreamIndex: s.out.stream}, nil)
	}
	return nil
}

func (s *pulseStream) Start() error {
	s.ctl.Lock()
	defer s.ctl.Unlock()
	gates := s.gates()
	if gates[0].state.Load() == gateOpen {
		return nil
	}
	if s.in != nil {
		s.in.clock.reset()
	}
	for _, g := range gates {
		if !g.open() {
			return driver.ErrClosed
		}
	}
	s.started.Store(true)
	s.poke()
	if err := s.cork(false); err != nil {
		s.halt()
		return s.explain(err)
	}
	return nil
}

func (s *pulseStream) halt() {
	for _, g := range s.gates() {
		g.close()
		g.wait()
	}
}

func (s *pulseStream) Stop() error {
	s.ctl.Lock()
	defer s.ctl.Unlock()
	if s.gates()[0].state.Load() != gateOpen {
		return nil
	}
	s.halt()
	if s.out != nil {
		s.out.latency.Store(0)
	}
	if s.in != nil {
		s.in.latency.Store(0)
	}
	err := s.cork(true)
	if err == nil {
		err = s.flush()
	}
	select {
	case <-s.conn.done:
		return nil // stopped either way; OnLost has the reason
	default:
		return err
	}
}

// lose ends the stream from the worker and tells the owner.
func (s *pulseStream) lose(err error) {
	select {
	case <-s.quit:
		return
	default:
	}
	for _, g := range s.gates() {
		g.shut()
		g.wait()
	}
	if errors.Is(err, driver.ErrNoDevice) {
		s.cork(true) // it may be playing on another device by now
		err = s.explain(err)
		select {
		case <-s.quit:
			return
		default:
		}
	}
	s.conn.fail(err)
	if s.cfg.lost != nil {
		go s.cfg.lost(err) // it may call Close, which waits for the worker
	}
}

func (s *pulseStream) Close() error {
	me, inside := goid(), false
	for _, g := range s.gates() {
		g.shut()
		inside = inside || g.owner.Load() == me
	}
	s.once.Do(func() { close(s.quit) })
	s.conn.fail(driver.ErrClosed)
	if inside {
		return nil
	}
	<-s.done
	for _, g := range s.gates() {
		g.wait()
	}
	return nil
}

func (s *pulseStream) Latency() (time.Duration, bool) {
	var d int64
	if s.out != nil {
		d = s.out.latency.Load()
	} else {
		d = s.in.latency.Load()
	}
	return time.Duration(d), d > 0
}
