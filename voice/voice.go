// Package voice carries speech over a network as 20 ms Opus packets. A
// [Sender] is a [ggau.Sink] that encodes a microphone, and a [Receiver] is a
// [ggau.Source] that plays one remote talker, hiding jitter, loss and clock
// differences. The app moves the packets, for example as RTP.
package voice

const (
	sampleRate = 48000
	frameSize  = sampleRate / 50 // 20 ms
	ms         = sampleRate / 1000
)

// Packet is one encoded piece of speech. Its fields map onto an RTP header.
type Packet struct {
	Sequence  uint16 // grows by one per packet and wraps
	Timestamp uint32 // first sample's time at 48 kHz; wraps
	Payload   []byte // one Opus packet
}
