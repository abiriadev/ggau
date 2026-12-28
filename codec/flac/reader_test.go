package flac_test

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
	"github.com/ggstaxx/ggau/codec/flac"
	"github.com/ggstaxx/ggau/ggautest"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func readAll(t testing.TB, r *flac.Reader, chunkFrames int) []float32 {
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
		ch   int
	}{
		{"testdata/mono16.flac", 44100, 1},
		{"testdata/stereo24.flac", 48000, 2},
	} {
		t.Run(tc.file, func(t *testing.T) {
			data, err := os.ReadFile(tc.file)
			if err != nil {
				t.Fatal(err)
			}
			r, err := flac.NewReader(bytes.NewReader(data))
			if err != nil {
				t.Fatalf("NewReader: %v", err)
			}
			if got := r.Format(); got != (ggau.Format{SampleRate: tc.sr, Channels: tc.ch}) {
				t.Fatalf("Format = %+v, want {%d %d}", got, tc.sr, tc.ch)
			}
			if !r.CanSeek() {
				t.Fatal("CanSeek = false on *bytes.Reader")
			}
			wantFrames, known := r.Frames()
			if !known || wantFrames == 0 {
				t.Fatalf("Frames = (%d, %v)", wantFrames, known)
			}
			full := readAll(t, r, 512)
			if int64(len(full)/tc.ch) != wantFrames {
				t.Fatalf("decoded %d frames, header declared %d", len(full)/tc.ch, wantFrames)
			}
			// Verify audible energy (not silence).
			var peak float32
			for _, v := range full {
				peak = max(peak, v, -v)
			}
			if peak < 0.05 || peak > 1.05 {
				t.Fatalf("unexpected peak %v", peak)
			}

			// Streaming (non-seekable) reader must decode bit-identically.
			sr, err := flac.NewReader(struct{ io.Reader }{bytes.NewReader(data)})
			if err != nil {
				t.Fatalf("streaming NewReader: %v", err)
			}
			if sr.CanSeek() {
				t.Fatal("CanSeek = true on non-seekable reader")
			}
			if err := sr.SeekFrame(context.Background(), 0); !errors.Is(err, ggau.ErrUnsupported) {
				t.Fatalf("stream SeekFrame = %v, want ErrUnsupported", err)
			}
			streamed := readAll(t, sr, 137)
			if !slices.Equal(full, streamed) {
				t.Fatal("streamed decode differed from seekable decode")
			}

			// Non-working io.Seeker (such as an os.Pipe) must degrade cleanly to non-seekable.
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
				pipeR, err := flac.NewReader(pr)
				if err != nil {
					t.Fatalf("pipe NewReader: %v", err)
				}
				if pipeR.CanSeek() {
					t.Fatal("CanSeek = true on os.Pipe")
				}
				pipeSamples := readAll(t, pipeR, 256)
				if !slices.Equal(full, pipeSamples) {
					t.Fatal("pipe decode differed from seekable decode")
				}
			}

			// End-to-end integration with ggau.Decode and ggautest.World playback + loop.
			r2, err := flac.NewReader(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			clip, err := ggau.Decode(context.Background(), r2)
			if err != nil {
				t.Fatalf("ggau.Decode: %v", err)
			}
			if clip.Frames() == 0 {
				t.Fatal("decoded clip is empty")
			}
			w := ggautest.NewWorld()
			eng := w.Engine(ggau.Config{})
			defer eng.Close()
			r3, err := flac.NewReader(bytes.NewReader(data))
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
	if _, err := flac.NewReader(nil); !errors.Is(err, flac.ErrInvalid) {
		t.Fatalf("nil reader = %v", err)
	}
	if _, err := flac.NewReader(bytes.NewReader(nil)); !errors.Is(err, flac.ErrInvalid) {
		t.Fatalf("empty reader = %v", err)
	}
	if _, err := flac.NewReader(bytes.NewReader([]byte("not a flac file"))); !errors.Is(err, flac.ErrInvalid) {
		t.Fatalf("garbage reader = %v", err)
	}

	data, err := os.ReadFile("testdata/mono16.flac")
	if err != nil {
		t.Fatal(err)
	}
	r, err := flac.NewReader(bytes.NewReader(data))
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

func TestHomunFLACReadAndSeek(t *testing.T) {
	monoData, err := os.ReadFile("testdata/mono16.flac")
	if err != nil {
		t.Fatal(err)
	}
	stereoData, err := os.ReadFile("testdata/stereo24.flac")
	if err != nil {
		t.Fatal(err)
	}
	loadRef := func(b []byte) ([]float32, int) {
		r, err := flac.NewReader(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		return readAll(t, r, 1024), r.Format().Channels
	}
	monoRef, _ := loadRef(monoData)
	stereoRef, _ := loadRef(stereoData)

	homun.Check(t, func(t *homun.T) {
		useStereo := t.Draw("stereo", gen.Bool())
		data, ref, ch := monoData, monoRef, 1
		if useStereo {
			data, ref, ch = stereoData, stereoRef, 2
		}
		total := int64(len(ref) / ch)

		// Variable chunk reading (including odd stereo dst length).
		chunk := t.Draw("chunk", gen.IntRangeEdges(1, 2048, 1, 2, 7, 64, 513, 2048))
		extra := 0
		if ch == 2 && t.Draw("oddDst", gen.BoolP(0.25)) {
			extra = 1
		}
		r, err := flac.NewReader(bytes.NewReader(data))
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

		// Differential SeekFrame across edge positions.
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
				t.Always("seek_past_end_empty", len(collected) == 0, "target=%d got=%d", target, len(collected))
			} else {
				exp := ref[int(target)*ch : min(len(ref), int(target)*ch+len(out))]
				t.Always("seek_exact_samples", slices.Equal(collected, exp),
					"target=%d got=%d want=%d", target, len(collected), len(exp))
			}
		}
	}, homun.WithChecks(80))
}

func TestHomunFLACTamperNoPanic(t *testing.T) {
	base, err := os.ReadFile("testdata/mono16.flac")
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
		r, err := flac.NewReader(src)
		if err != nil {
			return
		}
		buf := make([]float32, 256*r.Format().Channels)
		for range 10 {
			n, rerr := r.ReadFrames(t.Context(), buf)
			for i := range n * r.Format().Channels {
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
