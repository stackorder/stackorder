package scan

import (
	"context"
	"os"
	"path"
	"strings"
)

// readSubmodules lists, relative to root, the paths under root of the
// submodules that the .gitmodules file at the top of root's git work tree
// declares, or the .gitmodules file in root outside a work tree.
func readSubmodules(ctx context.Context, root string) []string {
	top, prefix := root, ""
	if out, err := runGit(ctx, root, "rev-parse", "--show-toplevel", "--show-prefix"); err == nil {
		if lines := strings.Split(string(out), "\n"); len(lines) == 3 {
			top, prefix = lines[0], lines[1]
		}
	}
	fsys, err := os.OpenRoot(top)
	if err != nil {
		return nil
	}
	defer func() { _ = fsys.Close() }()
	data, err := fsys.ReadFile(".gitmodules")
	if err != nil {
		return nil
	}
	var out []string
	for _, p := range parseSubmodules(string(data)) {
		if rel, ok := strings.CutPrefix(p, prefix); ok && rel != "" {
			out = append(out, rel)
		}
	}
	return out
}

// parseSubmodules lists the submodule paths a .gitmodules file declares, read
// with git's config syntax. It stops at the first syntax error, where git
// would refuse the whole file.
func parseSubmodules(data string) []string {
	p := &gitConfig{s: strings.ReplaceAll(strings.TrimPrefix(data, "\ufeff"), "\r\n", "\n")}
	var out []string
	section, comment := "", false
	for {
		c := p.next()
		switch {
		case c == '\n':
			if p.eof {
				return out
			}
			comment = false
		case comment || isConfigSpace(c):
		case c == '#' || c == ';':
			comment = true
		case c == '[':
			var ok bool
			if section, ok = p.section(); !ok {
				return out
			}
		case isConfigAlpha(c):
			key, value, ok := p.variable(c)
			if !ok {
				return out
			}
			if sub, found := strings.CutPrefix(section, "submodule."); found && sub != "" && key == "path" {
				if dir := submodulePath(value); dir != "" {
					out = append(out, dir)
				}
			}
		default:
			return out
		}
	}
}

type gitConfig struct {
	s   string
	i   int
	eof bool
}

func (p *gitConfig) next() byte {
	if p.i >= len(p.s) {
		p.eof = true
		return '\n'
	}
	p.i++
	return p.s[p.i-1]
}

func (p *gitConfig) section() (string, bool) {
	var name strings.Builder
	for {
		c := p.next()
		switch {
		case p.eof:
			return "", false
		case c == ']':
			return name.String(), true
		case isConfigSpace(c):
			return p.subsection(name.String(), c)
		case !isConfigKeyChar(c) && c != '.':
			return "", false
		}
		name.WriteByte(lowerASCII(c))
	}
}

func (p *gitConfig) subsection(base string, c byte) (string, bool) {
	for isConfigSpace(c) {
		if c == '\n' {
			return "", false
		}
		c = p.next()
	}
	if c != '"' {
		return "", false
	}
	name := []byte(base + ".")
	for {
		c := p.next()
		if c == '\\' {
			c = p.next()
		} else if c == '"' {
			break
		}
		if c == '\n' {
			return "", false
		}
		name = append(name, c)
	}
	return string(name), p.next() == ']'
}

func (p *gitConfig) variable(c byte) (string, string, bool) {
	key := []byte{lowerASCII(c)}
	for {
		c = p.next()
		if p.eof || !isConfigKeyChar(c) {
			break
		}
		key = append(key, lowerASCII(c))
	}
	for c == ' ' || c == '\t' {
		c = p.next()
	}
	if c == '\n' {
		return string(key), "", true
	}
	if c != '=' {
		return "", "", false
	}
	value, ok := p.value()
	return string(key), value, ok
}

func (p *gitConfig) value() (string, bool) {
	var b, space strings.Builder
	quote, comment := false, false
	for {
		c := p.next()
		switch {
		case c == '\n':
			return b.String(), !quote
		case comment:
			continue
		case isConfigSpace(c) && !quote:
			if b.Len() > 0 {
				space.WriteByte(c)
			}
			continue
		case !quote && (c == ';' || c == '#'):
			comment = true
			continue
		}
		b.WriteString(space.String())
		space.Reset()
		switch c {
		case '"':
			quote = !quote
			continue
		case '\\':
			switch c = p.next(); c {
			case '\n':
				continue
			case 't':
				c = '\t'
			case 'b':
				c = '\b'
			case 'n':
				c = '\n'
			case '\\', '"':
			default:
				return "", false
			}
		}
		b.WriteByte(c)
	}
}

func isConfigSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func isConfigAlpha(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }

func isConfigKeyChar(c byte) bool { return isConfigAlpha(c) || '0' <= c && c <= '9' || c == '-' }

func lowerASCII(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

func submodulePath(value string) string {
	p := path.Clean(value)
	if value == "" || p == "." || path.IsAbs(p) || p == ".." || strings.HasPrefix(p, "../") {
		return ""
	}
	return p
}

// uncheckedSubmodule returns the submodule holding dir when it is empty with no .git, as git leaves one it did not check out.
func (s *scanner) uncheckedSubmodule(dir string) string {
	for _, sub := range s.submodules {
		if dir != sub && !strings.HasPrefix(dir, sub+"/") {
			continue
		}
		if _, err := s.fsys.Lstat(osPath(sub + "/.git")); err == nil {
			return ""
		}
		f, err := s.fsys.Open(osPath(sub))
		if err != nil {
			return sub
		}
		entries, _ := f.ReadDir(1)
		_ = f.Close()
		if len(entries) == 0 {
			return sub
		}
		return ""
	}
	return ""
}
