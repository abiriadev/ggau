package linuxaudio

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggau/internal/driver"
	"github.com/jfreymuth/pulse/proto"
)

func (c *pulseConn) sink(index uint32, name string) (*proto.GetSinkInfoReply, error) {
	if len(name) > pulseMaxName {
		return nil, fmt.Errorf("%w: name too long", driver.ErrNoDevice)
	}
	r := new(proto.GetSinkInfoReply)
	if err := c.request(&proto.GetSinkInfo{SinkIndex: index, SinkName: name}, r); err != nil {
		return nil, fmt.Errorf("sink %q: %w", name, err)
	}
	return r, nil
}

func (c *pulseConn) source(index uint32, name string) (*proto.GetSourceInfoReply, error) {
	if len(name) > pulseMaxName {
		return nil, fmt.Errorf("%w: name too long", driver.ErrNoDevice)
	}
	r := new(proto.GetSourceInfoReply)
	if err := c.request(&proto.GetSourceInfo{SourceIndex: index, SourceName: name}, r); err != nil {
		return nil, fmt.Errorf("source %q: %w", name, err)
	}
	return r, nil
}

func (c *pulseConn) sinks() (list proto.GetSinkInfoListReply, err error) {
	err = c.request(&proto.GetSinkInfoList{}, &list)
	return list, err
}

func (c *pulseConn) sources() (list proto.GetSourceInfoListReply, err error) {
	err = c.request(&proto.GetSourceInfoList{}, &list)
	return list, err
}

// isMonitor tells whether a source records what a sink plays.
func isMonitor(s *proto.GetSourceInfoReply) bool { return s.MonitorSourceIndex != proto.Undefined }

// isDummy tells whether a sink is the one servers create when the machine has
// no output.
func isDummy(s *proto.GetSinkInfoReply) bool { return s.SinkName == "auto_null" }

func (c *pulseConn) devices(kind driver.Kind) ([]driver.DeviceInfo, error) {
	var list []driver.DeviceInfo
	add := func(name string, props proto.PropList, isDefault bool) {
		list = append(list, driver.DeviceInfo{
			ID: name, Name: description(name, props), Kind: kind, Default: isDefault,
		})
	}
	if kind == driver.Output {
		sinks, err := c.sinks()
		if err != nil {
			return nil, err
		}
		def, err := c.sink(proto.Undefined, defaultSink)
		for _, s := range sinks {
			if !isDummy(s) {
				add(s.SinkName, s.Properties, err == nil && s.SinkIndex == def.SinkIndex)
			}
		}
		return list, nil
	}
	sources, err := c.sources()
	if err != nil {
		return nil, err
	}
	def, err := c.source(proto.Undefined, defaultSource)
	for _, s := range sources {
		if !isMonitor(s) {
			add(s.SourceName, s.Properties, err == nil && s.SourceIndex == def.SourceIndex)
		}
	}
	return list, nil
}

func description(name string, props proto.PropList) string {
	if d, ok := props["device.description"]; ok {
		if s := strings.ToValidUTF8(d.String(), ""); s != "" {
			return s
		}
	}
	return name
}

// hasMicrophone tells whether any source is not a monitor.
func (c *pulseConn) hasMicrophone() (bool, error) {
	sources, err := c.sources()
	for _, s := range sources {
		if !isMonitor(s) {
			return true, err
		}
	}
	return false, err
}

// echoPair is the virtual sink and source of one echo canceller.
type echoPair struct {
	sink, source           string
	sinkIndex, sourceIndex uint32
	// sinkMaster and sourceMaster are the real devices behind it. PipeWire's
	// follow the default devices unless configured; then they are empty.
	sinkMaster, sourceMaster string

	group string // PipeWire's link group
}

// defaults are the server's default devices. Where there is none, or it was not
// asked for, the name is empty and the index proto.Undefined.
type defaults struct {
	sink, source           string
	sinkIndex, sourceIndex uint32
	monitor                bool // the source is one
}

