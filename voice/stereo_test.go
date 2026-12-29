package voice

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/ggstaxx/ggau"
)

// twice is a fakeCodec that gives the same audio on both channels.
type twice struct {
	fakeCodec
	buf [maxFrame]float32
}

func (c *twice) both(dst []float32, n int) {
	for i, v := range c.buf[:n] {
		dst[2*i], dst[2*i+1] = v, v
	}
}

func (c *twice) decode(dst []float32, p []byte) (int, error) {
	n, err := c.fakeCodec.decode(c.buf[:], p)
	c.both(dst, n)
	return n, err
}

func (c *twice) conceal(dst []float32) error {
	err := c.fakeCodec.conceal(c.buf[:])
	c.both(dst, frameSize)
	return err
}

// A stereo Receiver does the same as a mono one, whatever the network does.
func TestStereoReceiver(t *testing.T) {
	l := link{seconds: 60, ppm: 150, seed: 3, loss: 0.05, twice: 0.02, swap: 0.05, jitter: uniform(0.05)}
	mono := newReceiver(ReceiverConfig{}, &fakeCodec{})
	stereo := newReceiver(ReceiverConfig{Channels: 2}, &twice{})
	if f := stereo.Format(); f != (ggau.Format{SampleRate: sampleRate, Channels: 2}) {
		t.Fatalf("format %v", f)
	}
	ps := l.packets()
	a, b := make([]float32, 480), make([]float32, 960)
	start := time.Unix(1000, 0)
	for i := range int(l.seconds) * 100 {
		now := 0.0013 + float64(i)/100
		for len(ps) > 0 && ps[0].at <= now {
			at := start.Add(time.Duration(ps[0].at * 1e9))
			mono.Push(ps[0].Packet, at)
			stereo.Push(ps[0].Packet, at)
			ps = ps[1:]
		}
		if n, err := mono.ReadFrames(t.Context(), a); n != 480 || err != nil {
			t.Fatal(n, err)
		}
		if n, err := stereo.ReadFrames(t.Context(), b); n != 480 || err != nil {
			t.Fatal(n, err)
		}
		for j, v := range a {
			if l, r := b[2*j], b[2*j+1]; l != r || math.Abs(float64(l-v)) > 1e-5 {
				t.Fatalf("%.2f s: %v and %v, want %v", now, l, r, v)
			}
		}
	}
	if m, s := mono.Stats(), stereo.Stats(); m != s || m.Concealed == 0 {
		t.Errorf("stats %+v, want %+v", s, m)
	}
}

// A stereo Sender does the same to each channel as a mono one.
func TestStereoSender(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		left, right := speech(rate), wave(rate, 300)
		send := func(ch int, x []float32) (out [][]float32) {
			enc := &recorder{}
			s := NewSender(SenderConfig{Channels: ch}, func(Packet) {})
			s.enc = enc
			if err := s.Start(ggau.Format{SampleRate: rate, Channels: ch}); err != nil {
				t.Fatal(err)
			}
			rng := rand.New(rand.NewPCG(1, 2))
			for at := 0; at < rate; {
				n := min(1+rng.IntN(3000), rate-at)
				b := ggau.Block{Samples: x[at*ch : (at+n)*ch], Frame: int64(at)}
				at += n + rng.IntN(2)*700 // and some is lost
				if err := s.WriteBlock(b); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			return enc.frames
		}
		both := make([]float32, 2*rate)
		for i := range left {
			both[2*i], both[2*i+1] = left[i], right[i]
		}
		l, r, got := send(1, left), send(1, right), send(2, both)
		if len(got) != len(l) || len(l) == 0 {
			t.Fatalf("%d packets, want %d", len(got), len(l))
		}
		for i := range got {
			for j := range frameSize {
				if math.Abs(float64(got[i][2*j]-l[i][j])) > 1e-6 || math.Abs(float64(got[i][2*j+1]-r[i][j])) > 1e-6 {
					t.Fatalf("%d Hz: packet %d differs at %d", rate, i, j)
				}
			}
		}
	}
}

// Any number of channels can be sent, and played, as any other.
func TestChannels(t *testing.T) {
	const n = 2 * sampleRate
	for _, tc := range []struct{ in, sent, out int }{{1, 1, 2}, {1, 2, 1}, {1, 2, 2}, {2, 1, 1}, {2, 2, 1}, {2, 2, 2}} {
		x := make([]float32, n*tc.in)
		for i := range n {
			at := 2 * math.Pi * float64(i) / sampleRate
			x[i*tc.in] = float32(0.4 * math.Sin(440*at))
			if tc.in == 2 {
				x[2*i+1] = float32(0.4 * math.Sin(1000*at))
			}
		}
		var ps []Packet
		s := NewSender(SenderConfig{Channels: tc.sent}, func(p Packet) {
			p.Payload = slices.Clone(p.Payload)
			ps = append(ps, p)
		})
		if err := s.Start(ggau.Format{SampleRate: sampleRate, Channels: tc.in}); err != nil {
			t.Fatal(err)
		}
		if err := s.WriteBlock(ggau.Block{Samples: x}); err != nil {
			t.Fatal(err)
		}
		r := NewReceiver(ReceiverConfig{Channels: tc.out})
		buf := make([]float32, frameSize*tc.out)
		var out []float32
		for i, p := range ps {
			r.Push(p, time.Unix(0, int64(i)*20e6))
			if _, err := r.ReadFrames(t.Context(), buf); err != nil {
				t.Fatal(err)
			}
			if i > 50 {
				out = append(out, buf...)
			}
		}
		apart := tc.in == 2 && tc.sent == 2 && tc.out == 2
		for c := range tc.out {
			a, b := level(out, c, tc.out, 440), level(out, c, tc.out, 1000)
			var wantA, wantB float64
			switch {
			case tc.in == 1:
				wantA = 0.4
			case !apart:
				wantA, wantB = 0.2, 0.2
			case c == 0:
				wantA = 0.4
			default:
				wantB = 0.4
			}
			if math.Abs(a-wantA) > 0.02 || math.Abs(b-wantB) > 0.02 {
				t.Errorf("%+v, channel %d: %.3f of one tone and %.3f of the other, want %v and %v", tc, c, a, b, wantA, wantB)
			}
		}
	}
	s := NewSender(SenderConfig{Channels: 3}, func(Packet) {})
	if err := s.Start(ggau.Format{SampleRate: sampleRate, Channels: 2}); err == nil {
		t.Error("3 channels are accepted")
	}
}

// level is how much of a tone one channel has.
func level(x []float32, c, ch int, hz float64) float64 {
	var re, im float64
	for i := c; i < len(x); i += ch {
		a := 2 * math.Pi * hz * float64(i/ch) / sampleRate
		re += float64(x[i]) * math.Cos(a)
		im += float64(x[i]) * math.Sin(a)
	}
	return math.Hypot(re, im) * 2 / float64(len(x)/ch)
}
