package wasapi

import "testing"

func TestHub(t *testing.T) {
	settled := make(chan struct{})
	h := newHub(func() { settled <- struct{}{} })
	defer h.close()

	var a, b int
	var removeB func()
	h.add(func() {
		a++
		removeB() // before b is called
	})
	removeB = h.add(func() { b++ })
	h.poke()
	<-settled
	h.poke()
	<-settled
	if a != 2 || b != 0 {
		t.Errorf("called %d and %d times, want 2 and 0", a, b)
	}
}

func TestHubCoalesces(t *testing.T) {
	entered, resume := make(chan struct{}), make(chan struct{})
	h := newHub(func() {})
	h.add(func() {
		entered <- struct{}{}
		<-resume
	})
	h.poke()
	<-entered
	for range 100 {
		h.poke() // never blocks
	}
	resume <- struct{}{}
	<-entered
	if len(h.pending) != 0 {
		t.Error("changes during a call were not merged")
	}
	h.close()
	resume <- struct{}{}
}
