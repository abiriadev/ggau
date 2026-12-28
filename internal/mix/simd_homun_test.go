package mix

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

var simdEdgeLens = []int{
	0, 1, 2, 3, 4, 5, 7, 8, 9, 15, 16, 17, 31, 32, 33, 60, 64, 240, 512, 1024,
}

const (
	simdGuardElems  = 16
	simdGuardBytes  = 32
	simdWriteGuard  = uint32(0x3f123456)
	simdReadGuardNa = uint32(0x7fc01234)
	simdByteGuard   = byte(0xa5)
)

func simdLenGen() homun.Gen[int] {
	return gen.IntRangeEdges(0, 1024, simdEdgeLens...)
}

func makeReadGuardedF32(n, off int, fill func([]float32)) []float32 {
	buf := make([]float32, simdGuardElems+off+n+simdGuardElems)
	nanVal := math.Float32frombits(simdReadGuardNa)
	for i := range buf {
		buf[i] = nanVal
	}
	sub := buf[simdGuardElems+off : simdGuardElems+off+n]
	fill(sub)
	return sub
}

func makeWriteGuardedF32(n, off int, fill func([]float32)) (buf []float32, start int) {
	buf = make([]float32, simdGuardElems+off+n+simdGuardElems)
	guard := math.Float32frombits(simdWriteGuard)
	for i := range buf {
		buf[i] = guard
	}
	start = simdGuardElems + off
	fill(buf[start : start+n])
	return buf, start
}

func makeWriteGuardedBytes(n, off int) (buf []byte, start int) {
	buf = make([]byte, simdGuardBytes+off+n+simdGuardBytes)
	for i := range buf {
		buf[i] = simdByteGuard
	}
	return buf, simdGuardBytes + off
}

func makeReadGuardedBytes(n, off int, fill func([]byte)) []byte {
	buf := make([]byte, simdGuardBytes+off+n+simdGuardBytes)
	for i := range buf {
		buf[i] = simdByteGuard
	}
	sub := buf[simdGuardBytes+off : simdGuardBytes+off+n]
	fill(sub)
	return sub
}

func fillDotSlice(rng *rand.Rand, dst []float32, mode int) {
	for i := range dst {
		switch mode {
		case 0: // normal audio [-1, 1]
			dst[i] = float32(rng.Float64()*2 - 1)
		case 1: // wide [-1e6, 1e6]
			dst[i] = float32((rng.Float64()*2 - 1) * 1e6)
		case 2: // extreme large [-1e15, 1e15] (products <= 1e30, sum <= 1024e30 < MaxFloat32)
			dst[i] = float32((rng.Float64()*2 - 1) * 1e15)
		case 3: // extreme tiny [-1e-15, 1e-15]
			dst[i] = float32((rng.Float64()*2 - 1) * 1e-15)
		case 4: // alternating high-cancellation
			sign := float32(1)
			if i&1 == 1 {
				sign = -1
			}
			dst[i] = sign*1e4 + float32(rng.Float64()*2-1)
		default: // sparse impulses and zeros
			switch rng.IntN(8) {
			case 0:
				dst[i] = float32((rng.Float64()*2 - 1) * 1e5)
			case 1:
				dst[i] = float32(rng.Float64()*2 - 1)
			default:
				dst[i] = 0
			}
		}
	}
}

func dotClose(got, want float32, a, b []float32) (ok bool, diff, tol float64) {
	n := min(len(a), len(b))
	if n == 0 {
		return got == 0 && want == 0, math.Abs(float64(got) - float64(want)), 0
	}
	if math.IsNaN(float64(got)) || math.IsInf(float64(got), 0) ||
		math.IsNaN(float64(want)) || math.IsInf(float64(want), 0) {
		return false, math.Inf(1), 0
	}
	var absSum float64
	for i := range n {
		absSum += math.Abs(float64(a[i]) * float64(b[i]))
	}
	diff = math.Abs(float64(got) - float64(want))
	tol = 1e-4*absSum + float64(n)*float64(math.SmallestNonzeroFloat32)
	return diff <= tol, diff, tol
}

