package cli

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/stackorder/stackorder/internal/config"
	"github.com/stackorder/stackorder/internal/tf"
)

const planFilesExt = ".tgz"

func planFilesPath(planFile string) string {
	if strings.EqualFold(filepath.Ext(planFile), planFilesExt) {
		return planFile + planFilesExt
	}
	return strings.TrimSuffix(planFile, filepath.Ext(planFile)) + planFilesExt
}

func (s *session) writePlanFiles(ctx context.Context, planFile string) (string, error) {
	archive := planFilesPath(planFile)
	if err := os.Remove(archive); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("removing the old plan files archive: %w", err)
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return "", fmt.Errorf("opening the repository root: %w", err)
	}
	defer func() { _ = root.Close() }()
	files, err := s.planFileSet(ctx, root, planFile)
	if err != nil || len(files) == 0 {
		return "", err
	}
	if err := writeTarGz(root, archive, files); err != nil {
		return "", fmt.Errorf("writing the plan files archive: %w", err)
	}
	s.a.log.Info("archived the files the apply needs", "stack", s.key, "files", strings.Join(files, ", "))
	return archive, nil
}

func (s *session) planFileSet(ctx context.Context, root *os.Root, planFile string) ([]string, error) {
	planDir, err := s.planDir()
	if err != nil {
		return nil, err
	}
	excluded := s.localPaths(s.dataDir())
	if !within(s.st.dir, planDir) {
		excluded = append(excluded, s.localPaths(planDir)...)
	}
	own := s.localPaths(planFile, planJSONPath(planFile), planFilesPath(planFile))
	var admin []string
	tracked, err := trackedFiles(ctx, s.root)
	if err != nil {
		if _, gitErr := gitAdminDirs(ctx, s.root); gitErr == nil || hasGitEntry(root) {
			return nil, fmt.Errorf("listing the files git tracks: %w", err)
		}
		s.a.log.Debug("archiving every match, since the stack is not in a git checkout", "stack", s.key, "err", err)
	} else if admin, err = s.gitAdminEntries(ctx); err != nil {
		return nil, fmt.Errorf("finding the git directory: %w", err)
	}
	lock, err := config.PlanFileGlob(s.st.path, tf.LockFileName)
	if err != nil {
		return nil, err
	}
	held := &trackedSet{root: root, names: tracked}
	reservedDirs, err := s.resolvedDirs(s.hooksDir(), s.dataDir())
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, g := range append([]string{lock}, s.st.eff.PlanFiles...) {
		matches, err := doublestar.Glob(root.FS(), g, doublestar.WithFilesOnly(), doublestar.WithNoFollow())
		if err != nil {
			return nil, fmt.Errorf("apply.plan_files: %q: %w", g, err)
		}
		for _, m := range matches {
			if seen[m] || tracked.covers(m) || underAny(m, excluded) || slices.Contains(own, m) {
				continue
			}
			seen[m] = true
			if ok, err := plainFile(root, m); err != nil {
				return nil, err
			} else if ok {
				if inGit, err := insideGitDir(root, admin, m); err != nil {
					return nil, err
				} else if inGit {
					continue
				}
				if reserved, err := insideDir(root, reservedDirs, m); err != nil {
					return nil, err
				} else if reserved {
					continue
				}
				if isTracked, err := held.holds(m); err != nil {
					return nil, err
				} else if isTracked {
					continue
				}
				if !portableName(m) {
					return nil, fmt.Errorf("apply.plan_files: %q matches %q, a name the apply cannot restore", g, m)
				}
				out = append(out, m)
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

func hasGitEntry(root *os.Root) bool {
	_, err := root.Lstat(".git")
	return !errors.Is(err, fs.ErrNotExist)
}

func (s *session) hooksDir() string {
	return filepath.Join(s.root, filepath.FromSlash(tf.HooksDir))
}

func (s *session) resolvedDirs(dirs ...string) ([]string, error) {
	realRoot := s.root
	if r, err := filepath.EvalSymlinks(s.root); err == nil {
		realRoot = r
	}
	out := s.localPaths(dirs...)
	for _, d := range dirs {
		real, err := filepath.EvalSymlinks(d)
		if err != nil {
			if linked, lerr := s.linkedPath(d); lerr != nil || linked {
				return nil, fmt.Errorf("cannot resolve %s, which goes through a symbolic link: %w", d, err)
			}
			continue
		}
		if rel, err := filepath.Rel(realRoot, real); err == nil && filepath.IsLocal(rel) {
			out = append(out, filepath.ToSlash(rel))
		}
	}
	return out, nil
}

func (s *session) linkedPath(p string) (bool, error) {
	rel, err := filepath.Rel(s.root, p)
	if err != nil || !filepath.IsLocal(rel) {
		return false, nil
	}
	dir := s.root
	for e := range strings.SplitSeq(rel, string(filepath.Separator)) {
		dir = filepath.Join(dir, e)
		info, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return true, nil
		}
	}
	return false, nil
}

func (s *session) localPaths(paths ...string) []string {
	var out []string
	for _, p := range paths {
		if rel, err := filepath.Rel(s.root, p); err == nil && filepath.IsLocal(rel) {
			out = append(out, filepath.ToSlash(rel))
		}
	}
	return out
}

func within(name, dir string) bool {
	rel, err := filepath.Rel(dir, name)
	return err == nil && filepath.IsLocal(rel)
}

func underAny(name string, dirs []string) bool {
	for _, d := range dirs {
		if d == "." || name == d || strings.HasPrefix(name, d+"/") {
			return true
		}
	}
	return slices.Contains(strings.Split(name, "/"), ".git")
}

type trackedNames map[string]bool

func (t trackedNames) covers(name string) bool {
	for n := name; n != "."; n = path.Dir(n) {
		if t[n] {
			return true
		}
	}
	return false
}

func gitAdminDirs(ctx context.Context, dir string) ([]string, error) {
	out, err := gitRawOutput(ctx, dir, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	var dirs []string
	for d := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		if d = strings.TrimSuffix(d, "\r"); d == "" {
			continue
		}
		if real, err := filepath.EvalSymlinks(d); err == nil {
			d = real
		}
		dirs = append(dirs, d)
	}
	return dirs, nil
}

func (s *session) gitAdminEntries(ctx context.Context) ([]string, error) {
	dirs, err := gitAdminDirs(ctx, s.root)
	if err != nil {
		return nil, err
	}
	root := s.root
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	out := []string{".git"}
	for _, d := range dirs {
		if rel, err := filepath.Rel(root, d); err == nil && filepath.IsLocal(rel) {
			out = append(out, filepath.ToSlash(rel))
		}
	}
	return out, nil
}

func trackedFiles(ctx context.Context, dir string) (trackedNames, error) {
	out, err := gitRawOutput(ctx, dir, "ls-files", "-z", "--cached", "--recurse-submodules")
	if err != nil {
		return nil, err
	}
	tracked := trackedNames{}
	for f := range strings.SplitSeq(out, "\x00") {
		if f != "" {
			tracked[f] = true
		}
	}
	return tracked, nil
}

func plainFile(root *os.Root, name string) (bool, error) {
	if linked, err := throughSymlink(root, name); err != nil || linked {
		return false, err
	}
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode().IsRegular(), nil
}

func throughSymlink(root *os.Root, name string) (bool, error) {
	dir := ""
	for _, e := range strings.Split(path.Dir(name), "/") {
		if e == "." {
			break
		}
		dir = path.Join(dir, e)
		info, err := root.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return true, nil
		}
	}
	return false, nil
}

func writeTarGz(root *os.Root, archive string, files []string) (err error) {
	f, err := os.CreateTemp(filepath.Dir(archive), ".plan-files-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, name := range files {
		if err := addTarFile(root, tw, name); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), archive)
}

func addTarFile(root *os.Root, tw *tar.Writer, name string) error {
	src, err := root.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", name)
	}
	hdr := &tar.Header{Typeflag: tar.TypeReg, Name: name, Size: info.Size(), Mode: int64(info.Mode().Perm()), ModTime: info.ModTime(), Format: tar.FormatPAX}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if n, err := io.Copy(tw, src); err != nil {
		return err
	} else if n != info.Size() {
		return fmt.Errorf("%s changed size while it was archived", name)
	}
	return nil
}

