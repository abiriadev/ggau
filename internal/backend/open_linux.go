package backend

import (
	"github.com/ggstaxx/ggau/internal/driver"
	"github.com/ggstaxx/ggau/internal/linuxaudio"
)

func open() (driver.Backend, error) { return linuxaudio.New() }