func TestHomunSIMDDotDifferential(t *testing.T) {
	t.Run("edges", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(0x123456789abcdef0, 0xfedcba9876543210))
		for _, n := range simdEdgeLens {
			for off := range 4 {
				for mode := range 6 {
					h := makeReadGuardedF32(n, off, func(s []float32) { fillDotSlice(rng, s, mode) })
					k := makeReadGuardedF32(n, (off+1)&3, func(s []float32) { fillDotSlice(rng, s, mode) })
					x0 := makeReadGuardedF32(n, (off+2)&3, func(s []float32) { fillDotSlice(rng, s, mode) })
					x1 := makeReadGuardedF32(n, (off+3)&3, func(s []float32) { fillDotSlice(rng, s, mode) })

					got, want := dot(h, x0), dotRef(h, x0)
					if ok, diff, tol := dotClose(got, want, h, x0); !ok {
						t.Fatalf("dot(n=%d, off=%d, mode=%d): got=%g want=%g diff=%g tol=%g", n, off, mode, got, want, diff, tol)
					}
					g0, g1 := dot2(h, k, x0)
					w0, w1 := dot2Ref(h, k, x0)
					if ok, diff, tol := dotClose(g0, w0, h, x0); !ok {
						t.Fatalf("dot2[0](n=%d, off=%d, mode=%d): got=%g want=%g diff=%g tol=%g", n, off, mode, g0, w0, diff, tol)
					}
					if ok, diff, tol := dotClose(g1, w1, k, x0); !ok {
						t.Fatalf("dot2[1](n=%d, off=%d, mode=%d): got=%g want=%g diff=%g tol=%g", n, off, mode, g1, w1, diff, tol)
					}
					gs0, gs1 := dotStereo(h, x0, x1)
					ws0, ws1 := dotStereoRef(h, x0, x1)
					if ok, diff, tol := dotClose(gs0, ws0, h, x0); !ok {
						t.Fatalf("dotStereo[0](n=%d, off=%d, mode=%d): got=%g want=%g diff=%g tol=%g", n, off, mode, gs0, ws0, diff, tol)
					}
					if ok, diff, tol := dotClose(gs1, ws1, h, x1); !ok {
						t.Fatalf("dotStereo[1](n=%d, off=%d, mode=%d): got=%g want=%g diff=%g tol=%g", n, off, mode, gs1, ws1, diff, tol)
					}
					ga0, gb0, ga1, gb1 := dot2Stereo(h, k, x0, x1)
					wa0, wb0, wa1, wb1 := dot2StereoRef(h, k, x0, x1)
					if ok, diff, tol := dotClose(ga0, wa0, h, x0); !ok {
						t.Fatalf("dot2Stereo[a0](n=%d, off=%d, mode=%d): got=%g want=%g diff=%g tol=%g", n, off, mode, ga0, wa0, diff, tol)
					}
					if ok, diff, tol := dotClose(gb0, wb0, k, x0); !ok {
						t.Fatalf("dot2Stereo[b0](n=%d, off=%d, mode=%d): got=%g want=%g diff=%g tol=%g", n, off, mode, gb0, wb0, diff, tol)
					}
					if ok, diff, tol := dotClose(ga1, wa1, h, x1); !ok {
						t.Fatalf("dot2Stereo[a1](n=%d, off=%d, mode=%d): got=%g want=%g diff=%g tol=%g", n, off, mode, ga1, wa1, diff, tol)
					}
					if ok, diff, tol := dotClose(gb1, wb1, k, x1); !ok {
						t.Fatalf("dot2Stereo[b1](n=%d, off=%d, mode=%d): got=%g want=%g diff=%g tol=%g", n, off, mode, gb1, wb1, diff, tol)
					}
				}
			}
		}
	})

	t.Run("homun", func(t *testing.T) {
		homun.Check(t, func(t *homun.T) {
			n := t.Draw("n", simdLenGen())
			offH := t.Draw("offH", gen.IntRange(0, 3))
			offK := t.Draw("offK", gen.IntRange(0, 3))
			offX0 := t.Draw("offX0", gen.IntRange(0, 3))
			offX1 := t.Draw("offX1", gen.IntRange(0, 3))
			mode := t.Draw("mode", gen.IntRange(0, 5))
			s1 := t.Draw("s1", gen.Uint64())
			s2 := t.Draw("s2", gen.Uint64())

			t.CoverOneOf("mode", 5, mode, 0, 1, 2, 3, 4, 5)
			t.CoverBool("unaligned_h", 40, 10, offH > 0)
			t.CoverBool("short_len", 10, 40, n <= 33)

			rng := rand.New(rand.NewPCG(s1, s2))
			h := makeReadGuardedF32(n, offH, func(s []float32) { fillDotSlice(rng, s, mode) })
			k := makeReadGuardedF32(n, offK, func(s []float32) { fillDotSlice(rng, s, mode) })
			x0 := makeReadGuardedF32(n, offX0, func(s []float32) { fillDotSlice(rng, s, mode) })
			x1 := makeReadGuardedF32(n, offX1, func(s []float32) { fillDotSlice(rng, s, mode) })

			gDot, wDot := dot(h, x0), dotRef(h, x0)
			ok, diff, tol := dotClose(gDot, wDot, h, x0)
			t.Always("dot_match", ok, "n=%d mode=%d got=%g want=%g diff=%g tol=%g", n, mode, gDot, wDot, diff, tol)

			g2a, g2b := dot2(h, k, x0)
			w2a, w2b := dot2Ref(h, k, x0)
			okA, dA, tA := dotClose(g2a, w2a, h, x0)
			okB, dB, tB := dotClose(g2b, w2b, k, x0)
			t.Always("dot2_match", okA && okB, "n=%d mode=%d a=(%g vs %g d=%g t=%g) b=(%g vs %g d=%g t=%g)", n, mode, g2a, w2a, dA, tA, g2b, w2b, dB, tB)

			gs0, gs1 := dotStereo(h, x0, x1)
			ws0, ws1 := dotStereoRef(h, x0, x1)
			okS0, dS0, tS0 := dotClose(gs0, ws0, h, x0)
			okS1, dS1, tS1 := dotClose(gs1, ws1, h, x1)
			t.Always("dotStereo_match", okS0 && okS1, "n=%d mode=%d s0=(%g vs %g d=%g t=%g) s1=(%g vs %g d=%g t=%g)", n, mode, gs0, ws0, dS0, tS0, gs1, ws1, dS1, tS1)

			ga0, gb0, ga1, gb1 := dot2Stereo(h, k, x0, x1)
			wa0, wb0, wa1, wb1 := dot2StereoRef(h, k, x0, x1)
			okA0, dA0, tA0 := dotClose(ga0, wa0, h, x0)
			okB0, dB0, tB0 := dotClose(gb0, wb0, k, x0)
			okA1, dA1, tA1 := dotClose(ga1, wa1, h, x1)
			okB1, dB1, tB1 := dotClose(gb1, wb1, k, x1)
			t.Always("dot2Stereo_match", okA0 && okB0 && okA1 && okB1,
				"n=%d mode=%d a0=(%g,%g d=%g t=%g) b0=(%g,%g d=%g t=%g) a1=(%g,%g d=%g t=%g) b1=(%g,%g d=%g t=%g)",
				n, mode, ga0, wa0, dA0, tA0, gb0, wb0, dB0, tB0, ga1, wa1, dA1, tA1, gb1, wb1, dB1, tB1)
		}, homun.WithChecks(400), homun.WithStrictCoverage())
	})
}

func float32Ordered(f float32) int32 {
	u := math.Float32bits(f)
	if u&0x80000000 != 0 {
		return -int32(u & 0x7fffffff)
	}
	return int32(u)
}

func ulpDist32(a, b float32) uint32 {
	if a == b {
		return 0
	}
	if math.IsNaN(float64(a)) || math.IsNaN(float64(b)) ||
		math.IsInf(float64(a), 0) || math.IsInf(float64(b), 0) {
		return math.MaxUint32
	}
	d := int64(float32Ordered(a)) - int64(float32Ordered(b))
	if d < 0 {
		d = -d
	}
	return uint32(d)
}

func float32ExactMatch(a, b float32) bool {
	if math.IsNaN(float64(a)) && math.IsNaN(float64(b)) {
		return true
	}
	return a == b
}

func sliceExactMatch(ref, cand []float32) bool {
	if len(ref) != len(cand) {
		return false
	}
	for i := range ref {
		if !float32ExactMatch(ref[i], cand[i]) {
			return false
		}
	}
	return true
}

func formatFloat32SliceDiff(ref, cand []float32) string {
	if len(ref) != len(cand) {
		return fmt.Sprintf("len mismatch: ref=%d cand=%d", len(ref), len(cand))
	}
	for i := range ref {
		if !float32ExactMatch(ref[i], cand[i]) {
			return fmt.Sprintf("first mismatch at idx %d: ref=%g (0x%08x) cand=%g (0x%08x)",
				i, ref[i], math.Float32bits(ref[i]), cand[i], math.Float32bits(cand[i]))
		}
	}
	return ""
}

func fillMixClampSlice(rng *rand.Rand, dst []float32, allowInf bool) {
	edges := []float32{
		0, float32(math.Copysign(0, -1)), 1, -1, 0.5, -0.5,
		math.Nextafter32(1, 0), math.Nextafter32(1, 2),
		math.Nextafter32(-1, 0), math.Nextafter32(-1, -2),
		math.SmallestNonzeroFloat32, -math.SmallestNonzeroFloat32,
		1e-38, -1e-38, 1e6, -1e6, 1e30, -1e30,
	}
	for i := range dst {
		switch r := rng.IntN(16); {
		case allowInf && r == 0:
			if rng.IntN(2) == 0 {
				dst[i] = float32(math.Inf(1))
			} else {
				dst[i] = float32(math.Inf(-1))
			}
		case r == 1 || r == 2:
			dst[i] = edges[rng.IntN(len(edges))]
		case r < 10:
			dst[i] = float32(rng.Float64()*4 - 2)
		default:
			dst[i] = float32((rng.Float64()*2 - 1) * 1e6)
		}
	}
}

func drawGain(s *homun.Source, nonZero bool) float32 {
	if nonZero {
		edges := []float32{1, -1, 0.5, -0.5, 2, -2, 1e-6, -1e-6, 1e6, -1e6, 0.25, 0.75}
		if s.Draw(gen.BoolP(0.4)) {
			return s.Draw(gen.ElementOf(edges))
		}
		v := s.Draw(gen.FloatRange[float32](-10, 10))
		if v == 0 {
			return 0.5
		}
		return v
	}
	edges := []float32{0, float32(math.Copysign(0, -1)), 1, -1, 0.5, -0.5, 2, -2, 1e-6, 1e6}
	if s.Draw(gen.BoolP(0.4)) {
		return s.Draw(gen.ElementOf(edges))
	}
	return s.Draw(gen.FloatRange[float32](-10, 10))
}

type binaryF32Input struct {
	dstBuf []float32
	dstOff int
	dstLen int
	srcBuf []float32
	srcOff int
	srcLen int
	gain   float32
}

func (in binaryF32Input) Clone() binaryF32Input {
	in.dstBuf = slices.Clone(in.dstBuf)
	in.srcBuf = slices.Clone(in.srcBuf)
	return in
}

func (in binaryF32Input) dst() []float32 { return in.dstBuf[in.dstOff : in.dstOff+in.dstLen] }
func (in binaryF32Input) src() []float32 { return in.srcBuf[in.srcOff : in.srcOff+in.srcLen] }

