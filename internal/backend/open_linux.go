package backend

import (
	"github.com/ironpark/ggau/internal/driver"
	"github.com/ironpark/ggau/internal/linuxaudio"
)

func open() (driver.Backend, error) { return linuxaudio.New() }
