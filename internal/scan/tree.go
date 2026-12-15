package scan

import (
	"context"
	"io/fs"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/stackorder/stackorder/internal/config"
)

var skippedDirs = map[string]bool{".git": true, ".terraform": true, "node_modules": true}

// Tree is a directory as a scan sees it: without its .git, .terraform and
// node_modules directories, and, inside a git work tree, without the
// untracked files and directories git ignores, so that a working tree scans
// as the clean checkout of its committed changes would.
type Tree struct {
	root  string
	dirs  map[string]bool
	files map[string]bool
}

// OpenTree lists the paths git ignores under root, an absolute directory,
// with one "git ls-files --others --ignored --exclude-standard --directory"
// that excludes the .git, .terraform and node_modules directories, so git
// does not enumerate them either.
// Outside a git work tree, or without git, nothing is ignored. Tracked files
// are never ignored, and neither are root itself and its stackorder.yaml,
// which the CLI reads whether git ignores it or not.
func OpenTree(ctx context.Context, root string) (*Tree, error) {
	t := &Tree{root: root, dirs: map[string]bool{}, files: map[string]bool{}}
	if !insideWorkTree(ctx, root) {
		return t, nil
	}
	args := []string{"ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory", "--"}
	for _, name := range slices.Sorted(maps.Keys(skippedDirs)) {
		args = append(args, ":(exclude,glob)**/"+name+"/**")
	}
	out, err := runGit(ctx, root, args...)
	if err != nil {
		return nil, err
	}
	for _, p := range splitNUL(out) {
		if dir, ok := strings.CutSuffix(p, "/"); ok {
			if dir != "." {
				t.dirs[dir] = true
			}
			continue
		}
		t.files[p] = true
	}
	delete(t.files, config.RootFile)
	return t, nil
}

func insideWorkTree(ctx context.Context, dir string) bool {
	out, err := runGit(ctx, dir, "rev-parse", "--is-inside-work-tree")
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// Walk calls fn for root and every file and directory under it that the
// tree keeps, in lexical order, with its slash separated path relative to
// root, "" for root itself. Like filepath.WalkDir, it does not follow
// symbolic links, and fn may return fs.SkipDir.
func (t *Tree) Walk(ctx context.Context, fn func(rel string, d fs.DirEntry) error) error {
	return filepath.WalkDir(t.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(t.root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			rel = ""
		}
		if d.IsDir() {
			if rel != "" && (skippedDirs[d.Name()] || t.dirs[rel]) {
				return filepath.SkipDir
			}
		} else if t.files[rel] {
			return nil
		}
		return fn(rel, d)
	})
}

func (t *Tree) ignored(rel string) bool {
	if t.files[rel] {
		return true
	}
	for d := path.Dir(rel); d != "." && d != "/"; d = path.Dir(d) {
		if t.dirs[d] {
			return true
		}
	}
	return t.dirs[rel]
}
