package ggau_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/ggautest"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

func TestHomunFormatAndClip(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		sr := t.Draw("sr", gen.IntRangeEdges(1000, 768000, 1000, 8000, 11025, 44100, 48000, 96000, 768000))
		ch := t.Draw("ch", gen.IntRange(1, 2))
		f := ggau.Format{SampleRate: sr, Channels: ch}
		t.Always("format_valid", f.Valid())

		// Round-trip Frames(Duration(n)) == n across tiny, negative and huge frame counts.
		sr64 := int64(sr)
		n := t.Draw("frames", gen.IntRangeEdges[int64](-(1 << 36), 1<<36, -(1 << 36), -sr64, -1, 0, 1, sr64-1, sr64, sr64+1, 1<<36))
		d := f.Duration(n)
		rt := f.Frames(d)
		t.Always("frames_duration_roundtrip", rt == n, "sr=%d n=%d -> d=%v -> rt=%d", sr, n, d, rt)

		// Extreme durations (including math.MinInt64 and math.MaxInt64) must never panic or stack-overflow.
		_ = f.Frames(time.Duration(math.MinInt64))
		_ = f.Frames(time.Duration(math.MaxInt64))
		t.Always("frames_min_int64_neg", f.Frames(time.Duration(math.MinInt64)) < 0)
		t.Always("frames_max_int64_pos", f.Frames(time.Duration(math.MaxInt64)) > 0)

		// Monotonicity.
		n2 := t.Draw("frames2", gen.IntRange[int64](n, n+int64(sr)*10))
		t.Always("duration_monotonic", f.Duration(n) <= f.Duration(n2))

		// Clip creation with nasty floats and differential ReadFramesAt vs Source.
		clipRate := t.Draw("clipRate", gen.OneOf(8000, 16000, 44100, 48000, 96000))
		inFrames := t.Draw("inFrames", gen.IntRangeEdges(0, 300, 0, 1, 2, 17, 256))
		extra := t.Draw("oddExtra", gen.BoolP(0.2))
		nSamp := inFrames * ch
		if extra && ch == 2 {
			nSamp++
		}
		raw := make([]float32, nSamp)
		for i := range raw {
			raw[i] = float32(math.Sin(float64(i)*0.27)) * 0.7
		}
		if len(raw) > 0 && t.Draw("injectBadFloat", gen.BoolP(0.3)) {
			raw[0] = t.Draw("bad", gen.OneOf(
				float32(math.NaN()),
				float32(math.Inf(1)),
				float32(math.Inf(-1)),
				float32(1e20),
				float32(-1e20),
			))
		}
		c, err := ggau.NewClip(raw, ggau.Format{SampleRate: clipRate, Channels: ch})
		if err != nil {
			t.Fatalf("NewClip: %v", err)
		}
		total := c.Frames()
		t.Always("clip_duration", c.Duration() == c.Format().Duration(int64(total)))

		// Read entire clip via Source and verify finiteness.
		src := c.Source()
		var viaSrc []float32
		buf := make([]float32, 64*ch)
		for {
			k, rerr := src.ReadFrames(t.Context(), buf)
			viaSrc = append(viaSrc, buf[:k*ch]...)
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				t.Fatalf("clip Source ReadFrames: %v", rerr)
			}
		}
		t.Always("clip_src_len", len(viaSrc) == total*ch)
		for i, v := range viaSrc {
			t.Always("clip_finite", !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0), "sample %d = %v", i, v)
		}

		// Differential ReadFramesAt against viaSrc.
		maxDst := (total + 5) * ch
		for range 3 {
			at := t.Draw("at", gen.IntRangeEdges(-5, total+5, -1, 0, total/2, total, total+1))
			dstLen := t.Draw("dstLen", gen.IntRangeEdges(0, maxDst, 0, 1, ch, min(17, maxDst), maxDst))
			dst := make([]float32, dstLen)
			got := c.ReadFramesAt(dst, at)
			if at < 0 || at >= total || dstLen < ch {
				t.Always("read_at_oob_zero", got == 0)
			} else {
				wantFrames := min(dstLen/ch, total-at)
				t.Always("read_at_count", got == wantFrames, "got=%d want=%d", got, wantFrames)
				t.Always("read_at_exact", slices.Equal(dst[:got*ch], viaSrc[at*ch:(at+got)*ch]))
			}
		}

		// Clip.Source with odd-length stereo dst must preserve frame alignment.
		if ch == 2 && total >= 3 {
			src2 := c.Source()
			var gotOdd []float32
			oddBuf := make([]float32, 3) // 1 frame + 1 spare sample
			for {
				k, rerr := src2.ReadFrames(t.Context(), oddBuf)
				gotOdd = append(gotOdd, oddBuf[:k*ch]...)
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					t.Fatalf("odd ReadFrames: %v", rerr)
				}
			}
			t.Always("odd_stereo_src_exact", slices.Equal(gotOdd, viaSrc),
				"len got=%d want=%d", len(gotOdd), len(viaSrc))
		}
	}, homun.WithChecks(150))
}

