package tf

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTailBuffer(t *testing.T) {
	tests := []struct {
		name   string
		max    int
		writes []string
		want   string
	}{
		{name: "under the limit", max: 16, writes: []string{"plan\n", "apply\n"}, want: "plan\napply\n"},
		{name: "exactly the limit", max: 8, writes: []string{"abc\n", "def\n"}, want: "abc\ndef\n"},
		{name: "small writes past the limit", max: 8, writes: []string{"abc\n", "abc\n", "abc\n", "abc\n", "abc\n"}, want: "abc\nabc\n"},
		{name: "one write past the limit", max: 4, writes: []string{"0123456789\nab\n"}, want: "ab\n"},
		{name: "drops the partial first line", max: 12, writes: []string{"first line\n", "second\n", "third\n"}, want: "third\n"},
		{name: "keeps a line cut at its start", max: 12, writes: []string{"aaaa\n", "Error: x\n", "y\n"}, want: "Error: x\ny\n"},
		{name: "keeps a whole first line at the limit", max: 11, writes: []string{"trace\n", "Error: x\n", "y\n"}, want: "Error: x\ny\n"},
		{name: "keeps a whole first line from one write", max: 11, writes: []string{"trace\nError: x\ny\n"}, want: "Error: x\ny\n"},
		{name: "keeps a whole first line after a write of the limit", max: 4, writes: []string{"ab\n", "cde\n"}, want: "cde\n"},
		{name: "keeps a whole first line after compacting", max: 4, writes: []string{"a\n", "b\n", "c\n", "d\n", "e\n"}, want: "d\ne\n"},
		{name: "drops a partial first line after compacting", max: 4, writes: []string{"abc\n", "de\n", "fg\n"}, want: "fg\n"},
		{name: "drops a cut line with no newline", max: 4, writes: []string{"0123456789"}, want: ""},
		{name: "drops a cut line with no newline after small writes", max: 8, writes: []string{"abcd", "abcd", "abcd", "abcd", "abcd"}, want: ""},
		{name: "drops a cut secret with no newline", max: 8, writes: []string{"token=s3cr3t-value", "x"}, want: ""},
		{name: "drops a partial UTF-8 sequence", max: 4, writes: []string{"x│ab"}, want: ""},
		{name: "masks a leading snippet line once its reference is dropped", max: 24, writes: []string{"  on a.tfvars line 1:\n", "   1: k = \"v-1234\"\n", "Done\n"}, want: "   1: ***\nDone\n"},
		{name: "masks leading bordered snippet lines", max: 37, writes: []string{"xxxx\n│    2: k = \"v\"\n│    3: s\n│ \n"}, want: "│    2: ***\n│    3: ***\n│ \n"},
		{name: "keeps numbered lines past the leading snippet", max: 20, writes: []string{"pad\n", "   1: a\nx\n   2: b\n"}, want: "   1: ***\nx\n   2: b\n"},
		{name: "keeps leading numbered lines when nothing was dropped", max: 32, writes: []string{"   1: k = \"v-1234\"\n"}, want: "   1: k = \"v-1234\"\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &tailBuffer{max: tt.max}
			for _, w := range tt.writes {
				n, err := b.Write([]byte(w))
				require.NoError(t, err)
				assert.Equal(t, len(w), n)
				assert.LessOrEqual(t, len(b.buf), 2*tt.max)
			}
			assert.Equal(t, tt.want, b.String())
		})
	}
}

func TestTailBufferStaysBoundedOverManyWrites(t *testing.T) {
	b := &tailBuffer{max: 1 << 10}
	line := []byte(strings.Repeat("x", 99) + "\n")
	for range 100_000 {
		_, _ = b.Write(line)
		require.LessOrEqual(t, cap(b.buf), 4<<10)
	}
	_, _ = b.Write([]byte("Error: last\n"))
	got := b.String()
	assert.LessOrEqual(t, len(got), 1<<10)
	assert.True(t, strings.HasSuffix(got, "\nError: last\n"))
	assert.True(t, strings.HasPrefix(got, strings.Repeat("x", 99)+"\n"))
}
