package voice

import (
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"
)

// long marks tests that simulate much audio on one goroutine, where the race
// detector would find nothing and take minutes.
func long(t *testing.T) {
	if raceEnabled {
		t.Skip("slow under the race detector")
	}
}

func TestNetworks(t *testing.T) {
	long(t)
	const ms = 0.001
	tail := func(mean float64) func(*rand.Rand, float64) float64 {
		return func(r *rand.Rand, _ float64) float64 { return r.ExpFloat64() * mean }
	}
	stall := func(length float64) func(*rand.Rand, float64) float64 {
		// Every 10 s nothing gets through, and then everything at once.
		return func(r *rand.Rand, sent float64) float64 {
			return max(0, length-math.Mod(sent, 10)) + r.Float64()*5*ms
		}
	}
	for _, c := range []struct {
		name  string
		link  link
		delay float64 // most allowed on average, in ms
		extra float64 // most audio concealed beyond what the network lost, in ms per minute
		late  int64
	}{
		{"constant", link{}, 25, 0, 0},
		{"constant, 20 ms reads", link{block: 960}, 36, 0, 0},
		{"jitter 5 ms", link{jitter: uniform(5 * ms)}, 27, 0, 0},
		{"jitter 20 ms", link{jitter: uniform(20 * ms)}, 42, 0, 0},
		{"jitter 60 ms", link{jitter: uniform(60 * ms)}, 80, 0, 0},
		{"jitter 20 ms, long tail", link{jitter: tail(20 * ms)}, 100, 1200, 200},
		{"loss 1%", link{jitter: uniform(5 * ms), loss: 0.01}, 27, 0, 0},
		{"loss 5%", link{jitter: uniform(5 * ms), loss: 0.05}, 27, 0, 0},
		{"loss 20%", link{jitter: uniform(5 * ms), loss: 0.20}, 27, 0, 0},
		{"loss 20%, jitter 60 ms", link{jitter: uniform(60 * ms), loss: 0.20}, 80, 0, 0},
		{"stalls of 60 ms", link{jitter: stall(60 * ms)}, 30, 500, 60},
		{"stalls of 150 ms", link{jitter: stall(150 * ms)}, 45, 900, 80},
		{"reordering 5%", link{jitter: uniform(5 * ms), swap: 0.05}, 50, 0, 0},
		{"duplicates 10%", link{jitter: uniform(5 * ms), twice: 0.10}, 27, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			c.link.seconds, c.link.seed = 180, 7
			res, _ := c.link.run(t)
			t.Logf("| %-22s | %2.0f | %3.0f | %3.0f | %4d | %4d | %3d | %3d | %4.1f | %2.0f |", c.name,
				res.mean, res.most, res.Target.Seconds()*1000, res.Underruns, res.Lost, res.Late, res.Duplicate, res.Concealed.Seconds(), res.early)
			if res.mean > c.delay {
				t.Errorf("mean delay %.1f ms, want at most %.0f", res.mean, c.delay)
			}
			// Allow one frame, for a loss whose packet is still to come.
			extra := res.Concealed - time.Duration(res.Lost)*20*time.Millisecond
			if most := time.Duration(c.extra*3)*time.Millisecond + 20*time.Millisecond; extra > most {
				t.Errorf("concealed %v more than was lost, want at most %v", extra, most)
			}
			if res.Late > c.late {
				t.Errorf("%d packets late, want at most %d", res.Late, c.late)
			}
			if res.early > 40 {
				t.Errorf("pitch off by %.0f ppm", res.early)
			}
			if c.link.twice > 0 != (res.Duplicate > 0) {
				t.Errorf("%d duplicates", res.Duplicate)
			}
			if c.link.loss == 0 && res.Lost != 0 {
				t.Errorf("%d packets lost on a network that loses none", res.Lost)
			}
			// The talk starts just before both counters wrap.
			if got := res.Received + res.Skipped; got != int64(res.sent) && int64(res.sent)-got > 10 {
				t.Errorf("received %d of %d", got, res.sent)
			}
		})
	}
}

