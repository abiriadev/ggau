package wasapi

import (
	"runtime"
	"sync"
	"time"

	"github.com/ironpark/ggau/internal/driver"
)

// closeLimit bounds how long closing waits for the keeper's thread, which hangs
// if the audio service does. It then cleans up whenever it gets to.
const closeLimit = 2 * time.Second

// keeper keeps something registered on a thread of its own, which is started by
// the first ask. Nobody has to wait for it.
type keeper struct {
	register func() (undo func(), err error) // both run on the thread
	after    func()                          // called after each registration
	maxAge   time.Duration                   // when an ask renews it unasked
	limit    time.Duration                   // how long close waits

	signal chan struct{}
	stop   chan struct{}
	done   chan struct{}

	mu      sync.Mutex
	started bool
	closed  bool
	renew   bool
	waiting []chan error
}

func newKeeper(maxAge time.Duration, register func() (func(), error), after func()) *keeper {
	return &keeper{
		register: register, after: after, maxAge: maxAge, limit: closeLimit,
		signal: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}),
	}
}

// ask sees to it that there is a registration, and a new one if renew is set.
// It returns at once; the outcome is sent on the channel.
func (k *keeper) ask(renew bool) <-chan error {
	c := make(chan error, 1)
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		c <- driver.ErrClosed
		return c
	}
	k.renew = k.renew || renew
	k.waiting = append(k.waiting, c)
	if !k.started {
		k.started = true
		go k.run()
	}
	select {
	case k.signal <- struct{}{}:
	default:
	}
	return c
}

func (k *keeper) run() {
	defer close(k.done)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var undo func()
	var since time.Time
	for {
		select {
		case <-k.signal:
		case <-k.stop:
		}
		renew, waiting := k.take()
		select {
		case <-k.stop: // even if there was a signal
			if undo != nil {
				undo()
			}
			for _, c := range waiting {
				c <- driver.ErrClosed
			}
			return
		default:
		}
		var err error
		if undo == nil || renew || time.Since(since) > k.maxAge {
			var next func()
			if next, err = k.register(); err == nil {
				// The old one goes last, so that no change falls in between.
				if undo != nil {
					undo()
				}
				undo, since = next, time.Now()
				k.after()
			} else {
				k.mu.Lock()
				k.renew = true // by the next ask
				k.mu.Unlock()
			}
		}
		for _, c := range waiting {
			c <- err
		}
	}
}

func (k *keeper) take() (renew bool, waiting []chan error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	renew, waiting = k.renew, k.waiting
	k.renew, k.waiting = false, nil
	return renew, waiting
}

// close must be called once.
func (k *keeper) close() {
	k.mu.Lock()
	k.closed = true
	started := k.started
	k.mu.Unlock()
	close(k.stop)
	if !started {
		return
	}
	select {
	case <-k.done:
	case <-time.After(k.limit):
	}
}
