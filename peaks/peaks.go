// Package peaks keeps the minimum, maximum and RMS of audio at several
// resolutions, for drawing waveforms at any zoom.
//
// Build fills a Peaks from a file in the background. For a recording, New
// returns a Peaks that is itself the ggau.Sink. Either way it can be drawn
// while it grows.
package peaks

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"sync/atomic"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/internal/mix"
)

// DefaultResolution is the number of frames in the finest bucket unless
// Config says otherwise, about 11 ms at 48 kHz.
const DefaultResolution = 512

// Mix, as a channel number, stands for all channels together.
const Mix = -1

const (
	factor     = 4 // buckets of one level in a bucket of the next (1 << factorShift)
	levels     = 12
	chunkShift = 10
	chunkSize  = 1 << chunkShift // 1024 buckets
	chunkMask  = chunkSize - 1
	maxRes     = 1 << 16
)

// Config sets up a Peaks. The zero value is ready to use.
type Config struct {
	// Resolution is the number of frames in the finest bucket, up to 65536.
	// Memory grows as it shrinks. Zero means DefaultResolution.
	Resolution int
}

// Peak describes a stretch of audio. Values are limited to [-1, 1].
type Peak struct {
	Min, Max, RMS float32
}

// Peaks is a growing overview of one piece of audio. The Sink methods, Start,
// WriteBlock and Close, belong to one goroutine; all others may be called at
// any time from any goroutine and never wait for the writer or delay it.
type Peaks struct {
	res    int
	format atomic.Pointer[ggau.Format]
	frames atomic.Int64
	closed atomic.Bool
	level  [levels]level

	acc  [2]sum // the bucket being filled, per channel
	have int    // frames in acc
}

var _ ggau.Sink = (*Peaks)(nil)

// bucket is a Peak in 6 bytes.
type bucket struct {
	min, max int16
	rms      uint16
}

// level is an append-only list. Buckets below n never change, so readers need
// no lock.
type level struct {
	n      atomic.Int64 // buckets, each with one entry per channel
	chunks atomic.Pointer[[][]bucket]
}

func (l *level) at(i int64, ch, c int) bucket {
	u := uint64(i)
	return (*l.chunks.Load())[u>>chunkShift][int(u&chunkMask)*ch+c]
}

func (l *level) add(b []bucket) {
	n, ch := l.n.Load(), len(b)
	u := uint64(n)
	if u&chunkMask == 0 {
		var list [][]bucket
		if p := l.chunks.Load(); p != nil {
			list = *p
		}
		// Appending in place is safe: readers do not look past their own length.
		list = append(list, make([]bucket, chunkSize*ch))
		l.chunks.Store(&list)
	}
	copy((*l.chunks.Load())[u>>chunkShift][int(u&chunkMask)*ch:], b)
	l.n.Store(n + 1)
}

// sum gathers the values of a bucket.
type sum struct {
	min, max float32
	power    float64 // sum of squares
}

func (s *sum) add(v float32) {
	if v != v {
		return
	}
	if v < s.min {
		s.min = v
	}
	if v > s.max {
		s.max = v
	}
	s.power += float64(v) * float64(v)
}

var empty = sum{min: math.MaxFloat32, max: -math.MaxFloat32}

func (s *sum) bucket(frames int) bucket {
	if s.min > s.max { // nothing but NaN
		return bucket{}
	}
	rms := math.Sqrt(s.power / float64(frames))
	// Outward, so that a quiet sound never looks like silence.
	return bucket{
		min: int16(math.Floor(limit(s.min) * math.MaxInt16)),
		max: int16(math.Ceil(limit(s.max) * math.MaxInt16)),
		rms: uint16(math.Round(min(1, rms) * math.MaxUint16)),
	}
}

func limit(v float32) float64 { return float64(max(-1, min(1, v))) }

// New returns an empty Peaks, to be used as the Sink of a recording.
func New(cfg Config) *Peaks {
	p := &Peaks{res: cfg.Resolution}
	if p.res == 0 {
		p.res = DefaultResolution
	}
	p.acc = [2]sum{empty, empty}
	return p
}

// Start implements ggau.Sink.
func (p *Peaks) Start(f ggau.Format) error {
	switch {
	case p.closed.Load():
		return fmt.Errorf("peaks: %w", ggau.ErrClosed)
	case p.format.Load() != nil:
		return errors.New("peaks: already started")
	case f.Channels < 1 || f.Channels > 2 || f.SampleRate < 1:
		return fmt.Errorf("peaks: %d channels at %d Hz: %w", f.Channels, f.SampleRate, ggau.ErrUnsupported)
	case p.res < 1 || p.res > maxRes:
		return fmt.Errorf("peaks: resolution of %d frames is out of range", p.res)
	}
	p.format.Store(&f)
	return nil
}

// WriteBlock implements ggau.Sink. Lost frames count as silence, which keeps
// the time line right.
func (p *Peaks) WriteBlock(b ggau.Block) error {
	f := p.format.Load()
	if f == nil || p.closed.Load() {
		return fmt.Errorf("peaks: %w", ggau.ErrClosed)
	}
	if b.Gap > 0 {
		p.silence(b.Gap, f.Channels)
	}
	p.append(b.Samples, f.Channels)
	return nil
}

