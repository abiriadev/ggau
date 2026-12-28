package aac

import (
	"context"
	"encoding/binary"
	"io"
	"iter"
	"math"

	"github.com/gen2brain/aac"
)

const (
	// maxMovie is the size of the largest index of a file. It may have
	// pictures in it.
	maxMovie = 128 << 20
	// maxUnits is how many access units a file may have, over 4 days.
	maxUnits = 1 << 24
	// maxBoxes is how many boxes are looked at before the index is found.
	maxBoxes = 1 << 16
)

// mp4 reads the access units of the first AAC track in an MP4 file
// (ISO 14496-12).
type mp4 struct {
	in      *input
	config  aac.Config
	offsets []int64
	sizes   []uint32
	at      int64 // the next unit
	unit    []byte
}

// box is a part of the file, or of another box.
type box struct {
	kind string
	body []byte
}

// boxes goes through the boxes in b. What is damaged ends it.
func boxes(b []byte) iter.Seq[box] {
	return func(yield func(box) bool) {
		for b := b; len(b) >= 8; {
			size, head := uint64(binary.BigEndian.Uint32(b)), uint64(8)
			switch size {
			case 0:
				size = uint64(len(b))
			case 1:
				if len(b) < 16 {
					return
				}
				size, head = binary.BigEndian.Uint64(b[8:]), 16
			}
			if size < head || size > uint64(len(b)) || !yield(box{string(b[4:8]), b[head:size]}) {
				return
			}
			b = b[size:]
		}
	}
}

// find returns the body of the first box at a path, or nil.
func find(b []byte, path ...string) []byte {
	for _, kind := range path {
		var in []byte
		for x := range boxes(b) {
			if x.kind == kind {
				in = x.body
				break
			}
		}
		if in == nil {
			return nil
		}
		b = in
	}
	return b
}

// table returns the entries of a box that has a count and then entries of some
// size, as many as there are.
func table(b []byte, size int) []byte {
	if len(b) < 8 {
		return nil
	}
	n := min(uint64(binary.BigEndian.Uint32(b[4:])), uint64((len(b)-8)/size))
	return b[8 : 8+int(n)*size]
}

func readMP4(in *input) (*mp4, error) {
	size, err := in.size()
	if err != nil {
		return nil, err
	}
	movie, err := readMovie(in, size)
	if err != nil {
		return nil, err
	}
	f := &mp4{in: in}
	other := "" // the kind of audio there is instead
	for x := range boxes(movie) {
		if x.kind != "trak" {
			continue
		}
		if h := find(x.body, "mdia", "hdlr"); len(h) < 12 || string(h[8:12]) != "soun" {
			continue
		}
		stbl := find(x.body, "mdia", "minf", "stbl")
		asc, kind := audioConfig(find(stbl, "stsd"))
		if asc == nil {
			other = kind
			continue
		}
		if f.config, err = aac.ParseConfig(asc); err != nil {
			return nil, err
		}
		if err := f.readTables(stbl, size); err != nil {
			return nil, err
		}
		if len(f.sizes) == 0 {
			if find(movie, "mvex") != nil {
				return nil, unsupported("a fragmented MP4 file")
			}
			return nil, invalid("an empty track")
		}
		return f, f.seek(context.Background(), 0)
	}
	if other != "" {
		return nil, unsupported("%q audio", other)
	}
	return nil, invalid("no audio track")
}

// readMovie finds the box with the file's index and reads it.
func readMovie(in *input, size int64) ([]byte, error) {
	for range maxBoxes {
		var head [16]byte
		start := in.at
		if err := in.read(head[:8]); err != nil {
			break
		}
		n := uint64(binary.BigEndian.Uint32(head[:]))
		switch n {
		case 0:
			n = uint64(size - start)
		case 1:
			if err := in.read(head[8:]); err != nil {
				return nil, invalid("cut off")
			}
			n = binary.BigEndian.Uint64(head[8:])
		}
		if n < uint64(in.at-start) || n > uint64(size-start) {
			break
		}
		if string(head[4:8]) != "moov" {
			if err := in.seek(start + int64(n)); err != nil {
				return nil, err
			}
			continue
		}
		if n > maxMovie {
			return nil, unsupported("an index of %d bytes", n)
		}
		b := make([]byte, start+int64(n)-in.at)
		return b, in.read(b)
	}
	return nil, invalid("no index")
}

// audioConfig returns the decoder's configuration from a sample description,
// or else what kind of audio it is of.
func audioConfig(stsd []byte) (asc []byte, kind string) {
	if len(stsd) < 8 {
		return nil, ""
	}
	var entry box // the first
	for entry = range boxes(stsd[8:]) {
		break
	}
	if entry.kind != "mp4a" || len(entry.body) < 28 {
		return nil, entry.kind
	}
	// QuickTime has longer ones.
	head := 28
	switch binary.BigEndian.Uint16(entry.body[8:]) {
	case 1:
		head += 16
	case 2:
		head += 36
	}
	if len(entry.body) < head {
		return nil, entry.kind
	}
	in := entry.body[head:]
	esds := find(in, "esds")
	if esds == nil {
		esds = find(in, "wave", "esds")
	}
	if len(esds) < 4 {
		return nil, entry.kind
	}
	return decoderInfo(esds[4:]), entry.kind
}

