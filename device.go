package ggau

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
)

// DeviceKind tells speakers from microphones.
type DeviceKind int

const (
	Output DeviceKind = iota
	Input
)

func (k DeviceKind) String() string {
	switch k {
	case Output:
		return "output"
	case Input:
		return "input"
	default:
		return fmt.Sprintf("DeviceKind(%d)", k)
	}
}

// Device describes a speaker or microphone.
type Device struct {
	// ID names the device in Config, RecordConfig and SessionConfig. Where the
	// OS allows it, it stays the same across restarts.
	ID      string
	Name    string // for people; may be empty until recording is permitted
	Kind    DeviceKind
	Default bool
}

// DeviceList is a snapshot of devices of one kind.
type DeviceList struct {
	Devices []Device
	// Incomplete is true when the platform withholds device details or entries
	// until permission is granted, as in web browsers.
	Incomplete bool
}

// Default returns the default device in the list, if any.
func (l DeviceList) Default() (Device, bool) {
	for _, d := range l.Devices {
		if d.Default {
			return d, true
		}
	}
	return Device{}, false
}

// Devices lists the devices of one kind. It never asks for permission. On
// systems that do not tell when devices change, calling it is also how
// DevicesChanged comes about.
func (e *Engine) Devices(ctx context.Context, kind DeviceKind) (DeviceList, error) {
	if kind != Output && kind != Input {
		return DeviceList{}, fmt.Errorf("list audio devices: unknown kind %d: %w", kind, ErrUnsupported)
	}
	if !e.enter() {
		return DeviceList{}, ErrClosed
	}
	e.devs.start()
	type answer struct {
		infos      []driver.DeviceInfo
		incomplete bool
		err        error
	}
	c := make(chan answer, 1) // the driver might ignore ctx
	go func() {
		defer e.reads.Done()
		b, err := e.backend()
		if err != nil {
			c <- answer{err: err}
			return
		}
		infos, incomplete, err := e.devs.read(ctx, b, driver.Kind(kind))
		c <- answer{infos, incomplete, err}
	}()
	var a answer
	select {
	case a = <-c:
	case <-ctx.Done():
		a.err = ctx.Err()
	case <-e.ctx.Done():
		a.err = ErrClosed
	}
	if a.err != nil {
		return DeviceList{}, fmt.Errorf("list audio devices: %w", a.err)
	}
	ds := make([]Device, len(a.infos))
	for i, d := range a.infos {
		ds[i] = Device{ID: d.ID, Name: d.Name, Kind: DeviceKind(d.Kind), Default: d.Default}
	}
	return DeviceList{Devices: ds, Incomplete: a.incomplete}, nil
}

// devices follows the system's device lists, for the app and to try again when
// something was plugged in. Whether a stream lost its device is for the driver
// to say. Reading the lists can take long, so no stream waits for it.
type devices struct {
	eng  *Engine
	once sync.Once
	wake chan struct{}

	mu    sync.Mutex
	clock uint64 // counts reads begun
	lists [2]deviceList
	seq   uint64 // counts changes
	stop  func()
}

type deviceList struct {
	infos      []driver.DeviceInfo
	incomplete bool
	at         uint64 // clock of the read; 0 if there was none
}

// start begins to follow the lists. In synchronous mode the first read is over
// when it returns.
func (d *devices) start() {
	d.once.Do(func() {
		if d.eng.sync {
			if b, err := d.eng.backend(); err == nil {
				d.watch(b, func() {
					d.refresh(b)
					d.eng.links((*link).nudge)
				})
			}
		}
		if d.eng.enter() {
			go d.run()
		}
	})
}

func (d *devices) run() {
	defer d.eng.reads.Done()
	b, err := d.eng.backend()
	if err != nil {
		return
	}
	if !d.eng.sync {
		d.watch(b, func() { signal(d.wake) })
	}
	for {
		select {
		case <-d.eng.ctx.Done():
			return
		case <-d.wake:
			d.refresh(b)
		}
	}
}

func (d *devices) watch(b driver.Backend, fn func()) {
	if stop, err := b.Watch(fn); err == nil {
		d.mu.Lock()
		d.stop = stop
		d.mu.Unlock()
	}
	d.refresh(b)
}

// refresh reads both lists.
func (d *devices) refresh(b driver.Backend) {
	for kind := range d.lists {
		ctx, cancel := context.WithTimeout(d.eng.ctx, 5*time.Second)
		d.read(ctx, b, driver.Kind(kind))
		cancel()
	}
}

// read reads one list, keeps it, and wakes the streams if it changed.
func (d *devices) read(ctx context.Context, b driver.Backend, kind driver.Kind) ([]driver.DeviceInfo, bool, error) {
	d.mu.Lock()
	d.clock++
	at := d.clock
	d.mu.Unlock()
	var (
		infos      []driver.DeviceInfo
		incomplete bool
		err        error
	)
	if lister, ok := b.(driver.DeviceLister); ok {
		infos, incomplete, err = lister.ListDevices(ctx, kind)
	} else {
		infos, err = b.Devices(ctx, kind)
	}
	if err != nil {
		return nil, false, err
	}
	d.mu.Lock()
	l := &d.lists[kind]
	if at < l.at {
		d.mu.Unlock()
		return infos, incomplete, nil // a newer read was faster
	}
	changed := l.at > 0 && (!slices.Equal(infos, l.infos) || l.incomplete != incomplete)
	l.infos, l.incomplete, l.at = slices.Clone(infos), incomplete, at
	if changed {
		d.seq++
	}
	d.mu.Unlock()
	if changed {
		d.eng.events.emit(DevicesChanged{})
		d.eng.links(func(l *link) { signal(l.wake) })
	}
	return infos, incomplete, nil
}

// missing guesses which of several named devices is gone, for an event.
func (d *devices) missing(uses []use) string {
	ctx, cancel := context.WithTimeout(d.eng.ctx, 500*time.Millisecond)
	defer cancel()
	for _, u := range uses {
		list, err := d.eng.Devices(ctx, DeviceKind(u.kind))
		if err == nil && !slices.ContainsFunc(list.Devices, func(i Device) bool { return i.ID == u.id }) {
			return u.id
		}
	}
	return uses[0].id
}

func (d *devices) version() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.seq
}

func (d *devices) close() {
	d.mu.Lock()
	stop := d.stop
	d.stop = nil
	d.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// permanent reports whether opening again is pointless until the user acts.
func permanent(err error) bool {
	return errors.Is(err, driver.ErrUnsupported) ||
		errors.Is(err, driver.ErrPermission) ||
		errors.Is(err, driver.ErrBlocked)
}
