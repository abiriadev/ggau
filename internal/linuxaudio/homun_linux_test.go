//go:build linux

package linuxaudio

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
	"github.com/jfreymuth/pulse/proto"
	"golang.org/x/sys/unix"
)

func TestHomunClockTimeAndSmooth(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		n := t.Draw("frames", gen.IntRangeEdges[int64](0, 1<<36, 0, 1, 47999, 48000, 48001, 1<<36))
		d := frameTime(n)
		t.Always("frameTime_non_neg", d >= 0)
		// timeFrames truncates down, so timeFrames(frameTime(n)) is within [n-1, n].
		rt := timeFrames(d)
		t.Always("timeFrames_bound", rt >= n-1 && rt <= n, "n=%d d=%v rt=%d", n, d, rt)

		// Monotonicity.
		n2 := t.Draw("frames2", gen.IntRange[int64](n, n+48000*10))
		t.Always("frameTime_monotonic", frameTime(n) <= frameTime(n2))

		// smooth properties: old==0 returns v; close values move strictly toward v; far values jump to v.
		old := time.Duration(t.Draw("oldMs", gen.IntRangeEdges(0, 500, 0, 10, 100, 500))) * time.Millisecond
		v := time.Duration(t.Draw("vMs", gen.IntRangeEdges(0, 500, 0, 10, 100, 500))) * time.Millisecond
		s := smooth(old, v)
		if old == 0 || (v-old).Abs() > 50*time.Millisecond {
			t.Always("smooth_jump", s == v)
		} else {
			lo, hi := min(old, v), max(old, v)
			t.Always("smooth_between", s >= lo && s <= hi, "old=%v v=%v s=%v", old, v, s)
		}

		// throttle invariants across forward/zero/backward clock deltas.
		limit := float64(t.Draw("limit", gen.IntRange(480, 9600)))
		th := throttle{limit: limit}
		th.reset()
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		for range 12 {
			stepMs := t.Draw("stepMs", gen.IntRangeEdges(-100, 100, -100, -1, 0, 5, 20, 100))
			now = now.Add(time.Duration(stepMs) * time.Millisecond)
			period := t.Draw("period", gen.OneOf(240, 480, 960))
			w := th.wait(period, now)
			t.Always("throttle_wait_non_neg", w >= 0, "wait=%v", w)
			t.Always("throttle_budget_le_limit", th.budget <= limit+1e-6, "budget=%v limit=%v", th.budget, limit)
			if w == 0 {
				th.take(period, now)
			}
		}
	}, homun.WithChecks(200))
}

