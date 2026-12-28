// Package mp3 decodes MP3 audio files. A Reader implements ggau.Source,
// ggau.Seeker and ggau.Sized. Output is always stereo float32 (matching the
// underlying decoder, which expands mono MP3 to two channels).
package mp3

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/internal/mix"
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
	start  int64 // decoded frames before the first one
	skip   int64 // decoded frames to leave out next
	cut    int64 // in a stream, where its end should be, or -1
	tail   int64 // decoded frames after cut if it is the end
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
//
// The silence that the encoder added at the start and the end is left out where
// the file states it, so that the tracks of an album can follow each other
// without a gap.
func NewReader(r io.Reader) (*Reader, error) {
	if r == nil {
		return nil, invalid("nil reader")
	}
	seekable := isSeekable(r)
	src := r
	var info infoFrame
	var tagged bool
	if seekable {
		s := r.(io.Seeker)
		from, err := s.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, err
		}
		if info, tagged, err = findInfo(bufio.NewReaderSize(r, infoSpan)); err != nil {
			return nil, classifyErr(err)
		}
		if _, err := s.Seek(from, io.SeekStart); err != nil {
			return nil, err
		}
	} else {
		br := bufio.NewReaderSize(r, infoSpan)
		var err error
		if info, tagged, err = findInfo(br); err != nil {
			return nil, classifyErr(err)
		}
		// Hide non-working io.Seeker (such as a pipe *os.File) from go-mp3.
		src = struct{ io.Reader }{br}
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
	frames, start := int64(-1), int64(0)
	cut, tail := int64(-1), int64(0)
	if n := dec.Length(); n >= 0 {
		frames = n / bytesPerFrm
	}
	if tagged && (frames < 0 || frames > info.start()+info.tail()) {
		start = info.start()
		// Files are joined by putting one after the other, and the tag
		// speaks of the first only.
		switch total := info.total(); {
		case frames >= 0 && frames == total:
			frames -= start + info.tail()
		case frames >= 0:
			frames -= start
		case total > start+info.tail():
			cut, tail = total-start-info.tail(), info.tail()
		}
	}
	return &Reader{
		dec:      dec,
		seekable: seekable,
		format:   ggau.Format{SampleRate: sr, Channels: channels},
		frames:   frames,
		start:    start,
		cut:      cut,
		tail:     tail,
		skip:     start,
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
		want := int64(len(dst) / channels)
		if d.frames >= 0 {
			if want = min(want, d.frames-d.pos); want <= 0 {
				d.atEOF = true
				d.err = io.EOF
				return n, io.EOF
			}
		}
		if d.cut >= 0 {
			if d.pos == d.cut {
				ended, err := d.ends(ctx)
				if err != nil {
					if ctx.Err() == nil {
						d.err = err
					}
					return n, err
				}
				if ended {
					return n, d.finish()
				}
				continue
			}
			want = min(want, d.cut-d.pos)
		}
		if d.skip > 0 {
			want = d.skip
		}
		wantBytes := int(min(want*bytesPerFrm, int64(len(d.raw))))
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
		k := min(avail, wantBytes) / bytesPerFrm
		if k > 0 {
			if d.skip > 0 {
				d.skip -= int64(k)
			} else {
				decode16LE(dst[:k*channels], d.raw[:k*bytesPerFrm])
				dst = dst[k*channels:]
				n += k
				d.pos += int64(k)
			}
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
				return n, d.finish()
			}
			d.err = classifyErr(rerr)
			return n, d.err
		}
		if k == 0 && got == 0 && d.rem < wantBytes {
			return n, d.finish()
		}
	}
	return n, nil
}

// finish notes that the stream has ended here, and returns io.EOF.
func (d *Reader) finish() error {
	// A file cut short may end before the frame sought.
	d.pos = max(0, d.pos-d.skip)
	d.skip = 0
	d.frames = d.pos
	d.atEOF = true
	d.err = io.EOF
	return io.EOF
}

// ends reports whether a stream has just its padding left. If it has more, or
// less because it was cut short, what was read is kept and the stream goes on.
// After an error it can be called again.
func (d *Reader) ends(ctx context.Context) (bool, error) {
	padding := int(d.tail) * bytesPerFrm
	for d.rem <= padding {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		var got int
		err := safeCall(func() error {
			var e error
			got, e = d.dec.Read(d.raw[d.rem : padding+1])
			return e
		})
		d.rem += got
		if err == io.EOF || err == io.ErrUnexpectedEOF || err == nil && got == 0 {
			d.cut = -1
			return d.rem == padding, nil
		}
		if err != nil {
			return false, classifyErr(err)
		}
	}
	d.cut = -1
	return false, nil
}

// preroll is how many frames are decoded and left out before the target of a
// seek. An MPEG frame may use data from the ones before it, up to 511 bytes
// back, which is many frames at a low bitrate. Without them it decodes to noise.
const preroll = 32 * 1152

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
	d.skip = 0
	d.err = nil
	if d.frames >= 0 && target >= d.frames {
		d.pos = d.frames
		d.atEOF = true
		return nil
	}
	at := d.start + target
	from := max(0, at-preroll)
	err := safeCall(func() error {
		_, e := d.dec.Seek(from*bytesPerFrm, io.SeekStart)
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
	d.skip = at - from
	d.pos = target
	d.atEOF = false
	return nil
}

func decode16LE(dst []float32, src []byte) {
	mix.PCM16ToFloat32(dst, src)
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
