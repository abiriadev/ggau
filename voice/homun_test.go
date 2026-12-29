package voice

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/ggstaxx/ggau"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

func TestHomunOpusDurationAndMalformedReceiver(t *testing.T) {
	// Capture a few real Opus packets as mutation seeds.
	validPackets := opusPackets(t, speech(sampleRate/2), 0)

	homun.Check(t, func(t *homun.T) {
		minD := time.Duration(t.Draw("minMs", gen.IntRange(-20, 200))) * time.Millisecond
		maxD := time.Duration(t.Draw("maxMs", gen.IntRange(-20, 700))) * time.Millisecond
		r := NewReceiver(ReceiverConfig{MinDelay: minD, MaxDelay: maxD})

		nOps := t.Draw("nOps", gen.IntRange(1, 20))
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		now := base

		for range nOps {
			kind := t.Draw("kind", gen.IntRange(0, 4))
			var payload []byte
			switch kind {
			case 0: // arbitrary random bytes (including empty and > maxPayload)
				payload = t.Draw("raw", gen.Bytes(0, 4200))
			case 1: // flipped bit in real Opus packet
				seed := validPackets[t.Draw("seed", gen.Index(len(validPackets)))].Payload
				payload = t.Draw("flip", gen.FlipBit(seed))
			case 2: // tampered real Opus packet
				seed := validPackets[t.Draw("seed", gen.Index(len(validPackets)))].Payload
				payload = t.Draw("tamper", gen.TamperBytes(seed))
			case 3: // valid Opus packet
				payload = validPackets[t.Draw("seed", gen.Index(len(validPackets)))].Payload
			case 4: // crafted TOC header
				toc := t.Draw("toc", gen.Byte())
				b1 := t.Draw("b1", gen.Byte())
				rest := t.Draw("rest", gen.Bytes(0, 32))
				payload = append([]byte{toc, b1}, rest...)
			}

			dur := opusDuration(payload)
			t.Always("opus_dur_bounds", dur == 0 || (dur >= minFrame && dur <= maxFrame),
				"invalid opusDuration %d for len=%d", dur, len(payload))

			seq := t.Draw("seq", gen.OneOfGen(
				gen.OneOf[uint16](0, 1, 65534, 65535),
				gen.Uint16(),
			))
			ts := t.Draw("ts", gen.OneOfGen(
				gen.OneOf[uint32](0, 1, frameSize, 0xFFFFFC00, 0xFFFFFFFF),
				gen.Uint32(),
			))
			var arrived time.Time
			if !t.Draw("zeroTime", gen.BoolP(0.1)) {
				dt := time.Duration(t.Draw("dtMs", gen.IntRange(-500, 2000))) * time.Millisecond
				now = now.Add(dt)
				arrived = now
			}
			r.Push(Packet{Sequence: seq, Timestamp: ts, Payload: payload}, arrived)

			if t.Draw("doRead", gen.BoolP(0.6)) {
				n := t.Draw("readLen", gen.OneOf(1, 64, 480, 960, 1920))
				dst := make([]float32, n)
				got, err := r.ReadFrames(t.Context(), dst)
				t.Always("read_fills", err == nil && got == n, "got=%d err=%v", got, err)
				for i, v := range dst {
					t.Always("output_finite_bounded",
						!math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0) && math.Abs(float64(v)) <= 2.5,
						"sample %d = %v", i, v)
				}
			}
		}

		st := r.Stats()
		t.Always("stats_non_negative",
			st.Received >= 0 && st.Lost >= 0 && st.Late >= 0 && st.Duplicate >= 0 &&
				st.Skipped >= 0 && st.Invalid >= 0 && st.Underruns >= 0 && st.Concealed >= 0 &&
				!math.IsNaN(st.Drift) && !math.IsInf(st.Drift, 0) && math.Abs(st.Drift) <= maxDrift+1e-9,
			"bad stats: %+v", st)
	}, homun.WithChecks(150))
}

