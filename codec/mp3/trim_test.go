package mp3_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/ggstaxx/ggau/codec/mp3"
)

// TestTrim checks that the silence an encoder states in the Info tag is left
// out, by comparing with the same file without the tag's name.
func TestTrim(t *testing.T) {
	for _, file := range []string{"testdata/mono.mp3", "testdata/stereo.mp3"} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		at := bytes.Index(data, []byte("Info"))
		if at < 0 {
			t.Fatalf("%s has no Info tag", file)
		}
		plain := slices.Clone(data)
		copy(plain[at:], "none")
		noDelay := slices.Clone(data)
		clear(noDelay[at+120+21 : at+120+24])
		id3 := append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 1, 2}, make([]byte, 130)...)

		v := binary.BigEndian.Uint32(data[at+120+20:]) & 0xffffff
		start, tail := 1152+int(v>>12)+529, max(0, int(v&0xfff)-529)
		all := decode(t, plain, false)
		end := len(all)/2 - tail
		want := all[2*start : 2*end]

		for _, tc := range []struct {
			name string
			data []byte
			want []float32
		}{
			{"trimmed", data, want},
			{"after an ID3 tag", append(id3, data...), want},
			{"without delays", noDelay, all[2*1152:]},
		} {
			for _, stream := range []bool{false, true} {
				if got := decode(t, tc.data, stream); !slices.Equal(got, tc.want) {
					t.Errorf("%s %s, stream %v: %d frames, want %d", file, tc.name, stream, len(got)/2, len(tc.want)/2)
				}
			}
		}

		// The tag knows nothing of a second file put after the first.
		joined := append(slices.Clone(data), data...)
		a, b := decode(t, joined, false), decode(t, joined, true)
		if len(a)/2 != 2*len(all)/2-start || !slices.Equal(a, b) {
			t.Errorf("%s joined: %d frames, as a stream %d, want %d", file, len(a)/2, len(b)/2, 2*len(all)/2-start)
		}

		r, err := mp3.NewReader(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		for _, to := range []int{100, 0, len(want)/2 - 10} {
			if err := r.SeekFrame(context.Background(), int64(to)); err != nil {
				t.Fatal(err)
			}
			if got := readAll(t, r, 77); !slices.Equal(got, want[2*to:]) {
				t.Errorf("%s: differs after a seek to %d", file, to)
			}
		}
	}
}

func decode(t *testing.T, data []byte, stream bool) []float32 {
	t.Helper()
	var src io.Reader = bytes.NewReader(data)
	if stream {
		src = struct{ io.Reader }{src}
	}
	r, err := mp3.NewReader(src)
	if err != nil {
		t.Fatal(err)
	}
	return readAll(t, r, 500)
}

// load reads a file, and returns it and where its Info tag is.
func load(t *testing.T, name string) (data []byte, tag int) {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if tag = bytes.Index(data, []byte("Info")); tag < 0 {
		t.Fatalf("%s has no Info tag", name)
	}
	return data, tag
}

// firstFrame is where the frame after the one with the tag starts.
func firstFrame(t *testing.T, data []byte, tag int) int {
	t.Helper()
	at := bytes.Index(data[tag:], []byte{0xff, 0xfb})
	if at < 0 {
		t.Fatal("no second frame")
	}
	return tag + at
}

// A tag further on speaks of another file, not of the one in front.
func TestTagOfTheNextFile(t *testing.T) {
	data, tag := load(t, "stereo.mp3")
	from := firstFrame(t, data, tag)
	to := from
	for range 4 { // the next tag is near
		to = firstFrame(t, data, to+4)
	}
	bare := data[from:to]
	want := decode(t, bare, false)
	joined := append(slices.Clone(bare), data...)
	for _, stream := range []bool{false, true} {
		got := decode(t, joined, stream)
		if len(got) <= len(want) || !slices.Equal(got[:len(want)], want) {
			t.Errorf("stream %v: the start is missing", stream)
		}
	}
}

// A stream opens as soon as its first frames are there.
func TestStreamOpensEarly(t *testing.T) {
	data, tag := load(t, "stereo.mp3")
	for name, part := range map[string][]byte{"tag": data, "no tag": data[firstFrame(t, data, tag):]} {
		pr, pw := io.Pipe()
		go pw.Write(part) // and then nothing, but it stays open
		opened := make(chan error, 1)
		go func() {
			_, err := mp3.NewReader(pr)
			opened <- err
		}()
		select {
		case err := <-opened:
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: NewReader waits for more than the first frames", name)
		}
		pr.Close()
	}
}

