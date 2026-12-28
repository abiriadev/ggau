package ggau

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// chunk is the most frames mixed in one go.
const chunk = 480

// mixer adds players together, in stereo. One goroutine or driver thread at a
// time calls mix; everything else may be called from anywhere.
type mixer struct {
	kick func()               // tells the stream's owner that players changed
	lag  func() (int64, bool) // frames mixed but not heard yet

	gate *gate         // set in synchronous mode
	fed  chan struct{} // set if the mixer wants to hear of new audio

	mu     sync.Mutex
	all    map[*Player]struct{}     // players with a goroutine
	closed error                    // why, once it is
	strips atomic.Pointer[[]*strip] // the first has no bus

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
	players atomic.Pointer[[]*Player]
	busy    atomic.Bool // something is heard
	level   meter
	gain    ramp // mixing side
}

func newMixer(sync bool) *mixer {
	m := &mixer{all: map[*Player]struct{}{}}
	if sync {
		m.gate = newGate()
	}
	m.strips.Store(&[]*strip{newStrip(nil)})
	f := newFade(1)
	m.fade.Store(f)
	m.gain.settle(f)
	return m
}

func newStrip(b *Bus) *strip {
	s := &strip{bus: b}
	s.players.Store(&[]*Player{})
	return s
}

// add makes p heard. Adding it again changes nothing.
func (m *mixer) add(p *Player) {
	m.mu.Lock()
	if m.closed == nil {
		s := m.strip(p.bus)
		if ps := *s.players.Load(); !slices.Contains(ps, p) {
			ps = append(ps[:len(ps):len(ps)], p)
			s.players.Store(&ps)
		}
	}
	m.mu.Unlock()
	m.kick()
}

func (m *mixer) strip(b *Bus) *strip {
	ss := *m.strips.Load()
	for _, s := range ss {
		if s.bus == b {
			return s
		}
	}
	s := newStrip(b)
	s.gain.settle(b.fade.Load())
	b.attach(s)
	ss = append(ss[:len(ss):len(ss)], s)
	m.strips.Store(&ss)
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
	for _, s := range *m.strips.Load() {
		for _, p := range *s.players.Load() {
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
	ss := *m.strips.Load()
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
		for _, s := range *m.strips.Load() {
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
	for _, s := range *m.strips.Load() {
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
	for _, s := range *m.strips.Load() {
		old := *s.players.Load()
		kept := make([]*Player, 0, len(old))
		for _, p := range old {
			if !p.silent(flowing) {
				kept = append(kept, p)
			}
		}
		s.players.Store(&kept)
	}
	ss := *m.strips.Load()
	if !slices.ContainsFunc(ss, (*strip).unused) {
		return
	}
	left := make([]*strip, 0, len(ss))
	for _, s := range ss {
		if s.unused() {
			s.bus.detach(s)
		} else {
			left = append(left, s)
		}
	}
	m.strips.Store(&left)
}

// unused reports whether the strip can go. Its bus gets a new one if needed.
func (s *strip) unused() bool {
	return s.bus != nil && !s.busy.Load() && len(*s.players.Load()) == 0
}

// starving reports whether a player now being heard lacks n frames, and asks
// its source for them. Only the mixing goroutine may call it.
func (m *mixer) starving(n int) (yes bool) {
	for _, s := range *m.strips.Load() {
		for _, p := range *s.players.Load() {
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
	for _, s := range *m.strips.Load() {
		out := dst
		if s.bus != nil {
			out = m.bus[:len(dst)]
			clear(out)
		}
		busy := false
		for _, p := range *s.players.Load() {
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
	for i := 0; i < len(src); i += 2 {
		g := s.gain.next()
		src[i] *= g
		src[i+1] *= g
		dst[i] += src[i]
		dst[i+1] += src[i+1]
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
