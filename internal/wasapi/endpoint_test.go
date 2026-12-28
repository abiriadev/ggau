package wasapi

import (
	"errors"
	"testing"

	"github.com/ironpark/ggau/internal/driver"
)

func TestPresentLost(t *testing.T) {
	out, in := role{flowRender, roleConsole}, role{flowCapture, roleCommunications}
	now := present{
		defaults: map[role]string{out: "speaker", in: ""},
		removed:  map[string]bool{"headset": true, "monitor": false},
	}
	for _, c := range []struct {
		name string
		ends []endpoint
		want error
	}{
		{"default unchanged", []endpoint{{role: out, id: "speaker"}}, nil},
		{"default moved", []endpoint{{role: out, id: "headset"}}, driver.ErrDeviceChanged},
		{"no default left", []endpoint{{role: in, id: "microphone"}}, driver.ErrDeviceChanged},
		{"named and there", []endpoint{{role: out, want: "monitor", id: "monitor"}}, nil},
		{"named and removed", []endpoint{{role: out, want: "headset", id: "headset"}}, driver.ErrNoDevice},
		{"moved and removed", []endpoint{{role: out, id: "headset"}, {role: in, want: "headset", id: "headset"}}, driver.ErrNoDevice},
		{"named, not the default", []endpoint{{role: in, want: "monitor", id: "monitor"}, {role: out, id: "speaker"}}, nil},
	} {
		err := now.lost(c.ends)
		for _, s := range []error{driver.ErrNoDevice, driver.ErrDeviceChanged} {
			if errors.Is(err, s) != (s == c.want) {
				t.Errorf("%s: %v, want %v", c.name, err, c.want)
			}
		}
		if (err == nil) != (c.want == nil) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
}