func TestHomunCaptureClockStateful(t *testing.T) {
	type sut struct {
		c     captureClock
		now   time.Time
		last  time.Time
		wrote int64
		read  int64
	}
	type model struct {
		frames int64
		seen   bool
	}

	nextAct := stateful.StaticSeqRule("Next", 6, gen.Pair(
		gen.IntRangeEdges(1, 2400, 1, 128, 480, 960, 2400),
		gen.IntRangeEdges(-20, 200, -20, 0, 10, 50, 200),
	), func(s *sut, m *model, arg gen.Tuple2[int, int]) error {
		n, extraMs := arg.First, arg.Second
		s.now = s.now.Add(frameTime(int64(n)) + time.Duration(extraMs)*time.Millisecond)
		gap, first := s.c.next(n, s.now)
		if gap < 0 {
			return fmt.Errorf("negative gap %d", gap)
		}
		if first.IsZero() {
			return fmt.Errorf("zero timestamp from next(%d)", n)
		}
		s.wrote += int64(n)
		s.read += int64(n)
		m.frames += int64(n)
		m.seen = true
		s.last = first
		return nil
	})

	restartAct := stateful.StaticSeqRule("Restart", 2, gen.Const(struct{}{}),
		func(s *sut, _ *model, _ struct{}) error {
			s.c.restart()
			return nil
		},
	)

	trackAct := stateful.StaticSeqRule("Track", 3, gen.IntRange(-40, 40),
		func(s *sut, _ *model, offMs int) error {
			s.c.track(s.now.Add(time.Duration(offMs) * time.Millisecond))
			return nil
		},
	)

	interruptAct := stateful.StaticSeqRule("Interrupt", 2, gen.Const(struct{}{}),
		func(s *sut, _ *model, _ struct{}) error {
			s.c.interrupt()
			return nil
		},
	)

	reportAct := stateful.StaticSeqRule("Report", 4, gen.Pair(
		gen.IntRange(0, 100),
		gen.IntRange(-100, 100),
	), func(s *sut, _ *model, arg gen.Tuple2[int, int]) error {
		latMs, skewMs := arg.First, arg.Second
		s.c.report(
			s.now.Add(time.Duration(skewMs)*time.Millisecond),
			time.Duration(latMs)*time.Millisecond,
			s.wrote+480,
			s.read,
		)
		return nil
	})

	resetAct := stateful.StaticSeqRule("Reset", 1, gen.Const(struct{}{}),
		func(s *sut, m *model, _ struct{}) error {
			s.c.reset()
			s.wrote, s.read = 0, 0
			m.frames, m.seen = 0, false
			return nil
		},
	)

	stateful.Run(t, stateful.Config[*sut, model]{
		NewSUT: func() *sut {
			return &sut{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
		},
		NewModel: func() model { return model{} },
		Actions:  []stateful.ActionSpec[*sut, model]{nextAct, restartAct, trackAct, interruptAct, reportAct, resetAct},
		CheckInvariant: func(s *sut, m model) error {
			if s.c.frames != m.frames {
				return fmt.Errorf("frames=%d want=%d", s.c.frames, m.frames)
			}
			if s.c.gap < 0 {
				return fmt.Errorf("internal negative gap=%d", s.c.gap)
			}
			return nil
		},
		MaxSteps: 30,
	}, homun.WithChecks(100))
}

func TestHomunCaptureClockResetEquivalence(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		var c1, c2 captureClock
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

		// Dirty c1 with prior activity, then reset it.
		for i := range 6 {
			c1.next(480, base.Add(time.Duration(i*10)*time.Millisecond))
			c1.report(base.Add(time.Duration(i*10+50)*time.Millisecond), 20*time.Millisecond, int64((i+1)*480), int64((i+1)*480))
		}
		c1.interrupt()
		c1.restart()
		c1.reset()

		// c1 after reset() must behave identically to a zero-value captureClock c2.
		t1 := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
		nSteps := t.Draw("nSteps", gen.IntRange(2, 12))
		var wrote int64
		for i := range nSteps {
			n := t.Draw("n", gen.OneOf(240, 480, 960))
			jitterMs := t.Draw("jitterMs", gen.IntRangeEdges(-20, 150, -20, 0, 10, 60, 150))
			t1 = t1.Add(frameTime(int64(n)) + time.Duration(jitterMs)*time.Millisecond)
			g1, at1 := c1.next(n, t1)
			g2, at2 := c2.next(n, t1)
			wrote += int64(n)
			t.Always("reset_gap_equal", g1 == g2, "step=%d g1=%d g2=%d", i, g1, g2)
			t.Always("reset_time_equal", at1.Equal(at2), "step=%d at1=%v at2=%v", i, at1, at2)
			t.Always("reset_wants_report_equal", c1.wantsReport() == c2.wantsReport(),
				"step=%d w1=%v w2=%v", i, c1.wantsReport(), c2.wantsReport())

			if t.Draw("doReport", gen.BoolP(0.6)) {
				offMs := t.Draw("offMs", gen.IntRangeEdges(-50, 150, -50, 0, 50, 150))
				c1.report(t1.Add(time.Duration(offMs)*time.Millisecond), 20*time.Millisecond, wrote, wrote)
				c2.report(t1.Add(time.Duration(offMs)*time.Millisecond), 20*time.Millisecond, wrote, wrote)
			}
		}
	}, homun.WithChecks(120))
}

