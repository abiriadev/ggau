// Package mix holds the sample-processing parts shared by the engine and the
// voice package.
package mix

import "sync/atomic"

// Ring is a lock-free queue between one writer and one reader.
type Ring[T any] struct {
	buf  []T
	mask uint64
	_    [128]byte // a cache line on Apple silicon
	r    atomic.Uint64
	_    [128]byte
	w    atomic.Uint64
	_    [128]byte
}

// NewRing returns a ring holding at least n elements.
func NewRing[T any](n int) *Ring[T] {
	size := 1
	for size < n {
		size <<= 1
	}
	return &Ring[T]{buf: make([]T, size), mask: uint64(size - 1)}
}

// Cap is the number of elements the ring can hold.
func (q *Ring[T]) Cap() int { return len(q.buf) }

// Len is the number of elements waiting. Either side may call it.
func (q *Ring[T]) Len() int {
	r := q.r.Load() // before w, so the result is never negative
	return min(int(q.w.Load()-r), len(q.buf))
}

// Write copies as much of p as fits and returns the number of elements taken.
func (q *Ring[T]) Write(p []T) int {
	w := q.w.Load()
	n := min(len(p), len(q.buf)-int(w-q.r.Load()))
	at := int(w & q.mask)
	c := copy(q.buf[at:], p[:n])
	copy(q.buf, p[c:n])
	q.w.Store(w + uint64(n))
	return n
}

// Push appends one element and reports whether there was room.
func (q *Ring[T]) Push(v T) bool {
	w := q.w.Load()
	if int(w-q.r.Load()) >= len(q.buf) {
		return false
	}
	q.buf[w&q.mask] = v
	q.w.Store(w + 1)
	return true
}

// Read fills as much of p as it can and returns the number of elements read.
func (q *Ring[T]) Read(p []T) int {
	r := q.r.Load()
	n := min(len(p), int(q.w.Load()-r))
	at := int(r & q.mask)
	c := copy(p[:n], q.buf[at:])
	copy(p[c:n], q.buf)
	q.r.Store(r + uint64(n))
	return n
}

// Peek returns the next unread element without consuming it.
func (q *Ring[T]) Peek() (v T, ok bool) {
	r := q.r.Load()
	if r == q.w.Load() {
		return v, false
	}
	return q.buf[r&q.mask], true
}

// Discard drops up to n waiting elements. Only the reader may call it.
func (q *Ring[T]) Discard(n int) int {
	r := q.r.Load()
	n = max(0, min(n, int(q.w.Load()-r)))
	q.r.Store(r + uint64(n))
	return n
}
