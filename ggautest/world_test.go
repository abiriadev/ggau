package ggautest_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggau"
	"github.com/ironpark/ggau/ggautest"
)

func Example() {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()

	click, _ := ggau.NewClip([]float32{0.5, 0.25}, ggau.Format{SampleRate: 48000, Channels: 1})
	eng.Play(click)
	w.AdvanceFrames(3)
	fmt.Println(w.Speaker("").Take())
	// Output: [0.5 0.5 0.25 0.25 0 0]
}

type counter struct{ sizes []int }

func (c *counter) Start(ggau.Format) error { return nil }
func (c *counter) Close() error            { return nil }
func (c *counter) WriteBlock(b ggau.Block) error {
	c.sizes = append(c.sizes, len(b.Samples))
	return nil
}

func TestBlocksAndClock(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	w.SetBlocks(100, 7)
	c := &counter{}
	r, err := eng.Record(context.Background(), c, ggau.RecordConfig{})
	if err != nil {
		t.Fatal(err)
	}
	begin := w.Now()
	w.AdvanceFrames(210)
	if want := []int{100, 7, 100, 3}; !slices.Equal(c.sizes, want) {
		t.Fatal(c.sizes)
	}
	for range 48000 {
		w.Advance(time.Millisecond / 48) // a frame, less a bit
	}
	if d := w.Now().Sub(begin); d < time.Second+4*time.Millisecond || d > time.Second+5*time.Millisecond {
		t.Fatal("clock moved by", d)
	}
	if _, err := r.Stop(); err != nil {
		t.Fatal(err)
	}
}

func TestDevicesComeAndGo(t *testing.T) {
	w := ggautest.NewWorld()
	w.AddSpeaker("b")
	if w.Speaker("microphone") != nil || w.Microphone("b") != nil || w.Speaker("c") != nil {
		t.Fatal("found a device that is not there")
	}
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	defaultOutput := func() (id string) {
		list, err := eng.Devices(context.Background(), ggau.Output)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range list.Devices {
			if d.Default {
				id += d.ID
			}
		}
		return id
	}
	if d := defaultOutput(); d != "speaker" {
		t.Fatal(d)
	}
	w.Remove("speaker")
	if d := defaultOutput(); d != "b" {
		t.Fatal(d)
	}
	w.Remove("b")
	if w.Speaker("") != nil {
		t.Fatal("a speaker is left")
	}
}

func TestDenyMicrophone(t *testing.T) {
	w := ggautest.NewWorld()
	w.DenyMicrophone(true)
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	_, err := eng.OpenSession(context.Background(), ggau.SessionConfig{KeepProcs: true})
	if !errors.Is(err, ggau.ErrPermission) {
		t.Fatal(err)
	}
	p := eng.NewPlayer(silence{})
	p.Play() // speakers need no permission
	if !w.Speaker("").Running() {
		t.Fatal("cannot play")
	}
}

type silence struct{}

func (silence) Format() ggau.Format { return ggau.Format{SampleRate: 48000, Channels: 2} }
func (silence) ReadFrames(_ context.Context, dst []float32) (int, error) {
	clear(dst)
	return len(dst) / 2, nil
}

// mover is live, so that it is read in the middle of a callback.
type mover struct {
	silence
	move func()
}

func (mover) MaxReadAhead() time.Duration { return 0 }
func (m mover) ReadFrames(ctx context.Context, dst []float32) (int, error) {
	m.move()
	for i := range dst {
		dst[i] = 0.5
	}
	return len(dst) / 2, nil
}

// TestMoveDuringCallback changes the default device while a stream that
// follows it is being served.
func TestMoveDuringCallback(t *testing.T) {
	w := ggautest.NewWorld()
	w.SetFollow(true)
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	var ids []string
	eng.NewPlayer(mover{move: func() {
		id := fmt.Sprint("speaker ", len(ids))
		ids = append(ids, id)
		w.AddSpeaker(id)
		w.SetDefault(id)
	}}).Play()
	w.AdvanceFrames(3 * 480)
	if len(ids) != 3 {
		t.Fatal(ids)
	}
	// Each block was played where the stream was when it began.
	for i, id := range append([]string{"speaker"}, ids...) {
		out := w.Speaker(id).Take()
		loud := 0
		for _, v := range out {
			if v == 0.5 {
				loud++
			}
		}
		if want := 960; i < 3 && loud != want || i == 3 && loud != 0 {
			t.Fatalf("%s played %d samples", id, loud)
		}
	}
}