func TestHomunParseServersAndTraits(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		myHost := t.Draw("host", gen.OneOf("box", "node-1", "localhost"))
		tokens := t.Draw("tokens", gen.SliceOf(gen.OneOf(
			"{box}unix:/run/pulse/native",
			"{other}/tmp/pulse",
			"{box",
			"{box}",
			"unix:",
			"tcp:",
			"unix:/a/b",
			"/var/run/p",
			"tcp:host1:4714",
			"tcp:host2",
			"tcp4:127.0.0.1",
			"tcp6:[::1]",
			"tcp6:[::1]:4715",
			"myhost",
			"myhost:5000",
			"{node-1}tcp:10.0.0.1:4713",
			"{localhost}/tmp/s",
			":::",
		), 0, 8))

		raw := strings.Join(tokens, " ")
		addrs := parseServers(raw, myHost)
		for _, a := range addrs {
			t.Always("addr_non_empty", a.addr != "", "addr=%+v", a)
			t.Always("valid_network", a.network == "unix" || a.network == "tcp" || a.network == "tcp4" || a.network == "tcp6",
				"network=%q", a.network)
			if a.network != "unix" {
				_, port, err := net.SplitHostPort(a.addr)
				t.Always("tcp_has_port", err == nil && port != "", "addr=%q err=%v", a.addr, err)
			}
		}

		// serverTraits & leftBehind invariants.
		pkg := t.Draw("pkg", gen.OneOf("pulseaudio", "PulseAudio (on PipeWire 1.0.5)", "PulseAudio (on PipeWire 0.3.65)", "unknown"))
		ver := t.Draw("ver", gen.OneOf("11.1", "13.0", "13.99.1", "14.0", "16.1", "17.0", "", "bad"))
		name, follows := serverTraits(pkg, ver)
		if strings.Contains(pkg, "PipeWire") {
			t.Always("pipewire_traits", name == "pipewire" && follows)
		} else {
			t.Always("pulse_name", name == "pulseaudio")
		}

		dev := uint32(t.Draw("dev", gen.IntRange(0, 4)))
		oldDef := uint32(t.Draw("oldDef", gen.IntRange(0, 4)))
		newDef := uint32(t.Draw("newDef", gen.OneOf(0, 1, 2, 3, int(proto.Undefined))))
		lb := leftBehind(follows, dev, oldDef, newDef)
		if follows || newDef == proto.Undefined || newDef == oldDef || dev != oldDef {
			t.Always("not_left_behind", !lb)
		} else {
			t.Always("is_left_behind", lb)
		}
	}, homun.WithChecks(200))
}

