// Package vorbis decodes Ogg Vorbis audio files. A Reader implements
// ggau.Source, ggau.Seeker and ggau.Sized. It handles one or two channels only.
package vorbis

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/ggstaxx/ggau"
	"github.com/jfreymuth/oggvorbis"
)

var (
	// ErrInvalid reports data that is not a usable Ogg Vorbis stream.
	ErrInvalid = errors.New("invalid Ogg Vorbis file")

	// ErrUnsupported reports a valid stream in a form this package does not
	// handle, or a seek in a stream that cannot seek.
	ErrUnsupported = ggau.ErrUnsupported
)

const maxRate = 1 << 20

// Reader decodes an Ogg Vorbis stream. It implements ggau.Source, ggau.Seeker
// and ggau.Sized.
type Reader struct {
	rd       *oggvorbis.Reader
	seekable bool

	format ggau.Format
	frames int64 // -1 if unknown
	pos    int64
	atEOF  bool
	err    error // sticky until a seek
}

var (
	_ ggau.Source = (*Reader)(nil)
	_ ggau.Seeker = (*Reader)(nil)
	_ ggau.Sized  = (*Reader)(nil)
)

// NewReader reads the headers of an Ogg Vorbis stream from r. Seeking works if
// r is a usable io.Seeker. The Reader never closes r.
func NewReader(r io.Reader) (*Reader, error) {
	if r == nil {
		return nil, invalid("nil reader")
	}
	seekable := isSeekable(r)
	src := r
	if !seekable {
		// Hide non-working io.Seeker (such as a pipe *os.File) from oggvorbis.
		src = struct{ io.Reader }{r}
	}
	var rd *oggvorbis.Reader
	err := safeCall(func() error {
		var e error
		rd, e = oggvorbis.NewReader(src)
		return e
	})
	if err != nil {
		return nil, classifyErr(err)
	}
	f := ggau.Format{
		SampleRate: rd.SampleRate(),
		Channels:   rd.Channels(),
	}
	if err := checkFormat(f); err != nil {
		return nil, err
	}
	frames := int64(-1)
	if n := rd.Length(); n > 0 {
		frames = n
	}
	return &Reader{
		rd:       rd,
		seekable: seekable,
		format:   f,
		frames:   frames,
	}, nil
}

// Format implements ggau.Source.
func (d *Reader) Format() ggau.Format { return d.format }

// Frames implements ggau.Sized. It is unknown for a non-seekable stream until
// the stream has ended.
func (d *Reader) Frames() (n int64, known bool) { return max(0, d.frames), d.frames >= 0 }

// CanSeek implements ggau.Seeker. It is true if the underlying reader can seek.
func (d *Reader) CanSeek() bool { return d.seekable }

// ReadFrames implements ggau.Source. ctx is checked between reads. Samples that
// are not finite become 0.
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
		var got int
		rerr := safeCall(func() error {
			var e error
			got, e = d.rd.Read(dst)
			return e
		})
		k := got / ch
		if k > 0 {
			sanitize(dst[:k*ch])
			dst = dst[k*ch:]
			n += k
			d.pos += int64(k)
		}
		if rerr != nil {
			if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
				if d.frames < 0 {
					d.frames = d.pos
				}
				d.atEOF = true
				d.err = io.EOF
				return n, io.EOF
			}
			d.err = classifyErr(rerr)
			return n, d.err
		}
		if k == 0 {
			if d.frames < 0 {
				d.frames = d.pos
			}
			d.atEOF = true
			d.err = io.EOF
			return n, io.EOF
		}
	}
	return n, nil
}

// SeekFrame implements ggau.Seeker. A frame past the end moves to the end. It
// fails with ErrUnsupported if the underlying reader cannot seek.
func (d *Reader) SeekFrame(ctx context.Context, target int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !d.seekable {
		return unsupported("seek in a stream")
	}
	if target < 0 {
		return errors.New("vorbis: seek to a negative frame")
	}
	d.err = nil
	if d.frames >= 0 && target >= d.frames {
		d.pos = d.frames
		d.atEOF = true
		return nil
	}
	err := safeCall(func() error {
		return d.rd.SetPosition(target)
	})
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			d.atEOF = true
			return nil
		}
		d.err = classifyErr(err)
		return d.err
	}
	d.pos = target
	d.atEOF = false
	return nil
}

func sanitize(s []float32) {
	for i, v := range s {
		if v-v != 0 {
			s[i] = 0
		}
	}
}

func isSeekable(r io.Reader) bool {
	s, ok := r.(io.Seeker)
	if !ok {
		return false
	}
	_, err := s.Seek(0, io.SeekCurrent)
	return err == nil
}

func checkFormat(f ggau.Format) error {
	switch {
	case f.Channels < 1:
		return invalid("no channels")
	case f.Channels > 2:
		return unsupported("%d channels, more than two", f.Channels)
	case f.SampleRate < 1:
		return invalid("no sample rate")
	case f.SampleRate > maxRate:
		return unsupported("sample rate %d Hz", f.SampleRate)
	}
	return nil
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("vorbis: %w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func unsupported(format string, args ...any) error {
	return fmt.Errorf("vorbis: %s: %w", fmt.Sprintf(format, args...), ErrUnsupported)
}

func classifyErr(err error) error {
	if errors.Is(err, ErrInvalid) || errors.Is(err, ErrUnsupported) {
		return err
	}
	return fmt.Errorf("vorbis: %w: %w", ErrInvalid, err)
}

func safeCall(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = invalid("decoder panic: %v", r)
		}
	}()
	return fn()
}