// failing gives an error once after its data, and then the end.
type failing struct {
	data []byte
	err  error
}

func (f *failing) Read(p []byte) (int, error) {
	if len(f.data) == 0 {
		err := f.err
		f.err = io.EOF
		return 0, err
	}
	n := copy(p, f.data)
	f.data = f.data[n:]
	return n, nil
}

// An error is not the end of the recording, wherever it comes.
func TestStreamFails(t *testing.T) {
	data, tag := load(t, "stereo.mp3")
	broken := errors.New("broken")
	for name, n := range map[string]int{"after all": len(data), "within": len(data) / 2, "in the first frame": tag + 10} {
		r, err := mp3.NewReader(&failing{data[:n], broken})
		for err == nil {
			_, err = r.ReadFrames(context.Background(), make([]float32, 1000))
		}
		if !errors.Is(err, broken) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A file cut short has less than its tag says, and all of it is played.
func TestCutShort(t *testing.T) {
	data, _ := load(t, "stereo.mp3")
	for n := len(data) - 1; n > len(data)/2; n -= 97 {
		file, stream := decode(t, data[:n], false), decode(t, data[:n], true)
		if !slices.Equal(file, stream) {
			t.Errorf("%d of %d bytes: %d frames, as a stream %d", n, len(data), len(file)/2, len(stream)/2)
		}
		r, err := mp3.NewReader(bytes.NewReader(data[:n]))
		if err != nil {
			t.Fatal(err)
		}
		// The length counts a frame that is there in part only.
		length, _ := r.Frames()
		if err := r.SeekFrame(context.Background(), length-1); err != nil {
			t.Fatal(err)
		}
		readAll(t, r, 500)
		if length, _ = r.Frames(); length != int64(len(file)/2) {
			t.Errorf("%d of %d bytes: length %d after a seek, want %d", n, len(data), length, len(file)/2)
		}
	}
}

// slow gives its data in small parts, and calls near when little is left.
type slow struct {
	data []byte
	near func()
}

func (w *slow) Read(p []byte) (int, error) {
	if len(w.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, w.data[:min(len(w.data), 100)])
	w.data = w.data[n:]
	if len(w.data) < 1200 && w.near != nil {
		w.near()
	}
	return n, nil
}

// Canceling while the end is looked for loses nothing.
func TestCancelAtTheEnd(t *testing.T) {
	data, _ := load(t, "stereo.mp3")
	want := decode(t, data, true)
	ctx, cancel := context.WithCancel(context.Background())
	r, err := mp3.NewReader(&slow{data, cancel})
	if err != nil {
		t.Fatal(err)
	}
	var got []float32
	buf := make([]float32, 1000)
	for err == nil {
		var n int
		n, err = r.ReadFrames(ctx, buf)
		got = append(got, buf[:2*n]...)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if got = append(got, readAll(t, r, 500)...); !slices.Equal(got, want) {
		t.Errorf("%d frames, want %d", len(got)/2, len(want)/2)
	}
}

// Seeks far into a file start decoding in the middle of it.
func TestSeekFar(t *testing.T) {
	for _, name := range []string{"mono.mp3", "stereo.mp3"} {
		data, _ := load(t, name)
		long := bytes.Repeat(data, 8)
		all := decode(t, long, false)
		frames := len(all) / 2
		if frames < 3*32*1152 {
			t.Fatalf("%s: only %d frames", name, frames)
		}
		r, err := mp3.NewReader(bytes.NewReader(long))
		if err != nil {
			t.Fatal(err)
		}
		for to := 32 * 1152; to < frames; to += 5003 {
			if err := r.SeekFrame(context.Background(), int64(to)); err != nil {
				t.Fatal(err)
			}
			got := make([]float32, 2*2000)
			n, err := r.ReadFrames(context.Background(), got)
			if err != nil && err != io.EOF {
				t.Fatal(err)
			}
			if want := all[2*to : 2*min(to+2000, frames)]; !slices.Equal(got[:2*n], want) {
				t.Errorf("%s: differs after a seek to %d", name, to)
			}
		}
	}
}
