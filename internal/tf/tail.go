package tf

import "bytes"

// maxCapturedOutput bounds the output a command or hook keeps for its result.
const maxCapturedOutput = 1 << 20

// tailBuffer keeps the last max bytes written, compacting in place at twice max.
type tailBuffer struct {
	max     int
	buf     []byte
	midLine bool
	written int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	t.written += n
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

// String returns the tail from its first whole line once output was dropped, with the snippet lines that lead it masked, or nothing if it holds none.
func (t *tailBuffer) String() string {
	b, midLine := t.buf, t.midLine
	if len(b) > t.max {
		midLine = b[len(b)-t.max-1] != '\n'
		b = b[len(b)-t.max:]
	}
	if t.written == len(b) {
		return string(b)
	}
	if midLine {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			return ""
		}
		b = b[i+1:]
	}
	masked, _ := maskSnippetLines(string(b), SnippetMasker{quoting: true})
	return masked
}
