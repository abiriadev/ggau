// Package driver is the contract between the engine and the platform audio
// drivers. Every stream speaks interleaved float32 at 48 kHz with one or two
// channels; a driver converts to and from the device's own format, preferably
// with the converter the OS provides.
package driver

import (
	"context"
	"errors"
	"time"
)

// SampleRate is the rate of every stream.
const SampleRate = 48000

var (
	ErrNoDevice    = errors.New("audio device not found")
	ErrPermission  = errors.New("audio permission denied")
	ErrBlocked     = errors.New("audio blocked until user interaction")
	ErrBusy        = errors.New("audio device in use")
	ErrUnsupported = errors.New("audio feature not supported")
	// ErrDeviceChanged is the OnLost cause when opening the stream again is
	// likely to work: the default device moved and the stream did not follow,
	// the device changed its format, or the audio service restarted.
	ErrDeviceChanged = errors.New("audio device changed")
	ErrClosed        = errors.New("audio stream closed")
)

type Kind int

const (
	Output Kind = iota
	Input
)

type DeviceInfo struct {
	// ID is stable across restarts where the OS allows it.
	ID      string
	Name    string
	Kind    Kind
	Default bool
}

// Backend is one platform audio system. Its methods may be called from any
// goroutine. Neither creating a Backend nor calling Devices may show a
// permission prompt.
type Backend interface {
	Name() string
	Devices(ctx context.Context, kind Kind) ([]DeviceInfo, error)
	// Watch calls fn, from any goroutine, when the set of devices or a default
	// device may have changed. fn must not block. A backend that cannot tell
	// returns ErrUnsupported.
	Watch(fn func()) (stop func(), err error)
	// OpenOutput, OpenInput and OpenDuplex return a stopped stream. A canceled
	// ctx makes them return early; a stream that opens after that is closed by
	// the driver.
	OpenOutput(ctx context.Context, cfg OutputConfig) (Stream, error)
	OpenInput(ctx context.Context, cfg InputConfig) (Stream, error)
	OpenDuplex(ctx context.Context, cfg DuplexConfig) (Duplex, error)
	Close() error
}

// DeviceLister is optionally implemented by a Backend whose device lists may be
// incomplete until permission is granted, as in web browsers.
type DeviceLister interface {
	ListDevices(ctx context.Context, kind Kind) (devices []DeviceInfo, incomplete bool, err error)
}

// A stream opened without a device ID follows the default device. When that
// changes, also while the stream is being opened, the driver moves the stream
// or calls OnLost with ErrDeviceChanged; the engine does not watch for it.

// RenderFunc fills dst completely. The driver calls it from one thread at a
// time. It neither blocks nor allocates, so it is safe on a real-time thread.
type RenderFunc func(dst []float32)

// Captured is one run of recorded frames.
type Captured struct {
	Samples []float32 // valid during the call only
	Gap     int64     // frames known to be lost just before Samples
	Time    time.Time // when the first frame was captured; zero if unknown
}

// CaptureFunc has the same rules as RenderFunc.
type CaptureFunc func(Captured)

// LostFunc reports, at most once and from any goroutine, that a stream stopped
// on its own. The driver makes no Render or Capture call after it. The owner
// still calls Close, possibly from inside this call. A stream that is lost
// while stopped may report it here or fail the next Start. It must not block:
// Close may or may not wait for it.
type LostFunc func(err error)

type OutputConfig struct {
	DeviceID string // empty for the default device
	Channels int
	// Buffer is how much audio the driver keeps queued ahead of the device.
	Buffer time.Duration
	Render RenderFunc
	OnLost LostFunc
}

type InputConfig struct {
	DeviceID string // empty for the default device
	// Loopback records what an output device plays. DeviceID is that of the
	// output then. A driver that cannot do it returns ErrUnsupported.
	Loopback bool
	Channels int
	Capture  CaptureFunc
	OnLost   LostFunc
}

type Stream interface {
	// Start and Stop may be repeated. After Stop returns no callback runs and
	// queued output is dropped.
	Start() error
	Stop() error
	// Close stops the stream and waits for callbacks to end, unless it is
	// called from one. It may be called more than once.
	Close() error
	// Latency is the time between Render producing a frame and the frame being
	// heard, or between a frame arriving at the microphone and Capture seeing
	// it. ok is false when the platform cannot tell. It may be called at the
	// same time as Start and Stop, but not after Close began.
	Latency() (d time.Duration, ok bool)
}

type EchoMode int

const (
	EchoPreferred EchoMode = iota // cancel echo if the OS can
	EchoRequired                  // fail with ErrUnsupported unless Echo reports EchoOn
	EchoOff
)

type EchoState int

const (
	EchoUnknown EchoState = iota
	EchoUnavailable
	EchoDisabled
	EchoOn // the OS reports that echo cancellation is active
)

type DuplexConfig struct {
	InputID, OutputID string // empty for the default devices
	OutputChannels    int    // input is always mono
	Echo              EchoMode
	Render            RenderFunc // may run on a real-time thread
	Capture           CaptureFunc
	OnLost            LostFunc
}

type Duplex interface {
	Stream // Latency reports the output side
	Echo() EchoState
}
