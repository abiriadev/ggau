package ggau

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/ggau/internal/driver"
)

// EchoMode says how much a session depends on echo cancellation.
type EchoMode int

const (
	EchoPreferred EchoMode = iota // cancel echo if the system can
	EchoRequired                  // fail with ErrUnsupported if it cannot
	EchoOff
)

// EchoState says what the system does about echo.
type EchoState int

const (
	EchoUnknown     EchoState = iota // the system does not tell
	EchoUnavailable                  // it cannot, with these devices
	EchoDisabled
	// EchoOn means that the system says it cancels echo. How well is not known.
	EchoOn
)

func (s EchoState) String() string {
	return [...]string{"unknown", "unavailable", "disabled", "on"}[s]
}

// SessionConfig configures a call.
type SessionConfig struct {
	// Input and Output are device IDs. Empty means the default device, which
	// is followed when it changes.
	Input, Output string
	Echo          EchoMode
	// KeepProcs leaves GOMAXPROCS alone. By default the first open session
	// raises it by two and the last one restores it, because audio drops out
	// when goroutines keep every slot busy. A number that the app sets in
	// between is kept.
	KeepProcs bool
}

// SessionStats counts what went wrong in a session.
type SessionStats struct {
	Underruns int           // how often the speaker ran out of audio
	Silence   time.Duration // played because of that
	Buffer    time.Duration // audio kept ready for the speaker at the moment
	Lost      time.Duration // microphone audio that the system skipped
	Reopened  int           // how often the devices were opened again
}

// Session is a two-way stream for a call. Its output keeps running while
// nobody speaks.
type Session struct {
	eng   *Engine
	cfg   SessionConfig
	link  *link
	mixer *mixer
	lower func() // gives back GOMAXPROCS
	out   sessionOut

	inLevel meter
	muted   atomic.Bool
	mute    int // capture callback only: rampFrames is fully muted
	scratch [chunk]float32
	lost    atomic.Int64 // frames
	epochs  atomic.Int64
	echo    atomic.Int64

	mu      sync.Mutex
	duplex  driver.Duplex // link goroutine only writes
	polled  time.Time     // link goroutine only
	taps    atomic.Pointer[[]*tap]
	closed  bool
	quit    chan struct{}
	filling sync.Mutex    // held by the mixer goroutine while it adds to out
	mixing  chan struct{} // closed when the mixer goroutine is gone
	once    sync.Once
}

// OpenSession opens a microphone and a speaker together. It can take seconds.
// ctx only limits the opening.
func (e *Engine) OpenSession(ctx context.Context, c SessionConfig) (*Session, error) {
	s := &Session{
		eng: e, cfg: c, mixer: newMixer(e.sync), lower: func() {},
		quit: make(chan struct{}), mixing: make(chan struct{}),
	}
	s.taps.Store(&[]*tap{})
	s.out.init()
	s.mixer.kick = func() { signal(s.mixer.fed) }
	s.mixer.fed = make(chan struct{}, 1)
	s.mixer.lag = s.lag
	s.link = newLink(e, s, []use{
		{kind: driver.Input, id: c.Input}, {kind: driver.Output, id: c.Output},
	}, hooks{open: s.open, tick: s.tick, flow: s.flow})
	if !c.KeepProcs {
		s.lower = procs.raise()
	}
	if e.sync {
		close(s.mixing)
	} else {
		go s.mix()
	}
	err := e.own(s)
	if err == nil {
		err = s.link.connect(ctx)
	} else {
		s.link.abandon()
	}
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("open session: %w", err)
	}
	return s, nil
}

func (s *Session) open(ctx context.Context, epoch int, uses []use, lost driver.LostFunc) (driver.Stream, error) {
	b, err := s.eng.backend()
	if err != nil {
		return nil, err
	}
	d, err := b.OpenDuplex(ctx, driver.DuplexConfig{
		InputID: uses[0].id, OutputID: uses[1].id, OutputChannels: 2,
		Echo:    driver.EchoMode(s.cfg.Echo),
		Render:  s.render,
		Capture: func(c driver.Captured) { s.capture(c, epoch) },
		OnLost:  lost,
	})
	if err != nil {
		return nil, err
	}
	state := d.Echo()
	if s.cfg.Echo == EchoRequired && state != driver.EchoOn {
		d.Close()
		return nil, fmt.Errorf("echo cancellation is %v: %w", EchoState(state), ErrUnsupported)
	}
	s.epochs.Store(int64(epoch))
	s.setEcho(EchoState(state), epoch > 0)
	return echoing{d, s}, nil
}

// echoing lets the link's goroutine ask the open stream about echo.
type echoing struct {
	driver.Duplex
	s *Session
}

func (e echoing) Start() error {
	e.s.duplex = e.Duplex
	return e.Duplex.Start()
}

func (s *Session) setEcho(e EchoState, tell bool) {
	if old := s.echo.Swap(int64(e)); tell && old != int64(e) {
		s.eng.events.emit(EchoChanged{Session: s, State: e})
	}
}