func TestDrift(t *testing.T) {
	long(t)
	for _, c := range []struct {
		jitter float64
		block  int
		steady bool
	}{{0, 480, false}, {0, 960, false}, {0.020, 480, false}, {0, 480, true}, {0.020, 480, true}, {0.060, 480, true}} {
		for _, ppm := range []float64{-500, -200, -50, 50, 200, 500} {
			t.Run("", func(t *testing.T) {
				t.Parallel()
				res, _ := link{seconds: 1800, ppm: ppm, seed: 3, block: c.block, steady: c.steady, jitter: uniform(c.jitter)}.run(t)
				t.Logf("| %5v | %4.0f | %2.0f | %2d | %4.0f | %2.0f | %2.0f | %d | %d | %2.0f | %3.0f |", c.steady, ppm, c.jitter*1000, c.block/48,
					res.Drift*1e6, res.mean, res.most, res.Underruns, res.Late, res.pitch, res.early)
				if math.Abs(res.Drift*1e6-ppm) > 10 {
					t.Errorf("drift %.1f ppm, want %.0f", res.Drift*1e6, ppm)
				}
				if res.pitch > 70 {
					t.Errorf("pitch off by %.0f ppm after settling", res.pitch)
				}
				if res.Underruns > 0 || res.Late > 0 || res.Lost > 0 {
					t.Errorf("underruns %d, late %d, lost %d", res.Underruns, res.Late, res.Lost)
				}
				most := 35 + 1000*(c.jitter+float64(c.block)/sampleRate)
				if c.steady {
					most += 15 // up to 20 ms too much is only removed in pauses
				}
				if res.most > most {
					t.Errorf("delay up to %.0f ms, want at most %.0f", res.most, most)
				}
			})
		}
	}
}

// Late packets must change the delay and not the pitch.
func TestBurstKeepsPitch(t *testing.T) {
	long(t)
	for _, length := range []float64{0.5, 3, 20} {
		res, _ := link{
			seconds: 900, ppm: 100, seed: 5,
			jitter: func(r *rand.Rand, sent float64) float64 {
				d := r.Float64() * 0.010
				if sent > 600 && sent < 600+length {
					d += 0.080
				}
				return d
			},
		}.run(t)
		before := res.drifts[590:600]
		var moved float64
		for _, d := range res.drifts[600:] {
			moved = max(moved, math.Abs(d-before[0])*1e6)
		}
		t.Logf("burst of %4.1f s: drift moved %.1f ppm, pitch error %.0f ppm, delay up to %.0f ms, late %d, concealed %v",
			length, moved, res.pitch, res.most, res.Late, res.Concealed)
		if moved > 10 {
			t.Errorf("drift moved by %.1f ppm", moved)
		}
	}
}

func TestPausedSender(t *testing.T) {
	const from, to = 1000, 1100 // 2 s
	for _, c := range []struct {
		name string
		link link
	}{
		{"time goes on", link{edit: func(k int, p *wire) bool {
			if k >= to {
				p.Sequence -= to - from
			}
			return k < from || k >= to
		}}},
		{"time stops", link{edit: func(k int, p *wire) bool {
			if k >= from {
				p.Sequence -= to - from
				p.Timestamp -= (to - from) * frameSize
			}
			return k < from || k >= to
		}}},
		{"time stops briefly", link{edit: func(k int, p *wire) bool {
			if k >= from {
				p.Sequence -= 15
				p.Timestamp -= 15 * frameSize
			}
			return k < from || k >= from+15
		}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var silent, atResume bool
			var resumed float64
			c.link.seconds, c.link.jitter, c.link.steady, c.link.seed = 40, uniform(0.010), true, 1
			c.link.at = func(now float64, r *Receiver) {
				if now > 20.5 && now < 21.9 {
					silent = silent || r.quiet
				}
				if silent && !r.quiet && !atResume {
					atResume, resumed = true, now
				}
			}
			res, r := c.link.run(t)
			if atResume {
				t.Logf("resumed %.0f ms after the first new packet was sent", (resumed-float64(to+1)*0.020)*1000)
			}
			t.Logf("delay %.0f ms, lost %d, late %d, concealed %v, underruns %d",
				res.Delay.Seconds()*1000, res.Lost, res.Late, res.Concealed, res.Underruns)
			if res.Lost+res.Late+res.Skipped > 0 {
				t.Errorf("lost %d, late %d, skipped %d", res.Lost, res.Late, res.Skipped)
			}
			if res.Underruns != 1 || res.Concealed != 120*time.Millisecond {
				t.Errorf("%d underruns, concealed %v; want one that fades out", res.Underruns, res.Concealed)
			}
			if d := res.Delay - res.Target; d.Abs() > 15*time.Millisecond {
				t.Errorf("delay %v, target %v", res.Delay, res.Target)
			}
			if math.Abs(r.pull) > 20e-6 {
				t.Errorf("the pause was taken for a drift of %.0f ppm", r.pull*1e6)
			}
		})
	}
}

