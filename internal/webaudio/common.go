// Package webaudio implements the ggau driver for web browsers (js/wasm) using
// the Web Audio API and MediaDevices.
package webaudio

import (
	"fmt"
	"math"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
	"github.com/ggstaxx/ggau/internal/mix"
)

const (
	defaultBuffer   = 100 * time.Millisecond
	minBuffer       = 20 * time.Millisecond
	maxBuffer       = time.Second
	workletChunk    = 480 // frames per transfer chunk at output/input rate
	resumeTimeout   = 250 * time.Millisecond
	minContextRate  = 8000
	maxContextRate  = 384000
)

// rawDevice is the Go representation of a browser MediaDeviceInfo entry.
type rawDevice struct {
	id    string
	label string
	kind  string // "audiooutput" or "audioinput"
}

// mapDevices filters raw browser devices for kind and reports whether the list
// is incomplete (as happens before microphone permission is granted).
func mapDevices(raw []rawDevice, kind driver.Kind) (list []driver.DeviceInfo, incomplete bool) {
	wantKind := "audiooutput"
	if kind == driver.Input {
		wantKind = "audioinput"
	}
	seenKind := 0
	hasDefault := false
	for _, d := range raw {
		if d.kind != wantKind {
			continue
		}
		seenKind++
		if d.id == "" || d.label == "" {
			incomplete = true
		}
		if d.id == "" {
			continue
		}
		isDef := d.id == "default"
		if isDef {
			hasDefault = true
		}
		name := d.label
		if name == "" {
			name = d.id
		}
		list = append(list, driver.DeviceInfo{
			ID:      d.id,
			Name:    name,
			Kind:    kind,
			Default: isDef,
		})
	}
	if seenKind == 0 {
		incomplete = true
	}
	if !hasDefault && len(list) > 0 {
		list[0].Default = true
	}
	return list, incomplete
}

// classifyJSError maps DOMException error names to driver sentinel errors.
func classifyJSError(name, message string) error {
	var sentinel error
	switch name {
	case "NotAllowedError", "SecurityError":
		sentinel = driver.ErrPermission
	case "NotFoundError", "OverconstrainedError":
		sentinel = driver.ErrNoDevice
	case "NotReadableError", "AbortError":
		sentinel = driver.ErrBusy
	case "NotSupportedError":
		sentinel = driver.ErrUnsupported
	}
	switch {
	case sentinel != nil && message != "":
		return fmt.Errorf("webaudio: %w (%s: %s)", sentinel, name, message)
	case sentinel != nil:
		return fmt.Errorf("webaudio: %w (%s)", sentinel, name)
	case name != "" && message != "":
		return fmt.Errorf("webaudio: %s: %s", name, message)
	case message != "":
		return fmt.Errorf("webaudio: %s", message)
	default:
		return fmt.Errorf("webaudio: %s", name)
	}
}

func checkChannels(n int) error {
	if n != 1 && n != 2 {
		return fmt.Errorf("webaudio: %d channels: %w", n, driver.ErrUnsupported)
	}
	return nil
}

func clampBuffer(d time.Duration) time.Duration {
	if d <= 0 {
		d = defaultBuffer
	}
	return min(max(d, minBuffer), maxBuffer)
}

func sanitizeRate(rate int) int {
	if rate < minContextRate || rate > maxContextRate {
		return driver.SampleRate
	}
	return rate
}

func targetFrames(buffer time.Duration, sampleRate int) int {
	n := int(int64(buffer) * int64(sampleRate) / int64(time.Second))
	return max(n, workletChunk*2)
}

func computeLatency(baseSec, outSec float64, queuedFrames, sampleRate int) (time.Duration, bool) {
	var totalSec float64
	known := false
	if !math.IsNaN(baseSec) && !math.IsInf(baseSec, 0) && baseSec > 0 {
		totalSec += baseSec
		known = true
	}
	if !math.IsNaN(outSec) && !math.IsInf(outSec, 0) && outSec > 0 {
		totalSec += outSec
		known = true
	}
	if queuedFrames > 0 && sampleRate > 0 {
		totalSec += float64(queuedFrames) / float64(sampleRate)
		known = true
	}
	if !known {
		return 0, false
	}
	if totalSec > 10 {
		totalSec = 10
	}
	return time.Duration(totalSec * float64(time.Second)), true
}

// outputPumper pulls 48 kHz interleaved audio from render and produces
// interleaved float32 frames at the browser AudioContext's native sampleRate.
type outputPumper struct {
	ch     int
	rate   int
	render driver.RenderFunc
	rs     *mix.Resampler // nil when rate == driver.SampleRate
	src    []float32
	rem    []float32 // leftover unconsumed 48 kHz samples
}

func newOutputPumper(ch, ctxRate int, render driver.RenderFunc) *outputPumper {
	p := &outputPumper{ch: ch, rate: sanitizeRate(ctxRate), render: render}
	if p.rate != driver.SampleRate {
		p.rs = mix.NewResampler(ch, driver.SampleRate, p.rate)
		p.src = make([]float32, 512*ch)
	}
	return p
}

func (p *outputPumper) reset() {
	if p.rs != nil {
		p.rs.Reset()
	}
	p.rem = p.rem[:0]
}

