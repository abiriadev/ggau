// Package coreaudio is the darwin audio driver.
//
// Playback and recording use AudioQueue. It converts to the device's rate and
// tracks the default device by itself. For recording it was chosen over a
// HAL output unit because it reads the device on a thread of its own and keeps
// what Go has not taken: a callback blocked for 40 seconds lost nothing, while
// the unit lost as much as the callback was late. Its time stamps agree with
// the frame count to well under a millisecond, so a jump means lost frames.
//
// Calls use the VoiceProcessingIO unit with real-time Go callbacks. The unit
// stays on the devices it was opened with, so a default device that moves
// ends the stream with driver.ErrDeviceChanged.
package coreaudio
