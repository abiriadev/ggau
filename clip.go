package ggau

import (
	"context"
	"fmt"
	"io"
	"slices"
	"time"
)

// Clip is audio held in memory at 48 kHz, for sounds that play often or must
// start at once. It never changes, so any number of players can share it.
type Clip struct {
	channels int
	samples  []float32
}

// NewClip copies interleaved samples into a Clip, converting them to 48 kHz.
func NewClip(samples []float32, f Format) (*Clip, error) {
	if err := f.check(); err != nil {
		return nil, err
	}
	c := &Clip{channels: f.Channels}
	samples = slices.Clone(samples[:len(samples)/f.Channels*f.Channels])
	clean(samples)
	conv := newConverter(f.Channels, f.SampleRate, rate)
	conv.convert(samples, c.append)
	conv.drain(c.append)
	return c, nil
}

// Decode reads src to its end.
func Decode(ctx context.Context, src Source) (*Clip, error) {
	f := src.Format()
	if err := f.check(); err != nil {
		return nil, err
	}
	c := &Clip{channels: f.Channels}
	if s, ok := src.(Sized); ok {
		if n, known := s.Frames(); known && n > 0 {
			// Only a hint: a broken file may claim any length.
			const maxHint = 10 * 60 * rate
			n = min(rescale(n, f.SampleRate, rate), maxHint-1) + 1
			c.samples = make([]float32, 0, int(n)*f.Channels)
		}
	}
	conv := newConverter(f.Channels, f.SampleRate, rate)
	buf := make([]float32, 4096*f.Channels)
	for dull := 0; ; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := src.ReadFrames(ctx, buf)
		if n < 0 || n*f.Channels > len(buf) {
			return nil, fmt.Errorf("decode: source returned %d frames", n)
		}
		clean(buf[:n*f.Channels])
		conv.convert(buf[:n*f.Channels], c.append)
		if n > 0 {
			dull = 0
		} else if dull++; dull == 100 && err == nil {
			err = io.ErrNoProgress
		}
		if err == io.EOF {
			conv.drain(c.append)
			c.samples = slices.Clip(c.samples)
			return c, nil
		}
		if err != nil {
			return nil, fmt.Errorf("decode: %w", err)
		}
	}
}

func (c *Clip) append(s []float32) { c.samples = append(c.samples, s...) }

func (c *Clip) frames() int { return len(c.samples) / c.channels }

// read copies frames from pos into stereo dst.
func (c *Clip) read(dst []float32, pos int64) (frames int) {
	s := c.samples[int(pos)*c.channels:]
	if c.channels == 2 {
		return copy(dst, s) / 2
	}
	n := min(len(dst)/2, len(s))
	for i, v := range s[:n] {
		dst[2*i], dst[2*i+1] = v, v
	}
	return n
}

// Format is 48 kHz with the channels of the original.
func (c *Clip) Format() Format { return Format{SampleRate: rate, Channels: c.channels} }

// Frames is the clip's length in 48 kHz frames.
func (c *Clip) Frames() int { return c.frames() }

// Duration is the clip's length.
func (c *Clip) Duration() time.Duration { return toTime(int64(c.frames())) }

// ReadFramesAt copies interleaved frames starting at frame into dst and returns
// the number of frames copied. It is safe to call concurrently, for drawing
// waveforms zoomed past [peaks.Peaks] resolution.
func (c *Clip) ReadFramesAt(dst []float32, frame int) int {
	if frame < 0 || frame >= c.frames() || len(dst) < c.channels {
		return 0
	}
	want := len(dst) / c.channels * c.channels
	return copy(dst[:want], c.samples[frame*c.channels:]) / c.channels
}

// Source returns a new Source that reads the clip and can seek, for a Player
// that needs control over it or for drawing its waveform.
func (c *Clip) Source() Source { return &clipSource{clip: c} }

type clipSource struct {
	clip *Clip
	pos  int // samples
}

func (s *clipSource) Format() Format { return s.clip.Format() }

func (s *clipSource) Frames() (int64, bool) { return int64(s.clip.frames()), true }

func (s *clipSource) ReadFrames(_ context.Context, dst []float32) (int, error) {
	want := len(dst) / s.clip.channels * s.clip.channels
	n := copy(dst[:want], s.clip.samples[s.pos:])
	s.pos += n
	if s.pos == len(s.clip.samples) {
		return n / s.clip.channels, io.EOF
	}
	return n / s.clip.channels, nil
}

func (s *clipSource) CanSeek() bool { return true }

func (s *clipSource) SeekFrame(_ context.Context, frame int64) error {
	s.pos = int(min(max(frame, 0), int64(s.clip.frames()))) * s.clip.channels
	return nil
}
