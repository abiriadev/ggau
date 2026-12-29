package voice

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/internal/mix"
)

// DefaultBitrate is the Sender's bitrate unless configured, in bits per second.
const DefaultBitrate = 32000

// DefaultStereoBitrate is that for two channels.
const DefaultStereoBitrate = 96000

// SenderConfig configures a [Sender]. The zero value is ready to use.
type SenderConfig struct {
	// Bitrate is in bits per second, 6000 to 510000. 0 means DefaultBitrate, or
	// DefaultStereoBitrate for two channels. Two channels need at least 32000
	// to stay apart: with much less, both get the same sound.
	Bitrate int
	// Channels is 1 or 2, and 0 means 1. Speech needs only one. Two are for
	// music, or the sound of a shared screen.
	Channels int
}

// edge is the length of the ramps around lost audio, which avoid clicks.
const edge = ms * 5 / 2

// SenderStats describes a [Sender] so far.
type SenderStats struct {
	Packets int64 // Opus packets emitted
	Bytes   int64 // encoded payload bytes emitted
	Frames  int64 // input frames processed
	Gaps    int64 // input frames lost
}

// Sender encodes captured audio. It implements [ggau.Sink].
type Sender struct {
	send    func(Packet)
	bitrate int
	want    atomic.Int64 // the bitrate to change to
	loss    atomic.Int64 // of 100 packets
	lossy   int64        // what the encoder has of it
	ch      int
	enc     encoder
	in      ggau.Format
	rs      *mix.Resampler // nil at 48 kHz

	seq    uint16
	origin uint32 // timestamp of position 0

	started bool
	frames  int64 // input frames so far, counting lost ones
	next    int64 // expected Block.Frame
	epoch   int
	end     time.Time // when the last block ended; zero if unknown

	pcm  []float32 // the packet being filled, of frameSize frames
	n    int       // how many it has
	pos  int64     // position of pcm[0] at 48 kHz
	ramp int       // frames of fade-in left

	mixed [2048]float32
	out   [1500]byte

	statPackets atomic.Int64
	statBytes   atomic.Int64
	statFrames  atomic.Int64
	statGaps    atomic.Int64
}

// SetBitrate changes the bitrate from the next packet on, for a network that
// turns out slower or faster. It takes 6000 to 510000 bits per second, and may
// be called from any goroutine.
func (s *Sender) SetBitrate(bps int) error {
	if bps < 6000 || bps > 510000 {
		return fmt.Errorf("voice: a bitrate of %d", bps)
	}
	s.want.Store(int64(bps))
	return nil
}

// SetLoss tells which share of the packets is lost on the way, from 0 to 1, as
// the other side reports it. The audio is then encoded so that it suffers less
// from that, but sounds a little worse without. It may be called from any
// goroutine.
func (s *Sender) SetLoss(share float64) {
	if share != share {
		share = 0
	}
	s.loss.Store(int64(min(max(share, 0), 1)*100 + 0.5))
}

// Stats returns the current statistics. It may be called from any goroutine.
func (s *Sender) Stats() SenderStats {
	return SenderStats{
		Packets: s.statPackets.Load(),
		Bytes:   s.statBytes.Load(),
		Frames:  s.statFrames.Load(),
		Gaps:    s.statGaps.Load(),
	}
}

var _ ggau.Sink = (*Sender)(nil)

// NewSender returns a Sender that calls send for each packet, from the
// goroutine that calls WriteBlock or Close. The payload is only valid until
// send returns. As RTP recommends, the sequence number and the timestamp start
// at random values.
func NewSender(cfg SenderConfig, send func(Packet)) *Sender {
	s := &Sender{send: send, bitrate: cfg.Bitrate, ch: max(cfg.Channels, 1), seq: uint16(rand.Uint32()), origin: rand.Uint32()}
	if s.bitrate == 0 {
		s.bitrate = DefaultBitrate
		if s.ch == 2 {
			s.bitrate = DefaultStereoBitrate
		}
	}
	s.pcm = make([]float32, frameSize*min(s.ch, 2))
	return s
}

// Start implements [ggau.Sink].
func (s *Sender) Start(f ggau.Format) error {
	if f.SampleRate < 8000 || f.SampleRate > 768000 || f.Channels < 1 || f.Channels > 2 {
		return fmt.Errorf("voice: %d Hz with %d channels: %w", f.SampleRate, f.Channels, ggau.ErrUnsupported)
	}
	if s.send == nil {
		return errors.New("voice: no function to send packets")
	}
	if s.ch > 2 {
		return fmt.Errorf("voice: %d channels to send: %w", s.ch, ggau.ErrUnsupported)
	}
	if s.enc == nil {
		enc, err := newOpusEncoder(s.bitrate, s.ch)
		if err != nil {
			return fmt.Errorf("voice: %w", err)
		}
		s.enc = enc
	}
	s.in = f
	if f.SampleRate != sampleRate {
		s.rs = mix.NewResampler(s.ch, f.SampleRate, sampleRate)
	}
	return nil
}

