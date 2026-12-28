package wasapi

import "unsafe"

// The GUIDs, vtable orders and structs below that oto does not have are from
// the win32 metadata as published in windows-rs 0.61.0 (Windows.Win32.Media.
// Audio, .Media.KernelStreaming, .UI.Shell.PropertiesSystem,
// .System.Com.StructuredStorage and .Devices.FunctionDiscovery); each is marked
// "metadata". The vtable orders of IAudioClock, IAudioCaptureClient,
// IMMDeviceCollection, IMMDeviceEnumerator and IMMNotificationClient were also
// compared with mingw-w64's audioclient.idl and mmdeviceapi.idl.

type guid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	iidIUnknown             = guid{0x00000000, 0x0000, 0x0000, [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidIAudioClient2        = guid{0x726778cd, 0xf60a, 0x4eda, [8]byte{0x82, 0xde, 0xe4, 0x76, 0x10, 0xcd, 0x78, 0xaa}}
	iidIAudioRenderClient   = guid{0xf294acfc, 0x3146, 0x4483, [8]byte{0xa7, 0xbf, 0xad, 0xdc, 0xa7, 0xc2, 0x60, 0xe2}}
	iidIMMDeviceEnumerator  = guid{0xa95664d2, 0x9614, 0x4f35, [8]byte{0xa7, 0x46, 0xde, 0x8d, 0xb6, 0x36, 0x17, 0xe6}}
	clsidMMDeviceEnumerator = guid{0xbcde0395, 0xe52f, 0x467c, [8]byte{0x8e, 0x3d, 0xc4, 0x57, 0x92, 0x91, 0x69, 0x2e}}

	// Metadata.
	iidIAudioCaptureClient   = guid{0xc8adbd64, 0xe71e, 0x48a0, [8]byte{0xa4, 0xde, 0x18, 0x5c, 0x39, 0x5c, 0xd3, 0x17}}
	iidIAudioClock           = guid{0xcd63314f, 0x3fba, 0x4a1b, [8]byte{0x81, 0x2c, 0xef, 0x96, 0x35, 0x87, 0x28, 0xe7}}
	iidIAudioEffectsManager  = guid{0x4460b3ae, 0x4b44, 0x4527, [8]byte{0x86, 0x76, 0x75, 0x48, 0xa8, 0xac, 0xd2, 0x60}}
	iidIEchoControl          = guid{0xf4ae25b5, 0xaaa3, 0x437d, [8]byte{0xb6, 0xb3, 0xdb, 0xbe, 0x2d, 0x0e, 0x95, 0x49}} // IAcousticEchoCancellationControl
	iidIMMNotificationClient = guid{0x7991eec9, 0x7e89, 0x4d85, [8]byte{0x83, 0x90, 0x6c, 0x70, 0x3c, 0xec, 0x60, 0xc0}}
	iidIEffectsChangedClient = guid{0xa5ded44f, 0x3c5d, 0x4b2b, [8]byte{0xbd, 0x1e, 0x5d, 0xc1, 0xee, 0x20, 0xbb, 0xf6}} // IAudioEffectsChangedNotificationClient

	// AUDIO_EFFECT_TYPE_ACOUSTIC_ECHO_CANCELLATION: metadata, and
	// learn.microsoft.com "Audio Signal Processing Modes" (ksmedia.h).
	effectEchoCancellation = guid{0x6f64adbe, 0x8211, 0x11e2, [8]byte{0x8c, 0x70, 0x2c, 0x27, 0xd7, 0xf0, 0x01, 0xfa}}

	subtypeFloat = guid{0x00000003, 0x0000, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71}}

	// PKEY_Device_FriendlyName: metadata.
	pkeyFriendlyName = propertyKey{guid{0xa45c254e, 0xdf1c, 0x4efd, [8]byte{0x80, 0x20, 0x67, 0xd1, 0x46, 0xa8, 0x50, 0xe0}}, 14}
)