func TestHomunEchoPairsAndPickHints(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		str := proto.PropListString
		nMod := t.Draw("nMod", gen.IntRange(1, 4))
		var sinks []*proto.GetSinkInfoReply
		var sources []*proto.GetSourceInfoReply
		var modules []*proto.GetModuleInfoReply
		nullMods := map[uint32]bool{}

		for m := uint32(1); m <= uint32(nMod); m++ {
			isNull := t.Draw("nullMod", gen.BoolP(0.25))
			args := ""
			if isNull {
				args = "aec_method=null"
				nullMods[m] = true
			}
			modules = append(modules, &proto.GetModuleInfoReply{ModuleIndex: m, ModuleArgs: args})

			isPW := t.Draw("isPW", gen.BoolP(0.4))
			drv := "module-echo-cancel.c"
			props := proto.PropList{}
			if isPW {
				drv = "PipeWire"
				props["node.link-group"] = str(fmt.Sprintf("echo-cancel-%d", m))
			} else {
				masterSink := t.Draw("mSink", gen.OneOf("", "hw0", "usb0"))
				if masterSink != "" {
					props["device.master_device"] = str(masterSink)
				}
			}
			sinkIdx := m * 10
			sinks = append(sinks, &proto.GetSinkInfoReply{
				SinkIndex: sinkIdx, SinkName: fmt.Sprintf("ec_sink_%d", m),
				Driver: drv, ModuleIndex: m, Properties: props,
			})
			// Always add a monitor source that must NEVER be paired.
			sources = append(sources, &proto.GetSourceInfoReply{
				SourceIndex: sinkIdx + 1, SourceName: fmt.Sprintf("ec_sink_%d.monitor", m),
				Driver: drv, ModuleIndex: m, MonitorSourceIndex: sinkIdx, Properties: props,
			})
			if t.Draw("hasSource", gen.BoolP(0.8)) {
				sProps := proto.PropList{}
				if isPW {
					sProps["node.link-group"] = str(fmt.Sprintf("echo-cancel-%d", m))
				} else {
					masterSrc := t.Draw("mSrc", gen.OneOf("", "mic0", "usbmic0"))
					if masterSrc != "" {
						sProps["device.master_device"] = str(masterSrc)
					}
				}
				sources = append(sources, &proto.GetSourceInfoReply{
					SourceIndex: sinkIdx + 2, SourceName: fmt.Sprintf("ec_src_%d", m),
					Driver: drv, ModuleIndex: m, MonitorSourceIndex: proto.Undefined, Properties: sProps,
				})
			}
		}

		pairs := findEchoPairs(sinks, sources, modules)
		for _, p := range pairs {
			t.Always("no_monitor_in_pair", !strings.HasSuffix(p.source, ".monitor"), "pair=%+v", p)
			// Module index is encoded as sinkIndex/10; null modules must never be paired.
			t.Always("no_null_aec_in_pair", !nullMods[p.sinkIndex/10], "pair=%+v", p)
		}

		wantSink := t.Draw("wantSink", gen.OneOf("", "hw0", "ec_sink_1", "ec_sink_2"))
		wantSrc := t.Draw("wantSrc", gen.OneOf("", "mic0", "ec_src_1", "ec_src_2"))
		def := defaults{
			sink:   t.Draw("defSink", gen.OneOf("", "hw0", "usb0", "ec_sink_1")),
			source: t.Draw("defSrc", gen.OneOf("", "mic0", "usbmic0", "ec_src_1")),
		}
		if chosen, ok := choosePair(pairs, echoPair{}, wantSink, wantSrc, def); ok {
			if wantSink != "" {
				t.Always("chosen_matches_want_sink", chosen.sink == wantSink, "chosen=%+v want=%q", chosen, wantSink)
			}
			if wantSrc != "" {
				t.Always("chosen_matches_want_src", chosen.source == wantSrc, "chosen=%+v want=%q", chosen, wantSrc)
			}
			// Re-running with chosen as now must keep chosen (stability).
			again, ok2 := choosePair(pairs, chosen, wantSink, wantSrc, def)
			t.Always("choose_pair_stable", ok2 && again.same(chosen), "chosen=%+v again=%+v", chosen, again)
		}

		// pickHints invariants.
		kind := t.Draw("kind", gen.OneOf(driver.Output, driver.Input))
		nHints := t.Draw("nHints", gen.IntRange(0, 12))
		hints := make([]alsaHint, nHints)
		for i := range hints {
			hints[i] = alsaHint{
				name: t.Draw("hname", gen.OneOf(
					"", "default", "null", "pulse", "pipewire", "sysdefault",
					"sysdefault:CARD=PCH", "plughw:CARD=PCH,DEV=0", "plughw:CARD=PCH,DEV=1",
					"hw:CARD=PCH,DEV=0", "front:CARD=PCH,DEV=0", "plughw:CARD=USB,DEV=0",
					"my_custom_pcm",
				)),
				desc: t.Draw("hdesc", gen.OneOf("", "Built-in\nAudio", "USB Mic")),
				io:   t.Draw("hio", gen.OneOf("", "Input", "Output")),
			}
		}
		devs := pickHints(hints, kind)
		hasSysPCH := false
		for _, d := range devs {
			if d.ID == "sysdefault:CARD=PCH" {
				hasSysPCH = true
			}
		}
		for _, d := range devs {
			t.Always("hint_id_non_empty", d.ID != "")
			t.Always("hint_name_non_empty", d.Name != "")
			t.Always("hint_no_newlines", !strings.Contains(d.Name, "\n"))
			t.Always("hint_kind_match", d.Kind == kind)
			t.Always("hint_default_flag", d.Default == (d.ID == sndDefaultDevice))
			prefix, _, _ := strings.Cut(d.ID, ":")
			t.Always("hint_not_plugin", !alsaPlugins[prefix], "plugin leaked: %q", d.ID)
			if hasSysPCH {
				t.Always("hint_no_dup_plughw_dev0", d.ID != "plughw:CARD=PCH,DEV=0")
			}
		}
	}, homun.WithChecks(200))
}

