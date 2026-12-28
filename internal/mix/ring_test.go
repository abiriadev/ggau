package mix

import (
	"math/rand/v2"
	"runtime"
	"slices"
	"sync"
	"testing"
)

func TestRingCap(t *testing.T) {
	for n, want := range map[int]int{-1: 1, 0: 1, 1: 1, 2: 2, 3: 4, 960: 1024, 1024: 1024} {
		if got := NewRing[float32](n).Cap(); got != want {
			t.Errorf("NewRing(%d).Cap() = %d, want %d", n, got, want)
		}
	}
}

// The ring must behave like a bounded slice queue.
func TestRingModel(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	for _, size := range []int{1, 8, 64} {
		q := NewRing[float32](size)
		var model []float32
		next := float32(0)
		for range 20000 {
			n := rnd.IntN(size + 4)
			switch rnd.IntN(5) {
			case 0, 1:
				p := make([]float32, n)
				for i := range p {
					p[i] = next + float32(i)
				}
				got, want := q.Write(p), min(n, size-len(model))
				if got != want {
					t.Fatalf("Write took %d, want %d", got, want)
				}
				model = append(model, p[:got]...)
				next += float32(got)
			case 2, 3:
				p := make([]float32, n)
				got := q.Read(p)
				if got != min(n, len(model)) || !slices.Equal(p[:got], model[:got]) {
					t.Fatalf("Read gave %v, want the start of %v", p[:got], model)
				}
				model = model[got:]
			case 4:
				n -= 2 // sometimes negative
				if got, want := q.Discard(n), max(0, min(n, len(model))); got != want {
					t.Fatalf("Discard(%d) = %d, want %d", n, got, want)
				} else {
					model = model[got:]
				}
			}
			if q.Len() != len(model) {
				t.Fatalf("Len = %d, want %d", q.Len(), len(model))
			}
		}
	}
}

func TestRingConcurrent(t *testing.T) {
	const total = 1 << 18 // exact in float32
	q := NewRing[float32](256)
	var wg sync.WaitGroup
	wg.Go(func() {
		p := make([]float32, 100)
		for sent := 0; sent < total; {
			k := min(len(p), total-sent)
			for i := range k {
				p[i] = float32(sent + i)
			}
			n := q.Write(p[:k])
			if n == 0 {
				runtime.Gosched()
			}
			sent += n
			if l := q.Len(); l < 0 || l > q.Cap() {
				t.Errorf("writer saw Len %d", l)
				return
			}
		}
	})
	p := make([]float32, 77)
	for at := 0; at < total; {
		n := q.Read(p)
		for i, v := range p[:n] {
			if v != float32(at+i) {
				t.Fatalf("sample %d is %v", at+i, v)
			}
		}
		at += n
		if n == 0 {
			runtime.Gosched()
		} else {
			at += q.Discard(3)
		}
		if l := q.Len(); l < 0 || l > q.Cap() {
			t.Fatalf("reader saw Len %d", l)
		}
	}
	wg.Wait()
}

func TestRingPushPeek(t *testing.T) {
	q := NewRing[int](4)
	if _, ok := q.Peek(); ok {
		t.Fatal("empty ring peek succeeded")
	}
	for i := range 4 {
		if !q.Push(i + 10) {
			t.Fatalf("push %d failed", i)
		}
	}
	if q.Push(99) {
		t.Fatal("push succeeded on full ring")
	}
	for i := range 4 {
		v, ok := q.Peek()
		if !ok || v != i+10 {
			t.Fatalf("peek %d = (%d, %v)", i, v, ok)
		}
		if q.Discard(1) != 1 {
			t.Fatalf("discard %d failed", i)
		}
	}
	if _, ok := q.Peek(); ok {
		t.Fatal("drained ring peek succeeded")
	}
}
