package wasapi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

func TestHomunTimingAndGapCounter(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		// 1. scale differential check against math/big.Int whenever floor(v*num/den) fits in uint64.
		v := t.Draw("v", gen.OneOf[uint64](0, 1, 48000, 1<<32, 1<<50, math.MaxUint64/2, math.MaxUint64))
		num := t.Draw("num", gen.OneOf[uint64](0, 1, 10, uint64(ticksPerSec), 48000, 1<<30))
		den := t.Draw("den", gen.OneOf[uint64](0, 1, 4, 48000, 384000, uint64(ticksPerSec), 1<<30))
		gotScale := scale(v, num, den)
		if den == 0 {
			t.Always("scale_zero_den", gotScale == 0)
		} else {
			bv := new(big.Int).SetUint64(v)
			bn := new(big.Int).SetUint64(num)
			bd := new(big.Int).SetUint64(den)
			q := new(big.Int).Quo(new(big.Int).Mul(bv, bn), bd)
			if q.IsUint64() {
				t.Always("scale_exact", gotScale == q.Uint64(), "scale(%d,%d,%d)=%d want=%d", v, num, den, gotScale, q.Uint64())
			}
		}

		// 2. durationFrames & framesToTicks must not overflow for realistic long durations (days/years).
		days := t.Draw("days", gen.IntRangeEdges[int64](0, 365, 0, 1, 3, 7, 365))
		extraNs := t.Draw("extraNs", gen.IntRange[int64](0, int64(time.Second)-1))
		d := time.Duration(days)*24*time.Hour + time.Duration(extraNs)
		gotFrames := durationFrames(d)
		wantFrames := new(big.Int).Quo(
			new(big.Int).Mul(big.NewInt(int64(d)), big.NewInt(driver.SampleRate)),
			big.NewInt(int64(time.Second)),
		).Int64()
		t.Always("durationFrames_exact", gotFrames == wantFrames, "d=%v got=%d want=%d", d, gotFrames, wantFrames)

		gotTicks := framesToTicks(gotFrames)
		wantTicks := new(big.Int).Quo(
			new(big.Int).Mul(big.NewInt(gotFrames), big.NewInt(ticksPerSec)),
			big.NewInt(driver.SampleRate),
		).Int64()
		t.Always("framesToTicks_exact", gotTicks == wantTicks, "n=%d got=%d want=%d", gotFrames, gotTicks, wantTicks)

		// 3. queueTarget must always be in [0, granted] and never wrap uint32 on large/negative length.
		length := t.Draw("length", gen.OneOf[ticks](-1000, 0, 100000, ticksPerSec, 100*3600*ticksPerSec, math.MaxInt64/2))
		granted := uint32(t.Draw("granted", gen.IntRangeEdges(0, 1<<20, 0, 1, 480, 4800, 1<<20)))
		qt := queueTarget(length, granted)
		t.Always("queueTarget_le_granted", qt <= granted, "len=%d granted=%d got=%d", length, granted, qt)
		if length <= 0 {
			t.Always("queueTarget_nonpos_zero", qt == 0, "len=%d got=%d", length, qt)
		} else if length >= 100*3600*ticksPerSec {
			// 100 hours is > 1.7e10 frames, always >= granted (max 1<<20).
			t.Always("queueTarget_huge_clamps_to_granted", qt == granted, "len=%d granted=%d got=%d", length, granted, qt)
		}

		// 4. playout.latency must always be >= queued (non-negative) even under hostile/corrupt clock values.
		padding := uint32(t.Draw("padding", gen.IntRangeEdges(0, 48000, 0, 480, 4800, 48000)))
		p := playout{
			written:  t.Draw("written", gen.IntRangeEdges[int64](0, 48000*3600, 0, 480, 48000*3600)),
			padding:  padding,
			pos:      t.Draw("pos", gen.OneOf[uint64](0, 1, 48000, 1<<40, math.MaxUint64/2, math.MaxUint64)),
			freq:     t.Draw("freq", gen.OneOf[uint64](0, 1, 48000, 384000, uint64(ticksPerSec))),
			at:       t.Draw("at", gen.OneOf[ticks](-1<<50, 0, 1000, ticksPerSec)),
			now:      t.Draw("now", gen.OneOf[ticks](0, 1000, ticksPerSec, 2*ticksPerSec)),
			hardware: t.Draw("hw", gen.OneOf[ticks](-ticksPerSec, 0, ticksPerSec/100)),
		}
		lat := p.latency()
		t.Always("latency_non_negative", lat >= 0, "playout=%+v lat=%v", p, lat)

		// 5. gapCounter must NEVER return a negative gap even with hostile driver positions (e.g. ^uint64(0) sentinel).
		var g gapCounter
		nPkts := t.Draw("nPkts", gen.IntRange(2, 16))
		var curPos uint64
		curAt := ticks(100 * ticksPerSec)
		for i := range nPkts {
			frames := uint32(t.Draw("frames", gen.OneOf(0, 128, 448, 480, 960)))
			flags := uint32(0)
			if t.Draw("discont", gen.BoolP(0.4)) {
				flags |= bufferDiscontinuity
			}
			if t.Draw("tsErr", gen.BoolP(0.2)) {
				flags |= bufferTimestampError
			}
			mode := t.Draw("posMode", gen.IntRange(0, 5))
			switch mode {
			case 0: // contiguous
			case 1: // small jump
				curPos += uint64(t.Draw("smallJump", gen.IntRange(1, 2000)))
			case 2: // repeat last start (split packet)
				if i > 0 {
					curPos = g.start
				}
			case 3: // reset to 0
				curPos = 0
			case 4: // hostile sentinel ^uint64(0) or near MaxUint64
				curPos = t.Draw("hostilePos", gen.OneOf[uint64](math.MaxInt64+10, math.MaxUint64-100, math.MaxUint64))
			case 5: // another rate (44.1kHz)
				curPos += 441
			}
			atDelta := t.Draw("atDelta", gen.OneOf[ticks](-ticksPerSec, 0, ticksPerSec/100, ticksPerSec/10, 10*ticksPerSec))
			curAt += atDelta
			gap := g.add(packet{frames: frames, flags: flags, pos: curPos, at: curAt})
			t.Always("gap_non_negative", gap >= 0, "pkt %d: pos=%d flags=%#x gap=%d", i, curPos, flags, gap)
			if i == 0 {
				t.Always("first_pkt_gap_zero", gap == 0, "first gap=%d", gap)
			}
			if mode == 0 {
				curPos += uint64(frames)
			}
		}
	}, homun.WithChecks(200))
}

