package mp3_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"os"
	"slices"
	"testing"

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