// fill fills dst (length = frames * ch) with interleaved samples at p.rate.
func (p *outputPumper) fill(dst []float32) {
	if len(dst) == 0 {
		return
	}
	if p.rs == nil {
		p.render(dst)
		return
	}
	ch := p.ch
	dst = dst[:len(dst)/ch*ch]
	for len(dst) > 0 {
		if len(p.rem) == 0 {
			p.render(p.src)
			p.rem = p.src
		}
		w, c := p.rs.Process(dst, p.rem)
		dst = dst[w*ch:]
		p.rem = p.rem[c*ch:]
		if w == 0 && c == 0 {
			clear(dst)
			return
		}
	}
}

// inputConverter converts interleaved float32 frames at the browser
// AudioContext's native rate to 48 kHz and delivers them to capture.
type inputConverter struct {
	ch      int
	rate    int
	capture driver.CaptureFunc
	rs      *mix.Resampler // nil when rate == driver.SampleRate
	out     []float32
}

func newInputConverter(ch, ctxRate int, capture driver.CaptureFunc) *inputConverter {
	c := &inputConverter{ch: ch, rate: sanitizeRate(ctxRate), capture: capture}
	if c.rate != driver.SampleRate {
		c.rs = mix.NewResampler(ch, c.rate, driver.SampleRate)
		c.out = make([]float32, 1024*ch)
	}
	return c
}

func (c *inputConverter) reset() {
	if c.rs != nil {
		c.rs.Reset()
	}
}

// push converts interleaved samples at c.rate into 48 kHz and invokes capture.
func (c *inputConverter) push(in []float32, at time.Time) {
	ch := c.ch
	in = in[:len(in)/ch*ch]
	if len(in) == 0 {
		return
	}
	if c.rs == nil {
		c.capture(driver.Captured{Samples: in, Time: at})
		return
	}
	for len(in) > 0 {
		w, r := c.rs.Process(c.out, in)
		in = in[r*ch:]
		if w > 0 {
			c.capture(driver.Captured{Samples: c.out[:w*ch], Time: at})
			if !at.IsZero() {
				at = at.Add(time.Duration(w) * time.Second / driver.SampleRate)
			}
		}
		if w == 0 && r == 0 {
			return
		}
	}
}

// workletJS defines the inline AudioWorkletProcessors loaded via a Blob URL.
const workletJS = `
class GgauOutputProcessor extends AudioWorkletProcessor {
  constructor(options) {
    super();
    const o = (options && options.processorOptions) || {};
    this.ch = o.channels || 2;
    this.lowWater = o.lowWater || 960;
    this.queue = [];
    this.off = 0;
    this.queued = 0;
    this.running = false;
    this.port.onmessage = (e) => {
      const msg = e.data;
      if (msg === "clear") {
        this.queue.length = 0;
        this.off = 0;
        this.queued = 0;
        this.running = false;
        return;
      }
      if (msg === "start") {
        this.running = true;
        return;
      }
      if (msg instanceof Float32Array && msg.length > 0) {
        this.queue.push(msg);
        this.queued += (msg.length / this.ch) | 0;
      }
    };
  }
  process(_inputs, outputs) {
    const out = outputs[0];
    if (!out || out.length === 0) return true;
    const frames = out[0].length;
    const ch = this.ch;
    for (let c = 0; c < out.length; c++) out[c].fill(0);
    if (!this.running) return true;
    let i = 0;
    while (i < frames && this.queue.length > 0) {
      const head = this.queue[0];
      const avail = ((head.length - this.off) / ch) | 0;
      const take = avail < (frames - i) ? avail : (frames - i);
      if (ch === 1) {
        const dst0 = out[0];
        for (let k = 0; k < take; k++) {
          const v = head[this.off + k];
          dst0[i + k] = v;
          if (out.length > 1) out[1][i + k] = v;
        }
        this.off += take;
      } else {
        const dst0 = out[0];
        const dst1 = out[1] || out[0];
        let o = this.off;
        for (let k = 0; k < take; k++, o += 2) {
          dst0[i + k] = head[o];
          dst1[i + k] = head[o + 1];
        }
        this.off = o;
      }
      i += take;
      this.queued -= take;
      if (this.off >= head.length) {
        this.queue.shift();
        this.off = 0;
      }
    }
    if (this.queued <= this.lowWater) {
      this.port.postMessage(this.queued);
    }
    return true;
  }
}

class GgauInputProcessor extends AudioWorkletProcessor {
  constructor(options) {
    super();
    const o = (options && options.processorOptions) || {};
    this.ch = o.channels || 1;
    this.chunk = o.chunk || 480;
    this.buf = new Float32Array(this.chunk * this.ch);
    this.n = 0;
    this.running = false;
    this.port.onmessage = (e) => {
      if (e.data === "start") {
        this.n = 0;
        this.running = true;
      } else if (e.data === "stop") {
        this.running = false;
        this.n = 0;
      }
    };
  }
  process(inputs) {
    if (!this.running) return true;
    const inp = inputs[0];
    if (!inp || inp.length === 0 || !inp[0]) return true;
    const frames = inp[0].length;
    const ch = this.ch;
    const src0 = inp[0];
    const src1 = inp.length > 1 ? inp[1] : src0;
    for (let i = 0; i < frames; i++) {
      if (ch === 1) {
        this.buf[this.n++] = src0[i];
      } else {
        const o = this.n * 2;
        this.buf[o] = src0[i];
        this.buf[o + 1] = src1[i];
        this.n++;
      }
      if (this.n >= this.chunk) {
        const out = this.buf;
        this.buf = new Float32Array(this.chunk * ch);
        this.n = 0;
        this.port.postMessage(out, [out.buffer]);
      }
    }
    return true;
  }
}

registerProcessor("ggau-output", GgauOutputProcessor);
registerProcessor("ggau-input", GgauInputProcessor);
`