func TestHomunPlayerBusEngineStateful(t *testing.T) {
	type sut struct {
		w         *ggautest.World
		eng       *ggau.Engine
		bus       *ggau.Bus
		player    *ggau.Player
		clip      *ggau.Clip
		speakers  []string
		stateMu   sync.Mutex
		states    []ggau.PlayerState
		lastSpk   string
	}
	type model struct {
		seekable   bool
		closed     bool
		loop       bool
		muted      bool
		busMuted   bool
		engMuted   bool
		engOut     string
		wantVol    float64
		busVol     float64
		engVol     float64
		hasSpk     bool
		activeSpk  map[string]bool
	}

	hashModel := func(m model) uint64 {
		h := stateful.NewModelHasher()
		h.WriteBool(m.closed)
		h.WriteBool(m.loop)
		h.WriteBool(m.muted)
		h.WriteBool(m.busMuted)
		h.WriteBool(m.engMuted)
		h.WriteString(m.engOut)
		h.WriteInt(len(m.activeSpk))
		return h.Sum64()
	}

	checkSamples := func(s *sut) error {
		for _, id := range s.speakers {
			if spk := s.w.Speaker(id); spk != nil {
				for i, v := range spk.Take() {
					if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) || v < -1 || v > 1 {
						return fmt.Errorf("speaker %q sample %d out of bounds: %v", id, i, v)
					}
				}
			}
		}
		return nil
	}

	playAct := stateful.StaticSeqRule("Play", 6, gen.Const(struct{}{}),
		func(s *sut, m *model, _ struct{}) error {
			s.player.Play()
			return nil
		},
	)

	pauseAct := stateful.StaticSeqRule("Pause", 4, gen.Const(struct{}{}),
		func(s *sut, m *model, _ struct{}) error {
			s.player.Pause()
			return nil
		},
	)

	seekAct := stateful.StaticSeqRule("Seek", 5,
		gen.Duration(-100*ms, 2*time.Second),
		func(s *sut, m *model, d time.Duration) error {
			err := s.player.Seek(d)
			switch {
			case m.closed:
				if !errors.Is(err, ggau.ErrClosed) {
					return fmt.Errorf("Seek after Close: got %v, want ErrClosed", err)
				}
			case !m.seekable:
				if !errors.Is(err, ggau.ErrNotSeekable) {
					return fmt.Errorf("Seek on non-seekable: got %v, want ErrNotSeekable", err)
				}
			default:
				if err != nil {
					return fmt.Errorf("Seek(%v) unexpected error: %v", d, err)
				}
			}
			return nil
		},
	)

	volGen := gen.OneOfGen(
		gen.FloatRange(0.0, 2.0),
		gen.OneOf(math.NaN(), math.Inf(1), math.Inf(-1), -1.0, 0.0, 1.0, 1e9),
	)

	playerVolAct := stateful.StaticSeqRule("PlayerVolume", 4,
		gen.Pair(volGen, gen.Duration(0, 200*ms)),
		func(s *sut, m *model, a gen.Tuple2[float64, time.Duration]) error {
			if a.Second == 0 {
				s.player.SetVolume(a.First)
			} else {
				s.player.FadeTo(a.First, a.Second)
			}
			return nil
		},
	)

	playerMuteAct := stateful.StaticSeqRule("PlayerMute", 4, gen.Bool(),
		func(s *sut, m *model, muted bool) error {
			s.player.SetMuted(muted)
			m.muted = muted
			return nil
		},
	)

	playerLoopAct := stateful.StaticSeqRule("PlayerLoop", 4, gen.Bool(),
		func(s *sut, m *model, on bool) error {
			s.player.SetLoop(on)
			m.loop = on
			return nil
		},
	)

	busCtrlAct := stateful.StaticSeqRule("BusControl", 3,
		gen.Pair(gen.Bool(), volGen),
		func(s *sut, m *model, a gen.Tuple2[bool, float64]) error {
			if a.First {
				s.bus.SetMuted(!m.busMuted)
				m.busMuted = !m.busMuted
			} else {
				s.bus.FadeTo(a.Second, 20*ms)
			}
			return nil
		},
	)

	engCtrlAct := stateful.StaticSeqRule("EngineControl", 3,
		gen.Pair(gen.Bool(), volGen),
		func(s *sut, m *model, a gen.Tuple2[bool, float64]) error {
			if a.First {
				s.eng.SetMuted(!m.engMuted)
				m.engMuted = !m.engMuted
			} else {
				s.eng.FadeTo(a.Second, 20*ms)
			}
			return nil
		},
	)

	oneShotAct := stateful.StaticSeqRule("PlayOneShot", 3, gen.BoolP(0.2),
		func(s *sut, m *model, useNil bool) error {
			if useNil {
				s.eng.Play(nil)
			} else {
				s.eng.Play(s.clip, ggau.OnBus(s.bus), ggau.WithVolume(0.4))
			}
			return nil
		},
	)

	advanceAct := stateful.StaticSeqRule("Advance", 8,
		gen.IntRangeEdges(1, 2400, 1, 10, 240, 480, 960, 2400),
		func(s *sut, m *model, frames int) error {
			s.w.AdvanceFrames(frames)
			return checkSamples(s)
		},
	)

	switchOutAct := stateful.StaticSeqRule("SwitchOutput", 3, gen.IntRange(0, 2),
		func(s *sut, m *model, idx int) error {
			targets := []string{"", "speaker", "usb"}
			id := targets[idx]
			s.eng.SetOutput(id)
			m.engOut = id
			if s.eng.Output() != id {
				return fmt.Errorf("Output()=%q, want %q", s.eng.Output(), id)
			}
			return nil
		},
	)

	deviceChurnAct := stateful.StaticSeqRule("DeviceChurn", 3, gen.IntRange(0, 4),
		func(s *sut, m *model, op int) error {
			switch op {
			case 0:
				s.w.SetDefault("usb")
			case 1:
				s.w.SetDefault("speaker")
			case 2:
				s.w.Break("usb", errBroken)
			case 3:
				if m.activeSpk["usb"] {
					s.w.Remove("usb")
					m.activeSpk["usb"] = false
				} else {
					s.w.AddSpeaker("usb")
					m.activeSpk["usb"] = true
				}
			case 4:
				if m.activeSpk["speaker"] && m.activeSpk["usb"] {
					s.w.Remove("speaker")
					m.activeSpk["speaker"] = false
				} else if !m.activeSpk["speaker"] {
					s.w.AddSpeaker("speaker")
					m.activeSpk["speaker"] = true
				}
			}
			return nil
		},
	)

	closePlayerAct := stateful.StaticSeqRule("ClosePlayer", 1, gen.Const(struct{}{}),
		func(s *sut, m *model, _ struct{}) error {
			if err := s.player.Close(); err != nil {
				return fmt.Errorf("Close: %v", err)
			}
			m.closed = true
			return nil
		},
	)

	stateful.Run(t, stateful.Config[*sut, model]{
		Init: func(t *homun.T) (*sut, model) {
			w := ggautest.NewWorld()
			w.AddSpeaker("usb")
			eng := w.Engine(ggau.Config{})
			bus := ggau.NewBus("music")

			srcRate := t.Draw("srcRate", gen.OneOf(44100, 48000))
			srcCh := t.Draw("srcCh", gen.IntRange(1, 2))
			srcFrames := t.Draw("srcFrames", gen.IntRangeEdges(200, 4000, 200, 480, 1000, 4000))
			seekableSrc := t.Draw("seekable", gen.BoolP(0.75))
			initLoop := t.Draw("initLoop", gen.BoolP(0.35))
			initMuted := t.Draw("initMuted", gen.BoolP(0.25))

			samples := make([]float32, srcFrames*srcCh)
			for i := range samples {
				samples[i] = float32(math.Sin(float64(i)*0.15)) * 0.4
			}
			c, err := ggau.NewClip(samples, ggau.Format{SampleRate: srcRate, Channels: srcCh})
			if err != nil {
				t.Fatalf("NewClip: %v", err)
			}
			var src ggau.Source
			if seekableSrc {
				src = c.Source()
			} else {
				// Non-seekable wrapper over a copy of samples at srcRate.
				pos := 0
				src = &source{
					f: ggau.Format{SampleRate: srcRate, Channels: srcCh},
					read: func(_ context.Context, dst []float32) (int, error) {
						n := copy(dst, samples[pos:])
						pos += n
						if pos == len(samples) {
							return n / srcCh, io.EOF
						}
						return n / srcCh, nil
					},
				}
			}

			s := &sut{
				w:        w,
				eng:      eng,
				bus:      bus,
				clip:     c,
				speakers: []string{"speaker", "usb"},
			}
			s.player = eng.NewPlayer(src,
				ggau.OnBus(bus),
				ggau.WithLoop(initLoop),
				ggau.WithMuted(initMuted),
				ggau.OnState(func(st ggau.PlayerState) {
					s.stateMu.Lock()
					s.states = append(s.states, st)
					s.stateMu.Unlock()
				}),
			)
			return s, model{
				seekable:  seekableSrc,
				loop:      initLoop,
				muted:     initMuted,
				activeSpk: map[string]bool{"speaker": true, "usb": true},
			}
		},
		CloseSUTErr: func(s *sut) error {
			err := s.eng.Close()
			if err != nil {
				return err
			}
			// Verify no consecutive duplicate states were emitted to OnState.
			s.stateMu.Lock()
			states := slices.Clone(s.states)
			s.stateMu.Unlock()
			for i := 1; i < len(states); i++ {
				if states[i] == states[i-1] {
					return fmt.Errorf("duplicate consecutive OnState: %v", states)
				}
			}
			return nil
		},
		Actions: []stateful.ActionSpec[*sut, model]{
			playAct, pauseAct, seekAct, playerVolAct, playerMuteAct, playerLoopAct,
			busCtrlAct, engCtrlAct, oneShotAct, advanceAct, switchOutAct, deviceChurnAct, closePlayerAct,
		},
		HashModel: hashModel,
		MaxSteps:  45,
		CheckInvariant: func(s *sut, m model) error {
			// Check Done before State so an async link tick transitioning
			// Playing -> Ended between the two reads never looks inconsistent.
			done := isDone(s.player.Done())
			st := s.player.State()
			if m.closed && st != ggau.Closed {
				return fmt.Errorf("closed player has state %v", st)
			}
			if done && st != ggau.Ended && st != ggau.Closed {
				return fmt.Errorf("Done() is closed but state=%v", st)
			}
			if (st == ggau.Ended || st == ggau.Closed) && !isDone(s.player.Done()) {
				return fmt.Errorf("state=%v but Done() is open", st)
			}
			if pos := s.player.Position(); pos < 0 {
				return fmt.Errorf("negative Position: %v", pos)
			}
			for name, v := range map[string]float64{
				"player": s.player.Volume(),
				"bus":    s.bus.Volume(),
				"engine": s.eng.Volume(),
			} {
				if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
					return fmt.Errorf("invalid %s Volume: %v", name, v)
				}
			}
			if s.player.Muted() != m.muted || s.bus.Muted() != m.busMuted || s.eng.Muted() != m.engMuted {
				return fmt.Errorf("mute mismatch: p=%v/%v b=%v/%v e=%v/%v",
					s.player.Muted(), m.muted, s.bus.Muted(), m.busMuted, s.eng.Muted(), m.engMuted)
			}
			if s.player.Loop() != m.loop {
				return fmt.Errorf("loop mismatch: %v != %v", s.player.Loop(), m.loop)
			}
			for name, l := range map[string]ggau.Level{"engine": s.eng.Level(), "bus": s.bus.Level()} {
				for c := range 2 {
					pk, rms := l.Peak[c], l.RMS[c]
					if math.IsNaN(float64(pk)) || math.IsNaN(float64(rms)) || pk < 0 || rms < 0 || rms > pk+1e-3 {
						return fmt.Errorf("invalid %s level ch %d: peak=%v rms=%v", name, c, pk, rms)
					}
				}
			}
			return nil
		},
	}, homun.WithChecks(80))
}

