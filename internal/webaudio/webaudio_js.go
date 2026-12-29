//go:build js

package webaudio

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"syscall/js"
	"time"
	"unsafe"

	"github.com/ggstaxx/ggau/internal/driver"
)

type backend struct {
	closed atomic.Bool
}

// New returns the browser WebAudio backend. It touches no AudioContext or
// microphone until a stream is opened.
func New() driver.Backend { return &backend{} }

var _ driver.DeviceLister = (*backend)(nil)

func (*backend) Name() string { return "webaudio" }

func (b *backend) Close() error {
	b.closed.Store(true)
	return nil
}

func (b *backend) ready(ctx context.Context) error {
	if b.closed.Load() {
		return driver.ErrClosed
	}
	return ctx.Err()
}

func (b *backend) Devices(ctx context.Context, kind driver.Kind) ([]driver.DeviceInfo, error) {
	list, _, err := b.ListDevices(ctx, kind)
	return list, err
}

func (b *backend) ListDevices(ctx context.Context, kind driver.Kind) ([]driver.DeviceInfo, bool, error) {
	if err := b.ready(ctx); err != nil {
		return nil, false, err
	}
	md := mediaDevices()
	if !md.Truthy() || !md.Get("enumerateDevices").Truthy() {
		return nil, true, nil
	}
	res, err := awaitPromise(ctx, md.Call("enumerateDevices"))
	if err != nil {
		return nil, false, err
	}
	n := res.Length()
	raw := make([]rawDevice, n)
	for i := range n {
		item := res.Index(i)
		raw[i] = rawDevice{
			id:    jsString(item, "deviceId"),
			label: jsString(item, "label"),
			kind:  jsString(item, "kind"),
		}
	}
	list, incomplete := mapDevices(raw, kind)
	return list, incomplete, nil
}

func (b *backend) Watch(fn func()) (func(), error) {
	if b.closed.Load() {
		return nil, driver.ErrClosed
	}
	md := mediaDevices()
	if !md.Truthy() || !md.Get("addEventListener").Truthy() {
		return nil, fmt.Errorf("webaudio: devicechange unsupported: %w", driver.ErrUnsupported)
	}
	cb := js.FuncOf(func(js.Value, []js.Value) any {
		go fn()
		return nil
	})
	md.Call("addEventListener", "devicechange", cb)
	return sync.OnceFunc(func() {
		if md.Get("removeEventListener").Truthy() {
			md.Call("removeEventListener", "devicechange", cb)
		}
		cb.Release()
	}), nil
}

func (b *backend) OpenOutput(ctx context.Context, cfg driver.OutputConfig) (driver.Stream, error) {
	if err := b.ready(ctx); err != nil {
		return nil, err
	}
	if err := checkChannels(cfg.Channels); err != nil {
		return nil, err
	}
	ac, err := newAudioContext()
	if err != nil {
		return nil, err
	}
	if cfg.DeviceID != "" && ac.Get("setSinkId").Truthy() {
		if _, err := awaitPromise(ctx, ac.Call("setSinkId", cfg.DeviceID)); err != nil {
			closeAudioContext(ac)
			return nil, err
		}
	}
	ctxRate := sanitizeRate(int(ac.Get("sampleRate").Float()))
	bufDur := clampBuffer(cfg.Buffer)
	target := targetFrames(bufDur, ctxRate)

	s := &outputStream{
		ac:     ac,
		ch:     cfg.Channels,
		rate:   ctxRate,
		target: target,
		onLost: cfg.OnLost,
		pumper: newOutputPumper(cfg.Channels, ctxRate, cfg.Render),
		scratch: make([]float32, workletChunk*cfg.Channels),
		byteBuf: make([]byte, workletChunk*cfg.Channels*4),
	}
	if err := s.setupNode(ctx); err != nil {
		s.Close()
		return nil, err
	}
	// OpenOutput must return a stopped stream.
	if ac.Get("state").String() == "running" && ac.Get("suspend").Truthy() {
		_, _ = awaitPromiseTimeout(ac.Call("suspend"), resumeTimeout)
	}
	return s, nil
}