type unaryF32Input struct {
	dstBuf []float32
	dstOff int
	dstLen int
	gain   float32
}

func (in unaryF32Input) Clone() unaryF32Input {
	in.dstBuf = slices.Clone(in.dstBuf)
	return in
}

func (in unaryF32Input) dst() []float32 { return in.dstBuf[in.dstOff : in.dstOff+in.dstLen] }

func genBinaryF32Input(withGain bool) homun.Gen[binaryF32Input] {
	return homun.Custom(func(s *homun.Source) binaryF32Input {
		n := s.Draw(simdLenGen())
		extraDst := 0
		extraSrc := 0
		if s.Draw(gen.BoolP(0.2)) {
			extraDst = s.Draw(gen.IntRange(1, 17))
		} else if s.Draw(gen.BoolP(0.2)) {
			extraSrc = s.Draw(gen.IntRange(1, 17))
		}
		dstOff := s.Draw(gen.IntRange(0, 3))
		srcOff := s.Draw(gen.IntRange(0, 3))
		allowInf := s.Draw(gen.BoolP(0.35))
		s1 := s.Draw(gen.Uint64())
		s2 := s.Draw(gen.Uint64())
		rng := rand.New(rand.NewPCG(s1, s2))

		dstLen := n + extraDst
		srcLen := n + extraSrc
		dstBuf, dStart := makeWriteGuardedF32(dstLen, dstOff, func(sl []float32) {
			fillMixClampSlice(rng, sl, allowInf)
		})
		srcBuf := make([]float32, simdGuardElems+srcOff+srcLen+simdGuardElems)
		nanVal := math.Float32frombits(simdReadGuardNa)
		for i := range srcBuf {
			srcBuf[i] = nanVal
		}
		sStart := simdGuardElems + srcOff
		fillMixClampSlice(rng, srcBuf[sStart:sStart+srcLen], allowInf)

		var g float32
		if withGain {
			g = drawGain(s, false)
		}
		return binaryF32Input{
			dstBuf: dstBuf, dstOff: dStart, dstLen: dstLen,
			srcBuf: srcBuf, srcOff: sStart, srcLen: srcLen,
			gain: g,
		}
	})
}

func genUnaryF32Input(withGain, clampMode bool) homun.Gen[unaryF32Input] {
	return homun.Custom(func(s *homun.Source) unaryF32Input {
		n := s.Draw(simdLenGen())
		dstOff := s.Draw(gen.IntRange(0, 3))
		allowInf := s.Draw(gen.BoolP(0.35))
		var g float32
		if withGain {
			// For ScaleClamp, avoid pairing ±Inf with gain == 0 (which produces NaN before Clamp).
			g = drawGain(s, clampMode && allowInf)
		}
		s1 := s.Draw(gen.Uint64())
		s2 := s.Draw(gen.Uint64())
		rng := rand.New(rand.NewPCG(s1, s2))
		dstBuf, dStart := makeWriteGuardedF32(n, dstOff, func(sl []float32) {
			fillMixClampSlice(rng, sl, allowInf)
		})
		return unaryF32Input{dstBuf: dstBuf, dstOff: dStart, dstLen: n, gain: g}
	})
}

func verifyGuardsF32(t *homun.T, name string, buf []float32, start, n int) {
	ok := true
	for i := range start {
		if math.Float32bits(buf[i]) != simdWriteGuard {
			ok = false
			break
		}
	}
	if ok {
		for i := start + n; i < len(buf); i++ {
			if math.Float32bits(buf[i]) != simdWriteGuard {
				ok = false
				break
			}
		}
	}
	t.Always(name+"_guards_intact", ok, "guard element modified outside [%d:%d]", start, start+n)
}

