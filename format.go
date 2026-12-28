package ggau

import (
	"context"
	"time"
)

// Format is the layout of interleaved float32 audio.
type Format struct {
	SampleRate int
	Channels   int // 1 or 2
}

// Source produces audio. A Source is used by one player at a time and its
// methods are never called concurrently.
type Source interface {
	Format() Format
	// ReadFrames fills dst, whose length is a multiple of the channel count,
	// and returns the number of frames written. Like io.Reader it may return
	// n > 0 together with an error, and ends with io.EOF. It must return soon
	// after ctx is canceled.
	ReadFrames(ctx context.Context, dst []float32) (n int, err error)
}

// Seeker is a Source that can move to a frame, counted at its own rate.
type Seeker interface {
	// CanSeek tells whether SeekFrame works, for a Source where that depends
	// on what it reads from. The answer must not change.
	CanSeek() bool
	SeekFrame(ctx context.Context, frame int64) error
}

// Sized is a Source that may know its length in frames.
type Sized interface {
	Frames() (n int64, known bool)
}

// Live is a Source of real-time audio, such as the far end of a call. A player
// never reads further ahead of the output than MaxReadAhead, and drops what
// piled up while the device was away. A Live source returns silence, rather
// than blocking, while it has nothing to play.
type Live interface {
	MaxReadAhead() time.Duration
}

// Sink consumes audio, such as a file writer or a call's encoder. See Tee to
// use several. Its methods are never called concurrently. The engine calls them from a goroutine of the
// Sink's own, so they may block; blocking for long loses audio.
type Sink interface {
	// Start is called once, before any block, when the format is known.
	Start(Format) error
	WriteBlock(Block) error
	// Close is called exactly once, also when Start failed.
	Close() error
}

// Block is one run of captured audio.
type Block struct {
	Samples []float32 // valid until WriteBlock returns; must not be changed
	Frame   int64     // first frame's position in the stream, counting lost frames; never restarts
	Gap     int64     // frames lost just before this block, also while the device was reopened
	Time    time.Time // when the first frame was captured; zero if unknown
	Epoch   int       // grows by one each time the device is reopened
}