func (b *backend) OpenInput(ctx context.Context, cfg driver.InputConfig) (driver.Stream, error) {
	if cfg.Loopback {
		return nil, fmt.Errorf("webaudio: recording what is played: %w", driver.ErrUnsupported)
	}
	if err := b.ready(ctx); err != nil {
		return nil, err
	}
	if err := checkChannels(cfg.Channels); err != nil {
		return nil, err
	}
	md := mediaDevices()
	if !md.Truthy() || !md.Get("getUserMedia").Truthy() {
		return nil, fmt.Errorf("webaudio: getUserMedia unavailable: %w", driver.ErrUnsupported)
	}
	if !audioContextCtor().Truthy() {
		return nil, fmt.Errorf("webaudio: AudioContext unavailable: %w", driver.ErrUnsupported)
	}

	audioConstraints := map[string]any{
		"channelCount": map[string]any{"ideal": cfg.Channels},
		"sampleRate":   map[string]any{"ideal": driver.SampleRate},
	}
	if cfg.DeviceID != "" {
		audioConstraints["deviceId"] = map[string]any{"exact": cfg.DeviceID}
	}
	constraints := map[string]any{"audio": audioConstraints}

	mediaStream, err := awaitMediaStream(ctx, md.Call("getUserMedia", constraints))
	if err != nil {
		return nil, err
	}

	ac, err := newAudioContext()
	if err != nil {
		stopMediaStream(mediaStream)
		return nil, err
	}
	ctxRate := sanitizeRate(int(ac.Get("sampleRate").Float()))
	s := &inputStream{
		ac:      ac,
		ms:      mediaStream,
		ch:      cfg.Channels,
		rate:    ctxRate,
		onLost:  cfg.OnLost,
		conv:    newInputConverter(cfg.Channels, ctxRate, cfg.Capture),
		byteBuf: make([]byte, workletChunk*cfg.Channels*4),
		scratch: make([]float32, workletChunk*cfg.Channels),
	}
	if err := s.setupNode(ctx); err != nil {
		s.Close()
		return nil, err
	}
	s.watchTracks()
	return s, nil
}

func (b *backend) OpenDuplex(ctx context.Context, _ driver.DuplexConfig) (driver.Duplex, error) {
	if err := b.ready(ctx); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("webaudio: duplex calls: %w", driver.ErrUnsupported)
}

// outputStream plays audio through AudioWorkletNode (or ScriptProcessorNode fallback).
type outputStream struct {
	mu      sync.Mutex
	ac      js.Value
	node    js.Value
	port    js.Value
	blobURL string
	useProc bool // ScriptProcessorNode fallback
	ch      int
	rate    int
	target  int
	onLost  driver.LostFunc
	pumper  *outputPumper
	scratch []float32
	byteBuf []byte

	running bool
	closed  atomic.Bool
	queued  atomic.Int64
	funcs   []js.Func
	close1  sync.Once
}