func TestHomunReceiverChaoticStateful(t *testing.T) {
	type rxModel struct {
		now       time.Time
		nextSeq   uint16
		nextTS    uint32
		sent      []Packet
		minDelay  time.Duration
		maxDelay  time.Duration
		live      bool
		badSample bool
	}

	hashRx := func(m rxModel) uint64 {
		h := stateful.NewModelHasher()
		h.WriteBool(m.live)
		h.WriteInt(min(len(m.sent), 16))
		h.WriteUint64(uint64(m.nextSeq & 0x3f))
		return h.Sum64()
	}

	type pushArgs struct {
		durSamples int
		jitterMs   int
		loud       bool
		skipSeq    int
		tsJump     int
	}
	pushArgsGen := homun.Custom(func(s *homun.Source) pushArgs {
		return pushArgs{
			durSamples: s.Draw(gen.OneOf(minFrame, 240, 480, frameSize, 2*frameSize, 3*frameSize, maxFrame)),
			jitterMs:   s.Draw(gen.IntRange(0, 180)),
			loud:       s.Draw(gen.Bool()),
			skipSeq:    s.Draw(gen.IntRangeEdges(0, 80, 0, 0, 0, 1, 2, 10, 65)),
			tsJump:     s.Draw(gen.IntRangeEdges(0, 3, 0, 0, 1, 2)),
		}
	})

	pushNormal := stateful.StaticSeqRule("PushPacket", 6, pushArgsGen,
		func(r *Receiver, m *rxModel, a pushArgs) error {
			dur := a.durSamples
			m.nextSeq += uint16(1 + a.skipSeq)
			m.nextTS += uint32((1 + a.skipSeq) * dur)
			if a.tsJump == 1 {
				m.nextTS += uint32(2 * sampleRate) // big timestamp jump
			} else if a.tsJump == 2 {
				m.nextTS -= uint32(dur) // non-advancing / repeated timestamp
			}
			m.now = m.now.Add(time.Duration(dur*(1+min(a.skipSeq, 5))) * time.Second / sampleRate)
			p := Packet{
				Sequence:  m.nextSeq,
				Timestamp: m.nextTS,
				Payload:   homunPayload(dur, a.loud),
			}
			if len(m.sent) < 32 {
				m.sent = append(m.sent, p)
			} else {
				m.sent[int(m.nextSeq)%len(m.sent)] = p
			}
			r.Push(p, m.now.Add(time.Duration(a.jitterMs)*time.Millisecond))
			m.live = true
			return nil
		},
	)

	pushDupOrLate := stateful.StaticSeqRule("PushDupOrLate", 3, gen.IntRange(0, 31),
		func(r *Receiver, m *rxModel, idx int) error {
			if len(m.sent) == 0 {
				return nil
			}
			p := m.sent[idx%len(m.sent)]
			r.Push(p, m.now)
			return nil
		},
	)

	pushSwitch := stateful.StaticSeqRule("StreamSwitch", 2, gen.Uint16(),
		func(r *Receiver, m *rxModel, newSeq uint16) error {
			// Two consecutive packets at a new stream origin must switch cleanly.
			m.nextSeq = newSeq
			m.nextTS += 5 * sampleRate
			m.now = m.now.Add(40 * time.Millisecond)
			for i := range 2 {
				p := Packet{
					Sequence:  m.nextSeq + uint16(i),
					Timestamp: m.nextTS + uint32(i*frameSize),
					Payload:   homunPayload(frameSize, true),
				}
				r.Push(p, m.now.Add(time.Duration(i*20)*time.Millisecond))
			}
			m.nextSeq++
			m.nextTS += frameSize
			m.live = true
			return nil
		},
	)

	pushInvalid := stateful.StaticSeqRule("PushInvalid", 2, gen.Bytes(0, 16),
		func(r *Receiver, m *rxModel, raw []byte) error {
			// fakeDecoder treats len == 0 or dur == 0 as invalid.
			r.Push(Packet{Sequence: m.nextSeq + 1, Timestamp: m.nextTS, Payload: nil}, m.now)
			_ = raw
			return nil
		},
	)

	readAudio := stateful.StaticSeqRule("ReadFrames", 7, gen.OneOf(1, 64, 160, 480, 960, 1920),
		func(r *Receiver, m *rxModel, n int) error {
			dst := make([]float32, n)
			got, err := r.ReadFrames(context.Background(), dst)
			if err != nil || got != n {
				return fmt.Errorf("ReadFrames(%d) = (%d, %v)", n, got, err)
			}
			for i, v := range dst {
				if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) || math.Abs(float64(v)) > 2.5 {
					m.badSample = true
					return fmt.Errorf("bad sample[%d] = %v", i, v)
				}
			}
			m.now = m.now.Add(time.Duration(n) * time.Second / sampleRate)
			return nil
		},
	)

	stallTime := stateful.StaticSeqRule("Stall", 2, gen.IntRange(50, 3000),
		func(r *Receiver, m *rxModel, msWait int) error {
			m.now = m.now.Add(time.Duration(msWait) * time.Millisecond)
			return nil
		},
	)

	resetRx := stateful.NoArgRule("Reset", 1,
		func(r *Receiver) Stats {
			r.Reset()
			return r.Stats()
		},
		func(m *rxModel, st Stats) error {
			if st != (Stats{}) {
				return fmt.Errorf("stats after Reset not zero: %+v", st)
			}
			m.live = false
			m.sent = nil
			return nil
		},
	)

	stateful.Run(t, stateful.Config[*Receiver, rxModel]{
		Init: func(t *homun.T) (*Receiver, rxModel) {
			minD := time.Duration(t.Draw("minMs", gen.IntRange(0, 100))) * time.Millisecond
			maxD := time.Duration(t.Draw("maxMs", gen.IntRange(0, 500))) * time.Millisecond
			cfg := ReceiverConfig{MinDelay: minD, MaxDelay: maxD}
			effMax := maxD
			if effMax <= 0 {
				effMax = DefaultMaxDelay
			}
			effMax = min(effMax, 500*time.Millisecond)
			effMin := min(max(minD, 0), effMax)
			r := newReceiver(cfg, &homunDecoder{})
			return r, rxModel{
				now:      time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				nextSeq:  t.Draw("initSeq", gen.OneOf[uint16](0, 65530, 65535)),
				nextTS:   t.Draw("initTS", gen.OneOf[uint32](0, 0xFFFFF000, 0xFFFFFFFF)),
				minDelay: effMin,
				maxDelay: effMax,
			}
		},
		Actions:   []stateful.ActionSpec[*Receiver, rxModel]{pushNormal, pushDupOrLate, pushSwitch, pushInvalid, readAudio, stallTime, resetRx},
		HashModel: hashRx,
		MaxSteps:  60,
		CheckInvariant: func(r *Receiver, m rxModel) error {
			st := r.Stats()
			if st.Received < 0 || st.Lost < 0 || st.Late < 0 || st.Duplicate < 0 || st.Skipped < 0 || st.Invalid < 0 || st.Underruns < 0 || st.Concealed < 0 {
				return fmt.Errorf("negative counter in stats: %+v", st)
			}
			if math.IsNaN(st.Drift) || math.IsInf(st.Drift, 0) || math.Abs(st.Drift) > maxDrift+1e-9 {
				return fmt.Errorf("drift out of bounds: %v", st.Drift)
			}
			if m.live {
				// Allow 1-sample rounding tolerance around min/max delay.
				if st.Target < m.minDelay-time.Millisecond || st.Target > m.maxDelay+time.Millisecond {
					return fmt.Errorf("target %v outside [%v, %v]", st.Target, m.minDelay, m.maxDelay)
				}
			}
			return nil
		},
	}, homun.WithChecks(120))
}

