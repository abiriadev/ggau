// Package wasapi is the Windows audio driver. It calls WASAPI and the MMDevice
// API through their COM vtables.
//
// Every stream has one OS thread that owns its COM objects and runs all of its
// callbacks. What does not need COM is in files that build everywhere, so that
// it can be tested on any machine: the memory layouts (abi.go), error mapping
// (hresult.go), time and gap arithmetic (timing.go), the stream's life cycle
// (stream.go), what a device change means for a stream (endpoint.go) and who is
// told of one (hub.go, keeper.go).
package wasapi