func TestHomunPresentLost(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		ids := []string{"d0", "d1", "d2", "d3"}
		roles := []role{{0, 0}, {0, 1}, {1, 0}, {1, 1}}

		now := present{
			defaults: make(map[role]string, len(roles)),
			removed:  make(map[string]bool, len(ids)),
		}
		for _, r := range roles {
			now.defaults[r] = t.Draw("def", gen.OneOf("", "d0", "d1", "d2", "d3"))
		}
		for _, id := range ids {
			if t.Draw("rem", gen.BoolP(0.3)) {
				now.removed[id] = true
			}
		}

		nEnds := t.Draw("nEnds", gen.IntRange(0, 4))
		ends := make([]endpoint, nEnds)
		hasRemovedWant := false
		hasMovedDefault := false
		for i := range ends {
			r := roles[t.Draw("r", gen.IntRange(0, len(roles)-1))]
			want := t.Draw("want", gen.OneOf("", "d0", "d1", "d2", "d3"))
			id := t.Draw("id", gen.OneOf("", "d0", "d1", "d2", "d3"))
			ends[i] = endpoint{role: r, want: want, id: id}
			if want != "" && now.removed[want] {
				hasRemovedWant = true
			}
			if want == "" && now.defaults[r] != id {
				hasMovedDefault = true
			}
		}

		err := now.lost(ends)
		switch {
		case hasRemovedWant:
			t.Always("removed_precedence", errors.Is(err, driver.ErrNoDevice), "err=%v", err)
		case hasMovedDefault:
			t.Always("default_moved", errors.Is(err, driver.ErrDeviceChanged), "err=%v", err)
		default:
			t.Always("none_lost", err == nil, "err=%v", err)
		}
		t.CoverBool("removed", 0.15, 0.15, hasRemovedWant)
		t.CoverBool("moved_only", 0.15, 0.15, !hasRemovedWant && hasMovedDefault)
		t.CoverBool("ok", 0.15, 0.15, !hasRemovedWant && !hasMovedDefault)
	}, homun.WithChecks(200))
}

