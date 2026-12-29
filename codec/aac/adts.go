package aac

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"slices"

	"github.com/gen2brain/aac"
)

const (
	adtsHeader = 7
	id3v1      = 128 // the size of the tag
	// maxJunk is how much other data is passed over to find the first frame,
	// besides a tag, and those of a stream that are read to learn the format.
	maxJunk = 1 << 20
	// maxHole is how much other data a file may have between two frames. After
	// more the audio has ended. It is large, as tags with pictures may follow.
	maxHole = 64 << 20
	// maxTags is how many ID3v2 tags may be in front, and maxTagged how many
	// bytes they may have together. They may have pictures in them.
	maxTags   = 16
	maxTagged = 64 << 20
	// indexEvery is how many frames there are for each one in the index.
	indexEvery = 32
)

// errJunk reports more than maxJunk.
var errJunk = invalid("no AAC frames")

// place is where a frame is.
type place struct {
	offset int64
	unit   int64 // the number of its first unit
}

// adts reads the frames of an ADTS stream. Whether a frame starts at some
// place depends only on what is there, so that reading from any frame gives
// the same ones after it.
type adts struct {
	in     *input
	config aac.Config
	first  []byte  // the header of the first frame
	size   int     // of the frame returned last, which is still to be skipped
	junk   int     // how much other data came while maxJunk held
	index  []place // of every so many frames
	total  int64   // of the units, -1 if unknown

	// Without seeking, the frames that are read to learn the format are kept
	// until seek goes back to them.
	kept   [][]byte
	learnt bool
}

func newADTS(ctx context.Context, in *input) (*adts, error) {
	s := &adts{in: in, total: -1}
	if err := s.skipTags(); err != nil {
		return nil, err
	}
	_, n, err := s.next(ctx)
	if err == io.EOF {
		return nil, errJunk
	}
	if err != nil {
		return nil, err
	}
	if in.s == nil {
		s.size, s.kept = 0, nil // it is still there to be read again
		return s, nil
	}
	s.total = 0
	for i := 0; err == nil; i++ {
		if i%indexEvery == 0 {
			s.index = append(s.index, place{in.at, s.total})
		}
		if s.total += int64(n); s.total > maxUnits {
			return nil, unsupported("more than %d access units", maxUnits)
		}
		_, n, err = s.next(ctx)
	}
	if err != io.EOF {
		return nil, err
	}
	_, err = s.seek(ctx, 0)
	return s, err
}

// skipTags passes over the ID3v2 tags in front. NewReader cannot be canceled,
// and a stream may have no end of them.
func (s *adts) skipTags() error {
	left := maxTagged
	for range maxTags + 1 {
		size, err := s.tag()
		if err != nil || size == 0 {
			return err
		}
		if left -= size; left < 0 {
			return errJunk
		}
		if s.in.s != nil {
			err = s.in.seek(s.in.at + int64(size))
		} else {
			err = s.in.skip(size)
		}
		if err == io.EOF {
			return nil // it is cut off, and there is no frame
		}
		if err != nil {
			return err
		}
	}
	return errJunk
}

// tag returns the size of the ID3v2 tag that is next, or 0 if there is none.
func (s *adts) tag() (int, error) {
	b, err := s.in.br.Peek(10)
	if err != nil && err != io.EOF {
		return 0, err
	}
	if len(b) < 10 || string(b[:3]) != "ID3" || (b[6]|b[7]|b[8]|b[9])&0x80 != 0 {
		return 0, nil
	}
	size := 10 + (int(b[6])<<21 | int(b[7])<<14 | int(b[8])<<7 | int(b[9]))
	if b[5]&0x10 != 0 {
		size += 10 // a footer
	}
	return size, nil
}

// alike reports whether b starts with a header of the same stream as another.
func alike(b, other []byte) bool {
	return b[0] == 0xff && b[1]&0xf6 == 0xf0 && b[1]&8 == other[1]&8 && b[2]&0xfd == other[2]&0xfd && b[3]&0xc0 == other[3]&0xc0
}

// follows reports whether after starts with a whole header of the same stream as
// that in b.
func follows(after, b []byte) bool {
	if len(after) < adtsHeader || !alike(after, b) {
		return false
	}
	_, err := aac.ParseADTS(after)
	return err == nil
}

// blocks is how many units a frame has.
func blocks(header []byte) int { return int(header[6]&3) + 1 }

