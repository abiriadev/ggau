// Package wav reads and writes WAVE files. A Reader is a ggau.Source and a
// Writer is a ggau.Sink. Both handle one or two channels only.
package wav

import (
	"errors"
	"fmt"

	"github.com/ironpark/ggau"
	"github.com/ironpark/ggau/internal/driver"
)

var (
	// ErrInvalid reports data that is not a usable WAVE file.
	ErrInvalid = errors.New("invalid WAVE file")

	// ErrUnsupported reports a valid file in a form this package does not
	// handle, or a seek in a stream that cannot seek.
	ErrUnsupported = driver.ErrUnsupported
)

const (
	tagPCM        = 1
	tagFloat      = 3
	tagExtensible = 0xfffe

	unknown32 = 0xffffffff // a size that is not known, or is in ds64
	maxRate   = 1 << 20    // keeps a damaged header from asking for a huge resampler
)

// guidTail follows the format tag in the subformat of WAVE_FORMAT_EXTENSIBLE.
const guidTail = "\x00\x00\x00\x00\x10\x00\x80\x00\x00\xaa\x00\x38\x9b\x71"

func invalid(format string, args ...any) error {
	return fmt.Errorf("wav: %w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func unsupported(format string, args ...any) error {
	return fmt.Errorf("wav: %s: %w", fmt.Sprintf(format, args...), ErrUnsupported)
}

func check(f ggau.Format) error {
	switch {
	case f.Channels < 1:
		return invalid("no channels")
	case f.Channels > 2:
		return unsupported("%d channels, more than two", f.Channels)
	case f.SampleRate < 1:
		return invalid("no sample rate")
	case f.SampleRate > maxRate:
		return unsupported("sample rate %d Hz", f.SampleRate)
	}
	return nil
}
