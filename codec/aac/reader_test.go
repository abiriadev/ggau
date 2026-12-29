package aac_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/codec/aac"
	"github.com/ggstaxx/ggau/ggautest"
)

func load(t testing.TB, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func open(t testing.TB, r io.Reader) *aac.Reader {
	t.Helper()
	d, err := aac.NewReader(r)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func stream(data []byte) io.Reader { return struct{ io.Reader }{bytes.NewReader(data)} }

func readAll(t testing.TB, r *aac.Reader, chunkFrames int) []float32 {
	t.Helper()
	ch := r.Format().Channels
	buf := make([]float32, chunkFrames*ch)
	var out []float32
	for {
		n, err := r.ReadFrames(context.Background(), buf)
		out = append(out, buf[:n*ch]...)
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("ReadFrames: %v", err)
		}
	}
}

// apart is how far two stretches of audio are from each other at most.
func apart(a, b []float32) (worst float64) {
	if len(a) != len(b) {
		return math.Inf(1)
	}
	for i := range a {
		worst = max(worst, math.Abs(float64(a[i]-b[i])))
	}
	return worst
}

// repeat makes a longer ADTS stream, whose parts overlap where they meet.
func repeat(data []byte, n int) []byte { return bytes.Repeat(data, n) }

func TestReader(t *testing.T) {
	for _, tc := range []struct {
		name   string
		data   []byte
		format ggau.Format
		frames int
		hz     []float64 // tones it has, if that is known
		delay  int       // before them
		seek   float64   // how far off it may be after a seek
	}{
		{"stereo.m4a", load(t, "stereo.m4a"), ggau.Format{SampleRate: 44100, Channels: 2}, 54243, []float64{440, 660}, 0, 0},
		{"stereo.aac", load(t, "stereo.aac"), ggau.Format{SampleRate: 44100, Channels: 2}, 55296, []float64{440, 660}, 1024, 0},
		{"mono.m4a", load(t, "mono.m4a"), ggau.Format{SampleRate: 48000, Channels: 1}, 52800, []float64{220}, 0, 0},
		{"surround.m4a", load(t, "surround.m4a"), ggau.Format{SampleRate: 48000, Channels: 2}, 24000, nil, 0, 0},
		{"he.aac", repeat(load(t, "he.aac"), 12), ggau.Format{SampleRate: 44100, Channels: 2}, 12 * 18432, nil, 0, 0.03},
		{"hev2.aac", repeat(load(t, "hev2.aac"), 12), ggau.Format{SampleRate: 44100, Channels: 2}, 12 * 20480, nil, 0, 0.03},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := open(t, bytes.NewReader(tc.data))
			if r.Format() != tc.format {
				t.Fatalf("format %v, want %v", r.Format(), tc.format)
			}
			if n, known := r.Frames(); n != int64(tc.frames) || !known {
				t.Errorf("Frames: %d, %v, want %d", n, known, tc.frames)
			}
			ch := tc.format.Channels
			full := readAll(t, r, 4096)
			if len(full) != tc.frames*ch {
				t.Fatalf("%d frames, want %d", len(full)/ch, tc.frames)
			}
			if len(tc.hz) > 0 {
				// The encoder has no past at the start and no future at the end.
				const from, to = 2048, 50000
				var sum float64
				for i, v := range full[(from+tc.delay)*ch : (to+tc.delay)*ch] {
					at := float64(from+i/ch) / float64(tc.format.SampleRate)
					d := float64(v) - 0.5*math.Sin(2*math.Pi*tc.hz[i%ch]*at)
					sum += d * d
				}
				if rms := math.Sqrt(sum / float64((to-from)*ch)); rms > 0.02 {
					t.Errorf("%.3f from the tones", rms)
				}
			}
			// Sizes of reads and the kind of reader make no difference.
			if got := readAll(t, open(t, bytes.NewReader(tc.data)), 77); apart(got, full) != 0 {
				t.Error("small reads differ")
			}
			if tc.name[len(tc.name)-3:] == "aac" {
				s := open(t, stream(tc.data))
				if _, known := s.Frames(); known || s.CanSeek() {
					t.Error("a stream knows its length or seeks")
				}
				if got := readAll(t, s, 4096); apart(got, full) != 0 {
					t.Error("a stream differs")
				}
				if n, known := s.Frames(); n != int64(tc.frames) || !known {
					t.Errorf("Frames after the end of a stream: %d, %v", n, known)
				}
				if err := s.SeekFrame(context.Background(), 0); !errors.Is(err, aac.ErrUnsupported) {
					t.Errorf("seek in a stream: %v", err)
				}
			}
			for _, to := range []int{0, 1, 1023, 1024, 5000, tc.frames / 2, tc.frames - 1, tc.frames, tc.frames + 9} {
				if err := r.SeekFrame(context.Background(), int64(to)); err != nil {
					t.Fatal(err)
				}
				if d := apart(readAll(t, r, 1000), full[min(to, tc.frames)*ch:]); d > tc.seek {
					t.Errorf("%v off after a seek to %d", d, to)
				}
			}
		})
	}
}

// Each channel has a tone of its own.
func TestSurround(t *testing.T) {
	x := readAll(t, open(t, bytes.NewReader(load(t, "surround.m4a"))), 4096)
	x = x[2*4800 : 2*19200]
	level := func(side int, hz float64) float64 {
		var re, im float64
		for i := side; i < len(x); i += 2 {
			a := 2 * math.Pi * hz * float64(i/2) / 48000
			re += float64(x[i]) * math.Cos(a)
			im += float64(x[i]) * math.Sin(a)
		}
		return math.Hypot(re, im) * 2 / float64(len(x)/2) / 0.3
	}
	const mid, sum = math.Sqrt2 / 2, 1 + 2*math.Sqrt2/2 + 0.5 + 0.8660254
	for hz, want := range map[float64][2]float64{
		300: {1, 0}, 400: {0, 1}, 500: {mid, mid}, 50: {mid, mid}, 600: {0.866, 0.5}, 700: {0.5, 0.866},
	} {
		for side, w := range want {
			if got := level(side, hz) * sum / 2; math.Abs(got-w) > 0.02 {
				t.Errorf("%v Hz on side %d: %.3f, want %.3f", hz, side, got, w)
			}
		}
	}
}

