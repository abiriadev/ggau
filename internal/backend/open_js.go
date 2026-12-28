//go:build js

package backend

import (
	"github.com/ggstaxx/ggau/internal/driver"
	"github.com/ggstaxx/ggau/internal/webaudio"
)

func open() (driver.Backend, error) { return webaudio.New(), nil }
