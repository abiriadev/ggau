package voice

import (
	"math"
	"testing"
)

func wave(n int, hz float64) []float32 {
	x := make([]float32, n, n+maxLag)
	for i := range x {
		p := 2 * math.Pi * hz * float64(i) / sampleRate
		x[i] = float32(0.3*math.Sin(p) + 0.1*math.Sin(3*p))
	}
	return x
}

func TestStretchKeepsTheWaveform(t *testing.T) {
	for _, hz := range []float64{80, 120, 250, 390} {
		period := sampleRate / hz
		for _, longer := range []bool{false, true} {
			x := wave(frameSize, hz)
			lag, match := similar(x, maxLag, 1)
			if match < 0.98 {
				t.Fatalf("%v Hz: match %.3f at %d", hz, match, lag)
			}
			if n := float64(lag) / period; math.Abs(n-math.Round(n))*period > 2 {
				t.Errorf("%v Hz: lag %d is %.2f periods", hz, lag, n)
			}
			if longer {
				x = lengthen(x, lag, 1)
			} else {
				x = shorten(x, lag, 1)
			}
			want := frameSize - lag
			if longer {
				want = frameSize + lag
			}
			if len(x) != want {
				t.Fatalf("length %d, want %d", len(x), want)
			}
			var worst float64
			for i, v := range wave(len(x), hz) {
				worst = max(worst, math.Abs(float64(x[i]-v)))
			}
			if worst > 0.05 {
				t.Errorf("%v Hz, longer %v: off by %.3f", hz, longer, worst)
			}
		}
	}
}

func TestSilenceDetection(t *testing.T) {
	var s silence
	loud := wave(frameSize, 200)
	quiet := make([]float32, frameSize)
	for i := range quiet {
		quiet[i] = loud[i] * 0.01 // room noise, at -53 dBFS
	}
	for i := range 200 {
		if s.check(loud) {
			t.Fatal("speech taken for silence")
		}
		if i%20 > 15 && !s.check(quiet) && i > 20 {
			t.Fatal("noise between words taken for speech")
		}
	}
}
