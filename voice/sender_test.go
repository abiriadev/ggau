package voice

import (
	"bytes"
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/internal/driver"
)

// recorder is an encoder that keeps the audio.
type recorder struct{ frames [][]float32 }

func (e *recorder) encode(dst []byte, pcm []float32) (int, error) {
	e.frames = append(e.frames, slices.Clone(pcm))
	return 1, nil
}

func (e *recorder) setBitrate(int) error { return nil }
func (e *recorder) setLoss(int) error    { return nil }

type sending struct {
	*Sender
	enc *recorder
	ts  []int64 // relative to the first sample
	seq []uint16
}

func newSending(t *testing.T, f ggau.Format) *sending {
	t.Helper()
	s := &sending{enc: &recorder{}}
	s.Sender = NewSender(SenderConfig{}, func(p Packet) {
		s.ts = append(s.ts, int64(p.Timestamp-s.origin))
		s.seq = append(s.seq, p.Sequence)
	})
	s.origin, s.Sender.seq = 1<<32-1000, 1<<16-2
	s.Sender.enc = s.enc
	if err := s.Start(f); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *sending) write(t *testing.T, b ggau.Block) {
	t.Helper()
	if err := s.WriteBlock(b); err != nil {
		t.Fatal(err)
	}
}

func ones(n int) []float32 { return slices.Repeat([]float32{0.5}, n) }

func TestSenderFrames(t *testing.T) {
	for _, f := range []ggau.Format{{SampleRate: 8000, Channels: 1}, {SampleRate: 16000, Channels: 1}, {SampleRate: 44100, Channels: 1}, {SampleRate: 44100, Channels: 2}, {SampleRate: 48000, Channels: 1}, {SampleRate: 48000, Channels: 2}, {SampleRate: 96000, Channels: 2}} {
		s := newSending(t, f)
		rng := rand.New(rand.NewPCG(1, 2))
		var in []float32
		for i := range f.SampleRate {
			v := float32(0.5 * math.Sin(2*math.Pi*400*float64(i)/float64(f.SampleRate)))
			for range f.Channels {
				in = append(in, v)
			}
		}
		var frame int64
		for len(in) > 0 {
			n := min(rng.IntN(3000), len(in)/f.Channels)
			s.write(t, ggau.Block{Samples: in[:n*f.Channels], Frame: frame})
			in = in[n*f.Channels:]
			frame += int64(n)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if len(s.ts) < 49 || len(s.ts) > 50 {
			t.Errorf("%v: %d packets for one second", f, len(s.ts))
		}
		for i, ts := range s.ts {
			if ts != int64(i)*frameSize || s.seq[i] != uint16(65534+i) {
				t.Fatalf("%v: packet %d has timestamp %d and sequence %d", f, i, ts, s.seq[i])
			}
		}
		// The middle must still be the same tone at the same time.
		var worst float64
		for i, v := range s.enc.frames[25] {
			want := 0.5 * math.Sin(2*math.Pi*400*float64(25*frameSize+i)/sampleRate)
			worst = max(worst, math.Abs(float64(v)-want))
		}
		if worst > 0.01 {
			t.Errorf("%v: tone off by %.3f", f, worst)
		}
	}
}

func TestSenderGaps(t *testing.T) {
	at := time.Unix(50, 0)
	const half = 480
	for _, c := range []struct {
		name   string
		rate   int
		second ggau.Block // after half a packet
		ts     []int64    // of the packets, with the second block one packet long
		sound  int        // where in the second packet, or the first if early, sound resumes
	}{
		{"none", 48000, ggau.Block{Frame: half}, []int64{0, 960}, -1},
		{"within a packet", 48000, ggau.Block{Frame: half + 200, Gap: 200}, []int64{0, 960}, 680},
		{"to the packet's end", 48000, ggau.Block{Frame: 960, Gap: half}, []int64{0, 960}, 960},
		{"long", 48000, ggau.Block{Frame: half + 48000, Gap: 48000}, []int64{0, 48480}, 48480},
		{"only in Frame", 48000, ggau.Block{Frame: half + 48000}, []int64{0, 48480}, 48480},
		{"only in Gap", 48000, ggau.Block{Frame: half, Gap: 48000}, []int64{0, 48480}, 48480},
		{"new epoch, counted", 48000, ggau.Block{Frame: half + 9600, Gap: 9600, Epoch: 1, Time: at.Add(time.Hour)}, []int64{0, 10080}, 10080},
		{"new epoch, by time", 48000, ggau.Block{Frame: half, Epoch: 1, Time: at.Add(210 * time.Millisecond)}, []int64{0, 10080}, 10080},
		{"new epoch, frames restart", 48000, ggau.Block{Epoch: 1, Time: at.Add(210 * time.Millisecond)}, []int64{0, 10080}, 10080},
		{"new epoch, unknown", 48000, ggau.Block{Frame: half, Epoch: 1}, []int64{0, 960}, 480},
		{"44.1 kHz", 44100, ggau.Block{Frame: 441 + 44100, Gap: 44100}, []int64{0, 48480}, 48480},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSending(t, ggau.Format{SampleRate: c.rate, Channels: 1})
			s.write(t, ggau.Block{Samples: ones(c.rate / 100), Time: at})
			c.second.Samples = ones(c.rate / 40) // 25 ms, more than a filter's delay over a packet
			s.write(t, c.second)
			if len(s.ts) < 2 || !slices.Equal(s.ts[:2], c.ts) {
				// The first half and 25 ms make two packets when no gap is cut out.
				if err := s.Close(); err != nil || !slices.Equal(s.ts[:2], c.ts) {
					t.Fatalf("timestamps %v, want %v", s.ts, c.ts)
				}
			}
			audio := make([]float32, s.ts[len(s.ts)-1]+frameSize)
			for i, f := range s.enc.frames {
				copy(audio[s.ts[i]:], f)
			}
			if c.sound < 0 {
				if slices.Min(audio[:1500]) != 0.5 {
					t.Error("sound broken without a gap")
				}
				return
			}
			from := slices.IndexFunc(audio[half:], func(v float32) bool { return v > 0.001 }) + half
			if d := from - c.sound; d < 0 || d > 20 {
				t.Errorf("sound resumes at %d, want %d", from, c.sound)
			}
		})
	}
}