func (s *session) restorePlanFiles(ctx context.Context, planFile string) error {
	archive := planFilesPath(planFile)
	if info, err := os.Stat(archive); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return refused("cannot read the plan files archive %s: %w; refusing to apply", archive, err)
	} else if !info.Mode().IsRegular() {
		return refused("%s is not a plan files archive: not a regular file; refusing to apply", archive)
	}
	f, err := os.Open(archive) //nolint:gosec
	if err != nil {
		return refused("cannot read the plan files archive %s: %w; refusing to apply", archive, err)
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil {
		return refused("cannot read the plan files archive %s: %w; refusing to apply", archive, err)
	} else if !info.Mode().IsRegular() {
		return refused("%s is not a plan files archive: not a regular file; refusing to apply", archive)
	}
	names, err := trackedFiles(ctx, s.root)
	if err != nil {
		return refused("cannot tell which files of %s git tracks, refusing to apply (fail closed): %w", archive, err)
	}
	admin, err := s.gitAdminEntries(ctx)
	if err != nil {
		return refused("cannot find the git directory of %s, refusing to apply (fail closed): %w", s.root, err)
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return fmt.Errorf("opening the repository root: %w", err)
	}
	defer func() { _ = root.Close() }()
	tracked := &trackedSet{root: root, names: names}
	handoff := handoffFiles{root: root, names: s.localPaths(planFile, planJSONPath(planFile), archive)}
	hooksDirs, err := s.resolvedDirs(s.hooksDir())
	if err != nil {
		return refused("%w; refusing to apply", err)
	}
	dataDirs, err := s.resolvedDirs(s.dataDir())
	if err != nil {
		return refused("%w; refusing to apply", err)
	}
	for _, p := range []string{planFile, planJSONPath(planFile), archive} {
		if info, err := os.Stat(p); err == nil {
			handoff.infos = append(handoff.infos, info)
		}
	}
	tool := handoffFiles{root: root}
	if bin, err := filepath.Abs(s.bin); err == nil && s.bin != "" {
		tool.names = s.localPaths(bin)
		if info, err := os.Stat(bin); err == nil {
			tool.infos = append(tool.infos, info)
		}
	}
	var kept []string
	restore := map[string]bool{}
	if err := scanArchive(f, archive, func(hdr *tar.Header, _ io.Reader) error {
		if err := checkArchiveEntry(root, admin, hdr); err != nil {
			return refused("%s: %w; refusing to apply", archive, err)
		}
		if handoff.holds(hdr.Name) {
			return refused("%s: entry %q would overwrite the plan file, its JSON or its archive; refusing to apply", archive, hdr.Name)
		}
		if tool.holds(hdr.Name) {
			return refused("%s: entry %q would replace %s, which apply runs; refusing to apply", archive, hdr.Name, s.bin)
		}
		if inHooks, err := insideDir(root, hooksDirs, hdr.Name); err != nil {
			return refused("%s: %w; refusing to apply", archive, err)
		} else if inHooks {
			return refused("%s: entry %q is inside the hooks directory %s; refusing to apply", archive, hdr.Name, tf.HooksDir)
		}
		if inData, err := insideDir(root, dataDirs, hdr.Name); err != nil {
			return refused("%s: %w; refusing to apply", archive, err)
		} else if inData {
			return refused("%s: entry %q is inside the stack's data directory; refusing to apply", archive, hdr.Name)
		}
		isTracked, err := tracked.holds(hdr.Name)
		if err != nil {
			return refused("%s: cannot tell whether git tracks %s: %w; refusing to apply", archive, hdr.Name, err)
		}
		if isTracked {
			kept = append(kept, hdr.Name)
		} else {
			restore[hdr.Name] = true
		}
		return nil
	}); err != nil {
		return err
	}
	if name, parent, ok := nestedEntry(restore); ok {
		return refused("%s: entry %q is inside entry %q; refusing to apply", archive, name, parent)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("reading the plan files archive: %w", err)
	}
	var restored []string
	if err := scanArchive(f, archive, func(hdr *tar.Header, r io.Reader) error {
		if !restore[hdr.Name] {
			return nil
		}
		if err := checkArchiveEntry(root, admin, hdr); err != nil {
			return refused("%s: %w; refusing to apply", archive, err)
		}
		src := &archiveReader{r: r}
		if err := extractFile(root, hdr, src); err != nil {
			if src.err != nil {
				return refused("%s is not a plan files archive: %w; refusing to apply", archive, src.err)
			}
			return fmt.Errorf("restoring %s from the plan files archive: %w", hdr.Name, err)
		}
		restored = append(restored, hdr.Name)
		return nil
	}); err != nil {
		return err
	}
	if len(kept) > 0 {
		s.a.warn(fmt.Sprintf("the plan files archive of %s holds %s, which git tracks; the checkout's copy is kept", s.key, strings.Join(kept, ", ")))
	}
	if len(restored) > 0 {
		s.a.log.Info("restored the files the plan wrote", "stack", s.key, "files", strings.Join(restored, ", "))
	}
	return nil
}

