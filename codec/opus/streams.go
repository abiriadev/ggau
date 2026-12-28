package opus

import (
	"math"

	"github.com/pion/opus"
)

// streams decodes packets that hold one Opus stream for each one or two
// channels (RFC 7845, section 5.1.1), and mixes them to the output's channels.
type streams struct {
	list     []stream
	channels int  // of the output
	direct   bool // the only stream is the output
}

type stream struct {
	dec      opus.Decoder
	channels int
	pcm      []float32     // a decoded packet
	gain     [2][2]float32 // of each channel, in each of the output
}

// newStreams takes the header's numbers of streams and of those with two
// channels, and for each channel of the file which decoded one it is.
func newStreams(count, coupled int, mapping []byte) (*streams, error) {
	s := &streams{list: make([]stream, count), channels: min(2, len(mapping))}
	for i := range s.list {
		st := &s.list[i]
		st.channels = 1
		if i < coupled {
			st.channels = 2
		}
		st.pcm = make([]float32, maxFrames*st.channels)
		var err error
		if st.dec, err = opus.NewDecoderWithOutput(rate, st.channels); err != nil {
			return nil, err
		}
	}
	for i, gain := range downmix(len(mapping)) {
		at := int(mapping[i])
		if at == 255 {
			continue // silence
		}
		k, c := at/2, at%2
		if at >= 2*coupled {
			k, c = at-coupled, 0
		}
		for out, g := range gain {
			s.list[k].gain[c][out] += g
		}
	}
	one := s.list[0]
	s.direct = count == 1 && one.channels == s.channels &&
		one.gain[0] == [2]float32{1, 0} && (one.channels == 1 || one.gain[1] == [2]float32{0, 1})
	return s, nil
}

// downmix returns how much of each channel goes to the left and the right:
// the matrices of RFC 7845, section 5.1.1.5. One and two channels stay.
func downmix(channels int) [][2]float32 {
	const (
		half   = 0.5
		center = math.Sqrt2 / 2
		wide   = 0.8660254037844386 // sqrt(3)/2
	)
	left, right, mid := [2]float32{1, 0}, [2]float32{0, 1}, [2]float32{center, center}
	sideL, sideR := [2]float32{wide, half}, [2]float32{half, wide}
	var m [][2]float32
	total := float32(2)
	switch channels {
	case 1:
		return [][2]float32{left}
	case 2:
		return [][2]float32{left, right}
	case 3:
		m, total = [][2]float32{left, mid, right}, 1
	case 4:
		m, total = [][2]float32{left, right, sideL, sideR}, 1
	case 5:
		m = [][2]float32{left, mid, right, sideL, sideR}
	case 6:
		m = [][2]float32{left, mid, right, sideL, sideR, mid}
	case 7:
		m = [][2]float32{left, mid, right, sideL, sideR, {wide * center, wide * center}, mid}
	case 8:
		m = [][2]float32{left, mid, right, sideL, sideR, sideL, sideR, mid}
	}
	var sum float32
	for _, g := range m {
		sum += g[0]
	}
	for i := range m {
		m[i][0] *= total / sum
		m[i][1] *= total / sum
	}
	return m
}

func (s *streams) reset() error {
	for i := range s.list {
		if err := s.list[i].dec.Init(rate, s.list[i].channels); err != nil {
			return err
		}
	}
	return nil
}

// decode decodes a packet of n frames to out, which has room for the longest
// one. It may change the packet.
func (s *streams) decode(packet []byte, n int, out []float32) error {
	all := out
	out = out[:n*s.channels]
	if !s.direct {
		clear(out)
	}
	for i := range s.list {
		st := &s.list[i]
		p := packet
		if i < len(s.list)-1 {
			if p, packet = cut(packet); p == nil {
				return invalid("packet of stream %d has no end", i)
			}
		}
		if got := duration(p); got != n {
			return invalid("packet of %d frames in one of %d", got, n)
		}
		pcm := st.pcm
		if s.direct {
			pcm = all
		}
		got, err := st.dec.DecodeToFloat32(p, pcm)
		if err != nil {
			return err
		}
		if got != n {
			return invalid("packet of %d frames has %d", n, got)
		}
		if !s.direct {
			st.mix(out, s.channels)
		}
	}
	return nil
}

// mix adds the decoded packet to out.
func (st *stream) mix(out []float32, channels int) {
	for c := range st.channels {
		for o := range channels {
			g := st.gain[c][o]
			if g == 0 {
				continue
			}
			for i, at := c, o; at < len(out); i, at = i+st.channels, at+channels {
				out[at] += g * st.pcm[i]
			}
		}
	}
}

// cut takes the first packet off p, in which that says where it ends (RFC
// 6716, appendix B). It returns it in the usual form, made in place, or nil if
// it is malformed.
func cut(p []byte) (first, rest []byte) {
	if len(p) < 2 {
		return nil, nil
	}
	at, size := 1, 0 // the end of the header, and of what is after it
	ok := true
	// length reads the length of a frame.
	length := func() int {
		if at >= len(p) {
			ok = false
			return 0
		}
		n := int(p[at])
		at++
		if n >= 252 {
			if at >= len(p) {
				ok = false
				return 0
			}
			n += 4 * int(p[at])
			at++
		}
		return n
	}
	same := 1 // frames of the last length
	switch p[0] & 3 {
	case 1:
		same = 2
	case 2:
		size = length()
	case 3:
		count := int(p[1] & 0x3f)
		if count == 0 {
			return nil, nil
		}
		at = 2
		if p[1]&0x40 != 0 { // padding
			for more := true; more; {
				if at >= len(p) {
					return nil, nil
				}
				n := int(p[at])
				at++
				if more = n == 255; more {
					n = 254
				}
				size += n
			}
		}
		if p[1]&0x80 != 0 { // each has its own length
			for range count - 1 {
				size += length()
			}
		} else {
			same = count
		}
	}
	// The usual form lacks this one.
	extra := at
	size += same * length()
	if !ok || size > len(p)-at {
		return nil, nil
	}
	rest = p[at+size:]
	copy(p[at-extra:], p[:extra])
	return p[at-extra : at+size : at+size], rest
}
