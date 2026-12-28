package peaks

import (
	"bytes"
	"errors"
	"math"
	"slices"
	"sync"
	"testing"

	"github.com/ggstaxx/ggau"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

// bruteRead computes Peaks.Read directly from level[0] without pyramid shortcuts
// or bit-shift fast paths, serving as a differential oracle.
func bruteRead(p *Peaks, dst []Peak, channel int, from, to int64) {
	clear(dst)
	frames := p.Frames()
	ch := p.Format().Channels
	if channel < Mix || channel >= ch || to <= from || frames == 0 || len(dst) == 0 {
		return
	}
	first, last := channel, channel
	if channel == Mix {
		first, last = 0, ch-1
	}
	res := int64(p.Resolution())
	count := (frames + res - 1) / res
	width := float64(to) - float64(from)
	edge := func(i int) float64 { return float64(from) + width*float64(i)/float64(len(dst)) }
	for i := range dst {
		a, b := edge(i), edge(i+1)
		if b <= 0 || a >= float64(frames) {
			continue
		}
		lo := int64(max(0, a)) / res
		hi := int64(min(b, float64(frames))) / res
		if b >= float64(frames) {
			hi = count
		}
		hi = min(max(hi, lo+1), count)
		var t total
		for c := first; c <= last; c++ {
			for k := lo; k < hi; k++ {
				w := min(res, frames-k*res)
				t.add(p.level[0].at(k, ch, c), float64(w))
			}
		}
		if t.weight > 0 {
			dst[i] = Peak{
				Min: float32(t.min) / math.MaxInt16,
				Max: float32(t.max) / math.MaxInt16,
				RMS: float32(math.Sqrt(t.power/t.weight) / math.MaxUint16),
			}
		}
	}
}

func TestHomunPeaksReadDifferential(t *testing.T) {
	resGen := gen.OneOfGen(
		gen.OneOf(1, 2, 3, 4, 5, 7, 13, 16, 64, 511, 512, 513),
		gen.IntRange(1, 1024),
	)
	sampleGen := gen.Float32(gen.WithSpecialFloats())

	homun.Check(t, func(t *homun.T) {
		res := t.Draw("res", resGen)
		ch := t.Draw("ch", gen.IntRange(1, 2))
		rate := t.Draw("rate", gen.OneOf(8000, 44100, 48000))
		nBlocks := t.Draw("nBlocks", gen.IntRange(0, 12))
		doClose := t.Draw("close", gen.Bool())

		p := New(Config{Resolution: res})
		if err := p.Start(ggau.Format{SampleRate: rate, Channels: ch}); err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		for i := range nBlocks {
			gap := int64(0)
			if t.Draw("hasGap", gen.BoolP(0.25)) {
				gap = int64(t.Draw("gap", gen.IntRange(0, res*6+3)))
			}
			nSamp := t.Draw("nSamp", gen.IntRangeEdges(0, res*6*ch+3, 0, 1, ch, res*ch, (res*4+1)*ch))
			samples := make([]float32, nSamp)
			mode := t.Draw("mode", gen.IntRange(0, 3))
			switch mode {
			case 0: // smooth bounded audio
				for j := range samples {
					samples[j] = float32(math.Sin(float64(i*100+j)*0.31)) * 0.9
				}
			case 1: // sharp impulses + out-of-range
				for j := range samples {
					if j%7 == 0 {
						samples[j] = 1.5
					} else if j%11 == 0 {
						samples[j] = -2.0
					}
				}
			case 2: // includes special floats (NaN, ±Inf, -0)
				for j := range min(len(samples), 16) {
					samples[j] = t.Draw("sf", sampleGen)
				}
			case 3: // silence
			}
			if err := p.WriteBlock(ggau.Block{Samples: samples, Gap: gap}); err != nil {
				t.Fatalf("WriteBlock: %v", err)
			}
		}
		if doClose {
			if err := p.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		}

		frames := p.Frames()
		t.CoverBool("closed", 25, 25, doClose)
		t.CoverBool("stereo", 25, 25, ch == 2)
		t.CoverBool("partial_tail", 10, 10, frames%int64(res) != 0)

		// Query several ranges and channels against the brute-force oracle.
		for range 4 {
			cols := t.Draw("cols", gen.IntRangeEdges(0, 128, 0, 1, 2, 17, 64, 128))
			channel := t.Draw("channel", gen.IntRange(-2, 2))
			from := t.Draw("from", gen.IntRangeEdges(-int64(res)*2, frames+int64(res)*2, -int64(res), 0, frames/2, frames))
			to := t.Draw("to", gen.IntRangeEdges(-int64(res)*2, frames+int64(res)*3, 0, from, from+1, frames, frames+int64(res)))

			got := make([]Peak, cols)
			want := make([]Peak, cols)
			p.Read(got, channel, from, to)
			bruteRead(p, want, channel, from, to)

			for k := range got {
				g, w := got[k], want[k]
				t.Always("peak_bounds",
					g.Min >= -1 && g.Min <= 1 && g.Max >= -1 && g.Max <= 1 &&
						g.Min <= g.Max && g.RMS >= 0 && g.RMS <= 1 &&
						!math.IsNaN(float64(g.Min)) && !math.IsNaN(float64(g.Max)) && !math.IsNaN(float64(g.RMS)),
					"col %d invalid peak %+v", k, g)
				t.Always("minmax_exact", g.Min == w.Min && g.Max == w.Max,
					"col %d (ch=%d/%d res=%d frames=%d range=[%d,%d)): got %+v want %+v", k, channel, ch, res, frames, from, to, g, w)
				// Higher pyramid levels quantize RMS to uint16 (step 1/65535); allow tiny accumulated rounding.
				t.Always("rms_close", math.Abs(float64(g.RMS-w.RMS)) <= 2e-4,
					"col %d rms got=%v want=%v (diff=%v)", k, g.RMS, w.RMS, math.Abs(float64(g.RMS-w.RMS)))
			}
		}

		// Round-trip WriteTo -> Load must produce bit-identical Reads.
		var buf bytes.Buffer
		nWritten, err := p.WriteTo(&buf)
		if err != nil {
			t.Fatalf("WriteTo: %v", err)
		}
		t.Always("writeto_len", nWritten == int64(buf.Len()))
		loaded, err := Load(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		t.Always("load_meta", loaded.Format() == p.Format() && loaded.Resolution() == p.Resolution() && loaded.Frames() == p.Frames() && loaded.Complete())

		got1, got2 := make([]Peak, 64), make([]Peak, 64)
		p.Read(got1, Mix, 0, max(frames, 1))
		loaded.Read(got2, Mix, 0, max(frames, 1))
		t.Always("load_read_exact", slices.Equal(got1, got2))
	}, homun.WithChecks(200))
}

func TestHomunPeaksLoadTamper(t *testing.T) {
	// Build a valid base encoding once.
	base := New(Config{Resolution: 16})
	_ = base.Start(ggau.Format{SampleRate: 48000, Channels: 2})
	_ = base.WriteBlock(ggau.Block{Samples: noise(2*200, 42)})
	_ = base.Close()
	var validBuf bytes.Buffer
	if _, err := base.WriteTo(&validBuf); err != nil {
		t.Fatal(err)
	}
	valid := validBuf.Bytes()

	homun.Check(t, func(t *homun.T) {
		var raw []byte
		kind := t.Draw("kind", gen.IntRange(0, 3))
		t.CoverOneOf("mutation", 15, kind, 0, 1, 2, 3)
		switch kind {
		case 0:
			raw = t.Draw("flipped", gen.FlipBit(valid))
		case 1:
			raw = t.Draw("tampered", gen.TamperBytes(valid))
		case 2:
			cut := t.Draw("cut", gen.IntRange(0, len(valid)-1))
			raw = valid[:cut]
		case 3:
			raw = t.Draw("random", gen.Bytes(0, 128))
		}

		p, err := Load(bytes.NewReader(raw))
		if err != nil {
			t.Always("err_is_invalid", errors.Is(err, ErrInvalid), "unexpected err: %v", err)
			return
		}
		// If a mutation happened to preserve a valid checksum, Read must still be safe.
		dst := make([]Peak, 32)
		p.Read(dst, Mix, 0, max(p.Frames(), 1))
		for _, pk := range dst {
			t.Always("loaded_bounds", pk.Min >= -1 && pk.Min <= pk.Max && pk.Max <= 1 && pk.RMS >= 0 && pk.RMS <= 1)
		}
	}, homun.WithChecks(300))
}

func TestHomunPeaksConcurrentReadWrite(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		res := t.Draw("res", gen.OneOf(1, 2, 4, 16, 64))
		ch := t.Draw("ch", gen.IntRange(1, 2))
		nBlocks := t.Draw("nBlocks", gen.IntRange(4, 30))

		p := New(Config{Resolution: res})
		if err := p.Start(ggau.Format{SampleRate: 48000, Channels: ch}); err != nil {
			t.Fatalf("Start: %v", err)
		}

		done := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			defer close(done)
			s := noise(res*5*ch+ch, 99)
			for i := range nBlocks {
				gap := int64(0)
				if i%5 == 0 {
					gap = int64(res*3 + 1)
				}
				_ = p.WriteBlock(ggau.Block{Samples: s[:(res*3+i%res)*ch], Gap: gap})
			}
			_ = p.Close()
		})

		dst := make([]Peak, 64)
		for {
			frames := p.Frames()
			p.Read(dst, Mix, 0, max(frames, 1))
			for _, pk := range dst {
				t.Always("concurrent_bounds",
					pk.Min >= -1 && pk.Min <= pk.Max && pk.Max <= 1 && pk.RMS >= 0 && pk.RMS <= 1 &&
						!math.IsNaN(float64(pk.RMS)))
			}
			select {
			case <-done:
				wg.Wait()
				// Final read must match brute-force oracle on deep pyramid too.
				want := make([]Peak, 64)
				p.Read(dst, Mix, 0, p.Frames())
				bruteRead(p, want, Mix, 0, p.Frames())
				for k := range dst {
					t.Always("final_minmax_exact", dst[k].Min == want[k].Min && dst[k].Max == want[k].Max)
					t.Always("final_rms_close", math.Abs(float64(dst[k].RMS-want[k].RMS)) <= 2e-4)
				}
				return
			default:
			}
		}
	}, homun.WithChecks(60))
}
