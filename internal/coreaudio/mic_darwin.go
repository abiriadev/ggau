package coreaudio

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggau/internal/driver"
)

const (
	frameworkAVFoundation = "/System/Library/Frameworks/AVFoundation.framework/AVFoundation"

	usageKey = "NSMicrophoneUsageDescription"
)

// AVAuthorizationStatus
const (
	micUndecided = iota
	micRestricted
	micDenied
	micAllowed
)

// microphone asks for permission to record.
type microphone struct {
	load func() (*captureAPI, error)
}

// captureAPI is the permission part of AVCaptureDevice.
type captureAPI struct {
	status  func() int // never prompts
	request func(answer func(granted bool))
	asker   func() asker
}

// asker is the program macOS shows in the prompt: the app, or for a
// command-line program the terminal app it runs in.
type asker struct {
	path     string
	bundled  bool // is an application bundle
	explains bool // has a usage description
}

// authorize returns nil once recording is allowed. It prompts if the user has
// not decided yet, and stops waiting for the answer when ctx is canceled.
func (m *microphone) authorize(ctx context.Context) error {
	api, err := m.load()
	if err != nil {
		return err
	}
	switch api.status() {
	case micAllowed:
		return nil
	case micUndecided:
	default:
		return fmt.Errorf("coreaudio: microphone: %w", driver.ErrPermission)
	}
	// macOS kills an app that asks without a usage description. It lets a plain
	// program ask, and its own apps such as Terminal, which has none.
	if a := api.asker(); a.bundled && !a.explains && !strings.HasPrefix(a.path, "/System/") {
		return fmt.Errorf("coreaudio: microphone: %w: no %s in %s", driver.ErrPermission, usageKey, a.path)
	}
	answer := make(chan bool, 1)
	api.request(func(ok bool) { answer <- ok })
	select {
	case ok := <-answer:
		if !ok {
			return fmt.Errorf("coreaudio: microphone: %w", driver.ErrPermission)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

var loadCapture = sync.OnceValues(func() (*captureAPI, error) {
	av := library(frameworkAVFoundation)
	cf, err := loadStrings()
	if av.err != nil || err != nil {
		return nil, fmt.Errorf("coreaudio: load AVFoundation: %w", cmp.Or(av.err, err))
	}
	var (
		device  = objc.ID(objc.GetClass("AVCaptureDevice"))
		status  = objc.RegisterName("authorizationStatusForMediaType:")
		request = objc.RegisterName("requestAccessForMediaType:completionHandler:")
		audio   = objc.ID(cf.make("soun")) // AVMediaTypeAudio, kept for good
	)
	return &captureAPI{
		status: func() (st int) {
			pooled(func() { st = objc.Send[int](device, status, audio) })
			return st
		},
		request: func(answer func(bool)) {
			pooled(func() {
				b := objc.NewBlock(func(_ objc.Block, ok bool) { answer(ok) })
				defer b.Release() // AVFoundation has its own reference
				device.Send(request, audio, b)
			})
		},
		asker: func() (a asker) {
			pooled(func() { a = findAsker(cf) })
			return a
		},
	}, nil
})

// pooled runs fn, which calls Objective-C, inside an autorelease pool.
func pooled(fn func()) {
	onThread(func() {
		pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(objc.RegisterName("new"))
		defer pool.Send(objc.RegisterName("drain"))
		fn()
	})
}

func findAsker(cf *cfStrings) asker {
	path := executable(responsible())
	bundle, ok := bundleOf(path)
	if !ok {
		return asker{path: path}
	}
	ref := cf.make(bundle)
	defer cf.release(ref)
	key := cf.make(usageKey)
	defer cf.release(key)
	b := objc.ID(objc.GetClass("NSBundle")).Send(objc.RegisterName("bundleWithPath:"), ref)
	text := b.Send(objc.RegisterName("objectForInfoDictionaryKey:"), key)
	return asker{path: bundle, bundled: true, explains: text != 0}
}

// bundleOf returns the application bundle an executable belongs to.
func bundleOf(exe string) (string, bool) {
	at := strings.LastIndex(exe, ".app/Contents/")
	if at < 0 {
		return "", false
	}
	return exe[:at+len(".app")], true
}

// responsible is the process macOS holds responsible for what this one does.
func responsible() int32 {
	pid := int32(os.Getpid())
	// Not in a public header, so it may go away.
	sym, err := purego.Dlsym(purego.RTLD_DEFAULT, "responsibility_get_pid_responsible_for_pid")
	if err != nil {
		return pid
	}
	if r, _, _ := purego.SyscallN(sym, uintptr(pid)); int32(r) > 0 {
		return int32(r)
	}
	return pid
}

func executable(pid int32) string {
	sym, err := purego.Dlsym(purego.RTLD_DEFAULT, "proc_pidpath")
	if err != nil {
		return ""
	}
	b := make([]byte, 4096) // PROC_PIDPATHINFO_MAXSIZE
	n, _, _ := purego.SyscallN(sym, uintptr(pid), uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)))
	return string(b[:clamp(int(int32(n)), 0, len(b))])
}