func TestHomunSIMDMixClampDifferential(t *testing.T) {
	t.Run("edges", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(0xa1b2c3d4e5f60718, 0x81706f5e4d3c2b1a))
		gains := []float32{0, 1, -1, 0.5, -2.5}
		for _, n := range simdEdgeLens {
			for off := range 4 {
				srcOff := (off + 1) & 3
				src := makeReadGuardedF32(n, srcOff, func(sl []float32) { fillMixClampSlice(rng, sl, true) })

				// MixAdd
				refBuf, rStart := makeWriteGuardedF32(n, off, func(sl []float32) { fillMixClampSlice(rng, sl, true) })
				candBuf := slices.Clone(refBuf)
				mixAddRef(refBuf[rStart:rStart+n], src)
				MixAdd(candBuf[rStart:rStart+n], src)
				if !sliceExactMatch(refBuf, candBuf) {
					t.Fatalf("MixAdd(n=%d off=%d): %s", n, off, formatFloat32SliceDiff(refBuf, candBuf))
				}

				// MixAddScale
				for _, g := range gains {
					origBuf, oStart := makeWriteGuardedF32(n, off, func(sl []float32) { fillMixClampSlice(rng, sl, true) })
					refS := slices.Clone(origBuf)
					candS := slices.Clone(origBuf)
					mixAddScaleRef(refS[oStart:oStart+n], src, g)
					MixAddScale(candS[oStart:oStart+n], src, g)
					for i := range oStart {
						if math.Float32bits(candS[i]) != simdWriteGuard {
							t.Fatalf("MixAddScale(n=%d off=%d g=%g): prefix guard corrupted", n, off, g)
						}
					}
					for i := oStart + n; i < len(candS); i++ {
						if math.Float32bits(candS[i]) != simdWriteGuard {
							t.Fatalf("MixAddScale(n=%d off=%d g=%g): suffix guard corrupted", n, off, g)
						}
					}
					for i := range n {
						got, want := candS[oStart+i], refS[oStart+i]
						if float32ExactMatch(got, want) {
							continue
						}
						fused := float32(float64(origBuf[oStart+i]) + float64(src[i])*float64(g))
						if float32ExactMatch(got, fused) || ulpDist32(got, want) <= 1 || ulpDist32(got, fused) <= 1 {
							continue
						}
						t.Fatalf("MixAddScale(n=%d off=%d g=%g i=%d): got=%g want=%g fused=%g", n, off, g, i, got, want, fused)
					}
				}

				// Scale
				for _, g := range gains {
					refS, rStart := makeWriteGuardedF32(n, off, func(sl []float32) { fillMixClampSlice(rng, sl, true) })
					candS := slices.Clone(refS)
					scaleRef(refS[rStart:rStart+n], g)
					Scale(candS[rStart:rStart+n], g)
					if !sliceExactMatch(refS, candS) {
						t.Fatalf("Scale(n=%d off=%d g=%g): %s", n, off, g, formatFloat32SliceDiff(refS, candS))
					}
				}

				// Clamp
				refC, cStart := makeWriteGuardedF32(n, off, func(sl []float32) { fillMixClampSlice(rng, sl, true) })
				candC := slices.Clone(refC)
				clampRef(refC[cStart:cStart+n])
				Clamp(candC[cStart:cStart+n])
				if !sliceExactMatch(refC, candC) {
					t.Fatalf("Clamp(n=%d off=%d): %s", n, off, formatFloat32SliceDiff(refC, candC))
				}

				// ScaleClamp (avoid ±Inf * 0 -> NaN)
				for _, g := range gains {
					refSC, scStart := makeWriteGuardedF32(n, off, func(sl []float32) { fillMixClampSlice(rng, sl, g != 0) })
					candSC := slices.Clone(refSC)
					scaleClampRef(refSC[scStart:scStart+n], g)
					ScaleClamp(candSC[scStart:scStart+n], g)
					if !sliceExactMatch(refSC, candSC) {
						t.Fatalf("ScaleClamp(n=%d off=%d g=%g): %s", n, off, g, formatFloat32SliceDiff(refSC, candSC))
					}
				}
			}
		}
	})

	t.Run("MixAdd", func(t *testing.T) {
		homun.CheckDiff(t, homun.DiffSpec[binaryF32Input, []float32]{
			Gen: genBinaryF32Input(false),
			Reference: func(in binaryF32Input) ([]float32, error) {
				mixAddRef(in.dst(), in.src())
				return in.dstBuf, nil
			},
			Candidate: func(in binaryF32Input) ([]float32, error) {
				MixAdd(in.dst(), in.src())
				return in.dstBuf, nil
			},
			Equal:      sliceExactMatch,
			FormatDiff: formatFloat32SliceDiff,
		}, homun.WithChecks(300))
	})

	t.Run("MixAddScale", func(t *testing.T) {
		homun.Check(t, func(t *homun.T) {
			in := t.Draw("in", genBinaryF32Input(true))
			t.CoverBool("zero_gain", 5, 60, in.gain == 0)
			t.CoverBool("unaligned_dst", 40, 10, (in.dstOff-simdGuardElems) > 0)

			refIn := in.Clone()
			candIn := in.Clone()
			mixAddScaleRef(refIn.dst(), refIn.src(), refIn.gain)
			MixAddScale(candIn.dst(), candIn.src(), candIn.gain)

			verifyGuardsF32(t, "mixAddScale", candIn.dstBuf, candIn.dstOff, candIn.dstLen)

			n := min(in.dstLen, in.srcLen)
			origDst := in.dst()
			origSrc := in.src()
			refDst := refIn.dst()
			candDst := candIn.dst()

			allOK := true
			mismatchMsg := ""
			for i := range n {
				got, want := candDst[i], refDst[i]
				if float32ExactMatch(got, want) {
					continue
				}
				fused := float32(float64(origDst[i]) + float64(origSrc[i])*float64(in.gain))
				if float32ExactMatch(got, fused) {
					continue
				}
				if ulpDist32(got, want) <= 1 || ulpDist32(got, fused) <= 1 {
					continue
				}
				allOK = false
				mismatchMsg = fmt.Sprintf("i=%d dst=%g src=%g gain=%g: got=%g (0x%08x) want=%g (0x%08x) fused=%g (0x%08x)",
					i, origDst[i], origSrc[i], in.gain,
					got, math.Float32bits(got), want, math.Float32bits(want), fused, math.Float32bits(fused))
				break
			}
			t.Always("mixAddScale_match", allOK, "%s", mismatchMsg)

			tailOK := true
			for i := n; i < in.dstLen; i++ {
				if math.Float32bits(candDst[i]) != math.Float32bits(origDst[i]) {
					tailOK = false
					break
				}
			}
			t.Always("mixAddScale_tail_untouched", tailOK)
		}, homun.WithChecks(300), homun.WithStrictCoverage())
	})

	t.Run("Scale", func(t *testing.T) {
		homun.CheckDiff(t, homun.DiffSpec[unaryF32Input, []float32]{
			Gen: genUnaryF32Input(true, false),
			Reference: func(in unaryF32Input) ([]float32, error) {
				scaleRef(in.dst(), in.gain)
				return in.dstBuf, nil
			},
			Candidate: func(in unaryF32Input) ([]float32, error) {
				Scale(in.dst(), in.gain)
				return in.dstBuf, nil
			},
			Equal:      sliceExactMatch,
			FormatDiff: formatFloat32SliceDiff,
		}, homun.WithChecks(300))
	})

	t.Run("Clamp", func(t *testing.T) {
		homun.CheckDiff(t, homun.DiffSpec[unaryF32Input, []float32]{
			Gen: genUnaryF32Input(false, true),
			Reference: func(in unaryF32Input) ([]float32, error) {
				clampRef(in.dst())
				return in.dstBuf, nil
			},
			Candidate: func(in unaryF32Input) ([]float32, error) {
				Clamp(in.dst())
				return in.dstBuf, nil
			},
			Equal:      sliceExactMatch,
			FormatDiff: formatFloat32SliceDiff,
		}, homun.WithChecks(300))
	})

	t.Run("ScaleClamp", func(t *testing.T) {
		homun.CheckDiff(t, homun.DiffSpec[unaryF32Input, []float32]{
			Gen: genUnaryF32Input(true, true),
			Reference: func(in unaryF32Input) ([]float32, error) {
				scaleClampRef(in.dst(), in.gain)
				return in.dstBuf, nil
			},
			Candidate: func(in unaryF32Input) ([]float32, error) {
				ScaleClamp(in.dst(), in.gain)
				return in.dstBuf, nil
			},
			Equal:      sliceExactMatch,
			FormatDiff: formatFloat32SliceDiff,
		}, homun.WithChecks(300))
	})
}

type monoStatsOut struct {
	minV, maxV float32
	sumSq      float64
	valid      bool
}

type stereoStatsOut struct {
	min0, max0, min1, max1 float32
	sumSq0, sumSq1         float64
	valid0, valid1         bool
}

func sumSqClose(got, want float64) bool {
	if math.IsNaN(got) || math.IsNaN(want) {
		return false
	}
	if math.IsInf(want, 1) {
		return math.IsInf(got, 1)
	}
	if want == 0 {
		return got == 0
	}
	return math.Abs(got-want) <= 1e-11*want+math.SmallestNonzeroFloat64
}

func monoStatsEqual(ref, cand monoStatsOut) bool {
	if ref.valid != cand.valid {
		return false
	}
	if !ref.valid {
		return cand.minV == 0 && cand.maxV == 0 && cand.sumSq == 0
	}
	if math.IsNaN(float64(cand.minV)) || math.IsNaN(float64(cand.maxV)) {
		return false
	}
	return ref.minV == cand.minV && ref.maxV == cand.maxV && sumSqClose(cand.sumSq, ref.sumSq)
}

func stereoStatsEqual(ref, cand stereoStatsOut) bool {
	c0 := monoStatsEqual(
		monoStatsOut{ref.min0, ref.max0, ref.sumSq0, ref.valid0},
		monoStatsOut{cand.min0, cand.max0, cand.sumSq0, cand.valid0},
	)
	c1 := monoStatsEqual(
		monoStatsOut{ref.min1, ref.max1, ref.sumSq1, ref.valid1},
		monoStatsOut{cand.min1, cand.max1, cand.sumSq1, cand.valid1},
	)
	return c0 && c1
}