// change returns data with b written some bytes after the first name.
func change(t testing.TB, data []byte, name string, after int, b ...byte) []byte {
	t.Helper()
	at := bytes.Index(data, []byte(name))
	if at < 0 {
		t.Fatalf("no %s", name)
	}
	data = slices.Clone(data)
	copy(data[at+4+after:], b)
	return data
}

func u32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }

// box makes a box of an MP4 file.
func box(kind string, parts ...[]byte) []byte {
	body := slices.Concat(parts...)
	return slices.Concat(u32(uint32(8+len(body))), []byte(kind), body)
}

// withTag puts an iTunSMPB tag into a file whose index is at its end.
func withTag(t testing.TB, data []byte, text string) []byte {
	t.Helper()
	data = change(t, data, "udta", 0, []byte("free")...)
	data = change(t, data, "udta", -4, []byte("free")...)
	at := bytes.Index(data, []byte("moov")) - 4
	size := binary.BigEndian.Uint32(data[at:])
	if at+int(size) != len(data) {
		t.Fatal("the index is not at the end")
	}
	tag := box("udta", box("meta", u32(0), box("ilst", box("----",
		box("mean", u32(0), []byte("com.apple.iTunes")), box("name", u32(0), []byte("iTunSMPB")), box("data", u32(1), u32(0), []byte(text))))))
	data = append(data, tag...)
	binary.BigEndian.PutUint32(data[at:], size+uint32(len(tag)))
	return data
}

func TestTrim(t *testing.T) {
	data := load(t, "stereo.m4a")
	full := readAll(t, open(t, bytes.NewReader(data)), 4096)
	// Without the edit list, the encoder's delay is there.
	bare := change(t, data, "elst", 0, []byte("\x00\x00\x00\x00\x00\x00\x00\x00")...)
	raw := readAll(t, open(t, bytes.NewReader(bare)), 4096)
	if len(raw) != 2*55296 || apart(raw[2*1024:][:len(full)], full) != 0 {
		t.Fatalf("%d frames without an edit list, %d with it", len(raw)/2, len(full)/2)
	}
	for name, tc := range map[string]struct {
		data     []byte
		from, to int
	}{
		"shorter edit":    {change(t, data, "elst", 8, slices.Concat(u32(22050), u32(1024))...), 1024, 1024 + 22050},
		"edit past all":   {change(t, data, "elst", 8, slices.Concat(u32(22050), u32(1<<30))...), 0, len(raw) / 2},
		"a pause":         {change(t, data, "elst", 12, u32(math.MaxUint32)...), 0, len(raw) / 2},
		"iTunes":          {withTag(t, bare, " 00000000 00000840 000000E3 000000000000CEDD 00000000 00000000"), 0x840, 0x840 + 0xcedd},
		"iTunes nonsense": {withTag(t, bare, " 00000000 00000840 000000E3 00000000FFFFCEDD"), 0, len(raw) / 2},
		"iTunes junk":     {withTag(t, bare, " 0 zz"), 0, len(raw) / 2},
	} {
		r := open(t, bytes.NewReader(tc.data))
		got := readAll(t, r, 4096)
		if len(got) != 2*(tc.to-tc.from) || apart(got, raw[2*tc.from:2*tc.to]) != 0 {
			t.Errorf("%s: %d frames, want %d", name, len(got)/2, tc.to-tc.from)
		}
		if err := r.SeekFrame(context.Background(), 5000); err != nil {
			t.Fatal(err)
		}
		if apart(readAll(t, r, 4096), got[2*5000:]) != 0 {
			t.Errorf("%s: a seek is off", name)
		}
	}
}

// The first tag that can be read counts.
func TestTwoTrims(t *testing.T) {
	item := func(text string) []byte {
		return box("----", box("name", u32(0), []byte("iTunSMPB")), box("data", u32(1), u32(0), []byte(text)))
	}
	good, bad := item(" 0 840 E3 CEDD 0"), item(" 0 zz")
	for _, items := range [][]byte{slices.Concat(good, bad), slices.Concat(bad, good)} {
		f := stereoFilm(t)
		f.other = box("udta", box("meta", u32(0), box("ilst", items)))
		if n, _ := open(t, bytes.NewReader(f.bytes())).Frames(); n != 0xcedd {
			t.Errorf("%d frames, want %d", n, 0xcedd)
		}
	}
}

// Where the end of the file is missing, iTunes' tag still tells the start.
func TestTrimCut(t *testing.T) {
	for name, f := range map[string]film{"AAC-LC": stereoFilm(t), "HE-AAC": heFilm(t)} {
		k := 1
		if name == "HE-AAC" {
			k = 2 // it is told at half the rate
		}
		all := len(f.units) * 1024
		f.tag = fmt.Sprintf(" 0 840 64 %X 0", all-0x840-0x64)
		f.front = true
		data := f.bytes()
		whole := readAll(t, open(t, bytes.NewReader(data)), 4096)
		if len(whole) != 2*k*(all-0x840-0x64) {
			t.Fatalf("%s: %d frames", name, len(whole)/2)
		}
		cut := readAll(t, open(t, bytes.NewReader(data[:len(data)-1000])), 4096)
		if len(cut) >= len(whole) || len(cut) == 0 || apart(cut, whole[:len(cut)]) != 0 {
			t.Errorf("%s: %d frames of %d, or others", name, len(cut)/2, len(whole)/2)
		}
	}
}