func (s *outputStream) setupNode(ctx context.Context) error {
	if url, err := loadWorkletModule(ctx, s.ac); err == nil {
		s.blobURL = url
		ctor := js.Global().Get("AudioWorkletNode")
		if ctor.Truthy() {
			opts := map[string]any{
				"numberOfInputs":     0,
				"numberOfOutputs":    1,
				"outputChannelCount": []any{s.ch},
				"processorOptions": map[string]any{
					"channels": s.ch,
					"lowWater": max(s.target/2, workletChunk),
				},
			}
			node, err := safeNew(ctor, s.ac, "ggau-output", opts)
			if err == nil {
				s.node = node
				s.port = node.Get("port")
				onMsg := js.FuncOf(func(_ js.Value, args []js.Value) any {
					if len(args) > 0 {
						q := int64(args[0].Get("data").Int())
						s.queued.Store(q)
						s.refill(int(q))
					}
					return nil
				})
				s.funcs = append(s.funcs, onMsg)
				s.port.Set("onmessage", onMsg)
				s.node.Call("connect", s.ac.Get("destination"))
				return nil
			}
		}
		revokeBlobURL(url)
		s.blobURL = ""
	}
	// Fallback to ScriptProcessorNode when AudioWorklet is unavailable.
	if !s.ac.Get("createScriptProcessor").Truthy() {
		return fmt.Errorf("webaudio: neither AudioWorklet nor ScriptProcessorNode available: %w", driver.ErrUnsupported)
	}
	procSize := 1024
	node := s.ac.Call("createScriptProcessor", procSize, 0, s.ch)
	s.node = node
	s.useProc = true
	if len(s.scratch) < procSize*s.ch {
		s.scratch = make([]float32, procSize*s.ch)
	}
	onProc := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) == 0 {
			return nil
		}
		outBuf := args[0].Get("outputBuffer")
		frames := outBuf.Get("length").Int()
		s.mu.Lock()
		running := s.running && !s.closed.Load()
		if running {
			need := frames * s.ch
			if len(s.scratch) < need {
				s.scratch = make([]float32, need)
			}
			s.pumper.fill(s.scratch[:need])
			writeAudioBuffer(outBuf, s.scratch[:need], s.ch)
		} else {
			clearAudioBuffer(outBuf, s.ch)
		}
		s.mu.Unlock()
		return nil
	})
	s.funcs = append(s.funcs, onProc)
	node.Set("onaudioprocess", onProc)
	node.Call("connect", s.ac.Get("destination"))
	return nil
}

func (s *outputStream) Start() error {
	s.mu.Lock()
	if s.closed.Load() {
		s.mu.Unlock()
		return driver.ErrClosed
	}
	if s.running {
		s.mu.Unlock()
		return nil
	}
	ac := s.ac
	s.mu.Unlock()

	if err := resumeAudioContext(ac); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return driver.ErrClosed
	}
	if s.running {
		return nil
	}
	s.pumper.reset()
	s.running = true
	if !s.useProc && s.port.Truthy() {
		s.port.Call("postMessage", "start")
		s.queued.Store(0)
		s.refillLocked(0)
	}
	return nil
}

func (s *outputStream) refill(queued int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running || s.closed.Load() || s.useProc {
		return
	}
	s.refillLocked(queued)
}

func (s *outputStream) refillLocked(queued int) {
	for queued < s.target {
		s.pumper.fill(s.scratch)
		arr := float32SliceToJS(s.scratch, s.byteBuf)
		transfer := js.Global().Get("Array").New(arr.Get("buffer"))
		s.port.Call("postMessage", arr, transfer)
		queued += workletChunk
	}
	s.queued.Store(int64(queued))
}

func (s *outputStream) Stop() error {
	s.mu.Lock()
	if s.closed.Load() || !s.running {
		s.mu.Unlock()
		return nil
	}
	s.running = false
	s.queued.Store(0)
	if !s.useProc && s.port.Truthy() {
		s.port.Call("postMessage", "clear")
	}
	ac := s.ac
	s.mu.Unlock()
	if ac.Truthy() && ac.Get("suspend").Truthy() {
		_, _ = awaitPromiseTimeout(ac.Call("suspend"), resumeTimeout)
	}
	return nil
}

func (s *outputStream) Close() error {
	s.close1.Do(func() {
		s.mu.Lock()
		s.running = false
		s.closed.Store(true)
		s.queued.Store(0)
		if !s.useProc && s.port.Truthy() {
			s.port.Call("postMessage", "clear")
			s.port.Set("onmessage", js.Null())
		}
		if s.node.Truthy() {
			if s.useProc {
				s.node.Set("onaudioprocess", js.Null())
			}
			safeCallJS(func() { s.node.Call("disconnect") })
		}
		url := s.blobURL
		s.blobURL = ""
		ac := s.ac
		funcs := s.funcs
		s.funcs = nil
		s.mu.Unlock()

		if url != "" {
			revokeBlobURL(url)
		}
		closeAudioContext(ac)
		for _, fn := range funcs {
			fn.Release()
		}
	})
	return nil
}

func (s *outputStream) Latency() (time.Duration, bool) {
	if s.closed.Load() || !s.ac.Truthy() {
		return 0, false
	}
	return computeLatency(jsFloat(s.ac, "baseLatency"), jsFloat(s.ac, "outputLatency"), int(s.queued.Load()), s.rate)
}

