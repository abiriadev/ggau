// Package denoise takes background noise out of recorded speech: fans,
// keyboards, street noise. It is a sink between a recorder and what is to
// receive the clean sound, which may be a call or a file:
//
//	d := denoise.New(voice.NewSender(voice.SenderConfig{}, send))
//	rec, err := call.Record(ctx, d)
//
// It uses the neural network of RNNoise, whose weights add about 3.5 MB to the
// program. Only speech gets through; music does not.
//
// A channel takes about 3 % of a server's core where the network runs on vector
// instructions (AVX2, or the dot product of ARMv8.2), and several times that
// elsewhere. In a browser it takes more than half of the only thread, which is
// too much for a call.
package denoise

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	rnnoise "github.com/VoiceBlender/rnnoise-go"
	"github.com/VoiceBlender/rnnoise-go/model"
	"github.com/ggstaxx/ggau"
)

// The network is trained on samples of this size.
const fullScale = 32768

// staleAfter is how long Speech holds when no more audio comes.
const staleAfter = 500 * time.Millisecond

var weights = sync.OnceValues(model.Load)

// Denoiser is a [ggau.Sink] that passes on what it gets without the noise. The
// sound comes out about 30 ms later, but on the same frames and with the same
// times. Each channel is cleaned by itself; for a microphone one is enough.
type Denoiser struct {
	next   ggau.Sink
	off    atomic.Bool
	speech atomic.Uint32 // float32 bits
	heard  atomic.Int64  // when speech was set, since origin
	origin time.Time

	format   ggau.Format
	channels []channel
	hop      int // frames that go through the network at once
	delay    int // frames that the network's output is late
	out      []float32
	mix      float32 // of the clean sound at the end of the last hop
	failed   bool    // next returned an error

	// The current run of audio without a gap.
	began  bool
	epoch  int
	times  []stamp // of the blocks that are still inside, the oldest first
	end    int64   // the frame after the last one received
	at     int64   // the next frame to pass on
	gap    int64   // to report before it
	filled int     // frames waiting in channel.in
	skip   int     // frames of output that come before the first of the run
}

// stamp is when a frame was recorded.
type stamp struct {
	frame int64
	time  time.Time
}

type channel struct {
	net     *rnnoise.Denoiser
	in, out []float32
	dry     []float32 // the input as late as the output: delay+hop frames
	dither  uint32    // the state of a random generator
	silent  int       // hops of digital silence so far
}

// New returns a Denoiser that writes to next and closes it.
func New(next ggau.Sink) *Denoiser {
	return &Denoiser{next: next, mix: 1, origin: time.Now()}
}

// SetEnabled turns the noise reduction on, as it is at first, or off. It may be
// called at any time from any goroutine. The delay stays the same, so nothing
// is lost or repeated.
func (d *Denoiser) SetEnabled(on bool) { d.off.Store(!on) }

// Speech is how likely somebody is speaking right now, from 0 to 1. It also
// works while the noise reduction is off, and may be called from any goroutine.
// It is 0 when no audio has come for half a second.
func (d *Denoiser) Speech() float64 {
	if time.Since(d.origin)-time.Duration(d.heard.Load()) > staleAfter {
		return 0
	}
	return float64(math.Float32frombits(d.speech.Load()))
}

// Start implements [ggau.Sink]. The sample rate must be at least 8 kHz and
// a multiple of 100 Hz, or close to one as 11025 Hz is; with others the error is
// [ggau.ErrUnsupported].
func (d *Denoiser) Start(f ggau.Format) error {
	if !f.Valid() {
		return fmt.Errorf("denoise: %d Hz with %d channels: %w", f.SampleRate, f.Channels, ggau.ErrUnsupported)
	}
	if d.next == nil {
		return errors.New("denoise: no sink")
	}
	m, err := weights()
	if err != nil {
		return fmt.Errorf("denoise: %w", err)
	}
	var hop, delay int
	channels := make([]channel, f.Channels)
	for i := range channels {
		net, err := rnnoise.New(rnnoise.Options{SampleRate: f.SampleRate, Model: m})
		if err != nil {
			return fmt.Errorf("denoise: %w: %w", ggau.ErrUnsupported, err)
		}
		hop, delay = net.FrameSize(), net.Delay()
		channels[i] = channel{
			net: net,
			in:  make([]float32, hop),
			out: make([]float32, hop),
			dry: make([]float32, delay+hop),

			dither: 1,
		}
	}
	if err := d.next.Start(f); err != nil {
		return err
	}
	d.format, d.channels, d.hop, d.delay = f, channels, hop, delay
	d.out = make([]float32, hop*f.Channels)
	return nil
}