// homunDecoder decodes synthetic packets whose first 2 bytes carry duration
// (in samples) and 3rd byte carries loudness flag.
type homunDecoder struct{}

func homunPayload(dur int, loud bool) []byte {
	b := []byte{byte(dur >> 8), byte(dur), 0}
	if loud {
		b[2] = 1
	}
	return b
}

func (*homunDecoder) duration(p []byte) int {
	if len(p) < 3 {
		return 0
	}
	d := int(p[0])<<8 | int(p[1])
	if d < minFrame || d > maxFrame {
		return 0
	}
	return d
}

func (*homunDecoder) decode(dst []float32, p []byte) (int, error) {
	d := int(p[0])<<8 | int(p[1])
	amp := float32(0)
	if p[2] != 0 {
		amp = 0.4
	}
	for i := range d {
		dst[i] = amp * float32(math.Sin(float64(i)*0.08))
	}
	return d, nil
}

func (*homunDecoder) conceal(dst []float32) error {
	for i := range dst {
		dst[i] = 0.1 * float32(math.Sin(float64(i)*0.08))
	}
	return nil
}

func (*homunDecoder) reset() {}

func TestHomunSenderInvariants(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		rate := t.Draw("rate", gen.OneOf(8000, 11025, 16000, 24000, 44100, 48000, 96000, 192000))
		ch := t.Draw("ch", gen.IntRange(1, 2))
		nBlocks := t.Draw("nBlocks", gen.IntRange(0, 12))

		var emitted []Packet
		var enc recorder
		s := NewSender(SenderConfig{}, func(p Packet) {
			emitted = append(emitted, Packet{
				Sequence:  p.Sequence,
				Timestamp: p.Timestamp,
				Payload:   append([]byte(nil), p.Payload...),
			})
		})
		s.enc = &enc
		if err := s.Start(ggau.Format{SampleRate: rate, Channels: ch}); err != nil {
			t.Fatalf("Start: %v", err)
		}

		framePos := int64(0)
		epoch := 0
		baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		wantFrames := int64(0)
		wantGaps := int64(0)
		started := false

		for b := range nBlocks {
			gap := int64(0)
			if t.Draw("hasGap", gen.BoolP(0.25)) {
				gap = int64(t.Draw("gap", gen.IntRange(0, rate/4)))
			}
			if t.Draw("newEpoch", gen.BoolP(0.15)) {
				epoch++
			}
			maxF := rate / 10
			nFrames := t.Draw("nFrames", gen.IntRangeEdges(0, maxF, 0, 1, 10, rate/50, maxF))
			nSamples := nFrames * ch
			if ch == 2 && t.Draw("oddTail", gen.BoolP(0.1)) {
				nSamples++
			}
			samples := make([]float32, nSamples)
			for i := range samples {
				v := float32(math.Sin(float64(b*500+i)*0.19)) * 1.5
				if i == 0 && t.Draw("nan", gen.BoolP(0.1)) {
					v = float32(math.NaN())
				}
				samples[i] = v
			}
			framePos += gap
			var ts time.Time
			if t.Draw("timed", gen.BoolP(0.7)) {
				ts = baseTime.Add(time.Duration(framePos) * time.Second / time.Duration(rate))
			}
			if err := s.WriteBlock(ggau.Block{
				Samples: samples,
				Frame:   framePos,
				Gap:     gap,
				Time:    ts,
				Epoch:   epoch,
			}); err != nil {
				t.Fatalf("WriteBlock: %v", err)
			}
			if started && gap > 0 {
				wantGaps += gap
			}
			started = true
			framePos += int64(nFrames)
			wantFrames += int64(nFrames)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		t.Always("close_idempotent", s.Close() == nil)

		// Sequence numbers must increment by 1 (mod 2^16); timestamps must never go backwards.
		for i := 1; i < len(emitted); i++ {
			t.Always("seq_monotonic", emitted[i].Sequence == emitted[i-1].Sequence+1,
				"pkt %d: seq %d -> %d", i, emitted[i-1].Sequence, emitted[i].Sequence)
			dt := int32(emitted[i].Timestamp - emitted[i-1].Timestamp)
			t.Always("ts_non_decreasing", dt >= frameSize,
				"pkt %d: ts delta %d < %d", i, dt, frameSize)
		}

		// Every encoded PCM frame must be finite and stay within sinc-overshoot headroom.
		for fi, frame := range enc.frames {
			t.Always("pcm_frame_len", len(frame) == frameSize)
			for si, v := range frame {
				t.Always("pcm_bounded", !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0) && v >= -1.5 && v <= 1.5,
					"frame %d sample %d = %v", fi, si, v)
			}
		}

		st := s.Stats()
		t.Always("stats_packets", st.Packets == int64(len(emitted)), "got %d want %d", st.Packets, len(emitted))
		t.Always("stats_frames", st.Frames == wantFrames, "got %d want %d", st.Frames, wantFrames)
		t.Always("stats_gaps", st.Gaps >= wantGaps, "got %d < %d", st.Gaps, wantGaps)
	}, homun.WithChecks(150))
}