func TestSenderRestart(t *testing.T) {
	const from = 1000
	for _, gap := range []int{0, 25, 200} {
		var played int
		res, r := link{
			seconds: 40, jitter: uniform(0.010), steady: true,
			edit: func(k int, p *wire) bool {
				if k >= from {
					p.Sequence = uint16(k - from + 12345)
					p.Timestamp = uint32(987654321 + k*frameSize)
				}
				return k < from || k >= from+gap
			},
			at: func(now float64, r *Receiver) { played = r.dec.(*fakeCodec).decoded },
		}.run(t)
		t.Logf("gap of %d packets: delay %v, target %v, lost %d, late %d, concealed %v, played %d of %d",
			gap, res.Delay, res.Target, res.Lost, res.Late, res.Concealed, played, res.sent)
		if n := r.dec.(*fakeCodec).resets; n != 1 {
			t.Errorf("decoder reset %d times, want once", n)
		}
		if missed := res.sent - played; missed > 6 { // two to notice, the rest still buffered
			t.Errorf("%d packets not played", missed)
		}
		if d := res.Delay - res.Target; d.Abs() > 20*time.Millisecond {
			t.Errorf("delay %v, target %v", res.Delay, res.Target)
		}
	}
}

func TestStrayPacketIsIgnored(t *testing.T) {
	res, r := link{
		seconds: 20,
		edit: func(k int, p *wire) bool {
			if k%100 == 50 {
				p.Sequence += 20000
				p.Timestamp += 1 << 30
			}
			return true
		},
	}.run(t)
	if n := r.dec.(*fakeCodec).resets; n != 0 || res.Lost != 10 {
		t.Errorf("%d resets, %d lost; want 0 and 10", n, res.Lost)
	}
}

// A route that becomes slower or faster for good.
func TestRouteChange(t *testing.T) {
	long(t)
	for _, step := range []float64{-0.030, 0.030, 0.120} {
		res, r := link{
			seconds: 120,
			jitter: func(rng *rand.Rand, sent float64) float64 {
				d := 0.030 + rng.Float64()*0.005
				if sent > 60 {
					d += step
				}
				return d
			},
		}.run(t)
		t.Logf("step %4.0f ms: delay %v, target %v, late %d, concealed %v, up to %.0f ms",
			step*1000, res.Delay, res.Target, res.Late, res.Concealed, res.most)
		if d := res.Delay - res.Target; d.Abs() > 10*time.Millisecond || res.Target > 20*time.Millisecond {
			t.Errorf("delay %v, target %v", res.Delay, res.Target)
		}
		if res.Late > 15 {
			t.Errorf("%d late", res.Late)
		}
		if math.Abs(r.pull) > 20e-6 {
			t.Errorf("the step was taken for a drift of %.0f ppm", r.pull*1e6)
		}
	}
}

// call pushes one packet per 20 ms and reads whenever the test says so.
type call struct {
	r    *Receiver
	k    int
	dst  []float32
	loud bool
}

func newCall() *call {
	return &call{r: newReceiver(ReceiverConfig{}, &fakeCodec{}), dst: make([]float32, frameSize), loud: true}
}

func (c *call) packet(k int) Packet {
	return Packet{uint16(k), uint32(k * frameSize), fakePayload(int64(k)*frameSize, c.loud)}
}

func (c *call) push(k int, at time.Duration) { c.r.Push(c.packet(k), time.Unix(0, 0).Add(at)) }

func (c *call) read(t testing.TB) float32 {
	t.Helper()
	if n, err := c.r.ReadFrames(t.Context(), c.dst); n != len(c.dst) || err != nil {
		t.Fatalf("ReadFrames = %d, %v", n, err)
	}
	return max(slices.Max(c.dst), -slices.Min(c.dst))
}

func (c *call) talk(t testing.TB, packets int, read bool) (peak float32) {
	for range packets {
		c.push(c.k, time.Duration(c.k)*20*time.Millisecond)
		c.k++
		if read {
			peak = c.read(t)
		}
	}
	return peak
}

