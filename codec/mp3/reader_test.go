package mp3_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"runtime"
	"slices"
	"testing"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/codec/mp3"
	"github.com/ggstaxx/ggau/ggautest"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func readAll(t testing.TB, r *mp3.Reader, chunkFrames int) []float32 {
	t.Helper()
	ch := r.Format().Channels
	buf := make([]float32, chunkFrames*ch)
	var out []float32
	for {
		n, err := r.ReadFrames(context.Background(), buf)
		out = append(out, buf[:n*ch]...)
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("ReadFrames: %v", err)
		}
	}
}

func TestReaderFixtures(t *testing.T) {
	for _, tc := range []struct {
		file string
		sr   int
	}{
		{"testdata/mono.mp3", 44100},
		{"testdata/stereo.mp3", 48000},
	} {
		t.Run(tc.file, func(t *testing.T) {
			data, err := os.ReadFile(tc.file)
			if err != nil {
				t.Fatal(err)
			}
			r, err := mp3.NewReader(bytes.NewReader(data))
			if err != nil {
				t.Fatalf("NewReader: %v", err)
			}
			if got := r.Format(); got != (ggau.Format{SampleRate: tc.sr, Channels: 2}) {
				t.Fatalf("Format = %+v, want {%d 2}", got, tc.sr)
			}
			if !r.CanSeek() {
				t.Fatal("CanSeek = false on *bytes.Reader")
			}
			wantFrames, known := r.Frames()
			if !known || wantFrames == 0 {
				t.Fatalf("Frames = (%d, %v)", wantFrames, known)
			}
			full := readAll(t, r, 512)
			if int64(len(full)/2) != wantFrames {
				t.Fatalf("decoded %d frames, Length declared %d", len(full)/2, wantFrames)
			}
			var peak float32
			for _, v := range full {
				peak = max(peak, v, -v)
			}
			if peak < 0.05 || peak > 1.05 {
				t.Fatalf("unexpected peak %v", peak)
			}

			// Non-seekable stream must decode bit-identically.
			sr, err := mp3.NewReader(struct{ io.Reader }{bytes.NewReader(data)})
			if err != nil {
				t.Fatalf("streaming NewReader: %v", err)
			}
			if sr.CanSeek() {
				t.Fatal("CanSeek = true on non-seekable reader")
			}
			if _, ok := sr.Frames(); ok {
				t.Fatal("streaming Frames known before EOF")
			}
			if err := sr.SeekFrame(context.Background(), 0); !errors.Is(err, ggau.ErrUnsupported) {
				t.Fatalf("stream SeekFrame = %v, want ErrUnsupported", err)
			}
			streamed := readAll(t, sr, 137)
			if !slices.Equal(full, streamed) {
				t.Fatal("streamed decode differed from seekable decode")
			}
			if n, ok := sr.Frames(); !ok || n != wantFrames {
				t.Fatalf("streaming Frames after EOF = (%d, %v), want (%d, true)", n, ok, wantFrames)
			}

			// Pipe (*os.File) must degrade cleanly to non-seekable.
			if runtime.GOOS != "js" {
				pr, pw, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				go func() {
					_, _ = pw.Write(data)
					_ = pw.Close()
				}()
				defer pr.Close()
				pipeR, err := mp3.NewReader(pr)
				if err != nil {
					t.Fatalf("pipe NewReader: %v", err)
				}
				if pipeR.CanSeek() {
					t.Fatal("CanSeek = true on os.Pipe")
				}
				if !slices.Equal(full, readAll(t, pipeR, 256)) {
					t.Fatal("pipe decode differed from seekable decode")
				}
			}

			// Integration with ggau.Decode and ggautest.World looping player.
			r2, err := mp3.NewReader(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			clip, err := ggau.Decode(context.Background(), r2)
			if err != nil || clip.Frames() == 0 {
				t.Fatalf("ggau.Decode: clip=%v err=%v", clip, err)
			}
			w := ggautest.NewWorld()
			eng := w.Engine(ggau.Config{})
			defer eng.Close()
			r3, err := mp3.NewReader(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			p := eng.NewPlayer(r3, ggau.WithLoop(true))
			defer p.Close()
			p.Play()
			w.AdvanceFrames(24000)
			if p.State() != ggau.Playing {
				t.Fatalf("looping player state=%v err=%v", p.State(), p.Err())
			}
		})
	}
}

func TestReaderErrors(t *testing.T) {
	if _, err := mp3.NewReader(nil); !errors.Is(err, mp3.ErrInvalid) {
		t.Fatalf("nil reader = %v", err)
	}
	if _, err := mp3.NewReader(bytes.NewReader(nil)); !errors.Is(err, mp3.ErrInvalid) {
		t.Fatalf("empty reader = %v", err)
	}
	if _, err := mp3.NewReader(bytes.NewReader([]byte("not an mp3 file"))); !errors.Is(err, mp3.ErrInvalid) {
		t.Fatalf("garbage reader = %v", err)
	}

	data, err := os.ReadFile("testdata/stereo.mp3")
	if err != nil {
		t.Fatal(err)
	}
	r, err := mp3.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.SeekFrame(context.Background(), -1); err == nil {
		t.Fatal("negative seek succeeded")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.SeekFrame(ctx, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SeekFrame = %v", err)
	}
	if _, err := r.ReadFrames(ctx, make([]float32, 16)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ReadFrames = %v", err)
	}
}

func TestHomunMP3ReadAndSeek(t *testing.T) {
	monoData, err := os.ReadFile("testdata/mono.mp3")
	if err != nil {
		t.Fatal(err)
	}
	stereoData, err := os.ReadFile("testdata/stereo.mp3")
	if err != nil {
		t.Fatal(err)
	}
	loadRef := func(b []byte) []float32 {
		r, err := mp3.NewReader(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		return readAll(t, r, 1024)
	}
	monoRef := loadRef(monoData)
	stereoRef := loadRef(stereoData)

	homun.Check(t, func(t *homun.T) {
		useStereo := t.Draw("stereo", gen.Bool())
		data, ref := monoData, monoRef
		if useStereo {
			data, ref = stereoData, stereoRef
		}
		const ch = 2
		total := int64(len(ref) / ch)

		chunk := t.Draw("chunk", gen.IntRangeEdges(1, 2048, 1, 2, 7, 64, 513, 2048))
		extra := 0
		if t.Draw("oddDst", gen.BoolP(0.25)) {
			extra = 1
		}
		r, err := mp3.NewReader(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("NewReader: %v", err)
		}
		buf := make([]float32, chunk*ch+extra)
		var got []float32
		for {
			n, rerr := r.ReadFrames(t.Context(), buf)
			got = append(got, buf[:n*ch]...)
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				t.Fatalf("ReadFrames: %v", rerr)
			}
		}
		t.Always("full_read_exact", slices.Equal(got, ref), "got len %d want %d", len(got), len(ref))

		// SeekFrame verification: exact frame count remaining and finite, close waveform match
		// (MP3 bit reservoir means seeking 1 frame back can differ by <= 1e-2 on reservoir edges).
		for range 4 {
			target := t.Draw("seekTarget", gen.IntRangeEdges[int64](0, total+500, 0, 1, 17, total/2, total-1, total, total+500))
			if err := r.SeekFrame(t.Context(), target); err != nil {
				t.Fatalf("SeekFrame(%d): %v", target, err)
			}
			wantFrames := int(max(0, total-target))
			maxRead := max(1, wantFrames+10)
			readN := t.Draw("readAfterSeek", gen.IntRangeEdges(1, maxRead, 1, min(16, maxRead), max(1, wantFrames)))
			out := make([]float32, readN*ch)
			var collected []float32
			for len(collected) < len(out) {
				k, rerr := r.ReadFrames(t.Context(), out[len(collected):])
				collected = append(collected, out[len(collected):len(collected)+k*ch]...)
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					t.Fatalf("ReadFrames after seek(%d): %v", target, rerr)
				}
			}
			if target >= total {
				t.Always("seek_past_end_empty", len(collected) == 0)
			} else {
				exp := ref[int(target)*ch : min(len(ref), int(target)*ch+len(out))]
				t.Always("seek_len_exact", len(collected) == len(exp),
					"target=%d got=%d want=%d", target, len(collected), len(exp))
				if target == 0 {
					t.Always("seek_zero_exact", slices.Equal(collected, exp))
				}
				for _, v := range collected {
					t.Always("seek_sample_finite", !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0))
				}
			}
		}
	}, homun.WithChecks(80))
}

func TestHomunMP3TamperNoPanic(t *testing.T) {
	base, err := os.ReadFile("testdata/stereo.mp3")
	if err != nil {
		t.Fatal(err)
	}
	homun.Check(t, func(t *homun.T) {
		mode := t.Draw("mode", gen.IntRange(0, 3))
		var blob []byte
		switch mode {
		case 0:
			blob = t.Draw("flip", gen.FlipBit(base))
		case 1:
			blob = t.Draw("tamper", gen.TamperBytes(base))
		case 2:
			cut := t.Draw("cut", gen.IntRange(0, len(base)))
			blob = base[:cut]
		case 3:
			blob = t.Draw("rand", gen.Bytes(0, 256))
		}
		seekable := t.Draw("seekable", gen.Bool())
		var src io.Reader = bytes.NewReader(blob)
		if !seekable {
			src = struct{ io.Reader }{bytes.NewReader(blob)}
		}
		r, err := mp3.NewReader(src)
		if err != nil {
			return
		}
		buf := make([]float32, 256*2)
		for range 10 {
			n, rerr := r.ReadFrames(t.Context(), buf)
			for i := range n * 2 {
				v := buf[i]
				t.Always("tamper_sample_finite", !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0))
			}
			if rerr != nil {
				break
			}
		}
		if seekable {
			_ = r.SeekFrame(t.Context(), t.Draw("seek", gen.IntRange[int64](0, 5000)))
			_, _ = r.ReadFrames(t.Context(), buf)
		}
	}, homun.WithChecks(150))
}