// iTunes tells the times of HE-AAC at the half or the whole rate.
func TestTrimHE(t *testing.T) {
	for _, units := range []int{1, 2, 3, 9} {
		f := heFilm(t)
		f.units = f.units[:units]
		raw := readAll(t, open(t, bytes.NewReader(f.bytes())), 4096)
		if len(raw) != 2*2048*units {
			t.Fatalf("%d units: %d frames", units, len(raw)/2)
		}
		const delay, padding = 200, 100
		for k := 1; k <= 2; k++ {
			all := 2048 * units / k
			f.tag = fmt.Sprintf(" 00000000 %08X %08X %016X 00000000", delay, padding, all-delay-padding)
			got := readAll(t, open(t, bytes.NewReader(f.bytes())), 4096)
			if apart(got, raw[2*k*delay:2*k*(all-padding)]) != 0 {
				t.Errorf("%d units at 1/%d of the rate: %d frames, want %d", units, k, len(got)/2, k*(all-delay-padding))
			}
		}
	}
	// AAC-LC has no half rate, whatever would fit.
	f := stereoFilm(t)
	f.units = f.units[:2]
	f.tag = " 0 0 0 400"
	if n, _ := open(t, bytes.NewReader(f.bytes())).Frames(); n != 1024 {
		t.Errorf("AAC-LC: %d frames", n)
	}
}

// frames splits an ADTS stream.
func frames(data []byte) (out [][]byte) {
	for len(data) >= 7 {
		n := int(data[3]&3)<<11 | int(data[4])<<3 | int(data[5])>>5
		out = append(out, data[:n:n])
		data = data[n:]
	}
	return out
}

func TestDamage(t *testing.T) {
	data := load(t, "stereo.m4a")
	full := readAll(t, open(t, bytes.NewReader(data)), 4096)
	t.Run("mp4", func(t *testing.T) {
		// A damaged unit is silent, or wrong, but nothing moves.
		bad := change(t, data, "mdat", 4000, bytes.Repeat([]byte{0xff}, 300)...)
		r := open(t, bytes.NewReader(bad))
		got := readAll(t, r, 4096)
		if len(got) != len(full) || apart(got, full) == 0 {
			t.Fatalf("%d frames, want %d", len(got)/2, len(full)/2)
		}
		if d := apart(got[2*45000:], full[2*45000:]); d != 0 {
			t.Errorf("%v off after the damage", d)
		}
	})
	t.Run("cut off", func(t *testing.T) {
		// The index comes first, and the end of the audio is missing.
		at := bytes.Index(data, []byte("moov")) - 4
		start := bytes.Index(data, []byte("mdat")) - 4
		index := slices.Clone(data[at:])
		shift := uint32(len(index))
		stco := index[bytes.Index(index, []byte("stco"))+8:]
		for i := range int(binary.BigEndian.Uint32(stco)) {
			q := stco[4+4*i:]
			binary.BigEndian.PutUint32(q, binary.BigEndian.Uint32(q)+shift)
		}
		fast := slices.Concat(data[:start], index, data[start:at])
		if got := readAll(t, open(t, bytes.NewReader(fast)), 4096); apart(got, full) != 0 {
			t.Fatal("an index at the start makes a difference")
		}
		r := open(t, bytes.NewReader(fast[:len(fast)-3000]))
		n, _ := r.Frames()
		got := readAll(t, r, 4096)
		if len(got) != 2*int(n) || len(got) == 0 || len(got) >= len(full) || apart(got, full[:len(got)]) != 0 {
			t.Errorf("%d frames of %d, %d said", len(got)/2, len(full)/2, n)
		}
	})
	t.Run("adts", func(t *testing.T) {
		all := frames(load(t, "stereo.aac"))
		full := readAll(t, open(t, bytes.NewReader(slices.Concat(all...))), 4096)
		junk := bytes.Repeat([]byte{0xff, 0xf1, 0}, 500)
		tag := append([]byte("ID3\x04\x00\x00\x00\x00\x01\x00"), make([]byte, 128)...)
		for name, tc := range map[string]struct {
			data []byte
			want []float32
		}{
			"junk between":   {slices.Concat(slices.Concat(all[:20]...), junk, slices.Concat(all[20:]...)), full},
			"junk before":    {slices.Concat(junk, slices.Concat(all...)), full},
			"tags":           {slices.Concat(tag, slices.Concat(all...), []byte("TAG"), make([]byte, 125)), full},
			"half a frame":   {slices.Concat(slices.Concat(all[:20]...), all[20][:9]), full[:2*20*1024]},
			"only one frame": {all[0], full[:2*1024]},
		} {
			for _, src := range []io.Reader{bytes.NewReader(tc.data), stream(tc.data)} {
				if got := readAll(t, open(t, src), 4096); apart(got, tc.want) != 0 {
					t.Errorf("%s: %d frames, want %d", name, len(got)/2, len(tc.want)/2)
				}
			}
		}
	})
}

// A damaged unit may say that the file is of HE-AAC. The others tell that it is
// not.
func TestDamagedFormat(t *testing.T) {
	good, bad := adtsFrame(4, 1, quiet(false)), adtsFrame(4, 1, quiet(true))
	for name, data := range map[string][]byte{
		"first":  slices.Concat(bad, repeat(good, 30)),
		"second": slices.Concat(good, bad, repeat(good, 29)),
		"late":   slices.Concat(repeat(good, 30), bad),
	} {
		for _, src := range []io.Reader{bytes.NewReader(data), stream(data)} {
			r := open(t, src)
			if want := (ggau.Format{SampleRate: 44100, Channels: 1}); r.Format() != want {
				t.Errorf("%s: format %v, want %v", name, r.Format(), want)
			}
			if n := len(readAll(t, r, 4096)); n != 31*1024 {
				t.Errorf("%s: %d frames", name, n)
			}
		}
	}
}