func fillStatsSlice(rng *rand.Rand, s []float32, mode, singleIdx int) {
	nanV := float32(math.NaN())
	posInf := float32(math.Inf(1))
	negInf := float32(math.Inf(-1))
	negZero := float32(math.Copysign(0, -1))
	switch mode {
	case 0: // mixed finite [-1, 1] and wide [-1e6, 1e6]
		scale := 1.0
		if rng.IntN(2) == 0 {
			scale = 1e6
		}
		for i := range s {
			s[i] = float32((rng.Float64()*2 - 1) * scale)
		}
	case 1: // all-NaN
		for i := range s {
			s[i] = nanV
		}
	case 2: // single-NaN at arbitrary index
		for i := range s {
			s[i] = float32(rng.Float64()*2 - 1)
		}
		if len(s) > 0 {
			s[singleIdx%len(s)] = nanV
		}
	case 3: // scattered NaNs (~25%)
		for i := range s {
			if rng.IntN(4) == 0 {
				s[i] = nanV
			} else {
				s[i] = float32(rng.Float64()*2 - 1)
			}
		}
	case 4: // +/-Inf mixed with finite and occasional NaN
		for i := range s {
			switch rng.IntN(8) {
			case 0:
				s[i] = posInf
			case 1:
				s[i] = negInf
			case 2:
				s[i] = nanV
			default:
				s[i] = float32(rng.Float64()*2 - 1)
			}
		}
		if len(s) > 0 {
			if rng.IntN(2) == 0 {
				s[singleIdx%len(s)] = posInf
			} else {
				s[singleIdx%len(s)] = negInf
			}
		}
	case 5: // all zero (+0.0 and -0.0)
		for i := range s {
			if rng.IntN(2) == 0 {
				s[i] = 0
			} else {
				s[i] = negZero
			}
		}
	case 6: // strictly negative only
		for i := range s {
			s[i] = -float32(1e-6 + rng.Float64()*100)
		}
	case 7: // strictly positive only
		for i := range s {
			s[i] = float32(1e-6 + rng.Float64()*100)
		}
	case 8: // stereo half-NaN (one channel all-NaN, the other finite)
		chNaN := singleIdx & 1
		for i := range s {
			if i&1 == chNaN {
				s[i] = nanV
			} else {
				s[i] = float32(rng.Float64()*2 - 1)
			}
		}
	default: // extreme finite values & subnormals
		edges := []float32{
			math.MaxFloat32, -math.MaxFloat32,
			math.SmallestNonzeroFloat32, -math.SmallestNonzeroFloat32,
			1e30, -1e30, 1e-30, -1e-30,
		}
		for i := range s {
			if rng.IntN(4) == 0 {
				s[i] = edges[rng.IntN(len(edges))]
			} else {
				s[i] = float32((rng.Float64()*2 - 1) * 1e20)
			}
		}
	}
}

func TestHomunSIMDStatsDifferential(t *testing.T) {
	t.Run("edges", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(0x1122334455667788, 0x8877665544332211))
		for _, n := range simdEdgeLens {
			for off := range 4 {
				for mode := range 10 {
					idx := 0
					if n > 0 {
						idx = (n - 1)
					}
					s := makeReadGuardedF32(n, off, func(sl []float32) {
						fillStatsSlice(rng, sl, mode, idx)
					})
					gMin, gMax, gSq, gValid := StatsMono(s)
					wMin, wMax, wSq, wValid := statsMonoRef(s)
					if !monoStatsEqual(monoStatsOut{wMin, wMax, wSq, wValid}, monoStatsOut{gMin, gMax, gSq, gValid}) {
						t.Fatalf("StatsMono(n=%d, off=%d, mode=%d): got=(%g,%g,%g,%v) want=(%g,%g,%g,%v)",
							n, off, mode, gMin, gMax, gSq, gValid, wMin, wMax, wSq, wValid)
					}

					gMin0, gMax0, gMin1, gMax1, gSq0, gSq1, gV0, gV1 := StatsStereo(s)
					wMin0, wMax0, wMin1, wMax1, wSq0, wSq1, wV0, wV1 := statsStereoRef(s)
					if !stereoStatsEqual(
						stereoStatsOut{wMin0, wMax0, wMin1, wMax1, wSq0, wSq1, wV0, wV1},
						stereoStatsOut{gMin0, gMax0, gMin1, gMax1, gSq0, gSq1, gV0, gV1},
					) {
						t.Fatalf("StatsStereo(n=%d, off=%d, mode=%d): got=(%g,%g,%g,%v | %g,%g,%g,%v) want=(%g,%g,%g,%v | %g,%g,%g,%v)",
							n, off, mode,
							gMin0, gMax0, gSq0, gV0, gMin1, gMax1, gSq1, gV1,
							wMin0, wMax0, wSq0, wV0, wMin1, wMax1, wSq1, wV1)
					}
				}
			}
		}
		// Single-element special cases (+Inf, -Inf, NaN, -0.0, +0.0, negative, positive).
		singles := []float32{
			float32(math.NaN()), float32(math.Inf(1)), float32(math.Inf(-1)),
			0, float32(math.Copysign(0, -1)), -0.25, 0.25,
		}
		for _, v := range singles {
			for pos := range 17 {
				s := makeReadGuardedF32(17, pos&3, func(sl []float32) {
					for i := range sl {
						sl[i] = float32(math.NaN())
					}
					sl[pos] = v
				})
				gMin, gMax, gSq, gValid := StatsMono(s)
				wMin, wMax, wSq, wValid := statsMonoRef(s)
				if !monoStatsEqual(monoStatsOut{wMin, wMax, wSq, wValid}, monoStatsOut{gMin, gMax, gSq, gValid}) {
					t.Fatalf("StatsMono single(v=%g pos=%d): got=(%g,%g,%g,%v) want=(%g,%g,%g,%v)",
						v, pos, gMin, gMax, gSq, gValid, wMin, wMax, wSq, wValid)
				}
				gMin0, gMax0, gMin1, gMax1, gSq0, gSq1, gV0, gV1 := StatsStereo(s)
				wMin0, wMax0, wMin1, wMax1, wSq0, wSq1, wV0, wV1 := statsStereoRef(s)
				if !stereoStatsEqual(
					stereoStatsOut{wMin0, wMax0, wMin1, wMax1, wSq0, wSq1, wV0, wV1},
					stereoStatsOut{gMin0, gMax0, gMin1, gMax1, gSq0, gSq1, gV0, gV1},
				) {
					t.Fatalf("StatsStereo single(v=%g pos=%d): got=(%g,%g,%g,%v | %g,%g,%g,%v) want=(%g,%g,%g,%v | %g,%g,%g,%v)",
						v, pos,
						gMin0, gMax0, gSq0, gV0, gMin1, gMax1, gSq1, gV1,
						wMin0, wMax0, wSq0, wV0, wMin1, wMax1, wSq1, wV1)
				}
			}
		}
		// Single NaN at every position 0..32 in otherwise finite data.
		for pos := range 33 {
			s := makeReadGuardedF32(33, pos&3, func(sl []float32) {
				for i := range sl {
					sl[i] = float32(i-16) * 0.05
				}
				sl[pos] = float32(math.NaN())
			})
			gMin, gMax, gSq, gValid := StatsMono(s)
			wMin, wMax, wSq, wValid := statsMonoRef(s)
			if !monoStatsEqual(monoStatsOut{wMin, wMax, wSq, wValid}, monoStatsOut{gMin, gMax, gSq, gValid}) {
				t.Fatalf("StatsMono single-NaN(pos=%d): got=(%g,%g,%g,%v) want=(%g,%g,%g,%v)",
					pos, gMin, gMax, gSq, gValid, wMin, wMax, wSq, wValid)
			}
			gMin0, gMax0, gMin1, gMax1, gSq0, gSq1, gV0, gV1 := StatsStereo(s)
			wMin0, wMax0, wMin1, wMax1, wSq0, wSq1, wV0, wV1 := statsStereoRef(s)
			if !stereoStatsEqual(
				stereoStatsOut{wMin0, wMax0, wMin1, wMax1, wSq0, wSq1, wV0, wV1},
				stereoStatsOut{gMin0, gMax0, gMin1, gMax1, gSq0, gSq1, gV0, gV1},
			) {
				t.Fatalf("StatsStereo single-NaN(pos=%d): got=(%g,%g,%g,%v | %g,%g,%g,%v) want=(%g,%g,%g,%v | %g,%g,%g,%v)",
					pos,
					gMin0, gMax0, gSq0, gV0, gMin1, gMax1, gSq1, gV1,
					wMin0, wMax0, wSq0, wV0, wMin1, wMax1, wSq1, wV1)
			}
		}
	})

	t.Run("homun", func(t *testing.T) {
		homun.Check(t, func(t *homun.T) {
			n := t.Draw("n", simdLenGen())
			off := t.Draw("off", gen.IntRange(0, 3))
			mode := t.Draw("mode", gen.IntRange(0, 9))
			singleIdx := t.Draw("idx", gen.IntRange(0, max(0, n-1)))
			s1 := t.Draw("s1", gen.Uint64())
			s2 := t.Draw("s2", gen.Uint64())

			t.CoverOneOf("mode", 3, mode, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
			t.CoverBool("odd_len", 20, 20, n&1 == 1)
			t.CoverBool("unaligned", 40, 10, off > 0)

			rng := rand.New(rand.NewPCG(s1, s2))
			s := makeReadGuardedF32(n, off, func(sl []float32) {
				fillStatsSlice(rng, sl, mode, singleIdx)
			})

			gMin, gMax, gSq, gValid := StatsMono(s)
			wMin, wMax, wSq, wValid := statsMonoRef(s)
			t.Always("statsMono_match",
				monoStatsEqual(monoStatsOut{wMin, wMax, wSq, wValid}, monoStatsOut{gMin, gMax, gSq, gValid}),
				"n=%d mode=%d got=(%g,%g,%g,%v) want=(%g,%g,%g,%v)",
				n, mode, gMin, gMax, gSq, gValid, wMin, wMax, wSq, wValid)

			gMin0, gMax0, gMin1, gMax1, gSq0, gSq1, gV0, gV1 := StatsStereo(s)
			wMin0, wMax0, wMin1, wMax1, wSq0, wSq1, wV0, wV1 := statsStereoRef(s)
			t.Always("statsStereo_match",
				stereoStatsEqual(
					stereoStatsOut{wMin0, wMax0, wMin1, wMax1, wSq0, wSq1, wV0, wV1},
					stereoStatsOut{gMin0, gMax0, gMin1, gMax1, gSq0, gSq1, gV0, gV1},
				),
				"n=%d mode=%d got=(%g,%g,%g,%v | %g,%g,%g,%v) want=(%g,%g,%g,%v | %g,%g,%g,%v)",
				n, mode,
				gMin0, gMax0, gSq0, gV0, gMin1, gMax1, gSq1, gV1,
				wMin0, wMax0, wSq0, wV0, wMin1, wMax1, wSq1, wV1)
		}, homun.WithChecks(500), homun.WithStrictCoverage())
	})
}

