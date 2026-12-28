// Package mp3 decodes MP3 audio files. A Reader implements ggau.Source,
// ggau.Seeker and ggau.Sized. Output is always stereo float32 (matching the
// underlying decoder, which expands mono MP3 to two channels).
package mp3

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/ggstaxx/ggau"
	gomp3 "github.com/hajimehoshi/go-mp3"
)

var (
	// ErrInvalid reports data that is not a usable MP3 stream.
	ErrInvalid = errors.New("invalid MP3 file")

	// ErrUnsupported reports a valid stream in a form this package does not
	// handle, or a seek in a stream that cannot seek.
	ErrUnsupported = ggau.ErrUnsupported
)

const (
	channels    = 2
	bytesPerFrm = channels * 2 // 16-bit little-endian stereo from go-mp3
	maxRate     = 1 << 20
)

// Reader decodes an MP3 stream. It implements ggau.Source, ggau.Seeker and
// ggau.Sized.
type Reader struct {
	dec      *gomp3.Decoder
	seekable bool

	format ggau.Format
	frames int64 // -1 if unknown
	pos    int64
	atEOF  bool
	err    error // sticky until a seek

	raw []byte // read scratch buffer (multiple of bytesPerFrm)
	rem int    // leftover unconsumed bytes in raw[:rem]
}

var (
	_ ggau.Source = (*Reader)(nil)
	_ ggau.Seeker = (*Reader)(nil)
	_ ggau.Sized  = (*Reader)(nil)
)

// NewReader reads the header of an MP3 stream from r. Seeking works if r is a
// usable io.Seeker. The Reader never closes r.
func NewReader(r io.Reader) (*Reader, error) {
	if r == nil {
		return nil, invalid("nil reader")
	}
	seekable := isSeekable(r)
	src := r
	if !seekable {
		// Hide non-working io.Seeker (such as a pipe *os.File) from go-mp3.
		src = struct{ io.Reader }{r}
	}
	var dec *gomp3.Decoder
	err := safeCall(func() error {
		var e error
		dec, e = gomp3.NewDecoder(src)
		return e
	})
	if err != nil {
		return nil, classifyErr(err)
	}
	sr := dec.SampleRate()
	if sr < 1 {
		return nil, invalid("no sample rate")
	}
	if sr > maxRate {
		return nil, unsupported("sample rate %d Hz", sr)
	}
	frames := int64(-1)
	if n := dec.Length(); n >= 0 {
		frames = n / bytesPerFrm
	}
	return &Reader{
		dec:      dec,
		seekable: seekable,
		format:   ggau.Format{SampleRate: sr, Channels: channels},
		frames:   frames,
		raw:      make([]byte, 8192*bytesPerFrm),
	}, nil
}

// Format implements ggau.Source.
func (d *Reader) Format() ggau.Format { return d.format }

// Frames implements ggau.Sized. It is unknown for a non-seekable stream until
// the stream has ended.
func (d *Reader) Frames() (n int64, known bool) { return max(0, d.frames), d.frames >= 0 }

// CanSeek implements ggau.Seeker. It is true if the underlying reader can seek.
func (d *Reader) CanSeek() bool { return d.seekable }

// ReadFrames implements ggau.Source. ctx is checked between reads.
func (d *Reader) ReadFrames(ctx context.Context, dst []float32) (n int, err error) {
	dst = dst[:len(dst)/channels*channels]
	for len(dst) >= channels {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		if d.atEOF {
			return n, io.EOF
		}
		if d.err != nil {
			return n, d.err
		}
		wantBytes := min(len(dst)/channels*bytesPerFrm, len(d.raw))
		var got int
		var rerr error
		if d.rem < wantBytes {
			rerr = safeCall(func() error {
				var e error
				got, e = d.dec.Read(d.raw[d.rem:wantBytes])
				return e
			})
		}
		avail := d.rem + got
		k := avail / bytesPerFrm
		if k > 0 {
			decode16LE(dst[:k*channels], d.raw[:k*bytesPerFrm])
			dst = dst[k*channels:]
			n += k
			d.pos += int64(k)
			left := avail - k*bytesPerFrm
			if left > 0 {
				copy(d.raw[:left], d.raw[k*bytesPerFrm:avail])
			}
			d.rem = left
		} else {
			d.rem = avail
		}
		if rerr != nil {
			if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
				d.frames = d.pos
				d.atEOF = true
				d.err = io.EOF
				return n, io.EOF
			}
			d.err = classifyErr(rerr)
			return n, d.err
		}
		if k == 0 && got == 0 {
			d.frames = d.pos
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
		return errors.New("mp3: seek to a negative frame")
	}
	d.rem = 0
	d.err = nil
	if d.frames >= 0 && target >= d.frames {
		d.pos = d.frames
		d.atEOF = true
		return nil
	}
	err := safeCall(func() error {
		_, e := d.dec.Seek(target*bytesPerFrm, io.SeekStart)
		return e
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

func decode16LE(dst []float32, src []byte) {
	for i := range dst {
		dst[i] = float32(int16(binary.LittleEndian.Uint16(src[2*i:]))) / (1 << 15)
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

func invalid(format string, args ...any) error {
	return fmt.Errorf("mp3: %w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func unsupported(format string, args ...any) error {
	return fmt.Errorf("mp3: %s: %w", fmt.Sprintf(format, args...), ErrUnsupported)
}

func classifyErr(err error) error {
	if errors.Is(err, ErrInvalid) || errors.Is(err, ErrUnsupported) {
		return err
	}
	return fmt.Errorf("mp3: %w: %w", ErrInvalid, err)
}

func safeCall(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = invalid("decoder panic: %v", r)
		}
	}()
	return fn()
}
