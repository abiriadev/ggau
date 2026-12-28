package wasapi

import (
	"fmt"

	"github.com/ironpark/ggau/internal/driver"
)

// role is a default device: the one of a flow for a role.
type role struct{ flow, role int }

// endpoint is the device a stream uses.
type endpoint struct {
	role
	want string // empty to follow the default device of role
	id   string // the device in use, set once it is open
}

func (p endpoint) follows() bool { return p.want == "" }

// present is what the OS says about the devices some streams use.
type present struct {
	defaults map[role]string // "" if there is none
	removed  map[string]bool
}

// lost returns why a stream using ends must stop, or nil. A device that was
// asked for and is gone comes first, as opening again cannot help then.
func (now present) lost(ends []endpoint) error {
	for _, p := range ends {
		if !p.follows() && now.removed[p.want] {
			return fmt.Errorf("wasapi: the device was removed: %w", driver.ErrNoDevice)
		}
	}
	for _, p := range ends {
		if p.follows() && now.defaults[p.role] != p.id {
			return fmt.Errorf("wasapi: the default device moved: %w", driver.ErrDeviceChanged)
		}
	}
	return nil
}
