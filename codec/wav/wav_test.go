package wav

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/iotest"

	"github.com/ironpark/ggau"
)

var ctx = context.Background()

// stream hides every method but Read or Write.
type stream struct{ io.ReadWriter }

func chunk(id string, body []byte) []byte {
	b := le.AppendUint32([]byte(id), uint32(len(body)))
	b = append(b, body...)
	if len(body)%2 == 1 {
		b = append(b, 0)
	}
	return b
}

func riff(chunks ...[]byte) []byte {
	body := append([]byte("WAVE"), bytes.Join(chunks, nil)...)
	return append(le.AppendUint32([]byte("RIFF"), uint32(len(body))), body...)
}

func fmtChunk(tag, channels int, rate uint32, block, bits int, extra ...byte) []byte {
	b := le.AppendUint16(nil, uint16(tag))
	b = le.AppendUint16(b, uint16(channels))
	b = le.AppendUint32(b, rate)
	b = le.AppendUint32(b, rate*uint32(block))
	b = le.AppendUint16(b, uint16(block))
	b = le.AppendUint16(b, uint16(bits))
	return chunk("fmt ", append(b, extra...))
}

func extensible(tag, channels, block, bits, valid int) []byte {
	ext := le.AppendUint16(nil, 22)
	ext = le.AppendUint16(ext, uint16(valid))
	ext = le.AppendUint32(ext, 3)
	ext = le.AppendUint16(ext, uint16(tag))
	return fmtChunk(tagExtensible, channels, 48000, block, bits, append(ext, guidTail...)...)
}

var mono16 = fmtChunk(1, 1, 48000, 2, 16)

func pcm16(v ...int16) []byte {
	var b []byte
	for _, x := range v {
		b = le.AppendUint16(b, uint16(x))
	}
	return b
}

func setSize(b []byte, id string, size uint32) []byte {
	b = slices.Clone(b)
	le.PutUint32(b[bytes.Index(b, []byte(id))+4:], size)
	return b
}

