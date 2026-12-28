package wasapi

import (
	"encoding/binary"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"unsafe"
)

const word = unsafe.Sizeof(uintptr(0))

// The offsets are those of the C structs, which are the same on 32-bit and
// 64-bit Windows unless a pointer is involved.
func TestStructLayout(t *testing.T) {
	var (
		w waveFormat
		p clientProperties
		e audioEffect
		k propertyKey
		v propVariant
	)
	for _, c := range []struct {
		name      string
		got, want uintptr
	}{
		{"GUID", unsafe.Sizeof(guid{}), 16},
		{"GUID.Data4", unsafe.Offsetof(guid{}.Data4), 8},
		{"WAVEFORMATEXTENSIBLE", unsafe.Sizeof(w), 40},
		{"nChannels", unsafe.Offsetof(w.channels), 2},
		{"nSamplesPerSec", unsafe.Offsetof(w.samplesPerSec), 4},
		{"nAvgBytesPerSec", unsafe.Offsetof(w.avgBytesPerSec), 8},
		{"nBlockAlign", unsafe.Offsetof(w.blockAlign), 12},
		{"wBitsPerSample", unsafe.Offsetof(w.bitsPerSample), 14},
		{"cbSize", unsafe.Offsetof(w.size), 16},
		{"wValidBitsPerSample", unsafe.Offsetof(w.validBits), 18},
		{"dwChannelMask", unsafe.Offsetof(w.channelMask), 20},
		{"SubFormat", unsafe.Offsetof(w.subFormat), 24},
		{"AudioClientProperties", unsafe.Sizeof(p), 16},
		{"cbSize of AudioClientProperties", unsafe.Offsetof(p.size), 0},
		{"bIsOffload", unsafe.Offsetof(p.offload), 4},
		{"eCategory", unsafe.Offsetof(p.category), 8},
		{"Options", unsafe.Offsetof(p.options), 12},
		{"AUDIO_EFFECT", unsafe.Sizeof(e), 24},
		{"canSetState", unsafe.Offsetof(e.canSetState), 16},
		{"state", unsafe.Offsetof(e.state), 20},
		{"PROPERTYKEY", unsafe.Sizeof(k), 20},
		{"pid", unsafe.Offsetof(k.pid), 16},
		{"PROPVARIANT", unsafe.Sizeof(v), 8 + 2*word},
		{"vt", unsafe.Offsetof(v.vt), 0},
		{"wReserved1", unsafe.Offsetof(v.reserved), 2},
		{"PROPVARIANT value", unsafe.Offsetof(v.value), 8},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
}

// Slots are counted from the interface definitions, IUnknown taking 0 to 2.
func TestVtableSlots(t *testing.T) {
	var (
		en enumeratorVtbl
		co collectionVtbl
		de deviceVtbl
		ps propertyStoreVtbl
		cl clientVtbl
		re renderVtbl
		ca captureVtbl
		ck clockVtbl
		ef effectsVtbl
		ec echoControlVtbl
		no notifyVtbl
		ch effectsChangedVtbl
	)
	for _, c := range []struct {
		name string
		off  uintptr
		slot uintptr
	}{
		{"QueryInterface", unsafe.Offsetof(en.QueryInterface), 0},
		{"AddRef", unsafe.Offsetof(en.AddRef), 1},
		{"Release", unsafe.Offsetof(en.Release), 2},
		{"EnumAudioEndpoints", unsafe.Offsetof(en.EnumAudioEndpoints), 3},
		{"GetDefaultAudioEndpoint", unsafe.Offsetof(en.GetDefaultAudioEndpoint), 4},
		{"GetDevice", unsafe.Offsetof(en.GetDevice), 5},
		{"RegisterEndpointNotificationCallback", unsafe.Offsetof(en.RegisterEndpointNotificationCallback), 6},
		{"UnregisterEndpointNotificationCallback", unsafe.Offsetof(en.UnregisterEndpointNotificationCallback), 7},
		{"IMMDeviceCollection::GetCount", unsafe.Offsetof(co.GetCount), 3},
		{"IMMDeviceCollection::Item", unsafe.Offsetof(co.Item), 4},
		{"Activate", unsafe.Offsetof(de.Activate), 3},
		{"OpenPropertyStore", unsafe.Offsetof(de.OpenPropertyStore), 4},
		{"GetId", unsafe.Offsetof(de.GetId), 5},
		{"GetState", unsafe.Offsetof(de.GetState), 6},
		{"IPropertyStore::GetValue", unsafe.Offsetof(ps.GetValue), 5},
		{"Initialize", unsafe.Offsetof(cl.Initialize), 3},
		{"GetBufferSize", unsafe.Offsetof(cl.GetBufferSize), 4},
		{"GetStreamLatency", unsafe.Offsetof(cl.GetStreamLatency), 5},
		{"GetCurrentPadding", unsafe.Offsetof(cl.GetCurrentPadding), 6},
		{"GetDevicePeriod", unsafe.Offsetof(cl.GetDevicePeriod), 9},
		{"Start", unsafe.Offsetof(cl.Start), 10},
		{"Stop", unsafe.Offsetof(cl.Stop), 11},
		{"Reset", unsafe.Offsetof(cl.Reset), 12},
		{"SetEventHandle", unsafe.Offsetof(cl.SetEventHandle), 13},
		{"GetService", unsafe.Offsetof(cl.GetService), 14},
		{"SetClientProperties", unsafe.Offsetof(cl.SetClientProperties), 16},
		{"IAudioRenderClient::GetBuffer", unsafe.Offsetof(re.GetBuffer), 3},
		{"IAudioRenderClient::ReleaseBuffer", unsafe.Offsetof(re.ReleaseBuffer), 4},
		{"IAudioCaptureClient::GetBuffer", unsafe.Offsetof(ca.GetBuffer), 3},
		{"IAudioCaptureClient::ReleaseBuffer", unsafe.Offsetof(ca.ReleaseBuffer), 4},
		{"GetFrequency", unsafe.Offsetof(ck.GetFrequency), 3},
		{"GetPosition", unsafe.Offsetof(ck.GetPosition), 4},
		{"RegisterAudioEffectsChangedNotificationCallback", unsafe.Offsetof(ef.RegisterChanged), 3},
		{"UnregisterAudioEffectsChangedNotificationCallback", unsafe.Offsetof(ef.UnregisterChanged), 4},
		{"GetAudioEffects", unsafe.Offsetof(ef.GetAudioEffects), 5},
		{"SetAudioEffectState", unsafe.Offsetof(ef.SetAudioEffectState), 6},
		{"SetEchoCancellationRenderEndpoint", unsafe.Offsetof(ec.SetEchoCancellationRenderEndpoint), 3},
		{"OnDeviceStateChanged", unsafe.Offsetof(no.OnDeviceStateChanged), 3},
		{"OnDeviceAdded", unsafe.Offsetof(no.OnDeviceAdded), 4},
		{"OnDeviceRemoved", unsafe.Offsetof(no.OnDeviceRemoved), 5},
		{"OnDefaultDeviceChanged", unsafe.Offsetof(no.OnDefaultDeviceChanged), 6},
		{"OnPropertyValueChanged", unsafe.Offsetof(no.OnPropertyValueChanged), 7},
		{"OnAudioEffectsChanged", unsafe.Offsetof(ch.OnAudioEffectsChanged), 3},
	} {
		if c.off != c.slot*word {
			t.Errorf("%s is in slot %d, want %d", c.name, c.off/word, c.slot)
		}
	}
	// The OS calls into these two, so every slot must be there.
	if n := unsafe.Sizeof(no) / word; n != 8 {
		t.Errorf("IMMNotificationClient has %d slots, want 8", n)
	}
	if n := unsafe.Sizeof(ch) / word; n != 4 {
		t.Errorf("IAudioEffectsChangedNotificationClient has %d slots, want 4", n)
	}
}

func (g guid) String() string {
	return fmt.Sprintf("%08x-%04x-%04x-%x-%x", g.Data1, g.Data2, g.Data3, g.Data4[:2], g.Data4[2:])
}

// The strings are copied from windows-rs 0.61.0, not derived from the values.
func TestGUIDs(t *testing.T) {
	for _, c := range []struct {
		got  guid
		want string
	}{
		{iidIUnknown, "00000000-0000-0000-c000-000000000046"},
		{iidIAudioClient2, "726778cd-f60a-4eda-82de-e47610cd78aa"},
		{iidIAudioRenderClient, "f294acfc-3146-4483-a7bf-addca7c260e2"},
		{iidIAudioCaptureClient, "c8adbd64-e71e-48a0-a4de-185c395cd317"},
		{iidIAudioClock, "cd63314f-3fba-4a1b-812c-ef96358728e7"},
		{iidIAudioEffectsManager, "4460b3ae-4b44-4527-8676-7548a8acd260"},
		{iidIEchoControl, "f4ae25b5-aaa3-437d-b6b3-dbbe2d0e9549"},
		{iidIMMDeviceEnumerator, "a95664d2-9614-4f35-a746-de8db63617e6"},
		{clsidMMDeviceEnumerator, "bcde0395-e52f-467c-8e3d-c4579291692e"},
		{iidIMMNotificationClient, "7991eec9-7e89-4d85-8390-6c703cec60c0"},
		{iidIEffectsChangedClient, "a5ded44f-3c5d-4b2b-bd1e-5dc1ee20bbf6"},
		{effectEchoCancellation, "6f64adbe-8211-11e2-8c70-2c27d7f001fa"},
		{subtypeFloat, "00000003-0000-0010-8000-00aa00389b71"},
		{pkeyFriendlyName.fmtid, "a45c254e-df1c-4efd-8020-67d146a850e0"},
	} {
		if c.got.String() != c.want {
			t.Errorf("GUID = %s, want %s", c.got, c.want)
		}
	}
}

func TestFloatFormat(t *testing.T) {
	stereo := floatFormat(48000, 2)
	want := waveFormat{
		formatTag: 0xfffe, channels: 2, samplesPerSec: 48000, avgBytesPerSec: 384000,
		blockAlign: 8, bitsPerSample: 32, size: 22, validBits: 32, channelMask: 3, subFormat: subtypeFloat,
	}
	if stereo != want {
		t.Errorf("stereo = %+v, want %+v", stereo, want)
	}
	mono := floatFormat(48000, 1)
	if mono.channelMask != 4 || mono.blockAlign != 4 || mono.avgBytesPerSec != 192000 {
		t.Errorf("mono = %+v", mono)
	}
}

func TestByValueArguments(t *testing.T) {
	g := effectEchoCancellation
	raw := make([]byte, 16)
	if _, err := binary.Encode(raw, binary.LittleEndian, g); err != nil {
		t.Fatal(err)
	}
	le := binary.LittleEndian
	if got := guidArgs("amd64", &g); !slices.Equal(got, []uintptr{uintptr(unsafe.Pointer(&g))}) {
		t.Errorf("amd64 = %#x", got)
	}
	if got, want := guidArgs("arm64", &g), []uintptr{uintptr(le.Uint64(raw)), uintptr(le.Uint64(raw[8:]))}; !slices.Equal(got, want) {
		t.Errorf("arm64 = %#x, want %#x", got, want)
	}
	if got, want := guidArgs("386", &g), []uintptr{
		uintptr(le.Uint32(raw)), uintptr(le.Uint32(raw[4:])), uintptr(le.Uint32(raw[8:])), uintptr(le.Uint32(raw[12:])),
	}; !slices.Equal(got, want) {
		t.Errorf("386 = %#x, want %#x", got, want)
	}

	const v = 0x1_0000_0002
	if got := int64Args(4, v); !slices.Equal(got, []uintptr{2, 1}) {
		t.Errorf("32-bit int64 = %#x", got)
	}
	if word == 8 {
		n := int64(v)
		if got := int64Args(8, v); !slices.Equal(got, []uintptr{uintptr(n)}) {
			t.Errorf("64-bit int64 = %#x", got)
		}
	}
}

// Constants that only the windows files use, checked against the headers.
func TestConstants(t *testing.T) {
	got := []uint32{
		streamAutoConvertPCM, streamEventCallback, streamNoPersist, streamDefaultQuality, streamLoopback,
		optionNone, optionRaw, categoryOther, categoryCommunications, clsctxAll,
		flowRender, flowCapture, roleConsole, roleCommunications, deviceStateActive, stgmRead, vtLPWSTR,
		effectOff, effectOn, bufferSilent, uint32(sBufferEmpty),
	}
	want := []uint32{
		2147483648, 262144, 524288, 134217728, 131072,
		0, 1, 0, 3, 0x17,
		0, 1, 0, 2, 1, 0, 31,
		0, 1, 2, 0x8890001,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %d\nwant %d", got, want)
	}
}
