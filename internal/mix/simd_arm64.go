//go:build arm64

package mix

import "math"

func dot(h, x []float32) float32 {
	n := min(len(h), len(x))
	if n == 0 {
		return 0
	}
	return dotAsm(&h[0], &x[0], n)
}

func dot2(h, k, x []float32) (float32, float32) {
	n := min(len(h), len(k), len(x))
	if n == 0 {
		return 0, 0
	}
	return dot2Asm(&h[0], &k[0], &x[0], n)
}

func dotStereo(h, x0, x1 []float32) (float32, float32) {
	n0 := min(len(h), len(x0))
	n1 := min(len(h), len(x1))
	if n0 != n1 {
		return dot(h, x0), dot(h, x1)
	}
	if n0 == 0 {
		return 0, 0
	}
	return dotStereoAsm(&h[0], &x0[0], &x1[0], n0)
}

func dot2Stereo(h, k, x0, x1 []float32) (a0, b0, a1, b1 float32) {
	hk := min(len(h), len(k))
	n0 := min(hk, len(x0))
	n1 := min(hk, len(x1))
	if n0 != n1 {
		a0, b0 = dot2(h, k, x0)
		a1, b1 = dot2(h, k, x1)
		return a0, b0, a1, b1
	}
	if n0 == 0 {
		return 0, 0, 0, 0
	}
	return dot2StereoAsm(&h[0], &k[0], &x0[0], &x1[0], n0)
}

// MixAdd adds src into dst element-wise: dst[i] += src[i].
func MixAdd(dst, src []float32) {
	n := min(len(dst), len(src))
	if n == 0 {
		return
	}
	mixAddAsm(&dst[0], &src[0], n)
}

// MixAddScale adds src*gain into dst element-wise: dst[i] += src[i]*gain.
func MixAddScale(dst, src []float32, gain float32) {
	n := min(len(dst), len(src))
	if n == 0 {
		return
	}
	mixAddScaleAsm(&dst[0], &src[0], n, gain)
}

// Scale multiplies dst by gain in place: dst[i] *= gain.
func Scale(dst []float32, gain float32) {
	if len(dst) == 0 {
		return
	}
	scaleAsm(&dst[0], len(dst), gain)
}

// Clamp limits finite samples in dst to [-1, 1] in place.
func Clamp(dst []float32) {
	if len(dst) == 0 {
		return
	}
	clampAsm(&dst[0], len(dst))
}

// ScaleClamp scales dst by gain and limits finite samples to [-1, 1] in place.
func ScaleClamp(dst []float32, gain float32) {
	if len(dst) == 0 {
		return
	}
	scaleClampAsm(&dst[0], len(dst), gain)
}

// StatsMono returns the min, max, and float64 sum of squares of non-NaN samples
// in s, along with whether any non-NaN sample was present.
func StatsMono(s []float32) (minV, maxV float32, sumSq float64, valid bool) {
	if len(s) == 0 {
		return 0, 0, 0, false
	}
	minV, maxV, sumSq = statsMonoAsm(&s[0], len(s))
	if math.IsNaN(sumSq) {
		return statsMonoRef(s)
	}
	return minV, maxV, sumSq, true
}

// StatsStereo returns per-channel min, max, float64 sum of squares, and
// non-NaN presence for interleaved stereo samples s.
func StatsStereo(s []float32) (min0, max0, min1, max1 float32, sumSq0, sumSq1 float64, valid0, valid1 bool) {
	frames := len(s) / 2
	if frames == 0 {
		return 0, 0, 0, 0, 0, 0, false, false
	}
	min0, max0, min1, max1, sumSq0, sumSq1 = statsStereoAsm(&s[0], frames)
	if math.IsNaN(sumSq0) || math.IsNaN(sumSq1) {
		return statsStereoRef(s)
	}
	return min0, max0, min1, max1, sumSq0, sumSq1, true, true
}

// PCM16ToFloat32 decodes little-endian signed 16-bit PCM bytes into float32
// samples scaled by 1/32768.
func PCM16ToFloat32(dst []float32, src []byte) {
	n := min(len(dst), len(src)/2)
	if n == 0 {
		return
	}
	pcm16ToFloat32Asm(&dst[0], &src[0], n)
}

// Float32ToPCM16 quantizes float32 samples into little-endian signed 16-bit PCM
// bytes using round-to-nearest-even, clamping to [-32768, 32767] and mapping
// NaN to 0.
func Float32ToPCM16(dst []byte, src []float32) {
	n := min(len(src), len(dst)/2)
	if n == 0 {
		return
	}
	float32ToPCM16Asm(&dst[0], &src[0], n)
}

//go:noescape
func dotAsm(h, x *float32, n int) float32

//go:noescape
func dot2Asm(h, k, x *float32, n int) (a, b float32)

//go:noescape
func dotStereoAsm(h, x0, x1 *float32, n int) (a, b float32)

//go:noescape
func dot2StereoAsm(h, k, x0, x1 *float32, n int) (a0, b0, a1, b1 float32)

//go:noescape
func mixAddAsm(dst, src *float32, n int)

//go:noescape
func mixAddScaleAsm(dst, src *float32, n int, gain float32)

//go:noescape
func scaleAsm(dst *float32, n int, gain float32)

//go:noescape
func clampAsm(dst *float32, n int)

//go:noescape
func scaleClampAsm(dst *float32, n int, gain float32)

//go:noescape
func statsMonoAsm(s *float32, n int) (minV, maxV float32, sumSq float64)

//go:noescape
func statsStereoAsm(s *float32, frames int) (min0, max0, min1, max1 float32, sumSq0, sumSq1 float64)

//go:noescape
func pcm16ToFloat32Asm(dst *float32, src *byte, n int)

//go:noescape
func float32ToPCM16Asm(dst *byte, src *float32, n int)
