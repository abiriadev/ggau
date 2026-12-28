package ggau

import (
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/ebitengine/purego"
)

// TestLateness measures how late a goroutine that waits 5 ms at a time runs
// while every core computes, 20 seconds long. GGAU_LATENESS_TEST names the case:
// plain, lock (its own thread), qos (that thread at user-interactive priority),
// usleep (its own thread, sleeping in the kernel) or qos-usleep.
//
// On an M5 Ultra with 30 cores, three rounds, the latest was 9 to 19 ms for
// plain, 36 to 74 ms for lock, 31 to 80 ms for qos, 5 to 10 ms for usleep and
// 11 to 21 ms for qos-usleep.
func TestLateness(t *testing.T) {
	kind := os.Getenv("GGAU_LATENESS_TEST")
	if kind == "" {
		t.Skip("set GGAU_LATENESS_TEST")
	}
	lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW)
	if err != nil {
		t.Fatal(err)
	}
	var qos func(class uint32, rel int32) int32
	var usleep func(us uint32) int32
	purego.RegisterLibFunc(&qos, lib, "pthread_set_qos_class_self_np")
	purego.RegisterLibFunc(&usleep, lib, "usleep")

	defer procs.raise()()
	quit := make(chan struct{})
	defer close(quit)
	for range runtime.NumCPU() {
		go func() {
			x := uint64(1)
			for {
				for range 1 << 20 {
					x = x*6364136223846793005 + 1442695040888963407
				}
				select {
				case <-quit:
					return
				default:
				}
			}
		}()
	}
	out := make(chan []time.Duration)
	go func() {
		if kind == "qos" || kind == "qos-usleep" {
			runtime.LockOSThread()
			if e := qos(0x21, 0); e != 0 {
				t.Error("qos:", e)
			}
		}
		if kind == "lock" || kind == "usleep" {
			runtime.LockOSThread()
		}
		var late []time.Duration
		timer := time.NewTimer(0)
		never := make(chan struct{})
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); {
			due := time.Now().Add(5 * time.Millisecond)
			if kind == "usleep" || kind == "qos-usleep" {
				usleep(5000)
			} else {
				timer.Reset(5 * time.Millisecond)
				select {
				case <-timer.C:
				case <-never:
				}
			}
			late = append(late, time.Since(due))
		}
		out <- late
	}()
	late := <-out
	slices.Sort(late)
	at := func(q float64) time.Duration { return late[int(q*float64(len(late)-1))].Round(10 * time.Microsecond) }
	over := func(d time.Duration) (n int) {
		for _, l := range late {
			if l > d {
				n++
			}
		}
		return n
	}
	t.Logf("%-10s n=%d p50=%v p99=%v p99.9=%v max=%v over 10ms: %d, over 20ms: %d",
		kind, len(late), at(.5), at(.99), at(.999), at(1), over(10*time.Millisecond), over(20*time.Millisecond))
}
