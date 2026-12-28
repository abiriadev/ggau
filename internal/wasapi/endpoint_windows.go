package wasapi

import (
	"fmt"

	"github.com/ironpark/ggau/internal/driver"
)

func (p *endpoint) find(e *iEnumerator) (*iDevice, error) {
	var d *iDevice
	var err error
	if p.follows() {
		d, err = e.defaultEndpoint(p.flow, p.role.role)
	} else {
		d, err = e.device(p.want)
	}
	if err != nil {
		return nil, err
	}
	state := uint32(deviceStateActive)
	if !p.follows() {
		state, err = d.state()
	}
	if err == nil && state != deviceStateActive {
		err = fmt.Errorf("wasapi: device is not active: %w", driver.ErrNoDevice)
	}
	if err == nil {
		p.id, err = d.id()
	}
	if err != nil {
		release(&d)
		return nil, err
	}
	return d, nil
}

// isRemoved reports whether id is known to be unplugged, disabled or gone. If
// the OS cannot say, as while the audio service restarts, it is not.
func isRemoved(e *iEnumerator, id string) bool {
	d, err := e.device(id)
	if err != nil {
		return hasHRESULT(err, eNotFound)
	}
	defer release(&d)
	state, err := d.state()
	return err == nil && state != deviceStateActive
}

// look asks the OS about everything in ends.
func look(ends []endpoint) (present, error) {
	e, err := newEnumerator()
	if err != nil {
		return present{}, err
	}
	defer release(&e)
	now := present{map[role]string{}, map[string]bool{}}
	for _, p := range ends {
		if !p.follows() {
			now.removed[p.want] = isRemoved(e, p.want)
		} else if now.defaults[p.role], err = defaultID(e, p.role); err != nil {
			return present{}, err
		}
	}
	return now, nil
}

// clientConfig is how to open an endpoint.
type clientConfig struct {
	channels int
	flags    uint32
	category int32
	raw      bool // without the driver's voice processing, if it can
	length   func(period ticks) ticks
}

// client is an initialized audio client and what was granted.
type client struct {
	*iClient
	length ticks
	frames uint32
}

func openClient(d *iDevice, cfg clientConfig) (client, error) {
	if cfg.raw {
		if c, err := initClient(d, cfg, optionRaw); err == nil {
			return c, nil
		}
		// Most likely the driver has no raw mode. A client whose Initialize
		// failed cannot be used again, so start over.
	}
	return initClient(d, cfg, optionNone)
}

func initClient(d *iDevice, cfg clientConfig, options int32) (out client, err error) {
	c, err := d.client()
	if err != nil {
		return client{}, err
	}
	defer func() {
		if err != nil {
			release(&c)
		}
	}()
	if err := c.setProperties(cfg.category, options); err != nil {
		return client{}, err
	}
	period, err := c.period()
	if err != nil {
		return client{}, err
	}
	length := cfg.length(period)
	format := floatFormat(driver.SampleRate, cfg.channels)
	// AUTOCONVERTPCM has the OS convert to the device's own format, and
	// SRC_DEFAULT_QUALITY makes it use its better resampler for that.
	flags := cfg.flags | streamEventCallback | streamNoPersist | streamAutoConvertPCM | streamDefaultQuality
	if err := c.initialize(flags, length, &format); err != nil {
		return client{}, err
	}
	frames, err := c.bufferSize()
	if err != nil {
		return client{}, err
	}
	return client{iClient: c, length: length, frames: frames}, nil
}

// listDevices returns the active devices of flow.
func listDevices(kind driver.Kind) ([]driver.DeviceInfo, error) {
	e, err := newEnumerator()
	if err != nil {
		return nil, err
	}
	defer release(&e)
	flow := flowRender
	if kind == driver.Input {
		flow = flowCapture
	}
	def, err := defaultID(e, role{flow, roleConsole})
	if err != nil {
		return nil, err
	}
	list, err := e.endpoints(flow)
	if err != nil {
		return nil, err
	}
	defer release(&list)
	n, err := list.count()
	if err != nil {
		return nil, err
	}
	var out []driver.DeviceInfo
	for i := range n {
		info, err := describe(list, i)
		if err != nil {
			continue // it was unplugged meanwhile
		}
		info.Kind = kind
		info.Default = info.ID == def
		out = append(out, info)
	}
	return out, nil
}

func describe(list *iCollection, i uint32) (driver.DeviceInfo, error) {
	d, err := list.item(i)
	if err != nil {
		return driver.DeviceInfo{}, err
	}
	defer release(&d)
	id, err := d.id()
	if err != nil {
		return driver.DeviceInfo{}, err
	}
	name, err := d.name()
	if err != nil || name == "" {
		name = id
	}
	return driver.DeviceInfo{ID: id, Name: name}, nil
}

// defaultID returns the default device of r, or "" if there is none.
func defaultID(e *iEnumerator, r role) (string, error) {
	p := endpoint{role: r}
	d, err := p.find(e)
	if hasHRESULT(err, eNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	release(&d)
	return p.id, nil
}
