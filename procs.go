package ggau

import (
	"runtime"
	"sync"
)

// A driver's callback can only enter Go when one of the GOMAXPROCS slots is
// free, so while a session is open there are two more of them. The number
// belongs to the process, and so does this state.
var procs = procRaiser{
	get:   func() int { return runtime.GOMAXPROCS(0) },
	set:   func(n int) { runtime.GOMAXPROCS(n) },
	reset: runtime.SetDefaultGOMAXPROCS,
}

const extraProcs = 2

type procRaiser struct {
	get   func() int
	set   func(int)
	reset func()

	mu     sync.Mutex
	users  int
	before int
	raised int
	normal bool // before was Go's default
}

// raise adds slots for the first user. The returned function gives them back
// after the last one.
func (r *procRaiser) raise() (lower func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.users++; r.users == 1 {
		// Go does not tell whether the app chose the number. Setting the
		// default and comparing does.
		r.before = r.get()
		r.reset()
		r.normal = r.get() == r.before
		r.raised = r.before + extraProcs
		r.set(r.raised)
	}
	return sync.OnceFunc(r.lower)
}

func (r *procRaiser) lower() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.users--; r.users > 0 || r.get() != r.raised {
		return // still needed, or the app has changed it since
	}
	if r.normal {
		r.reset() // a plain number would stop Go from adjusting it
	} else {
		r.set(r.before)
	}
}