func TestSilence(t *testing.T) {
	c := newCall()
	if p := c.read(t); p != 0 {
		t.Errorf("peak %v before the first packet", p)
	}
	if p := c.talk(t, 50, true); p < 0.25 {
		t.Errorf("peak %v while talking", p)
	}
	var peaks []float32
	for range 12 {
		peaks = append(peaks, c.read(t))
	}
	if !slices.IsSortedFunc(peaks[2:], func(a, b float32) int { return -int(math.Copysign(1, float64(a-b))) * btoi(a != b) }) {
		t.Errorf("concealment does not fade: %v", peaks)
	}
	if peaks[11] != 0 {
		t.Errorf("still sounding after the talker stopped: %v", peaks)
	}
	s := c.r.Stats()
	if s.Lost != 0 || s.Underruns != 1 {
		t.Errorf("stats %+v", s)
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// The output device went away for 5 s while the talker went on.
func TestReaderStall(t *testing.T) {
	c := newCall()
	c.talk(t, 500, true)
	c.talk(t, 250, false)
	if n := c.r.last - c.r.head + 1; n > slots {
		t.Errorf("%d packets held", n)
	}
	c.talk(t, 10, true)
	s := c.r.Stats()
	t.Logf("skipped %d, delay %v, target %v", s.Skipped, s.Delay, s.Target)
	if s.Skipped < 240 || s.Lost != 0 {
		t.Errorf("skipped %d, lost %d", s.Skipped, s.Lost)
	}
	if s.Delay-s.Target > 30*time.Millisecond {
		t.Errorf("delay %v after the stall, target %v", s.Delay, s.Target)
	}
	c.talk(t, 500, true)
	if s := c.r.Stats(); s.Underruns > 1 || s.Delay-s.Target > 25*time.Millisecond {
		t.Errorf("not recovered: %+v", s)
	}
}

// The network is down for 5 s while the talker goes on.
func TestOutage(t *testing.T) {
	c := newCall()
	c.talk(t, 500, true)
	for range 250 {
		c.k++
		c.read(t)
	}
	c.talk(t, 100, true)
	s := c.r.Stats()
	if s.Lost != 250 || s.Skipped != 0 || s.Late != 0 || s.Underruns != 1 {
		t.Errorf("stats %+v", s)
	}
}

func TestCounts(t *testing.T) {
	c := newCall()
	c.push(1, 0)
	c.push(0, 5*time.Millisecond) // reordered at the start, still in time
	c.k = 2
	c.talk(t, 20, true)
	c.push(10, 420*time.Millisecond)
	c.r.Push(Packet{Payload: []byte("bad")}, time.Time{})
	c.r.Push(Packet{}, time.Time{})
	if s := c.r.Stats(); s.Lost != 0 || s.Late != 0 || s.Duplicate != 1 || s.Invalid != 2 || s.Received != 23 {
		t.Errorf("stats %+v", s)
	}
	// A packet that is given up on and then comes after all.
	missed := c.k
	c.k++
	c.talk(t, 5, true)
	if s := c.r.Stats(); s.Lost != 1 {
		t.Errorf("lost %d, want 1", s.Lost)
	}
	c.push(missed, time.Duration(c.k)*20*time.Millisecond)
	c.push(missed, time.Duration(c.k)*20*time.Millisecond)
	if s := c.r.Stats(); s.Lost != 0 || s.Late != 1 || s.Duplicate != 2 {
		t.Errorf("stats %+v", s)
	}
}

func TestCorruptPacketIsConcealed(t *testing.T) {
	c := newCall()
	c.talk(t, 20, true)
	p := c.packet(c.k)
	p.Payload[8] = 9
	c.r.Push(p, time.Unix(0, 0).Add(time.Duration(c.k)*20*time.Millisecond))
	c.k++
	c.talk(t, 20, true)
	if s := c.r.Stats(); s.Invalid != 1 || s.Concealed != 20*time.Millisecond || s.Lost != 0 {
		t.Errorf("stats %+v", s)
	}
}

func TestConcurrentUse(t *testing.T) {
	r := NewReceiver(ReceiverConfig{MinDelay: 20 * time.Millisecond})
	var wg sync.WaitGroup
	for g := range 3 {
		wg.Go(func() {
			for k := g; k < 600; k += 3 {
				r.Push(Packet{uint16(k), uint32(k * frameSize), []byte{0xf8, 1, 2, 3}}, time.Unix(0, int64(k)*20e6))
				r.Stats()
			}
		})
	}
	wg.Go(func() {
		dst := make([]float32, 480)
		for range 1000 {
			if _, err := r.ReadFrames(t.Context(), dst); err != nil {
				t.Error(err)
			}
		}
	})
	wg.Wait()
	if s := r.Stats(); s.Received != 600 {
		t.Errorf("received %d", s.Received)
	}
}
