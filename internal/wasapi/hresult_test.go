package wasapi

import (
	"errors"
	"strings"
	"testing"

	"github.com/ironpark/ggau/internal/driver"
)

func TestCheck(t *testing.T) {
	for _, h := range []hresult{0, 1, sBufferEmpty} {
		if err := check("op", uintptr(h)); err != nil {
			t.Errorf("check(%#x) = %v, want success", uint32(h), err)
		}
	}
	sentinels := []error{driver.ErrNoDevice, driver.ErrPermission, driver.ErrBusy, driver.ErrUnsupported,
		driver.ErrDeviceChanged, driver.ErrClosed}
	for _, c := range []struct {
		h    hresult
		want error
	}{
		{eAccessDenied, driver.ErrPermission},
		{eNotConnected, driver.ErrDeviceChanged},
		{eNotFound, driver.ErrNoDevice},
		{eInvalidated, driver.ErrDeviceChanged},
		{eResources, driver.ErrDeviceChanged},
		{eCreateFailed, driver.ErrDeviceChanged},
		{eDisconnected, driver.ErrDeviceChanged},
		{eServerUnavail, driver.ErrDeviceChanged},
		{eCallFailed, driver.ErrDeviceChanged},
		{eWrongEndpoint, driver.ErrNoDevice},
		{eNotRunning, driver.ErrDeviceChanged},
		{eInUse, driver.ErrBusy},
		{eFormat, driver.ErrUnsupported},
		{eNoInterface, driver.ErrUnsupported},
		{eClassNotReg, driver.ErrUnsupported},
		{ePointer, nil},
		{0x88890007, nil},
	} {
		// The upper half of the register is undefined.
		r := uintptr(c.h)
		if word == 8 {
			high := uint64(0xabcd) << 32
			r |= uintptr(high)
		}
		err := check("IThing::Method", r)
		if err == nil || !errors.Is(err, c.h) || !strings.Contains(err.Error(), "IThing::Method") {
			t.Errorf("check(%v) = %v", c.h, err)
			continue
		}
		for _, s := range sentinels {
			if errors.Is(err, s) != (s == c.want) {
				t.Errorf("errors.Is(%v, %v) = %v", err, s, !(s == c.want))
			}
		}
	}
	if got := hresult(0x88890007).Error(); got != "HRESULT 0x88890007" {
		t.Errorf("unnamed = %q", got)
	}
}

func TestLostError(t *testing.T) {
	gone := check("op", uintptr(eInvalidated))
	if err := lostError(gone, false); !errors.Is(err, driver.ErrDeviceChanged) || errors.Is(err, driver.ErrNoDevice) {
		t.Errorf("reopenable = %v, want only ErrDeviceChanged", err)
	}
	if err := lostError(gone, true); !errors.Is(err, driver.ErrNoDevice) || errors.Is(err, driver.ErrDeviceChanged) {
		t.Errorf("removed = %v, want only ErrNoDevice", err)
	}
	for _, other := range []error{nil, errors.New("other"), check("op", uintptr(eAccessDenied))} {
		if err := lostError(other, true); err != other {
			t.Errorf("%v became %v", other, err)
		}
	}
	if !hasHRESULT(gone, eInvalidated) || hasHRESULT(gone, eNotFound) || hasHRESULT(nil, eNotFound) {
		t.Error("hasHRESULT is wrong")
	}
}

func TestEchoState(t *testing.T) {
	noise := audioEffect{id: guid{Data1: 1}, canSetState: 1, state: effectOn}
	aec := func(can, state int32) audioEffect {
		return audioEffect{id: effectEchoCancellation, canSetState: can, state: state}
	}
	for _, c := range []struct {
		list     []audioEffect
		want     driver.EchoState
		settable bool
	}{
		{nil, driver.EchoUnavailable, false},
		{[]audioEffect{noise}, driver.EchoUnavailable, false},
		{[]audioEffect{noise, aec(0, effectOn)}, driver.EchoOn, false},
		{[]audioEffect{aec(1, effectOn)}, driver.EchoOn, true},
		{[]audioEffect{aec(1, effectOff), noise}, driver.EchoDisabled, true},
	} {
		if got, settable := echoState(c.list); got != c.want || settable != c.settable {
			t.Errorf("echoState(%v) = %v, %v", c.list, got, settable)
		}
	}
}

func TestOutputError(t *testing.T) {
	err := outputError(check("op", uintptr(eAccessDenied)))
	if !errors.Is(err, driver.ErrDeviceChanged) || errors.Is(err, driver.ErrPermission) {
		t.Error(err)
	}
	if other := check("op", uintptr(eInUse)); outputError(other) != other {
		t.Error("changed another error")
	}
	if outputError(nil) != nil {
		t.Error("made an error")
	}
}
