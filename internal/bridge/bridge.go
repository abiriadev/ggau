// Package bridge lets ggautest build an engine on its own backend without the
// root package exporting the driver contract.
package bridge

import "github.com/ironpark/ggau/internal/driver"

// Options configures an engine built by NewEngine.
type Options struct {
	Backend driver.Backend
	// Synchronous makes Render wait until every playing player has the frames
	// it needs or its source has ended, so output does not depend on
	// goroutine timing. Sources must not block forever in this mode.
	Synchronous bool
}

// NewEngine is set by package ggau. config is a ggau.Config and the result a
// *ggau.Engine.
var NewEngine func(config any, opts Options) any
