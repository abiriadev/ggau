package wasapi

import (
	"fmt"
	"sync/atomic"

	"github.com/ironpark/ggau/internal/driver"
)

// echo controls the echo cancellation of a capture stream. IAudioEffectsManager
// exists from build 22000 and IAcousticEchoCancellationControl from 22621;
// before that the OS may cancel echo but does not say so.
type echo struct {
	mode    driver.EchoMode
	state   atomic.Int32
	stale   atomic.Bool // the OS reported a change
	err     error       // from the last update
	effects *iEffects
	sink    *sink
}

// open asks for the wanted mode and fails if a required one is not in effect.
// output is the device whose sound to cancel, and wake makes the stream's
// thread call refresh.
func (e *echo) open(c *iClient, output string, wake func()) error {
	if e.mode != driver.EchoOff {
		// Not every endpoint that cancels echo lets the reference be chosen.
		// Without a choice Windows takes the default output.
		if ctl, err := service[iEchoControl](c, &iidIEchoControl, "IAcousticEchoCancellationControl"); err == nil {
			ctl.setReference(output)
			release(&ctl)
		}
	}
	m, err := service[iEffects](c, &iidIAudioEffectsManager, "IAudioEffectsManager")
	if err == nil {
		e.effects = m
		s := newSink(&iidIEffectsChangedClient, func() {
			e.stale.Store(true)
			wake()
		})
		if m.register(s) == nil {
			e.sink = s
		} else {
			s.release()
		}
		e.apply()
		err = e.err
	}
	if deviceGone(err) {
		return err // not a reason to say that echo cannot be canceled
	}
	if e.mode == driver.EchoRequired && e.current() != driver.EchoOn {
		return fmt.Errorf("wasapi: echo cancellation is not known to be on: %w", driver.ErrUnsupported)
	}
	return nil
}

func (e *echo) close() {
	if e.sink != nil {
		e.sink.retire(e.effects.unregister(e.sink))
		e.sink = nil
	}
	release(&e.effects)
}

func (e *echo) current() driver.EchoState { return driver.EchoState(e.state.Load()) }

// apply switches the effect if it is not as wanted and may be switched.
func (e *echo) apply() {
	state, settable := e.update()
	var want int
	switch {
	case !settable:
		return
	case state == driver.EchoDisabled && e.mode != driver.EchoOff:
		want = effectOn
	case state == driver.EchoOn && e.mode == driver.EchoOff:
		want = effectOff
	default:
		return
	}
	// Whether it worked shows in the state.
	e.effects.set(effectEchoCancellation, want)
	e.update()
}

// update reads the state from the OS.
func (e *echo) update() (state driver.EchoState, settable bool) {
	if e.effects == nil {
		return driver.EchoUnknown, false
	}
	var list []audioEffect
	if list, e.err = e.effects.list(); e.err == nil {
		state, settable = echoState(list)
	}
	e.state.Store(int32(state)) // EchoUnknown after an error
	return state, settable
}

func (e *echo) refresh() {
	if e.stale.Swap(false) {
		e.update()
	}
}
