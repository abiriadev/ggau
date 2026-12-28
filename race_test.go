package ggau_test

import (
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggau"
	"github.com/ironpark/ggau/ggautest"
)

// TestEverythingAtOnce calls all public methods from many goroutines while
// devices come and go. The race detector does the checking.
func TestEverythingAtOnce(t *testing.T) {
	w := ggautest.NewWorld()
	w.SetBlocks(480, 100, 2000)
	w.AddSpeaker("s2")
	w.AddMicrophone("m2")
	eng := w.AsyncEngine(ggau.Config{})
	eng.Subscribe(func(ggau.Event) { eng.Level() })
	bus := ggau.NewBus("bus")
	shot := clip(t, constant(0.1, 3000), stereo)
	music := clip(t, constant(0.1, 3*rate), mono)
	call, err := eng.OpenSession(ctx, ggau.SessionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	stuck, _, release := blocked()
	defer release()
	eng.NewPlayer(stuck, ggau.OnBus(bus)).Play()

	players := []*ggau.Player{
		eng.NewPlayer(music.Source(), ggau.OnBus(bus)), eng.NewPlayer(music.Source()),
		eng.NewPlayer(&live{ahead: 20 * ms}), call.NewPlayer(&live{ahead: 20 * ms}, ggau.OnBus(bus)),
		call.NewPlayer(music.Source()),
	}
	const rounds = 300
	var wg sync.WaitGroup
	loop := func(n int, fn func(r *rand.Rand)) {
		for i := range n {
			wg.Go(func() {
				r := rand.New(rand.NewPCG(1, uint64(i)))
				for range rounds {
					fn(r)
				}
			})
		}
	}
	loop(8, func(r *rand.Rand) {
		p := players[r.IntN(len(players))]
		switch r.IntN(12) {
		case 0, 1, 2:
			p.Play()
		case 3:
			p.Pause()
		case 4:
			p.Seek(time.Duration(r.IntN(3500)) * ms)
		case 5:
			p.FadeTo(r.Float64(), time.Duration(r.IntN(50))*ms)
		case 6:
			p.SetVolume(p.Volume())
		case 7:
			p.Position()
			p.Duration()
		case 8:
			p.Done()
			p.Err()
			p.CanSeek()
			p.State()
		case 9:
			eng.Play(shot, ggau.OnBus(bus))
		case 10:
			bus.FadeTo(r.Float64(), time.Millisecond)
			bus.Level()
			bus.Volume()
		case 11:
			q := eng.NewPlayer(music.Source(), ggau.OnBus(bus))
			q.Play()
			q.Seek(time.Second)
			q.Close()
		}
	})
	loop(2, func(r *rand.Rand) {
		call.SetMuted(!call.Muted())
		call.Stats()
		call.Echo()
		call.InputLevel()
		call.OutputLevel()
		eng.Level()
		eng.Subscribe(func(ggau.Event) {})()
		call.Err()
		if r.IntN(50) == 0 {
			if rec, err := call.Record(ctx, &sink{}); err == nil && r.IntN(2) == 0 {
				wg.Go(func() { rec.Stop() })
				rec.Level()
				rec.Err()
			}
		}
	})
	loop(2, func(r *rand.Rand) {
		if r.IntN(20) != 0 {
			time.Sleep(time.Millisecond)
			return
		}
		rec, err := eng.Record(ctx, &sink{}, ggau.RecordConfig{Format: ggau.Format{SampleRate: 16000}})
		if err != nil {
			return
		}
		wg.Go(func() { rec.Stats(); rec.Level(); rec.Stop() })
		if r.IntN(2) == 0 {
			rec.Close()
		}
		rec.Stop()
	})
	loop(1, func(r *rand.Rand) {
		w.AdvanceFrames(1000)
		time.Sleep(time.Millisecond)
	})
	loop(1, func(r *rand.Rand) {
		time.Sleep(3 * time.Millisecond)
		switch r.IntN(8) {
		case 0:
			w.SetDefault([]string{"s1", "s2", "m2", "microphone"}[r.IntN(4)])
		case 1:
			w.Break("s2", errBroken)
		case 2:
			w.Remove("s1")
		case 3:
			w.AddSpeaker("s1")
		case 4:
			w.FailOpens(errBroken)
		case 5:
			eng.SetOutput([]string{"", "s2"}[r.IntN(2)])
		case 6:
			eng.Devices(ctx, ggau.Output)
		}
	})
	wg.Wait()
	for range 3 {
		wg.Go(func() { call.Close() })
		wg.Go(func() { eng.Close() })
	}
	wg.Wait()
	for _, p := range players {
		<-p.Done()
	}
}
