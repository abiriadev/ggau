//go:build !arm64 && !amd64

package mix

func dot(h, x []float32) float32 { return dotRef(h, x) }

func dot2(h, k, x []float32) (float32, float32) { return dot2Ref(h, k, x) }

func dotStereo(h, x0, x1 []float32) (float32, float32) { return dotStereoRef(h, x0, x1) }

func dot2Stereo(h, k, x0, x1 []float32) (float32, float32, float32, float32) {
	return dot2StereoRef(h, k, x0, x1)
}

// MixAdd adds src into dst element-wise: dst[i] += src[i].
func MixAdd(dst, src []float32) { mixAddRef(dst, src) }

// MixAddScale adds src*gain into dst element-wise: dst[i] += src[i]*gain.
func MixAddScale(dst, src []float32, gain float32) { mixAddScaleRef(dst, src, gain) }

// Scale multiplies dst by gain in place: dst[i] *= gain.
func Scale(dst []float32, gain float32) { scaleRef(dst, gain) }

// Clamp limits finite samples in dst to [-1, 1] in place.
func Clamp(dst []float32) { clampRef(dst) }

// ScaleClamp scales dst by gain and limits finite samples to [-1, 1] in place.
func ScaleClamp(dst []float32, gain float32) { scaleClampRef(dst, gain) }

// StatsMono returns the min, max, and float64 sum of squares of non-NaN samples
// in s, along with whether any non-NaN sample was present.
func StatsMono(s []float32) (minV, maxV float32, sumSq float64, valid bool) {
	return statsMonoRef(s)
}

// StatsStereo returns per-channel min, max, float64 sum of squares, and
// non-NaN presence for interleaved stereo samples s.
func StatsStereo(s []float32) (min0, max0, min1, max1 float32, sumSq0, sumSq1 float64, valid0, valid1 bool) {
	return statsStereoRef(s)
}

// PCM16ToFloat32 decodes little-endian signed 16-bit PCM bytes into float32
// samples scaled by 1/32768.
func PCM16ToFloat32(dst []float32, src []byte) { pcm16ToFloat32Ref(dst, src) }

// Float32ToPCM16 quantizes float32 samples into little-endian signed 16-bit PCM
// bytes using round-to-nearest-even, clamping to [-32768, 32767] and mapping
// NaN to 0.
func Float32ToPCM16(dst []byte, src []float32) { float32ToPCM16Ref(dst, src) }