// WriteBlock implements [ggau.Sink].
func (d *Denoiser) WriteBlock(b ggau.Block) error {
	if d.channels == nil {
		return errors.New("denoise: not started")
	}
	if d.began && (b.Gap > 0 || b.Epoch != d.epoch || b.Frame != d.end) {
		if err := d.finish(); err != nil {
			return err
		}
	}
	if !d.began {
		d.began = true
		d.at, d.skip = b.Frame, d.delay
		d.gap += b.Gap // one may wait from a block without samples
		d.epoch, d.times = b.Epoch, d.times[:0]
	}
	x := b.Samples
	frames := len(x) / d.format.Channels
	if frames > 0 && !b.Time.IsZero() {
		d.times = append(d.times, stamp{b.Frame, b.Time})
	}
	d.end = b.Frame + int64(frames)
	for frames > 0 {
		n := min(frames, d.hop-d.filled)
		for c := range d.channels {
			in := d.channels[c].in[d.filled:][:n]
			for i := range in {
				v := x[i*d.format.Channels+c]
				if !(v >= -math.MaxFloat32 && v <= math.MaxFloat32) {
					v = 0 // the network would never forget it
				}
				in[i] = v
			}
		}
		x = x[n*d.format.Channels:]
		frames -= n
		if d.filled += n; d.filled == d.hop {
			if err := d.process(); err != nil {
				return err
			}
		}
	}
	return nil
}

// process puts a full hop through the network and passes on what comes out.
func (d *Denoiser) process() error {
	var speech, target float32
	if !d.off.Load() {
		target = 1
	}
	step := (target - d.mix) / float32(d.hop)
	for c := range d.channels {
		ch := &d.channels[c]
		copy(ch.dry, ch.dry[d.hop:])
		copy(ch.dry[d.delay:], ch.in)
		ch.silent++
		if slices.ContainsFunc(ch.in, func(v float32) bool { return v != 0 }) {
			ch.silent = 0
		}
		for i, v := range ch.in {
			if ch.silent > 3 {
				break // the network may rest
			}
			// On digital silence the network stops, and its last input comes
			// out with all its noise. Noise of 2 of 32768 steps, which is
			// taken out like any other, keeps it going until only that is left.
			ch.dither ^= ch.dither << 13
			ch.dither ^= ch.dither >> 17
			ch.dither ^= ch.dither << 5
			ch.in[i] = max(-1, min(v, 1))*fullScale + float32(int32(ch.dither))/(1<<30)
		}
		p, err := ch.net.Process(ch.out, ch.in)
		if err != nil {
			d.failed = true
			return fmt.Errorf("denoise: %w", err)
		}
		speech = max(speech, p)
		for i, clean := range ch.out {
			mix := d.mix + step*float32(i+1)
			d.out[i*len(d.channels)+c] = ch.dry[i]*(1-mix) + clean/fullScale*mix
		}
	}
	d.mix, d.filled = target, 0
	d.speech.Store(math.Float32bits(speech))
	d.heard.Store(int64(time.Since(d.origin)))

	skip := min(d.skip, d.hop)
	d.skip -= skip
	n := min(int64(d.hop-skip), d.end-d.at) // finish adds silence at the end
	if n <= 0 {
		return nil
	}
	b := ggau.Block{
		Samples: d.out[skip*len(d.channels):][:int(n)*len(d.channels)],
		Frame:   d.at, Gap: d.gap, Epoch: d.epoch,
	}
	// The time is that of the block the first frame came with.
	old := 0
	for old+1 < len(d.times) && d.times[old+1].frame <= d.at {
		old++
	}
	d.times = slices.Delete(d.times, 0, old)
	if len(d.times) > 0 {
		from := d.times[0]
		b.Time = from.time.Add(time.Duration(d.at-from.frame) * time.Second / time.Duration(d.format.SampleRate))
	}
	d.at += n
	d.gap = 0
	if err := d.next.WriteBlock(b); err != nil {
		d.failed = true
		return err
	}
	return nil
}

// finish passes on what is still inside and forgets the sound so far.
func (d *Denoiser) finish() error {
	for d.at < d.end {
		for _, ch := range d.channels {
			clear(ch.in[d.filled:])
		}
		if err := d.process(); err != nil {
			return err
		}
	}
	for c := range d.channels {
		ch := &d.channels[c]
		ch.net.Reset()
		clear(ch.dry)
		ch.silent = 0
	}
	d.began, d.filled = false, 0
	d.speech.Store(0)
	return nil
}

// Close implements [ggau.Sink].
func (d *Denoiser) Close() error {
	var err error
	if d.began && !d.failed {
		err = d.finish()
	}
	if d.gap > 0 && !d.failed && err == nil {
		// Nothing came after it.
		err = d.next.WriteBlock(ggau.Block{Frame: d.at, Gap: d.gap, Epoch: d.epoch})
	}
	d.speech.Store(0)
	if d.next == nil {
		return err
	}
	return errors.Join(err, d.next.Close())
}
