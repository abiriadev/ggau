package aac

import (
	"bufio"
	"io"
)

// input is a file that is read mostly in order.
type input struct {
	r  io.Reader
	s  io.Seeker // nil if it cannot seek
	br *bufio.Reader
	at int64 // the offset of what br returns next
}

func newInput(r io.Reader) *input {
	in := &input{r: r, br: bufio.NewReaderSize(r, 64<<10)}
	if s, ok := r.(io.Seeker); ok {
		if at, err := s.Seek(0, io.SeekCurrent); err == nil {
			in.s, in.at = s, at
		}
	}
	return in
}

// size is the offset of the file's end.
func (in *input) size() (int64, error) {
	end, err := in.s.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	if end < in.at {
		return 0, invalid("a size of %d bytes", end)
	}
	return end, in.jump(in.at)
}

// jump goes to an offset whatever is buffered.
func (in *input) jump(to int64) error {
	if _, err := in.s.Seek(to, io.SeekStart); err != nil {
		return err
	}
	in.br.Reset(in.r)
	in.at = to
	return nil
}

// seek goes to an offset, by reading on if it is near.
func (in *input) seek(to int64) error {
	if n := to - in.at; n >= 0 && n <= int64(in.br.Buffered()) {
		return in.skip(int(n))
	}
	return in.jump(to)
}

func (in *input) skip(n int) error {
	n, err := in.br.Discard(n)
	in.at += int64(n)
	return err
}

// ended reports whether an error only tells that there is no more.
func ended(err error) bool { return err == io.EOF || err == io.ErrUnexpectedEOF }

// read fills b.
func (in *input) read(b []byte) error {
	n, err := io.ReadFull(in.br, b)
	in.at += int64(n)
	return err
}
