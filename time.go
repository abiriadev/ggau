package ggau

import (
	"fmt"
	"time"

	"github.com/ironpark/ggau/internal/driver"
)

const rate = driver.SampleRate

// toFrames and toTime convert at 48 kHz without overflowing for long streams.
func toFrames(d time.Duration) int64 { return framesAt(d, rate) }
func toTime(frames int64) time.Duration {
	return timeAt(frames, rate)
}

func framesAt(d time.Duration, rate int) int64 {
	if d < 0 {
		return -framesAt(-d, rate)
	}
	r := int64(rate)
	half := int64(time.Second / 2) // so that timeAt's result gives the same frame
	return int64(d/time.Second)*r + (int64(d%time.Second)*r+half)/int64(time.Second)
}

func timeAt(frames int64, rate int) time.Duration {
	r := int64(rate)
	return time.Duration(frames/r)*time.Second + time.Duration(frames%r)*time.Second/time.Duration(r)
}

// rescale converts a frame count between rates, rounding to the nearest.
func rescale(frames int64, from, to int) int64 {
	f, t := int64(from), int64(to)
	return frames/f*t + (frames%f*t+f/2)/f
}

// Valid reports whether ggau supports f.
func (f Format) Valid() bool { return f.check() == nil }

// Frames converts a duration to frames at f.SampleRate, rounding to the nearest.
// It returns 0 if f.SampleRate <= 0.
func (f Format) Frames(d time.Duration) int64 {
	if f.SampleRate <= 0 {
		return 0
	}
	return framesAt(d, f.SampleRate)
}

// Duration converts a frame count to a duration at f.SampleRate.
// It returns 0 if f.SampleRate <= 0.
func (f Format) Duration(frames int64) time.Duration {
	if f.SampleRate <= 0 {
		return 0
	}
	return timeAt(frames, f.SampleRate)
}

func (f Format) check() error {
	if f.Channels < 1 || f.Channels > 2 || f.SampleRate < 1000 || f.SampleRate > 768000 {
		return fmt.Errorf("%w: %d Hz, %d channels", ErrFormat, f.SampleRate, f.Channels)
	}
	return nil
}