// An MP4 file may be written in other ways.
func TestMP4Forms(t *testing.T) {
	// Old QuickTime files do not start with their type.
	whole := stereoFilm(t).bytes()
	for _, first := range [][]byte{box("free", make([]byte, 8)), slices.Concat(box("wide"), box("skip"))} {
		data := slices.Concat(first, whole[16:])
		x := readAll(t, open(t, bytes.NewReader(data)), 4096)
		if len(x) != 2*1024*len(stereoFilm(t).units) {
			t.Errorf("after %q: %d samples", first, len(x))
		}
	}
	want := readAll(t, open(t, bytes.NewReader(stereoFilm(t).bytes())), 4096)
	if stream := readAll(t, open(t, bytes.NewReader(load(t, "stereo.aac"))), 4096); apart(want, stream) != 0 {
		t.Fatal("not the same as the ADTS stream")
	}
	for name, tc := range map[string]struct {
		change func(*film)
		from   int // the first frame that is played
	}{
		"co64":        {func(f *film) { f.wide = true }, 0},
		"QuickTime 1": {func(f *film) { f.version = 1 }, 0},
		"QuickTime 2": {func(f *film) { f.version = 2 }, 0},
		"the second description": {func(f *film) {
			f.entries = [][]byte{box("enca", make([]byte, 28)), f.entryBox()}
			f.entry = 2
		}, 0},
		// It changes its format, but it is not the one to be read.
		"other audio in front": {func(f *film) {
			f.other = box("trak", box("mdia", box("hdlr", u32(0), u32(0), []byte("soun"), make([]byte, 12)), box("minf", box("stbl",
				box("stsd", u32(0), u32(2), box("alac", make([]byte, 28)), box("lpcm", make([]byte, 28))),
				box("stsc", u32(0), u32(2), u32(1), u32(1), u32(1), u32(2), u32(1), u32(2))))))
		}, 0},
		"a long edit": {func(f *film) { f.elst = slices.Concat([]byte{1, 0, 0, 0}, u32(1), u64(0), u64(1024), u32(1<<16)) }, 1024},
	} {
		f := stereoFilm(t)
		tc.change(&f)
		if got := readAll(t, open(t, bytes.NewReader(f.bytes())), 4096); apart(got, want[2*tc.from:]) != 0 {
			t.Errorf("%s: %d frames, want %d", name, len(got)/2, len(want)/2-tc.from)
		}
	}
	// It starts where the reader is.
	const before = 5000
	in := bytes.NewReader(slices.Concat(make([]byte, before), stereoFilm(t).bytes()))
	in.Seek(before, io.SeekStart)
	r := open(t, in)
	if got := readAll(t, r, 4096); apart(got, want) != 0 {
		t.Errorf("from the middle of a reader: %d frames, want %d", len(got)/2, len(want)/2)
	}
	if err := r.SeekFrame(context.Background(), 30000); err != nil {
		t.Fatal(err)
	}
	if apart(readAll(t, r, 4096), want[2*30000:]) != 0 {
		t.Error("from the middle of a reader: a seek is off")
	}
}

