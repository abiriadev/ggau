package opus

import (
	"bytes"
	"math"
	"testing"
)

func TestDownmix(t *testing.T) {
	// The left rows of RFC 7845, figures 4 to 9.
	for _, want := range [][]float64{
		{0.585786, 0.414214, 0},
		{0.422650, 0, 0.366025, 0.211325},
		{0.650802, 0.460186, 0, 0.563611, 0.325401},
		{0.529067, 0.374107, 0, 0.458186, 0.264534, 0.374107},
		{0.455310, 0.321953, 0, 0.394310, 0.227655, 0.278819, 0.321953},
		{0.388631, 0.274804, 0, 0.336565, 0.194316, 0.336565, 0.194316, 0.274804},
	} {
		got := downmix(len(want))
		if len(got) != len(want) {
			t.Fatalf("%d channels of %d", len(got), len(want))
		}
		var left, right float64
		for i, g := range got {
			if math.Abs(float64(g[0])-want[i]) > 1e-6 {
				t.Errorf("%d channels: %v of channel %d, want %v", len(want), g[0], i, want[i])
			}
			left, right = left+float64(g[0]), right+float64(g[1])
		}
		if math.Abs(left-right) > 1e-6 {
			t.Errorf("%d channels: %v on the left, %v on the right", len(want), left, right)
		}
	}
}

func TestCut(t *testing.T) {
	frame := func(n int, v byte) []byte { return bytes.Repeat([]byte{v}, n) }
	join := func(p ...[]byte) []byte { return bytes.Join(p, nil) }
	for name, tc := range map[string]struct{ in, want []byte }{
		"one frame":       {join([]byte{0xf8, 3}, frame(3, 1)), join([]byte{0xf8}, frame(3, 1))},
		"a long frame":    {join([]byte{0xf8, 253, 2}, frame(261, 1)), join([]byte{0xf8}, frame(261, 1))},
		"two alike":       {join([]byte{0xf9, 2}, frame(4, 1)), join([]byte{0xf9}, frame(4, 1))},
		"two":             {join([]byte{0xfa, 2, 3}, frame(5, 1)), join([]byte{0xfa, 2}, frame(5, 1))},
		"three alike":     {join([]byte{0xfb, 3, 2}, frame(6, 1)), join([]byte{0xfb, 3}, frame(6, 1))},
		"three":           {join([]byte{0xfb, 0x83, 1, 2, 3}, frame(6, 1)), join([]byte{0xfb, 0x83, 1, 2}, frame(6, 1))},
		"padded":          {join([]byte{0xfb, 0x42, 1, 2}, frame(4, 1), frame(1, 0)), join([]byte{0xfb, 0x42, 1}, frame(4, 1), frame(1, 0))},
		"padded by a lot": {join([]byte{0xfb, 0x41, 255, 2, 1}, frame(1, 1), frame(256, 0)), join([]byte{0xfb, 0x41, 255, 2}, frame(1, 1), frame(256, 0))},
		"empty frame":     {[]byte{0xf8, 0}, []byte{0xf8}},
	} {
		first, rest := cut(join(tc.in, []byte("rest")))
		if !bytes.Equal(first, tc.want) || string(rest) != "rest" {
			t.Errorf("%s: %v and %q", name, first, rest)
		}
		for n := range len(tc.in) {
			if first, _ := cut(bytes.Clone(tc.in[:n])); first != nil {
				t.Errorf("%s: the first %d bytes make a packet", name, n)
			}
		}
	}
}
