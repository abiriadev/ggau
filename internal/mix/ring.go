// Package mix holds the sample-processing parts shared by the engine and the
// voice package.
package mix

import "sync/atomic"

// Ring is a lock-free queue of samples between one writer and one reader.
type Ring struct {
	buf  []float32
	mask uint64
	_    [128]byte // a cache line on Apple silicon
	r    atomic.Uint64
	_    [128]byte
	w    atomic.Uint64
	_    [128]byte
}

// NewRing returns a ring holding at least n samples.
func NewRing(n int) *Ring {
	size := 1
	for size < n {
		size <<= 1
	}
	return &Ring{buf: make([]float32, size), mask: uint64(size - 1)}
}

// Cap is the number of samples the ring can hold.
func (q *Ring) Cap() int { return len(q.buf) }

// Len is the number of samples waiting. Either side may call it.
func (q *Ring) Len() int {
	r := q.r.Load() // before w, so the result is never negative
	return min(int(q.w.Load()-r), len(q.buf))
}

// Write copies as much of p as fits and returns the number of samples taken.
func (q *Ring) Write(p []float32) int {
	w := q.w.Load()
	n := min(len(p), len(q.buf)-int(w-q.r.Load()))
	at := int(w & q.mask)
	c := copy(q.buf[at:], p[:n])
	copy(q.buf, p[c:n])
	q.w.Store(w + uint64(n))
	return n
}

// Read fills as much of p as it can and returns the number of samples read.
func (q *Ring) Read(p []float32) int {
	r := q.r.Load()
	n := min(len(p), int(q.w.Load()-r))
	at := int(r & q.mask)
	c := copy(p[:n], q.buf[at:])
	copy(p[c:n], q.buf)
	q.r.Store(r + uint64(n))
	return n
}

// Discard drops up to n waiting samples. Only the reader may call it.
func (q *Ring) Discard(n int) int {
	r := q.r.Load()
	n = max(0, min(n, int(q.w.Load()-r)))
	q.r.Store(r + uint64(n))
	return n
}