// memory is how much is allocated by a call.
func memory(f func()) uint64 {
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	f()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

// negative tells a size below 0.
type negative struct{ *bytes.Reader }

func (n negative) Seek(offset int64, whence int) (int64, error) {
	if whence == io.SeekEnd {
		return -1, nil
	}
	return n.Reader.Seek(offset, whence)
}

// The tables of a small file cannot make it take much memory or time, however
// large the numbers in them are.
func TestBounds(t *testing.T) {
	const large = 16 << 20
	unit := quiet(false)
	mono := film{config: []byte{0x12, 0x08}, rate: 44100, unit: 1024, units: [][]byte{unit}}
	same := slices.Concat(u32(0), u32(1), u32(1<<24))
	padded := func(f film) []byte { return append(f.bytes(), make([]byte, large)...) }
	for name, tc := range map[string]struct {
		change func(*film)
		most   uint64 // memory besides that for the file's index
		ok     bool
	}{
		"units in no chunk":  {func(f *film) { f.stsz, f.stco = same, make([]byte, 8) }, 0, false},
		"chunks of no units": {func(f *film) { f.stsz, f.stsc = same, slices.Concat(u32(0), u32(1), u32(1), u32(0), u32(1)) }, 0, false},
		"chunks for no units": {func(f *film) {
			f.stsz = make([]byte, 12)
			f.stco = slices.Concat(u32(0), u32(large/4), make([]byte, large))
		}, large, false},
		"empty units": {func(f *film) {
			f.stsz = slices.Concat(u32(0), u32(0), u32(1<<20), u32(uint32(len(unit))), make([]byte, 4<<20))
			f.stsc = slices.Concat(u32(0), u32(1), u32(1), u32(1<<20), u32(1))
		}, 20 << 20, false},
		"units of a byte": {func(f *film) {
			f.stsz = slices.Concat(u32(0), u32(0), u32(1<<20), u32(uint32(len(unit))), bytes.Repeat(u32(1), 1<<20-1))
			f.stsc = slices.Concat(u32(0), u32(1), u32(1), u32(1<<20), u32(1))
		}, 20 << 20, false},
		"units after the end": {func(f *film) {
			f.stsz = same
			f.stsc = slices.Concat(u32(0), u32(1), u32(1), u32(1<<24), u32(1))
			f.stco = slices.Concat(u32(0), u32(1), u32(large-10))
		}, 0, false},
		"a few empty units": {func(f *film) { f.units = [][]byte{unit, nil, nil, unit} }, 0, true},
		"a long iTunes tag": {func(f *film) { f.tag = strings.Repeat("0 ", large/2) }, large, true},
	} {
		f := mono
		tc.change(&f)
		data := padded(f)
		var r *aac.Reader
		var err error
		if n := memory(func() { r, err = aac.NewReader(bytes.NewReader(data)) }); n > tc.most+1<<20 {
			t.Errorf("%s: %d bytes of memory", name, n)
		}
		if tc.ok && err != nil || !tc.ok && !errors.Is(err, aac.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
		if err == nil {
			if n, _ := r.Frames(); int(n) != 1024*len(f.units) || len(readAll(t, r, 4096)) != int(n) {
				t.Errorf("%s: %d frames", name, n)
			}
		}
	}
	if _, err := aac.NewReader(negative{bytes.NewReader(mono.bytes())}); !errors.Is(err, aac.ErrInvalid) {
		t.Errorf("a negative size: %v", err)
	}
}

// A frame may have up to 4 units, and not each as many.
func TestPacks(t *testing.T) {
	all := units(load(t, "stereo.aac"))
	for len(all) < 200 {
		all = append(all, all...)
	}
	for name, sizes := range map[string][]int{
		"same": {2}, "changing": {1, 3, 2, 4}, "a shorter last": {4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 1},
	} {
		var plain, packed [][]byte
		for i, rest := 0, all; len(rest) > 0; i++ {
			n := min(sizes[i%len(sizes)], len(rest))
			packed = append(packed, adtsFrame(4, 2, rest[:n]...))
			for _, u := range rest[:n] {
				plain = append(plain, adtsFrame(4, 2, u))
			}
			rest = rest[n:]
		}
		want := readAll(t, open(t, bytes.NewReader(slices.Concat(plain...))), 4096)
		data := slices.Concat(packed...)
		if got := readAll(t, open(t, stream(data)), 4096); apart(got, want) != 0 {
			t.Errorf("%s: %d frames in a stream, want %d", name, len(got)/2, len(want)/2)
		}
		r := open(t, bytes.NewReader(data))
		if n, _ := r.Frames(); int(n) != len(want)/2 {
			t.Errorf("%s: Frames: %d, want %d", name, n, len(want)/2)
		}
		if got := readAll(t, r, 4096); apart(got, want) != 0 {
			t.Errorf("%s: %d frames, want %d", name, len(got)/2, len(want)/2)
		}
		for to := 0; to < len(want)/2; to += 7001 {
			if err := r.SeekFrame(context.Background(), int64(to)); err != nil {
				t.Fatal(err)
			}
			if apart(readAll(t, r, 4096), want[2*to:]) != 0 {
				t.Errorf("%s: a seek to %d is off", name, to)
			}
		}
	}
}

// endless is data that goes on with junk, and cancels after some reads of it.
type endless struct {
	data   io.Reader
	reads  int
	cancel func()
}

func (e *endless) Read(p []byte) (int, error) {
	if n, err := e.data.Read(p); n > 0 || err != io.EOF {
		return n, nil
	}
	if e.reads++; e.reads == 10 {
		e.cancel()
	}
	if e.reads > 1000 {
		return 0, io.EOF
	}
	clear(p)
	return len(p), nil
}

func TestCancelInJunk(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	data := repeat(load(t, "stereo.aac"), 4)
	e := &endless{data: bytes.NewReader(data), cancel: cancel}
	r := open(t, e)
	buf := make([]float32, 8192)
	var err error
	for err == nil {
		_, err = r.ReadFrames(ctx, buf)
	}
	if !errors.Is(err, context.Canceled) || e.reads > 20 {
		t.Errorf("%v after %d reads", err, e.reads)
	}
	// It goes on where it was.
	for err = nil; err == nil; {
		_, err = r.ReadFrames(context.Background(), buf)
	}
	if n, _ := r.Frames(); err != io.EOF || n != 4*55296 {
		t.Errorf("%v after the cancel, %d frames", err, n)
	}
}

// A stream may have no more frames, and no end.
func TestJunkWhileOpening(t *testing.T) {
	first := slices.Concat(frames(load(t, "stereo.aac"))[:3]...)
	want := readAll(t, open(t, bytes.NewReader(first)), 4096)
	ctx, cancel := context.WithCancel(context.Background())
	e := &endless{data: bytes.NewReader(first), cancel: func() {}}
	r := open(t, e)
	if e.reads > 40 {
		t.Errorf("%d reads to open it", e.reads)
	}
	e.reads, e.cancel = 0, cancel
	buf := make([]float32, len(want)+2)
	n, err := r.ReadFrames(ctx, buf)
	if !errors.Is(err, context.Canceled) || apart(buf[:2*n], want) != 0 {
		t.Errorf("%d frames, %v", n, err)
	}
	// What comes after a lot of it is still found.
	data := slices.Concat(first, make([]byte, 3<<20), first)
	if n := len(readAll(t, open(t, stream(data)), 4096)) / 2; n != 6*1024 {
		t.Errorf("%d frames around junk", n)
	}
}

// growing is a file that gets longer as it is read.
type growing struct {
	data []byte
	at   int64
	n    int64
}

func (g *growing) Read(p []byte) (int, error) {
	clear(p)
	if g.at < int64(len(g.data)) {
		copy(p, g.data[g.at:])
	}
	g.at += int64(len(p))
	g.n += int64(len(p))
	if g.n > 1<<30 {
		return 0, errors.New("read too much")
	}
	return len(p), nil
}

func (g *growing) Seek(offset int64, whence int) (int64, error) {
	if whence == io.SeekCurrent {
		offset += g.at
	}
	g.at = offset
	return offset, nil
}

// Files have an end, but it may be far away.
func TestJunkInFile(t *testing.T) {
	data := load(t, "stereo.aac")
	want := readAll(t, open(t, bytes.NewReader(data)), 4096)
	if got := readAll(t, open(t, &growing{data: data}), 4096); apart(got, want) != 0 {
		t.Errorf("%d frames before junk, want %d", len(got)/2, len(want)/2)
	}
	hole := slices.Concat(data, make([]byte, 3<<20), data)
	if n := len(readAll(t, open(t, bytes.NewReader(hole)), 4096)); n != 2*len(want) {
		t.Errorf("%d frames around junk, want %d", n/2, len(want))
	}
}

// turning is a context that is canceled when it has been asked some times.
type turning struct {
	context.Context
	asks int
}

func (c *turning) Err() error {
	if c.asks--; c.asks < 0 {
		return context.Canceled
	}
	return nil
}

func TestCancelAtStart(t *testing.T) {
	data := load(t, "stereo.aac")
	want := readAll(t, open(t, bytes.NewReader(data)), 4096)
	for asks := range 8 {
		r := open(t, stream(data))
		buf := make([]float32, 2*4096)
		n, err := r.ReadFrames(&turning{context.Background(), asks}, buf)
		if err != context.Canceled {
			t.Fatalf("%d: %v", asks, err)
		}
		if got := append(buf[:2*n:2*n], readAll(t, r, 4096)...); apart(got, want) != 0 {
			t.Errorf("canceled at %d: %d frames, want %d", asks, len(got)/2, len(want)/2)
		}
	}
}

// flaky fails to seek while broken.
type flaky struct {
	*bytes.Reader
	broken bool
}

func (f *flaky) Seek(offset int64, whence int) (int64, error) {
	if f.broken {
		return 0, errors.New("broken")
	}
	return f.Reader.Seek(offset, whence)
}

func TestFailedSeek(t *testing.T) {
	// Longer than what is buffered.
	for name, data := range map[string][]byte{"adts": repeat(load(t, "stereo.aac"), 12), "mp4": load(t, "stereo.m4a")} {
		f := &flaky{Reader: bytes.NewReader(data)}
		r := open(t, f)
		total := len(readAll(t, r, 512)) / 2
		f.broken = true
		err := r.SeekFrame(context.Background(), 1000)
		if err == nil {
			t.Fatalf("%s: the seek succeeded", name)
		}
		if _, err := r.ReadFrames(context.Background(), make([]float32, 16)); err == nil || err == io.EOF {
			t.Errorf("%s: ReadFrames after a failed seek: %v", name, err)
		}
		f.broken = false
		if err := r.SeekFrame(context.Background(), 1000); err != nil {
			t.Fatal(err)
		}
		if got := len(readAll(t, r, 512)) / 2; got != total-1000 {
			t.Errorf("%s: %d frames after another seek", name, got)
		}
	}
}

// hiccup fails once, when it has read some bytes.
type hiccup struct {
	*bytes.Reader
	after int
	done  bool
}

var errHiccup = errors.New("hiccup")

func (h *hiccup) Read(p []byte) (int, error) {
	if h.done {
		return h.Reader.Read(p)
	}
	if h.after == 0 {
		h.done = true
		return 0, errHiccup
	}
	n, err := h.Reader.Read(p[:min(len(p), h.after)])
	h.after -= n
	return n, err
}

// An error of the reader is not taken for a damaged file.
func TestReadErrors(t *testing.T) {
	m4a := stereoFilm(t).bytes()
	large := slices.Concat(m4a[:16], u32(1), []byte("free"), u64(16), m4a[16:])
	tag := append([]byte("ID3\x04\x00\x00\x00\x08\x00\x00"), make([]byte, 8<<14)...)
	tagged := slices.Concat(tag, load(t, "stereo.aac"))
	for name, r := range map[string]io.Reader{
		"at a box":        &hiccup{Reader: bytes.NewReader(m4a), after: 16},
		"at a large box":  &hiccup{Reader: bytes.NewReader(large), after: 24},
		"in the index":    &hiccup{Reader: bytes.NewReader(m4a), after: len(m4a) - 100},
		"in a tag":        struct{ io.Reader }{&hiccup{Reader: bytes.NewReader(tagged), after: 100000}},
		"after the first": struct{ io.Reader }{&hiccup{Reader: bytes.NewReader(tagged), after: len(tag) + 1000}},
	} {
		if _, err := aac.NewReader(r); !errors.Is(err, errHiccup) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestErrors(t *testing.T) {
	data := load(t, "stereo.m4a")
	two := stereoFilm(t)
	two.entries = [][]byte{two.entryBox(), box("enca", make([]byte, 28))}
	encrypted := two
	encrypted.entry = 2
	two.stsc = slices.Concat(u32(0), u32(2), u32(1), u32(9), u32(1), u32(2), u32(9), u32(2))
	fragmented := stereoFilm(t)
	fragmented.mvex = true
	for name, tc := range map[string]struct {
		r    io.Reader
		want error
	}{
		"nil":             {nil, aac.ErrInvalid},
		"empty":           {bytes.NewReader(nil), aac.ErrInvalid},
		"text":            {bytes.NewReader([]byte("this is not an AAC file at all")), aac.ErrInvalid},
		"half a frame":    {bytes.NewReader(load(t, "stereo.aac")[:20]), aac.ErrInvalid},
		"an MP4 stream":   {stream(data), aac.ErrUnsupported},
		"no index":        {bytes.NewReader(data[:bytes.Index(data, []byte("moov"))-4]), aac.ErrInvalid},
		"half an index":   {bytes.NewReader(data[:len(data)-50]), aac.ErrInvalid},
		"other audio":     {bytes.NewReader(change(t, data, "mp4a", -4, []byte("alac")...)), aac.ErrUnsupported},
		"no audio track":  {bytes.NewReader(change(t, data, "soun", -4, []byte("vide")...)), aac.ErrInvalid},
		"no sizes":        {bytes.NewReader(change(t, data, "stsz", -4, []byte("free")...)), aac.ErrInvalid},
		"no units":        {bytes.NewReader(change(t, data, "stsz", 8, u32(0)...)), aac.ErrInvalid},
		"no chunks":       {bytes.NewReader(change(t, data, "stco", -4, []byte("free")...)), aac.ErrInvalid},
		"many same units": {bytes.NewReader(change(t, data, "stsz", 4, slices.Concat(u32(1), u32(math.MaxUint32))...)), aac.ErrInvalid},
		"fragments":       {bytes.NewReader(film{config: []byte{0x12, 0x10}, rate: 44100, unit: 1024, mvex: true}.bytes()), aac.ErrUnsupported},
		"more fragments":  {bytes.NewReader(fragmented.bytes()), aac.ErrUnsupported},
		"compact sizes":   {bytes.NewReader(change(t, data, "stsz", -4, []byte("stz2")...)), aac.ErrUnsupported},
		"two formats":     {bytes.NewReader(two.bytes()), aac.ErrUnsupported},
		"encrypted":       {bytes.NewReader(encrypted.bytes()), aac.ErrUnsupported},
		"a rate too low":  {bytes.NewReader(film{config: explicitRate(500), rate: 500, unit: 1024, units: [][]byte{quiet(false)}}.bytes()), aac.ErrUnsupported},
	} {
		start := time.Now()
		if _, err := aac.NewReader(tc.r); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
		if d := time.Since(start); d > time.Second {
			t.Errorf("%s: took %v", name, d)
		}
	}
	r := open(t, bytes.NewReader(data))
	if err := r.SeekFrame(context.Background(), -1); err == nil {
		t.Error("a negative seek succeeded")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.SeekFrame(ctx, 0); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled SeekFrame: %v", err)
	}
	if _, err := r.ReadFrames(ctx, make([]float32, 16)); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled ReadFrames: %v", err)
	}
	if n, err := r.ReadFrames(context.Background(), make([]float32, 16)); n != 8 || err != nil {
		t.Errorf("ReadFrames after a cancel: %d, %v", n, err)
	}
}

func TestPlays(t *testing.T) {
	data := load(t, "stereo.m4a")
	clip, err := ggau.Decode(context.Background(), open(t, bytes.NewReader(data)))
	if err != nil || clip.Frames() != 54243*48000/44100 {
		t.Fatalf("Decode: %d frames, %v", clip.Frames(), err)
	}
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	p := eng.NewPlayer(open(t, bytes.NewReader(data)), ggau.WithLoop(true))
	defer p.Close()
	p.Play()
	w.AdvanceFrames(100000)
	if p.State() != ggau.Playing {
		t.Errorf("state %v, %v", p.State(), p.Err())
	}
}

// Whatever a file holds, reading it ends, samples are finite, and it is as
// long as it says.
func TestHomunAACTamper(t *testing.T) {
	names := []string{"stereo.m4a", "mono.m4a", "surround.m4a", "stereo.aac", "he.aac", "hev2.aac"}
	files := make([][]byte, len(names))
	for i, name := range names {
		files[i] = load(t, name)
	}
	homun.Check(t, func(t *homun.T) {
		data := slices.Clone(files[t.Draw("file", gen.IntRange(0, len(files)-1))])
		lo := 0
		if at := bytes.Index(data, []byte("moov")); at >= 0 && t.Draw("index", gen.Bool()) {
			lo = at - 4
		}
		for range t.Draw("changes", gen.IntRange(1, 6)) {
			data[t.Draw("at", gen.IntRange(lo, len(data)-1))] = byte(t.Draw("value", gen.IntRange(0, 255)))
		}
		if t.Draw("cut", gen.Bool()) {
			data = data[:t.Draw("size", gen.IntRange(0, len(data)))]
		}
		for _, src := range []io.Reader{bytes.NewReader(data), stream(data)} {
			r, err := aac.NewReader(src)
			if err != nil {
				continue
			}
			ch := r.Format().Channels
			buf := make([]float32, 4096*ch)
			read := func() (total int64) {
				for range 50_000 {
					n, err := r.ReadFrames(context.Background(), buf)
					total += int64(n)
					for _, v := range buf[:n*ch] {
						t.Always("finite", v-v == 0)
					}
					if err != nil {
						t.Always("ends well", err == io.EOF)
						return total
					}
				}
				t.Always("ends", false)
				return total
			}
			if r.CanSeek() {
				n, _ := r.Frames()
				if err := r.SeekFrame(context.Background(), n/2); err == nil {
					t.Always("is as long after a seek", read() == n-n/2)
				}
				_ = r.SeekFrame(context.Background(), 0)
				t.Always("is as long as it says", read() == n)
			} else {
				read()
			}
		}
	}, homun.WithChecks(100))
}

func BenchmarkReader(b *testing.B) {
	for _, name := range []string{"stereo.m4a", "he.aac"} {
		b.Run(name, func(b *testing.B) {
			data := load(b, name)
			for b.Loop() {
				readAll(b, open(b, bytes.NewReader(data)), 4096)
			}
		})
	}
}

// HE-AAC that starts after the format was learnt is played without its upper
// half, not left out.
func TestLateHE(t *testing.T) {
	var w bitWriter // a silent unit of a pair
	w.put(1, 3)
	w.put(0, 4+1)
	for range 2 {
		w.put(100, 8)
		w.put(0, 4+7+3)
	}
	w.put(7, 3)
	he := load(t, "he.aac")
	lc := bytes.Repeat(adtsFrame(7, 2, w.b), 30)
	r := open(t, bytes.NewReader(slices.Concat(lc, he, he)))
	x := readAll(t, r, 1000)
	want := int64(30+2*len(frames(he))) * 1024
	if n, _ := r.Frames(); n != want || r.Format().SampleRate != 22050 {
		t.Fatalf("%d frames at %d Hz, want %d", n, r.Format().SampleRate, want)
	}
	level := func(x []float32) (sum float64) {
		for _, v := range x {
			sum += float64(v) * float64(v)
		}
		return math.Sqrt(sum / float64(len(x)))
	}
	whole := level(readAll(t, open(t, bytes.NewReader(repeat(he, 2))), 1000))
	if got := level(x[2*30*1024:]); math.Abs(got-whole) > 0.1*whole {
		t.Errorf("a level of %v, want %v", got, whole)
	}
}

// silent writes an element of one long window with nothing in it: 0 is a
// channel, 1 a pair, and 3 one for low sounds.
func silent(w *bitWriter, kind, tag uint32) {
	w.put(kind, 3)
	w.put(tag, 4)
	if kind == 1 {
		w.put(0, 1)
		w.put(100, 8)
		w.put(0, 4+7+3)
	}
	w.put(100, 8)
	w.put(0, 4+7+3)
}

// Where the file lists 7 channels itself, the one behind comes before those at
// the sides.
func TestListed61(t *testing.T) {
	var c bitWriter
	c.put(2, 5)
	c.put(4, 4)     // 44100 Hz
	c.put(0, 4+3)   // a list follows
	c.put(0, 4+2+4) // of tag 0
	c.put(2, 4)     // elements in front,
	c.put(1, 4)     // at the sides
	c.put(1, 4)     // and behind
	c.put(1, 2)     // and one for low sounds
	c.put(0, 3+4+3)
	c.put(0, 1+4)
	c.put(1, 1)
	c.put(0, 4) // the pair in front
	c.put(1, 1)
	c.put(1, 4) // at the sides
	c.put(0, 1)
	c.put(1, 4) // behind
	c.put(0, 4)
	for c.n%8 != 0 {
		c.put(0, 1)
	}
	c.put(0, 8) // no comment

	f := stereoFilm(t)
	f.units = f.units[1:] // the first one starts with a comment
	side := readAll(t, open(t, bytes.NewReader(f.bytes())), 4096)
	f.config = c.b
	for i, u := range f.units {
		var w bitWriter
		silent(&w, 0, 0)
		silent(&w, 1, 0)
		silent(&w, 0, 1)
		silent(&w, 3, 0)
		if u[0]>>5 != 1 {
			t.Fatalf("unit %d does not start with a pair", i)
		}
		w.put(1, 3)
		w.put(1, 4)
		w.put(uint32(u[0]&1), 1)
		for _, b := range u[1:] {
			w.put(uint32(b), 8)
		}
		f.units[i] = w.b
	}
	x := readAll(t, open(t, bytes.NewReader(f.bytes())), 4096)
	if len(x) != len(side) {
		t.Fatalf("%d samples, want %d", len(x), len(side))
	}
	const wide, half, center = 0.8660254, 0.5, math.Sqrt2 / 2
	const gain = 2 / (1 + center + center + wide + half + wide*center)
	for i := 0; i < len(x); i += 2 {
		l, r := float64(side[i]), float64(side[i+1])
		if math.Abs(float64(x[i])-gain*(wide*l+half*r)) > 1e-4 || math.Abs(float64(x[i+1])-gain*(half*l+wide*r)) > 1e-4 {
			t.Fatalf("frame %d is %v, of %v at the sides", i/2, x[i:i+2], side[i:i+2])
		}
	}
}

// tag makes an ID3v2 tag with n bytes in it.
func tag(n int) []byte {
	size := []byte{byte(n >> 21 & 127), byte(n >> 14 & 127), byte(n >> 7 & 127), byte(n & 127)}
	return slices.Concat([]byte("ID3\x04\x00\x00"), size, make([]byte, n))
}

// again gives the same data for ever, and counts it.
type again struct {
	data []byte
	n    int
}

func (a *again) Read(p []byte) (int, error) {
	n := copy(p, a.data[a.n%len(a.data):])
	a.n += n
	return n, nil
}

// A stream may have nothing but tags, and no end.
func TestEndlessTags(t *testing.T) {
	for size, most := range map[int]int{0: 1 << 20, 20 << 20: 100 << 20} {
		a := &again{data: tag(size)}
		if _, err := aac.NewReader(a); !errors.Is(err, aac.ErrInvalid) || a.n > most {
			t.Errorf("tags of %d bytes: %v after %d bytes", size, err, a.n)
		}
	}
	many := slices.Concat(repeat(tag(0), 1000), load(t, "stereo.aac"))
	if _, err := aac.NewReader(bytes.NewReader(many)); !errors.Is(err, aac.ErrInvalid) {
		t.Errorf("a file with many tags: %v", err)
	}
}

// Several tags may be in front, which together are longer than other data may
// be.
func TestTags(t *testing.T) {
	audio := load(t, "stereo.aac")
	want := readAll(t, open(t, bytes.NewReader(audio)), 4096)
	data := slices.Concat(tag(100), tag(2<<20), tag(0), audio)
	for _, r := range []io.Reader{bytes.NewReader(data), stream(data)} {
		if apart(readAll(t, open(t, r), 4096), want) != 0 {
			t.Error("not the same audio after tags")
		}
	}
}

// Tags at the end are no audio, and the frame before them counts.
func TestTagsAtEnd(t *testing.T) {
	audio := load(t, "stereo.aac")
	all := frames(audio)
	u := units(audio)
	last := adtsFrame(4, 2, u[0], u[1]) // has more units than the others
	text := make([]byte, 125)
	copy(text[10:], adtsFrame(4, 2, make([]byte, 20)))
	id3 := append([]byte("TAG"), text...)
	ape := append([]byte("APETAGEX"), make([]byte, 24)...)
	for name, end := range map[string][]byte{"ID3v1": id3, "APE": ape, "both": slices.Concat(ape, id3)} {
		data := slices.Concat(audio, last, end)
		for _, r := range []io.Reader{bytes.NewReader(data), stream(data)} {
			if n := len(readAll(t, open(t, r), 4096)) / 2; n != 1024*(len(all)+2) {
				t.Errorf("%s: %d frames, want %d", name, n, 1024*(len(all)+2))
			}
		}
	}
}

// A stream that goes on in another form is not played in part.
func TestChangedHeader(t *testing.T) {
	a := load(t, "stereo.aac")
	b := bytes.Clone(a)
	for at := 0; at < len(b); at += int(b[at+3]&3)<<11 | int(b[at+4])<<3 | int(b[at+5])>>5 {
		b[at+2] = b[at+2]&^0x3c | 3<<2 // 48000 Hz
	}
	if _, err := aac.NewReader(bytes.NewReader(slices.Concat(a, b))); !errors.Is(err, aac.ErrUnsupported) {
		t.Errorf("a file: %v", err)
	}
	r := open(t, stream(slices.Concat(a, b)))
	buf := make([]float32, 2*4096)
	n, err := 0, error(nil)
	for k := 0; err == nil; n += k {
		k, err = r.ReadFrames(context.Background(), buf)
	}
	if want := 1024 * len(frames(a)); n != want || !errors.Is(err, aac.ErrUnsupported) {
		t.Errorf("a stream: %d frames of %d, %v", n, want, err)
	}
	// Nor does one count that is followed by one of a frame without a size.
	odd := slices.Concat(frames(b)[0], b[:7])
	at := len(odd) - 7
	odd[at+3], odd[at+4], odd[at+5] = odd[at+3]&^3, 0, odd[at+5]&31
	if r, err := aac.NewReader(bytes.NewReader(slices.Concat(a, odd, a))); err != nil {
		t.Errorf("with junk: %v", err)
	} else if n, _ := r.Frames(); n != int64(2*1024*len(frames(a))) {
		t.Errorf("%d frames around a frame of another form", n)
	}
	// One header like that is only junk.
	if n, _ := open(t, bytes.NewReader(slices.Concat(a, b[:7], a))).Frames(); n != int64(2*1024*len(frames(a))) {
		t.Errorf("%d frames around junk", n)
	}
}