func (s *Session) flow(on bool) {
	if !on {
		s.duplex = nil
		s.inLevel.clear()
	}
	s.filling.Lock() // or old audio could follow after empty
	s.mixer.flow(on)
	if !on {
		s.out.empty()
	}
	s.filling.Unlock()
	signal(s.mixer.fed)
}

func (s *Session) tick() time.Duration {
	s.mixer.tick()
	if s.duplex != nil && time.Since(s.polled) > time.Second {
		s.polled = time.Now()
		s.setEcho(EchoState(s.duplex.Echo()), true)
	}
	return 20 * time.Millisecond
}

// lag is what waits in the ring and in the device.
func (s *Session) lag() (int64, bool) {
	if !s.mixer.flowing.Load() {
		return 0, true
	}
	d, ok := s.link.lag()
	return int64(s.out.ring.Len()/2) + toFrames(d), ok
}

// capture is the driver's callback for the microphone.
func (s *Session) capture(c driver.Captured, epoch int) {
	s.inLevel.add(c.Samples, 1)
	if c.Gap > 0 {
		s.lost.Add(c.Gap)
	}
	taps := *s.taps.Load()
	muted := s.muted.Load()
	if !muted && s.mute == 0 {
		for _, t := range taps {
			t.push(c, epoch)
		}
		return
	}
	for in := c.Samples; ; {
		n := min(len(in), len(s.scratch))
		out := s.scratch[:n]
		for i, v := range in[:n] {
			if muted && s.mute < rampFrames {
				s.mute++
			} else if !muted && s.mute > 0 {
				s.mute--
			}
			out[i] = v * float32(rampFrames-s.mute) / rampFrames
		}
		c.Samples = out
		for _, t := range taps {
			t.push(c, epoch)
		}
		if in = in[n:]; len(in) == 0 {
			return
		}
		c.Gap = 0
		if !c.Time.IsZero() {
			c.Time = c.Time.Add(toTime(int64(n)))
		}
	}
}

// Capture sends the microphone to sink, as 48 kHz mono, until the session is
// closed. A session can have several sinks, which do not affect each other. It
// returns the error of the sink's Start. The sink is the session's from here
// on and closed exactly once.
func (s *Session) Capture(sink Sink) error {
	t := newTap(sink, Format{SampleRate: rate, Channels: 1}, s.eng.syncGate(), nil)
	t.fail = func(err error) {
		s.remove(t)
		s.eng.events.emit(SinkFailed{Origin: s, Sink: sink, Err: err})
	}
	if err := t.begin(s.link.ctx); err != nil {
		t.leave()
		if s.link.ctx.Err() != nil {
			err = ErrClosed
		}
		return fmt.Errorf("capture: %w", err)
	}
	s.mu.Lock()
	if !s.closed {
		ts := append(slices.Clone(*s.taps.Load()), t)
		s.taps.Store(&ts)
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	t.discard()
	t.leave()
	return fmt.Errorf("capture: %w", ErrClosed)
}

func (s *Session) remove(t *tap) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := slices.DeleteFunc(slices.Clone(*s.taps.Load()), func(o *tap) bool { return o == t })
	s.taps.Store(&ts)
}

// NewPlayer returns a paused player on the session's output, whose sound the
// echo cancellation knows about.
func (s *Session) NewPlayer(src Source, opts ...PlayerOption) *Player {
	return newPlayer(s.mixer, src, opts)
}

// SetMuted replaces what the sinks receive by silence. The microphone and echo
// cancellation keep running, and InputLevel still shows what they hear.
func (s *Session) SetMuted(m bool) { s.muted.Store(m) }

// Muted reports what SetMuted was told.
func (s *Session) Muted() bool { return s.muted.Load() }

// Echo is the state of echo cancellation. Changes are sent as EchoChanged.
func (s *Session) Echo() EchoState { return EchoState(s.echo.Load()) }

// InputLevel is the loudness of the microphone, muted or not.
func (s *Session) InputLevel() Level { return s.inLevel.level() }

// OutputLevel is the loudness of what the session plays.
func (s *Session) OutputLevel() Level { return s.mixer.level.level() }

// Stats counts since the session was opened.
func (s *Session) Stats() SessionStats {
	return SessionStats{
		Underruns: int(s.out.underruns.Load()),
		Silence:   toTime(s.out.silence.Load()),
		Buffer:    toTime(s.out.target.Load()),
		Lost:      toTime(s.lost.Load()),
		Reopened:  int(s.epochs.Load()),
	}
}

// Close ends the session with its players and gives sinks a moment to take
// what was captured before closing them.
func (s *Session) Close() error {
	s.once.Do(func() {
		s.mu.Lock()
		s.closed = true
		taps := *s.taps.Load()
		s.taps.Store(&[]*tap{})
		s.mu.Unlock()
		for _, t := range taps {
			t.finish()
		}
		s.link.cancel()
		s.mixer.close()
		<-s.link.done
		close(s.quit)
		<-s.mixing
		for _, t := range taps {
			t.leave()
			t.discard()
		}
		s.lower()
		s.eng.disown(s)
	})
	return nil
}