type homunStreamDev struct {
	mu       sync.Mutex
	callback func()
	due      chan struct{}
	signal   chan struct{}
	errs     chan error
	startErr error

	thread   uint32
	active   atomic.Bool
	closed   atomic.Bool
	starts   atomic.Int32
	stops    atomic.Int32
	calls    atomic.Int32
	pending  bool
	violations []string
}

func newHomunStreamDev() *homunStreamDev {
	return &homunStreamDev{
		due:    make(chan struct{}, 4),
		signal: make(chan struct{}, 1),
		errs:   make(chan error, 4),
	}
}

func (d *homunStreamDev) note(msg string) {
	d.mu.Lock()
	d.violations = append(d.violations, msg)
	d.mu.Unlock()
}

func (d *homunStreamDev) checkThread(op string) {
	if goid() != d.thread {
		d.note(fmt.Sprintf("%s off stream thread", op))
	}
	if d.closed.Load() {
		d.note(fmt.Sprintf("%s after close", op))
	}
}

func (d *homunStreamDev) open() error {
	d.thread = goid()
	return nil
}

func (d *homunStreamDev) start() error {
	d.checkThread("start")
	if d.active.Load() {
		d.note("started while active")
	}
	d.starts.Add(1)
	d.mu.Lock()
	err := d.startErr
	d.mu.Unlock()
	if err != nil {
		return err
	}
	d.active.Store(true)
	return nil
}

func (d *homunStreamDev) stop() error {
	d.checkThread("stop")
	d.stops.Add(1)
	d.active.Store(false)
	return nil
}

func (d *homunStreamDev) wait(running bool) error {
	d.checkThread("wait")
	if running != d.active.Load() {
		d.note(fmt.Sprintf("wait(%v) active=%v", running, d.active.Load()))
	}
	var due <-chan struct{}
	if running {
		due = d.due
	}
	select {
	case <-d.signal:
	case <-due:
		d.pending = true
	}
	return nil
}

func (d *homunStreamDev) service(halted *atomic.Bool) error {
	d.checkThread("service")
	select {
	case err := <-d.errs:
		return err
	default:
	}
	if !d.pending {
		return nil
	}
	d.pending = false
	d.mu.Lock()
	cb := d.callback
	d.mu.Unlock()
	for range 2 {
		if halted.Load() {
			break
		}
		d.calls.Add(1)
		if cb != nil {
			cb()
		}
	}
	return nil
}

func (d *homunStreamDev) close() {
	d.checkThread("close")
	d.closed.Store(true)
}

func (d *homunStreamDev) wake() {
	select {
	case d.signal <- struct{}{}:
	default:
	}
}

func (d *homunStreamDev) latency() (time.Duration, bool) { return time.Millisecond, true }