func TestHomunSessionRecorderStateful(t *testing.T) {
	type recEntry struct {
		rec   *ggau.Recorder
		sinks []*sink
	}
	type sut struct {
		w        *ggautest.World
		eng      *ggau.Engine
		call     *ggau.Session
		recs     []*recEntry
		allSinks []*sink
		clip     *ggau.Clip
	}
	type model struct {
		hasCall    bool
		muted      bool
		activeRecs int
		mics       int
		spks       int
	}

	hashModel := func(m model) uint64 {
		h := stateful.NewModelHasher()
		h.WriteBool(m.hasCall)
		h.WriteBool(m.muted)
		h.WriteInt(m.activeRecs)
		return h.Sum64()
	}

	openSession := stateful.StaticSeqRule("OpenSession", 4,
		gen.Pair(gen.OneOf(ggau.EchoPreferred, ggau.EchoOff), gen.OneOf("", "usb-mic")),
		func(s *sut, m *model, a gen.Tuple2[ggau.EchoMode, string]) error {
			if s.call != nil {
				return nil
			}
			call, err := s.eng.OpenSession(ctx, ggau.SessionConfig{
				Echo:      a.First,
				Input:     a.Second,
				KeepProcs: true,
			})
			if err != nil {
				// Acceptable if device was removed earlier.
				return nil
			}
			s.call = call
			m.hasCall = true
			m.muted = false
			return nil
		},
	)

	sessionRecord := stateful.StaticSeqRule("SessionRecord", 5, gen.IntRange(0, 2),
		func(s *sut, m *model, mode int) error {
			if s.call == nil || len(s.recs) >= 6 {
				return nil
			}
			var target ggau.Sink
			var sinks []*sink
			switch mode {
			case 0:
				s1 := &sink{}
				target = s1
				sinks = []*sink{s1}
			case 1:
				s1, s2 := &sink{}, &sink{}
				target = ggau.Tee(s1, s2)
				sinks = []*sink{s1, s2}
			case 2: // Tee where one sink fails on second write: both sinks must still close once.
				n := 0
				s1 := &sink{before: func(ggau.Block) error {
					n++
					if n >= 2 {
						return errBroken
					}
					return nil
				}}
				s2 := &sink{}
				target = ggau.Tee(s1, s2)
				sinks = []*sink{s1, s2}
			}
			s.allSinks = append(s.allSinks, sinks...)
			r, err := s.call.Record(ctx, target)
			if err != nil {
				// Sink MUST be closed even when Record fails.
				for _, sk := range sinks {
					if sk.closed() != 1 {
						return fmt.Errorf("failed Session.Record left sink closed=%d", sk.closed())
					}
				}
				return nil
			}
			s.recs = append(s.recs, &recEntry{rec: r, sinks: sinks})
			m.activeRecs++
			return nil
		},
	)

	engineRecord := stateful.StaticSeqRule("EngineRecord", 4,
		gen.Pair(gen.OneOf(16000, 44100, 48000), gen.IntRange(1, 2)),
		func(s *sut, m *model, a gen.Tuple2[int, int]) error {
			if len(s.recs) >= 6 {
				return nil
			}
			sk := &sink{}
			s.allSinks = append(s.allSinks, sk)
			r, err := s.eng.Record(ctx, sk, ggau.RecordConfig{
				Format: ggau.Format{SampleRate: a.First, Channels: a.Second},
			})
			if err != nil {
				if sk.closed() != 1 {
					return fmt.Errorf("failed Engine.Record left sink closed=%d", sk.closed())
				}
				return nil
			}
			s.recs = append(s.recs, &recEntry{rec: r, sinks: []*sink{sk}})
			m.activeRecs++
			return nil
		},
	)

	sessionMute := stateful.StaticSeqRule("SessionMute", 4, gen.Bool(),
		func(s *sut, m *model, muted bool) error {
			if s.call == nil {
				return nil
			}
			s.call.SetMuted(muted)
			m.muted = muted
			if s.call.Muted() != muted {
				return fmt.Errorf("Session.Muted()=%v, want %v", s.call.Muted(), muted)
			}
			return nil
		},
	)

	sessionSwitch := stateful.StaticSeqRule("SessionSwitchDevices", 4,
		gen.Pair(gen.OneOf("", "microphone", "usb-mic"), gen.OneOf("", "speaker", "usb-spk")),
		func(s *sut, m *model, a gen.Tuple2[string, string]) error {
			if s.call == nil {
				return nil
			}
			s.call.SetDevices(a.First, a.Second)
			if !isDone(s.call.Done()) {
				if s.call.Input() != a.First || s.call.Output() != a.Second {
					return fmt.Errorf("devices=(%q,%q) want (%q,%q)", s.call.Input(), s.call.Output(), a.First, a.Second)
				}
			}
			return nil
		},
	)

	sessionPlay := stateful.StaticSeqRule("SessionPlay", 3, gen.Const(struct{}{}),
		func(s *sut, m *model, _ struct{}) error {
			if s.call == nil {
				return nil
			}
			p := s.call.NewPlayer(s.clip.Source())
			p.Play()
			return nil
		},
	)

	feedAndAdvance := stateful.StaticSeqRule("FeedAndAdvance", 8,
		gen.Pair(gen.IntRangeEdges(1, 1440, 1, 240, 480, 960), gen.IntRangeEdges(0, 200, 0, 0, 0, 50, 200)),
		func(s *sut, m *model, a gen.Tuple2[int, int]) error {
			n, lose := a.First, a.Second
			in := constant(0.3, n)
			if mic := s.w.Microphone(""); mic != nil {
				mic.Feed(in)
				if lose > 0 {
					mic.Lose(lose)
				}
			}
			if mic := s.w.Microphone("usb-mic"); mic != nil {
				mic.Feed(in)
			}
			s.w.AdvanceFrames(n)
			for _, id := range []string{"speaker", "usb-spk"} {
				if spk := s.w.Speaker(id); spk != nil {
					for i, v := range spk.Take() {
						if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) || v < -1 || v > 1 {
							return fmt.Errorf("speaker %q sample %d invalid: %v", id, i, v)
						}
					}
				}
			}
			return nil
		},
	)

	stopOrCloseRec := stateful.StaticSeqRule("EndRecorder", 4,
		gen.Pair(gen.IntRange(0, 5), gen.Bool()),
		func(s *sut, m *model, a gen.Tuple2[int, bool]) error {
			if len(s.recs) == 0 {
				return nil
			}
			idx := a.First % len(s.recs)
			e := s.recs[idx]
			s.recs = slices.Delete(s.recs, idx, idx+1)
			m.activeRecs = len(s.recs)
			if a.Second {
				stats, stopErr := e.rec.Stop()
				if !isDone(e.rec.Done()) {
					return fmt.Errorf("Stop returned before Done closed")
				}
				for _, sk := range e.sinks {
					if sk.closed() != 1 {
						return fmt.Errorf("after Stop sink closed=%d", sk.closed())
					}
					if err := verifySinkTimeline(sk); err != nil {
						return err
					}
					_, frames := sinkTimelineFrames(sk)
					if stopErr == nil && stats.Frames < frames {
						return fmt.Errorf("stats.Frames=%d < sink frames=%d (err=nil)", stats.Frames, frames)
					}
				}
			} else {
				_ = e.rec.Close()
				for _, sk := range e.sinks {
					if sk.closed() != 1 {
						return fmt.Errorf("after Close sink closed=%d", sk.closed())
					}
				}
			}
			return nil
		},
	)

	churnWorld := stateful.StaticSeqRule("WorldChurn", 2, gen.IntRange(0, 3),
		func(s *sut, m *model, op int) error {
			switch op {
			case 0:
				s.w.SetDefault("usb-mic")
			case 1:
				s.w.SetDefault("microphone")
			case 2:
				s.w.SetDefault("usb-spk")
			case 3:
				s.w.SetEcho(ggau.EchoUnavailable)
			}
			return nil
		},
	)

	closeSession := stateful.StaticSeqRule("CloseSession", 2, gen.Const(struct{}{}),
		func(s *sut, m *model, _ struct{}) error {
			if s.call == nil {
				return nil
			}
			if err := s.call.Close(); err != nil {
				return err
			}
			if !isDone(s.call.Done()) {
				return fmt.Errorf("Session.Close returned before Done closed")
			}
			s.call = nil
			m.hasCall = false
			return nil
		},
	)

	stateful.Run(t, stateful.Config[*sut, model]{
		Init: func(t *homun.T) (*sut, model) {
			w := ggautest.NewWorld()
			w.AddMicrophone("usb-mic")
			w.AddSpeaker("usb-spk")
			eng := w.Engine(ggau.Config{})
			c, err := ggau.NewClip(constant(0.25, 1920), mono)
			if err != nil {
				t.Fatalf("NewClip: %v", err)
			}
			return &sut{w: w, eng: eng, clip: c}, model{mics: 2, spks: 2}
		},
		CloseSUTErr: func(s *sut) error {
			if err := s.eng.Close(); err != nil {
				return err
			}
			for i, sk := range s.allSinks {
				if sk.closed() != 1 {
					return fmt.Errorf("sink %d closed %d times after Engine.Close, want 1", i, sk.closed())
				}
				if err := verifySinkTimeline(sk); err != nil {
					return fmt.Errorf("sink %d: %w", i, err)
				}
			}
			return nil
		},
		Actions: []stateful.ActionSpec[*sut, model]{
			openSession, sessionRecord, engineRecord, sessionMute,
			sessionSwitch, sessionPlay, feedAndAdvance, stopOrCloseRec, churnWorld, closeSession,
		},
		HashModel: hashModel,
		MaxSteps:  35,
		CheckInvariant: func(s *sut, m model) error {
			for _, e := range s.recs {
				if isDone(e.rec.Done()) {
					for _, sk := range e.sinks {
						if sk.closed() != 1 {
							return fmt.Errorf("done recorder has sink closed=%d", sk.closed())
						}
					}
				}
			}
			if s.call != nil {
				for name, l := range map[string]ggau.Level{"in": s.call.InputLevel(), "out": s.call.OutputLevel()} {
					for c := range 2 {
						if math.IsNaN(float64(l.Peak[c])) || l.Peak[c] < 0 || math.IsNaN(float64(l.RMS[c])) || l.RMS[c] < 0 {
							return fmt.Errorf("bad session %s level: %+v", name, l)
						}
					}
				}
			}
			return nil
		},
	}, homun.WithChecks(60))
}

