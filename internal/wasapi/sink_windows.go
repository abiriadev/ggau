package wasapi

import (
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

// sink is a COM object for the OS to call when something changed. The OS calls
// it from threads of its own, so changed must not block.
type sink struct {
	vtbl    unsafe.Pointer // first, as COM requires
	refs    atomic.Int32
	iid     *guid
	changed atomic.Pointer[func()] // nil once retired
}

// sinks keeps the objects the OS holds from being collected.
var sinks sync.Map // *sink -> struct{}

// newSink returns an object with one reference, which the caller drops with
// release.
func newSink(iid *guid, changed func()) *sink {
	s := &sink{iid: iid}
	s.changed.Store(&changed)
	t := sinkTables()
	if *iid == iidIMMNotificationClient {
		s.vtbl = unsafe.Pointer(&t.notify)
	} else {
		s.vtbl = unsafe.Pointer(&t.effects)
	}
	s.refs.Store(1)
	sinks.Store(s, struct{}{})
	return s
}

func (s *sink) release() uintptr {
	n := s.refs.Add(-1)
	if n == 0 {
		sinks.Delete(s)
	}
	return uintptr(n)
}

// retire drops the owner's reference after an attempt to unregister s. The OS
// does not count its own, so if that failed it may still call s, which then
// must stay in memory for good, doing nothing.
func (s *sink) retire(unregistered error) {
	s.changed.Store(nil)
	if unregistered == nil || hasHRESULT(unregistered, eNotFound) {
		s.release()
	}
}

type sinkVtbls struct {
	notify  notifyVtbl
	effects effectsChangedVtbl
}

// sinkTables makes the callbacks, which are never freed, once per process.
var sinkTables = sync.OnceValue(func() *sinkVtbls {
	base := unknownVtbl{
		QueryInterface: windows.NewCallback(sinkQuery),
		AddRef:         windows.NewCallback(func(s *sink) uintptr { return uintptr(s.refs.Add(1)) }),
		Release:        windows.NewCallback(func(s *sink) uintptr { return s.release() }),
	}
	id := windows.NewCallback(func(s *sink, _ uintptr) uintptr { return s.tell() })
	return &sinkVtbls{
		notify: notifyVtbl{
			unknownVtbl:            base,
			OnDeviceStateChanged:   windows.NewCallback(func(s *sink, _, _ uintptr) uintptr { return s.tell() }),
			OnDeviceAdded:          id,
			OnDeviceRemoved:        id,
			OnDefaultDeviceChanged: windows.NewCallback(func(s *sink, _, _, _ uintptr) uintptr { return s.tell() }),
			OnPropertyValueChanged: propertyCallback(),
		},
		effects: effectsChangedVtbl{
			unknownVtbl:           base,
			OnAudioEffectsChanged: windows.NewCallback(func(s *sink) uintptr { return s.tell() }),
		},
	}
})

func (s *sink) tell() uintptr {
	if f := s.changed.Load(); f != nil {
		(*f)()
	}
	return 0
}

// propertyCallback ignores changes of properties, which are frequent. The key,
// 20 bytes, is passed by value: as a pointer on 64-bit systems, and as five
// words on 386, where the callee must know as it takes them off the stack.
func propertyCallback() uintptr {
	if runtime.GOARCH == "386" {
		return windows.NewCallback(func(_, _, _, _, _, _, _ uintptr) uintptr { return 0 })
	}
	return windows.NewCallback(func(_, _, _ uintptr) uintptr { return 0 })
}

func sinkQuery(s *sink, iid *guid, out *unsafe.Pointer) uintptr {
	if out == nil {
		return uintptr(ePointer)
	}
	*out = nil
	if iid == nil || *iid != iidIUnknown && *iid != *s.iid {
		return uintptr(eNoInterface)
	}
	s.refs.Add(1)
	*out = unsafe.Pointer(s)
	return 0
}
