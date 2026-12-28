package opus_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/codec/opus"
	"github.com/ggstaxx/ggau/ggautest"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func load(t testing.TB, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func open(t testing.TB, r io.Reader) *opus.Reader {
	t.Helper()
	d, err := opus.NewReader(r)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func stream(data []byte) io.Reader { return struct{ io.Reader }{bytes.NewReader(data)} }

func readAll(t testing.TB, r *opus.Reader, chunkFrames int) []float32 {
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

// off is how far x, from frame start on, is from tones of these frequencies.
func off(x []float32, start int, hz ...float64) (worst float64) {
	for i, v := range x {
		at := float64(start + i/len(hz))
		want := 0.5 * math.Sin(2*math.Pi*hz[i%len(hz)]*at/48000)
		worst = max(worst, math.Abs(float64(v)-want))
	}
	return worst
}

var fixtures = []struct {
	file   string
	frames int
	hz     []float64
	near   float64 // to the tones
	seek   float64 // to what is read without a seek
}{
	{"stereo.opus", 59040, []float64{440, 660}, 0.03, 1e-5}, // CELT
	{"mono.opus", 52800, []float64{220}, 0.35, 0.01},        // SILK, which moves a tone by 0.4 ms and predicts from far back
}

func TestReader(t *testing.T) {
	for _, tc := range fixtures {
		t.Run(tc.file, func(t *testing.T) {
			data, ch := load(t, tc.file), len(tc.hz)
			r := open(t, bytes.NewReader(data))
			if got := r.Format(); got != (ggau.Format{SampleRate: 48000, Channels: ch}) {
				t.Fatalf("Format = %+v", got)
			}
			if n, known := r.Frames(); !known || n != int64(tc.frames) {
				t.Errorf("Frames = %d, %v, want %d", n, known, tc.frames)
			}
			full := readAll(t, r, 512)
			if len(full) != tc.frames*ch {
				t.Fatalf("read %d frames, want %d", len(full)/ch, tc.frames)
			}
			// The tones are where the encoder was given them.
			const edge = 2400
			if d := off(full[edge*ch:len(full)-edge*ch], edge, tc.hz...); d > tc.near {
				t.Errorf("off by %.3f", d)
			}

			s := open(t, stream(data))
			if s.CanSeek() {
				t.Error("a stream can seek")
			}
			if err := s.SeekFrame(context.Background(), 0); !errors.Is(err, opus.ErrUnsupported) {
				t.Errorf("seek in a stream: %v", err)
			}
			if _, known := s.Frames(); known {
				t.Error("the length of a stream is known at its start")
			}
			if !slices.Equal(full, readAll(t, s, 77)) {
				t.Error("differs as a stream")
			}
			if n, known := s.Frames(); !known || n != int64(tc.frames) {
				t.Errorf("Frames of a stream at its end = %d, %v", n, known)
			}

			for _, to := range []int{1000, 0, 1, 20000, 30011, 47999, tc.frames - 1, tc.frames, tc.frames + 5} {
				if err := r.SeekFrame(context.Background(), int64(to)); err != nil {
					t.Fatal(err)
				}
				got, want := readAll(t, r, 333), full[min(to, tc.frames)*ch:]
				if len(got) != len(want) {
					t.Fatalf("%d frames after a seek to %d, want %d", len(got)/ch, to, len(want)/ch)
				}
				for i := range got {
					if math.Abs(float64(got[i]-want[i])) > tc.seek {
						t.Fatalf("differs %d frames after a seek to %d: %v, want %v", i/ch, to, got[i], want[i])
					}
				}
			}
		})
	}
}

// A long file is searched, not read through.
func TestSeekReadsLittle(t *testing.T) {
	const loops, step = 1000, 60000
	long := looped(t, loops)
	c := &counter{ReadSeeker: bytes.NewReader(long)}
	r := open(t, c)
	frames, _ := r.Frames()
	if frames < (loops-1)*step {
		t.Fatalf("%d frames", frames)
	}
	buf := make([]float32, 2000)
	for _, to := range []int64{frames / 2, frames - 2000, 5, frames / 3} {
		c.n = 0
		if err := r.SeekFrame(context.Background(), to); err != nil {
			t.Fatal(err)
		}
		if n, err := r.ReadFrames(context.Background(), buf); n != 1000 || err != nil {
			t.Fatalf("read %d, %v", n, err)
		}
		if c.n > len(long)/4 {
			t.Errorf("a seek to %d read %d of %d bytes", to, c.n, len(long))
		}
	}
}

type counter struct {
	io.ReadSeeker
	n int
}

func (c *counter) Read(p []byte) (int, error) {
	n, err := c.ReadSeeker.Read(p)
	c.n += n
	return n, err
}

// split cuts a file into its pages.
func split(data []byte) (pages [][]byte) {
	for len(data) > 0 {
		size := 27 + int(data[26])
		for _, n := range data[27:size] {
			size += int(n)
		}
		pages = append(pages, data[:size:size])
		data = data[size:]
	}
	return pages
}

// sum sets the checksum of a page.
func sum(p []byte) []byte {
	clear(p[22:26])
	var c uint32
	for _, v := range p {
		c ^= uint32(v) << 24
		for range 8 {
			c = c<<1 ^ (c>>31)*0x04c11db7
		}
	}
	binary.LittleEndian.PutUint32(p[22:], c)
	return p
}

func TestForms(t *testing.T) {
	data := load(t, "stereo.opus")
	full := readAll(t, open(t, bytes.NewReader(data)), 512)
	pages := split(data)
	edit := func(i int, fn func(p []byte)) []byte {
		out := slices.Clone(pages)
		out[i] = slices.Clone(pages[i])
		fn(out[i])
		sum(out[i])
		return slices.Concat(out...)
	}
	half := slices.Clone(full)
	for i := range half {
		half[i] *= float32(math.Pow(10, -6./20))
	}
	other := split(load(t, "mono.opus"))
	for _, p := range other {
		binary.LittleEndian.PutUint32(p[14:], 12345)
		sum(p)
	}

	// Where the pages that are left end, in frames.
	skip := int(binary.LittleEndian.Uint16(pages[0][28+10:]))
	ends := func(i int) int { return int(binary.LittleEndian.Uint64(pages[i][6:])) - skip }

	for _, tc := range []struct {
		name string
		data []byte
		want []float32
	}{
		{"gain", edit(0, func(p []byte) { binary.LittleEndian.PutUint16(p[28+16:], 0x10000-6*256) }), half},
		{"another file after it", slices.Concat(data, slices.Concat(other...)), full},
		{"another stream beside it", slices.Concat(pages[0], other[0], other[1], pages[1], other[2], slices.Concat(pages[2:]...)), full},
		{"junk after it", append(slices.Clone(data), make([]byte, 200_000)...), full},
		{"cut within a page", data[:len(data)-len(pages[len(pages)-1])-10], full[:2*ends(len(pages)-3)]},
	} {
		r := open(t, bytes.NewReader(tc.data))
		if n, _ := r.Frames(); n != int64(len(tc.want)/2) {
			t.Errorf("%s: %d frames, want %d", tc.name, n, len(tc.want)/2)
		}
		if !near(readAll(t, r, 512), tc.want) {
			t.Errorf("%s: differs", tc.name)
		}
		if !near(readAll(t, open(t, stream(tc.data)), 512), tc.want) {
			t.Errorf("%s: differs as a stream", tc.name)
		}
	}

	// A file cut out of a longer one starts at another granule.
	cut := slices.Concat(pages[0], pages[1], slices.Concat(pages[6:]...))
	r := open(t, bytes.NewReader(cut))
	n, _ := r.Frames()
	if want := ends(len(pages)-1) - ends(5) - skip; n != int64(want) {
		t.Errorf("without its start: %d frames, want %d", n, want)
	}
	if got := readAll(t, r, 512); int64(len(got)/2) != n {
		t.Errorf("without its start: read %d frames of %d", len(got)/2, n)
	}
}

func near(a, b []float32) bool {
	return slices.EqualFunc(a, b, func(x, y float32) bool { return math.Abs(float64(x-y)) < 1e-6 })
}

// header is the file with six channels, with a byte of its header changed.
func header(t *testing.T, at int, v byte) []byte {
	pages := split(load(t, "surround.opus"))
	pages[0][28+at] = v
	sum(pages[0])
	return slices.Concat(pages...)
}

// cutHeader is the file with six channels, where the header's packet ends
// within the mapping, though its page goes on.
func cutHeader(t *testing.T) []byte {
	pages := split(load(t, "surround.opus"))
	p := pages[0]
	body := p[28:]
	p = slices.Concat(p[:26], []byte{2, 23, byte(len(body) - 23)}, body)
	pages[0] = sum(p)
	return slices.Concat(pages...)
}

// Six channels, each with a tone of its own, are mixed to two.
func TestSurround(t *testing.T) {
	data := load(t, "surround.opus")
	r := open(t, bytes.NewReader(data))
	if got := r.Format(); got != (ggau.Format{SampleRate: 48000, Channels: 2}) {
		t.Fatalf("Format = %+v", got)
	}
	full := readAll(t, r, 512)
	if n, _ := r.Frames(); n != 24000 || len(full) != 2*24000 {
		t.Fatalf("%d frames, read %d", n, len(full)/2)
	}
	hz := []float64{440, 1000, 660, 1500, 2000, 60}
	// has is how much there is of a tone in an output.
	has := func(x []float32, out int, f float64) float64 {
		var re, im float64
		const from, n = 4800, 14400 // whole periods of all
		for i := from; i < from+n; i++ {
			sin, cos := math.Sincos(2 * math.Pi * f * float64(i) / 48000)
			re += float64(x[2*i+out]) * sin * 2 / n
			im += float64(x[2*i+out]) * cos * 2 / n
		}
		return math.Hypot(re, im)
	}
	gain := [2][]float64{ // RFC 7845, figure 7
		{0.529067, 0.374107, 0, 0.458186, 0.264534, 0.374107},
		{0, 0.374107, 0.529067, 0.264534, 0.458186, 0.374107},
	}
	for out, gain := range gain {
		for c, f := range hz {
			if got, want := has(full, out, f), 0.25*gain[c]; math.Abs(got-want) > 0.004 {
				t.Errorf("output %d has %.4f of channel %d, want %.4f", out, got, c, want)
			}
		}
	}
	if err := r.SeekFrame(context.Background(), 20000); err != nil {
		t.Fatal(err)
	}
	got := readAll(t, r, 512)
	if len(got) != 2*4000 {
		t.Fatalf("%d frames after a seek, want 4000", len(got)/2)
	}
	for i, v := range got {
		if math.Abs(float64(v-full[40000+i])) > 1e-4 {
			t.Fatalf("differs %d frames after a seek", i/2)
		}
	}
	// With the left front muted only its tone is gone.
	muted := readAll(t, open(t, bytes.NewReader(header(t, 21, 255))), 512)
	for out := range 2 {
		for c, f := range hz {
			want := has(full, out, f)
			if c == 0 {
				want = 0
			}
			if got := has(muted, out, f); math.Abs(got-want) > 0.001 {
				t.Errorf("muted, output %d has %.4f of channel %d, want %.4f", out, got, c, want)
			}
		}
	}
}

// Where pages are lost there is silence of their length, so that all else
// stays in its place, whether it is read through or sought.
func TestLostPages(t *testing.T) {
	data := load(t, "stereo.opus")
	full := readAll(t, open(t, bytes.NewReader(data)), 512)
	pages := split(data)
	skip := int(binary.LittleEndian.Uint16(pages[0][28+10:]))
	end := func(i int) int { return int(binary.LittleEndian.Uint64(pages[i][6:])) - skip }
	for name, lost := range map[string][]int{
		"one": {5}, "two": {5, 6}, "two apart": {4, 8}, "one before the last": {len(pages) - 2},
	} {
		damaged := slices.Clone(pages)
		for _, i := range lost {
			damaged[i] = slices.Clone(pages[i])
			damaged[i][100] ^= 1
		}
		data := slices.Concat(damaged...)
		r := open(t, bytes.NewReader(data))
		got := readAll(t, r, 512)
		if n, _ := r.Frames(); len(got) != len(full) || n != int64(len(full)/2) {
			t.Fatalf("%s: read %d frames of %d, want %d", name, len(got)/2, n, len(full)/2)
		}
		if !slices.Equal(got, readAll(t, open(t, stream(data)), 77)) {
			t.Errorf("%s: differs as a stream", name)
		}
		// The packet that goes on into a lost page, or out of one, is lost too.
		const packet, settle = 960, 4800
		for _, i := range lost {
			if v := got[2*(end(i-1)+packet) : 2*(end(i)-packet)]; slices.ContainsFunc(v, func(v float32) bool { return v != 0 }) {
				t.Errorf("%s: no silence for page %d", name, i)
			}
			from, to := end(i)+packet+settle, len(full)/2
			for _, j := range lost {
				if j > i {
					to = min(to, end(j-1)-packet)
				}
			}
			for k := 2 * from; k < 2*to; k++ {
				if math.Abs(float64(got[k]-full[k])) > 0.05 { // the decoder settles for longer
					t.Fatalf("%s: differs at frame %d after page %d, which ends at %d: %v, want %v", name, k/2, i, end(i), got[k], full[k])
				}
			}
		}
		for _, to := range []int{0, end(lost[0]-1) + 2000, min(end(lost[0])+10000, 57040), 57040} {
			if err := r.SeekFrame(context.Background(), int64(to)); err != nil {
				t.Fatal(err)
			}
			after := readAll(t, r, 333)
			if len(after) != len(full)-2*to {
				t.Fatalf("%s: %d frames after a seek to %d, want %d", name, len(after)/2, to, len(full)/2-to)
			}
			for k := range after {
				if math.Abs(float64(after[k]-got[2*to+k])) > 0.01 {
					t.Fatalf("%s: differs %d frames after a seek to %d", name, k/2, to)
				}
			}
		}
	}
}

// No audio is lost with the tags.
func TestLostTags(t *testing.T) {
	data := load(t, "stereo.opus")
	full := readAll(t, open(t, bytes.NewReader(data)), 512)
	pages := split(slices.Clone(data))
	pages[1][40] ^= 1
	for _, data := range [][]byte{slices.Concat(pages...), slices.Concat(pages[0], slices.Concat(pages[2:]...))} {
		r := open(t, bytes.NewReader(data))
		if got := readAll(t, r, 512); !slices.Equal(got, full) {
			t.Errorf("read %d frames, want %d", len(got)/2, len(full)/2)
		}
		if err := r.SeekFrame(context.Background(), 0); err != nil {
			t.Fatal(err)
		}
		if got := readAll(t, r, 512); !slices.Equal(got, full) {
			t.Errorf("read %d frames after a seek, want %d", len(got)/2, len(full)/2)
		}
		if got := readAll(t, open(t, stream(data)), 512); !slices.Equal(got, full) {
			t.Errorf("read %d frames as a stream, want %d", len(got)/2, len(full)/2)
		}
	}
}

// looped is a file that goes through the audio of stereo.opus so many times.
func looped(t *testing.T, loops int) []byte {
	const step = 60000
	pages := split(load(t, "stereo.opus"))
	long := slices.Concat(pages[:2]...)
	seq := uint32(2)
	for i := range uint64(loops) {
		for _, p := range pages[2:] {
			p = slices.Clone(p)
			if i < uint64(loops)-1 {
				p[5] &^= 4
			}
			binary.LittleEndian.PutUint64(p[6:], binary.LittleEndian.Uint64(p[6:])+i*step)
			binary.LittleEndian.PutUint32(p[18:], seq)
			seq++
			long = append(long, sum(p)...)
		}
	}
	return long
}

// Of joined files the first is read, also if they share a serial number.
func TestJoinedFiles(t *testing.T) {
	short, long, longer := load(t, "stereo.opus"), looped(t, 60), looped(t, 100)
	for name, files := range map[string][2][]byte{
		"short, short": {short, short},
		"short, long":  {short, long},
		"long, short":  {long, short},
		"long, longer": {long, longer},
		"longer, long": {longer, long},
		"long, long":   {long, long},
	} {
		want, _ := open(t, bytes.NewReader(files[0])).Frames()
		r := open(t, bytes.NewReader(slices.Concat(files[0], files[1])))
		if got, _ := r.Frames(); got != want {
			t.Errorf("%s: %d frames, want %d", name, got, want)
		}
		if err := r.SeekFrame(context.Background(), want-1000); err != nil {
			t.Fatal(err)
		}
		if got := readAll(t, r, 512); len(got) != 2000 {
			t.Errorf("%s: %d frames after a seek, want 1000", name, len(got)/2)
		}
	}
}

// endless is data that goes on with junk, and cancels after some reads of it.
type endless struct {
	data   io.Reader
	junk   []byte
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
	return copy(p, e.junk), nil
}

func TestCancelInJunk(t *testing.T) {
	data := load(t, "stereo.opus")
	pages := split(data)
	for name, junk := range map[string][]byte{"zeros": make([]byte, 4096), "other stream": pages[0]} {
		if name == "other stream" {
			junk = slices.Clone(junk)
			junk[5] = 0
			binary.LittleEndian.PutUint32(junk[14:], 777)
			sum(junk)
		}
		ctx, cancel := context.WithCancel(context.Background())
		e := &endless{data: bytes.NewReader(slices.Concat(pages[:len(pages)-1]...)), junk: junk, cancel: cancel}
		r := open(t, e)
		buf := make([]float32, 8192)
		var err error
		for err == nil {
			_, err = r.ReadFrames(ctx, buf)
		}
		if !errors.Is(err, context.Canceled) || e.reads > 40 {
			t.Errorf("%s: %v after %d reads", name, err, e.reads)
		}
		// It goes on where it was.
		for err = nil; err == nil; {
			_, err = r.ReadFrames(context.Background(), buf)
		}
		if err != io.EOF {
			t.Errorf("%s: %v after the cancel", name, err)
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

func TestFailedSeekFromTheEnd(t *testing.T) {
	f := &flaky{Reader: bytes.NewReader(load(t, "stereo.opus"))}
	r := open(t, f)
	readAll(t, r, 512)
	f.broken = true
	if err := r.SeekFrame(context.Background(), 1000); err == nil {
		t.Fatal("the seek succeeded")
	}
	if _, err := r.ReadFrames(context.Background(), make([]float32, 16)); err == nil || err == io.EOF {
		t.Errorf("ReadFrames after a failed seek: %v", err)
	}
	f.broken = false
	if err := r.SeekFrame(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	if got := len(readAll(t, r, 512)) / 2; got != fixtures[0].frames-1000 {
		t.Errorf("%d frames after another seek", got)
	}
}

func TestCraftedFiles(t *testing.T) {
	pages := split(load(t, "stereo.opus"))
	at := func(granule uint64) []byte {
		p := slices.Clone(pages[2])
		binary.LittleEndian.PutUint64(p[6:], granule)
		return slices.Concat(pages[0], pages[1], sum(p), slices.Concat(pages[3:]...))
	}
	for name, data := range map[string][]byte{
		"a granule near the limit": at(math.MaxInt64 - 5),
		"false pages":              slices.Concat(pages[0], bytes.Repeat([]byte("OggS\x00\xff\xff\xff\xff\xff\xff\xff\xff"), 200_000)),
	} {
		for _, src := range []io.Reader{bytes.NewReader(data), stream(data)} {
			start := time.Now()
			if _, err := opus.NewReader(src); !errors.Is(err, opus.ErrInvalid) {
				t.Errorf("%s: %v", name, err)
			}
			if d := time.Since(start); d > time.Second {
				t.Errorf("%s: took %v", name, d)
			}
		}
	}
	r := open(t, bytes.NewReader(at(1<<63+5))) // negative
	if n, _ := r.Frames(); n != int64(fixtures[0].frames) {
		t.Errorf("%d frames with a negative granule", n)
	}
}

func TestErrors(t *testing.T) {
	data := load(t, "stereo.opus")
	for name, tc := range map[string]struct {
		r    io.Reader
		want error
	}{
		"nil":               {nil, opus.ErrInvalid},
		"empty":             {bytes.NewReader(nil), opus.ErrInvalid},
		"no Ogg":            {bytes.NewReader([]byte("not an ogg file")), opus.ErrInvalid},
		"half a page":       {bytes.NewReader(data[:20]), opus.ErrInvalid},
		"only a head":       {bytes.NewReader(split(data)[0]), opus.ErrInvalid},
		"no such stream":    {bytes.NewReader(header(t, 21, 9)), opus.ErrInvalid},
		"no streams":        {bytes.NewReader(header(t, 19, 0)), opus.ErrInvalid},
		"more coupled":      {bytes.NewReader(header(t, 20, 5)), opus.ErrInvalid},
		"too many channels": {bytes.NewReader(header(t, 19, 255)), opus.ErrInvalid},
		"too many streams":  {bytes.NewReader(header(t, 19, 9)), opus.ErrUnsupported},
		"half a mapping":    {bytes.NewReader(cutHeader(t)), opus.ErrInvalid},
		"ambisonics":        {bytes.NewReader(header(t, 18, 2)), opus.ErrUnsupported},
	} {
		if _, err := opus.NewReader(tc.r); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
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
}

func TestPlays(t *testing.T) {
	data := load(t, "stereo.opus")
	clip, err := ggau.Decode(context.Background(), open(t, bytes.NewReader(data)))
	if err != nil || clip.Frames() != fixtures[0].frames {
		t.Fatalf("Decode: %v, %v", clip, err)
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

// Whatever a file holds, reading it ends and samples are finite.
func TestHomunOpusTamper(t *testing.T) {
	files := [][]byte{load(t, "stereo.opus"), load(t, "mono.opus"), load(t, "surround.opus")}
	homun.Check(t, func(t *homun.T) {
		pages := split(slices.Clone(files[t.Draw("file", gen.IntRange(0, 2))]))
		for range t.Draw("changes", gen.IntRange(1, 6)) {
			p := pages[t.Draw("page", gen.IntRange(0, len(pages)-1))]
			p[t.Draw("at", gen.IntRange(0, len(p)-1))] = byte(t.Draw("value", gen.IntRange(0, 255)))
			if t.Draw("sum", gen.Bool()) {
				sum(p) // or the page is passed over
			}
		}
		data := slices.Concat(pages...)
		data = data[:t.Draw("size", gen.IntRange(0, len(data)))]
		for _, src := range []io.Reader{bytes.NewReader(data), stream(data)} {
			r, err := opus.NewReader(src)
			if err != nil {
				continue
			}
			ch := r.Format().Channels
			buf := make([]float32, 4096*ch)
			read := func() {
				for range 50_000 { // up to 10 minutes of silence for each change
					n, err := r.ReadFrames(context.Background(), buf)
					for _, v := range buf[:n*ch] {
						t.Always("finite", v-v == 0)
					}
					if err != nil {
						return
					}
				}
				t.Always("ends", false)
			}
			if r.CanSeek() {
				n, _ := r.Frames()
				_ = r.SeekFrame(context.Background(), n/2)
				read()
				_ = r.SeekFrame(context.Background(), 0)
			}
			read()
		}
	}, homun.WithChecks(300))
}

// A page of another stream may come between the head and the tags. The tags are
// still not taken for audio, which would move the start to 0.
func TestOtherStreamBeforeTags(t *testing.T) {
	const cut = 48000 * 3600 // the file starts within a longer one
	pages := split(load(t, "stereo.opus"))
	full := readAll(t, open(t, bytes.NewReader(slices.Concat(pages...))), 512)
	other := slices.Clone(pages[2])
	other[5] = 2
	binary.LittleEndian.PutUint64(other[6:], 0)
	binary.LittleEndian.PutUint32(other[14:], 777)
	data := slices.Concat(pages[0], sum(other), pages[1])
	for _, p := range pages[2:] {
		p = slices.Clone(p)
		binary.LittleEndian.PutUint64(p[6:], binary.LittleEndian.Uint64(p[6:])+cut)
		data = append(data, sum(p)...)
	}
	r := open(t, bytes.NewReader(data))
	if n, _ := r.Frames(); n != int64(len(full)/2) {
		t.Errorf("%d frames, want %d", n, len(full)/2)
	}
	if got := readAll(t, r, 512); !slices.Equal(got, full) {
		t.Errorf("read %d frames, want %d", len(got)/2, len(full)/2)
	}
	if got := readAll(t, open(t, stream(data)), 512); !slices.Equal(got, full) {
		t.Errorf("read %d frames as a stream, want %d", len(got)/2, len(full)/2)
	}
}