func verifySinkTimeline(s *sink) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.format.Channels == 0 {
		return nil
	}
	var frames int64
	lastEpoch := -1
	for i, b := range s.blocks {
		if b.Epoch < lastEpoch {
			return fmt.Errorf("block %d epoch went backwards: %d < %d", i, b.Epoch, lastEpoch)
		}
		lastEpoch = b.Epoch
		if b.Frame != frames+b.Gap {
			return fmt.Errorf("block %d frame=%d gap=%d, prev end=%d", i, b.Frame, b.Gap, frames)
		}
		for j, v := range b.Samples {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				return fmt.Errorf("block %d sample %d non-finite: %v", i, j, v)
			}
		}
		frames = b.Frame + int64(len(b.Samples)/s.format.Channels)
	}
	return nil
}

func sinkTimelineFrames(s *sink) (gaps int, frames int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.format.Channels == 0 {
		return 0, 0
	}
	for _, b := range s.blocks {
		if b.Gap > 0 {
			gaps++
		}
		frames = b.Frame + int64(len(b.Samples)/s.format.Channels)
	}
	return gaps, frames
}

// TestHomunAsyncEngineSyncTest exercises AsyncEngine, typed On[E] subscribers,
// Player OnState, looping, seeking, and device churn inside a deterministic
// testing/synctest bubble.
func TestHomunAsyncEngineSyncTest(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		nSteps := t.Draw("nSteps", gen.IntRange(2, 10))
		actions := t.Draw("actions", gen.SliceOf(gen.IntRange(0, 6), nSteps, nSteps))

		homun.SyncTest(t, func(t *homun.T) {
			w := ggautest.NewWorld()
			w.AddSpeaker("usb")
			eng := w.AsyncEngine(ggau.Config{})

			var mu sync.Mutex
			var states []ggau.PlayerState
			var events int
			cancelDev := ggau.On(eng, func(ggau.DevicesChanged) {
				mu.Lock()
				events++
				mu.Unlock()
			})
			cancelReopen := ggau.On(eng, func(ggau.StreamReopened) {
				mu.Lock()
				events++
				mu.Unlock()
			})

			c, err := ggau.NewClip(constant(0.3, rate/4), mono)
			if err != nil {
				t.Fatalf("NewClip: %v", err)
			}
			p := eng.NewPlayer(c.Source(),
				ggau.WithLoop(true),
				ggau.OnState(func(st ggau.PlayerState) {
					mu.Lock()
					states = append(states, st)
					mu.Unlock()
				}),
			)

			for _, a := range actions {
				switch a {
				case 0:
					p.Play()
				case 1:
					p.Pause()
				case 2:
					_ = p.Seek(50 * ms)
				case 3:
					p.SetLoop(!p.Loop())
				case 4:
					p.SetMuted(!p.Muted())
				case 5:
					w.SetDefault("usb")
				case 6:
					w.SetDefault("speaker")
				}
				w.Run(40 * ms)
				homun.Settle()
			}

			cancelDev()
			cancelReopen()
			_ = p.Close()
			_ = eng.Close()
			homun.Settle()

			mu.Lock()
			gotStates := slices.Clone(states)
			mu.Unlock()
			for i := 1; i < len(gotStates); i++ {
				t.Always("no_dup_state", gotStates[i] != gotStates[i-1], "states=%v", gotStates)
			}
			t.Always("final_closed", p.State() == ggau.Closed && isDone(p.Done()))
		})
	}, homun.WithChecks(40))
}