// or fills in what is missing, as it is for a moment while a default changes.
func (d defaults) or(old defaults) defaults {
	if d.sink == "" {
		d.sink, d.sinkIndex = old.sink, old.sinkIndex
	}
	if d.source == "" {
		d.source, d.sourceIndex, d.monitor = old.source, old.sourceIndex, old.monitor
	}
	return d
}

func (c *pulseConn) defaults(sink, source bool) (defaults, error) {
	d := defaults{sinkIndex: proto.Undefined, sourceIndex: proto.Undefined}
	if sink {
		r, err := c.sink(proto.Undefined, defaultSink)
		if err == nil {
			d.sink, d.sinkIndex = r.SinkName, r.SinkIndex
		} else if !errors.Is(err, driver.ErrNoDevice) {
			return d, err
		}
	}
	if source {
		r, err := c.source(proto.Undefined, defaultSource)
		if err == nil {
			d.source, d.sourceIndex, d.monitor = r.SourceName, r.SourceIndex, isMonitor(r)
		} else if !errors.Is(err, driver.ErrNoDevice) {
			return d, err
		}
	}
	return d, nil
}

// findEchoPairs matches the sinks and sources of echo cancellers. PulseAudio's
// module-echo-cancel names itself as the driver and owns both sides. PipeWire
// puts both nodes in one link group named after the module.
func findEchoPairs(sinks []*proto.GetSinkInfoReply, sources []*proto.GetSourceInfoReply, modules []*proto.GetModuleInfoReply) []echoPair {
	null := make(map[uint32]bool) // pass-through cancellers, for debugging
	for _, m := range modules {
		if strings.Contains(m.ModuleArgs, "aec_method=null") {
			null[m.ModuleIndex] = true
		}
	}
	key := func(driverName string, module uint32, props proto.PropList) string {
		if null[module] {
			return ""
		}
		if strings.Contains(driverName, "module-echo-cancel") && module != proto.Undefined {
			return fmt.Sprint(module)
		}
		if g := linkGroup(props); strings.HasPrefix(g, "echo-cancel") {
			return g
		}
		return ""
	}
	master := func(props proto.PropList) string { return property(props, "device.master_device") }
	bySink := make(map[string]*proto.GetSinkInfoReply)
	for _, s := range sinks {
		if k := key(s.Driver, s.ModuleIndex, s.Properties); k != "" {
			bySink[k] = s
		}
	}
	var pairs []echoPair
	for _, s := range sources {
		k := key(s.Driver, s.ModuleIndex, s.Properties)
		if o := bySink[k]; k != "" && o != nil && !isMonitor(s) {
			pairs = append(pairs, echoPair{
				sink: o.SinkName, source: s.SourceName,
				sinkIndex: o.SinkIndex, sourceIndex: s.SourceIndex,
				sinkMaster: master(o.Properties), sourceMaster: master(s.Properties),
				group: linkGroup(s.Properties),
			})
		}
	}
	return pairs
}

func (c *pulseConn) echoPairs() ([]echoPair, error) {
	sinks, err := c.sinks()
	if err != nil {
		return nil, err
	}
	sources, err := c.sources()
	if err != nil {
		return nil, err
	}
	modules, err := c.modules()
	if err != nil {
		return nil, err
	}
	pairs := findEchoPairs(sinks, sources, modules)
	if !slices.ContainsFunc(pairs, func(p echoPair) bool { return p.group != "" }) {
		return pairs, nil
	}
	var inputs proto.GetSinkInputInfoListReply
	if err := c.request(&proto.GetSinkInputInfoList{}, &inputs); err != nil {
		return nil, err
	}
	var outputs proto.GetSourceOutputInfoListReply
	if err := c.request(&proto.GetSourceOutputInfoList{}, &outputs); err != nil {
		return nil, err
	}
	findMasters(pairs, sinks, sources, inputs, outputs)
	return pairs, nil
}