type handoffFiles struct {
	root  *os.Root
	names []string
	infos []fs.FileInfo
}

func (h handoffFiles) holds(name string) bool {
	if slices.Contains(h.names, name) {
		return true
	}
	info, err := h.root.Lstat(name)
	return err == nil && slices.ContainsFunc(h.infos, func(fi fs.FileInfo) bool { return os.SameFile(fi, info) })
}

func nestedEntry(names map[string]bool) (string, string, bool) {
	for n := range names {
		for d := path.Dir(n); d != "."; d = path.Dir(d) {
			if names[d] {
				return n, d, true
			}
		}
	}
	return "", "", false
}

func scanArchive(f io.Reader, archive string, visit func(*tar.Header, io.Reader) error) error {
	gz, err := gzip.NewReader(f)
	if err != nil {
		return refused("%s is not a plan files archive: %w; refusing to apply", archive, err)
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return refused("%s is not a plan files archive: %w; refusing to apply", archive, err)
		}
		if err := visit(hdr, tr); err != nil {
			return err
		}
	}
	if _, err := io.Copy(io.Discard, gz); err != nil { //nolint:gosec
		return refused("%s is not a plan files archive: %w; refusing to apply", archive, err)
	}
	return nil
}

type archiveReader struct {
	r   io.Reader
	err error
}