func readAll(t *testing.T, r *Reader) []float32 {
	t.Helper()
	var out []float32
	buf := make([]float32, 254*r.Format().Channels)
	for {
		n, err := r.ReadFrames(ctx, buf)
		out = append(out, buf[:n*r.Format().Channels]...)
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// both opens the file with and without seeking.
func both(t *testing.T, file []byte, fn func(t *testing.T, r *Reader)) {
	for name, src := range map[string]io.Reader{
		"seekable": bytes.NewReader(file),
		"stream":   iotest.OneByteReader(bytes.NewReader(file)),
	} {
		t.Run(name, func(t *testing.T) {
			r, err := NewReader(src)
			if err != nil {
				t.Fatal(err)
			}
			fn(t, r)
		})
	}
}

func TestReadEncodings(t *testing.T) {
	f32 := func(v ...float32) (b []byte) {
		for _, x := range v {
			b = le.AppendUint32(b, math.Float32bits(x))
		}
		return b
	}
	f64 := func(v ...float64) (b []byte) {
		for _, x := range v {
			b = le.AppendUint64(b, math.Float64bits(x))
		}
		return b
	}
	want := []float32{0, 0.5, -0.5, -1}
	pcm24 := []byte{0, 0, 0, 0, 0, 0x40, 0, 0, 0xc0, 0, 0, 0x80}
	pcm32 := []byte{0, 0, 0, 0, 0, 0, 0, 0x40, 0, 0, 0, 0xc0, 0, 0, 0, 0x80}
	for name, c := range map[string]struct {
		fmt, data []byte
		want      []float32
	}{
		"8":             {fmtChunk(1, 1, 48000, 1, 8), []byte{128, 192, 64, 0}, want},
		"16":            {mono16, pcm16(0, 1<<14, -1<<14, -1<<15), want},
		"24":            {fmtChunk(1, 1, 48000, 3, 24), pcm24, want},
		"24 in 32":      {fmtChunk(1, 1, 48000, 4, 24), pcm32, want},
		"32":            {fmtChunk(1, 1, 48000, 4, 32), pcm32, want},
		"float":         {fmtChunk(3, 1, 48000, 4, 32, 0, 0), f32(want...), want},
		"float64":       {fmtChunk(3, 1, 48000, 8, 64), f64(0, 0.5, -0.5, -1), want},
		"ext 24":        {extensible(1, 1, 3, 24, 20), pcm24, want},
		"ext float":     {extensible(3, 2, 8, 32, 32), f32(want...), want},
		"no block size": {fmtChunk(1, 1, 48000, 0, 16), pcm16(0, 1<<14), want[:2]},
		"not finite": {fmtChunk(3, 1, 48000, 8, 64),
			f64(math.NaN(), math.Inf(1), 1e300, 2), []float32{0, 0, 0, 2}},
	} {
		t.Run(name, func(t *testing.T) {
			both(t, riff(c.fmt, chunk("data", c.data)), func(t *testing.T, r *Reader) {
				n, known := r.Frames()
				if int(n) != len(c.want)/r.Format().Channels || !known {
					t.Errorf("Frames = %d, %v", n, known)
				}
				if got := readAll(t, r); !slices.Equal(got, c.want) {
					t.Errorf("got %v, want %v", got, c.want)
				}
			})
		})
	}
}

func TestReadSizes(t *testing.T) {
	data := chunk("data", pcm16(1, 2, 3))
	want := []float32{1. / 32768, 2. / 32768, 3. / 32768}
	good := riff(mono16, data)
	list := chunk("LIST", []byte("INFOabc"))
	unpadded := slices.Clone(list[:len(list)-1])

	ds64 := func(size uint64) []byte {
		b := le.AppendUint64(nil, 0)
		b = le.AppendUint64(b, size)
		return chunk("ds64", append(b, make([]byte, 12)...))
	}
	rf64 := func(id string, size uint64) []byte {
		b := setSize(riff(ds64(size), mono16, data, list), "data", unknown32)
		copy(b, id)
		return setSize(b, id, unknown32)
	}
	for name, c := range map[string]struct {
		file []byte
		want []float32
	}{
		"plain":            {good, want},
		"chunk after":      {riff(mono16, data, list), want},
		"odd chunk before": {riff(list, mono16, list, data), want},
		"missing padding":  {riff(mono16, unpadded, data), want},
		"unknown":          {setSize(setSize(good, "RIFF", unknown32), "data", unknown32), want},
		"never filled in":  {setSize(setSize(good, "RIFF", 0), "data", 0), want},
		"data size 0":      {setSize(good, "data", 0), want},
		"data too long":    {setSize(good, "data", 1<<31), want},
		"wrong RIFF size":  {setSize(good, "RIFF", 3), want},
		"cut in a frame":   {good[:len(good)-1], want[:2]},
		"partial frame":    {setSize(good, "data", 5), want[:2]},
		"empty":            {riff(mono16, chunk("data", nil)), nil},
		"empty with LIST":  {riff(mono16, chunk("data", nil), list), nil},
		"RF64":             {rf64("RF64", 6), want},
		"BW64":             {rf64("BW64", 6), want},
		"RF64 too long":    {rf64("RF64", 1<<62)[:len(good)+36], want},
	} {
		t.Run(name, func(t *testing.T) {
			both(t, c.file, func(t *testing.T, r *Reader) {
				if got := readAll(t, r); !slices.Equal(got, c.want) {
					t.Errorf("got %v, want %v", got, c.want)
				}
				if n, known := r.Frames(); !known || int(n) != len(c.want) {
					t.Errorf("Frames = %d, %v after the end", n, known)
				}
			})
		})
	}
}

func TestReadErrors(t *testing.T) {
	data := chunk("data", pcm16(1, 2))
	guid := extensible(1, 1, 2, 16, 16)
	guid[len(guid)-1]++
	for name, c := range map[string]struct {
		file []byte
		want error
	}{
		"nothing":      {nil, ErrInvalid},
		"text":         {[]byte("this is not a sound"), ErrInvalid},
		"AVI":          {[]byte("RIFF\x04\x00\x00\x00AVI "), ErrInvalid},
		"RIFX":         {[]byte("RIFX\x04\x00\x00\x00WAVE"), ErrUnsupported},
		"header only":  {riff(), ErrInvalid},
		"no data":      {riff(mono16), ErrInvalid},
		"no format":    {riff(data), ErrInvalid},
		"cut format":   {riff(mono16)[:30], ErrInvalid},
		"short format": {riff(chunk("fmt ", make([]byte, 14)), data), ErrInvalid},
		"huge chunk":   {setSize(riff(chunk("junk", nil), mono16, data), "junk", 1<<32-2), ErrInvalid},
		"0 channels":   {riff(fmtChunk(1, 0, 48000, 2, 16), data), ErrInvalid},
		"6 channels":   {riff(fmtChunk(1, 6, 48000, 12, 16), data), ErrUnsupported},
		"0 Hz":         {riff(fmtChunk(1, 1, 0, 2, 16), data), ErrInvalid},
		"4 GHz":        {riff(fmtChunk(1, 1, 4e9, 2, 16), data), ErrUnsupported},
		"0 bits":       {riff(fmtChunk(1, 1, 48000, 2, 0), data), ErrUnsupported},
		"64-bit PCM":   {riff(fmtChunk(1, 1, 48000, 8, 64), data), ErrUnsupported},
		"16-bit float": {riff(fmtChunk(3, 1, 48000, 2, 16), data), ErrUnsupported},
		"MP3":          {riff(fmtChunk(0x55, 2, 48000, 1, 16), data), ErrUnsupported},
		"other GUID":   {riff(guid, data), ErrUnsupported},
		"then 0 bits":  {riff(mono16, fmtChunk(1, 1, 48000, 2, 0), data), ErrUnsupported},
		"then float16": {riff(fmtChunk(3, 1, 48000, 8, 64), fmtChunk(3, 1, 48000, 2, 16), data), ErrUnsupported},
	} {
		for _, src := range []io.Reader{bytes.NewReader(c.file), stream{bytes.NewBuffer(c.file)}} {
			if _, err := NewReader(src); !errors.Is(err, c.want) {
				t.Errorf("%s: got %v, want %v", name, err, c.want)
			}
		}
	}
	broken := errors.New("broken")
	if _, err := NewReader(iotest.ErrReader(broken)); !errors.Is(err, broken) {
		t.Errorf("read error became %v", err)
	}
}

func TestReadFailure(t *testing.T) {
	broken := errors.New("broken")
	file := riff(mono16, chunk("data", pcm16(1, 2, 3, 4)))
	r, err := NewReader(io.MultiReader(bytes.NewReader(file[:len(file)-3]), iotest.ErrReader(broken)))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{2, 0} {
		if n, err := r.ReadFrames(ctx, make([]float32, 8)); n != want || !errors.Is(err, broken) {
			t.Errorf("got %d, %v", n, err)
		}
	}
}

func TestSeek(t *testing.T) {
	v := make([]int16, 20000)
	for i := range v {
		v[i] = int16(i)
	}
	file := riff(fmtChunk(1, 2, 48000, 4, 16), chunk("data", pcm16(v...)), chunk("LIST", make([]byte, 50)))
	// The file may start in the middle of the source.
	src := bytes.NewReader(append([]byte("before"), file...))
	src.Seek(6, io.SeekStart)
	r, err := NewReader(src)
	if err != nil {
		t.Fatal(err)
	}
	dst := make([]float32, 4)
	for _, at := range []int64{9999, 0, 5000, 1, 9998} {
		if err := r.SeekFrame(ctx, at); err != nil {
			t.Fatal(err)
		}
		n, err := r.ReadFrames(ctx, dst)
		if n == 0 || dst[0] != float32(2*at)/32768 || (n == 1) != (at == 9999) {
			t.Errorf("at %d: %d frames, %v, %v", at, n, dst, err)
		}
	}
	if err := r.SeekFrame(ctx, math.MaxInt64); err != nil {
		t.Error(err)
	}
	if n, err := r.ReadFrames(ctx, dst); n != 0 || err != io.EOF {
		t.Errorf("past the end: %d, %v", n, err)
	}
	if err := r.SeekFrame(ctx, 0); err != nil {
		t.Error(err)
	}
	if n, err := r.ReadFrames(ctx, dst); n != 2 || err != nil {
		t.Errorf("back from the end: %d, %v", n, err)
	}
	if r.SeekFrame(ctx, -1) == nil {
		t.Error("a negative frame was accepted")
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := r.SeekFrame(canceled, 0); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	if _, err := r.ReadFrames(canceled, dst); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}

	r, _ = NewReader(stream{bytes.NewBuffer(file)})
	if err := r.SeekFrame(ctx, 0); !errors.Is(err, ErrUnsupported) {
		t.Errorf("seek in a stream: %v", err)
	}
}

func TestPipe(t *testing.T) { // an *os.File has Seek, but a pipe fails it
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	w := NewWriter(pw)
	if err := errors.Join(w.Start(ggau.Format{SampleRate: 8000, Channels: 1}),
		w.WriteBlock(ggau.Block{Samples: []float32{0.5, -0.5}}), w.Close(), pw.Close()); err != nil {
		t.Fatal(err)
	}
	r, err := NewReader(pr)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, r); !slices.Equal(got, []float32{0.5, -0.5}) {
		t.Error(got)
	}
}

func TestRoundTrip(t *testing.T) {
	src := []float32{0, 0.25, -0.75, 0.123456789, 1, -1, 1.5, -2, 1. / 32768, -1. / 65536, 0.3}
	for _, enc := range []Encoding{PCM16, PCM24, Float32} {
		for _, ch := range []int{1, 2} {
			for _, seekable := range []bool{true, false} {
				f, err := os.Create(filepath.Join(t.TempDir(), "a.wav"))
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				var out io.Writer = f
				if !seekable {
					out = stream{f}
				}
				in := src[:len(src)/ch*ch]
				w := NewWriter(out, As(enc))
				format := ggau.Format{SampleRate: 44100, Channels: ch}
				if err := errors.Join(w.Start(format), w.WriteBlock(ggau.Block{Samples: in[:4]}),
					w.WriteBlock(ggau.Block{Samples: in[4:]}), w.Close()); err != nil {
					t.Fatal(err)
				}
				file, err := os.ReadFile(f.Name())
				if err != nil {
					t.Fatal(err)
				}
				if len(file)%2 != 0 {
					t.Errorf("%v: odd file size %d", enc, len(file))
				}
				if size := le.Uint32(file[4:]); seekable && int(size) != len(file)-8 || !seekable && size != unknown32 {
					t.Errorf("%v: RIFF size %d of %d", enc, size, len(file))
				}
				r, err := NewReader(bytes.NewReader(file))
				if err != nil {
					t.Fatal(err)
				}
				if r.Format() != format {
					t.Errorf("format %v", r.Format())
				}
				step := []float64{1. / (1 << 15), 1. / (1 << 23), 0}[enc]
				got := readAll(t, r)
				if len(got) != len(in) {
					t.Fatalf("%v: %d samples, want %d", enc, len(got), len(in))
				}
				for i, v := range in {
					want := float64(v)
					if enc != Float32 {
						want = max(-1, min(1-step, want))
					}
					if math.Abs(float64(got[i])-want) > step/2 {
						t.Errorf("%v: sample %d is %v, want %v", enc, i, got[i], want)
					}
				}
			}
		}
	}
}

// Every 16-bit value must survive reading and writing.
func TestPCM16Exact(t *testing.T) {
	var v []int16
	for i := math.MinInt16; i <= math.MaxInt16; i++ {
		v = append(v, int16(i))
	}
	data := pcm16(v...)
	src, dst := make([]float32, len(v)), make([]byte, len(data))
	decode16(src, data)
	(&Writer{}).encode(dst, src)
	if !bytes.Equal(dst, data) {
		t.Error("values changed")
	}
}

func TestGaps(t *testing.T) {
	for _, skip := range []bool{false, true} {
		var out bytes.Buffer
		w := NewWriter(&out)
		if skip {
			w = NewWriter(&out, SkipGaps())
		}
		if err := errors.Join(w.Start(ggau.Format{SampleRate: 48000, Channels: 2}),
			w.WriteBlock(ggau.Block{Samples: []float32{0.5, 0.5}, Frame: 3, Gap: 3}),
			w.WriteBlock(ggau.Block{Samples: []float32{0.25, 0.25}, Frame: 40004, Gap: 40000}),
			w.Close()); err != nil {
			t.Fatal(err)
		}
		r, err := NewReader(&out)
		if err != nil {
			t.Fatal(err)
		}
		got := readAll(t, r)
		if skip {
			if !slices.Equal(got, []float32{0.5, 0.5, 0.25, 0.25}) {
				t.Error(got)
			}
			continue
		}
		if len(got) != 2*40005 || got[2*3] != 0.5 || got[2*40004] != 0.25 {
			t.Errorf("%d samples", len(got))
		}
	}
}

// sparse is a file that keeps only its first bytes and its length.
type sparse struct {
	head    [256]byte
	at, end int64
}

func (s *sparse) Write(b []byte) (int, error) {
	if s.at < int64(len(s.head)) {
		copy(s.head[s.at:], b)
	}
	s.at += int64(len(b))
	s.end = max(s.end, s.at)
	return len(b), nil
}

func (s *sparse) Read(b []byte) (int, error) {
	if s.at >= s.end {
		return 0, io.EOF
	}
	n := int(min(int64(len(b)), s.end-s.at))
	clear(b[:n])
	if s.at < int64(len(s.head)) {
		copy(b[:n], s.head[s.at:])
	}
	s.at += int64(n)
	return n, nil
}

func (s *sparse) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		off += s.at
	case io.SeekEnd:
		off += s.end
	}
	s.at = off
	return off, nil
}