// Many small gaps at a rate that does not divide 48 kHz must not add up to an
// error.
func TestSenderLongRun(t *testing.T) {
	s := newSending(t, ggau.Format{SampleRate: 44100, Channels: 1})
	var frame int64
	for range 5000 {
		s.write(t, ggau.Block{Samples: ones(441), Frame: frame, Gap: 7})
		frame += 441 + 7
	}
	want := s.frames * sampleRate / 44100
	if got := s.pos + int64(s.n); got > want || want-got > 100 {
		t.Errorf("at %d after %d input frames, want %d", got, s.frames, want)
	}
}

func TestSenderErrors(t *testing.T) {
	send := func(Packet) {}
	for _, f := range []ggau.Format{{}, {SampleRate: 48000, Channels: 3}, {SampleRate: -1, Channels: 1}, {SampleRate: 1 << 30, Channels: 1}} {
		s := NewSender(SenderConfig{}, send)
		if err := s.Start(f); !errors.Is(err, driver.ErrUnsupported) {
			t.Errorf("%v: %v", f, err)
		}
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}
	if err := NewSender(SenderConfig{Bitrate: 1}, send).Start(ggau.Format{SampleRate: 48000, Channels: 1}); err == nil {
		t.Error("no error for a bitrate of 1")
	}
}

