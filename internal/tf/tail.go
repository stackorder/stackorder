package tf

import (
	"bytes"
	"unicode/utf8"
)

// maxCapturedOutput bounds the output a command or hook keeps for its result.
const maxCapturedOutput = 1 << 20

// tailBuffer keeps the last max bytes written, compacting in place at twice max.
type tailBuffer struct {
	max     int
	buf     []byte
	midLine bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if n >= t.max {
		switch {
		case n > t.max:
			t.midLine = p[n-t.max-1] != '\n'
		case len(t.buf) > 0:
			t.midLine = t.buf[len(t.buf)-1] != '\n'
		}
		t.buf = append(t.buf[:0], p[n-t.max:]...)
		return n, nil
	}
	if len(t.buf)+n > 2*t.max {
		keep := t.max - n
		t.midLine = t.buf[len(t.buf)-keep-1] != '\n'
		copy(t.buf, t.buf[len(t.buf)-keep:])
		t.buf = t.buf[:keep]
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

// String returns the tail, from its first whole line once earlier output was dropped.
func (t *tailBuffer) String() string {
	b, midLine := t.buf, t.midLine
	if len(b) > t.max {
		midLine = b[len(b)-t.max-1] != '\n'
		b = b[len(b)-t.max:]
	}
	if !midLine {
		return string(b)
	}
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		return string(b[i+1:])
	}
	for len(b) > 0 && !utf8.RuneStart(b[0]) {
		b = b[1:]
	}
	return string(b)
}
