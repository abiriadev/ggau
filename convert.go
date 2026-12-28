package ggau

import "github.com/ironpark/ggau/internal/mix"

// converter changes the sample rate of a stream, or passes it through.
type converter struct {
	rs  *mix.Resampler // nil when the rates match
	ch  int
	buf []float32
}

func newConverter(channels, from, to int) *converter {
	c := &converter{ch: channels}
	if from != to {
		c.rs = mix.NewResampler(channels, from, to)
		c.buf = make([]float32, 1024*channels)
	}
	return c
}

// convert calls emit with every run of converted frames.
func (c *converter) convert(in []float32, emit func([]float32)) {
	if c.rs == nil {
		if len(in) > 0 {
			emit(in)
		}
		return
	}
	for {
		w, r := c.rs.Process(c.buf, in)
		in = in[r*c.ch:]
		if w > 0 {
			emit(c.buf[:w*c.ch])
		}
		if len(in) == 0 && w*c.ch < len(c.buf) || w == 0 && r == 0 {
			return
		}
	}
}

// drain emits what the filter still holds.
func (c *converter) drain(emit func([]float32)) {
	if c.rs == nil {
		return
	}
	for {
		w := c.rs.Drain(c.buf)
		if w == 0 {
			return
		}
		emit(c.buf[:w*c.ch])
	}
}

func (c *converter) reset() {
	if c.rs != nil {
		c.rs.Reset()
	}
}
