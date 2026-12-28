//go:build js

package webaudio

import (
	"context"
	"errors"
	"sync/atomic"
	"syscall/js"
	"testing"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
)

// installMockBrowser installs a configurable mock WebAudio + MediaDevices
// environment on globalThis for Node.js wasm tests.
func installMockBrowser(t *testing.T) js.Value {
	t.Helper()
	mock := js.Global().Call("eval", `(() => {
		const state = {
			sampleRate: 48000,
			initialState: "suspended",
			allowResume: true,
			resumeHangs: false,
			workletAvailable: true,
			devices: [
				{ deviceId: "", label: "", kind: "audiooutput" },
				{ deviceId: "", label: "", kind: "audioinput" },
			],
			getUserMediaError: null,
			getUserMediaDelayMs: 0,
			blobURLs: new Set(),
			revokedURLs: [],
			contexts: [],
			workletNodes: [],
			scriptNodes: [],
			tracks: [],
			deviceChangeListeners: new Set(),
		};

		class MockPort {
			constructor() {
				this.onmessage = null;
				this.sent = [];
			}
			postMessage(msg) {
				this.sent.push(msg);
			}
			emitFromWorklet(data) {
				if (typeof this.onmessage === "function") {
					this.onmessage({ data });
				}
			}
		}

		class MockNode {
			constructor() {
				this.connected = false;
				this.disconnected = false;
			}
			connect() { this.connected = true; }
			disconnect() { this.disconnected = true; }
		}

		class MockWorkletNode extends MockNode {
			constructor(ac, name, opts) {
				super();
				this.ac = ac;
				this.name = name;
				this.opts = opts;
				this.port = new MockPort();
				state.workletNodes.push(this);
			}
		}

		class MockScriptProcessor extends MockNode {
			constructor(size, inCh, outCh) {
				super();
				this.size = size;
				this.inCh = inCh;
				this.outCh = outCh;
				this.onaudioprocess = null;
				state.scriptNodes.push(this);
			}
			trigger(inData) {
				if (typeof this.onaudioprocess !== "function") return null;
				const outChs = [];
				for (let c = 0; c < this.outCh; c++) outChs.push(new Float32Array(this.size));
				const inChs = [];
				for (let c = 0; c < this.inCh; c++) {
					inChs.push(inData && inData[c] ? inData[c] : new Float32Array(this.size));
				}
				const mkBuf = (chs) => ({
					length: this.size,
					numberOfChannels: chs.length,
					getChannelData: (c) => chs[c],
				});
				this.onaudioprocess({
					inputBuffer: mkBuf(inChs),
					outputBuffer: mkBuf(outChs),
				});
				return outChs;
			}
		}

		class MockAudioContext {
			constructor(opts) {
				this.sampleRate = state.sampleRate;
				this.state = state.initialState;
				this.baseLatency = 0.01;
				this.outputLatency = 0.005;
				this.destination = new MockNode();
				this.sinkId = "";
				this.closed = false;
				this.audioWorklet = state.workletAvailable ? {
					modules: [],
					addModule: (url) => {
						this.audioWorklet.modules.push(url);
						return Promise.resolve();
					},
				} : undefined;
				state.contexts.push(this);
			}
			setSinkId(id) {
				this.sinkId = id;
				return Promise.resolve();
			}
			resume() {
				if (state.resumeHangs) {
					return new Promise(() => {});
				}
				if (state.allowResume) {
					this.state = "running";
				}
				return Promise.resolve();
			}
			suspend() {
				if (this.state === "running") this.state = "suspended";
				return Promise.resolve();
			}
			close() {
				this.state = "closed";
				this.closed = true;
				return Promise.resolve();
			}
			createMediaStreamSource(ms) {
				return new MockNode();
			}
			createGain() {
				const n = new MockNode();
				n.gain = { value: 1 };
				return n;
			}
			createScriptProcessor(size, inCh, outCh) {
				return new MockScriptProcessor(size, inCh, outCh);
			}
		}

		class MockTrack {
			constructor() {
				this.stopped = false;
				this.onended = null;
				state.tracks.push(this);
			}
			stop() { this.stopped = true; }
			end() {
				if (typeof this.onended === "function") this.onended();
			}
		}

		const mockMediaDevices = {
			enumerateDevices: () => Promise.resolve(state.devices.slice()),
			getUserMedia: (constraints) => {
				const run = () => {
					if (state.getUserMediaError) {
						return Promise.reject(state.getUserMediaError);
					}
					const track = new MockTrack();
					return Promise.resolve({
						getTracks: () => [track],
						getAudioTracks: () => [track],
					});
				};
				if (state.getUserMediaDelayMs > 0) {
					return new Promise((res, rej) => {
						setTimeout(() => run().then(res, rej), state.getUserMediaDelayMs);
					});
				}
				return run();
			},
			addEventListener: (ev, fn) => {
				if (ev === "devicechange") state.deviceChangeListeners.add(fn);
			},
			removeEventListener: (ev, fn) => {
				if (ev === "devicechange") state.deviceChangeListeners.delete(fn);
			},
		};

		let nextURL = 1;
		globalThis.AudioContext = MockAudioContext;
		globalThis.AudioWorkletNode = MockWorkletNode;
		if (typeof globalThis.Blob === "undefined") {
			globalThis.Blob = class MockBlob { constructor(parts, opts) { this.parts = parts; this.opts = opts; } };
		}
		globalThis.URL = Object.assign(globalThis.URL || {}, {
			createObjectURL: () => {
				const u = "blob:mock-" + (nextURL++);
				state.blobURLs.add(u);
				return u;
			},
			revokeObjectURL: (u) => {
				state.blobURLs.delete(u);
				state.revokedURLs.push(u);
			},
		});
		Object.defineProperty(globalThis, "navigator", {
			configurable: true,
			value: { mediaDevices: mockMediaDevices },
		});

		state.fireDeviceChange = () => {
			for (const fn of state.deviceChangeListeners) fn();
		};
		return state;
	})()`)
	return mock
}