type pcm16DecodeIn struct {
	dstBuf []float32
	dstOff int
	dstLen int
	src    []byte
}

func (in pcm16DecodeIn) Clone() pcm16DecodeIn {
	in.dstBuf = slices.Clone(in.dstBuf)
	in.src = slices.Clone(in.src)
	return in
}

func (in pcm16DecodeIn) dst() []float32 { return in.dstBuf[in.dstOff : in.dstOff+in.dstLen] }

type pcm16EncodeIn struct {
	dstBuf []byte
	dstOff int
	dstLen int
	src    []float32
}

func (in pcm16EncodeIn) Clone() pcm16EncodeIn {
	in.dstBuf = slices.Clone(in.dstBuf)
	in.src = slices.Clone(in.src)
	return in
}

func (in pcm16EncodeIn) dst() []byte { return in.dstBuf[in.dstOff : in.dstOff+in.dstLen] }

func sliceBitExactF32(ref, cand []float32) bool {
	if len(ref) != len(cand) {
		return false
	}
	for i := range ref {
		if math.Float32bits(ref[i]) != math.Float32bits(cand[i]) {
			return false
		}
	}
	return true
}

func formatBitDiffF32(ref, cand []float32) string {
	if len(ref) != len(cand) {
		return fmt.Sprintf("len mismatch: ref=%d cand=%d", len(ref), len(cand))
	}
	for i := range ref {
		if math.Float32bits(ref[i]) != math.Float32bits(cand[i]) {
			return fmt.Sprintf("first bit mismatch at idx %d: ref=%g (0x%08x) cand=%g (0x%08x)",
				i, ref[i], math.Float32bits(ref[i]), cand[i], math.Float32bits(cand[i]))
		}
	}
	return ""
}

func formatByteDiff(ref, cand []byte) string {
	if len(ref) != len(cand) {
		return fmt.Sprintf("len mismatch: ref=%d cand=%d", len(ref), len(cand))
	}
	for i := range ref {
		if ref[i] != cand[i] {
			return fmt.Sprintf("first byte mismatch at idx %d: ref=0x%02x cand=0x%02x", i, ref[i], cand[i])
		}
	}
	return ""
}

func pcm16CriticalFloats() []float32 {
	const scale = 32768.0
	return []float32{
		// NaN variants
		math.Float32frombits(0x7fc00000),
		math.Float32frombits(0x7fc00001),
		math.Float32frombits(0xffc00000),
		math.Float32frombits(0x7f800001),
		math.Float32frombits(0xffffffff),
		// Infinities and signed zeros
		float32(math.Inf(1)),
		float32(math.Inf(-1)),
		0,
		float32(math.Copysign(0, -1)),
		// Full-scale and immediate neighbors
		-1.0, 1.0,
		math.Nextafter32(-1.0, -2.0),
		math.Nextafter32(-1.0, 0.0),
		math.Nextafter32(1.0, 0.0),
		math.Nextafter32(1.0, 2.0),
		// Exact round-to-even half-way ties and neighbors
		0.5 / scale,
		math.Nextafter32(0.5/scale, 0),
		math.Nextafter32(0.5/scale, 1),
		1.5 / scale,
		math.Nextafter32(1.5/scale, 0),
		math.Nextafter32(1.5/scale, 1),
		2.5 / scale,
		3.5 / scale,
		4.5 / scale,
		-0.5 / scale,
		math.Nextafter32(-0.5/scale, 0),
		math.Nextafter32(-0.5/scale, -1),
		-1.5 / scale,
		math.Nextafter32(-1.5/scale, 0),
		math.Nextafter32(-1.5/scale, -1),
		-2.5 / scale,
		-3.5 / scale,
		-4.5 / scale,
		32766.5 / scale,
		32767.0 / scale,
		math.Nextafter32(32767.0/scale, 1),
		32767.5 / scale,
		math.Nextafter32(32767.5/scale, 0),
		math.Nextafter32(32767.5/scale, 1),
		-32767.5 / scale,
		math.Nextafter32(-32767.5/scale, 0),
		math.Nextafter32(-32767.5/scale, -1),
		-32768.0 / scale,
		-32768.5 / scale,
		// Subnormals
		math.SmallestNonzeroFloat32,
		-math.SmallestNonzeroFloat32,
		1e-40, -1e-40, 1e-38, -1e-38,
		// Large values (including float32->int32 overflow boundaries)
		1.5, -1.5, 2.0, -2.0, 100.0, -100.0,
		65536.0, -65536.0, 1e6, -1e6, 1e20, -1e20,
		float32(1 << 30), -float32(1 << 30),
		float32(1 << 31), -float32(1 << 31),
		math.MaxFloat32, -math.MaxFloat32,
	}
}

