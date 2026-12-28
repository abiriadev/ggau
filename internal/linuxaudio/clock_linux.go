package linuxaudio

import (
	"bytes"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
)

// frameTime is how long n frames last.
func frameTime(n int64) time.Duration {
	const r = driver.SampleRate
	return time.Duration(n/r)*time.Second + time.Duration(n%r)*time.Second/r
}

// timeFrames is how many frames fit in d.
func timeFrames(d time.Duration) int64 {
	const r = driver.SampleRate
	return int64(d/time.Second)*r + int64(d%time.Second)*r/int64(time.Second)
}

// clockSlack is the largest error of a capture time that is taken for jitter
// rather than for lost frames.
const clockSlack = 30 * time.Millisecond

// captureClock tells when each recorded frame was captured and how many frames
// were lost.
type captureClock struct {
	mu     sync.Mutex
	frames int64     // delivered since reset
	origin time.Time // when frame 0 was captured; moves when frames are lost
	rough  bool      // origin comes from an arrival time only
	gap    int64     // lost frames not yet handed to the caller

	// For report.
	skew        int64 // server's frame number minus ours
	haveSkew    bool
	off         time.Duration // the last report's distance from origin, if beyond clockSlack
	interrupted bool          // the device paused or changed since the last settled report
	doubt       int64         // frame count when the device paused or changed

	// For track.
	restarted bool
}

func (c *captureClock) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.frames, c.origin, c.rough, c.gap = 0, time.Time{}, false, 0
	c.haveSkew, c.off, c.interrupted, c.doubt, c.restarted = false, 0, false, 0, false
}

// next accounts for n frames, the last of which was captured, or at least
// arrived, at last.
func (c *captureClock) next(n int, last time.Time) (gap int64, first time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	at := last.Add(-frameTime(int64(n)))
	if c.origin.IsZero() {
		c.origin, c.rough = at, true
	}
	if c.restarted {
		c.move(at.Sub(c.now()))
		c.restarted = false
	}
	first = c.now()
	gap, c.gap = c.gap, 0
	c.frames += int64(n)
	return gap, first
}

// now is when the next frame was captured if none was lost.
func (c *captureClock) now() time.Time { return c.origin.Add(frameTime(c.frames)) }

// move takes frames to be d later than thought: d worth of them is missing.
func (c *captureClock) move(d time.Duration) {
	if d > 0 {
		c.gap += timeFrames(d)
	}
	c.origin = c.origin.Add(d)
}

// restart notes that an ALSA device was started anew. The next frames tell by
// their time how many were lost.
func (c *captureClock) restart() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.restarted = true
}

// track follows the clock of an ALSA device, whose next frame was captured at
// first. ALSA reports every loss, so a difference is no gap.
func (c *captureClock) track(first time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.origin.IsZero() && !c.restarted {
		c.origin = c.origin.Add(first.Sub(c.now()) / 8)
	}
}

// interrupt notes that a server's device paused or changed, so that the next
// report after more audio has come is taken without a second one.
func (c *captureClock) interrupt() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.interrupted, c.doubt = true, c.frames
}

// wantsReport tells whether audio came after an interruption.
func (c *captureClock) wantsReport() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.interrupted && c.frames > c.doubt
}

// report takes a server's word that at the time at, it had recorded frames up
// to written and sent those up to read, and that the newest one was captured
// latency earlier.
//
// Servers drop recorded audio without saying so. What gives it away is that
// later frames are younger than their number says.
func (c *captureClock) report(at time.Time, latency time.Duration, written, read int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.frames == 0 {
		return
	}
	// Everything the server had sent by its reply is counted in c.frames, and
	// perhaps some later packets are too.
	if s := read - c.frames; !c.haveSkew || s > c.skew {
		c.skew, c.haveSkew = s, true
	}
	origin := at.Add(-latency - frameTime(written-c.skew))
	if c.rough {
		c.origin, c.rough = origin, false
		return
	}
	d := origin.Sub(c.origin)
	sure := c.interrupted && c.frames > c.doubt || c.off != 0 && (d-c.off).Abs() <= clockSlack/2
	switch {
	case d.Abs() < clockSlack:
		c.origin = c.origin.Add(d / 8)
		c.off = 0
	case sure:
		c.move(d)
		c.off = 0
	default:
		c.off = d // wait for a second report to agree
	}
	if c.interrupted && c.frames > c.doubt {
		c.interrupted = false
	}
}

// smooth moves old a quarter of the way to v, or all the way when there is no
// old value or the two are far apart.
func smooth(old, v time.Duration) time.Duration {
	if old == 0 || (v-old).Abs() > 50*time.Millisecond {
		return v
	}
	return old + (v-old)/4
}

// goid identifies the calling goroutine. Close needs it to tell whether it runs
// inside a callback, where waiting for that callback would deadlock.
func goid() uint64 {
	var b [64]byte
	f := bytes.Fields(b[:runtime.Stack(b[:], false)])
	if len(f) < 2 {
		return 0
	}
	id, _ := strconv.ParseUint(string(f[1]), 10, 64)
	return id
}
