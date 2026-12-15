package tf

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// Mask replaces every redacted value.
	Mask = "***"
	// MinSecretLength is the shortest extra literal NewRedactor and
	// MaskCommands act on; shorter values would mask unrelated text.
	MinSecretLength = 4
	// MaxPlanText is the cap on plan text sent to the server.
	MaxPlanText = 256 * 1024
)

const quotedValue = `"(?:[^"\\\n]|\\.)+"`

var (
	pemBegin    = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	pemEnd      = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	assignment  = regexp.MustCompile(`(?i)(\b[A-Za-z0-9_.-]*(?:password|passwd|secret|token)"?\s*[:=]\s*)` + quotedValue + `(\s*->\s*)?(` + quotedValue + `)?`)
	snippetRef  = regexp.MustCompile(`^│?\s+on (.+?) line [0-9]+(?:, in .+)?:$`)
	snippetLine = regexp.MustCompile(`^(│?\s*[0-9]+:)(.*)$`)
)

var redactions = []func(string) [][2]int{
	pemSpans,
	matchSpans(`\beyJ[A-Za-z0-9_-]{5,}\.eyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]*`),
	matchSpans(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`),
	valueSpans(`(?i)\b(?:aws_?)?secret_?access_?key"?\s*[:=]\s*"?([A-Za-z0-9/+=]{16,})`),
	matchSpans(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{30,}\b`),
	matchSpans(`\bgithub_pat_[A-Za-z0-9_]{30,}\b`),
	matchSpans(`\bxox[abprs]-[A-Za-z0-9-]{10,}`),
	valueSpans(`(?i)\b[a-z][a-z0-9+.-]*://[^\s/?#@:"]*:([^\s/?#"]+)@`),
	assignmentSpans,
	valueSpans(`\b[A-Z0-9_]*(?:PASSWORD|PASSWD|SECRET|TOKEN)=([^\s"']+)`),
}

func matchSpans(pattern string) func(string) [][2]int {
	re := regexp.MustCompile(pattern)
	return func(text string) [][2]int {
		matches := re.FindAllStringIndex(text, -1)
		spans := make([][2]int, 0, len(matches))
		for _, m := range matches {
			spans = append(spans, [2]int{m[0], m[1]})
		}
		return spans
	}
}

func valueSpans(pattern string) func(string) [][2]int {
	re := regexp.MustCompile(pattern)
	return func(text string) [][2]int {
		matches := re.FindAllStringSubmatchIndex(text, -1)
		spans := make([][2]int, 0, len(matches))
		for _, m := range matches {
			spans = append(spans, [2]int{m[2], m[3]})
		}
		return spans
	}
}

func pemSpans(text string) [][2]int {
	var spans [][2]int
	for off := 0; ; {
		begin := pemBegin.FindStringIndex(text[off:])
		if begin == nil {
			return spans
		}
		start := off + begin[1]
		end := pemEnd.FindStringIndex(text[start:])
		if end == nil {
			return append(spans, [2]int{start, len(text)})
		}
		spans = append(spans, [2]int{start, start + end[0]})
		off = start + end[1]
	}
}

func assignmentSpans(text string) [][2]int {
	var spans [][2]int
	for _, m := range assignment.FindAllStringSubmatchIndex(text, -1) {
		end := m[1]
		if m[4] >= 0 {
			end = m[4]
		}
		spans = append(spans, [2]int{m[3] + 1, end - 1})
		if m[4] >= 0 && m[6] >= 0 {
			spans = append(spans, [2]int{m[6] + 1, m[7] - 1})
		}
	}
	return spans
}

type masking struct {
	text   string
	orig   string
	lo, hi []int
	seen   map[string]bool
	found  []string
}

func (m *masking) track(text string) {
	m.text, m.orig = text, text
	m.lo, m.hi = make([]int, len(text)), make([]int, len(text))
	for i := range len(text) {
		m.lo[i], m.hi[i] = i, i+1
	}
}

