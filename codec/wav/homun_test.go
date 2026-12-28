package wav

import (
	"bytes"
	"errors"
	"io"
	"math"
	"slices"
	"testing"

	"github.com/ggstaxx/ggau"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestHomunWAVRoundTripAndSeek(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		enc := t.Draw("enc", gen.OneOf(PCM16, PCM24, Float32))
		ch := t.Draw("ch", gen.IntRange(1, 2))
		rate := t.Draw("rate", gen.OneOf(8000, 16000, 44100, 48000, 96000))
		skipGaps := t.Draw("skipGaps", gen.Bool())
		seekable := t.Draw("seekable", gen.Bool())
		nBlocks := t.Draw("nBlocks", gen.IntRange(0, 8))

		t.CoverOneOf("enc", 20, enc, PCM16, PCM24, Float32)
		t.CoverBool("seekable", 25, 25, seekable)
		t.CoverBool("skipGaps", 25, 25, skipGaps)

		var opts []Option
		opts = append(opts, As(enc))
		if skipGaps {
			opts = append(opts, SkipGaps())
		}

		// Write to a temp file when seekable, or a plain bytes.Buffer when streaming.
		var rawBytes []byte
		var expected []float32
		format := ggau.Format{SampleRate: rate, Channels: ch}

		var outBuf bytes.Buffer
		var wTarget io.Writer = &outBuf
		var seekBuf *memWriteSeeker
		if seekable {
			seekBuf = &memWriteSeeker{}
			wTarget = seekBuf
		}
		w := NewWriter(wTarget, opts...)
		if err := w.Start(format); err != nil {
			t.Fatalf("Start: %v", err)
		}

		framePos := int64(0)
		for b := range nBlocks {
			gap := int64(0)
			if t.Draw("hasGap", gen.BoolP(0.3)) {
				gap = int64(t.Draw("gap", gen.IntRange(0, 400)))
			}
			nFrames := t.Draw("nFrames", gen.IntRangeEdges(0, 400, 0, 1, 2, 17, 256))
			extraTrailing := t.Draw("oddTail", gen.BoolP(0.15))
			nSamples := nFrames * ch
			if extraTrailing && ch == 2 {
				nSamples++ // Writer must safely truncate partial frame
			}
			samples := make([]float32, nSamples)
			for i := range samples {
				v := float32(math.Sin(float64(b*1000+i)*0.23)) * 1.15 // intentionally slightly exceeds ±1
				if i == 0 && b == 0 && t.Draw("injectNaN", gen.BoolP(0.15)) {
					v = float32(math.NaN())
				}
				samples[i] = v
			}
			if err := w.WriteBlock(ggau.Block{Samples: samples, Frame: framePos + gap, Gap: gap}); err != nil {
				t.Fatalf("WriteBlock: %v", err)
			}
			framePos += gap + int64(nFrames)
			if gap > 0 && !skipGaps {
				expected = append(expected, make([]float32, int(gap)*ch)...)
			}
			expected = append(expected, samples[:nFrames*ch]...)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// Second Close must be a safe no-op.
		t.Always("close_idempotent", w.Close() == nil)

		if seekable {
			rawBytes = seekBuf.buf
		} else {
			rawBytes = outBuf.Bytes()
		}

		// Read back via seekable reader OR non-seekable stream.
		var rSrc io.Reader = bytes.NewReader(rawBytes)
		if !seekable {
			rSrc = struct{ io.Reader }{bytes.NewReader(rawBytes)}
		}
		r, err := NewReader(rSrc)
		if err != nil {
			t.Fatalf("NewReader: %v", err)
		}
		t.Always("format_match", r.Format() == format)
		t.Always("can_seek_match", r.CanSeek() == seekable)

		// Read using variable chunk sizes.
		var got []float32
		ctx := t.Context()
		for {
			chunkFrames := t.Draw("readChunk", gen.IntRangeEdges(1, 300, 1, 2, 7, 128))
			dst := make([]float32, chunkFrames*ch)
			n, rerr := r.ReadFrames(ctx, dst)
			t.Always("read_bounds", n >= 0 && n <= chunkFrames)
			got = append(got, dst[:n*ch]...)
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				t.Fatalf("ReadFrames: %v", rerr)
			}
		}

		totalFrames := int64(len(expected) / ch)
		gotFrames, known := r.Frames()
		t.Always("frames_known_after_eof", known && gotFrames == totalFrames, "got=(%d,%v) want=%d", gotFrames, known, totalFrames)
		t.Always("sample_count", len(got) == len(expected), "got=%d want=%d", len(got), len(expected))

		step := []float64{1. / (1 << 15), 1. / (1 << 23), 0}[enc]
		for i, orig := range expected {
			g := got[i]
			t.Always("finite_decoded", !math.IsNaN(float64(g)) && !math.IsInf(float64(g), 0))
			if math.IsNaN(float64(orig)) {
				t.Always("nan_becomes_zero", g == 0)
				continue
			}
			if enc == Float32 {
				t.Always("float32_exact", g == orig, "sample %d: got %v want %v", i, g, orig)
			} else {
				want := max(-1.0, min(1.0-step, float64(orig)))
				t.Always("pcm_accuracy", math.Abs(float64(g)-want) <= step/2+1e-7,
					"enc=%v sample %d: got %v want %v (orig %v)", enc, i, g, want, orig)
			}
		}

		// Exercise SeekFrame.
		if !seekable {
			t.Always("stream_seek_unsupported", errors.Is(r.SeekFrame(ctx, 0), ErrUnsupported))
			return
		}
		t.Always("negative_seek_fails", r.SeekFrame(ctx, -1) != nil)
		for range 3 {
			target := t.Draw("seekTarget", gen.IntRangeEdges(0, totalFrames+10, 0, totalFrames/2, totalFrames, totalFrames+5))
			if err := r.SeekFrame(ctx, target); err != nil {
				t.Fatalf("SeekFrame(%d): %v", target, err)
			}
			var after []float32
			buf := make([]float32, 128*ch)
			for {
				n, rerr := r.ReadFrames(ctx, buf)
				after = append(after, buf[:n*ch]...)
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					t.Fatalf("ReadFrames after seek: %v", rerr)
				}
			}
			clamped := min(target, totalFrames)
			t.Always("seek_matches_tail", slices.Equal(after, got[int(clamped)*ch:]))
		}
	}, homun.WithChecks(150))
}