// frame returns the size of the frame at the start of what is to be read, or 0
// if there is none.
func (s *adts) frame(b []byte) (int, error) {
	if !alike(b, b) {
		return 0, nil
	}
	h, err := aac.ParseADTS(b)
	if err != nil {
		return 0, nil
	}
	other := s.first != nil && !alike(b, s.first)
	if s.first != nil && !other && h.Blocks == blocks(s.first) {
		b, err = s.in.br.Peek(h.FrameLength)
		if err != nil && err != io.EOF {
			return 0, err
		}
		if len(b) < h.FrameLength {
			return 0, nil // cut off
		}
		return h.FrameLength, nil
	}
	// The first one, and one with another number of units than that, is to be
	// followed by another, or the end.
	b, err = s.in.br.Peek(h.FrameLength + adtsHeader)
	if err != nil && err != io.EOF {
		return 0, err
	}
	if len(b) < h.FrameLength {
		return 0, nil
	}
	if other {
		// By itself it is junk.
		if !follows(b[h.FrameLength:], b) {
			return 0, nil
		}
		return 0, unsupported("a stream that changes its format")
	}
	if after := b[h.FrameLength:]; len(after) == adtsHeader && !follows(after, b) && string(after[:3]) != "TAG" && string(after) != "APETAGE" {
		return 0, nil
	}
	if s.first == nil {
		s.first, s.config = slices.Clone(b[:adtsHeader]), h.Config
	}
	return h.FrameLength, nil
}

func (s *adts) next(ctx context.Context) ([]byte, int, error) {
	if s.learnt && len(s.kept) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		b := s.kept[0]
		s.kept[0] = nil // so that its memory can be used again
		if s.kept = s.kept[1:]; len(s.kept) == 0 {
			s.kept = nil
		}
		return b, blocks(b), nil
	}
	if err := s.in.skip(s.size); err != nil {
		return nil, 0, err
	}
	s.size = 0
	for hole := 0; ; {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		b, err := s.in.br.Peek(adtsHeader)
		if err != nil {
			return nil, 0, err
		}
		size, err := s.frame(b)
		if err != nil {
			return nil, 0, err
		}
		if size > 0 {
			if b, err = s.in.br.Peek(size); err != nil {
				return nil, 0, err
			}
			s.size = size
			if s.in.s == nil && !s.learnt {
				s.kept = append(s.kept, slices.Clone(b))
			}
			return b, blocks(b), nil
		}
		// An ID3v1 tag is the last of a file. Its text is not to be searched.
		if string(b[:3]) == "TAG" {
			if rest, err := s.in.br.Peek(id3v1 + 1); err == io.EOF && len(rest) == id3v1 {
				return nil, 0, io.EOF
			}
		}
		// Go on where a header or that tag may be.
		b, _ = s.in.br.Peek(s.in.br.Buffered())
		n := len(b)
		if at := bytes.IndexByte(b[1:], 0xff); at >= 0 {
			n = at + 1
		}
		if at := bytes.Index(b[1:n], []byte("TAG")); at >= 0 {
			n = at + 1
		}
		if err := s.in.skip(n); err != nil {
			return nil, 0, err
		}
		if hole += n; hole > maxHole && s.in.s != nil {
			return nil, 0, io.EOF
		}
		// NewReader cannot be canceled, and a stream may have no end.
		if s.first == nil || s.in.s == nil && !s.learnt {
			if s.junk += n; s.junk > maxJunk {
				return nil, 0, errJunk
			}
		}
	}
}

func (s *adts) seek(ctx context.Context, n int64) (int64, error) {
	if s.in.s == nil {
		s.learnt = true // it only goes back to the start
		return 0, nil
	}
	i, found := slices.BinarySearchFunc(s.index, n, func(p place, n int64) int { return cmp.Compare(p.unit, n) })
	if !found {
		i--
	}
	s.size = 0
	if err := s.in.jump(s.index[i].offset); err != nil {
		return 0, err
	}
	for at := s.index[i].unit; ; {
		_, k, err := s.next(ctx)
		if err != nil {
			return 0, err
		}
		if at+int64(k) > n {
			s.size = 0 // it is still there to be read again
			return at, nil
		}
		at += int64(k)
	}
}

func (s *adts) count() int64 { return s.total }

func (s *adts) decode(dec *aac.Decoder, dst []float32, pack []byte) ([]float32, error) {
	return dec.DecodeADTS(dst, pack)
}