func TestHomunReceiverConcurrent(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		nPkts := t.Draw("nPkts", gen.IntRange(5, 40))
		resetAt := t.Draw("resetAt", gen.IntRange(0, nPkts))

		r := newReceiver(ReceiverConfig{}, &homunDecoder{})
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		var wg sync.WaitGroup
		wg.Go(func() {
			for i := range nPkts {
				r.Push(Packet{
					Sequence:  uint16(i),
					Timestamp: uint32(i * frameSize),
					Payload:   homunPayload(frameSize, i%2 == 0),
				}, base.Add(time.Duration(i*20)*time.Millisecond))
				if i == resetAt {
					r.Reset()
				}
			}
		})
		wg.Go(func() {
			dst := make([]float32, 480)
			for range nPkts {
				n, err := r.ReadFrames(t.Context(), dst)
				if err != nil || n != len(dst) {
					t.Errorf("ReadFrames = (%d, %v)", n, err)
					return
				}
				for _, v := range dst {
					if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) || math.Abs(float64(v)) > 2.5 {
						t.Errorf("bad sample %v", v)
						return
					}
				}
				_ = r.Stats()
			}
		})
		wg.Wait()
	}, homun.WithChecks(60))
}

func TestHomunReceiverResetEquivalence(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		cfg := ReceiverConfig{
			MinDelay: time.Duration(t.Draw("minMs", gen.IntRange(0, 80))) * time.Millisecond,
			MaxDelay: time.Duration(t.Draw("maxMs", gen.IntRange(0, 500))) * time.Millisecond,
		}
		prePkts := t.Draw("prePkts", gen.IntRange(20, 120))
		preJumpMs := t.Draw("preJumpMs", gen.IntRangeEdges(0, 30000, 0, 2000, 10000, 30000))
		postPkts := t.Draw("postPkts", gen.IntRange(20, 80))

		// Run a first call on r1 so internal sliding windows, histograms, and drift advance.
		r1 := newReceiver(cfg, &homunDecoder{})
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		dst := make([]float32, 480)
		for i := range prePkts {
			arr := t0.Add(time.Duration(i*20+preJumpMs) * time.Millisecond)
			if i == 0 {
				arr = t0
			}
			r1.Push(Packet{
				Sequence:  uint16(i),
				Timestamp: uint32(i * frameSize),
				Payload:   homunPayload(frameSize, i%2 == 0),
			}, arr)
			if _, err := r1.ReadFrames(t.Context(), dst); err != nil {
				t.Fatalf("pre ReadFrames: %v", err)
			}
		}

		// Reset r1 and compare bit-for-bit against a brand-new Receiver r2 on the same second call.
		r1.Reset()
		r2 := newReceiver(cfg, &homunDecoder{})

		baseSeq := uint16(t.Draw("baseSeq", gen.IntRange(0, 65535)))
		baseTS := uint32(t.Draw("baseTS", gen.IntRange(0, 1<<24)))
		t1 := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
		var out1, out2 [480]float32

		for i := range postPkts {
			jitterMs := t.Draw("jitterMs", gen.IntRangeEdges(0, 80, 0, 5, 25, 80))
			if i == 0 {
				// Push an initial outlier delay that should expire from the 4s/1s sliding windows.
				jitterMs = 0
			}
			arr := t1.Add(time.Duration(i*20+jitterMs) * time.Millisecond)
			pkt := Packet{
				Sequence:  baseSeq + uint16(i),
				Timestamp: baseTS + uint32(i*frameSize),
				Payload:   homunPayload(frameSize, i%3 == 0),
			}
			r1.Push(pkt, arr)
			r2.Push(pkt, arr)

			// Also do 2 reads per packet to advance output clock at 48 kHz.
			for range 2 {
				_, _ = r1.ReadFrames(t.Context(), out1[:])
				_, _ = r2.ReadFrames(t.Context(), out2[:])
				for j := range out1 {
					t.Always("reset_samples_equal", math.Float32bits(out1[j]) == math.Float32bits(out2[j]),
						"pkt=%d sample=%d reset=%v fresh=%v", i, j, out1[j], out2[j])
				}
			}
		}

		s1, s2 := r1.Stats(), r2.Stats()
		t.Always("reset_stats_equal", s1 == s2, "after Reset: %+v vs fresh: %+v", s1, s2)
	}, homun.WithChecks(80))
}

