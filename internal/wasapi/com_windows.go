package wasapi

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	ole32                = windows.NewLazySystemDLL("ole32.dll")
	procCoCreateInstance = ole32.NewProc("CoCreateInstance")
	procPropVariantClear = ole32.NewProc("PropVariantClear")
	kernel32             = windows.NewLazySystemDLL("kernel32.dll")
	procQueryPerfCounter = kernel32.NewProc("QueryPerformanceCounter")
	procQueryPerfFreq    = kernel32.NewProc("QueryPerformanceFrequency")
	avrt                 = windows.NewLazySystemDLL("avrt.dll")
	procAvSetThread      = avrt.NewProc("AvSetMmThreadCharacteristicsW")
	procAvRevertThread   = avrt.NewProc("AvRevertMmThreadCharacteristics")
	performanceFrequency = sync.OnceValue(queryPerformanceFrequency)
)

// joinCOM initializes COM for the calling thread, to which the goroutine must
// be locked. leave undoes it.
func joinCOM() (leave func(), err error) {
	err = windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED)
	switch {
	case err == nil, errors.Is(err, syscall.Errno(windows.S_FALSE)):
		return windows.CoUninitialize, nil
	case errors.Is(err, syscall.Errno(windows.RPC_E_CHANGED_MODE)):
		// Other code left this thread in an apartment of its own. The audio
		// interfaces work from any.
		return func() {}, nil
	}
	return nil, fmt.Errorf("wasapi: CoInitializeEx: %w", err)
}

// onCOM runs f on a thread with COM initialized. It returns early when ctx is
// canceled, and f then finishes on its own.
func onCOM[T any](ctx context.Context, f func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	done := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		leave, err := joinCOM()
		if err != nil {
			done <- result{err: err}
			return
		}
		v, err := f()
		leave()
		done <- result{v, err}
	}()
	select {
	case r := <-done:
		return r.v, r.err
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

// Every method below calls SyscallN with the pointer conversions in its
// argument list, which is what keeps the pointed-to variables alive and in
// place. They do not allocate unless they fail.

type unknown struct{ vtbl *unknownVtbl }

// release drops the interface *p points to, a pointer to a COM interface, and
// clears it.
func release[T any](p **T) {
	if *p == nil {
		return
	}
	u := (*unknown)(unsafe.Pointer(*p))
	syscall.SyscallN(u.vtbl.Release, uintptr(unsafe.Pointer(u)))
	*p = nil
}

type (
	iEnumerator    struct{ vtbl *enumeratorVtbl }
	iCollection    struct{ vtbl *collectionVtbl }
	iDevice        struct{ vtbl *deviceVtbl }
	iPropertyStore struct{ vtbl *propertyStoreVtbl }
	iClient        struct{ vtbl *clientVtbl }
	iRender        struct{ vtbl *renderVtbl }
	iCapture       struct{ vtbl *captureVtbl }
	iClock         struct{ vtbl *clockVtbl }
	iEffects       struct{ vtbl *effectsVtbl }
	iEchoControl   struct{ vtbl *echoControlVtbl }
)

func newEnumerator() (*iEnumerator, error) {
	var e *iEnumerator
	r, _, _ := syscall.SyscallN(procCoCreateInstance.Addr(), uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0,
		clsctxAll, uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(&e)))
	return e, check("CoCreateInstance", r)
}

func (e *iEnumerator) endpoints(flow int) (*iCollection, error) {
	var c *iCollection
	r, _, _ := syscall.SyscallN(e.vtbl.EnumAudioEndpoints, uintptr(unsafe.Pointer(e)), uintptr(flow),
		deviceStateActive, uintptr(unsafe.Pointer(&c)))
	return c, check("IMMDeviceEnumerator::EnumAudioEndpoints", r)
}

func (e *iEnumerator) defaultEndpoint(flow, role int) (*iDevice, error) {
	var d *iDevice
	r, _, _ := syscall.SyscallN(e.vtbl.GetDefaultAudioEndpoint, uintptr(unsafe.Pointer(e)), uintptr(flow),
		uintptr(role), uintptr(unsafe.Pointer(&d)))
	return d, check("IMMDeviceEnumerator::GetDefaultAudioEndpoint", r)
}