// Close implements ggau.Sink. It adds the last, partly filled bucket.
func (p *Peaks) Close() error {
	if f := p.format.Load(); f != nil && !p.closed.Load() && p.have > 0 {
		p.flush(f.Channels)
	}
	p.closed.Store(true)
	return nil
}

func (p *Peaks) append(s []float32, ch int) {
	for len(s) >= ch {
		n := min(p.res-p.have, len(s)/ch)
		part := s[:n*ch]
		if ch == 1 {
			minV, maxV, sumSq, valid := mix.StatsMono(part)
			if valid {
				p.acc[0].min = min(p.acc[0].min, minV)
				p.acc[0].max = max(p.acc[0].max, maxV)
				p.acc[0].power += sumSq
			}
		} else {
			min0, max0, min1, max1, sumSq0, sumSq1, valid0, valid1 := mix.StatsStereo(part)
			if valid0 {
				p.acc[0].min = min(p.acc[0].min, min0)
				p.acc[0].max = max(p.acc[0].max, max0)
				p.acc[0].power += sumSq0
			}
			if valid1 {
				p.acc[1].min = min(p.acc[1].min, min1)
				p.acc[1].max = max(p.acc[1].max, max1)
				p.acc[1].power += sumSq1
			}
		}
		s = s[n*ch:]
		if p.have += n; p.have == p.res {
			p.flush(ch)
		}
	}
}

func (p *Peaks) silence(frames int64, ch int) {
	for frames > 0 {
		n := min(int64(p.res-p.have), frames)
		for c := range ch {
			p.acc[c].add(0)
		}
		frames -= n
		if p.have += int(n); p.have == p.res {
			p.flush(ch)
		}
	}
}

func (p *Peaks) flush(ch int) {
	var b [2]bucket
	for c := range ch {
		b[c] = p.acc[c].bucket(p.have)
		p.acc[c] = empty
	}
	frames := p.frames.Load() + int64(p.have)
	p.put(b[:ch], p.have == p.res)
	p.have = 0
	p.frames.Store(frames)
}

// put adds a bucket to the finest level and those it completes above.
func (p *Peaks) put(b []bucket, whole bool) {
	p.level[0].add(b)
	if !whole {
		return // only the last bucket is partial, and it has no parent
	}
	for l := 1; l < levels && p.level[l-1].n.Load()%factor == 0; l++ {
		below := &p.level[l-1]
		first := below.n.Load() - factor
		var up [2]bucket
		for c := range b {
			var t total
			for i := range int64(factor) {
				t.add(below.at(first+i, len(b), c), 1)
			}
			up[c] = bucket{t.min, t.max, uint16(math.Round(math.Sqrt(t.power / t.weight)))}
		}
		p.level[l].add(up[:len(b)])
	}
}

// total combines buckets.
type total struct {
	min, max      int16
	power, weight float64
}

func (t *total) add(b bucket, weight float64) {
	if t.weight == 0 {
		t.min, t.max = b.min, b.max
	}
	t.min, t.max = min(t.min, b.min), max(t.max, b.max)
	t.power += float64(b.rms) * float64(b.rms) * weight
	t.weight += weight
}

// Format is the audio's format, or the zero Format before Start.
func (p *Peaks) Format() ggau.Format {
	if f := p.format.Load(); f != nil {
		return *f
	}
	return ggau.Format{}
}

// Resolution is the number of frames in the finest bucket.
func (p *Peaks) Resolution() int { return p.res }

// Frames is the length covered so far. It grows by whole buckets until Close.
func (p *Peaks) Frames() int64 { return p.frames.Load() }

// Complete reports whether the Peaks is complete and will not grow any more.
func (p *Peaks) Complete() bool { return p.closed.Load() }