// findMasters fills in the masters of PipeWire's cancellers: the targets that
// their own streams are configured with, as far as those exist.
func findMasters(pairs []echoPair, sinks []*proto.GetSinkInfoReply, sources []*proto.GetSourceInfoReply,
	inputs []*proto.GetSinkInputInfoReply, outputs []*proto.GetSourceOutputInfoReply) {
	set := func(props proto.PropList, exists func(name string) bool, master func(*echoPair) *string) {
		group, target := linkGroup(props), property(props, "target.object")
		for i := range pairs {
			if group != "" && pairs[i].group == group && exists(target) {
				*master(&pairs[i]) = target
			}
		}
	}
	isSink := func(name string) bool {
		return slices.ContainsFunc(sinks, func(s *proto.GetSinkInfoReply) bool { return s.SinkName == name })
	}
	isSource := func(name string) bool {
		return slices.ContainsFunc(sources, func(s *proto.GetSourceInfoReply) bool { return s.SourceName == name })
	}
	for _, i := range inputs {
		set(i.Properties, isSink, func(p *echoPair) *string { return &p.sinkMaster })
	}
	for _, o := range outputs {
		set(o.Properties, isSource, func(p *echoPair) *string { return &p.sourceMaster })
	}
}

func property(props proto.PropList, name string) string {
	if p, ok := props[name]; ok {
		return p.String()
	}
	return ""
}

func linkGroup(props proto.PropList) string { return property(props, "node.link-group") }

func (c *pulseConn) modules() (list proto.GetModuleInfoListReply, err error) {
	err = c.request(&proto.GetModuleInfoList{}, &list)
	return list, err
}

// choosePair picks the pair to use for the requested devices. An empty name
// stands for the default device, so a canceller known to be in front of another
// one does not fit. Among several it prefers those known to fit, then now.
func choosePair(pairs []echoPair, now echoPair, sink, source string, def defaults) (echoPair, bool) {
	fit := func(want, def, name, master string) (score int, ok bool) {
		switch {
		case want != "":
			return 0, want == name
		case def == "" || master == "" && def != name:
			return 0, true
		}
		return 2, def == name || def == master
	}
	var best echoPair
	score := -1
	for _, p := range pairs {
		a, ok := fit(sink, def.sink, p.sink, p.sinkMaster)
		b, ok2 := fit(source, def.source, p.source, p.sourceMaster)
		if !ok || !ok2 {
			continue
		}
		n := a + b
		if p.same(now) {
			n++
		}
		if n > score {
			best, score = p, n
		}
	}
	return best, score >= 0
}

func (p echoPair) same(q echoPair) bool { return p.sink == q.sink && p.source == q.source }

// pulseWatch reports device changes, across server restarts.
type pulseWatch struct {
	b  *backend
	fn func()
}

func (w *pulseWatch) connect(ctx context.Context) (*pulseConn, error) {
	c, err := w.b.connect(ctx, func(msg any) {
		if e, ok := msg.(*proto.SubscribeEvent); ok && deviceEvent(e.Event) && ctx.Err() == nil {
			w.fn()
		}
	})
	if err != nil {
		return nil, err
	}
	mask := proto.SubscriptionMaskSink | proto.SubscriptionMaskSource | proto.SubscriptionMaskServer
	if err := c.request(&proto.Subscribe{Mask: mask}, nil); err != nil {
		c.fail(err)
		return nil, err
	}
	return c, nil
}

// deviceEvent leaves out changes within a device, which are mostly its volume.
func deviceEvent(e proto.SubscriptionEventType) bool {
	return e.GetFacility() == proto.EventServer || e.GetType() != proto.EventChange
}

func (w *pulseWatch) run(ctx context.Context, c *pulseConn) {
	for {
		select {
		case <-ctx.Done():
			c.fail(driver.ErrClosed)
			return
		case <-c.done:
		}
		w.fn()
		for wait := 100 * time.Millisecond; ; wait = min(2*wait, 2*time.Second) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			var err error
			if c, err = w.connect(ctx); err == nil {
				break
			}
		}
		w.fn()
	}
}
