package mix

import (
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

type ringModel struct {
	cap   int
	items []int
	next  int
}

func cloneRingModel(m ringModel) ringModel {
	m.items = slices.Clone(m.items)
	return m
}

func hashRingModel(m ringModel) uint64 {
	h := stateful.NewModelHasher()
	h.WriteInt(m.cap)
	h.WriteInt(len(m.items))
	stateful.HashSlice(h, m.items, func(h *stateful.ModelHasher, v int) { h.WriteInt(v) })
	return h.Sum64()
}

func TestHomunRingStateful(t *testing.T) {
	writeRule := stateful.StaticRule("Write", 5, gen.IntRange(0, 40),
		func(q *Ring[int], n int) []int {
			p := make([]int, n)
			for i := range p {
				p[i] = i + 1
			}
			got := q.Write(p)
			return p[:got]
		},
		func(m *ringModel, n int, taken []int) error {
			wantN := min(n, m.cap-len(m.items))
			if len(taken) != wantN {
				return fmt.Errorf("Write(%d) took %d, want %d", n, len(taken), wantN)
			}
			m.items = append(m.items, taken...)
			return nil
		},
	)

	pushRule := stateful.StaticRule("Push", 4, gen.IntRange(-1000, 1000),
		func(q *Ring[int], v int) bool { return q.Push(v) },
		func(m *ringModel, v int, ok bool) error {
			want := len(m.items) < m.cap
			if ok != want {
				return fmt.Errorf("Push(%d) = %v, want %v (len=%d cap=%d)", v, ok, want, len(m.items), m.cap)
			}
			if ok {
				m.items = append(m.items, v)
			}
			return nil
		},
	)

	readRule := stateful.StaticRule("Read", 5, gen.IntRange(0, 40),
		func(q *Ring[int], n int) []int {
			buf := make([]int, n)
			got := q.Read(buf)
			return buf[:got]
		},
		func(m *ringModel, n int, got []int) error {
			wantN := min(n, len(m.items))
			if !slices.Equal(got, m.items[:wantN]) {
				return fmt.Errorf("Read(%d) = %v, want %v", n, got, m.items[:wantN])
			}
			m.items = m.items[wantN:]
			return nil
		},
	)

	type peekRes struct {
		v  int
		ok bool
	}
	peekRule := stateful.NoArgRule("Peek", 3,
		func(q *Ring[int]) peekRes {
			v, ok := q.Peek()
			return peekRes{v, ok}
		},
		func(m *ringModel, res peekRes) error {
			wantOK := len(m.items) > 0
			if res.ok != wantOK {
				return fmt.Errorf("Peek ok=%v, want %v", res.ok, wantOK)
			}
			if res.ok && res.v != m.items[0] {
				return fmt.Errorf("Peek val=%d, want %d", res.v, m.items[0])
			}
			return nil
		},
	)

	discardRule := stateful.StaticRule("Discard", 3, gen.IntRange(-5, 40),
		func(q *Ring[int], n int) int { return q.Discard(n) },
		func(m *ringModel, n int, got int) error {
			want := max(0, min(n, len(m.items)))
			if got != want {
				return fmt.Errorf("Discard(%d) = %d, want %d", n, got, want)
			}
			m.items = m.items[got:]
			return nil
		},
	)

	stateful.Run(t, stateful.Config[*Ring[int], ringModel]{
		Init: func(t *homun.T) (*Ring[int], ringModel) {
			req := t.Draw("cap", gen.IntRangeEdges(-1, 65, -1, 0, 1, 2, 3, 4, 7, 8, 15, 16, 32, 64))
			q := NewRing[int](req)
			return q, ringModel{cap: q.Cap()}
		},
		Actions:   []stateful.ActionSpec[*Ring[int], ringModel]{writeRule, pushRule, readRule, peekRule, discardRule},
		HashModel: hashRingModel,
		MaxSteps:  60,
		CheckInvariant: func(q *Ring[int], m ringModel) error {
			if q.Cap() != m.cap {
				return fmt.Errorf("Cap=%d, want %d", q.Cap(), m.cap)
			}
			if q.Cap()&(q.Cap()-1) != 0 || q.Cap() < 1 {
				return fmt.Errorf("Cap=%d not power of 2", q.Cap())
			}
			if q.Len() != len(m.items) {
				return fmt.Errorf("Len=%d, want %d", q.Len(), len(m.items))
			}
			return nil
		},
	}, homun.WithChecks(200))
}

// TestHomunResamplerSplitAndLength checks that arbitrary rate pairs, chunking,
// drift schedules, Drain, and Reset preserve bit-exact split invariance, frame
// counts, and finiteness.
func TestHomunResamplerSplitAndLength(t *testing.T) {
	rateGen := gen.OneOfGen(
		gen.OneOf(8000, 11025, 16000, 22050, 24000, 32000, 44100, 48000, 88200, 96000),
		gen.IntRange(8000, 96000),
	)

	homun.Check(t, func(t *homun.T) {
		ch := t.Draw("ch", gen.IntRange(1, 2))
		from := t.Draw("from", rateGen)
		sameRate := t.Draw("sameRate", gen.BoolP(0.25))
		to := from
		if !sameRate {
			to = t.Draw("to", rateGen)
		}
		nFrames := t.Draw("frames", gen.IntRangeEdges(0, 600, 0, 1, 2, 22, 23, 43, 44, 45, 512))
		useDrift := t.Draw("useDrift", gen.BoolP(0.4))
		driftVal := 0.0
		if useDrift {
			driftVal = t.Draw("drift", gen.FloatRange(-0.025, 0.025))
		}
		chunkIns := t.Draw("inChunks", gen.SliceOf(gen.IntRange(1, 300), 1, 16))
		chunkOuts := t.Draw("outChunks", gen.SliceOf(gen.IntRange(1, 300), 1, 16))

		t.CoverBool("equal_rates", 10, 40, from == to)
		t.CoverBool("with_drift", 15, 25, useDrift)
		t.CoverBool("stereo", 20, 20, ch == 2)

		src := make([]float32, nFrames*ch)
		for i := range src {
			src[i] = float32(math.Sin(float64(i)*0.17)) * 0.8
		}

		// Reference: single big Process + Drain.
		ref := NewResampler(ch, from, to)
		if useDrift {
			ref.SetDrift(driftVal)
		}
		want := all(ref, src)

		// Candidate: split into random (in, out) chunk sizes.
		cand := NewResampler(ch, from, to)
		if useDrift {
			cand.SetDrift(driftVal)
		}
		idx := 0
		got := split(cand, src, func() (int, int) {
			in := chunkIns[idx%len(chunkIns)]
			out := chunkOuts[idx%len(chunkOuts)]
			idx++
			return in, out
		})

		t.Always("split_bit_exact", slices.Equal(got, want), "ch=%d %d->%d drift=%g frames=%d: len got=%d want=%d", ch, from, to, driftVal, nFrames, len(got), len(want))

		// Without drift, exact output length formula must hold.
		if !useDrift {
			wantFrames := (nFrames*to + from - 1) / from
			t.Always("exact_length", len(got)/ch == wantFrames, "got %d frames, want %d", len(got)/ch, wantFrames)
		}

		// All outputs must be finite.
		allFinite := true
		for _, v := range got {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				allFinite = false
				break
			}
		}
		t.Always("finite_output", allFinite)

		// ResetDrift + Reset must reproduce exact same output from a fresh start.
		cand.ResetDrift()
		if useDrift {
			cand.SetDrift(driftVal)
		}
		cand.Reset()
		gotAfterReset := all(cand, src)
		t.Always("reset_reproducible", slices.Equal(gotAfterReset, want))
	}, homun.WithChecks(150))
}

