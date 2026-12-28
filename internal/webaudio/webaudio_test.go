package webaudio

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestClassifyJSError(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"NotAllowedError", driver.ErrPermission},
		{"SecurityError", driver.ErrPermission},
		{"NotFoundError", driver.ErrNoDevice},
		{"OverconstrainedError", driver.ErrNoDevice},
		{"NotReadableError", driver.ErrBusy},
		{"AbortError", driver.ErrBusy},
		{"NotSupportedError", driver.ErrUnsupported},
	} {
		err := classifyJSError(tc.name, "detail")
		if !errors.Is(err, tc.want) {
			t.Errorf("classifyJSError(%q) = %v, want %v", tc.name, err, tc.want)
		}
	}
	if err := classifyJSError("UnknownError", "oops"); err == nil {
		t.Fatal("nil error for UnknownError")
	}
}

func TestHomunMapDevicesAndLatency(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		n := t.Draw("n", gen.IntRange(0, 10))
		raw := make([]rawDevice, n)
		for i := range raw {
			raw[i] = rawDevice{
				id:    t.Draw("id", gen.OneOf("", "default", "dev-1", "dev-2")),
				label: t.Draw("label", gen.OneOf("", "Built-in Speaker", "USB Mic")),
				kind:  t.Draw("kind", gen.OneOf("audiooutput", "audioinput", "videoinput")),
			}
		}
		kind := t.Draw("wantKind", gen.OneOf(driver.Output, driver.Input))
		wantStr := "audiooutput"
		if kind == driver.Input {
			wantStr = "audioinput"
		}

		list, incomplete := mapDevices(raw, kind)

		// Count expected entries and incompleteness independently.
		seenKind := 0
		wantIncomplete := false
		for _, r := range raw {
			if r.kind != wantStr {
				continue
			}
			seenKind++
			if r.id == "" || r.label == "" {
				wantIncomplete = true
			}
		}
		if seenKind == 0 {
			wantIncomplete = true
		}
		t.Always("incomplete_exact", incomplete == wantIncomplete, "got=%v want=%v raw=%+v", incomplete, wantIncomplete, raw)

		defaults := 0
		for _, d := range list {
			t.Always("kind_match", d.Kind == kind)
			t.Always("id_non_empty", d.ID != "")
			t.Always("name_non_empty", d.Name != "")
			if d.Default {
				defaults++
			}
		}
		if len(list) > 0 {
			t.Always("at_least_one_default", defaults >= 1)
		}

		// Latency math invariants across valid, zero, negative, NaN, and Inf inputs.
		base := t.Draw("base", gen.OneOf(math.NaN(), math.Inf(1), -0.5, 0.0, 0.005, 0.02, 50.0))
		out := t.Draw("out", gen.OneOf(math.NaN(), math.Inf(-1), -0.1, 0.0, 0.01, 0.05))
		queued := t.Draw("queued", gen.OneOf(-10, 0, 480, 4800))
		sr := t.Draw("sr", gen.OneOf(0, 44100, 48000, 96000))
		lat, ok := computeLatency(base, out, queued, sr)
		if ok {
			t.Always("lat_bounded", lat > 0 && lat <= 10*time.Second, "lat=%v", lat)
		} else {
			t.Always("lat_zero_when_unknown", lat == 0)
		}

		// Buffer clamping and rate sanitization.
		rawBuf := time.Duration(t.Draw("bufMs", gen.IntRangeEdges(-100, 5000, -100, 0, 5, 20, 100, 1000, 5000))) * time.Millisecond
		cb := clampBuffer(rawBuf)
		t.Always("buf_clamped", cb >= minBuffer && cb <= maxBuffer)

		rawSR := t.Draw("rawSR", gen.OneOf(-1, 0, 100, 44100, 48000, 96000, 1000000))
		ssr := sanitizeRate(rawSR)
		t.Always("rate_sanitized", ssr >= minContextRate && ssr <= maxContextRate)
	}, homun.WithChecks(200))
}

func TestHomunPumperAndConverter(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		ch := t.Draw("ch", gen.IntRange(1, 2))
		ctxRate := t.Draw("ctxRate", gen.OneOf(44100, 48000, 96000))
		chunks := t.Draw("chunks", gen.IntRange(2, 8))

		// Output pumper must fill every frame with finite values across 48kHz and resampled context rates.
		var phase int
		p := newOutputPumper(ch, ctxRate, func(dst []float32) {
			for i := 0; i < len(dst); i += ch {
				v := float32(math.Sin(float64(phase) * 0.05)) * 0.5
				for c := range ch {
					dst[i+c] = v
				}
				phase++
			}
		})
		dst := make([]float32, workletChunk*ch)
		var outPeak float32
		for range chunks {
			p.fill(dst)
			for i, v := range dst {
				t.Always("out_finite", !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0) && v >= -1.5 && v <= 1.5,
					"i=%d v=%v", i, v)
				outPeak = max(outPeak, v, -v)
			}
		}
		t.Always("out_audible", outPeak > 0.2, "peak=%v", outPeak)
		p.reset()

		// Input converter must deliver finite 48 kHz frames with non-decreasing timestamps.
		var totalIn int
		var lastAt time.Time
		conv := newInputConverter(ch, ctxRate, func(c driver.Captured) {
			t.Always("in_aligned", len(c.Samples)%ch == 0)
			if !lastAt.IsZero() && !c.Time.IsZero() {
				t.Always("in_time_monotonic", !c.Time.Before(lastAt))
			}
			lastAt = c.Time
			for _, v := range c.Samples {
				t.Always("in_finite", !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0) && v >= -1.5 && v <= 1.5)
			}
			totalIn += len(c.Samples) / ch
		})
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		inBuf := make([]float32, workletChunk*ch)
		for k := range chunks {
			for i := range inBuf {
				inBuf[i] = float32(math.Sin(float64(k*len(inBuf)+i)*0.07)) * 0.5
			}
			at := base.Add(time.Duration(k*workletChunk) * time.Second / time.Duration(ctxRate))
			conv.push(inBuf, at)
		}
		t.Always("in_produced_frames", totalIn > 0, "totalIn=%d", totalIn)
		conv.reset()
	}, homun.WithChecks(80))
}
