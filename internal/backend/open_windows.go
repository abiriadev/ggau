package backend

import (
	"github.com/ironpark/ggau/internal/driver"
	"github.com/ironpark/ggau/internal/wasapi"
)

func open() (driver.Backend, error) { return wasapi.New() }
