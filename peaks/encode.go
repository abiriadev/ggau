package peaks

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"

	"github.com/ironpark/ggau"
)

// ErrInvalid reports a cache that is damaged or from another version. The
// remedy is to build it again.
var ErrInvalid = errors.New("invalid peaks data")

// The encoding is the header below, then the finest level only, since the
// others follow from it: for each bucket and channel three signed varints,
// the changes of max, of max+min and of rms since the bucket before. A CRC-32
// of everything before it comes last.
const (
	magic      = "GGPK"
	version    = 1
	headerSize = 24
)

// WriteTo encodes the audio covered so far, for Load to read later. It may be
// called while the Peaks grows. It implements io.WriterTo.
func (p *Peaks) WriteTo(w io.Writer) (int64, error) {
	frames, f := p.frames.Load(), p.Format()
	sum := crc32.NewIEEE()
	out := &counter{w: w}
	b := bufio.NewWriter(io.MultiWriter(out, sum))

	h := append(make([]byte, 0, 64), magic...)
	h = append(h, version, byte(f.Channels), 0, 0)
	h = binary.LittleEndian.AppendUint32(h, uint32(p.res))
	h = binary.LittleEndian.AppendUint32(h, uint32(f.SampleRate))
	h = binary.LittleEndian.AppendUint64(h, uint64(frames))
	b.Write(h) // bufio keeps the error for Flush

	var last [2]bucket
	for i := range (frames + int64(p.res) - 1) / int64(p.res) {
		h = h[:0]
		for c := range f.Channels {
			v, o := p.level[0].at(i, f.Channels, c), last[c]
			h = binary.AppendVarint(h, int64(v.max)-int64(o.max))
			h = binary.AppendVarint(h, int64(v.max)+int64(v.min)-int64(o.max)-int64(o.min))
			h = binary.AppendVarint(h, int64(v.rms)-int64(o.rms))
			last[c] = v
		}
		if _, err := b.Write(h); err != nil {
			return out.n, err
		}
	}
	if err := b.Flush(); err != nil {
		return out.n, err
	}
	_, err := out.Write(binary.LittleEndian.AppendUint32(nil, sum.Sum32()))
	return out.n, err
}

type counter struct {
	w io.Writer
	n int64
}

func (c *counter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

// Load reads what WriteTo wrote. The result is complete: it does not grow. It
// may read past the end of the encoding. Damaged data gives ErrInvalid.
func Load(r io.Reader) (*Peaks, error) {
	in := &summed{r: r}
	var h [headerSize]byte
	for i := range h {
		b, err := in.ReadByte()
		if err != nil {
			return nil, in.fail(err)
		}
		h[i] = b
	}
	if string(h[:4]) != magic {
		return nil, fmt.Errorf("peaks: %w: not a peaks file", ErrInvalid)
	}
	if h[4] != version {
		return nil, fmt.Errorf("peaks: %w: version %d", ErrInvalid, h[4])
	}
	le := binary.LittleEndian
	f := ggau.Format{SampleRate: int(int32(le.Uint32(h[12:]))), Channels: int(h[5])}
	res, frames := le.Uint32(h[8:]), int64(le.Uint64(h[16:]))
	if res < 1 || res > maxRes || frames < 0 {
		return nil, fmt.Errorf("peaks: %w: bad header", ErrInvalid)
	}
	p := New(Config{Resolution: int(res)})
	if f != (ggau.Format{}) || frames > 0 { // both are zero before Start
		if err := p.Start(f); err != nil {
			return nil, fmt.Errorf("peaks: %w: bad format", ErrInvalid)
		}
	}
	// Memory follows the data actually read, not the header's claim.
	var last [2]bucket
	for left := frames; left > 0; left -= int64(p.res) {
		for c := range f.Channels {
			if err := in.bucket(&last[c]); err != nil {
				return nil, in.fail(err)
			}
		}
		p.put(last[:f.Channels], left >= int64(p.res))
	}
	want := in.sum()
	var tail [4]byte
	for i := range tail {
		b, err := in.ReadByte()
		if err != nil {
			return nil, in.fail(err)
		}
		tail[i] = b
	}
	if le.Uint32(tail[:]) != want {
		return nil, fmt.Errorf("peaks: %w: checksum", ErrInvalid)
	}
	p.frames.Store(frames)
	p.closed.Store(true)
	return p, nil
}

// summed reads bytes and keeps the checksum of those taken.
type summed struct {
	r       io.Reader
	buf     [4096]byte
	at, end int
	crc     uint32
	err     error // from r
}

// fail explains why reading stopped with err.
func (s *summed) fail(err error) error {
	if s.err == nil {
		return fmt.Errorf("peaks: %w: %w", ErrInvalid, err)
	}
	if s.err == io.EOF {
		return fmt.Errorf("peaks: %w: cut short", ErrInvalid)
	}
	return fmt.Errorf("peaks: load: %w", s.err)
}

func (s *summed) sum() uint32 { return crc32.Update(s.crc, crc32.IEEETable, s.buf[:s.at]) }

func (s *summed) ReadByte() (byte, error) {
	if s.at == s.end {
		s.crc = s.sum()
		s.at, s.end = 0, 0
		n, err := io.ReadAtLeast(s.r, s.buf[:], 1)
		if n == 0 {
			s.err = err
			return 0, err
		}
		s.end = n
	}
	s.at++
	return s.buf[s.at-1], nil
}

// bucket turns the bucket before into the next one.
func (s *summed) bucket(b *bucket) error {
	var d [3]int64
	for i := range d {
		v, err := binary.ReadVarint(s)
		if err != nil {
			return err
		}
		if v < -1<<17 || v > 1<<17 {
			return errRange
		}
		d[i] = v
	}
	hi := int64(b.max) + d[0]
	lo := int64(b.max) + int64(b.min) + d[1] - hi
	rms := int64(b.rms) + d[2]
	if hi > math.MaxInt16 || lo < math.MinInt16 || lo > hi || rms < 0 || rms > math.MaxUint16 {
		return errRange
	}
	*b = bucket{int16(lo), int16(hi), uint16(rms)}
	return nil
}

var errRange = errors.New("value out of range")