const (
	streamAutoConvertPCM = 0x80000000
	streamEventCallback  = 0x00040000
	streamNoPersist      = 0x00080000
	streamDefaultQuality = 0x08000000 // AUDCLNT_STREAMFLAGS_SRC_DEFAULT_QUALITY
	streamLoopback       = 0x00020000 // metadata

	optionNone = 0 // AUDCLNT_STREAMOPTIONS_NONE
	optionRaw  = 1 // AUDCLNT_STREAMOPTIONS_RAW

	categoryOther          = 0 // AudioCategory_Other
	categoryCommunications = 3 // AudioCategory_Communications

	// _AUDCLNT_BUFFERFLAGS, metadata.
	bufferDiscontinuity  = 1
	bufferSilent         = 2
	bufferTimestampError = 4

	effectOff = 0 // AUDIO_EFFECT_STATE_OFF, metadata
	effectOn  = 1

	clsctxAll = 0x17

	flowRender         = 0
	flowCapture        = 1 // metadata
	roleConsole        = 0
	roleCommunications = 2 // metadata

	deviceStateActive = 1  // metadata
	stgmRead          = 0  // objbase.h
	vtLPWSTR          = 31 // metadata

	formatExtensible    = 0xfffe
	speakerFrontLeft    = 0x1
	speakerFrontRight   = 0x2
	speakerFrontCenter  = 0x4
	formatExtensionSize = 22 // sizeof(WAVEFORMATEXTENSIBLE) - sizeof(WAVEFORMATEX)
)

// waveFormat is WAVEFORMATEXTENSIBLE. mmreg.h packs it to one byte, which
// changes nothing: every field is aligned anyway.
type waveFormat struct {
	formatTag      uint16
	channels       uint16
	samplesPerSec  uint32
	avgBytesPerSec uint32
	blockAlign     uint16
	bitsPerSample  uint16
	size           uint16
	validBits      uint16
	channelMask    uint32
	subFormat      guid
}

// floatFormat describes interleaved float32 at rate.
func floatFormat(rate, channels int) waveFormat {
	mask := uint32(speakerFrontCenter)
	if channels == 2 {
		mask = speakerFrontLeft | speakerFrontRight
	}
	return waveFormat{
		formatTag:      formatExtensible,
		channels:       uint16(channels),
		samplesPerSec:  uint32(rate),
		avgBytesPerSec: uint32(rate * channels * 4),
		blockAlign:     uint16(channels * 4),
		bitsPerSample:  32,
		size:           formatExtensionSize,
		validBits:      32,
		channelMask:    mask,
		subFormat:      subtypeFloat,
	}
}

// clientProperties is AudioClientProperties.
type clientProperties struct {
	size     uint32
	offload  int32
	category int32
	options  int32
}

// audioEffect is AUDIO_EFFECT: metadata.
type audioEffect struct {
	id          guid
	canSetState int32
	state       int32
}

// propertyKey is PROPERTYKEY: metadata.
type propertyKey struct {
	fmtid guid
	pid   uint32
}

// propVariant is PROPVARIANT: metadata. Its largest union members are a count
// and a pointer (CAUB) and, on 32-bit systems, an int64, so two words fit both.
type propVariant struct {
	vt       uint16
	reserved [3]uint16
	value    [2]uintptr
}

type unknownVtbl struct {
	QueryInterface uintptr
	AddRef         uintptr
	Release        uintptr
}

type enumeratorVtbl struct {
	unknownVtbl
	EnumAudioEndpoints                     uintptr
	GetDefaultAudioEndpoint                uintptr
	GetDevice                              uintptr
	RegisterEndpointNotificationCallback   uintptr
	UnregisterEndpointNotificationCallback uintptr
}

// collectionVtbl is IMMDeviceCollection: metadata.
type collectionVtbl struct {
	unknownVtbl
	GetCount uintptr
	Item     uintptr
}

