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
	written int64
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	t.written += int64(n)
	if n >= t.max {
		t.buf = append(t.buf[:0], p[n-t.max:]...)
		return n, nil
	}
	if len(t.buf)+n > 2*t.max {
		keep := t.max - n
		copy(t.buf, t.buf[len(t.buf)-keep:])
		t.buf = t.buf[:keep]
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

// String returns the tail, from its first whole line once earlier output was dropped.
func (t *tailBuffer) String() string {
	b := t.buf
	if len(b) > t.max {
		b = b[len(b)-t.max:]
	}
	if int64(len(b)) == t.written {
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