func TestSenderHandlesBadSamples(t *testing.T) {
	bad := []float32{float32(math.NaN()), float32(math.Inf(1)), float32(math.Inf(-1)), 9}
	s := NewSender(SenderConfig{}, func(Packet) {})
	if err := s.Start(ggau.Format{SampleRate: 48000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteBlock(ggau.Block{Samples: slices.Repeat(bad, 1000)}); err != nil {
		t.Fatal(err)
	}
	for _, v := range s.pcm {
		if !(v >= -1 && v <= 1) {
			t.Fatalf("sample %v", v)
		}
	}
}

// speech is a buzz with a moving pitch and syllables.
func speech(n int) []float32 {
	x := make([]float32, n)
	var phase float64
	for i := range x {
		s := float64(i) / sampleRate
		phase += 2 * math.Pi * (140 + 30*math.Sin(2*math.Pi*0.7*s)) / sampleRate
		var v float64
		for h := 1; h <= 20; h++ {
			v += math.Sin(phase*float64(h)) / float64(h)
		}
		x[i] = float32(0.15 * v * max(0, math.Sin(2*math.Pi*2*s)))
	}
	return x
}

func opusPackets(t testing.TB, x []float32, bitrate int) (ps []Packet) {
	t.Helper()
	s := NewSender(SenderConfig{Bitrate: bitrate}, func(p Packet) {
		p.Payload = bytes.Clone(p.Payload)
		ps = append(ps, p)
	})
	if err := s.Start(ggau.Format{SampleRate: 48000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteBlock(ggau.Block{Samples: x}); err != nil {
		t.Fatal(err)
	}
	return ps
}

func TestSetBitrate(t *testing.T) {
	var size int
	s := NewSender(SenderConfig{}, func(p Packet) { size += len(p.Payload) })
	if err := s.SetBitrate(5000); err == nil {
		t.Error("5000 bits per second are accepted")
	}
	in := speech(4 * sampleRate)
	kbps := func() float64 {
		size = 0
		if err := s.WriteBlock(ggau.Block{Samples: in, Frame: s.next}); err != nil {
			t.Fatal(err)
		}
		return float64(size*8) / 4 / 1000
	}
	if err := s.Start(ggau.Format{SampleRate: sampleRate, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []float64{32, 16, 64, 24} {
		if want != 32 {
			if err := s.SetBitrate(int(want * 1000)); err != nil {
				t.Fatal(err)
			}
		}
		if got := kbps(); math.Abs(got-want) > want/8 {
			t.Errorf("%.1f kbit/s, want %v", got, want)
		}
	}
	for _, loss := range []float64{0.1, 2, -1, math.NaN()} {
		s.SetLoss(loss)
		if got := kbps(); math.Abs(got-24) > 3 {
			t.Errorf("%.1f kbit/s with a loss of %v", got, loss)
		}
	}
	if s.enc.(opusEncoder).enc.LossRate() != 0 {
		t.Error("the encoder still expects losses")
	}
}

func rms(x []float32) float64 {
	var s float64
	for _, v := range x {
		s += float64(v) * float64(v)
	}
	return math.Sqrt(s / float64(len(x)))
}

func TestOpusRoundTrip(t *testing.T) {
	in := speech(5 * sampleRate)
	ps := opusPackets(t, in, 0)
	var size int
	for _, p := range ps {
		size += len(p.Payload)
		if d := opusDuration(p.Payload); d != frameSize {
			t.Fatalf("duration %d", d)
		}
	}
	if kbps := float64(size) * 8 / 5000; kbps < 24 || kbps > 40 {
		t.Errorf("%.1f kbps", kbps)
	}
	r := NewReceiver(ReceiverConfig{})
	var out []float32
	dst := make([]float32, 480)
	for i, p := range ps {
		r.Push(p, time.Unix(0, int64(i)*20e6))
		for range 2 {
			if _, err := r.ReadFrames(t.Context(), dst); err != nil {
				t.Fatal(err)
			}
			out = append(out, dst...)
		}
	}
	// The best match over a range of delays, over the last three seconds.
	best, at := math.Inf(1), 0
	a := in[2*sampleRate : 4*sampleRate]
	for d := range 100 * ms {
		var e float64
		b := out[2*sampleRate+d:]
		for i := 0; i < len(a); i += 7 {
			v := float64(a[i] - b[i])
			e += v * v
		}
		if e = math.Sqrt(e / float64(len(a)/7)); e < best {
			best, at = e, d
		}
	}
	snr := 20 * math.Log10(rms(a)/best)
	t.Logf("%d packets, %.1f kbps, delay %.1f ms, SNR %.1f dB", len(ps), float64(size)*8/5000, float64(at)/ms, snr)
	if snr < 8 {
		t.Errorf("SNR %.1f dB", snr)
	}
	if s := r.Stats(); s.Concealed != 0 || s.Invalid != 0 {
		t.Errorf("stats %+v", s)
	}
}

func TestOpusConcealment(t *testing.T) {
	ps := opusPackets(t, slices.Repeat(tone[:], 400), 0)
	r := NewReceiver(ReceiverConfig{})
	dst := make([]float32, frameSize)
	var levels []float64
	var jump, last float32
	for i := range 80 {
		if i < 40 {
			r.Push(ps[i], time.Unix(0, int64(i)*20e6))
		}
		if _, err := r.ReadFrames(t.Context(), dst); err != nil {
			t.Fatal(err)
		}
		for _, v := range dst {
			if i > 0 {
				jump = max(jump, v-last, last-v)
			}
			last = v
		}
		levels = append(levels, rms(dst))
	}
	t.Logf("levels from the loss on: %.3f; largest step %.3f", levels[39:50], jump)
	if levels[42] < 0.02 || levels[50] != 0 {
		t.Errorf("levels %.3f", levels[39:])
	}
	if jump > 0.05 { // the tone itself moves by 0.016 per sample
		t.Errorf("a step of %.3f", jump)
	}
}

// Packets come from the network, so nothing in them may crash the receiver.
func FuzzPush(f *testing.F) {
	f.Add([]byte{0xf8, 1, 2, 3}, []byte{0x08, 9, 9})
	f.Add([]byte{0xff, 0x83, 1}, []byte{0x60})
	f.Fuzz(func(t *testing.T, a, b []byte) {
		r := NewReceiver(ReceiverConfig{})
		dst := make([]float32, 960)
		for k := range 12 {
			p := a
			if k%3 == 1 {
				p = b
			}
			r.Push(Packet{uint16(k), uint32(k * frameSize), p}, time.Unix(0, int64(k)*20e6))
			if _, err := r.ReadFrames(t.Context(), dst); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestAllocations(t *testing.T) {
	for _, f := range []ggau.Format{{SampleRate: 48000, Channels: 1}, {SampleRate: 44100, Channels: 2}} {
		s := NewSender(SenderConfig{}, func(Packet) {})
		if err := s.Start(f); err != nil {
			t.Fatal(err)
		}
		in := slices.Repeat(speech(f.SampleRate/50), f.Channels)
		var frame int64
		write := func() {
			if err := s.WriteBlock(ggau.Block{Samples: in, Frame: frame}); err != nil {
				t.Fatal(err)
			}
			frame += int64(len(in) / f.Channels)
		}
		for range 100 {
			write()
		}
		n := testing.AllocsPerRun(500, write)
		t.Logf("sender, %v: %v allocations per packet", f, n)
		if n != 0 {
			t.Error("the sender allocates")
		}
	}
	for _, loss := range []int{0, 10} {
		ps := opusPackets(t, speech(3*sampleRate), 0)
		r := NewReceiver(ReceiverConfig{})
		dst := make([]float32, frameSize)
		ctx := t.Context()
		k := 0
		step := func() {
			if p := ps[k%len(ps)]; loss == 0 || k%loss != 0 {
				p.Sequence, p.Timestamp = uint16(k), uint32(k*frameSize)
				r.Push(p, time.Unix(0, int64(k)*20e6))
			}
			k++
			if _, err := r.ReadFrames(ctx, dst); err != nil {
				t.Fatal(err)
			}
		}
		for range 300 {
			step()
		}
		n := testing.AllocsPerRun(600, step)
		t.Logf("receiver, one packet in %d lost: %v allocations per packet", loss, n)
		if n != 0 {
			t.Error("the receiver allocates")
		}
	}
}

func TestSenderStatsAndReceiverReset(t *testing.T) {
	var sent []Packet
	s := NewSender(SenderConfig{}, func(p Packet) {
		p.Payload = slices.Clone(p.Payload)
		sent = append(sent, p)
	})
	if err := s.Start(ggau.Format{SampleRate: sampleRate, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	in := speech(2 * frameSize)
	if err := s.WriteBlock(ggau.Block{Samples: in[:frameSize], Frame: 0}); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteBlock(ggau.Block{Samples: in[frameSize:], Frame: frameSize + 480, Gap: 480}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	st := s.Stats()
	if st.Packets != int64(len(sent)) || st.Packets < 2 || st.Bytes == 0 || st.Frames != 2*frameSize || st.Gaps != 480 {
		t.Fatalf("unexpected sender stats: %+v (sent=%d)", st, len(sent))
	}

	r := NewReceiver(ReceiverConfig{})
	dst := make([]float32, frameSize)
	for i, p := range sent {
		r.Push(p, time.Unix(0, int64(i)*20e6))
	}
	if _, err := r.ReadFrames(t.Context(), dst); err != nil {
		t.Fatal(err)
	}
	if r.Stats().Received != int64(len(sent)) {
		t.Fatalf("before reset: %+v", r.Stats())
	}
	r.Reset()
	if got := r.Stats(); got != (Stats{}) {
		t.Fatalf("after reset: %+v", got)
	}
	r.Push(sent[0], time.Unix(100, 0))
	if _, err := r.ReadFrames(t.Context(), dst); err != nil {
		t.Fatal(err)
	}
	if r.Stats().Received != 1 {
		t.Fatalf("after reuse: %+v", r.Stats())
	}
}

func BenchmarkSender(b *testing.B) {
	s := NewSender(SenderConfig{}, func(Packet) {})
	if err := s.Start(ggau.Format{SampleRate: 48000, Channels: 1}); err != nil {
		b.Fatal(err)
	}
	in := speech(sampleRate)
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		at := i % 50 * frameSize
		if err := s.WriteBlock(ggau.Block{Samples: in[at : at+frameSize], Frame: int64(i * frameSize)}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReceiver(b *testing.B) {
	ps := opusPackets(b, speech(3*sampleRate), 0)
	r := NewReceiver(ReceiverConfig{})
	dst := make([]float32, frameSize)
	b.ReportAllocs()
	for k := 0; b.Loop(); k++ {
		p := ps[k%len(ps)]
		p.Sequence, p.Timestamp = uint16(k), uint32(k*frameSize)
		r.Push(p, time.Unix(0, int64(k)*20e6))
		if _, err := r.ReadFrames(b.Context(), dst); err != nil {
			b.Fatal(err)
		}
	}
}