func TestRF64(t *testing.T) {
	// The header takes 80 bytes, 72 of which count towards the RIFF size.
	most := int64(unknown32-1-72) / 2 // frames that still fit RIFF
	for _, c := range []struct {
		frames int64
		id     string
	}{{most, "RIFF"}, {most + 1, "RF64"}, {3 << 30, "RF64"}} {
		f := &sparse{}
		w := NewWriter(f)
		if err := errors.Join(w.Start(ggau.Format{SampleRate: 48000, Channels: 1}),
			w.WriteBlock(ggau.Block{Gap: c.frames}), w.Close()); err != nil {
			t.Fatal(err)
		}
		if f.end != 80+2*c.frames || f.at != f.end {
			t.Errorf("file of %d bytes, left at %d", f.end, f.at)
		}
		if id := string(f.head[:4]); id != c.id {
			t.Errorf("%d frames: %s, want %s", c.frames, id, c.id)
		}
		f.at = 0
		r, err := NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := r.Frames(); n != c.frames {
			t.Errorf("read back %d frames, want %d", n, c.frames)
		}
		f.at = 0
		r, err = NewReader(struct{ io.Reader }{f})
		if err != nil {
			t.Fatal(err)
		}
		if n, known := r.Frames(); n != c.frames || !known {
			t.Errorf("stream says %d frames, want %d", n, c.frames)
		}
	}
}

