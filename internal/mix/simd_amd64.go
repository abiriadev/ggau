//go:build amd64

package mix

import (
	"math"

	"golang.org/x/sys/cpu"
)

var hasAVX2FMA = cpu.X86.HasAVX2 && cpu.X86.HasFMA

//go:noescape
func dotAVX2(h, x *float32, n int) float32

//go:noescape
func dotSSE2(h, x *float32, n int) float32

//go:noescape
func dot2AVX2(h, k, x *float32, n int) (a, b float32)

//go:noescape
func dot2SSE2(h, k, x *float32, n int) (a, b float32)

//go:noescape
func dotStereoAVX2(h, x0, x1 *float32, n int) (a0, a1 float32)

//go:noescape
func dotStereoSSE2(h, x0, x1 *float32, n int) (a0, a1 float32)

//go:noescape
func dot2StereoAVX2(h, k, x0, x1 *float32, n int) (a0, b0, a1, b1 float32)

//go:noescape
func dot2StereoSSE2(h, k, x0, x1 *float32, n int) (a0, b0, a1, b1 float32)

//go:noescape
func mixAddAVX2(dst, src *float32, n int)

//go:noescape
func mixAddSSE2(dst, src *float32, n int)

//go:noescape
func mixAddScaleAVX2(dst, src *float32, n int, gain float32)

//go:noescape
func mixAddScaleSSE2(dst, src *float32, n int, gain float32)

//go:noescape
func scaleAVX2(dst *float32, n int, gain float32)

//go:noescape
func scaleSSE2(dst *float32, n int, gain float32)

//go:noescape
func clampAVX2(dst *float32, n int)

//go:noescape
func clampSSE2(dst *float32, n int)

//go:noescape
func scaleClampAVX2(dst *float32, n int, gain float32)

//go:noescape
func scaleClampSSE2(dst *float32, n int, gain float32)

//go:noescape
func statsMonoAVX2(s *float32, n int) (minV, maxV float32, sumSq float64)

//go:noescape
func statsMonoSSE2(s *float32, n int) (minV, maxV float32, sumSq float64)

//go:noescape
func statsStereoAVX2(s *float32, pairs int) (min0, max0, min1, max1 float32, sumSq0, sumSq1 float64)

//go:noescape
func statsStereoSSE2(s *float32, pairs int) (min0, max0, min1, max1 float32, sumSq0, sumSq1 float64)

//go:noescape
func pcm16ToFloat32AVX2(dst *float32, src *byte, n int)

//go:noescape
func pcm16ToFloat32SSE2(dst *float32, src *byte, n int)

//go:noescape
func float32ToPCM16AVX2(dst *byte, src *float32, n int)

//go:noescape
func float32ToPCM16SSE2(dst *byte, src *float32, n int)

func dot(h, x []float32) float32 {
	n := min(len(h), len(x))
	if n == 0 {
		return 0
	}
	if hasAVX2FMA {
		return dotAVX2(&h[0], &x[0], n)
	}
	return dotSSE2(&h[0], &x[0], n)
}

func dot2(h, k, x []float32) (float32, float32) {
	n := min(len(h), len(k), len(x))
	if n == 0 {
		return 0, 0
	}
	if hasAVX2FMA {
		return dot2AVX2(&h[0], &k[0], &x[0], n)
	}
	return dot2SSE2(&h[0], &k[0], &x[0], n)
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
	if hasAVX2FMA {
		return dotStereoAVX2(&h[0], &x0[0], &x1[0], n0)
	}
	return dotStereoSSE2(&h[0], &x0[0], &x1[0], n0)
}

func dot2Stereo(h, k, x0, x1 []float32) (a0, b0, a1, b1 float32) {
	n0 := min(len(h), len(k), len(x0))
	n1 := min(len(h), len(k), len(x1))
	if n0 != n1 {
		a0, b0 = dot2(h, k, x0)
		a1, b1 = dot2(h, k, x1)
		return a0, b0, a1, b1
	}
	if n0 == 0 {
		return 0, 0, 0, 0
	}
	if hasAVX2FMA {
		return dot2StereoAVX2(&h[0], &k[0], &x0[0], &x1[0], n0)
	}
	return dot2StereoSSE2(&h[0], &k[0], &x0[0], &x1[0], n0)
}