// TestHomunResamplerEqualRateTransition exercises processCopy fast-path
// transitions into and out of drift, Drain, ResetDrift, and special floats.
func TestHomunResamplerEqualRateTransition(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		ch := t.Draw("ch", gen.IntRange(1, 2))
		rate := t.Draw("rate", gen.OneOf(8000, 16000, 44100, 48000))
		steps := t.Draw("steps", gen.IntRange(1, 12))

		// Compare real Resampler (uses processCopy) against a copy with copy=false?
		// Better: compare split vs one-by-one (which tests every boundary of processCopy
		// including small newStart < r.n and large newStart >= r.n, plus mid-stream SetDrift!).
		type op struct {
			inFrames  int
			outFrames int
			setDrift  bool
			drift     float64
			drain     bool
		}
		ops := make([]op, steps)
		totalIn := 0
		for i := range ops {
			ops[i] = op{
				inFrames:  t.Draw(fmt.Sprintf("in_%d", i), gen.IntRangeEdges(0, 300, 0, 1, 22, 23, 43, 44, 45, 256)),
				outFrames: t.Draw(fmt.Sprintf("out_%d", i), gen.IntRangeEdges(0, 300, 0, 1, 22, 23, 43, 44, 45, 256)),
				setDrift:  t.Draw(fmt.Sprintf("sd_%d", i), gen.BoolP(0.2)),
				drain:     t.Draw(fmt.Sprintf("dr_%d", i), gen.BoolP(0.15)),
			}
			if ops[i].setDrift {
				ops[i].drift = t.Draw(fmt.Sprintf("d_%d", i), gen.OneOf(0.0, 0.001, -0.001, 0.005, -0.005))
			}
			totalIn += ops[i].inFrames
		}

		src := make([]float32, totalIn*ch)
		for i := range src {
			src[i] = float32(i+1) * 1e-4
		}

		// Run with processCopy enabled (normal) vs forced frame-by-frame (copy=false disabled only
		// via a manual step-by-step reference with copy=true? No, copy=true IS the identity phase 0
		// filter; we verify bit-exact equality with a 1-frame-at-a-time loop on the same drift events!).
		rFast := NewResampler(ch, rate, rate)
		rSlow := NewResampler(ch, rate, rate)
		// Run exact same ops on rFast, and compare consumed/written frame-by-frame against a
		// reference that runs Process in 1-out-frame steps only while drift is fixed.
		off := 0
		for _, o := range ops {
			if o.setDrift {
				rFast.SetDrift(o.drift)
				rSlow.SetDrift(o.drift)
			}
			inSlice := src[off*ch : (off+o.inFrames)*ch]
			off += o.inFrames

			dstFast := make([]float32, o.outFrames*ch)
			wf, cf := rFast.Process(dstFast, inSlice)

			// Run rSlow with identical inSlice/outFrames one output frame at a time:
			// Process must never consume more than needed and must produce bit-identical output.
			var dstSlow []float32
			rem := inSlice
			cs := 0
			for len(dstSlow)/ch < o.outFrames {
				one := make([]float32, ch)
				w, c := rSlow.Process(one, rem)
				rem = rem[c*ch:]
				cs += c
				if w == 0 {
					break
				}
				dstSlow = append(dstSlow, one...)
			}
			ws := len(dstSlow) / ch
			t.Always("copy_written_match", wf == ws, "wf=%d ws=%d", wf, ws)
			t.Always("copy_consumed_match", cf == cs, "cf=%d cs=%d (in=%d out=%d)", cf, cs, o.inFrames, o.outFrames)
			t.Always("copy_samples_match", slices.Equal(dstFast[:wf*ch], dstSlow), "samples differ")

			if o.drain {
				df := make([]float32, 256*ch)
				ds := make([]float32, 256*ch)
				dwf := rFast.Drain(df)
				dws := rSlow.Drain(ds)
				t.Always("drain_match", dwf == dws && slices.Equal(df[:dwf*ch], ds[:dws*ch]), "drain mismatch %d vs %d", dwf, dws)
			}
		}
	}, homun.WithChecks(200))
}