// The file must open even if the recording never got to Close.
func TestCrash(t *testing.T) {
	f := &sparse{}
	w := NewWriter(f, As(Float32))
	if err := errors.Join(w.Start(ggau.Format{SampleRate: 48000, Channels: 1}),
		w.WriteBlock(ggau.Block{Gap: 1000})); err != nil {
		t.Fatal(err)
	}
	f.at = 0
	r, err := NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	if n, known := r.Frames(); n != 1000 || !known {
		t.Errorf("%d frames, %v", n, known)
	}
}

// full is a file on a disk that fills up; what exists can be overwritten.
type full struct {
	sparse
	limit int64
}

var errFull = errors.New("disk full")

func (f *full) Write(b []byte) (int, error) {
	n := int(max(0, min(int64(len(b)), f.limit-f.at)))
	f.sparse.Write(b[:n])
	if n < len(b) {
		return n, errFull
	}
	return n, nil
}

func TestDiskFull(t *testing.T) {
	f := &full{limit: 80 + 101}
	w := NewWriter(f)
	if err := w.Start(ggau.Format{SampleRate: 48000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the failure lasts, so no half frame ends up in the middle
		if err := w.WriteBlock(ggau.Block{Samples: make([]float32, 100)}); !errors.Is(err, errFull) {
			t.Error(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Error(err)
	}
	if size := le.Uint32(f.head[76:]); size != 100 {
		t.Errorf("data size %d, want 100", size)
	}
}

func TestWriterMisuse(t *testing.T) {
	var out bytes.Buffer
	w := NewWriter(&out)
	if err := w.WriteBlock(ggau.Block{}); err == nil {
		t.Error("WriteBlock before Start")
	}
	if err := w.Start(ggau.Format{SampleRate: 48000, Channels: 3}); !errors.Is(err, ErrUnsupported) {
		t.Errorf("3 channels: %v", err)
	}
	if err := w.Close(); err != nil || out.Len() != 0 {
		t.Errorf("Close after a failed Start: %v, %d bytes", err, out.Len())
	}
	if err := w.WriteBlock(ggau.Block{}); err == nil {
		t.Error("WriteBlock after Close")
	}
	if err := NewWriter(&out, As(9)).Start(ggau.Format{SampleRate: 1, Channels: 1}); !errors.Is(err, ErrUnsupported) {
		t.Error(err)
	}
}

func FuzzReader(f *testing.F) {
	data := chunk("data", pcm16(1, 2, 3, 4))
	f.Add(riff(mono16, data))
	f.Add(riff(mono16, fmtChunk(3, 2, 48000, 16, 64), data))
	f.Add(riff(extensible(1, 1, 3, 24, 20), chunk("LIST", []byte("abc")), data))
	f.Add(riff(fmtChunk(3, 2, 44100, 16, 64), data))
	rf := setSize(riff(chunk("ds64", make([]byte, 28)), mono16, data), "data", unknown32)
	copy(rf, "RF64")
	f.Add(rf)
	f.Add(setSize(riff(fmtChunk(1, 1, 8000, 1, 8), data), "data", 0))
	f.Fuzz(func(t *testing.T, file []byte) {
		var got [2][]float32
		var ok [2]bool
		for i, src := range []io.Reader{bytes.NewReader(file), stream{bytes.NewBuffer(file)}} {
			r, err := NewReader(src)
			if err != nil {
				if !errors.Is(err, ErrInvalid) && !errors.Is(err, ErrUnsupported) {
					t.Fatalf("unexpected error %v", err)
				}
				continue
			}
			ok[i] = true
			if err := check(r.Format()); err != nil {
				t.Fatal(err)
			}
			got[i] = readAll(t, r)
			n, known := r.Frames()
			if !known || int(n)*r.Format().Channels != len(got[i]) || len(got[i]) > len(file) {
				t.Fatalf("Frames = %d, %v; read %d samples", n, known, len(got[i]))
			}
			if i == 0 {
				if err := r.SeekFrame(ctx, n/2); err != nil {
					t.Fatal(err)
				}
				if tail := readAll(t, r); !slices.Equal(tail, got[0][int(n/2)*r.Format().Channels:]) {
					t.Fatal("the tail differs after a seek")
				}
			}
		}
		if ok[0] != ok[1] || !slices.Equal(got[0], got[1]) {
			t.Fatal("a stream reads differently from a file")
		}
	})
}

func BenchmarkRead(b *testing.B) {
	r, err := NewReader(bytes.NewReader(riff(fmtChunk(1, 2, 48000, 4, 16), chunk("data", make([]byte, 4*48000)))))
	if err != nil {
		b.Fatal(err)
	}
	dst := make([]float32, 2*48000)
	b.ReportAllocs()
	b.SetBytes(4 * 48000)
	for b.Loop() {
		if err := r.SeekFrame(ctx, 0); err != nil {
			b.Fatal(err)
		}
		if _, err := r.ReadFrames(ctx, dst); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWrite(b *testing.B) {
	w := NewWriter(io.Discard)
	if err := w.Start(ggau.Format{SampleRate: 48000, Channels: 2}); err != nil {
		b.Fatal(err)
	}
	s := make([]float32, 2*480)
	b.ReportAllocs()
	b.SetBytes(4 * 480)
	for b.Loop() {
		if err := w.WriteBlock(ggau.Block{Samples: s}); err != nil {
			b.Fatal(err)
		}
	}
}
