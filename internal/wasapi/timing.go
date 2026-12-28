package wasapi

import (
	"math/bits"
	"time"

	"github.com/ironpark/ggau/internal/driver"
)

// ticks counts 100 ns units, WASAPI's REFERENCE_TIME. Its performance counter
// values are in ticks too.
type ticks = int64

const (
	tick          = 100 * time.Nanosecond
	ticksPerSec   = int64(time.Second / tick)
	ticksPerFrame = float64(ticksPerSec) / driver.SampleRate

	defaultBuffer = 100 * time.Millisecond
	captureBuffer = 200 * time.Millisecond

	// jitter is a jump in the device position, in frames, that is taken for
	// rounding in the OS resampler unless the OS calls it a discontinuity.
	jitter = 48
	// maxAge is the oldest packet whose time is believed. Some drivers report
	// counters that have nothing to do with the performance counter.
	maxAge = 2 * ticksPerSec
)

// scale returns v*num/den, rounded down, without overflow in between. The
// result must fit.
func scale(v, num, den uint64) uint64 {
	if den == 0 {
		return 0
	}
	hi, lo := bits.Mul64(v, num)
	q, _ := bits.Div64(hi%den, lo, den)
	return q
}

func framesToTicks(n int64) ticks { return n * ticksPerSec / driver.SampleRate }

func durationFrames(d time.Duration) int64 {
	return int64(d) * driver.SampleRate / int64(time.Second)
}

// bufferLength is the endpoint buffer to ask for: at least two periods, as a
// thread that wakes once a period cannot keep less than that filled.
func bufferLength(want time.Duration, period ticks) ticks {
	if want <= 0 {
		want = defaultBuffer
	}
	return max(int64(want/tick), 2*period)
}

// queueTarget is how many frames to keep queued. The OS may grant a buffer
// larger than asked, which would only add latency.
func queueTarget(length ticks, granted uint32) uint32 {
	return min(uint32(durationFrames(time.Duration(length)*tick)), granted)
}

// playout is what is known about an output right after a write.
type playout struct {
	written  int64  // frames since the stream started
	padding  uint32 // frames in the endpoint buffer
	pos      uint64 // IAudioClock position, in units of freq per second
	freq     uint64 // zero if there is no clock
	at, now  ticks  // performance counter at pos and at the write
	hardware ticks  // GetStreamLatency
}

// latency is the time until the last frame written is heard.
func (p playout) latency() time.Duration {
	queued := framesToTicks(int64(p.padding))
	guess := queued + p.hardware
	if p.freq == 0 || p.pos == 0 {
		return time.Duration(guess) * tick // not playing yet
	}
	played := int64(scale(p.pos, uint64(ticksPerSec), p.freq))
	if since := p.now - p.at; since > 0 && since < ticksPerSec {
		played += since
	}
	d := framesToTicks(p.written) - played
	switch {
	case d > queued+ticksPerSec:
		d = guess // the clock and the frames written have parted
	case d < queued:
		d = queued
	}
	return time.Duration(d) * tick
}

// wallClock converts the performance counter to time.
type wallClock struct {
	t  time.Time
	at ticks
}

func (w wallClock) time(at ticks) time.Time {
	return w.t.Add(time.Duration(at-w.at) * tick)
}

// believable reports whether a packet stamped at can have been read at now.
func believable(at, now ticks) bool {
	return at > 0 && now-at < maxAge && at-now < ticksPerSec
}

// packet describes one packet from IAudioCaptureClient.
type packet struct {
	frames uint32
	flags  uint32
	pos    uint64 // device position of the first frame
	at     ticks  // performance counter at the first frame
}

// gapCounter finds the frames lost between packets.
type gapCounter struct {
	started bool
	// counted is set once positions were seen to advance by the frames
	// delivered. Until then they may be in another unit, such as frames of the
	// device's own rate, and only the timestamps can tell the size of a gap.
	counted bool
	start   uint64 // position of the last packet
	next    uint64 // position expected now
	at      ticks  // time of the last packet, or zero
	frames  uint32
}

// add takes the next packet and returns the frames lost before it.
func (g *gapCounter) add(p packet) int64 {
	at := p.at
	if p.flags&bufferTimestampError != 0 {
		at = 0
	}
	last := *g
	g.started = true
	g.at, g.frames = at, p.frames
	if last.started && p.pos == last.start {
		// Some drivers split a packet and repeat its position, or have none.
		g.next = last.next + uint64(p.frames)
	} else {
		g.start, g.next = p.pos, p.pos+uint64(p.frames)
	}
	if !last.started {
		return 0 // the flag has no meaning on the first packet
	}
	flagged := p.flags&bufferDiscontinuity != 0
	if !flagged && p.pos == last.next {
		g.counted = true
	}
	if g.counted && p.pos > last.next {
		if n := int64(p.pos - last.next); flagged || n > jitter {
			return n
		}
		return 0
	}
	if !flagged || at == 0 || last.at == 0 {
		return 0
	}
	n := int64(float64(at-last.at)/ticksPerFrame+0.5) - int64(last.frames)
	if n <= jitter {
		return 0
	}
	return n
}
