package ggau

import (
	"math"
	"sync/atomic"
)

// Level is the loudness of the latest 20 ms of audio, left and right. Both are
// equal for mono. Full scale is 1.
type Level struct {
	Peak, RMS [2]float32
}

const levelFrames = 960

// meter measures on the audio side and publishes to any reader.
type meter struct {
	frames int
	peak   [2]float32
	sum    [2]float64

	out [2]atomic.Uint64 // peak in the high half, RMS in the low half
}

func (m *meter) add(s []float32, channels int) {
	for len(s) > 0 {
		n := min(len(s), (levelFrames-m.frames)*channels)
		for i, v := range s[:n] {
			c := i % channels
			m.peak[c] = max(m.peak[c], v, -v)
			m.sum[c] += float64(v) * float64(v)
		}
		m.frames += n / channels
		s = s[n:]
		if m.frames < levelFrames {
			return
		}
		if channels == 1 {
			m.peak[1], m.sum[1] = m.peak[0], m.sum[0]
		}
		for c := range m.out {
			rms := float32(math.Sqrt(m.sum[c] / levelFrames))
			m.out[c].Store(uint64(math.Float32bits(m.peak[c]))<<32 | uint64(math.Float32bits(rms)))
		}
		m.frames, m.peak, m.sum = 0, [2]float32{}, [2]float64{}
	}
}

// clear shows silence while no audio flows.
func (m *meter) clear() {
	m.out[0].Store(0)
	m.out[1].Store(0)
}

func (m *meter) level() (l Level) {
	for c := range m.out {
		v := m.out[c].Load()
		l.Peak[c] = math.Float32frombits(uint32(v >> 32))
		l.RMS[c] = math.Float32frombits(uint32(v))
	}
	return l
}