type deviceVtbl struct {
	unknownVtbl
	Activate          uintptr
	OpenPropertyStore uintptr
	GetId             uintptr
	GetState          uintptr
}

// propertyStoreVtbl is IPropertyStore: metadata.
type propertyStoreVtbl struct {
	unknownVtbl
	GetCount uintptr
	GetAt    uintptr
	GetValue uintptr
	SetValue uintptr
	Commit   uintptr
}

type clientVtbl struct {
	unknownVtbl
	Initialize        uintptr
	GetBufferSize     uintptr
	GetStreamLatency  uintptr
	GetCurrentPadding uintptr
	IsFormatSupported uintptr
	GetMixFormat      uintptr
	GetDevicePeriod   uintptr
	Start             uintptr
	Stop              uintptr
	Reset             uintptr
	SetEventHandle    uintptr
	GetService        uintptr
	// IAudioClient2
	IsOffloadCapable    uintptr
	SetClientProperties uintptr
	GetBufferSizeLimits uintptr
}

type renderVtbl struct {
	unknownVtbl
	GetBuffer     uintptr
	ReleaseBuffer uintptr
}

// captureVtbl is IAudioCaptureClient: metadata.
type captureVtbl struct {
	unknownVtbl
	GetBuffer         uintptr
	ReleaseBuffer     uintptr
	GetNextPacketSize uintptr
}

// clockVtbl is IAudioClock: metadata.
type clockVtbl struct {
	unknownVtbl
	GetFrequency       uintptr
	GetPosition        uintptr
	GetCharacteristics uintptr
}

// effectsVtbl is IAudioEffectsManager: metadata.
type effectsVtbl struct {
	unknownVtbl
	RegisterChanged     uintptr
	UnregisterChanged   uintptr
	GetAudioEffects     uintptr
	SetAudioEffectState uintptr
}

// echoControlVtbl is IAcousticEchoCancellationControl: metadata.
type echoControlVtbl struct {
	unknownVtbl
	SetEchoCancellationRenderEndpoint uintptr
}

// notifyVtbl is IMMNotificationClient: metadata. ggau implements it.
type notifyVtbl struct {
	unknownVtbl
	OnDeviceStateChanged   uintptr
	OnDeviceAdded          uintptr
	OnDeviceRemoved        uintptr
	OnDefaultDeviceChanged uintptr
	OnPropertyValueChanged uintptr
}

// effectsChangedVtbl is IAudioEffectsChangedNotificationClient: metadata. ggau
// implements it.
type effectsChangedVtbl struct {
	unknownVtbl
	OnAudioEffectsChanged uintptr
}

// guidArgs returns the arguments that pass g by value. On amd64 that is a
// pointer to a copy; arm64 takes a struct of up to 16 bytes in two registers
// and 386 on the stack (learn.microsoft.com, "x64 calling convention" and
// "Overview of ARM64 ABI conventions"). g must stay alive during the call and
// be in memory that does not move.
func guidArgs(arch string, g *guid) []uintptr {
	switch arch {
	case "amd64":
		return []uintptr{uintptr(unsafe.Pointer(g))}
	case "arm64":
		w := (*[2]uint64)(unsafe.Pointer(&struct {
			_ [0]uint64
			g guid
		}{g: *g}))
		return []uintptr{uintptr(w[0]), uintptr(w[1])}
	default:
		w := (*[4]uint32)(unsafe.Pointer(g))
		return []uintptr{uintptr(w[0]), uintptr(w[1]), uintptr(w[2]), uintptr(w[3])}
	}
}

// int64Args returns the arguments that pass each v by value: one word each on
// 64-bit systems, the low and then the high half on 32-bit ones.
func int64Args(wordSize uintptr, v int64) []uintptr {
	if wordSize == 8 {
		return []uintptr{uintptr(v)}
	}
	return []uintptr{uintptr(uint32(v)), uintptr(uint32(v >> 32))}
}