// MixAdd adds src into dst element-wise: dst[i] += src[i].
func MixAdd(dst, src []float32) {
	n := min(len(dst), len(src))
	if n == 0 {
		return
	}
	if hasAVX2FMA {
		mixAddAVX2(&dst[0], &src[0], n)
		return
	}
	mixAddSSE2(&dst[0], &src[0], n)
}

// MixAddScale adds src*gain into dst element-wise: dst[i] += src[i]*gain.
func MixAddScale(dst, src []float32, gain float32) {
	n := min(len(dst), len(src))
	if n == 0 {
		return
	}
	if hasAVX2FMA {
		mixAddScaleAVX2(&dst[0], &src[0], n, gain)
		return
	}
	mixAddScaleSSE2(&dst[0], &src[0], n, gain)
}

// Scale multiplies dst by gain in place: dst[i] *= gain.
func Scale(dst []float32, gain float32) {
	n := len(dst)
	if n == 0 {
		return
	}
	if hasAVX2FMA {
		scaleAVX2(&dst[0], n, gain)
		return
	}
	scaleSSE2(&dst[0], n, gain)
}

// Clamp limits finite samples in dst to [-1, 1] in place.
func Clamp(dst []float32) {
	n := len(dst)
	if n == 0 {
		return
	}
	if hasAVX2FMA {
		clampAVX2(&dst[0], n)
		return
	}
	clampSSE2(&dst[0], n)
}

// ScaleClamp scales dst by gain and limits finite samples to [-1, 1] in place.
func ScaleClamp(dst []float32, gain float32) {
	n := len(dst)
	if n == 0 {
		return
	}
	if hasAVX2FMA {
		scaleClampAVX2(&dst[0], n, gain)
		return
	}
	scaleClampSSE2(&dst[0], n, gain)
}

// StatsMono returns the min, max, and float64 sum of squares of non-NaN samples
// in s, along with whether any non-NaN sample was present.
func StatsMono(s []float32) (minV, maxV float32, sumSq float64, valid bool) {
	n := len(s)
	if n == 0 {
		return 0, 0, 0, false
	}
	if hasAVX2FMA {
		minV, maxV, sumSq = statsMonoAVX2(&s[0], n)
	} else {
		minV, maxV, sumSq = statsMonoSSE2(&s[0], n)
	}
	if math.IsNaN(sumSq) {
		return statsMonoRef(s)
	}
	return minV, maxV, sumSq, true
}

// StatsStereo returns per-channel min, max, float64 sum of squares, and
// non-NaN presence for interleaved stereo samples s.
func StatsStereo(s []float32) (min0, max0, min1, max1 float32, sumSq0, sumSq1 float64, valid0, valid1 bool) {
	pairs := len(s) / 2
	if pairs == 0 {
		return 0, 0, 0, 0, 0, 0, false, false
	}
	if hasAVX2FMA {
		min0, max0, min1, max1, sumSq0, sumSq1 = statsStereoAVX2(&s[0], pairs)
	} else {
		min0, max0, min1, max1, sumSq0, sumSq1 = statsStereoSSE2(&s[0], pairs)
	}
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
	if hasAVX2FMA {
		pcm16ToFloat32AVX2(&dst[0], &src[0], n)
		return
	}
	pcm16ToFloat32SSE2(&dst[0], &src[0], n)
}

// Float32ToPCM16 quantizes float32 samples into little-endian signed 16-bit PCM
// bytes using round-to-nearest-even, clamping to [-32768, 32767] and mapping
// NaN to 0.
func Float32ToPCM16(dst []byte, src []float32) {
	n := min(len(src), len(dst)/2)
	if n == 0 {
		return
	}
	if hasAVX2FMA {
		float32ToPCM16AVX2(&dst[0], &src[0], n)
		return
	}
	float32ToPCM16SSE2(&dst[0], &src[0], n)
}
