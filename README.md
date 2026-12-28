# ggau

Audio playback, recording and voice calls for Go, without cgo.

- **macOS**: CoreAudio. **Windows**: WASAPI. **Linux**: PulseAudio, PipeWire or ALSA.
- Players with seek, fades and buses; recording to any sink; level meters.
- Calls with the system's echo cancellation, Opus, a jitter buffer and clock
  correction. The network is up to the app.
- Waveform data for drawing, and virtual devices for tests.

ggau is new and its API may change. Browsers and BSD build but have no devices yet.

```go
eng := ggau.New(ggau.Config{})
defer eng.Close()

f, err := os.Open("song.wav")
src, err := wav.NewReader(f)
p := eng.NewPlayer(src)
p.Play()
<-p.Done()
```

Recording:

```go
rec, err := eng.Record(ctx, wav.NewWriter(f), ggau.RecordConfig{})
time.Sleep(5 * time.Second)
stats, err := rec.Stop()
```

| Package | |
|---|---|
| `ggau` | engine, players, recorders, sessions, devices |
| `codec/wav` | WAV files |
| `voice` | Opus packets to and from a session |
| `peaks` | waveforms at every zoom level |
| `ggautest` | virtual speakers, microphones and time |

On macOS an app needs `NSMicrophoneUsageDescription` to record.

The design is in [docs/design.md](docs/design.md) (Korean). The drivers contain
code from [Oto](https://github.com/ebitengine/oto); see [FORK.md](FORK.md).