// decoderInfo finds the AudioSpecificConfig in a descriptor (ISO 14496-1,
// 7.2.6), or returns nil if it is not of AAC.
func decoderInfo(b []byte) []byte {
	for len(b) >= 2 {
		tag, size := b[0], 0
		b = b[1:]
		for i := 0; i < 4 && len(b) > 0; i++ {
			c := b[0]
			b = b[1:]
			size = size<<7 | int(c&0x7f)
			if c&0x80 == 0 {
				break
			}
		}
		size = min(size, len(b))
		switch tag {
		case 3: // the stream, which has the others in it
			if size < 3 {
				return nil
			}
			flags := b[2]
			skip := 3
			if flags&0x80 != 0 {
				skip += 2
			}
			if flags&0x40 != 0 && skip < size {
				skip += 1 + int(b[skip])
			}
			if flags&0x20 != 0 {
				skip += 2
			}
			b = b[min(skip, size):size]
		case 4: // the decoder, which has its configuration in it
			if size < 13 || b[0] != 0x40 && (b[0] < 0x66 || b[0] > 0x68) {
				return nil
			}
			b = b[13:size]
		case 5:
			if size == 0 {
				return nil
			}
			return b[:size]
		default:
			b = b[size:]
		}
	}
	return nil
}

// readTables finds where each unit is.
func (f *mp4) readTables(stbl []byte, end int64) error {
	stsz := find(stbl, "stsz")
	if len(stsz) < 12 {
		if find(stbl, "stz2") != nil {
			return unsupported("compact sizes")
		}
		return invalid("no sizes")
	}
	same, count := binary.BigEndian.Uint32(stsz[4:]), int64(binary.BigEndian.Uint32(stsz[8:]))
	each := stsz[12:]
	if same == 0 {
		count = min(count, int64(len(each)/4))
	} else {
		count = min(count, end/int64(same))
	}
	if count > maxUnits {
		return unsupported("%d access units", count)
	}
	var chunks []int64
	if b := table(find(stbl, "stco"), 4); b != nil {
		for ; len(b) > 0; b = b[4:] {
			chunks = append(chunks, int64(binary.BigEndian.Uint32(b)))
		}
	} else {
		for b := table(find(stbl, "co64"), 8); len(b) > 0; b = b[8:] {
			chunks = append(chunks, int64(min(binary.BigEndian.Uint64(b), math.MaxInt64/2)))
		}
	}
	runs := table(find(stbl, "stsc"), 12)
	if len(runs) == 0 && count > 0 {
		return invalid("no chunks")
	}
	f.offsets, f.sizes = make([]int64, 0, count), make([]uint32, 0, count)
	perChunk := uint32(0)
	for i, at := range chunks {
		for len(runs) > 0 && binary.BigEndian.Uint32(runs) <= uint32(i+1) {
			perChunk = binary.BigEndian.Uint32(runs[4:])
			runs = runs[12:]
		}
		for range perChunk {
			n := int64(len(f.sizes))
			if n == count {
				break
			}
			size := same
			if same == 0 {
				size = binary.BigEndian.Uint32(each[4*n:])
			}
			f.offsets, f.sizes = append(f.offsets, at), append(f.sizes, size)
			at += int64(size)
		}
	}
	// The end of the file may be missing.
	n := len(f.sizes)
	for n > 0 && f.offsets[n-1]+int64(f.sizes[n-1]) > end {
		n--
	}
	f.offsets, f.sizes = f.offsets[:n], f.sizes[:n]
	return nil
}

func (f *mp4) next(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.at >= f.count() {
		return nil, io.EOF
	}
	size := f.sizes[f.at]
	if size == 0 || size > maxUnit {
		f.at++
		return nil, nil
	}
	if err := f.in.seek(f.offsets[f.at]); err != nil {
		return nil, err
	}
	if cap(f.unit) < int(size) {
		f.unit = make([]byte, max(size, 4096))
	}
	b := f.unit[:size]
	err := f.in.read(b)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		f.at++
		return nil, nil // it points past the end
	}
	if err != nil {
		return nil, err
	}
	f.at++
	return b, nil
}

func (f *mp4) seek(_ context.Context, n int64) error {
	f.at = n
	if n >= f.count() {
		return nil
	}
	return f.in.seek(f.offsets[n])
}

func (f *mp4) count() int64 { return int64(len(f.sizes)) }

func (f *mp4) decode(dec *aac.Decoder, dst []float32, unit []byte) ([]float32, error) {
	return dec.Decode(dst, unit)
}