func TestHomunWAVTamperNoPanic(t *testing.T) {
	// Build valid seeds across formats (PCM16, Float32, extensible).
	var seeds [][]byte
	for _, enc := range []Encoding{PCM16, PCM24, Float32} {
		var sb memWriteSeeker
		w := NewWriter(&sb, As(enc))
		_ = w.Start(ggau.Format{SampleRate: 44100, Channels: 2})
		_ = w.WriteBlock(ggau.Block{Samples: []float32{0.1, -0.2, 0.5, -0.5, 0.9, -0.9}})
		_ = w.Close()
		seeds = append(seeds, sb.buf)
	}

	homun.Check(t, func(t *homun.T) {
		var raw []byte
		kind := t.Draw("kind", gen.IntRange(0, 3))
		seed := seeds[t.Draw("seedIdx", gen.Index(len(seeds)))]
		t.CoverOneOf("kind", 15, kind, 0, 1, 2, 3)
		switch kind {
		case 0:
			raw = t.Draw("flip", gen.FlipBit(seed))
		case 1:
			raw = t.Draw("tamper", gen.TamperBytes(seed))
		case 2:
			cut := t.Draw("cut", gen.IntRange(0, len(seed)))
			raw = seed[:cut]
		case 3:
			raw = t.Draw("rand", gen.Bytes(0, 160))
		}
		seekable := t.Draw("seekable", gen.Bool())
		var src io.Reader = bytes.NewReader(raw)
		if !seekable {
			src = struct{ io.Reader }{bytes.NewReader(raw)}
		}
		r, err := NewReader(src)
		if err != nil {
			return
		}
		ch := r.Format().Channels
		t.Always("valid_channels", ch == 1 || ch == 2)
		dst := make([]float32, 64*ch)
		for range 8 {
			n, rerr := r.ReadFrames(t.Context(), dst)
			t.Always("read_in_bounds", n >= 0 && n <= 64)
			for _, v := range dst[:n*ch] {
				t.Always("decoded_finite", !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0))
			}
			if rerr != nil {
				break
			}
		}
		if r.CanSeek() {
			_ = r.SeekFrame(t.Context(), 0)
			_, _ = r.ReadFrames(t.Context(), dst)
		}
	}, homun.WithChecks(300))
}

type memWriteSeeker struct {
	buf []byte
	pos int64
}

func (m *memWriteSeeker) Write(p []byte) (int, error) {
	end := m.pos + int64(len(p))
	if end > int64(len(m.buf)) {
		grown := make([]byte, end)
		copy(grown, m.buf)
		m.buf = grown
	}
	copy(m.buf[m.pos:], p)
	m.pos = end
	return len(p), nil
}

func (m *memWriteSeeker) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = m.pos + offset
	case io.SeekEnd:
		next = int64(len(m.buf)) + offset
	default:
		return 0, errors.New("invalid whence")
	}
	if next < 0 {
		return 0, errors.New("negative seek")
	}
	m.pos = next
	return next, nil
}
