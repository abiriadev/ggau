package wav

import (
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/ironpark/ggau"
	"github.com/ironpark/ggau/internal/driver"
)

// Encoding is how a Writer stores samples.
type Encoding int

const (
	PCM16 Encoding = iota
	PCM24
	Float32
)

func (e Encoding) bytes() int { return int(e) + 2 }

// Option changes how a Writer works.
type Option func(*Writer)

// As stores samples in the given encoding instead of PCM16.
func As(e Encoding) Option { return func(w *Writer) { w.enc = e } }

// SkipGaps leaves lost frames out, so the file is shorter than the time it
// covers. By default they are written as silence.
func SkipGaps() Option { return func(w *Writer) { w.skipGaps = true } }

// Writer encodes a WAVE file. It is a ggau.Sink.
//
// If the underlying writer can seek, Close fills in the sizes and turns a file
// past 4 GiB into RF64. Until then, and always in a stream, the sizes are
// 0xFFFFFFFF, which readers take as "until the end"; a recording cut off by a
// crash therefore still opens.
type Writer struct {
	w        io.Writer
	enc      Encoding
	skipGaps bool

	seeker io.WriteSeeker // nil if w cannot seek
	base   int64          // offset of the file in seeker
	format ggau.Format
	head   int   // length of the header
	size   int64 // bytes of audio written
	state  int
	err    error // a failed write, which may have left part of a frame
	buf    []byte
	zero   []byte
}

const (
	idle = iota
	open
	closed
)

var _ ggau.Sink = (*Writer)(nil)

// NewWriter writes a file to w, which the caller still closes, after the
// Writer. For a complete header w must be an io.WriteSeeker, such as an
// *os.File not opened for appending.
func NewWriter(w io.Writer, opts ...Option) *Writer {
	e := &Writer{w: w}
	for _, o := range opts {
		o(e)
	}
	return e
}

// Start writes the header.
func (e *Writer) Start(f ggau.Format) error {
	if e.state != idle {
		return errors.New("wav: Start called twice")
	}
	if e.enc < PCM16 || e.enc > Float32 {
		return unsupported("encoding %d", e.enc)
	}
	if err := check(f); err != nil {
		return err
	}
	if s, ok := e.w.(io.WriteSeeker); ok {
		if at, err := s.Seek(0, io.SeekCurrent); err == nil {
			e.seeker, e.base = s, at
		}
	}
	e.format = f
	h := e.header(-1)
	if _, err := e.w.Write(h); err != nil {
		return fmt.Errorf("wav: write header: %w", err)
	}
	e.head = len(h)
	e.buf = make([]byte, 16<<10/e.block()*e.block())
	e.state = open
	return nil
}

func (e *Writer) block() int { return e.format.Channels * e.enc.bytes() }

// WriteBlock writes the frames lost before b as silence, then b. Samples
// outside [-1, 1] are clipped unless the encoding is Float32.
func (e *Writer) WriteBlock(b ggau.Block) error {
	if e.state != open {
		return fmt.Errorf("wav: %w", driver.ErrClosed)
	}
	if e.err != nil {
		return e.err
	}
	if b.Gap > 0 && !e.skipGaps {
		if err := e.silence(b.Gap); err != nil {
			return err
		}
	}
	width := e.enc.bytes()
	s := b.Samples[:len(b.Samples)/e.format.Channels*e.format.Channels]
	for len(s) > 0 {
		n := min(len(s), len(e.buf)/width)
		e.encode(e.buf, s[:n])
		if err := e.write(e.buf[:n*width]); err != nil {
			return err
		}
		s = s[n:]
	}
	return nil
}

func (e *Writer) silence(frames int64) error {
	if e.zero == nil {
		e.zero = make([]byte, 64<<10/e.block()*e.block())
	}
	per := int64(len(e.zero) / e.block())
	for frames > 0 {
		n := min(frames, per)
		if err := e.write(e.zero[:n*int64(e.block())]); err != nil {
			return err
		}
		frames -= n
	}
	return nil
}

func (e *Writer) write(b []byte) error {
	n, err := e.w.Write(b)
	e.size += int64(n)
	if err != nil {
		e.err = fmt.Errorf("wav: write: %w", err)
	}
	return e.err
}