func TestWebAudioDevicesAndWatch(t *testing.T) {
	mock := installMockBrowser(t)
	b := New().(*backend)
	defer b.Close()

	// Before permission: empty ids/labels -> Incomplete == true.
	devs, incomplete, err := b.ListDevices(context.Background(), driver.Output)
	if err != nil || !incomplete || len(devs) != 0 {
		t.Fatalf("before permission: devs=%+v incomplete=%v err=%v", devs, incomplete, err)
	}

	// After permission: labeled devices -> Incomplete == false.
	mock.Set("devices", js.Global().Call("eval", `[
		{ deviceId: "default", label: "Default Output", kind: "audiooutput" },
		{ deviceId: "usb-out", label: "USB DAC", kind: "audiooutput" },
		{ deviceId: "mic-1", label: "USB Mic", kind: "audioinput" }
	]`))
	devs, incomplete, err = b.ListDevices(context.Background(), driver.Output)
	if err != nil || incomplete || len(devs) != 2 || !devs[0].Default || devs[0].ID != "default" {
		t.Fatalf("after permission outputs: devs=%+v incomplete=%v err=%v", devs, incomplete, err)
	}
	inDevs, incomplete, err := b.ListDevices(context.Background(), driver.Input)
	if err != nil || incomplete || len(inDevs) != 1 || !inDevs[0].Default || inDevs[0].ID != "mic-1" {
		t.Fatalf("after permission inputs: devs=%+v incomplete=%v err=%v", inDevs, incomplete, err)
	}

	// Watch receives devicechange and unsubscribes cleanly.
	ch := make(chan struct{}, 2)
	stop, err := b.Watch(func() { ch <- struct{}{} })
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	mock.Call("fireDeviceChange")
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("devicechange notification not received")
	}
	stop()
	if got := mock.Get("deviceChangeListeners").Get("size").Int(); got != 0 {
		t.Fatalf("devicechange listener leaked: size=%d", got)
	}
}

func TestWebAudioOutputAutoplayBlockedAndWorklet(t *testing.T) {
	mock := installMockBrowser(t)
	mock.Set("allowResume", false)

	b := New()
	defer b.Close()

	var rendered atomic.Int32
	st, err := b.OpenOutput(context.Background(), driver.OutputConfig{
		Channels: 2,
		Buffer:   60 * time.Millisecond,
		Render: func(dst []float32) {
			rendered.Add(1)
			for i := range dst {
				dst[i] = 0.25
			}
		},
	})
	if err != nil {
		t.Fatalf("OpenOutput: %v", err)
	}
	defer st.Close()

	// Blocked by autoplay policy -> ErrBlocked!
	if err := st.Start(); !errors.Is(err, driver.ErrBlocked) {
		t.Fatalf("Start while blocked = %v, want ErrBlocked", err)
	}
	if rendered.Load() != 0 {
		t.Fatalf("Render called while blocked: %d", rendered.Load())
	}

	// User interaction unlocks AudioContext -> Start succeeds and pushes chunks to worklet.
	mock.Set("allowResume", true)
	if err := st.Start(); err != nil {
		t.Fatalf("Start after unlock: %v", err)
	}
	if rendered.Load() == 0 {
		t.Fatal("Render not called on Start")
	}
	lat, ok := st.Latency()
	if !ok || lat <= 0 {
		t.Fatalf("Latency = (%v, %v)", lat, ok)
	}

	// Worklet requests refill -> Render called again.
	before := rendered.Load()
	wn := mock.Get("workletNodes").Index(0)
	wn.Get("port").Call("emitFromWorklet", 0)
	if rendered.Load() <= before {
		t.Fatal("worklet refill did not invoke Render")
	}

	// Stop sends "clear" and blocks further Render calls.
	if err := st.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	afterStop := rendered.Load()
	wn.Get("port").Call("emitFromWorklet", 0)
	if rendered.Load() != afterStop {
		t.Fatal("Render called after Stop")
	}

	// Close revokes Blob URL and closes AudioContext.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := mock.Get("blobURLs").Get("size").Int(); got != 0 {
		t.Fatalf("Blob URL leaked: %d", got)
	}
	if !mock.Get("contexts").Index(0).Get("closed").Bool() {
		t.Fatal("AudioContext not closed")
	}
}

