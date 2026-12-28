package ggau

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// grace is how long closing waits for a Source or Sink that is still busy
// before it leaves it behind.
const grace = 100 * time.Millisecond

// PlayerState says what a player was last told to do.
type PlayerState int

const (
	Paused  PlayerState = iota // also before the first Play
	Playing                    // or waiting for the device or the source
	Ended                      // played to the end, or failed
	Closed
)

func (s PlayerState) String() string {
	switch s {
	case Paused:
		return "paused"
	case Playing:
		return "playing"
	case Ended:
		return "ended"
	case Closed:
		return "closed"
	default:
		return fmt.Sprintf("PlayerState(%d)", s)
	}
}

// Player plays one Source. Its methods may be called from any goroutine and do
// not wait for the source or the device.
type Player struct {
	m    *mixer
	src  Source
	bus  *Bus
	form Format

	seeker  Seeker        // nil if the source cannot seek
	sized   Sized         // nil if it does not know its length
	live    bool          // follow real time
	ahead   int           // frames to read ahead, if live
	oneShot bool          // made by Engine.Play
	wake    chan struct{} // for the goroutine that reads src

	mu     sync.Mutex
	fed    chan struct{} // closed when that goroutine is gone; nil if there is none
	state  PlayerState
	err    error
	done   chan struct{}
	base   context.Context // canceled by Close
	shutup context.CancelFunc
	ctx    context.Context // canceled by a seek too
	cancel context.CancelFunc
	last   int64 // position reported last
	lastOf uint64

	ctl    atomic.Pointer[control]
	seg    atomic.Pointer[segment]
	length atomic.Int64 // source frames, or -1
	demand atomic.Int64 // frames a synchronous mixer waits for

	quiet  atomic.Bool   // paused and faded out
	endGen atomic.Uint64 // generation + 1 that was mixed to its end
	endAt  atomic.Int64  // on the mixer's clock
	marks  marks

	v voice
}

// control is what the mixer and the reading goroutine should be doing. It is
// replaced as a whole.
type control struct {
	playing bool
	gen     uint64 // grows with every seek
	seek    int64  // where gen starts, in source frames
	fade    *fade
}

// PlayerOption adjusts a player when it is made.
type PlayerOption func(*Player)

// OnBus puts the player on a bus.
func OnBus(b *Bus) PlayerOption { return func(p *Player) { p.bus = b } }

// WithVolume sets the volume to start with. 1 is unchanged.
func WithVolume(v float64) PlayerOption {
	return func(p *Player) { p.edit(func(c *control) { c.fade = newFade(cleanVolume(v)) }) }
}

func newPlayer(m *mixer, src Source, opts []PlayerOption) *Player {
	p := &Player{
		m: m, src: src,
		wake: make(chan struct{}, 1), done: make(chan struct{}),
	}
	p.base, p.shutup = context.WithCancel(context.Background())
	p.ctx, p.cancel = context.WithCancel(p.base)
	p.ctl.Store(&control{fade: newFade(1)})
	p.length.Store(-1)
	if src != nil {
		p.form = src.Format()
		if s, ok := src.(Seeker); ok && s.CanSeek() {
			p.seeker = s
		}
		p.sized, _ = src.(Sized)
		if l, ok := src.(Live); ok {
			p.live, p.ahead = true, max(chunk, int(toFrames(l.MaxReadAhead())))
		}
		p.measure()
	}
	for _, o := range opts {
		o(p)
	}
	return p
}

// newShot returns a player for a clip. It needs no goroutine.
func newShot(m *mixer, c *Clip, opts []PlayerOption) *Player {
	p := newPlayer(m, nil, opts)
	p.oneShot = true
	s := &segment{clip: c}
	s.end.Store(&ending{})
	p.seg.Store(s)
	return p
}

func (p *Player) edit(change func(*control)) {
	c := *p.ctl.Load()
	change(&c)
	p.ctl.Store(&c)
}

// measure reads the source's length. Only the source's user may call it.
func (p *Player) measure() {
	if p.sized != nil {
		if n, known := p.sized.Frames(); known {
			p.length.Store(n)
		}
	}
}

// Play starts or resumes. At the end it starts over, if the source can seek.
func (p *Player) Play() {
	p.mu.Lock()
	if p.state == Ended && p.seeker != nil {
		p.seek(0)
	}
	if p.state != Paused {
		p.mu.Unlock()
		return
	}
	if !p.launch() {
		p.mu.Unlock()
		return
	}
	p.state = Playing
	p.edit(func(c *control) { c.playing = true })
	p.mu.Unlock()
	p.signal()
	p.m.add(p)
}

// launch starts the goroutine that reads the source, unless it runs. It ends
// with the player and is started again if the player is.
func (p *Player) launch() bool {
	if p.fed != nil || p.oneShot {
		return true
	}
	err := p.form.check()
	if err == nil {
		err = p.m.register(p)
	}
	if err != nil {
		p.end(err)
		return false
	}
	p.fed = make(chan struct{})
	go p.feed()
	return true
}

// retire ends the goroutine that reads the source if the player is over.
func (p *Player) retire() bool {
	if p.state != Ended && p.state != Closed {
		return false
	}
	p.m.unregister(p)
	close(p.fed)
	p.fed = nil
	return true
}

// reader returns a channel that is closed when the source is no longer used,
// or nil if it is not used now.
func (p *Player) reader() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fed
}

// CanSeek reports whether Seek works, which depends on the source.
func (p *Player) CanSeek() bool { return p.seeker != nil }

// Pause fades out within a few milliseconds and keeps the position. A live
// source goes on being read, so that it is current when Play resumes it.
func (p *Player) Pause() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pause()
}

