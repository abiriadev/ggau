package ggau

import (
	"errors"

	"github.com/ironpark/ggau/internal/driver"
)

// Errors are wrapped with details; test for them with errors.Is.
var (
	// ErrNoDevice means that there is no such device, or no device at all.
	ErrNoDevice = driver.ErrNoDevice
	// ErrPermission means that the user or the system denied the microphone.
	ErrPermission = driver.ErrPermission
	// ErrBlocked means that the platform blocked audio until user interaction,
	// such as a browser's autoplay policy.
	ErrBlocked = errors.New("audio blocked until user interaction")
	// ErrBusy means that something else holds the device exclusively.
	ErrBusy = driver.ErrBusy
	// ErrUnsupported means that the platform or the device cannot do it.
	ErrUnsupported = driver.ErrUnsupported
	// ErrDeviceChanged means that the device, its format or the audio service
	// changed under a stream. ggau opens it again; the error is seen only when
	// that keeps failing.
	ErrDeviceChanged = driver.ErrDeviceChanged
	// ErrClosed is returned after Close.
	ErrClosed = driver.ErrClosed
	// ErrNotSeekable is returned by Seek when the Source is not a Seeker.
	ErrNotSeekable = errors.New("audio source cannot seek")
	// ErrFormat means that a Format is outside what ggau handles.
	ErrFormat = errors.New("audio format not supported")
)
