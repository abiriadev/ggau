package ggau

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// chunk is the most frames mixed in one go.
const chunk = 480

// cowSlice is a copy-on-write slice read without locks and updated under a
// caller-held mutex.
type cowSlice[T comparable] struct {
	p atomic.Pointer[[]T]
}

func (c *cowSlice[T]) load() []T {
	if s := c.p.Load(); s != nil {
		return *s
	}
	return nil
}

func (c *cowSlice[T]) store(s []T) { c.p.Store(&s) }

func (c *cowSlice[T]) swap(s []T) []T {
	if old := c.p.Swap(&s); old != nil {
		return *old
	}
	return nil
}

// add appends v unless it is already present.
func (c *cowSlice[T]) add(v T) {
	old := c.load()
	if slices.Contains(old, v) {
		return
	}
	next := append(old[:len(old):len(old)], v)
	c.p.Store(&next)
}

func (c *cowSlice[T]) remove(v T) {
	old := c.load()
	if !slices.Contains(old, v) {
		return
	}
	next := slices.DeleteFunc(slices.Clone(old), func(o T) bool { return o == v })
	c.p.Store(&next)
}

// filter removes elements for which keep returns false, allocating only if at
// least one element is dropped.
func (c *cowSlice[T]) filter(keep func(T) bool) (dropped []T) {
	old := c.load()
	drop := false
	for _, v := range old {
		if !keep(v) {
			drop = true
			break
		}
	}
	if !drop {
		return nil
	}
	next := make([]T, 0, len(old))
	for _, v := range old {
		if keep(v) {
			next = append(next, v)
		} else {
			dropped = append(dropped, v)
		}
	}
	c.p.Store(&next)
	return dropped
}

// mixer adds players together, in stereo. One goroutine or driver thread at a
// time calls mix; everything else may be called from anywhere.
type mixer struct {
	kick func()               // tells the stream's owner that players changed
	lag  func() (int64, bool) // frames mixed but not heard yet

	gate *gate         // set in synchronous mode
	fed  chan struct{} // set if the mixer wants to hear of new audio

	mu     sync.Mutex
	all    map[*Player]struct{} // players with a goroutine
	closed error                // why, once it is
	strips cowSlice[*strip]     // the first has no bus

	flowing atomic.Bool   // a device is consuming audio
	starts  atomic.Uint64 // grows when a device starts
	mixed   atomic.Int64  // frames
	quantum atomic.Int64  // frames asked for at once
	fade    atomic.Pointer[fade]
	busy    atomic.Bool // something was heard in the last chunk
	gain    ramp        // mixing side master gain
	level   meter

	voice, bus [chunk * 2]float32
}

// strip holds the players of one mixer that are on one bus.
type strip struct {
	bus     *Bus
	players cowSlice[*Player]
	busy    atomic.Bool // something is heard
	level   meter
	gain    ramp // mixing side
}

func newMixer(sync bool) *mixer {
	m := &mixer{all: map[*Player]struct{}{}}
	if sync {
		m.gate = newGate()
	}
	m.strips.store([]*strip{newStrip(nil)})
	f := newFade(1)
	m.fade.Store(f)
	m.gain.settle(f)
	return m
}

func newStrip(b *Bus) *strip {
	return &strip{bus: b}
}

// add makes p heard. Adding it again changes nothing.
func (m *mixer) add(p *Player) {
	m.mu.Lock()
	if m.closed == nil {
		m.strip(p.bus).players.add(p)
	}
	m.mu.Unlock()
	m.kick()
}

func (m *mixer) strip(b *Bus) *strip {
	for _, s := range m.strips.load() {
		if s.bus == b {
			return s
		}
	}
	s := newStrip(b)
	s.gain.settle(b.fade.Load())
	b.attach(s)
	m.strips.add(s)
	return s
}

// register remembers a player that has a goroutine to stop.
func (m *mixer) register(p *Player) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed == nil {
		m.all[p] = struct{}{}
	}
	return m.closed
}

func (m *mixer) unregister(p *Player) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.all, p)
}

// each calls fn for every player that is being mixed.
func (m *mixer) each(fn func(*Player)) {
	for _, s := range m.strips.load() {
		for _, p := range s.players.load() {
			fn(p)
		}
	}
}

// close closes every player with the error why, waiting for their sources no
// longer than grace.
func (m *mixer) close(why error) {
	m.mu.Lock()
	m.closed = why
	var ps []*Player
	for p := range m.all {
		ps = append(ps, p)
	}
	ss := m.strips.load()
	m.mu.Unlock()
	for _, p := range ps {
		p.shut(why)
	}
	m.each(func(p *Player) { p.shut(why) })
	for _, s := range ss {
		if s.bus != nil {
			s.bus.detach(s)
		}
	}
	limit := time.NewTimer(grace)
	defer limit.Stop()
	for _, p := range ps {
		fed := p.reader()
		if fed == nil {
			continue
		}
		select {
		case <-fed:
		case <-limit.C:
			return
		}
	}
}

func (m *mixer) volume() float64 { return m.fade.Load().vol }

func (m *mixer) muted() bool { return m.fade.Load().muted }

func (m *mixer) fadeTo(v float64, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.busy.Load() {
		d = 0
	}
	m.fade.Store(m.fade.Load().then(v, d))
}