type lyingSource struct {
	f          ggau.Format
	samples    []float32
	pos        int
	claimSize  int64
	claimKnown bool
	emptyEvery int
	reads      int
	eofWithData bool
}

func (s *lyingSource) Format() ggau.Format { return s.f }
func (s *lyingSource) Frames() (int64, bool) { return s.claimSize, s.claimKnown }
func (s *lyingSource) ReadFrames(_ context.Context, dst []float32) (int, error) {
	s.reads++
	if s.emptyEvery > 0 && s.reads%s.emptyEvery == 0 {
		return 0, nil
	}
	ch := s.f.Channels
	left := len(s.samples) - s.pos
	if left == 0 {
		return 0, io.EOF
	}
	want := min(len(dst)/ch*ch, left)
	// Return tiny or full chunks.
	n := copy(dst[:want], s.samples[s.pos:s.pos+want])
	s.pos += n
	if s.pos == len(s.samples) && s.eofWithData {
		return n / ch, io.EOF
	}
	return n / ch, nil
}

func TestHomunDecodeEdgeCases(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		sr := t.Draw("sr", gen.OneOf(1000, 8000, 11025, 44100, 48000, 96000, 192000))
		ch := t.Draw("ch", gen.IntRange(1, 2))
		nFrames := t.Draw("nFrames", gen.IntRangeEdges(0, 400, 0, 1, 2, 17, 256))
		claimKnown := t.Draw("claimKnown", gen.Bool())
		claimSize := t.Draw("claimSize", gen.OneOf[int64](-1, 0, 1, 10, 1<<40, math.MaxInt64/2, math.MaxInt64))
		eofWithData := t.Draw("eofWithData", gen.Bool())
		emptyEvery := t.Draw("emptyEvery", gen.OneOf(0, 2, 3))

		in := make([]float32, nFrames*ch)
		for i := range in {
			in[i] = float32(math.Sin(float64(i)*0.21)) * 0.5
		}
		src := &lyingSource{
			f:           ggau.Format{SampleRate: sr, Channels: ch},
			samples:     in,
			claimSize:   claimSize,
			claimKnown:  claimKnown,
			emptyEvery:  emptyEvery,
			eofWithData: eofWithData,
		}
		c, err := ggau.Decode(t.Context(), src)
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		wantFrames := (nFrames*48000 + sr - 1) / sr
		t.Always("decoded_frames", c.Frames() == wantFrames, "sr=%d in=%d got=%d want=%d", sr, nFrames, c.Frames(), wantFrames)
		t.Always("decoded_format", c.Format() == ggau.Format{SampleRate: 48000, Channels: ch})
	}, homun.WithChecks(100))
}

