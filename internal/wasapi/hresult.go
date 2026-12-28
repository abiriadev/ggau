package wasapi

import (
	"errors"
	"fmt"

	"github.com/ironpark/ggau/internal/driver"
)

// hresult is the status of a COM call. The values that oto does not have are
// from the win32 metadata in windows-rs 0.61.0.
type hresult uint32

const (
	sBufferEmpty hresult = 0x08890001 // AUDCLNT_S_BUFFER_EMPTY

	eNotImpl        hresult = 0x80004001
	eNoInterface    hresult = 0x80004002
	ePointer        hresult = 0x80004003
	eAccessDenied   hresult = 0x80070005
	eInvalidArg     hresult = 0x80070057
	eNotFound       hresult = 0x80070490 // HRESULT_FROM_WIN32(ERROR_NOT_FOUND)
	eServerUnavail  hresult = 0x800706ba // HRESULT_FROM_WIN32(RPC_S_SERVER_UNAVAILABLE)
	eCallFailed     hresult = 0x800706be // HRESULT_FROM_WIN32(RPC_S_CALL_FAILED)
	eNotConnected   hresult = 0x800708ca // HRESULT_FROM_WIN32(ERROR_NOT_CONNECTED), as a Remote Desktop session ends
	eClassNotReg    hresult = 0x80040154 // REGDB_E_CLASSNOTREG
	eDisconnected   hresult = 0x80010108 // RPC_E_DISCONNECTED
	eWrongEndpoint  hresult = 0x88890003 // AUDCLNT_E_WRONG_ENDPOINT_TYPE
	eInvalidated    hresult = 0x88890004 // AUDCLNT_E_DEVICE_INVALIDATED
	eFormat         hresult = 0x88890008 // AUDCLNT_E_UNSUPPORTED_FORMAT
	eInUse          hresult = 0x8889000a // AUDCLNT_E_DEVICE_IN_USE
	eCreateFailed   hresult = 0x8889000f // AUDCLNT_E_ENDPOINT_CREATE_FAILED
	eNotRunning     hresult = 0x88890010 // AUDCLNT_E_SERVICE_NOT_RUNNING
	eExclusiveOnly  hresult = 0x88890012 // AUDCLNT_E_EXCLUSIVE_MODE_ONLY
	eResources      hresult = 0x88890026 // AUDCLNT_E_RESOURCES_INVALIDATED
	eRawUnsupported hresult = 0x88890027 // AUDCLNT_E_RAW_MODE_UNSUPPORTED
)

var hresultNames = map[hresult]string{
	eNotImpl:        "E_NOTIMPL",
	eNoInterface:    "E_NOINTERFACE",
	ePointer:        "E_POINTER",
	eAccessDenied:   "E_ACCESSDENIED",
	eInvalidArg:     "E_INVALIDARG",
	eNotFound:       "E_NOTFOUND",
	eServerUnavail:  "RPC_S_SERVER_UNAVAILABLE",
	eCallFailed:     "RPC_S_CALL_FAILED",
	eNotConnected:   "ERROR_NOT_CONNECTED",
	eClassNotReg:    "REGDB_E_CLASSNOTREG",
	eDisconnected:   "RPC_E_DISCONNECTED",
	eWrongEndpoint:  "AUDCLNT_E_WRONG_ENDPOINT_TYPE",
	eInvalidated:    "AUDCLNT_E_DEVICE_INVALIDATED",
	eFormat:         "AUDCLNT_E_UNSUPPORTED_FORMAT",
	eInUse:          "AUDCLNT_E_DEVICE_IN_USE",
	eCreateFailed:   "AUDCLNT_E_ENDPOINT_CREATE_FAILED",
	eNotRunning:     "AUDCLNT_E_SERVICE_NOT_RUNNING",
	eExclusiveOnly:  "AUDCLNT_E_EXCLUSIVE_MODE_ONLY",
	eResources:      "AUDCLNT_E_RESOURCES_INVALIDATED",
	eRawUnsupported: "AUDCLNT_E_RAW_MODE_UNSUPPORTED",
}

func (h hresult) failed() bool { return int32(h) < 0 }

func (h hresult) Error() string {
	if n := hresultNames[h]; n != "" {
		return n
	}
	return fmt.Sprintf("HRESULT 0x%08x", uint32(h))
}

func (h hresult) Is(target error) bool { return h.kind() == target }

// kind is the driver error that h means, or nil. A comparison with a nil target
// never happens: errors.Is does not call Is with one.
func (h hresult) kind() error {
	switch h {
	case eAccessDenied:
		// What a microphone returns when the privacy settings forbid it.
		return driver.ErrPermission
	case eNotFound, eWrongEndpoint:
		return driver.ErrNoDevice
	case eInvalidated, eResources, eCreateFailed, eNotRunning, eDisconnected, eServerUnavail, eCallFailed, eNotConnected:
		// Also what a removed device gives; see lostError.
		return driver.ErrDeviceChanged
	case eInUse:
		return driver.ErrBusy
	case eFormat, eExclusiveOnly, eRawUnsupported, eNoInterface, eNotImpl, eClassNotReg:
		return driver.ErrUnsupported
	}
	return nil
}

// check turns the result of op into an error. S_FALSE and the like are success.
func check(op string, r uintptr) error {
	h := hresult(r)
	if !h.failed() {
		return nil
	}
	return fmt.Errorf("wasapi: %s: %w", op, h)
}

func hasHRESULT(err error, want hresult) bool {
	var h hresult
	return errors.As(err, &h) && h == want
}

// deviceGone reports whether err means that the device, its format or the audio
// service went away.
func deviceGone(err error) bool {
	var h hresult
	return errors.As(err, &h) && h.kind() == driver.ErrDeviceChanged
}

// outputError is what to report when an output cannot be opened. Nothing
// forbids playing, so a denial passes: Windows 11 gives it for a moment when a
// Remote Desktop session ends.
func outputError(err error) error {
	if !hasHRESULT(err, eAccessDenied) {
		return err
	}
	return fmt.Errorf("%w: %v", driver.ErrDeviceChanged, err)
}

// lostError is what to report for err. The OS gives the same errors for a
// device that was removed as for one that only changed its format, so removed
// tells whether a device that was asked for by its ID is gone.
func lostError(err error, removed bool) error {
	if !deviceGone(err) || !removed {
		return err
	}
	// Not wrapped: err alone would also match ErrDeviceChanged.
	return fmt.Errorf("%w: %v", driver.ErrNoDevice, err)
}

// echoState finds echo cancellation among the effects of a capture stream.
func echoState(effects []audioEffect) (state driver.EchoState, settable bool) {
	for _, e := range effects {
		if e.id != effectEchoCancellation {
			continue
		}
		if e.state == effectOn {
			return driver.EchoOn, e.canSetState != 0
		}
		return driver.EchoDisabled, e.canSetState != 0
	}
	return driver.EchoUnavailable, false
}
