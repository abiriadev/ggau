package voice

import (
	"encoding/binary"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

func TestBound(t *testing.T) {
	nan, inf := float32(math.NaN()), float32(math.Inf(1))
	x := []float32{0.5, -1, 1, 1.01, -3e6}
	if !bound(x) || !slices.Equal(x, []float32{0.5, -1, 1, 1, -1}) {
		t.Errorf("got %v", x)
	}
	x = []float32{nan, 0.5, inf, -inf, 9}
	if bound(x) || !slices.Equal(x, []float32{0, 0.5, 0, 0, 1}) {
		t.Errorf("got %v", x)
	}
}

// Whatever a peer sends, its samples stay in range, and good packets sound
// right again afterwards.
func TestHostilePackets(t *testing.T) {
	good := opusPackets(t, slices.Repeat(tone[:], 400), 0)
	rng := rand.New(rand.NewPCG(1, 1))
	r := NewReceiver(ReceiverConfig{})
	dst := make([]float32, frameSize)
	full := 0
	for k := range 600 {
		p := good[k%len(good)]
		p.Sequence, p.Timestamp = uint16(k), uint32(k*frameSize)
		if k < 500 {
			p.Payload = make([]byte, 80)
			for i := range p.Payload {
				p.Payload[i] = byte(rng.Uint32())
			}
			p.Payload[0] = 0xf8
		}
		r.Push(p, time.Unix(0, int64(k)*20e6))
		if _, err := r.ReadFrames(t.Context(), dst); err != nil {
			t.Fatal(err)
		}
		for _, v := range dst {
			// The resampler's filter may overshoot a little.
			if !(v >= -1.5 && v <= 1.5) {
				t.Fatalf("packet %d: sample %v", k, v)
			}
			if v == 1 || v == -1 {
				full++
			}
		}
	}
	if full == 0 {
		t.Error("the packets were not loud enough to test anything")
	}
	if l := rms(dst); l < 0.19 || l > 0.23 {
		t.Errorf("level %.3f after 100 good packets, want 0.21", l)
	}
}

// Speech without pauses, where only whole pitch periods can change the delay.
// The jitter begins after a minute, so the delay has to grow.
func TestSteadySpeech(t *testing.T) {
	long(t)
	for _, jitter := range []float64{0.020, 0.030, 0.040, 0.060} {
		for _, ppm := range []float64{-1000, -500, -50, 0, 50} {
			t.Run("", func(t *testing.T) {
				t.Parallel()
				const begin, settled = 60, 120
				var before Stats
				changes := 0
				adjusted := true
				res, _ := link{
					seconds: 900, ppm: ppm, seed: 2, steady: true,
					jitter: func(r *rand.Rand, sent float64) float64 {
						if sent < begin {
							return 0
						}
						return r.Float64() * jitter
					},
					at: func(now float64, r *Receiver) {
						if now < settled {
							before = r.stats
							return
						}
						if r.since == 0 && !adjusted {
							changes++
						}
						adjusted = r.since == 0
					},
				}.run(t)
				under, late := res.Underruns-before.Underruns, res.Late-before.Late
				t.Logf("| %5.0f | %2.0f | %2.0f | %2.0f | %2d | %2d | %d | %d | %2d |", ppm, jitter*1000,
					res.mean, res.most, before.Underruns, before.Late, under, late, changes)
				if under > 0 || late > 0 {
					t.Errorf("%d underruns and %d late packets after settling", under, late)
				}
				if changes > 26 { // two per minute
					t.Errorf("the speech was stretched %d times", changes)
				}
			})
		}
	}
}

// The talker is silent and nobody reads for a while. The new speech must not
// be taken for old.
func TestReaderAwayInPause(t *testing.T) {
	for _, away := range []int{0, 50, 150, 500} {
		c := newCall()
		c.talk(t, 300, true)
		seq := c.k
		for range 50 {
			c.k++
			c.read(t)
		}
		c.k += away
		dec := c.r.dec.(*fakeCodec)
		before, first := dec.decoded, -1
		for i := range 100 {
			p := c.packet(c.k)
			p.Sequence = uint16(seq + i)
			c.r.Push(p, time.Unix(0, 0).Add(time.Duration(c.k)*20*time.Millisecond))
			c.k++
			if c.read(t) > 0.05 && first < 0 {
				first = i
			}
		}
		s := c.r.Stats()
		if missed := 100 - (dec.decoded - before); first > 3 || missed > 3 || s.Skipped+s.Late+s.Lost > 0 {
			t.Errorf("away for %d packets: sound after %d, %d not played, %+v", away, first, missed, s)
		}
	}
}

// Packets that took a much slower path come together with current ones.
func TestVeryOldPackets(t *testing.T) {
	for _, n := range []int{1, 2, 5} {
		for _, behind := range []int{55, 70, 80, 150, 600} {
			c := newCall()
			c.talk(t, 200, true)
			c.k += n
			c.talk(t, behind, true)
			dec := c.r.dec.(*fakeCodec)
			before := dec.decoded
			for i := range n {
				c.push(200+i, time.Duration(c.k)*20*time.Millisecond)
			}
			quiet := 0
			for range 20 {
				if c.talk(t, 1, true) < 0.25 {
					quiet++
				}
			}
			s := c.r.Stats()
			if dec.resets > 0 || dec.decoded-before < 20 || quiet > 0 || s.Late != int64(n) || s.Lost != 0 {
				t.Errorf("%d packets, %d behind: %d resets, %d of 20 played, %d quiet, %+v",
					n, behind, dec.resets, dec.decoded-before, quiet, s)
			}
		}
	}
}

// A sender that starts over at zero looks like a source of very old packets.
func TestRestartAtZero(t *testing.T) {
	for _, before := range []int{100, 500, 1500} {
		c := newCall()
		c.talk(t, before, true)
		dec := c.r.dec.(*fakeCodec)
		played := dec.decoded
		for i := range 100 {
			c.push(i, time.Duration(before+i)*20*time.Millisecond)
			c.read(t)
		}
		if missed := 100 - (dec.decoded - played); dec.resets != 1 || missed > 10 {
			t.Errorf("after %d packets: %d resets, %d of 100 not played", before, dec.resets, missed)
		}
	}
}

// sizedCodec is a fakeCodec whose packets have another length.
type sizedCodec struct {
	fakeCodec
	size int
	bad  int64 // position of a packet that does not decode
}

func (c *sizedCodec) duration([]byte) int { return c.size }

func (c *sizedCodec) decode(dst []float32, p []byte) (int, error) {
	pos := int64(binary.LittleEndian.Uint64(p))
	if pos == c.bad && pos > 0 {
		p[8] = 9
	}
	var x [frameSize]float32
	if _, err := c.fakeCodec.decode(x[:], p); err != nil {
		return 0, err
	}
	c.pos = pos + int64(c.size)
	if c.size > frameSize {
		for i := range c.size {
			dst[i] = tone[(pos+int64(i))%int64(len(tone))]
		}
		return c.size, nil
	}
	return copy(dst[:c.size], x[:]), nil
}

// The delay has to come down again after ten seconds of stalls, whatever the
// length of the packets.
func TestPacketLengths(t *testing.T) {
	long(t)
	for _, size := range []int{120, 240, 480, 960, 1920, 2880} {
		dec := &sizedCodec{size: size}
		dec.bad = int64(50 * sampleRate / size * size)
		r := newReceiver(ReceiverConfig{}, dec)
		dst := make([]float32, 480)
		length := float64(size) / sampleRate
		var most, jump, last float32
		k := 0
		var peak time.Duration
		for i := range 8000 {
			now := float64(i)*0.01 + 0.0013
			for {
				at := float64(k+1) * length
				if at > 10 && at < 20 {
					at += 0.15 - math.Mod(at, 0.15)
				}
				if at > now {
					break
				}
				p := Packet{uint16(k), uint32(k * size), fakePayload(int64(k*size), true)}
				r.Push(p, time.Unix(0, int64(at*1e9)))
				k++
			}
			if _, err := r.ReadFrames(t.Context(), dst); err != nil {
				t.Fatal(err)
			}
			if i == 2000 {
				peak = r.Stats().Delay
			}
			for _, v := range dst {
				if i > 7000 {
					most, jump = max(most, v), max(jump, v-last, last-v)
				}
				last = v
			}
		}
		s := r.Stats()
		t.Logf("%5.1f ms: delay %v, then %v, target %v, late %d, skipped %d", float64(size)/ms, peak, s.Delay, s.Target, s.Late, s.Skipped)
		if s.Delay-s.Target > 25*time.Millisecond || s.Target > 40*time.Millisecond {
			t.Errorf("%v ms: delay %v, target %v", float64(size)/ms, s.Delay, s.Target)
		}
		if s.Invalid != 1 {
			t.Errorf("%v ms: %d invalid packets, want 1", float64(size)/ms, s.Invalid)
		}
		if most < 0.29 || jump > 0.03 {
			t.Errorf("%v ms: peak %.2f, largest step %.3f", float64(size)/ms, most, jump)
		}
	}
}
