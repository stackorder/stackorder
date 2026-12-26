package scan

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/config"
)

func (s *scanner) declaredToolVersion(dir string, tool v1.Tool, dc dirConfig) config.DeclaredToolVersion {
	lookup := config.FindVersionFile(dir, tool, func(rel string) ([]byte, bool) {
		data, ok := s.versionFiles[rel]
		return data, ok
	})
	return declared(lookup, dc.required, s.warn)
}

func declared(lookup config.VersionFileLookup, attrs []*hcl.Attribute, warn func(string, ...any)) config.DeclaredToolVersion {
	d := config.DeclaredToolVersion{File: lookup.Version, VersionFile: lookup.Source}
	if lookup.Version != "" {
		d.FileSource = lookup.Source
	}
	if lookup.Warning != "" {
		d.Warnings = append(d.Warnings, lookup.Warning)
	}
	for _, attr := range attrs {
		v, ok := literalString(attr.Expr)
		if !ok {
			d.Warnings = append(d.Warnings, fmt.Sprintf("%s: required_version is not a literal string; it is not used to pick the tool version", location(attr.Range)))
			continue
		}
		d.Required = append(d.Required, config.RequiredVersion{Constraint: v, Source: location(attr.Range)})
	}
	for _, w := range d.Warnings {
		warn("%s", w)
	}
	return d
}

// DeclaredToolVersion reads the tool version that the stack directory
// stackPath of the checkout at root declares for tool, as Scan does: the
// nearest version file up to root and the required_version attributes of
// the configuration files tool loads in stackPath. Files git ignores are
// left out, as in a scan. Warnings, such as a version file naming no
// version or one that exists but cannot be read, which is passed over, are
// in the result; syntax errors are not reported, since the tool reports
// them itself.
func DeclaredToolVersion(ctx context.Context, root, stackPath string, tool v1.Tool) (config.DeclaredToolVersion, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return config.DeclaredToolVersion{}, err
	}
	if abs, err = filepath.EvalSymlinks(abs); err != nil {
		return config.DeclaredToolVersion{}, err
	}
	fsys, err := os.OpenRoot(abs)
	if err != nil {
		return config.DeclaredToolVersion{}, err
	}
	defer func() { _ = fsys.Close() }()
	tree, err := OpenTree(ctx, abs)
	if err != nil {
		return config.DeclaredToolVersion{}, err
	}
	dir := config.NormalizePath(stackPath)
	entries, err := fs.ReadDir(fsys.FS(), osPath(dir))
	if err != nil {
		return config.DeclaredToolVersion{}, err
	}
	var names []string
	for _, e := range entries {
		if configExt(e.Name()) != "" && !tree.ignored(path.Join(dir, e.Name())) {
			names = append(names, e.Name())
		}
	}
	quiet := func(string, ...any) {}
	r := &hclReader{fsys: fsys, parser: hclparse.NewParser(), warn: quiet}
	dc := r.readDir(dir, selectFiles(names, tool))
	var unreadable []string
	lookup := config.FindVersionFile(dir, tool, func(rel string) ([]byte, bool) {
		if tree.ignored(rel) {
			return nil, false
		}
		data, err := fsys.ReadFile(filepath.FromSlash(rel))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			if info, serr := fsys.Stat(filepath.FromSlash(rel)); serr != nil || !info.IsDir() {
				unreadable = append(unreadable, fmt.Sprintf("%s: %v", rel, pathError(err)))
			}
		}
		return data, err == nil
	})
	d := declared(lookup, dc.required, quiet)
	d.Warnings = append(unreadable, d.Warnings...)
	return d, nil
}