func TestHomunStreamStateful(t *testing.T) {
	type sut struct {
		dev   *homunStreamDev
		s     *stream
		lost  atomic.Int32
		ended atomic.Int32
	}
	type model struct {
		active   bool
		gone     bool
		closed   bool
		startErr bool
	}

	errBoom := errors.New("boom")

	startAct := stateful.StaticSeqRule("Start", 5, gen.Const(struct{}{}),
		func(u *sut, m *model, _ struct{}) error {
			err := u.s.Start()
			if m.gone || m.closed {
				if !errors.Is(err, driver.ErrClosed) {
					return fmt.Errorf("Start after gone/closed = %v, want ErrClosed", err)
				}
				return nil
			}
			if m.startErr && !m.active {
				if !errors.Is(err, errBoom) {
					return fmt.Errorf("Start with startErr = %v, want %v", err, errBoom)
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("Start unexpected err: %v", err)
			}
			m.active = true
			return nil
		},
	)

	stopAct := stateful.StaticSeqRule("Stop", 4, gen.Const(struct{}{}),
		func(u *sut, m *model, _ struct{}) error {
			if err := u.s.Stop(); err != nil {
				return fmt.Errorf("Stop err: %v", err)
			}
			m.active = false
			if !m.gone && !m.closed && u.dev.active.Load() {
				return errors.New("dev still active after Stop")
			}
			return nil
		},
	)

	toggleStartErrAct := stateful.StaticSeqRule("ToggleStartErr", 2, gen.Bool(),
		func(u *sut, m *model, on bool) error {
			u.dev.mu.Lock()
			if on {
				u.dev.startErr = errBoom
			} else {
				u.dev.startErr = nil
			}
			u.dev.mu.Unlock()
			m.startErr = on
			return nil
		},
	)

	dueAct := stateful.StaticSeqRule("DueCallback", 4, gen.IntRange(0, 2),
		func(u *sut, m *model, cbMode int) error {
			if !m.active || m.gone || m.closed {
				return nil
			}
			done := make(chan struct{}, 2)
			u.dev.mu.Lock()
			switch cbMode {
			case 0: // passive latency read
				u.dev.callback = func() {
					_, _ = u.s.Latency()
					select {
					case done <- struct{}{}:
					default:
					}
				}
			case 1: // inline stop
				u.dev.callback = func() {
					_ = u.s.Stop()
					select {
					case done <- struct{}{}:
					default:
					}
				}
			case 2: // inline close
				u.dev.callback = func() {
					_ = u.s.Close()
					select {
					case done <- struct{}{}:
					default:
					}
				}
			}
			u.dev.mu.Unlock()
			u.dev.due <- struct{}{}
			<-done
			if cbMode == 1 {
				m.active = false
				// Synchronize by waiting on Stop so state settles before next action.
				_ = u.s.Stop()
			} else if cbMode == 2 {
				<-u.s.ended
				m.active = false
				m.closed = true
				m.gone = true
			}
			return nil
		},
	)

	failAct := stateful.StaticSeqRule("Fail", 2, gen.Const(struct{}{}),
		func(u *sut, m *model, _ struct{}) error {
			u.s.fail(driver.ErrDeviceChanged)
			<-u.s.ended
			m.active = false
			m.gone = true
			return nil
		},
	)

	closeAct := stateful.StaticSeqRule("Close", 2, gen.Const(struct{}{}),
		func(u *sut, m *model, _ struct{}) error {
			if err := u.s.Close(); err != nil {
				return fmt.Errorf("Close err: %v", err)
			}
			m.active = false
			m.closed = true
			m.gone = true
			return nil
		},
	)

	stateful.Run(t, stateful.Config[*sut, model]{
		NewSUT: func() *sut {
			dev := newHomunStreamDev()
			u := &sut{dev: dev}
			s, err := openStream(context.Background(), dev, func(error) {
				u.lost.Add(1)
			}, func() {
				u.ended.Add(1)
			}, goid)
			if err != nil {
				panic(err)
			}
			u.s = s
			return u
		},
		CloseSUTErr: func(u *sut) error {
			_ = u.s.Close()
			if u.ended.Load() != 1 {
				return fmt.Errorf("onEnd called %d times, want 1", u.ended.Load())
			}
			if u.lost.Load() > 1 {
				return fmt.Errorf("onLost called %d times", u.lost.Load())
			}
			if !u.dev.closed.Load() {
				return errors.New("dev not closed")
			}
			u.dev.mu.Lock()
			defer u.dev.mu.Unlock()
			if len(u.dev.violations) > 0 {
				return fmt.Errorf("device violations: %v", u.dev.violations)
			}
			return nil
		},
		NewModel: func() model { return model{} },
		Actions:  []stateful.ActionSpec[*sut, model]{startAct, stopAct, toggleStartErrAct, dueAct, failAct, closeAct},
		CheckInvariant: func(u *sut, m model) error {
			u.dev.mu.Lock()
			vLen := len(u.dev.violations)
			u.dev.mu.Unlock()
			if vLen > 0 {
				return fmt.Errorf("violations: %v", u.dev.violations)
			}
			if m.gone && !u.s.isGone() {
				return errors.New("model gone but stream not gone")
			}
			if m.closed {
				if _, ok := u.s.Latency(); ok {
					return errors.New("closed stream still reports latency")
				}
			}
			if u.lost.Load() > 1 {
				return fmt.Errorf("onLost called %d times", u.lost.Load())
			}
			return nil
		},
		MaxSteps: 20,
	}, homun.WithChecks(60))
}

func TestHomunKeeperAndHub(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		// 1. keeper invariants across ask/renew/fail/recover/close.
		var mu sync.Mutex
		live := 0
		maxLive := 0
		totalReg := 0
		afterCalls := 0
		var regErr error

		k := newKeeper(time.Hour, func() (func(), error) {
			mu.Lock()
			err := regErr
			if err != nil {
				mu.Unlock()
				return nil, err
			}
			live++
			totalReg++
			maxLive = max(maxLive, live)
			mu.Unlock()
			return func() {
				mu.Lock()
				live--
				mu.Unlock()
			}, nil
		}, func() {
			mu.Lock()
			afterCalls++
			mu.Unlock()
		})

		ops := t.Draw("ops", gen.SliceOf(gen.IntRange(0, 3), 2, 16))
		errFail := errors.New("reg failed")
		registered := false
		for _, op := range ops {
			switch op {
			case 0: // ask(false)
				err := <-k.ask(false)
				mu.Lock()
				curErr := regErr
				mu.Unlock()
				if !registered {
					t.Always("ask_first_err_match", errors.Is(err, curErr))
					if err == nil {
						registered = true
					}
				}
			case 1: // ask(true)
				err := <-k.ask(true)
				mu.Lock()
				curErr := regErr
				mu.Unlock()
				t.Always("renew_err_match", errors.Is(err, curErr))
				if err == nil {
					registered = true
				}
			case 2: // inject failure
				mu.Lock()
				regErr = errFail
				mu.Unlock()
			case 3: // clear failure
				mu.Lock()
				regErr = nil
				mu.Unlock()
			}
			mu.Lock()
			t.Always("keeper_live_bounded", live >= 0 && live <= 1, "live=%d", live)
			t.Always("keeper_max_live", maxLive <= 2, "maxLive=%d", maxLive)
			mu.Unlock()
		}

		k.close()
		mu.Lock()
		t.Always("keeper_zero_after_close", live == 0, "live=%d", live)
		t.Always("keeper_after_eq_reg", afterCalls == totalReg, "after=%d reg=%d", afterCalls, totalReg)
		mu.Unlock()
		t.Always("keeper_ask_after_close", errors.Is(<-k.ask(false), driver.ErrClosed))

		// 2. hub invariants: coalescing, self-removal, no calls after remove completes before next poke.
		var afterCount atomic.Int32
		settled := make(chan struct{}, 16)
		h := newHub(func() {
			afterCount.Add(1)
			select {
			case settled <- struct{}{}:
			default:
			}
		})
		defer h.close()

		nSubs := t.Draw("nSubs", gen.IntRange(1, 6))
		removes := make([]func(), nSubs)
		called := make([]atomic.Int32, nSubs)
		for i := range nSubs {
			idx := i
			removes[i] = h.add(func() {
				called[idx].Add(1)
			})
		}
		h.poke()
		<-settled
		for i := range nSubs {
			t.Always("hub_all_notified", called[i].Load() >= 1)
		}
		// Remove half and poke again; removed subs must not be invoked again.
		before := make([]int32, nSubs)
		for i := range nSubs {
			if i%2 == 0 {
				removes[i]()
			}
			before[i] = called[i].Load()
		}
		h.poke()
		<-settled
		for i := range nSubs {
			if i%2 == 0 {
				t.Always("hub_removed_quiet", called[i].Load() == before[i])
			} else {
				t.Always("hub_kept_notified", called[i].Load() > before[i])
			}
		}
	}, homun.WithChecks(60))
}