func (a *archiveReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		a.err = err
	}
	return n, err
}

func portableName(name string) bool {
	return name != "" && !strings.Contains(name, `\`) && !path.IsAbs(name) && path.Clean(name) == name && filepath.IsLocal(filepath.FromSlash(name))
}

func checkArchiveEntry(root *os.Root, admin []string, hdr *tar.Header) error {
	name := hdr.Name
	switch {
	case hdr.Typeflag != tar.TypeReg:
		return fmt.Errorf("entry %q is not a regular file", name)
	case !portableName(name):
		return fmt.Errorf("entry %q is not a repository relative path", name)
	}
	inGit, err := insideGitDir(root, admin, name)
	if err != nil {
		return err
	}
	if inGit {
		return fmt.Errorf("entry %q is inside a .git directory", name)
	}
	linked, err := throughSymlink(root, name)
	if err != nil {
		return err
	}
	if linked {
		return fmt.Errorf("entry %q would be written through a symbolic link", name)
	}
	info, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		return fmt.Errorf("entry %q would replace something that is not a regular file", name)
	}
	return nil
}

func insideGitDir(root *os.Root, admin []string, name string) (bool, error) {
	if slices.ContainsFunc(strings.Split(name, "/"), func(e string) bool { return strings.EqualFold(e, ".git") }) {
		return true, nil
	}
	return insideDir(root, admin, name)
}

func insideDir(root *os.Root, dirs []string, name string) (bool, error) {
	parts := strings.Split(name, "/")
	for _, dir := range dirs {
		if dir == "." {
			return true, nil
		}
		depth := strings.Count(dir, "/") + 1
		if depth > len(parts) {
			continue
		}
		prefix := strings.Join(parts[:depth], "/")
		if strings.EqualFold(prefix, dir) {
			return true, nil
		}
		same, err := sameEntry(root, dir, prefix)
		if err != nil || same {
			return same, err
		}
	}
	return false, nil
}

func sameEntry(root *os.Root, a, b string) (bool, error) {
	ai, err := root.Lstat(a)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	bi, err := root.Lstat(b)
	return err == nil && os.SameFile(ai, bi), nil
}

type trackedSet struct {
	root  *os.Root
	names trackedNames
}

func (t *trackedSet) holds(name string) (bool, error) {
	if t.names.covers(name) {
		return true, nil
	}
	info, err := t.root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for n := range t.names {
		if !strings.EqualFold(n, name) {
			continue
		}
		if fi, err := t.root.Lstat(n); err == nil && os.SameFile(fi, info) {
			return true, nil
		}
	}
	return false, nil
}

func extractFile(root *os.Root, hdr *tar.Header, src io.Reader) error {
	if dir := path.Dir(hdr.Name); dir != "." {
		if err := root.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	if err := root.Remove(hdr.Name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	dst, err := root.OpenFile(hdr.Name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fs.FileMode(hdr.Mode).Perm()|0o600) //nolint:gosec
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil { //nolint:gosec
		_ = dst.Close()
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	return root.Chmod(hdr.Name, fs.FileMode(hdr.Mode).Perm()|0o600) //nolint:gosec
}