func TestHomunGateConcurrent(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		ops := t.Draw("ops", gen.SliceOf(gen.IntRange(0, 2), 4, 24))
		var g gate
		var active atomic.Int32
		var enteredAfterShut atomic.Bool
		var isShut atomic.Bool
		stopCB := make(chan struct{})
		var cbWG sync.WaitGroup

		cbWG.Go(func() {
			for {
				select {
				case <-stopCB:
					return
				default:
				}
				if g.enter() {
					if isShut.Load() {
						enteredAfterShut.Store(true)
					}
					active.Add(1)
					active.Add(-1)
					g.leave()
				}
			}
		})

		for _, op := range ops {
			switch op {
			case 0:
				ok := g.open()
				if isShut.Load() {
					t.Always("no_open_after_shut", !ok)
				}
			case 1:
				g.close()
				g.wait()
				t.Always("none_active_after_wait", active.Load() == 0)
			case 2:
				g.shut()
				g.wait()
				isShut.Store(true)
				t.Always("none_active_after_shut", active.Load() == 0)
			}
		}

		g.shut()
		g.wait()
		isShut.Store(true)
		close(stopCB)
		cbWG.Wait()
		t.Always("no_enter_after_shut", !enteredAfterShut.Load())
	}, homun.WithChecks(60))
}

