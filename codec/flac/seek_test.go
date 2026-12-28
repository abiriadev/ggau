package flac_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/ggstaxx/ggau/codec/flac"
	mflac "github.com/mewkiz/flac"
	"github.com/mewkiz/flac/frame"
	"github.com/mewkiz/flac/meta"
)

// encode makes a FLAC file of noise, with a frame for each block size. missing
// is how many samples the header counts that the file does not have.
func encode(t *testing.T, fixed bool, missing int, blocks []int) []byte {
	t.Helper()
	total := 0
	for _, n := range blocks {
		total += n
	}
	info := &meta.StreamInfo{
		BlockSizeMin: uint16(slices.Min(blocks)), BlockSizeMax: uint16(slices.Max(blocks)),
		SampleRate: 44100, NChannels: 2, BitsPerSample: 16, NSamples: uint64(total + missing),
	}
	if fixed {
		info.BlockSizeMin = info.BlockSizeMax // the last frame does not count
	}
	var out bytes.Buffer
	enc, err := mflac.NewEncoder(&out, info)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for _, n := range blocks {
		subs := make([]*frame.Subframe, 2)
		for c := range subs {
			s := make([]int32, n)
			for j := range s {
				s[j] = int32(int16(rng.Uint32()))
			}
			subs[c] = &frame.Subframe{SubHeader: frame.SubHeader{Pred: frame.PredVerbatim}, Samples: s, NSamples: n}
		}
		err := enc.WriteFrame(&frame.Frame{Header: frame.Header{
			HasFixedBlockSize: fixed, BlockSize: uint16(n), SampleRate: 44100,
			Channels: frame.ChannelsLR, BitsPerSample: 16, // the encoder numbers them
		}, Subframes: subs})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// cutFront is a file of the given frames of 4096 samples that was cut out of a
// longer one, so that their numbers start at first.
func cutFront(t *testing.T, fixed bool, first, frames int) []byte {
	t.Helper()
	size := func(n int) int { return len(encode(t, fixed, 0, slices.Repeat([]int{4096}, n))) }
	const head = 4 + 4 + 34 // "fLaC" and the stream info, before the first frame
	file := encode(t, fixed, -first*4096, slices.Repeat([]int{4096}, first+frames))
	file = slices.Delete(file, head, size(first))
	fr, err := frame.New(bytes.NewReader(file[head:]))
	if err != nil {
		t.Fatal(err)
	}
	want := uint64(first)
	if !fixed {
		want *= 4096
	}
	if fr.Num != want {
		t.Fatalf("the first frame has number %d, want %d", fr.Num, want)
	}
	return file
}

// wrongBlockSize is a file with a header that states twice the block size.
func wrongBlockSize(t *testing.T, file []byte) []byte {
	t.Helper()
	file = slices.Clone(file)
	for _, at := range []int{8, 10} { // after "fLaC" and the block's header
		if got := binary.BigEndian.Uint16(file[at:]); got != 4096 {
			t.Fatalf("block size %d, want 4096", got)
		}
		binary.BigEndian.PutUint16(file[at:], 8192)
	}
	return file
}

// counter counts the bytes read of a file.
type counter struct {
	*bytes.Reader
	n int
}

func (c *counter) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.n += n
	return n, err
}

func TestSeekFindsFrames(t *testing.T) {
	same := slices.Repeat([]int{4096}, 150)
	varied := make([]int, 200)
	for i := range varied {
		varied[i] = 512 + i*17%4000
	}
	for _, tc := range []struct {
		name   string
		file   []byte
		search bool // whether it can do without reading the whole file
	}{
		{"fixed", encode(t, true, 0, append(same, 100)), true},
		{"variable", encode(t, false, 0, varied), true},
		{"one short frame", encode(t, true, 0, []int{100}), false},
		{"frame numbers from elsewhere", cutFront(t, true, 7, 60), false},
		{"sample numbers from elsewhere", cutFront(t, false, 7, 60), false},
		{"wrong block size", wrongBlockSize(t, encode(t, true, 0, same[:60])), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := flac.NewReader(bytes.NewReader(tc.file))
			if err != nil {
				t.Fatal(err)
			}
			all := readAll(t, r, 1000)
			frames := int64(len(all) / 2)

			targets := []int64{0, 1, 4095, 4096, frames / 2, frames - 101, frames - 100, frames - 1, frames, frames + 5}
			targets = slices.DeleteFunc(targets, func(n int64) bool { return n < 0 })
			rng := rand.New(rand.NewPCG(3, 4))
			more := 40
			if !tc.search {
				more = 0 // each reads it all
			}
			for range more {
				targets = append(targets, rng.Int64N(frames))
			}
			for _, target := range targets {
				c := &counter{Reader: bytes.NewReader(tc.file)}
				r, err := flac.NewReader(c)
				if err != nil {
					t.Fatal(err)
				}
				c.n = 0
				if err := r.SeekFrame(context.Background(), target); err != nil {
					t.Fatalf("seek to %d: %v", target, err)
				}
				got := make([]float32, 2*3000)
				n, err := r.ReadFrames(context.Background(), got)
				if err != nil && err != io.EOF {
					t.Fatalf("read at %d: %v", target, err)
				}
				want := all[2*min(target, frames):]
				want = want[:min(len(want), len(got))]
				if !slices.Equal(got[:2*n], want) {
					t.Fatalf("other audio at %d", target)
				}
				if tc.search && c.n > len(tc.file)/8 {
					t.Errorf("seek to %d read %d of %d bytes", target, c.n, len(tc.file))
				}
				if n, known := r.Frames(); !known || n != frames {
					t.Errorf("after a seek to %d the length is %d, want %d", target, n, frames)
				}
			}
		})
	}
}

