package coreaudio

import (
	"cmp"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
)

type backend struct {
	sys    *system
	closed atomic.Bool
}

// New returns the backend. It loads the system frameworks and opens no device.
func New() (driver.Backend, error) {
	sys, err := loadSystem()
	if err != nil {
		return nil, err
	}
	return &backend{sys: sys}, nil
}

func (*backend) Name() string { return "coreaudio" }

func (b *backend) Close() error {
	b.closed.Store(true)
	return nil
}

func (b *backend) Devices(ctx context.Context, kind driver.Kind) ([]driver.DeviceInfo, error) {
	if err := b.ready(ctx); err != nil {
		return nil, err
	}
	return b.sys.devices(kind)
}

func (b *backend) Watch(fn func()) (func(), error) {
	if err := b.ready(context.Background()); err != nil {
		return nil, err
	}
	w, err := b.sys.watch(fn,
		property{systemObject, propDevices, scopeGlobal},
		property{systemObject, propDefaultOutput, scopeGlobal},
		property{systemObject, propDefaultInput, scopeGlobal})
	if err != nil {
		return nil, err
	}
	return sync.OnceFunc(w.stop), nil
}

func (b *backend) OpenOutput(ctx context.Context, cfg driver.OutputConfig) (driver.Stream, error) {
	if err := b.ready(ctx); err != nil {
		return nil, err
	}
	if err := checkChannels(cfg.Channels); err != nil {
		return nil, err
	}
	return open(ctx, func() (driver.Stream, error) { return openOutput(b.sys, cfg) })
}

func (b *backend) OpenInput(ctx context.Context, cfg driver.InputConfig) (driver.Stream, error) {
	if cfg.Loopback {
		return nil, fmt.Errorf("coreaudio: recording what is played: %w", driver.ErrUnsupported)
	}
	if err := b.ready(ctx); err != nil {
		return nil, err
	}
	if err := checkChannels(cfg.Channels); err != nil {
		return nil, err
	}
	if err := b.sys.mic.authorize(ctx); err != nil {
		return nil, err
	}
	return open(ctx, func() (driver.Stream, error) { return openInput(b.sys, cfg) })
}

func (b *backend) OpenDuplex(ctx context.Context, cfg driver.DuplexConfig) (driver.Duplex, error) {
	if err := b.ready(ctx); err != nil {
		return nil, err
	}
	if err := checkChannels(cfg.OutputChannels); err != nil {
		return nil, err
	}
	if err := b.sys.mic.authorize(ctx); err != nil {
		return nil, err
	}
	return open(ctx, func() (driver.Duplex, error) { return openDuplex(b.sys, cfg) })
}

func (b *backend) ready(ctx context.Context) error {
	if b.closed.Load() {
		return driver.ErrClosed
	}
	return ctx.Err()
}

func checkChannels(n int) error {
	if n != 1 && n != 2 {
		return fmt.Errorf("coreaudio: %d channels: %w", n, driver.ErrUnsupported)
	}
	return nil
}

// open runs fn, which can take seconds, and returns early when ctx is
// canceled. A stream that opens after that is closed.
func open[S driver.Stream](ctx context.Context, fn func() (S, error)) (S, error) {
	type result struct {
		s   S
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := fn()
		done <- result{s, err}
	}()
	select {
	case r := <-done:
		return r.s, r.err
	case <-ctx.Done():
		go func() {
			if r := <-done; r.err == nil {
				r.s.Close()
			}
		}()
		var none S
		return none, ctx.Err()
	}
}

// frames converts a duration to frames at the stream rate.
func frames(d time.Duration) int {
	return int(d * driver.SampleRate / time.Second)
}

func duration(frames float64) time.Duration {
	return time.Duration(frames / driver.SampleRate * float64(time.Second))
}

func clamp[T cmp.Ordered](v, lo, hi T) T { return max(lo, min(v, hi)) }
