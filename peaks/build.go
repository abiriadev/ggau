package peaks

import (
	"context"
	"fmt"
	"io"

	"github.com/ironpark/ggau"
)

// Job is a Peaks being built in the background.
type Job struct {
	peaks  *Peaks
	total  int64
	known  bool
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

// Build reads src to its end in a goroutine of its own. src must not be the
// one a player uses, and the Job does not close it. Canceling ctx stops the
// Job like Cancel.
func Build(ctx context.Context, src ggau.Source, cfg Config) *Job {
	ctx, cancel := context.WithCancel(ctx)
	j := &Job{peaks: New(cfg), cancel: cancel, done: make(chan struct{})}
	if s, ok := src.(ggau.Sized); ok {
		j.total, j.known = s.Frames()
	}
	go func() {
		defer close(j.done)
		defer cancel()
		j.err = fill(ctx, j.peaks, src)
	}()
	return j
}

// Peaks is what has been built so far. It may be read at once. After an error
// or Cancel it keeps the part that was read, and its Complete stays false.
func (j *Job) Peaks() *Peaks { return j.peaks }

// Progress is the number of frames read and, if the source knows it, the total.
func (j *Job) Progress() (frames, total int64, known bool) {
	return j.peaks.Frames(), j.total, j.known
}

// Cancel stops the Job soon. It does not wait; Done tells when src is free.
func (j *Job) Cancel() { j.cancel() }

// Done is closed when the Job has ended and no longer uses the source.
func (j *Job) Done() <-chan struct{} { return j.done }

// Err is why the Job ended: nil if it is complete or still running.
func (j *Job) Err() error {
	select {
	case <-j.done:
		return j.err
	default:
		return nil
	}
}

func fill(ctx context.Context, p *Peaks, src ggau.Source) error {
	f := src.Format()
	if err := p.Start(f); err != nil {
		return err
	}
	buf := make([]float32, 8192*f.Channels)
	for idle := 0; idle < 100; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := src.ReadFrames(ctx, buf)
		if n < 0 || n*f.Channels > len(buf) {
			return fmt.Errorf("peaks: source returned %d frames", n)
		}
		p.append(buf[:n*f.Channels], f.Channels)
		if err == io.EOF {
			return p.Close()
		}
		if err != nil {
			return err
		}
		if idle++; n > 0 {
			idle = 0
		}
	}
	return io.ErrNoProgress
}