func TestHomunLoopingResampledShort(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		sr := t.Draw("sr", gen.OneOf(16000, 44100, 48000))
		ch := t.Draw("ch", gen.IntRange(1, 2))
		nFrames := t.Draw("nFrames", gen.IntRangeEdges(1, 600, 1, 2, 7, 32, 240, 480))
		block := t.Draw("block", gen.OneOf(64, 240, 480, 960))

		in := make([]float32, nFrames*ch)
		for i := range in {
			in[i] = float32(i+1) / float32(len(in)+1) * 0.5
		}
		srcPos := 0
		base := &source{
			f: ggau.Format{SampleRate: sr, Channels: ch},
			read: func(_ context.Context, dst []float32) (int, error) {
				n := copy(dst, in[srcPos:])
				srcPos += n
				if srcPos == len(in) {
					return n / ch, io.EOF
				}
				return n / ch, nil
			},
			seek: func(frame int64) error {
				srcPos = int(min(max(frame, 0), int64(nFrames))) * ch
				return nil
			},
		}

		w := ggautest.NewWorld()
		w.SetBlocks(block)
		eng := w.Engine(ggau.Config{})
		defer eng.Close()

		p := eng.NewPlayer(seekable{base}, ggau.WithLoop(true))
		defer p.Close()
		p.Play()

		// Advance across multiple loop iterations, then toggle loop off and ensure clean finish.
		w.AdvanceFrames(2400)
		heard := w.Speaker("").Take()
		for i, v := range heard {
			t.Always("loop_sample_valid", !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0) && v >= -1 && v <= 1, "sample %d = %v", i, v)
		}
		t.Always("still_playing", p.State() == ggau.Playing)
		t.Always("pos_non_neg", p.Position() >= 0)

		p.SetLoop(false)
		w.AdvanceFrames(4800)
		<-p.Done()
		t.Always("ended_cleanly", p.Err() == nil && p.State() == ggau.Ended, "state=%v err=%v", p.State(), p.Err())
	}, homun.WithChecks(60))
}

