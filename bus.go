package ggau

import (
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// Bus is a group of players with a volume of its own, such as "music". A bus
// may carry players of the engine and of sessions at once.
type Bus struct {
	name string
	fade atomic.Pointer[fade]

	mu     sync.Mutex
	strips []*strip // one for each mixer that uses the bus
}

// NewBus returns a bus to put players on.
func NewBus(name string) *Bus {
	b := &Bus{name: name}
	b.fade.Store(newFade(1))
	return b
}

// Name is the name given to NewBus.
func (b *Bus) Name() string { return b.name }

// Volume is the volume the bus has or is fading to, ignoring Muted.
func (b *Bus) Volume() float64 { return b.fade.Load().vol }

// SetVolume changes the volume of all players on the bus. 1 is unchanged.
func (b *Bus) SetVolume(v float64) { b.FadeTo(v, 0) }

// FadeTo moves to a volume over the time d. With nothing playing on the bus
// the change is immediate.
func (b *Bus) FadeTo(v float64, d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	busy := false
	for _, s := range b.strips {
		busy = busy || s.busy.Load()
	}
	if !busy {
		d = 0
	}
	b.fade.Store(b.fade.Load().then(v, d))
}

// Muted reports whether the bus is muted.
func (b *Bus) Muted() bool { return b.fade.Load().muted }

// SetMuted silences or restores the bus with a short ramp, keeping Volume.
func (b *Bus) SetMuted(m bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fade.Store(b.fade.Load().mute(m))
}

// Level is the loudness of the bus after its volume.
func (b *Bus) Level() (sum Level) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.strips {
		l := s.level.level()
		for c := range l.Peak {
			sum.Peak[c] = max(sum.Peak[c], l.Peak[c])
			sum.RMS[c] = float32(math.Hypot(float64(sum.RMS[c]), float64(l.RMS[c])))
		}
	}
	return sum
}

func (b *Bus) attach(s *strip) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.strips = append(b.strips, s)
}

func (b *Bus) detach(s *strip) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, t := range b.strips {
		if t == s {
			b.strips = append(b.strips[:i:i], b.strips[i+1:]...)
			return
		}
	}
}
