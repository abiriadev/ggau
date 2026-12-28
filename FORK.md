# Fork notice

ggau is not a fork as a whole. Its platform drivers contain code ported from
[Oto](https://github.com/ebitengine/oto), and this file says which.

| | |
|---|---|
| Upstream | `https://github.com/ebitengine/oto` |
| Ported from | v3, commit `0ec3daeb5` |
| License | Apache-2.0, unchanged. See `LICENSE` and `NOTICE.md`. |

No Oto release is tracked. Fixes are carried over by hand.

Common to all of them: no global context, any number of engines that can be
closed, float32 at 48 kHz instead of a byte stream, and recording, calls and
device selection, which Oto does not have. The structure of players, buses and
sources was informed by [miniaudio](https://github.com/mackron/miniaudio); no
code comes from it.

## macOS: `internal/coreaudio`

| Here | From | Changes |
|---|---|---|
| `queue_darwin.go` (output), `api_darwin.go` (AudioQueue bindings and structs) | `driver_darwin.go`, `api_darwin.go` | One stream per queue instead of the global `theContext`; streams are found by a handle in the user data. Buffer count and size follow the wanted length. The callback renders and queues in place of a locked goroutine loop. The play time comes from `AudioQueueEnqueueBufferWithParameters` instead of a frame count kept beside the queue. A queue that ran dry gets silence instead of audio it would skip. A dead queue is reported to the owner instead of rebuilt here. |
| `hal_darwin.go` (`hal.latency`) | `api_macos.go` (`outputLatency`) | Any device and direction, not only the default output. |

## Windows: `internal/wasapi`

| Here | From | Changes |
|---|---|---|
| `abi.go` | `api_wasapi_windows.go` | GUIDs, constants, vtables and structs, renamed and moved to a file that builds everywhere. New: capture, clock, device collection, property store, effects manager, echo control and the two notification interfaces. |
| `com_windows.go` | `api_wasapi_windows.go`, `comThread` in `driver_wasapi_windows.go` | The COM calls, reduced to those used, with one error check. `Initialize` keeps oto's handling of 64-bit arguments on 386. COM work outside streams runs on short-lived threads instead of a permanent one. |
| `hresult.go` | the error types in `api_wasapi_windows.go` | One type for every HRESULT, which matches the sentinel errors of `internal/driver`. |
| `endpoint_windows.go`, `unit_windows.go` | `driver_wasapi_windows.go` | Client setup and the render loop. The stream's own thread makes every call. Renders straight into the endpoint buffer, keeps only the requested amount queued, fills it before the start, and reports latency. |

## Linux: `internal/linuxaudio`

| Here | From | Kept | Changed |
|---|---|---|---|
| `alsa_lib_linux.go` | `driver_alsa_unix.go` | the purego bindings, the device name hints | bound to a value instead of package variables, loaded once on first use; added capture, suspend, software parameters and nonblocking calls; device list instead of a list of names to try |
| `alsa_linux.go` | `driver_alsa_unix.go` | the hardware parameters, the `plug` fallback, `snd_pcm_delay` for the latency | nonblocking I/O that can be stopped and closed; xrun and suspend handling of our own with gap accounting; capture and duplex; limit on devices without a clock |
| `pulse_stream_linux.go` | `driver_pulseaudio_unix.go` | the latency request and its arithmetic, the 100 ms default buffer | written on `jfreymuth/pulse/proto` instead of the `pulse` package, whose client blocks without limit, races on its stream state and cannot report every lost connection; recording, duplex, device selection, echo cancellation, loss reports |

WinMM was not ported, and neither was Oto's own recovery: a driver reports the
loss and the engine opens the stream again.