func TestHomunSIMDPCM16Differential(t *testing.T) {
	t.Run("PCM16ToFloat32_exhaustive_all_int16", func(t *testing.T) {
		const total = 1 << 16
		raw := make([]byte, total*2)
		for i := range total {
			v := int16(i - 32768)
			binary.LittleEndian.PutUint16(raw[2*i:], uint16(v))
		}
		want := make([]float32, total)
		pcm16ToFloat32Ref(want, raw)

		for dstOff := range 4 {
			for srcOff := range 8 {
				dstBuf, dStart := makeWriteGuardedF32(total, dstOff, func([]float32) {})
				src := makeReadGuardedBytes(len(raw), srcOff, func(b []byte) { copy(b, raw) })
				PCM16ToFloat32(dstBuf[dStart:dStart+total], src)
				for i := range dStart {
					if math.Float32bits(dstBuf[i]) != simdWriteGuard {
						t.Fatalf("PCM16ToFloat32 corrupted prefix guard at %d (dstOff=%d srcOff=%d)", i, dstOff, srcOff)
					}
				}
				for i := dStart + total; i < len(dstBuf); i++ {
					if math.Float32bits(dstBuf[i]) != simdWriteGuard {
						t.Fatalf("PCM16ToFloat32 corrupted suffix guard at %d (dstOff=%d srcOff=%d)", i, dstOff, srcOff)
					}
				}
				got := dstBuf[dStart : dStart+total]
				if !sliceBitExactF32(want, got) {
					t.Fatalf("PCM16ToFloat32 exhaustive mismatch (dstOff=%d srcOff=%d): %s", dstOff, srcOff, formatBitDiffF32(want, got))
				}
			}
		}
	})

	t.Run("PCM16ToFloat32_homun", func(t *testing.T) {
		inGen := homun.Custom(func(s *homun.Source) pcm16DecodeIn {
			n := s.Draw(simdLenGen())
			extraDst := 0
			extraSrcBytes := 0
			if s.Draw(gen.BoolP(0.2)) {
				extraDst = s.Draw(gen.IntRange(1, 17))
			} else if s.Draw(gen.BoolP(0.2)) {
				extraSrcBytes = s.Draw(gen.IntRange(1, 19)) // includes odd trailing byte
			}
			dstOff := s.Draw(gen.IntRange(0, 3))
			srcOff := s.Draw(gen.IntRange(0, 7))
			s1 := s.Draw(gen.Uint64())
			s2 := s.Draw(gen.Uint64())
			rng := rand.New(rand.NewPCG(s1, s2))

			dstLen := n + extraDst
			dstBuf, dStart := makeWriteGuardedF32(dstLen, dstOff, func([]float32) {})
			srcLen := 2*n + extraSrcBytes
			edges := []int16{-32768, -32767, -2, -1, 0, 1, 2, 32766, 32767}
			src := makeReadGuardedBytes(srcLen, srcOff, func(b []byte) {
				for i := 0; i+1 < len(b); i += 2 {
					var v int16
					if rng.IntN(4) == 0 {
						v = edges[rng.IntN(len(edges))]
					} else {
						v = int16(rng.Uint32())
					}
					binary.LittleEndian.PutUint16(b[i:], uint16(v))
				}
				if len(b)&1 == 1 {
					b[len(b)-1] = byte(rng.Uint32())
				}
			})
			return pcm16DecodeIn{dstBuf: dstBuf, dstOff: dStart, dstLen: dstLen, src: src}
		})

		homun.CheckDiff(t, homun.DiffSpec[pcm16DecodeIn, []float32]{
			Gen: inGen,
			Reference: func(in pcm16DecodeIn) ([]float32, error) {
				pcm16ToFloat32Ref(in.dst(), in.src)
				return in.dstBuf, nil
			},
			Candidate: func(in pcm16DecodeIn) ([]float32, error) {
				PCM16ToFloat32(in.dst(), in.src)
				return in.dstBuf, nil
			},
			Equal:      sliceBitExactF32,
			FormatDiff: formatBitDiffF32,
		}, homun.WithChecks(400))
	})

	t.Run("Float32ToPCM16_critical_and_ties", func(t *testing.T) {
		crit := pcm16CriticalFloats()
		wantCrit := make([]byte, len(crit)*2)
		float32ToPCM16Ref(wantCrit, crit)

		// All critical values together at every unaligned offset pair.
		for dstOff := range 8 {
			for srcOff := range 4 {
				dstBuf, dStart := makeWriteGuardedBytes(len(crit)*2, dstOff)
				src := makeReadGuardedF32(len(crit), srcOff, func(s []float32) { copy(s, crit) })
				Float32ToPCM16(dstBuf[dStart:dStart+len(crit)*2], src)
				for i := range dStart {
					if dstBuf[i] != simdByteGuard {
						t.Fatalf("Float32ToPCM16 corrupted prefix guard byte %d", i)
					}
				}
				for i := dStart + len(crit)*2; i < len(dstBuf); i++ {
					if dstBuf[i] != simdByteGuard {
						t.Fatalf("Float32ToPCM16 corrupted suffix guard byte %d", i)
					}
				}
				got := dstBuf[dStart : dStart+len(crit)*2]
				if !bytes.Equal(got, wantCrit) {
					t.Fatalf("Float32ToPCM16 critical mismatch (dstOff=%d srcOff=%d): %s", dstOff, srcOff, formatByteDiff(wantCrit, got))
				}
			}
		}

		// Every critical value placed at every lane position 0..16 in lengths 1..33.
		for _, v := range crit {
			for n := 1; n <= 33; n++ {
				pos := n - 1
				if n > 16 {
					pos = n - 17
				}
				src := makeReadGuardedF32(n, n&3, func(s []float32) {
					for i := range s {
						s[i] = 0.25
					}
					s[pos] = v
				})
				want := make([]byte, n*2)
				got := make([]byte, n*2)
				float32ToPCM16Ref(want, src)
				Float32ToPCM16(got, src)
				if !bytes.Equal(got, want) {
					t.Fatalf("Float32ToPCM16(v=%g 0x%08x, n=%d, pos=%d): got=%x want=%x",
						v, math.Float32bits(v), n, pos, got[2*pos:2*pos+2], want[2*pos:2*pos+2])
				}
			}
		}

		// Exhaustive check across all 65,536 exact PCM16 values and all 65,536 half-way ties.
		const total = 1 << 16
		exactVals := make([]float32, total)
		tieVals := make([]float32, total)
		for i := range total {
			k := float64(i - 32768)
			exactVals[i] = float32(k / 32768.0)
			tieVals[i] = float32((k + 0.5) / 32768.0)
		}
		for _, tc := range []struct {
			name string
			src  []float32
		}{
			{"all_65536_exact", exactVals},
			{"all_65536_half_ties", tieVals},
		} {
			want := make([]byte, total*2)
			got := make([]byte, total*2)
			float32ToPCM16Ref(want, tc.src)
			Float32ToPCM16(got, tc.src)
			if !bytes.Equal(got, want) {
				t.Fatalf("Float32ToPCM16(%s): %s", tc.name, formatByteDiff(want, got))
			}
		}

		// Deterministic sweep across all edge lengths for both PCM16ToFloat32 and Float32ToPCM16.
		rng := rand.New(rand.NewPCG(0xdeadbeefcafebabe, 0x0123456789abcdef))
		for _, n := range simdEdgeLens {
			for off := range 4 {
				srcBytes := makeReadGuardedBytes(n*2, off, func(b []byte) {
					for i := range b {
						b[i] = byte(rng.Uint32())
					}
				})
				refF, fStart := makeWriteGuardedF32(n, off, func([]float32) {})
				candF := slices.Clone(refF)
				pcm16ToFloat32Ref(refF[fStart:fStart+n], srcBytes)
				PCM16ToFloat32(candF[fStart:fStart+n], srcBytes)
				if !sliceBitExactF32(refF, candF) {
					t.Fatalf("PCM16ToFloat32 edge(n=%d off=%d): %s", n, off, formatBitDiffF32(refF, candF))
				}

				srcF := makeReadGuardedF32(n, off, func(sl []float32) {
					for i := range sl {
						sl[i] = crit[rng.IntN(len(crit))]
					}
				})
				refB, bStart := makeWriteGuardedBytes(n*2, off)
				candB := slices.Clone(refB)
				float32ToPCM16Ref(refB[bStart:bStart+n*2], srcF)
				Float32ToPCM16(candB[bStart:bStart+n*2], srcF)
				if !bytes.Equal(refB, candB) {
					t.Fatalf("Float32ToPCM16 edge(n=%d off=%d): %s", n, off, formatByteDiff(refB, candB))
				}
			}
		}
	})

	t.Run("Float32ToPCM16_homun", func(t *testing.T) {
		crit := pcm16CriticalFloats()
		inGen := homun.Custom(func(s *homun.Source) pcm16EncodeIn {
			n := s.Draw(simdLenGen())
			extraDstBytes := 0
			extraSrc := 0
			if s.Draw(gen.BoolP(0.25)) {
				extraDstBytes = s.Draw(gen.IntRange(1, 33)) // mirrors wav.Writer passing larger dst + odd byte len
			} else if s.Draw(gen.BoolP(0.2)) {
				extraSrc = s.Draw(gen.IntRange(1, 17))
			}
			dstOff := s.Draw(gen.IntRange(0, 7))
			srcOff := s.Draw(gen.IntRange(0, 3))
			s1 := s.Draw(gen.Uint64())
			s2 := s.Draw(gen.Uint64())
			rng := rand.New(rand.NewPCG(s1, s2))

			dstLen := 2*n + extraDstBytes
			dstBuf, dStart := makeWriteGuardedBytes(dstLen, dstOff)
			srcLen := n + extraSrc
			src := makeReadGuardedF32(srcLen, srcOff, func(sl []float32) {
				for i := range sl {
					switch r := rng.IntN(16); {
					case r < 3:
						sl[i] = crit[rng.IntN(len(crit))]
					case r < 11:
						sl[i] = float32(rng.Float64()*2.4 - 1.2)
					case r < 14:
						// Random half-way tie
						k := float64(rng.IntN(65537) - 32768)
						sl[i] = float32((k + 0.5) / 32768.0)
					default:
						sl[i] = float32((rng.Float64()*2 - 1) * 1e10)
					}
				}
			})
			return pcm16EncodeIn{dstBuf: dstBuf, dstOff: dStart, dstLen: dstLen, src: src}
		})

		homun.CheckDiff(t, homun.DiffSpec[pcm16EncodeIn, []byte]{
			Gen: inGen,
			Reference: func(in pcm16EncodeIn) ([]byte, error) {
				float32ToPCM16Ref(in.dst(), in.src)
				return in.dstBuf, nil
			},
			Candidate: func(in pcm16EncodeIn) ([]byte, error) {
				Float32ToPCM16(in.dst(), in.src)
				return in.dstBuf, nil
			},
			Equal:      bytes.Equal,
			FormatDiff: formatByteDiff,
		}, homun.WithChecks(400))
	})
}