func (p *Player) pause() {
	if p.state == Playing {
		p.state = Paused
		p.edit(func(c *control) { c.playing = false })
		p.nudge()
	}
}

// Seek moves to a time in the source and drops what was read before. If the
// source cannot seek it returns ErrNotSeekable and changes nothing. It returns
// at once: if the source then fails to seek, the player ends with that error. After the end, Seek makes the player ready to Play again, with a new
// Done channel.
func (p *Player) Seek(d time.Duration) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.state == Closed:
		return ErrClosed
	case p.seeker == nil:
		return ErrNotSeekable
	}
	if err := p.form.check(); err != nil {
		return err
	}
	frame := framesAt(max(d, 0), p.form.SampleRate)
	if n := p.length.Load(); n >= 0 {
		frame = min(frame, n)
	}
	p.seek(frame)
	if !p.launch() {
		return p.err
	}
	p.nudge()
	return nil
}

func (p *Player) seek(frame int64) {
	if p.state == Ended {
		p.state, p.err, p.done = Paused, nil, make(chan struct{})
	}
	p.cancel()
	p.ctx, p.cancel = context.WithCancel(p.base)
	p.edit(func(c *control) { c.gen, c.seek = c.gen+1, frame })
}

// Volume is the volume the player has or is fading to.
func (p *Player) Volume() float64 { return p.ctl.Load().fade.to }

// SetVolume changes the volume. 1 is unchanged.
func (p *Player) SetVolume(v float64) { p.FadeTo(v, 0) }

// FadeTo moves to a volume over the time d. While paused the fade waits, so
// SetVolume(0), FadeTo(1, time.Second), Play fades in.
func (p *Player) FadeTo(v float64, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.edit(func(c *control) { c.fade = c.fade.then(v, d) })
}

// Position estimates which part of the source is being heard. After a seek it
// is the new position at once. ok is false when the platform does not tell how
// long audio takes to be heard; the result is then a rough guess.
func (p *Player) Position() (pos time.Duration, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	mixed := p.m.mixed.Load()
	lag, ok := p.m.lag()
	c := p.ctl.Load()
	frames, moved := p.marks.find(mixed-lag, c.gen)
	if !moved {
		if p.form.check() != nil {
			return 0, true
		}
		return timeAt(c.seek, p.form.SampleRate), true
	}
	if p.lastOf != c.gen {
		p.lastOf, p.last = c.gen, 0
	}
	p.last = max(p.last, frames) // the estimate of lag wobbles
	return toTime(p.last), ok
}

// Duration is the length of the source, if it knows.
func (p *Player) Duration() (d time.Duration, ok bool) {
	n := p.length.Load()
	if n < 0 || p.form.check() != nil {
		return 0, false
	}
	return timeAt(n, p.form.SampleRate), true
}

// State says whether the player is playing.
func (p *Player) State() PlayerState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state
}

// Done is closed when the last of the source has been heard, when the player
// fails and when it is closed. It is not closed by trouble with the device,
// which Engine.Subscribe tells of, unless that ends the player's session.
func (p *Player) Done() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done
}

// Err tells why the player ended: nil after the end of the source, ErrClosed
// if it was closed before, the source's error, or what ended its session.
func (p *Player) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// Close stops the player with a short fade and drops what is left. When it
// returns, the source is no longer used, unless the source ignored its
// canceled context.
func (p *Player) Close() error {
	p.shut(ErrClosed)
	if fed := p.reader(); fed != nil {
		limit := time.NewTimer(grace)
		defer limit.Stop()
		select {
		case <-fed:
		case <-limit.C:
		}
	}
	return nil
}

// shut closes the player, for the reason why.
func (p *Player) shut(why error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state != Closed {
		p.end(why)
		p.state = Closed
		p.shutup()
		p.nudge()
	}
}

// end settles the outcome, unless there is one.
func (p *Player) end(err error) {
	if p.state == Ended || p.state == Closed {
		return
	}
	p.state, p.err = Ended, err
	close(p.done)
	p.edit(func(c *control) { c.playing = false })
}

// finish ends generation gen, unless a seek came in between.
func (p *Player) finish(gen uint64, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctl.Load().gen == gen {
		p.end(err)
		p.nudge()
	}
}

// ended returns the mixer's time when the current generation was over, or -1.
func (p *Player) ended() (gen uint64, at int64) {
	c := p.ctl.Load()
	if c.playing && p.endGen.Load() == c.gen+1 {
		return c.gen, p.endAt.Load()
	}
	return 0, -1
}

func (p *Player) endErr(gen uint64) error {
	if s := p.seg.Load(); s != nil && s.gen == gen {
		if e := s.end.Load(); e != nil {
			return e.err
		}
	}
	return nil
}

// silent reports whether the mixer can forget p.
func (p *Player) silent(flowing bool) bool {
	return !p.ctl.Load().playing && (p.quiet.Load() || !flowing)
}

func (p *Player) signal() { signal(p.wake) }

// nudge tells everybody who may be waiting that control changed.
func (p *Player) nudge() {
	p.signal()
	p.m.changed()
}

type readiness int

const (
	silent readiness = iota // it does not play
	notYet
	ready
)

// prepared tells whether enough was read to be heard. No device may be running.
func (p *Player) prepared() readiness {
	c, s := p.ctl.Load(), p.seg.Load()
	switch {
	case !c.playing:
		return silent
	case p.live:
		return ready
	case s == nil || s.gen != c.gen:
		return notYet
	case s.clip != nil || s.end.Load() != nil || s.ring.Len()/2 >= s.ready:
		return ready
	}
	return notYet
}
