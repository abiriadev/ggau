// Package backend picks the audio driver for the current platform.
package backend

import "github.com/ironpark/ggau/internal/driver"

// Open returns the platform's backend. It opens no device.
func Open() (driver.Backend, error) { return open() }
