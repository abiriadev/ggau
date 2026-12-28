package wasapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"

	"github.com/ironpark/ggau/internal/driver"
)

// duplexPeriods is how many device periods of audio a call keeps queued. The
// engine has a buffer of its own, so this only has to outlast a late wake-up.
const duplexPeriods = 3

// A registration for device changes may die unnoticed when the audio service
// restarts or the machine sleeps, so one this old is replaced when a stream is
// opened. A stream that breaks replaces it at once.
const watchAge = time.Minute

type backend struct {
	hub     *hub
	watch   *keeper
	changes atomic.Uint64 // device changes seen
	ctx     context.Context
	cancel  context.CancelFunc

	mu      sync.Mutex // never held during a call to the OS
	closed  bool
	streams map[*stream]*unit
}

// New returns the backend. It opens no device.
func New() (driver.Backend, error) {
	b := &backend{streams: map[*stream]*unit{}}
	b.ctx, b.cancel = context.WithCancel(context.Background())
	b.hub = newHub(b.checkStreams)
	b.watch = newKeeper(watchAge, func() (func(), error) { return watchDevices(b.hub.poke) }, b.hub.poke)
	return b, nil
}

func (b *backend) Name() string { return "wasapi" }

func (b *backend) Devices(ctx context.Context, kind driver.Kind) ([]driver.DeviceInfo, error) {
	return onCOM(ctx, func() ([]driver.DeviceInfo, error) { return listDevices(kind) })
}

// Watch succeeds also when the OS takes no registration just now: it is asked
// again whenever a stream is opened or breaks.
func (b *backend) Watch(fn func()) (stop func(), err error) {
	stop = b.hub.add(fn)
	select {
	case err = <-b.watch.ask(false):
	case <-time.After(closeLimit): // the audio service hangs
	}
	if errors.Is(err, driver.ErrClosed) || errors.Is(err, driver.ErrUnsupported) {
		stop()
		return nil, err
	}
	return stop, nil
}

func (b *backend) OpenOutput(ctx context.Context, cfg driver.OutputConfig) (driver.Stream, error) {
	if err := checkChannels(cfg.Channels); err != nil {
		return nil, err
	}
	return b.openStream(ctx, newUnit(&renderer{
		endpoint: endpoint{role: role{flowRender, roleConsole}, want: cfg.DeviceID},
		channels: cfg.Channels,
		category: categoryOther,
		length:   func(period ticks) ticks { return bufferLength(cfg.Buffer, period) },
		render:   cfg.Render,
	}, nil), cfg.OnLost)
}

func (b *backend) OpenInput(ctx context.Context, cfg driver.InputConfig) (driver.Stream, error) {
	return b.openInput(ctx, cfg, false)
}

// openInput records what the output device plays if loopback is set.
func (b *backend) openInput(ctx context.Context, cfg driver.InputConfig, loopback bool) (driver.Stream, error) {
	if err := checkChannels(cfg.Channels); err != nil {
		return nil, err
	}
	flow := flowCapture
	if loopback {
		flow = flowRender
	}
	return b.openStream(ctx, newUnit(nil, &capturer{
		endpoint: endpoint{role: role{flow, roleConsole}, want: cfg.DeviceID},
		channels: cfg.Channels,
		category: categoryOther,
		raw:      !loopback,
		loopback: loopback,
		capture:  cfg.Capture,
	}), cfg.OnLost)
}

