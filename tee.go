package ggau

import "errors"

// Tee returns a Sink that passes everything on to each of the given ones, such
// as a file and the waveform on screen. If one of them fails, so does the
// whole, but only after all have received the same audio.
func Tee(sinks ...Sink) Sink { return tee(sinks) }

type tee []Sink

func (t tee) Start(f Format) error {
	return t.all(func(s Sink) error { return s.Start(f) })
}

func (t tee) WriteBlock(b Block) error {
	return t.all(func(s Sink) error { return s.WriteBlock(b) })
}

func (t tee) Close() error { return t.all(Sink.Close) }

func (t tee) all(do func(Sink) error) error {
	var errs []error
	for _, s := range t {
		if err := do(s); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
