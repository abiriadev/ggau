package ggau_test

import (
	"os"
	"testing"
	"time"

	"github.com/ironpark/ggau"
)

// TestSystemOutput plays silence on the default device: GGAU_DEVICE_TEST=1.
func TestSystemOutput(t *testing.T) {
	if os.Getenv("GGAU_DEVICE_TEST") == "" {
		t.Skip("set GGAU_DEVICE_TEST=1 to use the real speaker, silently")
	}
	eng := ggau.New(ggau.Config{})
	eng.Subscribe(func(e ggau.Event) { t.Logf("event %T %+v", e, e) })
	defer eng.Close()
	list, err := eng.Devices(ctx, ggau.Output)
	t.Log(len(list.Devices), "outputs", err)
	if len(list.Devices) == 0 {
		t.Skip("there is no output device")
	}
	p := eng.NewPlayer(clip(t, make([]float32, 2*rate), mono).Source())
	defer p.Close()
	for range 2 {
		begin := time.Now()
		p.Play()
		for range 5 {
			time.Sleep(200 * ms)
			pos, ok := p.Position()
			t.Logf("after %v: position %v, known %v", time.Since(begin).Round(ms), pos.Round(ms), ok)
		}
		p.Seek(1500 * ms)
		select {
		case <-p.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("did not end")
		}
		t.Logf("done after %v: %v", time.Since(begin).Round(ms), p.Err())
		time.Sleep(time.Second) // the device stops, and starts again
	}
}