func (m *mixer) setMuted(muted bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fade.Store(m.fade.Load().mute(muted))
}

// flow says whether a device consumes audio. No mix call runs during it.
func (m *mixer) flow(on bool) {
	if on {
		m.starts.Add(1)
	}
	m.flowing.Store(on)
	if !on {
		m.busy.Store(false)
		m.level.clear()
		for _, s := range m.strips.load() {
			s.level.clear()
			s.busy.Store(false)
		}
	}
	m.each((*Player).signal)
	m.changed()
}

// changed wakes a synchronous mix call or a waiting mixer goroutine.
func (m *mixer) changed() {
	m.gate.open()
	if m.fed != nil {
		signal(m.fed)
	}
}

// tick does the upkeep that mix must not: it ends players whose last frame was
// heard, asks sources for more, and forgets players that fell silent. It
// reports whether anything still plays, and whether any of it is live.
func (m *mixer) tick() (active, live bool) {
	mixed := m.mixed.Load()
	lag, _ := m.lag()
	flowing := m.flowing.Load()
	drop := false
	for _, s := range m.strips.load() {
		drop = drop || s.unused()
	}
	m.each(func(p *Player) {
		if gen, at := p.ended(); at >= 0 && mixed-lag >= at {
			p.finish(gen, p.endErr(gen))
		}
		if p.silent(flowing) {
			drop = true
			return
		}
		active = true
		live = live || p.live
		p.refill()
	})
	if drop {
		m.prune(flowing)
	}
	return active, live
}

func (m *mixer) prune(flowing bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.strips.load() {
		s.players.filter(func(p *Player) bool { return !p.silent(flowing) })
	}
	for _, s := range m.strips.filter(func(s *strip) bool { return !s.unused() }) {
		s.bus.detach(s)
	}
}

// unused reports whether the strip can go. Its bus gets a new one if needed.
func (s *strip) unused() bool {
	return s.bus != nil && !s.busy.Load() && len(s.players.load()) == 0
}

// starving reports whether a player now being heard lacks n frames, and asks
// its source for them. Only the mixing goroutine may call it.
func (m *mixer) starving(n int) (yes bool) {
	for _, s := range m.strips.load() {
		for _, p := range s.players.load() {
			if p.short(n) {
				p.signal()
				yes = true
			}
		}
	}
	return yes
}

// mix fills stereo dst. It does not lock or allocate, except that it waits for
// sources in synchronous mode.
func (m *mixer) mix(dst []float32) {
	m.quantum.Store(int64(len(dst) / 2))
	for len(dst) > 0 {
		n := min(len(dst), chunk*2)
		m.mixChunk(dst[:n])
		dst = dst[n:]
	}
}

func (m *mixer) mixChunk(dst []float32) {
	at := m.mixed.Load()
	clear(dst)
	anyHeard := false
	for _, s := range m.strips.load() {
		out := dst
		if s.bus != nil {
			out = m.bus[:len(dst)]
			clear(out)
		}
		busy := false
		for _, p := range s.players.load() {
			if p.mix(m, out, at) {
				busy = true
			}
		}
		if busy {
			anyHeard = true
		}
		if s.bus != nil {
			s.output(dst, out, busy)
		}
	}
	m.gain.follow(m.fade.Load(), !m.busy.Load())
	m.busy.Store(anyHeard)
	if m.gain.left > 0 {
		for i := 0; i < len(dst); i += 2 {
			g := m.gain.next()
			dst[i] *= g
			dst[i+1] *= g
		}
	} else if g := float32(m.gain.cur); g != 1 {
		for i, v := range dst {
			dst[i] = v * g
		}
	}
	for i, v := range dst {
		dst[i] = min(max(v, -1), 1)
	}
	m.level.add(dst, 2)
	m.mixed.Store(at + int64(len(dst)/2))
}

func (s *strip) output(dst, src []float32, busy bool) {
	s.gain.follow(s.bus.fade.Load(), !s.busy.Load())
	s.busy.Store(busy)
	if s.gain.left == 0 {
		switch g := float32(s.gain.cur); g {
		case 1:
			for i, v := range src {
				dst[i] += v
			}
		case 0:
			clear(src)
		default:
			for i, v := range src {
				v *= g
				src[i] = v
				dst[i] += v
			}
		}
	} else {
		for i := 0; i < len(src); i += 2 {
			g := s.gain.next()
			src[i] *= g
			src[i+1] *= g
			dst[i] += src[i]
			dst[i+1] += src[i+1]
		}
	}
	s.level.add(src, 2)
}

// gate lets synchronous callbacks wait for goroutines. A nil gate is always
// open.
type gate struct {
	mu   sync.Mutex
	cond sync.Cond
}

func newGate() *gate {
	g := &gate{}
	g.cond.L = &g.mu
	return g
}

// open makes waiting callbacks look again.
func (g *gate) open() {
	if g != nil {
		g.mu.Lock()
		g.cond.Broadcast()
		g.mu.Unlock()
	}
}

// wait blocks until ok returns true.
func (g *gate) wait(ok func() bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for !ok() {
		g.cond.Wait()
	}
}

// signal wakes the receiver of c, now or the next time it looks.
func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}