func TestHomunFakeALSAStateful(t *testing.T) {
	type sut struct {
		f      *fakePCM
		b      driver.Backend
		s      driver.Duplex
		lostCh chan error
		lostN  atomic.Int32
		cbN    atomic.Int32
	}
	type model struct {
		mode         int // 0=out, 1=in, 2=duplex
		closed       bool
		lossInjected bool
	}

	startAct := stateful.StaticSeqRule("Start", 5, gen.Const(struct{}{}),
		func(u *sut, m *model, _ struct{}) error {
			err := u.s.Start()
			if m.closed {
				if !errors.Is(err, driver.ErrClosed) {
					return fmt.Errorf("Start after Close = %v, want ErrClosed", err)
				}
				return nil
			}
			if err != nil {
				if m.lossInjected && errors.Is(err, driver.ErrClosed) {
					return nil
				}
				return fmt.Errorf("Start err: %v", err)
			}
			return nil
		},
	)

	stopAct := stateful.StaticSeqRule("Stop", 4, gen.Const(struct{}{}),
		func(u *sut, _ *model, _ struct{}) error {
			return u.s.Stop()
		},
	)

	latencyAct := stateful.StaticSeqRule("Latency", 3, gen.Const(struct{}{}),
		func(u *sut, _ *model, _ struct{}) error {
			d, ok := u.s.Latency()
			if ok && d <= 0 {
				return fmt.Errorf("Latency ok=true with d=%v", d)
			}
			return nil
		},
	)

	injectXrunAct := stateful.StaticSeqRule("InjectXrun", 3, gen.OneOf(-int(unix.EPIPE), -int(unix.ESTRPIPE)),
		func(u *sut, m *model, code int) error {
			if m.closed || m.lossInjected {
				return nil
			}
			u.f.mu.Lock()
			if code == -int(unix.ESTRPIPE) {
				u.f.resume = append(u.f.resume, 0)
			}
			u.f.avail = []int{code, 4800}
			u.f.mu.Unlock()
			return nil
		},
	)

	injectLossAct := stateful.StaticSeqRule("InjectLoss", 2, gen.Const(struct{}{}),
		func(u *sut, m *model, _ struct{}) error {
			if m.closed || m.lossInjected {
				return nil
			}
			u.f.mu.Lock()
			u.f.avail = []int{-int(unix.ENODEV)}
			u.f.mu.Unlock()
			m.lossInjected = true
			return nil
		},
	)

	closeAct := stateful.StaticSeqRule("Close", 2, gen.Const(struct{}{}),
		func(u *sut, m *model, _ struct{}) error {
			if err := u.s.Close(); err != nil {
				return fmt.Errorf("Close: %v", err)
			}
			m.closed = true
			return nil
		},
	)

	stateful.Run(t, stateful.Config[*sut, model]{
		Init: func(t *homun.T) (*sut, model) {
			mode := t.Draw("mode", gen.IntRange(0, 2))
			ch := t.Draw("ch", gen.IntRange(1, 2))
			f := &fakePCM{avail: []int{4800}}
			b := newBackend(func() (*alsaLib, error) { return f.lib(), nil })
			b.servers = func() []address { return nil }

			u := &sut{f: f, b: b, lostCh: make(chan error, 4)}
			onLost := func(err error) {
				u.lostN.Add(1)
				u.lostCh <- err
			}
			var s driver.Duplex
			var err error
			switch mode {
			case 0:
				var st driver.Stream
				st, err = b.OpenOutput(context.Background(), driver.OutputConfig{
					Channels: ch,
					Render:   func([]float32) { u.cbN.Add(1) },
					OnLost:   onLost,
				})
				if err == nil {
					s = st.(driver.Duplex)
				}
			case 1:
				var st driver.Stream
				st, err = b.OpenInput(context.Background(), driver.InputConfig{
					Channels: ch,
					Capture:  func(driver.Captured) { u.cbN.Add(1) },
					OnLost:   onLost,
				})
				if err == nil {
					s = st.(driver.Duplex)
				}
			case 2:
				s, err = b.OpenDuplex(context.Background(), driver.DuplexConfig{
					OutputChannels: ch,
					Render:         func([]float32) { u.cbN.Add(1) },
					Capture:        func(driver.Captured) { u.cbN.Add(1) },
					OnLost:         onLost,
				})
			}
			if err != nil {
				panic(err)
			}
			u.s = s
			return u, model{mode: mode}
		},
		CloseSUTErr: func(u *sut) error {
			_ = u.s.Close()
			_ = u.s.Close()
			_ = u.b.Close()
			if u.lostN.Load() > 1 {
				return fmt.Errorf("onLost called %d times", u.lostN.Load())
			}
			u.f.mu.Lock()
			closes := u.f.closes
			u.f.mu.Unlock()
			wantCloses := len(u.s.(*alsaStream).pcms)
			if closes != wantCloses {
				return fmt.Errorf("pcm closes=%d want=%d", closes, wantCloses)
			}
			return nil
		},
		Actions: []stateful.ActionSpec[*sut, model]{startAct, stopAct, latencyAct, injectXrunAct, injectLossAct, closeAct},
		CheckInvariant: func(u *sut, _ model) error {
			if u.lostN.Load() > 1 {
				return fmt.Errorf("onLost called %d times", u.lostN.Load())
			}
			return nil
		},
		MaxSteps: 16,
	}, homun.WithChecks(50))
}
