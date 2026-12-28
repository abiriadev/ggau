// Package null is the backend of platforms without an audio driver. It lists
// no devices and opens none.
package null

import (
	"context"

	"github.com/ironpark/ggau/internal/driver"
)

type backend struct{}

func New() driver.Backend { return backend{} }

func (backend) Name() string { return "null" }
func (backend) Devices(context.Context, driver.Kind) ([]driver.DeviceInfo, error) {
	return nil, nil
}
func (backend) Watch(func()) (func(), error) { return nil, driver.ErrUnsupported }
func (backend) OpenOutput(context.Context, driver.OutputConfig) (driver.Stream, error) {
	return nil, driver.ErrUnsupported
}
func (backend) OpenInput(context.Context, driver.InputConfig) (driver.Stream, error) {
	return nil, driver.ErrUnsupported
}
func (backend) OpenDuplex(context.Context, driver.DuplexConfig) (driver.Duplex, error) {
	return nil, driver.ErrUnsupported
}
func (backend) Close() error { return nil }