func (e *Writer) encode(dst []byte, src []float32) {
	switch e.enc {
	case PCM16:
		for i, v := range src {
			le.PutUint16(dst[2*i:], uint16(quantize(v, 1<<15)))
		}
	case PCM24:
		for i, v := range src {
			q := quantize(v, 1<<23)
			b := dst[3*i:][:3]
			b[0], b[1], b[2] = byte(q), byte(q>>8), byte(q>>16)
		}
	case Float32:
		for i, v := range src {
			le.PutUint32(dst[4*i:], math.Float32bits(v))
		}
	}
}

// quantize rounds v*full to the nearest integer in [-full, full-1].
func quantize(v float32, full float64) int32 {
	if v != v {
		return 0
	}
	return int32(max(-full, min(full-1, math.RoundToEven(float64(v)*full))))
}

// Close completes the file. It does not close the underlying writer.
func (e *Writer) Close() error {
	was := e.state
	e.state = closed
	if was != open {
		return nil
	}
	// Whole frames only, in case the last write failed.
	size := e.size / int64(e.block()) * int64(e.block())
	if e.seeker == nil {
		if e.size%2 == 1 {
			_, err := e.w.Write([]byte{0})
			return closing(err)
		}
		return nil
	}
	// The sizes go first: they need no more disk space, and the padding may.
	if err := e.patch(0, e.header(size)); err != nil {
		return closing(err)
	}
	if size%2 == 1 {
		return closing(e.patch(int64(e.head)+size, []byte{0}))
	}
	_, err := e.seeker.Seek(e.base+int64(e.head)+size, io.SeekStart)
	return closing(err)
}

func closing(err error) error {
	if err != nil {
		return fmt.Errorf("wav: complete the file: %w", err)
	}
	return nil
}

func (e *Writer) patch(at int64, b []byte) error {
	if _, err := e.seeker.Seek(e.base+at, io.SeekStart); err != nil {
		return err
	}
	_, err := e.seeker.Write(b)
	return err
}

// header builds everything before the audio. Its length does not depend on
// size, which is negative while unknown.
func (e *Writer) header(size int64) []byte {
	b := make([]byte, 12, 128)
	copy(b, "RIFF")
	copy(b[8:], "WAVE")
	if e.seeker != nil {
		b = append(b, "JUNK\x1c\x00\x00\x00"...) // becomes ds64 in RF64
		b = append(b, make([]byte, 28)...)
	}

	tag, extra := tagPCM, 0
	if e.enc == Float32 {
		tag, extra = tagFloat, 2 // an empty extension, required when not PCM
	}
	b = append(b, "fmt "...)
	b = le.AppendUint32(b, uint32(16+extra))
	b = le.AppendUint16(b, uint16(tag))
	b = le.AppendUint16(b, uint16(e.format.Channels))
	b = le.AppendUint32(b, uint32(e.format.SampleRate))
	b = le.AppendUint32(b, uint32(e.format.SampleRate*e.block()))
	b = le.AppendUint16(b, uint16(e.block()))
	b = le.AppendUint16(b, uint16(8*e.enc.bytes()))
	b = append(b, make([]byte, extra)...)

	fact := 0
	if e.enc == Float32 {
		b = append(b, "fact\x04\x00\x00\x00"...)
		fact = len(b)
		b = le.AppendUint32(b, unknown32)
	}
	b = append(b, "data"...)
	b = le.AppendUint32(b, unknown32)

	le.PutUint32(b[4:], unknown32)
	if size < 0 {
		return b
	}
	frames := size / int64(e.block())
	total := int64(len(b)) - 8 + size + size%2
	if total >= unknown32 {
		copy(b, "RF64")
		copy(b[12:], "ds64")
		le.PutUint64(b[20:], uint64(total))
		le.PutUint64(b[28:], uint64(size))
		le.PutUint64(b[36:], uint64(frames))
		return b
	}
	le.PutUint32(b[4:], uint32(total))
	le.PutUint32(b[len(b)-4:], uint32(size))
	if fact > 0 {
		le.PutUint32(b[fact:], uint32(frames))
	}
	return b
}