func TestHomunDriftDelayStretchInvariants(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		// 1. drift estimator under monotonic, repeated, and backward timestamps must never yield NaN/Inf or exceed maxDrift.
		var d drift
		nPts := t.Draw("nPts", gen.IntRange(200, 350))
		at := 0.0
		for i := range nPts {
			step := t.Draw("step", gen.OneOf(float64(-5*sampleRate), 0.0, float64(frameSize), float64(6*sampleRate)))
			at += step
			media := t.Draw("media", gen.FloatRange(-1e6, 1e6))
			out := t.Draw("out", gen.FloatRange(-1e6, 1e6))
			noise := t.Draw("noise", gen.FloatRange(0.0, 4800.0))
			if i%50 == 0 && t.Draw("jump", gen.BoolP(0.2)) {
				d.jump()
			}
			d.add(at, media, out, noise)
			t.Always("drift_finite", !math.IsNaN(d.est) && !math.IsInf(d.est, 0), "est=%v", d.est)
			t.Always("drift_bounded", d.est >= -maxDrift && d.est <= maxDrift, "est=%v", d.est)
		}

		// 1b. Repeated identical timestamps directly fed to drift.point must never produce NaN (tt == 0).
		var dZero drift
		tConst := t.Draw("tConst", gen.FloatRange(-1e9, 1e9))
		for range 6 {
			y := t.Draw("y", gen.FloatRange(-1e6, 1e6))
			dZero.point(tConst, y, 480)
			t.Always("drift_zero_tt_finite", !math.IsNaN(dZero.est) && !math.IsInf(dZero.est, 0), "est=%v", dZero.est)
		}

		// 2. histogram must never panic or return NaN/negative/huge need even for extreme lateness.
		h := newHistogram(firstDelay)
		for range 20 {
			late := t.Draw("late", gen.OneOf(-1e30, -100.0, 0.0, 1000.0, 1e6, 1e30))
			frames := t.Draw("frames", gen.FloatRange(0.125, 6.0))
			h.add(late, frames)
			need := h.need()
			t.Always("hist_need_finite", !math.IsNaN(need) && !math.IsInf(need, 0) && need >= float64(binSize) && need <= float64(len(h.bins)*binSize),
				"need=%v", need)
		}

		// 3. Receiver under extreme/non-monotonic arrival timestamps must never panic, emit NaN, or hang.
		r := newReceiver(ReceiverConfig{}, &homunDecoder{})
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		dst := make([]float32, 480)
		for i := range 25 {
			dt := t.Draw("arrDelta", gen.OneOf(
				-100*time.Hour,
				-5*time.Second,
				time.Duration(0),
				20*time.Millisecond,
				10*time.Second,
				100*time.Hour,
				time.Duration(1<<60),
			))
			r.Push(Packet{
				Sequence:  uint16(i),
				Timestamp: uint32(i * frameSize),
				Payload:   homunPayload(frameSize, i%2 == 0),
			}, t0.Add(dt))
			n, err := r.ReadFrames(t.Context(), dst)
			t.Always("rx_read_ok", err == nil && n == len(dst))
			for j, v := range dst {
				t.Always("rx_sample_finite", !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0), "sample %d = %v", j, v)
			}
			st := r.Stats()
			t.Always("rx_drift_finite", !math.IsNaN(st.Drift) && !math.IsInf(st.Drift, 0), "drift=%v", st.Drift)
		}
	}, homun.WithChecks(100))
}

func (d *homunDecoder) redundant([]byte) bool { return false }

func (d *homunDecoder) recover([]float32, []byte) error { return errors.New("no copy") }