var (
	benchSinkF32 float32
	benchSinkF64 float64
)

func BenchmarkSIMDKernels(b *testing.B) {
	const (
		taps = 64
		nBuf = 960 // 480 stereo frames (one mixer chunk)
	)
	rng := rand.New(rand.NewPCG(42, 99))

	h := make([]float32, taps)
	k := make([]float32, taps)
	x0 := make([]float32, taps)
	x1 := make([]float32, taps)
	for i := range taps {
		h[i] = float32(rng.Float64()*2 - 1)
		k[i] = float32(rng.Float64()*2 - 1)
		x0[i] = float32(rng.Float64()*2 - 1)
		x1[i] = float32(rng.Float64()*2 - 1)
	}

	b.Run("dot/simd", func(b *testing.B) {
		var s float32
		for b.Loop() {
			s += dot(h, x0)
		}
		benchSinkF32 = s
	})
	b.Run("dot/ref", func(b *testing.B) {
		var s float32
		for b.Loop() {
			s += dotRef(h, x0)
		}
		benchSinkF32 = s
	})

	b.Run("dotStereo/simd", func(b *testing.B) {
		var s0, s1 float32
		for b.Loop() {
			a, c := dotStereo(h, x0, x1)
			s0 += a
			s1 += c
		}
		benchSinkF32 = s0 + s1
	})
	b.Run("dotStereo/ref", func(b *testing.B) {
		var s0, s1 float32
		for b.Loop() {
			a, c := dotStereoRef(h, x0, x1)
			s0 += a
			s1 += c
		}
		benchSinkF32 = s0 + s1
	})

	b.Run("dot2Stereo/simd", func(b *testing.B) {
		var s float32
		for b.Loop() {
			a0, b0, a1, b1 := dot2Stereo(h, k, x0, x1)
			s += a0 + b0 + a1 + b1
		}
		benchSinkF32 = s
	})
	b.Run("dot2Stereo/ref", func(b *testing.B) {
		var s float32
		for b.Loop() {
			a0, b0, a1, b1 := dot2StereoRef(h, k, x0, x1)
			s += a0 + b0 + a1 + b1
		}
		benchSinkF32 = s
	})

	srcSmall := make([]float32, nBuf)
	dstMix := make([]float32, nBuf)
	for i := range nBuf {
		// Small magnitude so repeated accumulation stays finite and normal.
		srcSmall[i] = float32((rng.Float64()*2 - 1) * 1e-6)
		dstMix[i] = float32(rng.Float64()*0.5 - 0.25)
	}
	b.Run("MixAddScale/simd", func(b *testing.B) {
		for b.Loop() {
			MixAddScale(dstMix, srcSmall, 0.75)
		}
		benchSinkF32 = dstMix[0]
	})
	b.Run("MixAddScale/ref", func(b *testing.B) {
		for b.Loop() {
			mixAddScaleRef(dstMix, srcSmall, 0.75)
		}
		benchSinkF32 = dstMix[0]
	})

	dstClamp := make([]float32, nBuf)
	for i := range nBuf {
		if i&1 == 0 {
			dstClamp[i] = 0.8
		} else {
			dstClamp[i] = -0.8
		}
	}
	b.Run("ScaleClamp/simd", func(b *testing.B) {
		for b.Loop() {
			// Gain > 1 clamps cleanly to +-1 without decaying to subnormals.
			ScaleClamp(dstClamp, 1.25)
		}
		benchSinkF32 = dstClamp[0]
	})
	b.Run("ScaleClamp/ref", func(b *testing.B) {
		for b.Loop() {
			scaleClampRef(dstClamp, 1.25)
		}
		benchSinkF32 = dstClamp[0]
	})

	stereoSamples := make([]float32, nBuf)
	for i := range nBuf {
		stereoSamples[i] = float32(rng.Float64()*2 - 1)
	}
	b.Run("StatsStereo/simd", func(b *testing.B) {
		var acc float64
		for b.Loop() {
			_, _, _, _, s0, s1, _, _ := StatsStereo(stereoSamples)
			acc += s0 + s1
		}
		benchSinkF64 = acc
	})
	b.Run("StatsStereo/ref", func(b *testing.B) {
		var acc float64
		for b.Loop() {
			_, _, _, _, s0, s1, _, _ := statsStereoRef(stereoSamples)
			acc += s0 + s1
		}
		benchSinkF64 = acc
	})

	pcmBytes := make([]byte, nBuf*2)
	for i := range nBuf {
		binary.LittleEndian.PutUint16(pcmBytes[2*i:], uint16(int16(rng.IntN(65536)-32768)))
	}
	pcmDst := make([]float32, nBuf)
	b.Run("PCM16ToFloat32/simd", func(b *testing.B) {
		for b.Loop() {
			PCM16ToFloat32(pcmDst, pcmBytes)
		}
		benchSinkF32 = pcmDst[0]
	})
	b.Run("PCM16ToFloat32/ref", func(b *testing.B) {
		for b.Loop() {
			pcm16ToFloat32Ref(pcmDst, pcmBytes)
		}
		benchSinkF32 = pcmDst[0]
	})

	pcmOut := make([]byte, nBuf*2)
	b.Run("Float32ToPCM16/simd", func(b *testing.B) {
		for b.Loop() {
			Float32ToPCM16(pcmOut, stereoSamples)
		}
		benchSinkF32 = float32(pcmOut[0])
	})
	b.Run("Float32ToPCM16/ref", func(b *testing.B) {
		for b.Loop() {
			float32ToPCM16Ref(pcmOut, stereoSamples)
		}
		benchSinkF32 = float32(pcmOut[0])
	})
}
