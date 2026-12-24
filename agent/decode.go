package agent

import (
	"io"
	"unicode/utf8"
)

// decoder converts console output to UTF-8. Console programs write in the
// OEM code page, some in UTF-8; it decides for whole lines, so characters are
// not cut in the middle.
type decoder struct {
	w   io.Writer
	buf []byte
}

func newDecoder(w io.Writer) *decoder { return &decoder{w: w} }

func (d *decoder) Write(p []byte) (int, error) {
	d.buf = append(d.buf, p...)
	end := 0
	for i := len(d.buf) - 1; i >= 0; i-- {
		if d.buf[i] == '\n' || d.buf[i] == '\r' {
			end = i + 1
			break
		}
	}
	if end == 0 && ascii(d.buf) {
		end = len(d.buf) // prompts and progress
	}
	if end == 0 && len(d.buf) < 64<<10 {
		return len(p), nil
	}
	if end == 0 {
		end = len(d.buf)
	}
	err := d.emit(d.buf[:end])
	d.buf = append(d.buf[:0], d.buf[end:]...)
	return len(p), err
}

func ascii(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return false
		}
	}
	return true
}

func (d *decoder) emit(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if !utf8.Valid(b) {
		b = oemToUTF8(b)
	}
	_, err := d.w.Write(b)
	return err
}

func (d *decoder) flush() {
	d.emit(d.buf)
	d.buf = nil
}
