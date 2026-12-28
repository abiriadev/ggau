package wasapi

import (
	"errors"
	"testing"
	"time"

	"github.com/ironpark/ggau/internal/driver"
)

// registry records what a keeper does, on the keeper's thread.
type registry struct {
	next  int
	live  map[int]bool
	most  int // live at one time
	after int
	err   error
}

func (r *registry) register() (func(), error) {
	if r.err != nil {
		return nil, r.err
	}
	id := r.next
	r.next++
	r.live[id] = true
	r.most = max(r.most, len(r.live))
	return func() { delete(r.live, id) }, nil
}

// Waiting for an answer orders the test after the keeper's thread.
func TestKeeper(t *testing.T) {
	r := &registry{live: map[int]bool{}}
	k := newKeeper(time.Hour, r.register, func() { r.after++ })
	must(t, <-k.ask(false))
	must(t, <-k.ask(false))
	if r.next != 1 || r.after != 1 {
		t.Errorf("%d registrations and %d calls after, want 1 and 1", r.next, r.after)
	}
	must(t, <-k.ask(true))
	if !r.live[1] || len(r.live) != 1 || r.most != 2 || r.after != 2 {
		t.Errorf("after a renewal: %+v, want the new one, made before the old one ended", r)
	}

	r.err = errors.New("the service is down")
	if err := <-k.ask(true); err != r.err {
		t.Errorf("failed renewal = %v", err)
	}
	if !r.live[1] {
		t.Error("the old registration was given up for nothing")
	}
	r.err = nil
	must(t, <-k.ask(false)) // makes up for it
	if !r.live[2] || len(r.live) != 1 {
		t.Errorf("after a failure: %+v", r)
	}

	k.close()
	if len(r.live) != 0 {
		t.Error("still registered after close")
	}
	if err := <-k.ask(true); !errors.Is(err, driver.ErrClosed) {
		t.Errorf("ask after close = %v", err)
	}
}

func TestKeeperRenewsOldRegistration(t *testing.T) {
	r := &registry{live: map[int]bool{}}
	k := newKeeper(-1, r.register, func() {})
	must(t, <-k.ask(false))
	must(t, <-k.ask(false))
	if r.next != 2 || len(r.live) != 1 {
		t.Errorf("%+v, want a second registration alone", r)
	}
	k.close()
}

// A registration that hangs holds up nobody who does not wait for it.
func TestKeeperHang(t *testing.T) {
	entered, resume, undone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	k := newKeeper(time.Hour, func() (func(), error) {
		close(entered)
		<-resume
		return func() { close(undone) }, nil
	}, func() {})
	k.limit = 0
	first := k.ask(false)
	<-entered
	second := k.ask(true)
	k.close()
	close(resume)
	<-undone
	must(t, <-first)
	if err := <-second; !errors.Is(err, driver.ErrClosed) {
		t.Errorf("second ask = %v", err)
	}
	<-k.done
}

func TestKeeperNeverStarted(t *testing.T) {
	newKeeper(time.Hour, nil, nil).close()
}