func (m *masking) apply(spans [][2]int) {
	if len(spans) == 0 {
		return
	}
	slices.SortFunc(spans, func(a, b [2]int) int {
		return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(b[1], a[1]))
	})
	tracking := m.lo != nil
	var b strings.Builder
	var lo, hi []int
	pos := 0
	for i := 0; i < len(spans); {
		start, end := spans[i][0], spans[i][1]
		for i++; i < len(spans) && spans[i][0] < end; i++ {
			end = max(end, spans[i][1])
		}
		b.WriteString(m.text[pos:start])
		b.WriteString(Mask)
		if tracking {
			lo, hi = append(lo, m.lo[pos:start]...), append(hi, m.hi[pos:start]...)
			from, to := len(m.orig), len(m.orig)
			if start < len(m.text) {
				from, to = m.lo[start], m.lo[start]
			}
			if end > start {
				to = m.hi[end-1]
			}
			m.report(m.orig[from:to])
			for range len(Mask) {
				lo, hi = append(lo, from), append(hi, to)
			}
		}
		pos = end
	}
	b.WriteString(m.text[pos:])
	m.text = b.String()
	if tracking {
		m.lo, m.hi = append(lo, m.lo[pos:]...), append(hi, m.hi[pos:]...)
	}
}

func (m *masking) report(v string) {
	if v != "" && v != Mask && !m.seen[v] {
		m.seen[v] = true
		m.found = append(m.found, v)
	}
}

func maskSnippets(text string) string {
	if !strings.Contains(text, " line ") {
		return text
	}
	masked, _ := maskSnippetLines(text, SnippetMasker{})
	return masked
}

func maskSnippetLines(text string, s SnippetMasker) (string, []string) {
	lines := strings.SplitAfter(text, "\n")
	var sources []string
	for i, line := range lines {
		body, nl := strings.CutSuffix(line, "\n")
		masked, src := s.Line(body)
		if src != "" {
			sources = append(sources, src)
		}
		if nl {
			masked += "\n"
		}
		lines[i] = masked
	}
	return strings.Join(lines, ""), sources
}

// SnippetMasker masks, one line at a time, the source lines a Terraform or
// OpenTofu diagnostic quotes from any file other than a .tf, .tf.json, .tofu
// or .tofu.json configuration file, such as a var file or a backend config
// file. The zero value is ready to use.
type SnippetMasker struct {
	quoting bool
	redact  func(string) string
}

// Line returns line, which carries no newline, with the source text of a
// quoted snippet line replaced by Mask, and the source text it replaced.
func (s *SnippetMasker) Line(line string) (string, string) {
	body, cr := strings.CutSuffix(line, "\r")
	if s.quoting {
		if m := snippetLine.FindStringSubmatch(body); m != nil {
			src := strings.TrimSpace(m[2])
			if src == "" || src == Mask {
				return line, ""
			}
			out := m[1] + " " + Mask
			if cr {
				out += "\r"
			}
			return out, src
		}
	}
	m := snippetRef.FindStringSubmatch(body)
	s.quoting = m != nil && (!configFile(m[1]) || s.redact != nil && s.redact(m[1]) != m[1])
	return line, ""
}

func configFile(name string) bool {
	for _, ext := range []string{".tf", ".tf.json", ".tofu", ".tofu.json"} {
		if strings.HasSuffix(name, ext) {
			return true
		}
	}
	return false
}

// Redactor masks secrets in text bound for the server, the PR comment or the
// step summary. It is safe for concurrent use, and Redact is idempotent.
type Redactor struct {
	literals []string
}

// NewRedactor returns a Redactor that masks the built-in secret patterns and
// every extra literal of at least MinSecretLength bytes, including each line
// of a multi-line literal and its JSON-escaped form.
func NewRedactor(extra []string) *Redactor {
	seen := map[string]bool{}
	var lits []string
	add := func(s string) {
		if len(s) >= MinSecretLength && !seen[s] {
			seen[s] = true
			lits = append(lits, s)
		}
	}
	for _, s := range extra {
		add(s)
		if q := strconv.Quote(s); len(q) > 2 {
			add(q[1 : len(q)-1])
		}
		for _, line := range strings.Split(s, "\n") {
			add(strings.TrimSuffix(line, "\r"))
		}
	}
	return &Redactor{literals: lits}
}

