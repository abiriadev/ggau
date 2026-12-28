// Package ggau plays, records and carries calls on macOS, Windows and Linux,
// without cgo. An [Engine] owns the devices; [Player], [Recorder] and [Session]
// are what it does with them. Audio is interleaved float32, and the engine runs
// at 48 kHz.
package ggau
