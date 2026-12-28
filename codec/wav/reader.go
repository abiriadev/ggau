package wav

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"

	"github.com/ironpark/ggau"
)

var le = binary.LittleEndian

// Reader decodes a WAVE file. It is a ggau.Source, ggau.Seeker and ggau.Sized.
//
// It reads 8, 16, 24 and 32-bit PCM and 32 and 64-bit float, in RIFF, RF64 and
// BW64 files. Files with missing or wrong sizes play as far as their data
// goes. Samples that are not finite become 0.
type Reader struct {
	r      *bufio.Reader
	src    io.Reader
	seeker io.Seeker // nil if src cannot seek
	at     int64     // offset of r in src
	end    int64     // offset of the end of src, if seeker is set

	format ggau.Format
	decode func(dst []float32, src []byte)
	block  int // bytes per frame

	data   int64 // offset of the first frame
	frames int64 // -1 if unknown
	pos    int64
	err    error // sticky until a seek
	buf    []byte
}

var (
	_ ggau.Source = (*Reader)(nil)
	_ ggau.Seeker = (*Reader)(nil)
	_ ggau.Sized  = (*Reader)(nil)
)

// NewReader reads the header of a WAVE file from r. Seeking works if r is an
// io.Seeker. The Reader never closes r.
func NewReader(r io.Reader) (*Reader, error) {
	d := &Reader{r: bufio.NewReader(r), src: r, frames: -1}
	if err := d.findEnd(); err != nil {
		return nil, err
	}
	if err := d.header(); err != nil {
		return nil, err
	}
	d.buf = make([]byte, 32<<10/d.block*d.block)
	return d, nil
}

func (d *Reader) Format() ggau.Format { return d.format }

// Frames is the length of the file. It is unknown for a stream whose header
// does not tell, until the stream has ended.
func (d *Reader) Frames() (n int64, known bool) { return max(0, d.frames), d.frames >= 0 }

// ReadFrames implements ggau.Source. A file that is cut short ends with io.EOF
// after its last whole frame. ctx is checked between reads, so a reader that
// can block, such as a network stream, needs its own way to be interrupted.
func (d *Reader) ReadFrames(ctx context.Context, dst []float32) (n int, err error) {
	ch := d.format.Channels
	for len(dst) >= ch {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		if d.err != nil {
			return n, d.err
		}
		want := min(len(dst)/ch, len(d.buf)/d.block)
		if d.frames >= 0 {
			want = int(min(int64(want), d.frames-d.pos))
		}
		if want == 0 {
			return n, io.EOF
		}
		b, err := io.ReadFull(d.r, d.buf[:want*d.block])
		d.at += int64(b)
		k := b / d.block
		d.decode(dst[:k*ch], d.buf[:k*d.block])
		dst = dst[k*ch:]
		n += k
		d.pos += int64(k)
		if ended(err) {
			d.frames, err = d.pos, io.EOF
		}
		d.err = err
	}
	return n, nil
}

// CanSeek implements ggau.Seeker. It is true if the underlying reader can seek.
func (d *Reader) CanSeek() bool { return d.seeker != nil }

// SeekFrame implements ggau.Seeker. A frame past the end moves to the end. It
// fails with ErrUnsupported if the underlying reader cannot seek.
func (d *Reader) SeekFrame(ctx context.Context, frame int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.seeker == nil {
		return unsupported("seek in a stream")
	}
	if frame < 0 {
		return errors.New("wav: seek to a negative frame")
	}
	frame = min(frame, d.frames)
	if err := d.seek(d.data + frame*int64(d.block)); err != nil {
		d.err = err
		return err
	}
	d.pos, d.err = frame, nil
	return nil
}

func ended(err error) bool { return err == io.EOF || err == io.ErrUnexpectedEOF }

// findEnd learns whether the source can seek and where it ends.
func (d *Reader) findEnd() error {
	s, ok := d.src.(io.Seeker)
	if !ok {
		return nil
	}
	at, err := s.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil // such as an *os.File that is a pipe
	}
	end, err := s.Seek(0, io.SeekEnd)
	if err != nil {
		return nil
	}
	if _, err := s.Seek(at, io.SeekStart); err != nil {
		return err
	}
	d.seeker, d.at, d.end = s, at, end
	return nil
}

func (d *Reader) seek(to int64) error {
	if _, err := d.seeker.Seek(to, io.SeekStart); err != nil {
		return err
	}
	d.r.Reset(d.src)
	d.at = to
	return nil
}

func (d *Reader) fill(b []byte) error {
	n, err := io.ReadFull(d.r, b)
	d.at += int64(n)
	return err
}

func (d *Reader) skip(n int64) error {
	if d.seeker != nil && n > int64(d.r.Buffered()) {
		if n > d.end-d.at {
			return io.ErrUnexpectedEOF
		}
		return d.seek(d.at + n)
	}
	k, err := io.CopyN(io.Discard, d.r, n)
	d.at += k
	return err
}