func TestHomunConcurrentEngineStress(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		ops := t.Draw("ops", gen.SliceOf(gen.IntRange(0, 11), 10, 40))

		w := ggautest.NewWorld()
		w.AddSpeaker("usb")
		w.AddMicrophone("usb-mic")
		eng := w.AsyncEngine(ggau.Config{})
		bus := ggau.NewBus("mix")
		c, err := ggau.NewClip(constant(0.2, rate/2), mono)
		if err != nil {
			t.Fatalf("NewClip: %v", err)
		}
		p := eng.NewPlayer(c.Source(), ggau.OnBus(bus), ggau.WithLoop(true))
		call, err := eng.OpenSession(t.Context(), ggau.SessionConfig{KeepProcs: true})
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		sk := &sink{}
		rec, err := call.Record(t.Context(), sk)
		if err != nil {
			t.Fatalf("Session.Record: %v", err)
		}

		cancelOn := ggau.On(eng, func(ggau.DevicesChanged) { _ = eng.Level() })

		var wg sync.WaitGroup
		wg.Go(func() {
			for range 12 {
				w.Microphone("").Feed(constant(0.1, 480))
				w.AdvanceFrames(480)
			}
		})
		wg.Go(func() {
			for _, op := range ops {
				switch op {
				case 0:
					p.Play()
				case 1:
					p.Pause()
				case 2:
					_ = p.Seek(50 * ms)
				case 3:
					p.SetLoop(!p.Loop())
				case 4:
					p.SetMuted(!p.Muted())
				case 5:
					p.SetVolume(0.7)
				case 6:
					bus.SetMuted(!bus.Muted())
				case 7:
					eng.SetMuted(!eng.Muted())
				case 8:
					eng.SetOutput("usb")
				case 9:
					call.SetMuted(!call.Muted())
				case 10:
					call.SetDevices("usb-mic", "usb")
				case 11:
					_, _ = eng.Devices(t.Context(), ggau.Output)
				}
			}
		})
		wg.Go(func() {
			for range 20 {
				_ = p.Position()
				_ = p.State()
				_ = eng.Level()
				_ = bus.Level()
				_ = call.InputLevel()
				_ = call.OutputLevel()
				_ = call.Stats()
				_ = rec.Stats()
				_ = rec.Level()
			}
		})
		wg.Wait()

		cancelOn()
		_, _ = rec.Stop()
		_ = call.Close()
		_ = p.Close()
		_ = eng.Close()

		t.Always("sink_closed_once", sk.closed() == 1, "closed=%d", sk.closed())
		t.Always("sink_timeline_valid", verifySinkTimeline(sk) == nil)
	}, homun.WithChecks(30))
}