func TestSeekInAFileCutShort(t *testing.T) {
	blocks := slices.Repeat([]int{4096}, 100)
	whole := encode(t, true, 0, blocks)
	for name, file := range map[string][]byte{
		"within a frame": whole[:len(whole)/2],
		"between frames": encode(t, true, 50*4096, blocks[:50]),
	} {
		r, err := flac.NewReader(bytes.NewReader(file))
		if err != nil {
			t.Fatal(err)
		}
		// What is there can be played.
		if err := r.SeekFrame(context.Background(), 30*4096+5); err != nil {
			t.Errorf("cut %s: %v", name, err)
		}
		if n, err := r.ReadFrames(context.Background(), make([]float32, 64)); n != 32 || err != nil {
			t.Errorf("cut %s: read %d frames, %v", name, n, err)
		}
		// What is not there ends the stream one way or the other.
		if err := r.SeekFrame(context.Background(), 90*4096); err != nil {
			continue
		}
		if n, err := r.ReadFrames(context.Background(), make([]float32, 64)); n != 0 || err == nil {
			t.Errorf("cut %s: read %d frames past the cut, %v", name, n, err)
		}
		if n, _ := r.Frames(); n > 50*4096 {
			t.Errorf("cut %s: %d frames long", name, n)
		}
	}
}

// noEnd cannot tell where a file ends, such as one that is still arriving.
type noEnd struct{ io.ReadSeeker }

func (s noEnd) Seek(offset int64, whence int) (int64, error) {
	if whence == io.SeekEnd {
		return 0, errors.New("no end")
	}
	return s.ReadSeeker.Seek(offset, whence)
}

func TestSeekWithoutAnEnd(t *testing.T) {
	file := encode(t, true, 0, slices.Repeat([]int{4096}, 20))
	r, err := flac.NewReader(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	all := readAll(t, r, 1000)
	if r, err = flac.NewReader(noEnd{bytes.NewReader(file)}); err != nil {
		t.Fatal(err)
	}
	for _, target := range []int{50000, 0} {
		if err := r.SeekFrame(context.Background(), int64(target)); err != nil {
			t.Fatal(err)
		}
		if got := readAll(t, r, 1000); !slices.Equal(got, all[2*target:]) {
			t.Errorf("other audio at %d", target)
		}
	}
}

// canceler cancels while a file is searched.
type canceler struct {
	*bytes.Reader
	cancel func()
	n      int
}

func (c *canceler) Read(p []byte) (int, error) {
	if c.cancel != nil {
		c.n++
		if c.n == 3 {
			c.cancel()
		}
	}
	return c.Reader.Read(p)
}

func TestSeekCanceled(t *testing.T) {
	file := encode(t, true, 0, slices.Repeat([]int{4096}, 100))
	for i := 1 << 14; i < len(file); i++ {
		file[i] = 0 // no frame is found
	}
	c := &canceler{Reader: bytes.NewReader(file)}
	r, err := flac.NewReader(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	if err := r.SeekFrame(ctx, 300000); !errors.Is(err, context.Canceled) {
		t.Fatalf("SeekFrame = %v", err)
	}
	if c.n > 6 {
		t.Errorf("%d reads, canceled in the third", c.n)
	}
}