// inputStream records microphone audio through AudioWorkletNode (or ScriptProcessorNode fallback).
type inputStream struct {
	mu      sync.Mutex
	ac      js.Value
	ms      js.Value
	srcNode js.Value
	node    js.Value
	gain    js.Value
	port    js.Value
	blobURL string
	useProc bool
	ch      int
	rate    int
	onLost  driver.LostFunc
	conv    *inputConverter
	byteBuf []byte
	scratch []float32

	running bool
	closed  atomic.Bool
	lost1   sync.Once
	close1  sync.Once
	funcs   []js.Func
}

func (s *inputStream) setupNode(ctx context.Context) error {
	s.srcNode = s.ac.Call("createMediaStreamSource", s.ms)
	s.gain = s.ac.Call("createGain")
	s.gain.Get("gain").Set("value", 0)
	s.gain.Call("connect", s.ac.Get("destination"))

	if url, err := loadWorkletModule(ctx, s.ac); err == nil {
		s.blobURL = url
		ctor := js.Global().Get("AudioWorkletNode")
		if ctor.Truthy() {
			opts := map[string]any{
				"numberOfInputs":  1,
				"numberOfOutputs": 1,
				"channelCount":    s.ch,
				"processorOptions": map[string]any{
					"channels": s.ch,
					"chunk":    workletChunk,
				},
			}
			node, err := safeNew(ctor, s.ac, "ggau-input", opts)
			if err == nil {
				s.node = node
				s.port = node.Get("port")
				onMsg := js.FuncOf(func(_ js.Value, args []js.Value) any {
					if len(args) == 0 {
						return nil
					}
					data := args[0].Get("data")
					if !data.Truthy() {
						return nil
					}
					s.onSamples(data)
					return nil
				})
				s.funcs = append(s.funcs, onMsg)
				s.port.Set("onmessage", onMsg)
				s.srcNode.Call("connect", s.node)
				s.node.Call("connect", s.gain)
				return nil
			}
		}
		revokeBlobURL(url)
		s.blobURL = ""
	}
	if !s.ac.Get("createScriptProcessor").Truthy() {
		return fmt.Errorf("webaudio: neither AudioWorklet nor ScriptProcessorNode available: %w", driver.ErrUnsupported)
	}
	procSize := 1024
	node := s.ac.Call("createScriptProcessor", procSize, s.ch, s.ch)
	s.node = node
	s.useProc = true
	if len(s.scratch) < procSize*s.ch {
		s.scratch = make([]float32, procSize*s.ch)
	}
	onProc := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) == 0 {
			return nil
		}
		inBuf := args[0].Get("inputBuffer")
		frames := inBuf.Get("length").Int()
		s.mu.Lock()
		if s.running && !s.closed.Load() {
			need := frames * s.ch
			if len(s.scratch) < need {
				s.scratch = make([]float32, need)
			}
			readAudioBuffer(inBuf, s.scratch[:need], s.ch)
			at := time.Now().Add(-time.Duration(frames) * time.Second / time.Duration(s.rate))
			s.conv.push(s.scratch[:need], at)
		}
		s.mu.Unlock()
		return nil
	})
	s.funcs = append(s.funcs, onProc)
	node.Set("onaudioprocess", onProc)
	s.srcNode.Call("connect", node)
	node.Call("connect", s.gain)
	return nil
}

func (s *inputStream) onSamples(arr js.Value) {
	n := arr.Get("length").Int()
	if n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running || s.closed.Load() {
		return
	}
	if len(s.scratch) < n {
		s.scratch = make([]float32, n)
	}
	if len(s.byteBuf) < n*4 {
		s.byteBuf = make([]byte, n*4)
	}
	jsFloat32ToSlice(arr, s.scratch[:n], s.byteBuf[:n*4])
	frames := n / s.ch
	at := time.Now().Add(-time.Duration(frames) * time.Second / time.Duration(s.rate))
	s.conv.push(s.scratch[:n], at)
}

