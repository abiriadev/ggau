//go:build !darwin && !windows && !linux && !js

package backend

import (
	"github.com/ggstaxx/ggau/internal/driver"
	"github.com/ggstaxx/ggau/internal/null"
)

func open() (driver.Backend, error) { return null.New(), nil }
