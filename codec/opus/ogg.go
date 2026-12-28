package opus

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
)

const (
	pageHeader = 27
	// maxPage is the size of the largest Ogg page.
	maxPage = pageHeader + 255 + 255*255
	// maxStreams is how many Opus streams a packet may have: one for each of
	// the 8 channels.
	maxStreams = 8
	// maxPacket is the size of the largest packet: 48 frames in each stream.
	maxPacket = maxStreams * (48*1275 + 100)
)

// Flags of a page.
const (
	flagContinued = 1 << iota // starts with the rest of a packet
	flagFirst                 // of its stream
	flagLast                  // of its stream
)

// page is an Ogg page (RFC 3533). Its slices are valid until the next one is
// read.
type page struct {
	offset, end int64 // in the file
	flags       byte
	granule     int64 // samples up to the last packet to end here, -1 if none does
	serial, seq uint32
	lacing      []byte
	body        []byte
}

// first is the first packet in the page, or what of it is there.
func (p page) first() []byte {
	size := 0
	for _, n := range p.lacing {
		size += int(n)
		if n < 255 {
			break
		}
	}
	return p.body[:size]
}

// pages reads the pages of a file.
type pages struct {
	s      io.Seeker // nil if it cannot seek
	r      io.Reader
	br     *bufio.Reader
	offset int64
	again  *page // what next returns first
	limit  int   // how many more false pages to bear with, if not negative
}

func newPages(r io.Reader) *pages {
	p := &pages{r: r, br: bufio.NewReaderSize(r, maxPage), limit: -1}
	if s, ok := r.(io.Seeker); ok {
		if at, err := s.Seek(0, io.SeekCurrent); err == nil {
			p.s, p.offset = s, at
		}
	}
	return p
}

func (p *pages) seek(offset int64) error {
	if _, err := p.s.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	p.br.Reset(p.r)
	p.again = nil
	p.offset = offset
	return nil
}

func (p *pages) skip(n int) {
	n, _ = p.br.Discard(n)
	p.offset += int64(n)
}

// next returns the next whole page. It passes over anything else, such as
// damaged pages. The error is io.EOF at the end. After a cancel it can be called
// again.
func (p *pages) next(ctx context.Context) (page, error) {
	if pg := p.again; pg != nil {
		p.again = nil
		return *pg, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return page{}, err
		}
		b, err := p.br.Peek(pageHeader)
		if err != nil {
			return page{}, err
		}
		if string(b[:4]) != "OggS" {
			b, _ = p.br.Peek(p.br.Buffered())
			if at := bytes.Index(b, []byte("OggS")); at >= 0 {
				p.skip(at)
			} else {
				p.skip(len(b) - 3)
			}
			continue
		}
		size := pageHeader + int(b[26])
		if b, err = p.br.Peek(size); err == nil {
			for _, n := range b[pageHeader:] {
				size += int(n)
			}
			b, err = p.br.Peek(size)
		}
		if err != nil && err != io.EOF {
			return page{}, err
		}
		if err != nil || b[4] != 0 || checksum(b) != binary.LittleEndian.Uint32(b[22:]) {
			if p.limit == 0 {
				return page{}, invalid("too many damaged pages")
			}
			p.limit = max(p.limit-1, -1)
			p.skip(1)
			continue
		}
		pg := page{
			offset:  p.offset,
			end:     p.offset + int64(size),
			flags:   b[5],
			granule: int64(binary.LittleEndian.Uint64(b[6:])),
			serial:  binary.LittleEndian.Uint32(b[14:]),
			seq:     binary.LittleEndian.Uint32(b[18:]),
			lacing:  b[pageHeader : pageHeader+int(b[26])],
			body:    b[pageHeader+int(b[26]):],
		}
		p.skip(size)
		return pg, nil
	}
}

var crcTable = func() (t [256]uint32) {
	for i := range t {
		c := uint32(i) << 24
		for range 8 {
			c = c<<1 ^ (c>>31)*0x04c11db7
		}
		t[i] = c
	}
	return t
}()

// checksum is the CRC of a page, for which its own field counts as 0.
func checksum(b []byte) (c uint32) {
	for i, v := range b {
		if i >= 22 && i < 26 {
			v = 0
		}
		c = c<<8 ^ crcTable[byte(c>>24)^v]
	}
	return c
}

// packets puts the packets of a stream together from its pages.
type packets struct {
	queue [][]byte
	part  []byte // start of a packet that goes on in the next page
	open  bool   // whether there is one
	seq   uint32 // of the page before
	begun bool   // whether there was one
	lost  bool   // packets are missing before the queued ones
}

func (q *packets) reset() { *q = packets{} }

// add queues the packets that end in p.
func (q *packets) add(p page) {
	if p.seq != q.seq+1 {
		q.open = false // a page is missing
		q.lost = q.lost || q.begun
	}
	q.seq, q.begun = p.seq, true
	// Without its start, the rest of a packet is of no use.
	lost := p.flags&flagContinued != 0 && !q.open
	if p.flags&flagContinued == 0 || lost {
		q.part = nil
	}
	q.open = false
	body := p.body
	size := 0
	for _, n := range p.lacing {
		size += int(n)
		if n == 255 {
			q.open = true
			continue
		}
		if !lost && len(q.part)+size <= maxPacket {
			q.queue = append(q.queue, append(q.part, body[:size]...))
		} else {
			q.lost = q.lost || !lost
		}
		body, size = body[size:], 0
		q.part, q.open, lost = nil, false, false
	}
	switch {
	case lost:
		q.part, q.open = nil, false
	case q.open && len(q.part)+size > maxPacket:
		q.part, q.open = nil, false
	case q.open:
		q.part = append(q.part, body...)
	}
}

// pop takes the first packet from the queue, or returns nil.
func (q *packets) pop() []byte {
	if len(q.queue) == 0 {
		return nil
	}
	p := q.queue[0]
	q.queue = q.queue[1:]
	return p
}
