package backend

import (
	"github.com/ironpark/ggau/internal/coreaudio"
	"github.com/ironpark/ggau/internal/driver"
)

func open() (driver.Backend, error) { return coreaudio.New() }
