package wasapi

import (
	"context"
	"errors"
	"runtime"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// These need Windows but no audio device.

// queried receives what QueryInterface returns. It is not a local variable: a
// callback into Go can move the stack while the call holds its address.
var queried unsafe.Pointer

// TestSink calls the Go-made COM objects the way the OS does, through their
// vtables.
func TestSink(t *testing.T) {
	for _, iid := range []*guid{&iidIMMNotificationClient, &iidIEffectsChangedClient} {
		told := 0
		s := newSink(iid, func() { told++ })
		this := uintptr(unsafe.Pointer(s))
		base := (*unknown)(unsafe.Pointer(s)).vtbl

		query := func(id *guid) (hresult, unsafe.Pointer) {
			queried = unsafe.Pointer(s) // must be cleared on failure
			r, _, _ := syscall.SyscallN(base.QueryInterface, this, uintptr(unsafe.Pointer(id)), uintptr(unsafe.Pointer(&queried)))
			return hresult(r), queried
		}
		for _, id := range []*guid{&iidIUnknown, iid} {
			if hr, out := query(id); hr != 0 || out != unsafe.Pointer(s) {
				t.Errorf("QueryInterface(%v) = %v, %v", id, hr, out)
			}
		}
		if hr, out := query(&iidIAudioClock); hr != eNoInterface || out != nil {
			t.Errorf("QueryInterface of a foreign interface = %v, %v", hr, out)
		}

		if *iid == iidIMMNotificationClient {
			v := (*notifyVtbl)(unsafe.Pointer(base))
			id, _ := windows.UTF16PtrFromString("device")
			syscall.SyscallN(v.OnDeviceStateChanged, this, uintptr(unsafe.Pointer(id)), deviceStateActive)
			syscall.SyscallN(v.OnDefaultDeviceChanged, this, flowRender, roleConsole, uintptr(unsafe.Pointer(id)))
			for _, f := range []uintptr{v.OnDeviceAdded, v.OnDeviceRemoved} {
				syscall.SyscallN(f, this, uintptr(unsafe.Pointer(id)))
			}
			before := told
			if runtime.GOARCH == "386" {
				syscall.SyscallN(v.OnPropertyValueChanged, this, uintptr(unsafe.Pointer(id)), 1, 2, 3, 4, 14)
			} else {
				syscall.SyscallN(v.OnPropertyValueChanged, this, uintptr(unsafe.Pointer(id)), uintptr(unsafe.Pointer(&pkeyFriendlyName)))
			}
			if before != 4 || told != before {
				t.Errorf("told %d times, then %d, want 4 and 4", before, told)
			}
		} else {
			v := (*effectsChangedVtbl)(unsafe.Pointer(base))
			syscall.SyscallN(v.OnAudioEffectsChanged, this)
			if told != 1 {
				t.Errorf("told %d times, want 1", told)
			}
		}

		if n, _, _ := syscall.SyscallN(base.AddRef, this); uint32(n) != 4 {
			t.Errorf("AddRef = %d, want 4", uint32(n))
		}
		for want := uint32(3); want > 0; want-- {
			if n, _, _ := syscall.SyscallN(base.Release, this); uint32(n) != want {
				t.Errorf("Release = %d, want %d", uint32(n), want)
			}
		}
		if _, ok := sinks.Load(s); !ok {
			t.Error("a referenced object is not kept alive")
		}
		s.release()
		if _, ok := sinks.Load(s); ok {
			t.Error("the object outlives its references")
		}

		// If the OS did not let go of an object it must stay, but be mute.
		s = newSink(iid, func() { t.Error("a retired object was told") })
		s.retire(check("Unregister", uintptr(eDisconnected)))
		if _, ok := sinks.Load(s); !ok {
			t.Error("an object the OS may still call was freed")
		}
		if *iid == iidIMMNotificationClient {
			f := (*notifyVtbl)(s.vtbl).OnDeviceAdded
			syscall.SyscallN(f, uintptr(unsafe.Pointer(s)), 0)
		} else {
			syscall.SyscallN((*effectsChangedVtbl)(s.vtbl).OnAudioEffectsChanged, uintptr(unsafe.Pointer(s)))
		}
		s.release()
	}
}

func TestCounter(t *testing.T) {
	a, start := counter(), time.Now()
	for time.Since(start) < 20*time.Millisecond {
		runtime.Gosched()
	}
	d := time.Duration(counter()-a) * tick
	if d < 10*time.Millisecond || d > 5*time.Second {
		t.Errorf("the counter advanced %v in about 20ms", d)
	}
}

func TestOnCOM(t *testing.T) {
	ok, err := onCOM(context.Background(), func() (bool, error) {
		leave, err := joinCOM() // a nested call is fine
		if err != nil {
			return false, err
		}
		leave()
		return true, nil
	})
	if !ok || err != nil {
		t.Errorf("onCOM = %v, %v", ok, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := onCOM(ctx, func() (int, error) { return 0, nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled onCOM = %v", err)
	}
}