func (e *iEnumerator) device(id string) (*iDevice, error) {
	p, err := windows.UTF16PtrFromString(id)
	if err != nil {
		return nil, fmt.Errorf("wasapi: device id: %w", eNotFound)
	}
	var d *iDevice
	r, _, _ := syscall.SyscallN(e.vtbl.GetDevice, uintptr(unsafe.Pointer(e)), uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&d)))
	if hresult(r) == eInvalidArg {
		r = uintptr(eNotFound) // not the form of a device id
	}
	return d, check("IMMDeviceEnumerator::GetDevice", r)
}

func (e *iEnumerator) register(s *sink) error {
	r, _, _ := syscall.SyscallN(e.vtbl.RegisterEndpointNotificationCallback, uintptr(unsafe.Pointer(e)),
		uintptr(unsafe.Pointer(s)))
	return check("IMMDeviceEnumerator::RegisterEndpointNotificationCallback", r)
}

func (e *iEnumerator) unregister(s *sink) error {
	r, _, _ := syscall.SyscallN(e.vtbl.UnregisterEndpointNotificationCallback, uintptr(unsafe.Pointer(e)),
		uintptr(unsafe.Pointer(s)))
	return check("IMMDeviceEnumerator::UnregisterEndpointNotificationCallback", r)
}

func (c *iCollection) count() (n uint32, err error) {
	r, _, _ := syscall.SyscallN(c.vtbl.GetCount, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(&n)))
	return n, check("IMMDeviceCollection::GetCount", r)
}

func (c *iCollection) item(i uint32) (*iDevice, error) {
	var d *iDevice
	r, _, _ := syscall.SyscallN(c.vtbl.Item, uintptr(unsafe.Pointer(c)), uintptr(i), uintptr(unsafe.Pointer(&d)))
	return d, check("IMMDeviceCollection::Item", r)
}

func (d *iDevice) client() (*iClient, error) {
	var c *iClient
	r, _, _ := syscall.SyscallN(d.vtbl.Activate, uintptr(unsafe.Pointer(d)), uintptr(unsafe.Pointer(&iidIAudioClient2)),
		clsctxAll, 0, uintptr(unsafe.Pointer(&c)))
	return c, check("IMMDevice::Activate", r)
}

func (d *iDevice) id() (string, error) {
	var p *uint16
	r, _, _ := syscall.SyscallN(d.vtbl.GetId, uintptr(unsafe.Pointer(d)), uintptr(unsafe.Pointer(&p)))
	if err := check("IMMDevice::GetId", r); err != nil {
		return "", err
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(p))
	return windows.UTF16PtrToString(p), nil
}

func (d *iDevice) state() (state uint32, err error) {
	r, _, _ := syscall.SyscallN(d.vtbl.GetState, uintptr(unsafe.Pointer(d)), uintptr(unsafe.Pointer(&state)))
	return state, check("IMMDevice::GetState", r)
}

func (d *iDevice) name() (string, error) {
	var s *iPropertyStore
	r, _, _ := syscall.SyscallN(d.vtbl.OpenPropertyStore, uintptr(unsafe.Pointer(d)), stgmRead,
		uintptr(unsafe.Pointer(&s)))
	if err := check("IMMDevice::OpenPropertyStore", r); err != nil {
		return "", err
	}
	defer release(&s)
	var v propVariant
	r, _, _ = syscall.SyscallN(s.vtbl.GetValue, uintptr(unsafe.Pointer(s)), uintptr(unsafe.Pointer(&pkeyFriendlyName)),
		uintptr(unsafe.Pointer(&v)))
	if err := check("IPropertyStore::GetValue", r); err != nil {
		return "", err
	}
	defer func() { syscall.SyscallN(procPropVariantClear.Addr(), uintptr(unsafe.Pointer(&v))) }()
	if v.vt != vtLPWSTR {
		return "", nil
	}
	return windows.UTF16PtrToString(*(**uint16)(unsafe.Pointer(&v.value))), nil
}

func (c *iClient) setProperties(category, options int32) error {
	p := clientProperties{category: category, options: options}
	p.size = uint32(unsafe.Sizeof(p))
	r, _, _ := syscall.SyscallN(c.vtbl.SetClientProperties, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(&p)))
	return check("IAudioClient2::SetClientProperties", r)
}

