//go:build linux

package linuxaudio

import (
	"fmt"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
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