// WriteBlock implements [ggau.Sink].
func (s *Sender) WriteBlock(b ggau.Block) error {
	if s.enc == nil {
		return errors.New("voice: sender not started")
	}
	n := int64(len(b.Samples) / s.in.Channels)
	if lost := s.lost(b); lost > 0 || s.started && b.Epoch != s.epoch {
		if lost > 0 {
			s.statGaps.Add(lost)
		}
		if err := s.skip(lost); err != nil {
			return err
		}
	}
	s.started, s.epoch, s.next = true, b.Epoch, b.Frame+n
	s.end = b.Time
	if !b.Time.IsZero() {
		s.end = b.Time.Add(time.Duration(n) * time.Second / time.Duration(s.in.SampleRate))
	}
	s.frames += n
	s.statFrames.Add(n)
	for src := b.Samples; len(src) >= s.in.Channels; {
		x, used := s.convert(src)
		src = src[used:]
		if err := s.fill(x); err != nil {
			return err
		}
	}
	return nil
}

// lost is the number of frames missing before b. The first block has none,
// because the timestamp starts with it.
func (s *Sender) lost(b ggau.Block) int64 {
	if !s.started {
		return 0
	}
	lost := max(b.Gap, b.Frame-s.next, 0)
	if lost == 0 && b.Epoch != s.epoch && !b.Time.IsZero() && !s.end.IsZero() {
		// Reopening takes time even when nobody counted the frames.
		lost = max(int64(b.Time.Sub(s.end).Seconds()*float64(s.in.SampleRate)), 0)
	}
	return lost
}

// skip advances the timestamp over lost input frames.
func (s *Sender) skip(lost int64) error {
	if s.rs != nil {
		for s.n < frameSize {
			w := s.rs.Drain(s.pcm[s.n*s.ch:])
			if w == 0 {
				break
			}
			if s.n += w; s.n == frameSize {
				if err := s.emit(); err != nil {
					return err
				}
			}
		}
		s.rs.Reset()
	}
	tail := s.pcm[max(0, s.n-edge)*s.ch : s.n*s.ch]
	n := len(tail) / s.ch
	for i := range tail {
		tail[i] *= float32(n-i/s.ch-1) / float32(n)
	}
	s.ramp = edge

	s.frames += lost
	// Derived from the total, so rounding does not add up.
	gap := s.frames*sampleRate/int64(s.in.SampleRate) - s.pos - int64(s.n)
	if gap <= 0 {
		return nil
	}
	if s.n > 0 {
		pad := min(gap, int64(frameSize-s.n))
		clear(s.pcm[s.n*s.ch : (s.n+int(pad))*s.ch])
		s.n += int(pad)
		gap -= pad
		if s.n < frameSize {
			return nil
		}
		if err := s.emit(); err != nil {
			return err
		}
	}
	s.pos += gap
	return nil
}

// convert gives some of src the channels that are sent, and keeps it in range.
func (s *Sender) convert(src []float32) (x []float32, used int) {
	from := s.in.Channels
	n := min(len(src)/from, len(s.mixed)/s.ch)
	x = s.mixed[:n*s.ch]
	for i := range x {
		var v float32
		switch {
		case from == s.ch:
			v = src[i]
		case from == 1:
			v = src[i/2]
		default:
			v = (src[2*i] + src[2*i+1]) / 2
		}
		if v != v {
			v = 0
		}
		x[i] = min(max(v, -1), 1)
	}
	return x, n * from
}

func (s *Sender) fill(src []float32) error {
	for {
		var w, c int
		if s.rs != nil {
			w, c = s.rs.Process(s.pcm[s.n*s.ch:], src)
		} else {
			w = copy(s.pcm[s.n*s.ch:], src) / s.ch
			c = w
		}
		for i := s.n; s.ramp > 0 && i < s.n+w; i++ {
			for j := range s.ch {
				s.pcm[i*s.ch+j] *= 1 - float32(s.ramp)/edge
			}
			s.ramp--
		}
		s.n += w
		src = src[c*s.ch:]
		if s.n == frameSize {
			if err := s.emit(); err != nil {
				return err
			}
		} else if len(src) == 0 || w == 0 && c == 0 {
			return nil
		}
	}
}

// tune hands what has been set to the encoder.
func (s *Sender) tune() error {
	if want := int(s.want.Load()); want != 0 && want != s.bitrate {
		if err := s.enc.setBitrate(want); err != nil {
			return fmt.Errorf("voice: %w", err)
		}
		s.bitrate = want
	}
	if loss := s.loss.Load(); loss != s.lossy {
		if err := s.enc.setLoss(int(loss)); err != nil {
			return fmt.Errorf("voice: %w", err)
		}
		s.lossy = loss
	}
	return nil
}

func (s *Sender) emit() error {
	if err := s.tune(); err != nil {
		return err
	}
	n, err := s.enc.encode(s.out[:], s.pcm)
	if err != nil {
		return fmt.Errorf("voice: encode: %w", err)
	}
	p := Packet{Sequence: s.seq, Timestamp: s.origin + uint32(s.pos), Payload: s.out[:n]}
	s.seq++
	s.pos += frameSize
	s.n = 0
	s.statPackets.Add(1)
	s.statBytes.Add(int64(n))
	s.send(p)
	return nil
}

// Close implements [ggau.Sink]. It sends what is left, padded with silence.
func (s *Sender) Close() error {
	if s.enc == nil || s.n == 0 {
		return nil
	}
	clear(s.pcm[s.n*s.ch:])
	return s.emit()
}