func (s *inputStream) watchTracks() {
	if !s.ms.Truthy() || !s.ms.Get("getAudioTracks").Truthy() {
		return
	}
	tracks := s.ms.Call("getAudioTracks")
	for i := range tracks.Length() {
		tr := tracks.Index(i)
		onEnded := js.FuncOf(func(js.Value, []js.Value) any {
			s.lose(fmt.Errorf("webaudio: input track ended: %w", driver.ErrDeviceChanged))
			return nil
		})
		s.mu.Lock()
		s.funcs = append(s.funcs, onEnded)
		s.mu.Unlock()
		tr.Set("onended", onEnded)
	}
}

func (s *inputStream) lose(err error) {
	s.lost1.Do(func() {
		s.mu.Lock()
		wasClosed := s.closed.Load()
		s.running = false
		if !s.useProc && s.port.Truthy() {
			s.port.Call("postMessage", "stop")
		}
		cb := s.onLost
		s.mu.Unlock()
		if !wasClosed && cb != nil {
			go cb(err)
		}
	})
}

func (s *inputStream) Start() error {
	s.mu.Lock()
	if s.closed.Load() {
		s.mu.Unlock()
		return driver.ErrClosed
	}
	if s.running {
		s.mu.Unlock()
		return nil
	}
	ac := s.ac
	s.mu.Unlock()

	if err := resumeAudioContext(ac); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return driver.ErrClosed
	}
	if s.running {
		return nil
	}
	s.conv.reset()
	s.running = true
	if !s.useProc && s.port.Truthy() {
		s.port.Call("postMessage", "start")
	}
	return nil
}

func (s *inputStream) Stop() error {
	s.mu.Lock()
	if s.closed.Load() || !s.running {
		s.mu.Unlock()
		return nil
	}
	s.running = false
	if !s.useProc && s.port.Truthy() {
		s.port.Call("postMessage", "stop")
	}
	s.mu.Unlock()
	return nil
}

func (s *inputStream) Close() error {
	s.close1.Do(func() {
		s.mu.Lock()
		s.running = false
		s.closed.Store(true)
		if !s.useProc && s.port.Truthy() {
			s.port.Call("postMessage", "stop")
			s.port.Set("onmessage", js.Null())
		}
		if s.node.Truthy() {
			if s.useProc {
				s.node.Set("onaudioprocess", js.Null())
			}
			safeCallJS(func() { s.node.Call("disconnect") })
		}
		if s.srcNode.Truthy() {
			safeCallJS(func() { s.srcNode.Call("disconnect") })
		}
		if s.gain.Truthy() {
			safeCallJS(func() { s.gain.Call("disconnect") })
		}
		url := s.blobURL
		s.blobURL = ""
		ms := s.ms
		ac := s.ac
		funcs := s.funcs
		s.funcs = nil
		s.mu.Unlock()

		stopMediaStream(ms)
		if url != "" {
			revokeBlobURL(url)
		}
		closeAudioContext(ac)
		for _, fn := range funcs {
			fn.Release()
		}
	})
	return nil
}

func (s *inputStream) Latency() (time.Duration, bool) {
	if s.closed.Load() || !s.ac.Truthy() {
		return 0, false
	}
	return computeLatency(jsFloat(s.ac, "baseLatency"), 0, workletChunk, s.rate)
}

// --- JS interop helpers ---

func mediaDevices() js.Value {
	nav := js.Global().Get("navigator")
	if !nav.Truthy() {
		return js.Undefined()
	}
	return nav.Get("mediaDevices")
}

func audioContextCtor() js.Value {
	if c := js.Global().Get("AudioContext"); c.Truthy() {
		return c
	}
	return js.Global().Get("webkitAudioContext")
}

func newAudioContext() (js.Value, error) {
	ctor := audioContextCtor()
	if !ctor.Truthy() {
		return js.Undefined(), fmt.Errorf("webaudio: AudioContext unavailable: %w", driver.ErrUnsupported)
	}
	opts := map[string]any{
		"sampleRate":  driver.SampleRate,
		"latencyHint": "interactive",
	}
	ac, err := safeNew(ctor, opts)
	if err != nil {
		// Retry without sampleRate option if the browser rejects 48 kHz.
		ac, err = safeNew(ctor)
	}
	return ac, err
}

