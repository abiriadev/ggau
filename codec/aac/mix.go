package aac

import "math"

// downmix returns how much of each channel goes to the left and the right, or
// nil for one and two channels, which stay. The channels are in the order of
// WAVE files. config is AAC's number for the channels. It is 0 if the file
// lists them itself, which the decoder does not tell: they are taken for the
// usual ones of that many: 4 are two in front and two behind, and 7 have one
// behind, which then comes before those at the sides. The gains are those of
// codec/opus.
func downmix(channels, config int) [][2]float32 {
	const (
		half   = 0.5
		center = math.Sqrt2 / 2
		wide   = 0.8660254037844386 // sqrt(3)/2
	)
	left, right, mid := [2]float32{1, 0}, [2]float32{0, 1}, [2]float32{center, center}
	sideL, sideR, back := [2]float32{wide, half}, [2]float32{half, wide}, [2]float32{wide * center, wide * center}
	var m [][2]float32
	total := float32(2)
	switch channels {
	case 3:
		m, total = [][2]float32{left, right, mid}, 1
	case 4:
		m, total = [][2]float32{left, right, sideL, sideR}, 1
		if config == 4 {
			m = [][2]float32{left, right, mid, back}
		}
	case 5:
		m = [][2]float32{left, right, mid, sideL, sideR}
	case 6:
		m = [][2]float32{left, right, mid, mid, sideL, sideR}
	case 7:
		m = [][2]float32{left, right, mid, mid, sideL, sideR, back}
		if config == 0 {
			m = [][2]float32{left, right, mid, mid, back, sideL, sideR}
		}
	case 8:
		m = [][2]float32{left, right, mid, mid, sideL, sideR, sideL, sideR}
	default:
		return nil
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