type homunLiveSource struct {
	f     ggau.Format
	ahead time.Duration
	val   float32
}

func (l *homunLiveSource) Format() ggau.Format           { return l.f }
func (l *homunLiveSource) MaxReadAhead() time.Duration   { return l.ahead }
func (l *homunLiveSource) ReadFrames(_ context.Context, dst []float32) (int, error) {
	for i := range dst {
		dst[i] = l.val
	}
	return len(dst) / l.f.Channels, nil
}

func TestHomunEdgeSafetyGuards(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		w := ggautest.NewWorld()
		block := t.Draw("block", gen.OneOf(240, 480, 2048, 4800))
		w.SetBlocks(block)
		eng := w.Engine(ggau.Config{})
		defer eng.Close()

		// Out-of-range DeviceKind must return an error, never panic.
		badKind := ggau.DeviceKind(t.Draw("badKind", gen.OneOf(-10, -1, 2, 3, 99)))
		_, derr := eng.Devices(t.Context(), badKind)
		t.Always("bad_device_kind_err", derr != nil)

		// Extreme FadeTo durations (including math.MinInt64) must never panic.
		extDur := time.Duration(t.Draw("extDur", gen.OneOf[int64](math.MinInt64, -1, 0, math.MaxInt64)))
		eng.FadeTo(0.5, extDur)
		bus := ggau.NewBus("ext")
		bus.FadeTo(0.5, extDur)

		// Live source with huge or tiny MaxReadAhead and large hardware callback block must not OOM, drop, or deadlock.
		sr := t.Draw("sr", gen.OneOf(8000, 48000))
		ahead := t.Draw("ahead", gen.OneOf(
			time.Duration(math.MinInt64),
			time.Duration(0),
			5*time.Millisecond,
			20*time.Millisecond,
			24*time.Hour,
			time.Duration(math.MaxInt64),
		))
		ls := &homunLiveSource{f: ggau.Format{SampleRate: sr, Channels: 1}, ahead: ahead, val: 0.25}
		p := eng.NewPlayer(ls, ggau.OnBus(bus))
		defer p.Close()
		p.FadeTo(0.5, extDur)
		p.Play()
		w.AdvanceFrames(block * 2)
		heard := w.Speaker("").Take()
		t.Always("live_heard_len", len(heard) == block*2*2)
		for i, v := range heard {
			t.Always("live_sample_valid", !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0) && v >= -1 && v <= 1, "sample %d = %v", i, v)
		}
	}, homun.WithChecks(60))
}