// Redact returns text with AWS access key ids, AWS secret keys in key=value
// and JSON contexts, GitHub and Slack tokens, private key PEM blocks, JWTs,
// the password in a URL's scheme://user:password@ userinfo, quoted values
// assigned to keys ending in password, passwd, secret or token in JSON and
// HCL, the same keys in upper case KEY=value form, the source lines a
// diagnostic quotes from a file that is not configuration (see
// SnippetMasker), and every extra literal replaced by Mask. Occurrences of
// extra literals that overlap, such as two values where the end of one is the
// start of the other, are replaced together by one Mask, as is any pattern
// match the original text holds that overlaps them. It also masks
// the source lines under a configuration file whose name it masks, so that a
// second pass, which no longer sees the name, leaves them as they are. A PEM
// block with no END line is masked to the end of the text.
func (r *Redactor) Redact(text string) string {
	if strings.Contains(text, " line ") {
		text, _ = maskSnippetLines(text, SnippetMasker{redact: r.redactValues})
	}
	return r.redactValues(text)
}

// RedactValues returns Redact(text) and, in order of discovery and without
// repeats, the values of text it masked. A value is taken from text as it
// was, so it is whole even when an earlier rule masked part of it, and a
// quoted snippet line is reported after the values it holds.
func (r *Redactor) RedactValues(text string) (string, []string) {
	m := &masking{seen: map[string]bool{}}
	if strings.Contains(text, " line ") {
		var sources []string
		text, sources = maskSnippetLines(text, SnippetMasker{redact: r.redactValues})
		for _, src := range sources {
			_, values := r.RedactValues(src)
			for _, v := range values {
				m.report(v)
			}
			m.report(src)
		}
	}
	m.track(text)
	r.mask(m)
	return m.text, m.found
}

func (r *Redactor) redactValues(text string) string {
	m := &masking{text: text}
	r.mask(m)
	return m.text
}

func (r *Redactor) mask(m *masking) {
	for spans := r.literalSpans(m.text); len(spans) > 0; spans = r.literalSpans(m.text) {
		for _, find := range redactions {
			spans = append(spans, find(m.text)...)
		}
		m.apply(spans)
	}
	for _, find := range redactions {
		m.apply(find(m.text))
	}
}

func (r *Redactor) literalSpans(text string) [][2]int {
	if r == nil {
		return nil
	}
	var spans [][2]int
	for _, l := range r.literals {
		first := len(spans)
		for off := 0; ; {
			i := strings.Index(text[off:], l)
			if i < 0 {
				break
			}
			start := off + i
			if n := len(spans); n > first && start < spans[n-1][1] {
				spans[n-1][1] = start + len(l)
			} else {
				spans = append(spans, [2]int{start, start + len(l)})
			}
			off = start + 1
		}
	}
	return spans
}

// MaskCommands returns one `::add-mask::` workflow command per distinct
// line of at least MinSecretLength bytes across secrets, with the value
// escaped as the Actions runner expects.
func MaskCommands(secrets []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range secrets {
		for _, line := range strings.Split(s, "\n") {
			line = strings.TrimSuffix(line, "\r")
			if len(line) < MinSecretLength || seen[line] {
				continue
			}
			seen[line] = true
			out = append(out, "::add-mask::"+escapeCommandData(line))
		}
	}
	return out
}

func escapeCommandData(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}

const truncateNote = "\n[stackorder: output truncated, %d of %d bytes shown; the full text is in the job log]\n"

// Truncate caps text at maxBytes, cutting at the last line boundary that
// leaves room for a trailing note, and reports whether it cut anything. The
// result, note included, never exceeds maxBytes. A single line longer than
// the budget is cut at a UTF-8 boundary.
func Truncate(text string, maxBytes int) (string, bool) {
	if len(text) <= maxBytes {
		return text, false
	}
	budget := maxBytes - len(fmt.Sprintf(truncateNote, len(text), len(text)))
	if budget <= 0 {
		return "", true
	}
	cut := text[:budget]
	if i := strings.LastIndexByte(cut, '\n'); i >= 0 {
		cut = cut[:i]
	} else {
		for budget > 0 && !utf8.RuneStart(text[budget]) {
			budget--
		}
		cut = text[:budget]
	}
	return cut + fmt.Sprintf(truncateNote, len(cut), len(text)), true
}
