package backend

import (
	"github.com/ggstaxx/ggau/internal/driver"
	"github.com/ggstaxx/ggau/internal/wasapi"
)

func open() (driver.Backend, error) { return wasapi.New() }
