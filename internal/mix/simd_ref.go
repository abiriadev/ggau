package mix

import (
	"encoding/binary"
	"math"
)

// Pure-Go reference implementations of every SIMD kernel. They are used as the
// fallback on non-SIMD architectures, for NaN slow paths, and as the oracle in
// differential tests.

func dotRef(h, x []float32) float32 {
	n := min(len(h), len(x))
	h, x = h[:n], x[:n]
	var a, b, c, d, e, f, g, i float32
	for len(h) >= 8 {
		a += h[0] * x[0]
		b += h[1] * x[1]
		c += h[2] * x[2]
		d += h[3] * x[3]
		e += h[4] * x[4]
		f += h[5] * x[5]
		g += h[6] * x[6]
		i += h[7] * x[7]
		h, x = h[8:], x[8:]
	}
	for len(h) >= 2 {
		a += h[0] * x[0]
		b += h[1] * x[1]
		h, x = h[2:], x[2:]
	}
	if len(h) == 1 {
		a += h[0] * x[0]
	}
	return ((a + e) + (b + f)) + ((c + g) + (d + i))
}

func dot2Ref(h, k, x []float32) (float32, float32) {
	n := min(len(h), len(k), len(x))
	h, k, x = h[:n], k[:n], x[:n]
	var a, b, c, d, e, f, g, i float32
	for len(h) >= 4 {
		a += h[0] * x[0]
		b += h[1] * x[1]
		c += h[2] * x[2]
		d += h[3] * x[3]
		e += k[0] * x[0]
		f += k[1] * x[1]
		g += k[2] * x[2]
		i += k[3] * x[3]
		h, k, x = h[4:], k[4:], x[4:]
	}
	for len(h) >= 2 {
		a += h[0] * x[0]
		b += h[1] * x[1]
		e += k[0] * x[0]
		f += k[1] * x[1]
		h, k, x = h[2:], k[2:], x[2:]
	}
	if len(h) == 1 {
		a += h[0] * x[0]
		e += k[0] * x[0]
	}
	return (a + c) + (b + d), (e + g) + (f + i)
}

func dotStereoRef(h, x0, x1 []float32) (float32, float32) {
	return dotRef(h, x0), dotRef(h, x1)
}

func dot2StereoRef(h, k, x0, x1 []float32) (a0, b0, a1, b1 float32) {
	a0, b0 = dot2Ref(h, k, x0)
	a1, b1 = dot2Ref(h, k, x1)
	return a0, b0, a1, b1
}

func mixAddRef(dst, src []float32) {
	n := min(len(dst), len(src))
	dst, src = dst[:n], src[:n]
	for i, v := range src {
		dst[i] += v
	}
}

func mixAddScaleRef(dst, src []float32, gain float32) {
	n := min(len(dst), len(src))
	dst, src = dst[:n], src[:n]
	for i, v := range src {
		dst[i] += v * gain
	}
}

func scaleRef(dst []float32, gain float32) {
	for i, v := range dst {
		dst[i] = v * gain
	}
}

func clampRef(dst []float32) {
	for i, v := range dst {
		dst[i] = min(max(v, -1), 1)
	}
}

func scaleClampRef(dst []float32, gain float32) {
	for i, v := range dst {
		dst[i] = min(max(v*gain, -1), 1)
	}
}

func statsMonoRef(s []float32) (minV, maxV float32, sumSq float64, valid bool) {
	minV, maxV = math.MaxFloat32, -math.MaxFloat32
	for _, v := range s {
		if v != v {
			continue
		}
		if !valid {
			minV, maxV, valid = v, v, true
		} else {
			if v < minV {
				minV = v
			}
			if v > maxV {
				maxV = v
			}
		}
		sumSq += float64(v) * float64(v)
	}
	if !valid {
		return 0, 0, 0, false
	}
	return minV, maxV, sumSq, true
}

func statsStereoRef(s []float32) (min0, max0, min1, max1 float32, sumSq0, sumSq1 float64, valid0, valid1 bool) {
	min0, max0 = math.MaxFloat32, -math.MaxFloat32
	min1, max1 = math.MaxFloat32, -math.MaxFloat32
	for i := 0; i+1 < len(s); i += 2 {
		l, r := s[i], s[i+1]
		if l == l {
			if !valid0 {
				min0, max0, valid0 = l, l, true
			} else {
				if l < min0 {
					min0 = l
				}
				if l > max0 {
					max0 = l
				}
			}
			sumSq0 += float64(l) * float64(l)
		}
		if r == r {
			if !valid1 {
				min1, max1, valid1 = r, r, true
			} else {
				if r < min1 {
					min1 = r
				}
				if r > max1 {
					max1 = r
				}
			}
			sumSq1 += float64(r) * float64(r)
		}
	}
	if !valid0 {
		min0, max0 = 0, 0
	}
	if !valid1 {
		min1, max1 = 0, 0
	}
	return min0, max0, min1, max1, sumSq0, sumSq1, valid0, valid1
}

func pcm16ToFloat32Ref(dst []float32, src []byte) {
	n := min(len(dst), len(src)/2)
	const inv = float32(1.0 / (1 << 15))
	for i := range n {
		dst[i] = float32(int16(binary.LittleEndian.Uint16(src[2*i:]))) * inv
	}
}

func float32ToPCM16Ref(dst []byte, src []float32) {
	n := min(len(src), len(dst)/2)
	const full = float64(1 << 15)
	for i := range n {
		v := src[i]
		var q int32
		if v == v {
			q = int32(max(-full, min(full-1, math.RoundToEven(float64(v)*full))))
		}
		binary.LittleEndian.PutUint16(dst[2*i:], uint16(q))
	}
}
