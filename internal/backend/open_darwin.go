package backend

import (
	"github.com/ggstaxx/ggau/internal/coreaudio"
	"github.com/ggstaxx/ggau/internal/driver"
)

func open() (driver.Backend, error) { return coreaudio.New() }
