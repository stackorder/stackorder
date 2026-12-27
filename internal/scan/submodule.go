package scan

import (
	"os"
	"path"
	"strings"
)

// readSubmodules lists the submodule paths the .gitmodules file at the root declares.
func readSubmodules(fsys *os.Root) []string {
	data, err := fsys.ReadFile(".gitmodules")
	if err != nil {
		return nil
	}
	var out []string
	inSubmodule := false
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || line[0] == '#' || line[0] == ';':
		case line[0] == '[':
			name, _, _ := strings.Cut(strings.TrimLeft(line[1:], " \t"), "\"")
			inSubmodule = strings.EqualFold(strings.TrimSpace(name), "submodule")
		case inSubmodule:
			key, value, ok := strings.Cut(line, "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(key), "path") {
				continue
			}
			if p := submodulePath(value); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func submodulePath(value string) string {
	value = strings.TrimSpace(value)
	if rest, ok := strings.CutPrefix(value, "\""); ok {
		value, _, _ = strings.Cut(rest, "\"")
	} else if i := strings.IndexAny(value, "#;"); i >= 0 {
		value = strings.TrimSpace(value[:i])
	}
	p := path.Clean(strings.ReplaceAll(value, "\\", "/"))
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