func (c *iClient) initialize(flags uint32, length ticks, f *waveFormat) error {
	args := []uintptr{uintptr(unsafe.Pointer(c)), 0, uintptr(flags)} // AUDCLNT_SHAREMODE_SHARED
	args = append(args, int64Args(unsafe.Sizeof(uintptr(0)), length)...)
	args = append(args, int64Args(unsafe.Sizeof(uintptr(0)), 0)...)
	// args holds f as a number, so f must not be on the stack, which can move.
	var pin runtime.Pinner
	pin.Pin(f)
	defer pin.Unpin()
	args = append(args, uintptr(unsafe.Pointer(f)), 0)
	r, _, _ := syscall.SyscallN(c.vtbl.Initialize, args...)
	return check("IAudioClient::Initialize", r)
}

func (c *iClient) bufferSize() (n uint32, err error) {
	r, _, _ := syscall.SyscallN(c.vtbl.GetBufferSize, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(&n)))
	return n, check("IAudioClient::GetBufferSize", r)
}

func (c *iClient) streamLatency() (t ticks) {
	r, _, _ := syscall.SyscallN(c.vtbl.GetStreamLatency, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(&t)))
	if hresult(r).failed() {
		return 0
	}
	return t
}

func (c *iClient) padding() (n uint32, err error) {
	r, _, _ := syscall.SyscallN(c.vtbl.GetCurrentPadding, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(&n)))
	return n, check("IAudioClient::GetCurrentPadding", r)
}

func (c *iClient) period() (t ticks, err error) {
	r, _, _ := syscall.SyscallN(c.vtbl.GetDevicePeriod, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(&t)), 0)
	return t, check("IAudioClient::GetDevicePeriod", r)
}

func (c *iClient) setEvent(h windows.Handle) error {
	r, _, _ := syscall.SyscallN(c.vtbl.SetEventHandle, uintptr(unsafe.Pointer(c)), uintptr(h))
	return check("IAudioClient::SetEventHandle", r)
}

func (c *iClient) start() error {
	r, _, _ := syscall.SyscallN(c.vtbl.Start, uintptr(unsafe.Pointer(c)))
	return check("IAudioClient::Start", r)
}

// stop also empties the buffer and sets the clock back to zero.
func (c *iClient) stop() error {
	r, _, _ := syscall.SyscallN(c.vtbl.Stop, uintptr(unsafe.Pointer(c)))
	if err := check("IAudioClient::Stop", r); err != nil {
		return err
	}
	r, _, _ = syscall.SyscallN(c.vtbl.Reset, uintptr(unsafe.Pointer(c)))
	return check("IAudioClient::Reset", r)
}

// service asks c for the interface T, whose id is iid.
func service[T any](c *iClient, iid *guid, name string) (*T, error) {
	var v *T
	r, _, _ := syscall.SyscallN(c.vtbl.GetService, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(iid)),
		uintptr(unsafe.Pointer(&v)))
	return v, check("IAudioClient::GetService("+name+")", r)
}

func (i *iRender) buffer(frames uint32) (p *float32, err error) {
	r, _, _ := syscall.SyscallN(i.vtbl.GetBuffer, uintptr(unsafe.Pointer(i)), uintptr(frames),
		uintptr(unsafe.Pointer(&p)))
	return p, check("IAudioRenderClient::GetBuffer", r)
}

func (i *iRender) release(frames uint32) error {
	r, _, _ := syscall.SyscallN(i.vtbl.ReleaseBuffer, uintptr(unsafe.Pointer(i)), uintptr(frames), 0)
	return check("IAudioRenderClient::ReleaseBuffer", r)
}

// buffer returns no frames when there is no packet.
func (i *iCapture) buffer() (p *float32, k packet, err error) {
	var at uint64
	r, _, _ := syscall.SyscallN(i.vtbl.GetBuffer, uintptr(unsafe.Pointer(i)), uintptr(unsafe.Pointer(&p)),
		uintptr(unsafe.Pointer(&k.frames)), uintptr(unsafe.Pointer(&k.flags)),
		uintptr(unsafe.Pointer(&k.pos)), uintptr(unsafe.Pointer(&at)))
	if hresult(r) == sBufferEmpty {
		return nil, packet{}, nil
	}
	k.at = ticks(at)
	return p, k, check("IAudioCaptureClient::GetBuffer", r)
}

