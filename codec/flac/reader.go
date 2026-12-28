// Package flac decodes FLAC audio files. A Reader implements ggau.Source,
// ggau.Seeker and ggau.Sized. It handles one or two channels only.
package flac

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"

	"github.com/ggstaxx/ggau"
	"github.com/mewkiz/flac"
	"github.com/mewkiz/flac/frame"
)

var (
	// ErrInvalid reports data that is not a usable FLAC stream.
	ErrInvalid = errors.New("invalid FLAC file")

	// ErrUnsupported reports a valid stream in a form this package does not
	// handle, or a seek in a stream that cannot seek.
	ErrUnsupported = ggau.ErrUnsupported
)

const maxRate = 1 << 20 // keeps a damaged header from asking for a huge resampler

type seekPoint struct {
	sample int64
	offset int64
	frames int
}

// Reader decodes a FLAC stream. It implements ggau.Source, ggau.Seeker and
// ggau.Sized.
type Reader struct {
	br        *bufio.Reader
	rs        io.ReadSeeker // nil if underlying reader cannot seek
	dataStart int64         // byte offset of the first FLAC audio frame
	index     []seekPoint   // built lazily on first SeekFrame
	indexed   bool

	format ggau.Format
	scale  float32 // 1 / 2^(bitsPerSample-1)
	frames int64   // -1 if unknown
	pos    int64
	atEOF  bool
	err    error // sticky until a seek

	pending []float32 // interleaved samples remaining from the last FLAC frame
	skip    int64     // leading frames to discard after a frame-aligned seek
}

var (
	_ ggau.Source = (*Reader)(nil)
	_ ggau.Seeker = (*Reader)(nil)
	_ ggau.Sized  = (*Reader)(nil)
)

// NewReader reads the header of a FLAC stream from r. Seeking works if r is a
// usable io.Seeker. The Reader never closes r.
func NewReader(r io.Reader) (*Reader, error) {
	if r == nil {
		return nil, invalid("nil reader")
	}
	var rs io.ReadSeeker
	if s, ok := r.(io.ReadSeeker); ok {
		if _, err := s.Seek(0, io.SeekCurrent); err == nil {
			rs = s
		}
	}
	br := bufio.NewReader(r)
	var st *flac.Stream
	err := safeCall(func() error {
		var e error
		st, e = flac.New(br)
		return e
	})
	if err != nil {
		return nil, classifyErr(err)
	}
	if st == nil || st.Info == nil {
		return nil, invalid("missing stream info")
	}
	info := st.Info
	f := ggau.Format{
		SampleRate: int(info.SampleRate),
		Channels:   int(info.NChannels),
	}
	if err := checkFormat(f, int(info.BitsPerSample)); err != nil {
		return nil, err
	}
	var dataStart int64
	if rs != nil {
		cur, err := rs.Seek(0, io.SeekCurrent)
		if err != nil {
			rs = nil
		} else {
			dataStart = cur - int64(br.Buffered())
		}
	}
	frames := int64(-1)
	if info.NSamples > 0 && info.NSamples <= math.MaxInt64 {
		frames = int64(info.NSamples)
	}
	return &Reader{
		br:        br,
		rs:        rs,
		dataStart: dataStart,
		format:    f,
		scale:     float32(1.0 / math.Ldexp(1, int(info.BitsPerSample)-1)),
		frames:    frames,
	}, nil
}

// Format implements ggau.Source.
func (d *Reader) Format() ggau.Format { return d.format }

// Frames implements ggau.Sized. It is unknown when the header did not record
// the total length, until the stream has ended or been indexed by a seek.
func (d *Reader) Frames() (n int64, known bool) { return max(0, d.frames), d.frames >= 0 }

// CanSeek implements ggau.Seeker. It is true if the underlying reader can seek.
func (d *Reader) CanSeek() bool { return d.rs != nil }

// ReadFrames implements ggau.Source. ctx is checked between FLAC frames.
func (d *Reader) ReadFrames(ctx context.Context, dst []float32) (n int, err error) {
	ch := d.format.Channels
	dst = dst[:len(dst)/ch*ch]
	for len(dst) >= ch {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		if d.atEOF {
			return n, io.EOF
		}
		if d.err != nil {
			return n, d.err
		}
		if len(d.pending) == 0 {
			if err := d.decodeNext(); err != nil {
				if err == io.EOF {
					d.frames = d.pos
					d.atEOF = true
				}
				d.err = err
				return n, err
			}
			continue
		}
		copied := copy(dst, d.pending)
		k := copied / ch
		d.pending = d.pending[k*ch:]
		dst = dst[k*ch:]
		n += k
		d.pos += int64(k)
	}
	return n, nil
}

