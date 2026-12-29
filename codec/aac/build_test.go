package aac_test

import (
	"encoding/binary"
	"slices"
	"testing"
)

// bitWriter writes numbers of some bits.
type bitWriter struct {
	b []byte
	n int
}

func (w *bitWriter) put(v uint32, bits int) {
	for i := bits - 1; i >= 0; i-- {
		if w.n%8 == 0 {
			w.b = append(w.b, 0)
		}
		w.b[w.n/8] |= byte(v>>i&1) << (7 - w.n%8)
		w.n++
	}
}

// quiet is a silent mono unit. With sbr it says that it is of HE-AAC, and is
// damaged after that.
func quiet(sbr bool) []byte {
	var w bitWriter
	w.put(0, 3+4)   // a single channel
	w.put(100, 8)   // gain
	w.put(0, 1+2+1) // one long window
	w.put(0, 6+1)   // with nothing in it
	w.put(0, 3)     // no tools
	if sbr {
		w.put(6, 3) // fill
		w.put(1, 4) // of one byte
		w.put(13, 4)
		w.put(15, 4)
	}
	w.put(7, 3) // end
	return w.b
}

// adtsFrame makes a frame of one or more units. rate is AAC's number for it.
func adtsFrame(rate, channels int, units ...[]byte) []byte {
	body := slices.Concat(units...)
	var w bitWriter
	w.put(0xfff1, 16)
	w.put(1, 2) // AAC-LC
	w.put(uint32(rate), 4)
	w.put(0, 1)
	w.put(uint32(channels), 3)
	w.put(0, 4)
	w.put(uint32(7+len(body)), 13)
	w.put(0x7ff, 11)
	w.put(uint32(len(units)-1), 2)
	return append(w.b, body...)
}

// units are what is in the frames of an ADTS stream.
func units(data []byte) (out [][]byte) {
	for _, f := range frames(data) {
		out = append(out, f[7:])
	}
	return out
}

func u16(v uint16) []byte { return binary.BigEndian.AppendUint16(nil, v) }
func u64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

// film describes an MP4 file to be made.
type film struct {
	config  []byte // AudioSpecificConfig
	rate    uint32
	unit    uint32 // the length of a unit
	units   [][]byte
	wide    bool   // co64 in place of stco
	version uint16 // of QuickTime's sample description
	entries [][]byte
	entry   uint32 // which of the descriptions, 1 if 0
	stsz    []byte // in place of the right ones
	stco    []byte
	stsc    []byte
	elst    []byte
	other   []byte // a track in front
	mvex    bool
	front   bool   // the index is before the audio
	tag     string // iTunSMPB
}

func (f film) entryBox() []byte {
	desc := func(tag byte, parts ...[]byte) []byte {
		b := slices.Concat(parts...)
		return append([]byte{tag, byte(len(b))}, b...)
	}
	esds := box("esds", u32(0), desc(3, u16(1), []byte{0},
		desc(4, []byte{0x40, 0x15}, make([]byte, 11), desc(5, f.config))))
	extra := []byte(nil)
	switch f.version {
	case 1:
		extra = make([]byte, 16)
		esds = box("wave", box("frma", []byte("mp4a")), esds)
	case 2:
		extra = make([]byte, 36)
	}
	return box("mp4a", make([]byte, 6), u16(1), u16(f.version), make([]byte, 6), u16(2), u16(16), u32(0), u32(f.rate<<16), extra, esds)
}

func (f film) bytes() []byte {
	head := box("ftyp", []byte("M4A "), u32(0))
	audio := slices.Concat(f.units...)
	at := uint32(len(head) + 8)
	sizes := slices.Concat(u32(0), u32(0), u32(uint32(len(f.units))))
	for _, u := range f.units {
		sizes = append(sizes, u32(uint32(len(u)))...)
	}
	or := func(given, usual []byte) []byte {
		if given != nil {
			return given
		}
		return usual
	}
	chunks := box("stco", or(f.stco, slices.Concat(u32(0), u32(1), u32(at))))
	if f.wide {
		chunks = box("co64", u32(0), u32(1), u64(uint64(at)))
	}
	entries := f.entries
	if entries == nil {
		entries = [][]byte{f.entryBox()}
	}
	n := uint32(len(f.units))
	stbl := box("stbl",
		box("stsd", u32(0), u32(uint32(len(entries))), slices.Concat(entries...)),
		box("stts", u32(0), u32(1), u32(n), u32(f.unit)),
		box("stsc", or(f.stsc, slices.Concat(u32(0), u32(1), u32(1), u32(n), u32(max(1, f.entry))))),
		box("stsz", or(f.stsz, sizes)), chunks)
	trak := [][]byte{box("mdia",
		box("mdhd", u32(0), u32(0), u32(0), u32(f.rate), u32(n*f.unit), u32(0)),
		box("hdlr", u32(0), u32(0), []byte("soun"), make([]byte, 12)),
		box("minf", stbl))}
	if f.elst != nil {
		trak = append(trak, box("edts", box("elst", f.elst)))
	}
	movie := [][]byte{box("mvhd", u32(0), u32(0), u32(0), u32(1000), u32(0)), f.other, box("trak", trak...)}
	if f.mvex {
		movie = append(movie, box("mvex", box("trex", make([]byte, 24))))
	}
	if f.tag != "" {
		movie = append(movie, box("udta", box("meta", u32(0), box("ilst", box("----",
			box("mean", u32(0), []byte("com.apple.iTunes")), box("name", u32(0), []byte("iTunSMPB")),
			box("data", u32(1), u32(0), []byte(f.tag)))))))
	}
	index := box("moov", movie...)
	if f.front {
		if f.stco == nil {
			f.stco = slices.Concat(u32(0), u32(1), u32(at+uint32(len(index))))
			return f.bytes()
		}
		return slices.Concat(head, index, box("mdat", audio))
	}
	return slices.Concat(head, box("mdat", audio), index)
}

// stereoFilm has the units of stereo.aac, and heFilm those of he.aac.
func stereoFilm(t testing.TB) film {
	return film{config: []byte{0x12, 0x10}, rate: 44100, unit: 1024, units: units(load(t, "stereo.aac"))}
}

func heFilm(t testing.TB) film {
	return film{config: []byte{0x13, 0x90}, rate: 22050, unit: 1024, units: units(load(t, "he.aac"))}
}

// explicitRate is the configuration of a mono file of an unusual rate.
func explicitRate(hz uint32) []byte {
	var w bitWriter
	w.put(2, 5)
	w.put(15, 4)
	w.put(hz, 24)
	w.put(1, 4)
	w.put(0, 3)
	return w.b
}