func (b *backend) OpenDuplex(ctx context.Context, cfg driver.DuplexConfig) (driver.Duplex, error) {
	if err := checkChannels(cfg.OutputChannels); err != nil {
		return nil, err
	}
	u := newUnit(&renderer{
		endpoint: endpoint{role: role{flowRender, roleCommunications}, want: cfg.OutputID},
		channels: cfg.OutputChannels,
		category: categoryCommunications,
		length:   func(period ticks) ticks { return duplexPeriods * period },
		render:   cfg.Render,
	}, &capturer{
		endpoint: endpoint{role: role{flowCapture, roleCommunications}, want: cfg.InputID},
		channels: 1,
		category: categoryCommunications,
		capture:  cfg.Capture,
	})
	u.echo = &echo{mode: cfg.Echo}
	u.task = "Pro Audio"
	s, err := b.open(ctx, u, cfg.OnLost)
	if err != nil {
		return nil, err
	}
	return &duplex{s, u.echo}, nil
}

type duplex struct {
	*stream
	echo *echo
}

func (d *duplex) Echo() driver.EchoState { return d.echo.current() }

func checkChannels(n int) error {
	if n != 1 && n != 2 {
		return fmt.Errorf("wasapi: %d channels: %w", n, driver.ErrUnsupported)
	}
	return nil
}

func (b *backend) openStream(ctx context.Context, u *unit, onLost driver.LostFunc) (driver.Stream, error) {
	s, err := b.open(ctx, u, onLost)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (b *backend) open(ctx context.Context, u *unit, onLost driver.LostFunc) (*stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return nil, driver.ErrClosed
	}
	// Nothing waits for the registration. It ends with a check of all streams,
	// which finds what changed before it.
	b.watch.ask(false)
	u.broken = func() { b.watch.ask(true) }
	before := b.changes.Load()
	ref := &streamRef{b: b}
	s, err := openStream(ctx, u, onLost, ref.ended, windows.GetCurrentThreadId)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	closed = b.closed // again, as opening took a while
	if !closed && !s.isGone() {
		ref.s = s
		b.streams[s] = u
	}
	b.mu.Unlock()
	if closed {
		s.Close()
		return nil, driver.ErrClosed
	}
	if b.changes.Load() != before {
		b.hub.poke() // the device may have changed while the stream was opening
	}
	return s, nil
}

// streamRef removes a stream from its backend when it ends, which may be
// before it was added.
type streamRef struct {
	b *backend
	s *stream // guarded by b.mu
}

func (r *streamRef) ended() {
	r.b.mu.Lock()
	defer r.b.mu.Unlock()
	if r.s != nil {
		delete(r.b.streams, r.s)
	}
}

func (b *backend) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	open := slices.Collect(maps.Keys(b.streams))
	b.mu.Unlock()
	for _, s := range open {
		s.Close()
	}
	b.cancel()
	b.watch.close()
	b.hub.close()
	return nil
}

// checkStreams ends the streams whose device was removed or is no longer the
// default, after every device change. Running streams learn of a removal from
// WASAPI as well, stopped ones only here.
func (b *backend) checkStreams() {
	b.changes.Add(1)
	b.mu.Lock()
	uses := make(map[*stream][]endpoint, len(b.streams))
	var all []endpoint
	for s, u := range b.streams {
		uses[s] = u.endpoints()
		all = append(all, uses[s]...)
	}
	b.mu.Unlock()
	if len(all) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(b.ctx, 5*time.Second)
	defer cancel()
	now, err := onCOM(ctx, func() (present, error) { return look(all) })
	if err != nil {
		return // the audio service is away, which the streams notice themselves
	}
	for s, ends := range uses {
		if err := now.lost(ends); err != nil {
			s.fail(err)
		}
	}
}

// watchDevices has the OS call changed on device changes. The calling thread
// must stay until it called undo.
func watchDevices(changed func()) (undo func(), err error) {
	leave, err := joinCOM()
	if err != nil {
		return nil, err
	}
	e, err := newEnumerator()
	if err != nil {
		leave()
		return nil, err
	}
	s := newSink(&iidIMMNotificationClient, changed)
	if err := e.register(s); err != nil {
		s.release()
		release(&e)
		leave()
		return nil, err
	}
	return func() {
		s.retire(e.unregister(s))
		release(&e)
		leave()
	}, nil
}