// SeekFrame implements ggau.Seeker. A frame past the end moves to the end. It
// fails with ErrUnsupported if the underlying reader cannot seek.
func (d *Reader) SeekFrame(ctx context.Context, target int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.rs == nil {
		return unsupported("seek in a stream")
	}
	if target < 0 {
		return errors.New("flac: seek to a negative frame")
	}
	d.pending = d.pending[:0]
	d.skip = 0
	d.err = nil
	if !d.indexed {
		if err := d.buildIndex(ctx); err != nil {
			d.err = err
			return err
		}
	}
	if target >= d.frames {
		d.pos = d.frames
		d.atEOF = true
		return nil
	}
	i := sort.Search(len(d.index), func(i int) bool {
		return d.index[i].sample+int64(d.index[i].frames) > target
	})
	if i >= len(d.index) {
		d.pos = d.frames
		d.atEOF = true
		return nil
	}
	pt := d.index[i]
	if _, err := d.rs.Seek(pt.offset, io.SeekStart); err != nil {
		d.err = err
		return err
	}
	d.br.Reset(d.rs)
	d.atEOF = false
	d.pos = target
	d.skip = target - pt.sample
	return nil
}

// buildIndex scans FLAC frame offsets using cumulative BlockSize so seeking
// stays exact even on fixed-blocksize streams with a shorter final frame.
func (d *Reader) buildIndex(ctx context.Context) error {
	if _, err := d.rs.Seek(d.dataStart, io.SeekStart); err != nil {
		return err
	}
	d.br.Reset(d.rs)
	var pts []seekPoint
	var sample int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		cur, err := d.rs.Seek(0, io.SeekCurrent)
		if err != nil {
			return err
		}
		off := cur - int64(d.br.Buffered())
		var fr *frame.Frame
		perr := safeCall(func() error {
			var e error
			fr, e = frame.Parse(d.br)
			return e
		})
		if perr == io.EOF {
			break
		}
		if perr != nil {
			return classifyErr(perr)
		}
		if fr == nil || fr.BlockSize == 0 {
			return invalid("empty frame")
		}
		n := int(fr.BlockSize)
		pts = append(pts, seekPoint{sample: sample, offset: off, frames: n})
		sample += int64(n)
	}
	d.index = pts
	d.frames = sample
	d.indexed = true
	return nil
}

func (d *Reader) decodeNext() error {
	var fr *frame.Frame
	err := safeCall(func() error {
		var e error
		fr, e = frame.Parse(d.br)
		return e
	})
	if err != nil {
		if err == io.EOF {
			return io.EOF
		}
		return classifyErr(err)
	}
	if fr == nil {
		return invalid("empty frame")
	}
	ch := d.format.Channels
	if len(fr.Subframes) != ch {
		return invalid("frame has %d channels, header declared %d", len(fr.Subframes), ch)
	}
	bs := int(fr.BlockSize)
	for c := range ch {
		if len(fr.Subframes[c].Samples) < bs {
			return invalid("truncated subframe samples")
		}
	}
	if d.skip >= int64(bs) {
		d.skip -= int64(bs)
		return nil
	}
	off := int(d.skip)
	d.skip = 0
	rem := bs - off
	if rem == 0 {
		return nil
	}
	need := rem * ch
	if cap(d.pending) < need {
		d.pending = make([]float32, need)
	} else {
		d.pending = d.pending[:need]
	}
	scale := d.scale
	if fr.BitsPerSample > 0 && int(fr.BitsPerSample) <= 32 {
		scale = float32(1.0 / math.Ldexp(1, int(fr.BitsPerSample)-1))
	}
	if ch == 1 {
		s0 := fr.Subframes[0].Samples[off : off+rem]
		for i, v := range s0 {
			d.pending[i] = float32(v) * scale
		}
	} else {
		s0 := fr.Subframes[0].Samples[off : off+rem]
		s1 := fr.Subframes[1].Samples[off : off+rem]
		for i := range rem {
			d.pending[2*i] = float32(s0[i]) * scale
			d.pending[2*i+1] = float32(s1[i]) * scale
		}
	}
	return nil
}

func checkFormat(f ggau.Format, bits int) error {
	switch {
	case f.Channels < 1:
		return invalid("no channels")
	case f.Channels > 2:
		return unsupported("%d channels, more than two", f.Channels)
	case f.SampleRate < 1:
		return invalid("no sample rate")
	case f.SampleRate > maxRate:
		return unsupported("sample rate %d Hz", f.SampleRate)
	case bits < 4 || bits > 32:
		return unsupported("%d-bit samples", bits)
	}
	return nil
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("flac: %w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func unsupported(format string, args ...any) error {
	return fmt.Errorf("flac: %s: %w", fmt.Sprintf(format, args...), ErrUnsupported)
}

func classifyErr(err error) error {
	if errors.Is(err, ErrInvalid) || errors.Is(err, ErrUnsupported) {
		return err
	}
	return fmt.Errorf("flac: %w: %w", ErrInvalid, err)
}

func safeCall(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = invalid("decoder panic: %v", r)
		}
	}()
	return fn()
}