func TestWebAudioOutputScriptProcessorFallbackAndResample(t *testing.T) {
	mock := installMockBrowser(t)
	mock.Set("workletAvailable", false)
	mock.Set("sampleRate", 44100)

	b := New()
	defer b.Close()

	st, err := b.OpenOutput(context.Background(), driver.OutputConfig{
		Channels: 1,
		Render: func(dst []float32) {
			for i := range dst {
				dst[i] = 0.5
			}
		},
	})
	if err != nil {
		t.Fatalf("OpenOutput fallback: %v", err)
	}
	defer st.Close()
	if err := st.Start(); err != nil {
		t.Fatalf("Start fallback: %v", err)
	}
	sp := mock.Get("scriptNodes").Index(0)
	chs := sp.Call("trigger")
	c0 := chs.Index(0)
	var sum float64
	for i := range c0.Length() {
		sum += c0.Index(i).Float()
	}
	if sum < 100 {
		t.Fatalf("expected resampled non-zero audio, sum=%v", sum)
	}
}

func TestWebAudioInputCaptureCancelAndLoss(t *testing.T) {
	mock := installMockBrowser(t)
	b := New()
	defer b.Close()

	// Permission denied -> ErrPermission.
	mock.Set("getUserMediaError", js.Global().Call("eval", `({ name: "NotAllowedError", message: "denied" })`))
	if _, err := b.OpenInput(context.Background(), driver.InputConfig{Channels: 1, Capture: func(driver.Captured) {}}); !errors.Is(err, driver.ErrPermission) {
		t.Fatalf("denied OpenInput = %v, want ErrPermission", err)
	}

	// Canceled ctx while prompt is pending must stop late-resolved tracks!
	mock.Set("getUserMediaError", js.Null())
	mock.Set("getUserMediaDelayMs", 30)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if _, err := b.OpenInput(ctx, driver.InputConfig{Channels: 1, Capture: func(driver.Captured) {}}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled OpenInput = %v, want DeadlineExceeded", err)
	}
	time.Sleep(60 * time.Millisecond)
	if n := mock.Get("tracks").Length(); n != 1 || !mock.Get("tracks").Index(0).Get("stopped").Bool() {
		t.Fatalf("late-resolved track was not stopped: tracks=%d", n)
	}

	// Normal capture + track end -> OnLost.
	mock.Set("getUserMediaDelayMs", 0)
	var captured atomic.Int64
	lostCh := make(chan error, 2)
	st, err := b.OpenInput(context.Background(), driver.InputConfig{
		Channels: 1,
		Capture: func(c driver.Captured) {
			captured.Add(int64(len(c.Samples)))
		},
		OnLost: func(err error) { lostCh <- err },
	})
	if err != nil {
		t.Fatalf("OpenInput: %v", err)
	}
	defer st.Close()
	if err := st.Start(); err != nil {
		t.Fatalf("Start input: %v", err)
	}

	// Emit a Float32Array chunk from mock input worklet.
	wn := mock.Get("workletNodes").Index(0)
	chunk := js.Global().Get("Float32Array").New(workletChunk)
	for i := range workletChunk {
		chunk.SetIndex(i, 0.25)
	}
	wn.Get("port").Call("emitFromWorklet", chunk)
	if captured.Load() != workletChunk {
		t.Fatalf("captured=%d want=%d", captured.Load(), workletChunk)
	}

	// Track ended fires OnLost with ErrDeviceChanged.
	lastTrack := mock.Get("tracks").Index(mock.Get("tracks").Length() - 1)
	lastTrack.Call("end")
	select {
	case err := <-lostCh:
		if !errors.Is(err, driver.ErrDeviceChanged) {
			t.Fatalf("OnLost = %v, want ErrDeviceChanged", err)
		}
	case <-time.After(time.Second):
		t.Fatal("OnLost not delivered on track.end")
	}

	// Duplex returns ErrUnsupported in browsers.
	if _, err := b.OpenDuplex(context.Background(), driver.DuplexConfig{OutputChannels: 2}); !errors.Is(err, driver.ErrUnsupported) {
		t.Fatalf("OpenDuplex = %v, want ErrUnsupported", err)
	}
}

func TestWebAudioResumeHangsReturnsBlocked(t *testing.T) {
	mock := installMockBrowser(t)
	mock.Set("resumeHangs", true)

	b := New()
	defer b.Close()

	st, err := b.OpenOutput(context.Background(), driver.OutputConfig{
		Channels: 2,
		Render:   func(dst []float32) { clear(dst) },
	})
	if err != nil {
		t.Fatalf("OpenOutput: %v", err)
	}
	defer st.Close()

	start := time.Now()
	err = st.Start()
	if !errors.Is(err, driver.ErrBlocked) {
		t.Fatalf("Start when resume hangs = %v, want ErrBlocked", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Start hung too long: %v", elapsed)
	}
}
