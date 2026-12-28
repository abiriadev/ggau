package voice

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/ironpark/ggau"
	"github.com/ironpark/ggau/internal/mix"
)

// DefaultBitrate is the Sender's bitrate unless configured, in bits per second.
const DefaultBitrate = 32000

// SenderConfig configures a [Sender]. The zero value is ready to use.
type SenderConfig struct {
	Bitrate int // bits per second, 6000 to 510000; 0 means DefaultBitrate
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

	pcm  [frameSize]float32 // the packet being filled
	n    int
	pos  int64 // position of pcm[0] at 48 kHz
	ramp int   // samples of fade-in left

	mono [1024]float32
	out  [1500]byte

	statPackets atomic.Int64
	statBytes   atomic.Int64
	statFrames  atomic.Int64
	statGaps    atomic.Int64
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
	s := &Sender{send: send, bitrate: cfg.Bitrate, seq: uint16(rand.Uint32()), origin: rand.Uint32()}
	if s.bitrate == 0 {
		s.bitrate = DefaultBitrate
	}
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
	if s.enc == nil {
		enc, err := newOpusEncoder(s.bitrate)
		if err != nil {
			return fmt.Errorf("voice: %w", err)
		}
		s.enc = enc
	}
	s.in = f
	if f.SampleRate != sampleRate {
		s.rs = mix.NewResampler(1, f.SampleRate, sampleRate)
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
		mono, used := s.downmix(src)
		src = src[used:]
		if err := s.fill(mono); err != nil {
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
			w := s.rs.Drain(s.pcm[s.n:])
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
	tail := s.pcm[max(0, s.n-edge):s.n]
	for i := range tail {
		tail[i] *= float32(len(tail)-i-1) / float32(len(tail))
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
		clear(s.pcm[s.n : s.n+int(pad)])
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

func (s *Sender) downmix(src []float32) (mono []float32, used int) {
	ch := s.in.Channels
	n := min(len(src)/ch, len(s.mono))
	mono = s.mono[:n]
	for i := range mono {
		v := src[i*ch]
		if ch == 2 {
			v = (v + src[i*2+1]) / 2
		}
		if v != v {
			v = 0
		}
		mono[i] = min(max(v, -1), 1)
	}
	return mono, n * ch
}

func (s *Sender) fill(src []float32) error {
	for {
		var w, c int
		if s.rs != nil {
			w, c = s.rs.Process(s.pcm[s.n:], src)
		} else {
			w = copy(s.pcm[s.n:], src)
			c = w
		}
		for i := s.n; s.ramp > 0 && i < s.n+w; i++ {
			s.pcm[i] *= 1 - float32(s.ramp)/edge
			s.ramp--
		}
		s.n += w
		src = src[c:]
		if s.n == frameSize {
			if err := s.emit(); err != nil {
				return err
			}
		} else if len(src) == 0 || w == 0 && c == 0 {
			return nil
		}
	}
}

func (s *Sender) emit() error {
	n, err := s.enc.encode(s.out[:], s.pcm[:])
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
	clear(s.pcm[s.n:])
	return s.emit()
}
