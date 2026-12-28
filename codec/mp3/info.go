package mp3

import (
	"bufio"
	"encoding/binary"
)

// decoderDelay is how many frames later than the encoder meant them the
// decoder puts out the samples. Encoders leave it out of the delay they state.
const decoderDelay = 529

// infoSpan is how far into the audio the tag is looked for.
const infoSpan = 8 << 10

// infoFrame is what the Xing or Info tag in the first MPEG frame says, as LAME,
// FFmpeg and others write it. That frame is decoded to silence, and an encoder
// adds more before and after the music.
type infoFrame struct {
	size           int64 // samples of an MPEG frame
	count          int64 // MPEG frames after this one, or -1
	delay, padding int64 // samples added; 0 if not stated
}

// findInfo reads the tag, if there is one, from the front of br. It takes no
// more than ID3 tags out of br, which the decoder has no use for.
func findInfo(br *bufio.Reader) (f infoFrame, ok bool) {
	for {
		id3, err := br.Peek(10)
		if err != nil {
			return f, false
		}
		if string(id3[:3]) != "ID3" {
			break
		}
		size := 10 + (int(id3[6]&0x7f)<<21 | int(id3[7]&0x7f)<<14 | int(id3[8]&0x7f)<<7 | int(id3[9]&0x7f))
		if _, err := br.Discard(size); err != nil {
			return f, false
		}
	}
	buf, _ := br.Peek(infoSpan)
	for i := 0; i+4 <= len(buf); i++ {
		if tag, size, ok := infoTag(buf[i:]); ok {
			return parseInfo(tag, size), true
		}
	}
	return f, false
}

// infoTag returns the data from the Xing or Info tag on if b starts with a
// frame that has one, and how many samples a frame of the stream has.
func infoTag(b []byte) (tag []byte, size int64, ok bool) {
	// The sync code, and layer 3.
	if b[0] != 0xff || b[1]&0xe0 != 0xe0 || b[1]>>1&3 != 1 {
		return nil, 0, false
	}
	version, mono := b[1]>>3&3, b[3]>>6 == 3
	at := 4
	switch {
	case version == 1: // reserved
		return nil, 0, false
	case version == 3 && mono, version != 3 && !mono:
		at += 17
	case version == 3:
		at += 32
	default:
		at += 9
	}
	size = 576
	if version == 3 {
		size = 1152
	}
	if len(b) < at+8 {
		return nil, 0, false
	}
	tag = b[at:]
	if s := string(tag[:4]); s != "Xing" && s != "Info" {
		return nil, 0, false
	}
	return tag, size, true
}

func parseInfo(tag []byte, size int64) infoFrame {
	flags := binary.BigEndian.Uint32(tag[4:])
	f := infoFrame{size: size, count: -1}
	at := 8
	if flags&1 != 0 && len(tag) >= at+4 {
		f.count = int64(binary.BigEndian.Uint32(tag[at:]))
	}
	for i, n := range []int{4, 4, 100, 4} { // frames, bytes, seek points, quality
		if flags>>i&1 != 0 {
			at += n
		}
	}
	// The encoder's name has 9 bytes, and the delays are 12 after that.
	if len(tag) >= at+24 && tag[at] != 0 {
		v := int64(tag[at+21])<<16 | int64(tag[at+22])<<8 | int64(tag[at+23])
		f.delay, f.padding = v>>12, v&0xfff
	}
	return f
}

// start is how many decoded frames are before the recording.
func (f infoFrame) start() int64 {
	if f.delay == 0 && f.padding == 0 {
		return f.size // the frame with the tag
	}
	return f.size + f.delay + decoderDelay
}

// tail is how many decoded frames are after the recording.
func (f infoFrame) tail() int64 { return max(0, f.padding-decoderDelay) }

// total is how many frames are decoded of a file that has all the tag speaks
// of and no more, or -1.
func (f infoFrame) total() int64 {
	if f.count <= 0 {
		return -1
	}
	return (f.count + 1) * f.size
}
