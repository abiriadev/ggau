package ggau

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/ggau/internal/driver"
)

// hold is how much silence is played after the last sound before the device is
// stopped, so that sounds in a row do not start it again and again.
const hold = rate / 2

// output is the engine's own stream. The driver's callback mixes.
type output struct {
	eng   *Engine
	mixer *mixer
	link  *link

	once sync.Once

	resting atomic.Bool // render consumes nothing
	mixing  atomic.Bool // render is at work

	active bool      // link goroutine only: something plays
	until  int64     // and the mixer's time until when to run
	asked  time.Time // since when the start waits for a source
}

func newOutput(e *Engine) *output {
	o := &output{eng: e, mixer: newMixer(e.sync)}
	o.link = newLink(e, e, []use{{kind: driver.Output, id: e.cfg.Output}}, hooks{
		open: o.open, tick: o.tick, wants: o.wants, delay: o.delay, flow: o.flow, rest: o.rest, waits: o.dropClips, gone: o.gone, lasts: true,
	})
	o.mixer.kick = o.kick
	o.mixer.lag = o.lag
	o.mixer.fed = o.link.wake
	return o
}

// kick starts the goroutine of the output the first time something plays.
func (o *output) kick() {
	o.once.Do(func() {
		if o.eng.addLink(o.link) != nil {
			o.link.abandon()
			return
		}
		go o.link.run()
	})
	o.link.nudge()
}

func (o *output) add(p *Player) { o.mixer.add(p) }

func (o *output) setDevice(id string) {
	o.link.retarget([]use{{kind: driver.Output, id: id}})
	o.kick()
}

func (o *output) device() string {
	return o.link.devices()[0].id
}

func (o *output) close() {
	o.mixer.close(ErrClosed)
	o.once.Do(o.link.abandon)
	o.link.close()
}

func (o *output) open(ctx context.Context, _ int, uses []use, lost driver.LostFunc) (driver.Stream, error) {
	b, err := o.eng.backend()
	if err != nil {
		return nil, err
	}
	return b.OpenOutput(ctx, driver.OutputConfig{
		DeviceID: uses[0].id,
		Channels: 2,
		Buffer:   o.eng.cfg.OutputBuffer,
		Render:   o.render,
		OnLost:   lost,
	})
}

func (o *output) render(dst []float32) {
	o.mixing.Store(true)
	if o.resting.Load() {
		clear(dst)
	} else {
		o.mixer.mix(dst)
	}
	o.mixing.Store(false)
	if o.eng.sync {
		signal(o.link.wake)
	}
}

func (o *output) flow(on bool) {
	if on {
		o.resting.Store(false)
	}
	o.mixer.flow(on)
}

// rest makes callbacks consume nothing, since what they still queue is dropped
// when the stream stops. Unless it must, it refuses if something plays after
// all, or may have been taken by a callback just now.
func (o *output) rest(must bool) bool {
	o.resting.Store(true)
	if must {
		return true
	}
	if !o.mixing.Load() {
		if o.active, _ = o.mixer.tick(); !o.active {
			return true
		}
	}
	o.resting.Store(false)
	return false
}

// lag is what the device has yet to play. If the driver does not know, its
// queue is taken to be full.
func (o *output) lag() (int64, bool) {
	if !o.mixer.flowing.Load() {
		return 0, true
	}
	d, ok := o.link.lag()
	if !ok {
		d = o.eng.cfg.OutputBuffer
	}
	return toFrames(d), ok
}

func (o *output) tick() time.Duration {
	m := o.mixer
	active, live := m.tick()
	o.active = active
	if !m.flowing.Load() {
		return 0
	}
	if active {
		lag, _ := m.lag()
		o.until = m.mixed.Load() + lag + hold
	}
	if live {
		return 5 * time.Millisecond
	}
	return 20 * time.Millisecond
}

func (o *output) wants() bool {
	return o.active || o.mixer.flowing.Load() && o.mixer.mixed.Load() < o.until
}

// delay puts off the start until something can be heard at once. A device fills
// its queue when it starts, and silence in there would delay the sound. A slow
// source is not waited for long.
func (o *output) delay() time.Duration {
	const patience = 100 * time.Millisecond
	some, late := o.mixer.gate != nil, false
	o.mixer.each(func(p *Player) {
		switch p.prepared() {
		case ready:
			some = true
		case notYet:
			late = true
		}
	})
	if !some && late {
		if o.asked.IsZero() {
			o.asked = time.Now()
		}
		if left := patience - time.Since(o.asked); left > 0 {
			return left
		}
	}
	o.asked = time.Time{}
	return 0
}

// dropClips drops clips, which would make no sense when a device turns up later.
func (o *output) dropClips(err error) {
	o.mixer.each(func(p *Player) {
		if p.oneShot {
			p.finish(0, err)
		}
	})
}

// gone pauses what plays, since nothing will consume it.
func (o *output) gone(err error) {
	o.dropClips(err)
	o.mixer.each((*Player).Pause)
}
