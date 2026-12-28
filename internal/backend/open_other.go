//go:build !darwin && !windows && !linux

package backend

import (
	"github.com/ironpark/ggau/internal/driver"
	"github.com/ironpark/ggau/internal/null"
)

func open() (driver.Backend, error) { return null.New(), nil }