func closeAudioContext(ac js.Value) {
	if ac.Truthy() && ac.Get("close").Truthy() && ac.Get("state").String() != "closed" {
		safeCallJS(func() { ac.Call("close") })
	}
}

func resumeAudioContext(ac js.Value) error {
	if !ac.Truthy() {
		return driver.ErrClosed
	}
	if ac.Get("state").String() == "running" {
		return nil
	}
	if !ac.Get("resume").Truthy() {
		return fmt.Errorf("webaudio: %w", driver.ErrBlocked)
	}
	_, err := awaitPromiseTimeout(ac.Call("resume"), resumeTimeout)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if ac.Get("state").String() != "running" {
		return fmt.Errorf("webaudio: %w", driver.ErrBlocked)
	}
	return nil
}

func loadWorkletModule(ctx context.Context, ac js.Value) (string, error) {
	aw := ac.Get("audioWorklet")
	blobCtor := js.Global().Get("Blob")
	urlObj := js.Global().Get("URL")
	if !aw.Truthy() || !aw.Get("addModule").Truthy() || !blobCtor.Truthy() || !urlObj.Truthy() || !urlObj.Get("createObjectURL").Truthy() {
		return "", driver.ErrUnsupported
	}
	blob := blobCtor.New([]any{workletJS}, map[string]any{"type": "application/javascript"})
	url := urlObj.Call("createObjectURL", blob).String()
	if _, err := awaitPromise(ctx, aw.Call("addModule", url)); err != nil {
		revokeBlobURL(url)
		return "", err
	}
	return url, nil
}

func revokeBlobURL(url string) {
	urlObj := js.Global().Get("URL")
	if urlObj.Truthy() && urlObj.Get("revokeObjectURL").Truthy() {
		safeCallJS(func() { urlObj.Call("revokeObjectURL", url) })
	}
}

func stopMediaStream(ms js.Value) {
	if !ms.Truthy() || !ms.Get("getTracks").Truthy() {
		return
	}
	safeCallJS(func() {
		tracks := ms.Call("getTracks")
		for i := range tracks.Length() {
			tr := tracks.Index(i)
			tr.Set("onended", js.Null())
			if tr.Get("stop").Truthy() {
				tr.Call("stop")
			}
		}
	})
}

func awaitMediaStream(ctx context.Context, promise js.Value) (js.Value, error) {
	type res struct {
		val js.Value
		err error
	}
	ch := make(chan res, 1)
	var abandoned atomic.Bool
	var resolve, reject js.Func
	resolve = js.FuncOf(func(_ js.Value, args []js.Value) any {
		defer resolve.Release()
		defer reject.Release()
		var v js.Value
		if len(args) > 0 {
			v = args[0]
		}
		if abandoned.Load() {
			stopMediaStream(v)
			return nil
		}
		ch <- res{val: v}
		return nil
	})
	reject = js.FuncOf(func(_ js.Value, args []js.Value) any {
		defer resolve.Release()
		defer reject.Release()
		if abandoned.Load() {
			return nil
		}
		ch <- res{err: jsValueError(args)}
		return nil
	})
	promise.Call("then", resolve, reject)
	select {
	case r := <-ch:
		return r.val, r.err
	case <-ctx.Done():
		abandoned.Store(true)
		return js.Undefined(), ctx.Err()
	}
}

func awaitPromise(ctx context.Context, promise js.Value) (js.Value, error) {
	type res struct {
		val js.Value
		err error
	}
	ch := make(chan res, 1)
	var resolve, reject js.Func
	resolve = js.FuncOf(func(_ js.Value, args []js.Value) any {
		defer resolve.Release()
		defer reject.Release()
		var v js.Value
		if len(args) > 0 {
			v = args[0]
		}
		ch <- res{val: v}
		return nil
	})
	reject = js.FuncOf(func(_ js.Value, args []js.Value) any {
		defer resolve.Release()
		defer reject.Release()
		ch <- res{err: jsValueError(args)}
		return nil
	})
	promise.Call("then", resolve, reject)
	select {
	case r := <-ch:
		return r.val, r.err
	case <-ctx.Done():
		return js.Undefined(), ctx.Err()
	}
}