// header reads up to the first byte of the audio.
func (d *Reader) header() error {
	var h [12]byte
	if err := d.fill(h[:]); err != nil {
		if ended(err) {
			return invalid("too short")
		}
		return err
	}
	switch string(h[:4]) {
	case "RIFF", "RF64", "BW64":
	case "RIFX":
		return unsupported("big-endian file")
	default:
		return invalid("no RIFF header")
	}
	if string(h[8:]) != "WAVE" {
		return invalid("a RIFF file, but not WAVE")
	}
	streamed := le.Uint32(h[4:]) == unknown32 || le.Uint32(h[4:]) == 0
	long := int64(-1) // the data size from ds64

	for {
		if err := d.fill(h[:8]); err != nil {
			return d.noData(err)
		}
		size := int64(le.Uint32(h[4:]))
		used := int64(0)
		var err error
		switch string(h[:4]) {
		case "ds64":
			var b [16]byte
			if used = int64(len(b)); size < used {
				return invalid("short ds64 chunk")
			}
			if err = d.fill(b[:]); err == nil {
				if long = int64(le.Uint64(b[8:])); long == 0 {
					long = -1 // never filled in
				}
			}
		case "fmt ":
			var b [40]byte
			used = min(size, int64(len(b)))
			if err = d.fill(b[:used]); err == nil {
				if err := d.setFormat(b[:used]); err != nil {
					return err
				}
			}
		case "data":
			if d.decode == nil {
				return invalid("no format before the data")
			}
			d.data = d.at
			d.setLength(size, long, streamed)
			return nil
		}
		if err == nil {
			err = d.skip(size - used)
		}
		if err == nil && size%2 == 1 {
			err = d.pad()
		}
		if err != nil {
			return d.noData(err)
		}
	}
}

func (d *Reader) noData(err error) error {
	if !ended(err) {
		return err
	}
	if d.decode == nil {
		return invalid("no format")
	}
	return invalid("no data")
}

// pad skips the byte after an odd-sized chunk, unless the writer forgot it.
func (d *Reader) pad() error {
	next, _ := d.r.Peek(4)
	switch string(next) {
	case "data", "fmt ", "fact", "LIST":
		return nil
	}
	return d.skip(1)
}

// setLength decides how many frames there are. size is the data chunk's own
// field, long the one from ds64 or negative, and streamed tells that the
// header's total size was never filled in.
func (d *Reader) setLength(size, long int64, streamed bool) {
	switch {
	case size == unknown32:
		size = long // negative without a usable ds64
	case size == 0 && (streamed || !d.chunkNext()):
		size = -1 // the writer never came back to fill it in
	}
	if d.seeker != nil {
		if rest := max(0, d.end-d.data); size < 0 || size > rest {
			size = rest
		}
	}
	if size >= 0 {
		d.frames = size / int64(d.block)
	}
}

// chunkNext reports whether the input ends here or goes on with a chunk,
// which means that a data chunk of size 0 really is empty.
func (d *Reader) chunkNext() bool {
	next, _ := d.r.Peek(4)
	for _, c := range next {
		if c < ' ' || c > '~' {
			return false
		}
	}
	return len(next) == 0 || len(next) == 4
}

func (d *Reader) setFormat(b []byte) error {
	if len(b) < 16 {
		return invalid("short format chunk")
	}
	tag := le.Uint16(b)
	channels := int(le.Uint16(b[2:]))
	rate := le.Uint32(b[4:])
	block := int(le.Uint16(b[12:]))
	bits := int(le.Uint16(b[14:]))
	if tag == tagExtensible {
		if len(b) < 40 {
			return invalid("short extensible format")
		}
		if tag = le.Uint16(b[24:]); string(b[26:]) != guidTail {
			return unsupported("subformat %x", b[24:])
		}
	}
	f := ggau.Format{SampleRate: int(min(rate, math.MaxInt32)), Channels: channels}
	if err := check(f); err != nil {
		return err
	}

	width := (bits + 7) / 8
	if tag == tagPCM && width == 3 && block == 4*channels {
		width = 4 // in the upper bits of a wider container
	}
	d.decode = nil // of an earlier format chunk
	switch {
	case bits == 0:
	case tag == tagPCM && width == 1:
		d.decode = decode8
	case tag == tagPCM && width == 2:
		d.decode = decode16
	case tag == tagPCM && width == 3:
		d.decode = decode24
	case tag == tagPCM && width == 4:
		d.decode = decode32
	case tag == tagFloat && bits == 32:
		d.decode = decodeFloat32
	case tag == tagFloat && bits == 64:
		d.decode = decodeFloat64
	case tag != tagPCM && tag != tagFloat:
		return unsupported("format 0x%04x", tag)
	}
	if d.decode == nil {
		return unsupported("%d-bit samples in format %d", bits, tag)
	}
	d.format, d.block = f, width*channels
	return nil
}

func decode8(dst []float32, src []byte) {
	for i := range dst {
		dst[i] = float32(int(src[i])-128) / (1 << 7)
	}
}

func decode16(dst []float32, src []byte) {
	for i := range dst {
		dst[i] = float32(int16(le.Uint16(src[2*i:]))) / (1 << 15)
	}
}

func decode24(dst []float32, src []byte) {
	for i := range dst {
		b := src[3*i:][:3]
		v := int32(uint32(b[0])<<8 | uint32(b[1])<<16 | uint32(b[2])<<24)
		dst[i] = float32(v) / (1 << 31)
	}
}

func decode32(dst []float32, src []byte) {
	for i := range dst {
		dst[i] = float32(int32(le.Uint32(src[4*i:]))) / (1 << 31)
	}
}

func decodeFloat32(dst []float32, src []byte) {
	for i := range dst {
		dst[i] = finite(math.Float32frombits(le.Uint32(src[4*i:])))
	}
}

func decodeFloat64(dst []float32, src []byte) {
	for i := range dst {
		dst[i] = finite(float32(math.Float64frombits(le.Uint64(src[8*i:]))))
	}
}

func finite(v float32) float32 {
	if v-v != 0 {
		return 0
	}
	return v
}
