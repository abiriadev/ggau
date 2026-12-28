package mp3

import (
	"bufio"
	"encoding/binary"
	"io"
)

// decoderDelay is how many frames later than the encoder meant them the
// decoder puts out the samples. Encoders leave it out of the delay they state.
const decoderDelay = 529

// infoSpan is how far into the audio the first MPEG frame is looked for.
const infoSpan = 8 << 10

// infoFrame is what the Xing or Info tag in the first MPEG frame says, as LAME,
// FFmpeg and others write it. That frame is decoded to silence, and an encoder
// adds more before and after the music.
type infoFrame struct {
	size           int64 // samples of an MPEG frame
	count          int64 // MPEG frames after this one, or -1
	delay, padding int64 // samples added; 0 if not stated
}

// findInfo reads the tag, if the first MPEG frame has one, from the front of
// br. It takes no more than ID3 tags out of br, which the decoder has no use
// for, and waits for no more than it needs, as br may be a live stream. The
// error is one of reading, other than the end.
func findInfo(br *bufio.Reader) (f infoFrame, ok bool, err error) {
	for {
		id3, err := br.Peek(10)
		if err != nil {
			return f, false, readError(err)
		}
		if string(id3[:3]) != "ID3" {
			break
		}
		size := 10 + (int(id3[6]&0x7f)<<21 | int(id3[7]&0x7f)<<14 | int(id3[8]&0x7f)<<7 | int(id3[9]&0x7f))
		if _, err := br.Discard(size); err != nil {
			return f, false, readError(err)
		}
	}
	for i := 0; i < infoSpan; i++ {
		b, err := br.Peek(i + 4)
		if err != nil {
			return f, false, readError(err)
		}
		if !isHeader(b[i:]) {
			continue
		}
		// Any tag after the first frame is another file's.
		at, size := tagPlace(b[i:])
		if size == 0 {
			return f, false, nil
		}
		at += i
		if b, err = br.Peek(at + 8); err != nil {
			return f, false, readError(err)
		}
		if s := string(b[at : at+4]); s != "Xing" && s != "Info" {
			return f, false, nil
		}
		if b, err = br.Peek(at + maxTag); readError(err) != nil {
			return f, false, err
		}
		return parseInfo(b[at:], size), true, nil
	}
	return f, false, nil
}

// maxTag is the size of a tag with all it can have, up to the delays.
const maxTag = 8 + 4 + 4 + 100 + 4 + 24

// readError is err unless it only says that there is no more to peek at.
func readError(err error) error {
	if err == io.EOF || err == bufio.ErrBufferFull {
		return nil
	}
	return err
}

// isHeader reports whether go-mp3 takes b for the start of an MPEG frame.
func isHeader(b []byte) bool {
	return b[0] == 0xff && b[1]&0xe0 == 0xe0 && // the sync code
		b[1]>>3&3 != 1 && b[1]>>1&3 != 0 && // version and layer
		b[2]>>4 != 15 && b[2]>>2&3 != 3 && b[3]&3 != 2 // bitrate, sample rate, emphasis
}

// tagPlace returns where in an MPEG frame with the header b a tag is, and how
// many samples a frame has. That is 0 if it is not of layer 3.
func tagPlace(b []byte) (at int, size int64) {
	if b[1]>>1&3 != 1 {
		return 0, 0
	}
	first, mono := b[1]>>3&3 == 3, b[3]>>6 == 3 // MPEG-1, and not 2 or 2.5
	size = 576
	if first {
		size = 1152
	}
	switch {
	case first && !mono:
		return 4 + 32, size
	case first || !mono:
		return 4 + 17, size
	default:
		return 4 + 9, size
	}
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
