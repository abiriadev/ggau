// Package flac decodes FLAC audio files. A Reader implements ggau.Source,
// ggau.Seeker and ggau.Sized. It handles one or two channels only.
package flac

import (
	"bufio"
	"bytes"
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
	fixed     int64         // block size if all but the last frame have the same, or 0
	index     []seekPoint   // built only if a search for a frame fails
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
	var fixed int64
	if info.BlockSizeMin == info.BlockSizeMax {
		fixed = int64(info.BlockSizeMax)
	}
	return &Reader{
		br:        br,
		rs:        rs,
		dataStart: dataStart,
		fixed:     fixed,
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
					// A file cut short may end before the frame sought.
					d.pos -= d.skip
					d.skip = 0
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
	if !d.indexed && d.frames >= 0 {
		if target >= d.frames {
			d.pos = d.frames
			d.atEOF = true
			return nil
		}
		pt, ok, err := d.search(ctx, target)
		if err != nil {
			d.err = err
			return err
		}
		if ok {
			return d.jump(pt, target)
		}
	}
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
	return d.jump(d.index[i], target)
}

// jump goes to a frame in the FLAC frame at pt or in one of those after it.
func (d *Reader) jump(pt seekPoint, target int64) error {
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

const (
	// searchStop is how many bytes before a frame are decoded rather than
	// searched further.
	searchStop = 32 << 10
	// searchSpan is how far to look for the start of a frame. The largest
	// frames of two channels are shorter.
	searchSpan = 1 << 20
	// maxHeader is the size of the longest header of a frame.
	maxHeader = 16
)

// search finds a FLAC frame shortly before the target or with it, by halving
// the part of the file it can be in. ok is false if the stream does not allow
// that: an index is needed then.
func (d *Reader) search(ctx context.Context, target int64) (pt seekPoint, ok bool, err error) {
	end, err := d.rs.Seek(0, io.SeekEnd)
	if err != nil {
		return pt, false, nil // the index does without the end
	}
	if _, err := d.rs.Seek(d.dataStart, io.SeekStart); err != nil {
		return pt, false, err
	}
	d.br.Reset(d.rs)
	b, _ := d.br.Peek(maxHeader)
	if !d.countsFromZero(b) {
		return pt, false, nil
	}
	like := [4]byte(b)
	pt = seekPoint{offset: d.dataStart}
	lo, hi := d.dataStart, end // hi is where the target is known to be before
	top := d.frames
	for hi-lo > searchStop {
		if err := ctx.Err(); err != nil {
			return pt, false, err
		}
		mid := lo + (hi-lo)/2
		next, found, err := d.frameAfter(ctx, like, mid, hi, pt.sample, top)
		if err != nil {
			return pt, false, err
		}
		switch {
		case !found || next.sample > target:
			hi = mid
			if found {
				top = next.sample
			}
		default:
			pt, lo = next, next.offset
		}
	}
	// What looks like a header may be music. The checksum of a whole frame
	// tells.
	if _, err := d.rs.Seek(pt.offset, io.SeekStart); err != nil {
		return pt, false, err
	}
	d.br.Reset(d.rs)
	var fr *frame.Frame
	perr := safeCall(func() error {
		var e error
		fr, e = frame.Parse(d.br)
		return e
	})
	if perr != nil || fr == nil {
		return pt, false, nil
	}
	sample, ok := d.sampleOf(&fr.Header)
	return pt, ok && sample == pt.sample, nil
}

// countsFromZero reports whether the numbers of the FLAC frames tell where in
// the file they are, given the header of the first. They do not if the file was
// cut out of a longer one, or if its own header has another block size.
func (d *Reader) countsFromZero(first []byte) bool {
	h, ok := parseHeader(first)
	if !ok {
		return false
	}
	if n, ok := d.sampleOf(h); !ok || n != 0 {
		return false
	}
	// Only the last frame may be shorter.
	return !h.HasFixedBlockSize || int64(h.BlockSize) == d.fixed || int64(h.BlockSize) == d.frames
}

// parseHeader reads the header of a FLAC frame that b starts with.
func parseHeader(b []byte) (h *frame.Header, ok bool) {
	var fr *frame.Frame
	err := safeCall(func() error {
		var e error
		fr, e = frame.New(bytes.NewReader(b))
		return e
	})
	if err != nil || fr == nil {
		return nil, false
	}
	return &fr.Header, true
}

// frameAfter finds the first FLAC frame that starts in [from, to) and has a
// sample number in (after, before). like is how the first frame starts.
func (d *Reader) frameAfter(ctx context.Context, like [4]byte, from, to, after, before int64) (pt seekPoint, found bool, err error) {
	if _, err := d.rs.Seek(from, io.SeekStart); err != nil {
		return pt, false, err
	}
	d.br.Reset(d.rs)
	to = min(to, from+searchSpan)
	for off := from; off < to; off++ {
		if (off-from)%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return pt, false, err
			}
		}
		b, err := d.br.Peek(maxHeader)
		if len(b) < 2 {
			if err == io.EOF {
				err = nil
			}
			return pt, false, err
		}
		// All frames have the sync code, the kind of block size, the sample
		// rate and the sample size in common.
		if len(b) >= 4 && b[0] == like[0] && b[1] == like[1] && b[2]&0x0f == like[2]&0x0f && b[3]&0x0f == like[3]&0x0f {
			if h, ok := parseHeader(b); ok && h.Channels.Count() == d.format.Channels {
				if s, ok := d.sampleOf(h); ok && s > after && s < before {
					return seekPoint{sample: s, offset: off, frames: int(h.BlockSize)}, true, nil
				}
			}
		}
		if _, err := d.br.Discard(1); err != nil {
			return pt, false, err
		}
	}
	return pt, false, nil
}

// sampleOf is the number of a FLAC frame's first sample. ok is false if the
// header does not tell.
func (d *Reader) sampleOf(h *frame.Header) (n int64, ok bool) {
	if h.Num > math.MaxInt64>>16 {
		return 0, false
	}
	if !h.HasFixedBlockSize {
		return int64(h.Num), true
	}
	// The last frame may be shorter, so its own size does not do.
	return int64(h.Num) * d.fixed, d.fixed > 0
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