// Read divides the frames from from up to to into len(dst) columns of equal
// width and fills in the peak of each, for one channel or for Mix. A bucket on
// the edge of two columns goes to the right one only, so no peak is drawn
// twice; columns narrower than a bucket repeat it. Columns outside the audio are zero. The
// cost depends on the number of columns and hardly on the range.
func (p *Peaks) Read(dst []Peak, channel int, from, to int64) {
	clear(dst)
	frames := p.frames.Load() // before the format and the buckets it promises
	ch := p.Format().Channels
	if channel < Mix || channel >= ch || to <= from || frames == 0 || len(dst) == 0 {
		return
	}
	var levelN [levels]int64
	var levelChunks [levels][][]bucket
	for l := range levels {
		n := p.level[l].n.Load()
		levelN[l] = n
		if n > 0 {
			if cp := p.level[l].chunks.Load(); cp != nil {
				levelChunks[l] = *cp
			}
		}
	}
	res := int64(p.res)
	fullBuckets := frames / res
	count := (frames + res - 1) / res
	width := float64(to) - float64(from)
	nCols := float64(len(dst))
	fFrames := float64(frames)

	if channel == Mix && ch == 2 {
		a := float64(from)
		for i := range dst {
			b := float64(from) + width*float64(i+1)/nCols
			if b <= 0 || a >= fFrames {
				a = b
				continue
			}
			lo := int64(max(0, a)) / res
			hi := count
			if b < fFrames {
				hi = int64(b) / res
			}
			a = b
			hi = min(max(hi, lo+1), count)

			mn, mx := int16(math.MaxInt16), int16(math.MinInt16)
			var power, weight float64
			if hi <= fullBuckets {
				for lo < hi {
					l := min((bits.Len64(uint64(hi-lo))-1)>>1, levels-1)
					if lo != 0 {
						if tz := bits.TrailingZeros64(uint64(lo)) >> 1; tz < l {
							l = tz
						}
					}
					shift := 2 * uint(l)
					span := int64(1) << shift
					idx := uint64(lo) >> shift
					off := int(idx&chunkMask) * 2
					chunk := levelChunks[l][idx>>chunkShift]
					b0, b1 := chunk[off], chunk[off+1]
					mn = min(mn, b0.min, b1.min)
					mx = max(mx, b0.max, b1.max)
					r0, r1 := uint32(b0.rms), uint32(b1.rms)
					w := float64(span)
					power += float64(uint64(r0)*uint64(r0)+uint64(r1)*uint64(r1)) * w
					weight += 2 * w
					lo += span
				}
			} else {
				for lo < hi {
					l := min((bits.Len64(uint64(hi-lo))-1)>>1, levels-1)
					if lo != 0 {
						if tz := bits.TrailingZeros64(uint64(lo)) >> 1; tz < l {
							l = tz
						}
					}
					for l > 0 && lo>>(2*uint(l)) >= levelN[l] {
						l--
					}
					shift := 2 * uint(l)
					span := int64(1) << shift
					idx := uint64(lo) >> shift
					off := int(idx&chunkMask) * 2
					chunk := levelChunks[l][idx>>chunkShift]
					b0, b1 := chunk[off], chunk[off+1]
					mn = min(mn, b0.min, b1.min)
					mx = max(mx, b0.max, b1.max)
					r0, r1 := uint32(b0.rms), uint32(b1.rms)
					w := float64(min(span*res, frames-lo*res))
					power += float64(uint64(r0)*uint64(r0)+uint64(r1)*uint64(r1)) * w
					weight += 2 * w
					lo += span
				}
			}
			if weight > 0 {
				dst[i] = Peak{
					Min: float32(mn) / math.MaxInt16,
					Max: float32(mx) / math.MaxInt16,
					RMS: float32(math.Sqrt(power/weight) / math.MaxUint16),
				}
			}
		}
		return
	}

	c := channel
	if channel == Mix {
		c = 0
	}
	a := float64(from)
	for i := range dst {
		b := float64(from) + width*float64(i+1)/nCols
		if b <= 0 || a >= fFrames {
			a = b
			continue
		}
		lo := int64(max(0, a)) / res
		hi := count
		if b < fFrames {
			hi = int64(b) / res
		}
		a = b
		hi = min(max(hi, lo+1), count)

		mn, mx := int16(math.MaxInt16), int16(math.MinInt16)
		var power, weight float64
		if hi <= fullBuckets {
			for lo < hi {
				l := min((bits.Len64(uint64(hi-lo))-1)>>1, levels-1)
				if lo != 0 {
					if tz := bits.TrailingZeros64(uint64(lo)) >> 1; tz < l {
						l = tz
					}
				}
				shift := 2 * uint(l)
				span := int64(1) << shift
				idx := uint64(lo) >> shift
				off := int(idx&chunkMask)*ch + c
				bk := levelChunks[l][idx>>chunkShift][off]
				mn = min(mn, bk.min)
				mx = max(mx, bk.max)
				r := uint32(bk.rms)
				w := float64(span)
				power += float64(uint64(r)*uint64(r)) * w
				weight += w
				lo += span
			}
		} else {
			for lo < hi {
				l := min((bits.Len64(uint64(hi-lo))-1)>>1, levels-1)
				if lo != 0 {
					if tz := bits.TrailingZeros64(uint64(lo)) >> 1; tz < l {
						l = tz
					}
				}
				for l > 0 && lo>>(2*uint(l)) >= levelN[l] {
					l--
				}
				shift := 2 * uint(l)
				span := int64(1) << shift
				idx := uint64(lo) >> shift
				off := int(idx&chunkMask)*ch + c
				bk := levelChunks[l][idx>>chunkShift][off]
				mn = min(mn, bk.min)
				mx = max(mx, bk.max)
				r := uint32(bk.rms)
				w := float64(min(span*res, frames-lo*res))
				power += float64(uint64(r)*uint64(r)) * w
				weight += w
				lo += span
			}
		}
		if weight > 0 {
			dst[i] = Peak{
				Min: float32(mn) / math.MaxInt16,
				Max: float32(mx) / math.MaxInt16,
				RMS: float32(math.Sqrt(power/weight) / math.MaxUint16),
			}
		}
	}
}