func (i *iCapture) release(frames uint32) error {
	r, _, _ := syscall.SyscallN(i.vtbl.ReleaseBuffer, uintptr(unsafe.Pointer(i)), uintptr(frames))
	return check("IAudioCaptureClient::ReleaseBuffer", r)
}

func (i *iClock) frequency() (f uint64) {
	r, _, _ := syscall.SyscallN(i.vtbl.GetFrequency, uintptr(unsafe.Pointer(i)), uintptr(unsafe.Pointer(&f)))
	if hresult(r).failed() {
		return 0
	}
	return f
}

func (i *iClock) position() (pos uint64, at ticks, ok bool) {
	var t uint64
	r, _, _ := syscall.SyscallN(i.vtbl.GetPosition, uintptr(unsafe.Pointer(i)), uintptr(unsafe.Pointer(&pos)),
		uintptr(unsafe.Pointer(&t)))
	return pos, ticks(t), !hresult(r).failed()
}

func (i *iEffects) list() ([]audioEffect, error) {
	var p *audioEffect
	var n uint32
	r, _, _ := syscall.SyscallN(i.vtbl.GetAudioEffects, uintptr(unsafe.Pointer(i)), uintptr(unsafe.Pointer(&p)),
		uintptr(unsafe.Pointer(&n)))
	if err := check("IAudioEffectsManager::GetAudioEffects", r); err != nil || p == nil {
		return nil, err
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(p))
	return append([]audioEffect(nil), unsafe.Slice(p, n)...), nil
}

func (i *iEffects) set(id guid, state int) error {
	g := &id
	var pin runtime.Pinner
	pin.Pin(g)
	defer pin.Unpin()
	args := append([]uintptr{uintptr(unsafe.Pointer(i))}, guidArgs(runtime.GOARCH, g)...)
	r, _, _ := syscall.SyscallN(i.vtbl.SetAudioEffectState, append(args, uintptr(state))...)
	return check("IAudioEffectsManager::SetAudioEffectState", r)
}

func (i *iEffects) register(s *sink) error {
	r, _, _ := syscall.SyscallN(i.vtbl.RegisterChanged, uintptr(unsafe.Pointer(i)), uintptr(unsafe.Pointer(s)))
	return check("IAudioEffectsManager::RegisterAudioEffectsChangedNotificationCallback", r)
}

func (i *iEffects) unregister(s *sink) error {
	r, _, _ := syscall.SyscallN(i.vtbl.UnregisterChanged, uintptr(unsafe.Pointer(i)), uintptr(unsafe.Pointer(s)))
	return check("IAudioEffectsManager::UnregisterAudioEffectsChangedNotificationCallback", r)
}

func (i *iEchoControl) setReference(id string) error {
	p, err := windows.UTF16PtrFromString(id)
	if err != nil {
		return err
	}
	r, _, _ := syscall.SyscallN(i.vtbl.SetEchoCancellationRenderEndpoint, uintptr(unsafe.Pointer(i)),
		uintptr(unsafe.Pointer(p)))
	return check("IAcousticEchoCancellationControl::SetEchoCancellationRenderEndpoint", r)
}

func queryPerformanceFrequency() uint64 {
	var f int64
	syscall.SyscallN(procQueryPerfFreq.Addr(), uintptr(unsafe.Pointer(&f)))
	return uint64(f)
}

// counter reads the performance counter in ticks, as WASAPI reports it.
func counter() ticks {
	var c int64
	syscall.SyscallN(procQueryPerfCounter.Addr(), uintptr(unsafe.Pointer(&c)))
	return ticks(scale(uint64(c), uint64(ticksPerSec), performanceFrequency()))
}

// boost has the multimedia scheduler run the calling thread as task. It is not
// an error if it will not.
func boost(task string) (revert func()) {
	if procAvSetThread.Find() != nil || procAvRevertThread.Find() != nil {
		return func() {}
	}
	name, err := windows.UTF16PtrFromString(task)
	if err != nil {
		return func() {}
	}
	var index uint32
	h, _, _ := syscall.SyscallN(procAvSetThread.Addr(), uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&index)))
	if h == 0 {
		return func() {}
	}
	return func() { syscall.SyscallN(procAvRevertThread.Addr(), h) }
}