func awaitPromiseTimeout(promise js.Value, d time.Duration) (js.Value, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return awaitPromise(ctx, promise)
}

func jsValueError(args []js.Value) error {
	if len(args) == 0 || !args[0].Truthy() {
		return errors.New("webaudio: rejected")
	}
	v := args[0]
	if v.Type() == js.TypeString {
		return classifyJSError("", v.String())
	}
	return classifyJSError(jsString(v, "name"), jsString(v, "message"))
}

func jsString(v js.Value, prop string) string {
	if !v.Truthy() {
		return ""
	}
	p := v.Get(prop)
	if p.Type() != js.TypeString {
		return ""
	}
	return p.String()
}

func jsFloat(v js.Value, prop string) float64 {
	if !v.Truthy() {
		return 0
	}
	p := v.Get(prop)
	if p.Type() != js.TypeNumber {
		return 0
	}
	return p.Float()
}

func safeNew(ctor js.Value, args ...any) (v js.Value, err error) {
	defer func() {
		if r := recover(); r != nil {
			if je, ok := r.(js.Error); ok {
				err = classifyJSError(jsString(je.Value, "name"), jsString(je.Value, "message"))
			} else {
				err = fmt.Errorf("webaudio: %v", r)
			}
		}
	}()
	return ctor.New(args...), nil
}

func safeCallJS(fn func()) {
	defer func() { _ = recover() }()
	fn()
}

func float32SliceToJS(src []float32, tmp []byte) js.Value {
	n := len(src)
	u8 := js.Global().Get("Uint8Array").New(n * 4)
	raw := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(src))), n*4)
	_ = tmp
	js.CopyBytesToJS(u8, raw)
	return js.Global().Get("Float32Array").New(u8.Get("buffer"), u8.Get("byteOffset"), n)
}

func jsFloat32ToSlice(arr js.Value, dst []float32, tmp []byte) {
	u8 := js.Global().Get("Uint8Array").New(arr.Get("buffer"), arr.Get("byteOffset"), len(dst)*4)
	js.CopyBytesToGo(tmp, u8)
	for i := range dst {
		v := math.Float32frombits(binary.LittleEndian.Uint32(tmp[4*i:]))
		if v-v != 0 {
			v = 0
		}
		dst[i] = v
	}
}

func writeAudioBuffer(buf js.Value, interleaved []float32, ch int) {
	frames := len(interleaved) / ch
	if ch == 1 {
		c0 := buf.Call("getChannelData", 0)
		for i := range frames {
			c0.SetIndex(i, interleaved[i])
		}
		return
	}
	c0 := buf.Call("getChannelData", 0)
	c1 := buf.Call("getChannelData", 1)
	for i := range frames {
		c0.SetIndex(i, interleaved[2*i])
		c1.SetIndex(i, interleaved[2*i+1])
	}
}

func clearAudioBuffer(buf js.Value, ch int) {
	for c := range ch {
		arr := buf.Call("getChannelData", c)
		if arr.Get("fill").Truthy() {
			arr.Call("fill", 0)
		}
	}
}

func readAudioBuffer(buf js.Value, interleaved []float32, ch int) {
	frames := len(interleaved) / ch
	if ch == 1 {
		c0 := buf.Call("getChannelData", 0)
		for i := range frames {
			v := float32(c0.Index(i).Float())
			if v-v != 0 {
				v = 0
			}
			interleaved[i] = v
		}
		return
	}
	c0 := buf.Call("getChannelData", 0)
	c1 := c0
	if buf.Get("numberOfChannels").Int() > 1 {
		c1 = buf.Call("getChannelData", 1)
	}
	for i := range frames {
		l, r := float32(c0.Index(i).Float()), float32(c1.Index(i).Float())
		if l-l != 0 {
			l = 0
		}
		if r-r != 0 {
			r = 0
		}
		interleaved[2*i], interleaved[2*i+1] = l, r
	}
}
