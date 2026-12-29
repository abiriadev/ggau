package voice

import (
	"cmp"
	"encoding/binary"
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

const toneHz = 400

var tone = func() (t [sampleRate / toneHz]float32) {
	for i := range t {
		t[i] = float32(0.3 * math.Sin(2*math.Pi*float64(i)/float64(len(t))))
	}
	return t
}()

// fakeCodec carries the position in a steady tone instead of audio, so tests
// can tell which moment of the talker's speech is playing.
type fakeCodec struct {
	pos  int64
	loud bool

	decoded, resets int
}

func fakePayload(pos int64, loud bool) []byte {
	p := binary.LittleEndian.AppendUint64(nil, uint64(pos))
	if loud {
		return append(p, 1)
	}
	return append(p, 0)
}

func (c *fakeCodec) duration(p []byte) int {
	if len(p) != 9 {
		return 0
	}
	return frameSize
}

func (c *fakeCodec) decode(dst []float32, p []byte) (int, error) {
	if p[8] > 1 {
		return 0, errors.New("corrupt")
	}
	c.decoded++
	c.pos, c.loud = int64(binary.LittleEndian.Uint64(p)), p[8] == 1
	return frameSize, c.conceal(dst)
}

func (c *fakeCodec) conceal(dst []float32) error {
	if !c.loud {
		clear(dst[:frameSize])
	} else {
		for i := range frameSize {
			dst[i] = tone[(c.pos+int64(i))%int64(len(tone))]
		}
	}
	c.pos += frameSize
	return nil
}

func (c *fakeCodec) redundant([]byte) bool { return false }

func (c *fakeCodec) recover([]float32, []byte) error { return errors.New("no copy") }

func (c *fakeCodec) reset() { c.resets++; c.pos, c.loud = 0, false }

// link is a simulated call: a talker with its own clock, a network and a
// reader whose clock is the reference. Times are in seconds.
type link struct {
	seconds float64
	ppm     float64 // talker's clock against the reader's
	block   int     // frames per read
	seed    uint64
	steady  bool // talk without pauses

	jitter func(*rand.Rand, float64) float64 // extra delay of a packet sent at a time
	loss   float64
	twice  float64                        // share of duplicates
	swap   float64                        // share held back by 25 ms
	edit   func(k int, p *wire) bool      // changes a packet, or drops it
	at     func(now float64, r *Receiver) // called after each read
}

type wire struct {
	Packet
	sent, at float64
}

type result struct {
	Stats
	sent       int
	underruns  int64     // after the first 5 s
	mean, most float64   // ms from the network's fastest delivery to playback
	pitch      float64   // largest error in ppm against the talker, after settling
	early      float64   // the same before
	drifts     []float64 // applied, once per second
}

const (
	networkDelay = 0.040
	settle       = 300 // seconds until the drift must be known
)

func (l link) packets() []wire {
	rng := rand.New(rand.NewPCG(l.seed, 1))
	var ps []wire
	period := 0.020 / (1 + l.ppm*1e-6)
	for k := range int(l.seconds / period) {
		sent := float64(k+1) * period
		loud := l.steady || k%250 < 200 // 4 s of speech, 1 s of pause
		p := wire{sent: sent,
			Sequence:  uint16(65000 + k),
			Timestamp: uint32(k*frameSize) - 48000,
			Payload:   fakePayload(int64(k)*frameSize, loud)}
		d := networkDelay
		if l.jitter != nil {
			d += l.jitter(rng, sent)
		}
		if rng.Float64() < l.swap {
			d += 0.025
		}
		p.at = sent + d
		if rng.Float64() < l.loss || l.edit != nil && !l.edit(k, &p) {
			continue
		}
		ps = append(ps, p)
		if rng.Float64() < l.twice {
			p.at += 0.003
			ps = append(ps, p)
		}
	}
	slices.SortStableFunc(ps, func(a, b wire) int { return cmp.Compare(a.at, b.at) })
	return ps
}

func (l link) run(t testing.TB) (result, *Receiver) {
	t.Helper()
	if l.block == 0 {
		l.block = 480
	}
	r := newReceiver(ReceiverConfig{}, &fakeCodec{})
	start := time.Unix(1000, 0)
	ps := l.packets()
	res := result{sent: len(ps)}
	buf := make([]float32, l.block)
	meter := pitchMeter{want: toneHz * (1 + l.ppm*1e-6)}
	var sum float64
	var n int
	var before int64
	for i := 0; ; i++ {
		// A read that never lines up exactly with the packets.
		now := 0.0013 + float64(i*l.block)/sampleRate
		if now > l.seconds {
			break
		}
		for len(ps) > 0 && ps[0].at <= now {
			r.Push(ps[0].Packet, start.Add(time.Duration(ps[0].at*1e9)))
			ps = ps[1:]
		}
		if k, err := r.ReadFrames(t.Context(), buf); k != len(buf) || err != nil {
			t.Fatalf("ReadFrames = %d, %v", k, err)
		}
		if now < 5 {
			before = r.stats.Underruns
		}
		meter.late = now > settle
		meter.add(buf)
		if i%(sampleRate/l.block) == 0 {
			res.drifts = append(res.drifts, r.pull)
		}
		if l.at != nil {
			l.at(now, r)
		}
		if c := r.dec.(*fakeCodec); !r.quiet && c.decoded > 0 && now > 5 {
			// The end of this read against the moment it was captured.
			media := float64(c.pos) - float64(len(r.pcm)) - r.rs.Delay()
			captured := media / sampleRate / (1 + l.ppm*1e-6)
			d := (now + float64(l.block)/sampleRate - captured - 0.020 - networkDelay) * 1000
			sum += d
			n++
			res.most = max(res.most, d)
		}
	}
	res.Stats = r.Stats()
	res.underruns = res.Underruns - before
	res.mean = sum / float64(max(n, 1))
	res.pitch, res.early = meter.after, meter.before
	return res, r
}

// pitchMeter measures the tone over runs of about a second, between splices.
type pitchMeter struct {
	want          float64
	late          bool
	before, after float64 // largest error in ppm

	pos         float64
	prev        float32
	last, first float64
	n           int
}

func (m *pitchMeter) add(x []float32) {
	period := sampleRate / m.want
	for _, v := range x {
		if m.prev < 0 && v >= 0 {
			at := m.pos - float64(v/(v-m.prev))
			if math.Abs(at-m.last-period) > period*0.005 {
				m.n, m.first = 0, at
			} else if m.n++; m.n == toneHz {
				e := math.Abs(period*float64(m.n)/(at-m.first)-1) * 1e6
				if m.late {
					m.after = max(m.after, e)
				} else {
					m.before = max(m.before, e)
				}
				m.n, m.first = 0, at
			}
			m.last = at
		}
		m.prev = v
		m.pos++
	}
}

func uniform(most float64) func(*rand.Rand, float64) float64 {
	return func(r *rand.Rand, _ float64) float64 { return r.Float64() * most }
}
