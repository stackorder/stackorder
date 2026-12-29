package scan

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/hashicorp/terraform-config-inspect/tfconfig"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/config"
)

// ErrNotDirectory is returned when the scan root is not a directory.
var ErrNotDirectory = errors.New("not a directory")

// ErrParse is matched by the error Scan returns when a file it reads does
// not parse. The error wraps one ParseError per syntax error, which
// ParseErrors lists.
var ErrParse = errors.New("syntax error")

// ParseError is a syntax error in a file that Scan read. File is repository
// relative; Line and Column are 1-based, or 0 when the parser gave no
// position.
type ParseError struct {
	File    string
	Line    int
	Column  int
	Summary string
}

func (e *ParseError) Error() string {
	if e.Line == 0 {
		return e.File + ": " + e.Summary
	}
	return fmt.Sprintf("%s:%d: %s", e.File, e.Line, e.Summary)
}

// ParseErrors returns the ParseErrors that err wraps, in order.
func ParseErrors(err error) []*ParseError {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs := joined.Unwrap()
		out := make([]*ParseError, 0, len(errs))
		for _, inner := range errs {
			out = append(out, ParseErrors(inner)...)
		}
		return out
	}
	if inner := errors.Unwrap(err); inner != nil {
		return ParseErrors(inner)
	}
	var pe *ParseError
	if errors.As(err, &pe) {
		return []*ParseError{pe}
	}
	return nil
}

var repoName = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

// Options configures one Scan.
type Options struct {
	// Repo is the "owner/repo" of the checkout. It prefixes local module keys
	// and tells same-repository depends_on entries from cross-repository ones,
	// comparing owner and name case-insensitively as GitHub does.
	Repo string
	// SHA is the commit of the checkout, copied into the graph.
	SHA string
	// Config is the root configuration. Nil reads stackorder.yaml from the
	// scan root and defaults it as config.Load does.
	Config *v1.RepoConfig
	// GitHubURL is the web root of the GitHub instance hosting Repo, such as
	// GITHUB_SERVER_URL. Git modules on its host are keyed without the host,
	// as "owner/repo//path@ref", and those on any other host, github.com
	// included, keep it. Empty means https://github.com.
	GitHubURL string
	// Logger receives debug output. Nil discards it.
	Logger *slog.Logger
}

type stackInfo struct {
	stack        v1.Stack
	dependsOn    []string
	ignored      []string
	remoteStates []remoteState
	outputReads  []outputRead
	inputs       []string
}

type edgeID struct {
	from, to v1.NodeRef
	typ      v1.EdgeType
}

type caller struct {
	ref  v1.NodeRef
	dir  string
	tool v1.Tool
}

// A module directory is read once per tool of the stacks that reach it.
type dirKey struct {
	dir  string
	tool v1.Tool
}

type localCall struct {
	name string
	dir  string
}

type scanner struct {
	root string
	fsys *os.Root
	tree *Tree
	opts Options
	cfg  *v1.RepoConfig
	log  *slog.Logger
	hcl  *hclReader

	ghHost     string
	submodules []string
	unchecked  map[string]bool

	dirs      map[string][]string
	dirOrder  []string
	dirLinks  map[string]string
	fileLinks map[string][]fileLink
	linksRead map[string]bool
	callLinks map[dirKey][]string
	links     map[string]string
	stackDirs map[string]bool

	versionFiles      map[string][]byte
	unreadableVersion map[string]bool

	stacks   map[string]*stackInfo
	external map[string]v1.Stack
	modules  map[string]*v1.Module
	edges    map[edgeID]*v1.Edge
	warnings map[string]bool
	failures map[ParseError][]dirKey
	view     dirKey
	loaded   map[dirKey]*tfconfig.Module
	hashes   map[string]string

	localCalls  map[dirKey][]localCall
	moduleReads map[dirKey][]outputRead
	callArgs    map[dirKey]map[string]moduleArguments
}

// Scan walks the checkout at root and builds its dependency graph.
//
// Stacks are the directories matching stacks.discover, outside
// modules.paths, whose configuration files declare an s3 backend, plus every
// stacks.include directory, less the directories matching stacks.exclude.
// A directory's configuration files are those its tool loads: .tf and
// .tf.json for terraform, and also .tofu and .tofu.json for tofu, a .tofu or
// .tofu.json file replacing the .tf or .tf.json file of the same base name.
// A stack directory has the tool of its .stackorder.yaml or else the root's;
// a module directory is read with the tool of each stack that reaches it,
// and with the root's tool as a modules.paths directory, which is a module
// node when it holds a file of either kind. A module call that only one of
// the tools stacks read a module with sees is a uses_module edge from each
// stack of that tool reaching the module rather than from the module, and a
// module that only stacks of the other tool reach gets no edge from its
// reading with the root's tool.
// Each stack directory yields one stack per instance. Module nodes are the directories under
// modules.paths that hold configuration and every module source reachable
// from a stack, following local sources transitively; local modules are keyed
// "owner/repo//path". A cross-repository depends_on target becomes an
// External stack keyed by its qualified "owner/repo//key", the same key its
// edges point at.
//
// Inferred reads_state edges come from two kinds of block. A
// terraform_remote_state data source whose s3 config names the state object
// of a stack yields an edge carrying the matched bucket and the full state
// object key, workspace prefix included, in Meta. A stackorder_outputs data
// source or ephemeral resource whose stack attribute is a literal yields an
// edge with Meta source "stackorder_outputs": a path or path:instance must
// equal a stack key of this repository, and an "owner/repo//key" of another
// repository becomes an External stack as a depends_on target does. A
// non-literal stack, a key that is malformed or names no stack, and a stack
// reading its own outputs are warnings. terraform_remote_state data sources
// are read only in the stack's own directory. stackorder_outputs blocks are
// also read in every local module the stack reaches through module sources,
// transitively, and infer the same edges from the stack. A block in a module
// whose stack refers only to var.<name> values takes them from the literal
// arguments of each module block that calls the module, one level up, and a
// warning about the result points at that module block. A warning about a
// block in a module names the module's directory, and one about a non-literal,
// malformed or unknown stack says that only depends_on orders the stacks that
// call the module; a module directory that is also a stack directory does not
// repeat the warnings of that stack's own blocks. Registry and git modules are
// not read, so a stack that reads another through one of them, or through a
// terraform_remote_state data source in any module, needs depends_on. An
// explicit depends_on on the same stack replaces an inferred edge, and an
// ignore_inferred entry, qualified with "owner/repo//" for another repository,
// suppresses it with a warning; a cross-repository entry that no
// stackorder_outputs block of the stack or of its local modules reads is a
// warning too.
//
// Each instance's Backend is the literal backend "s3" block overlaid, in
// order, with its rendered backend_config entries: a file, repository
// relative, parsed as HCL attributes, or a name=value pair; only bucket,
// key, region, dynamodb_table, use_lockfile and workspace_key_prefix are
// read. A backend_config file that cannot be read is an error. WatchPaths
// holds the backend_config files and var files that the stack's own
// directory does not own, repository relative, sorted and unique: a file
// is owned by the deepest stack directory enclosing it, the rule the graph
// uses for changed paths. A var file that does not exist is a warning.
//
// Each instance's ToolVersion is config.ResolveDeclared's, from the stack's
// tool_version, the root's, the nearest version file of the stack's tool in
// its directory or a parent (config.FindVersionFile) and the literal
// required_version attributes of the configuration files the tool loads in
// its directory, an override file that sets any replacing those before it;
// ToolVersionSource names the file it comes from; VersionFile names the
// nearest version file, even one naming no version, and when no
// tool_version is configured it and the links and target it resolves
// through that the stack's directory does not own are watch paths, as are
// those of a version file that cannot be read, such as a link whose target
// is missing, when it would otherwise be nearer or beside and ahead of it. A
// non-literal required_version, a version file naming no version and the
// conflicts ResolveDeclared finds are warnings.
//
// A symbolic link is resolved to its repository-relative target, and one
// whose target leaves the checkout or is absolute is not followed. The
// target of a linked backend_config or var file, of a linked configuration
// file the stack's tool reads in the stack's directory or in a local module
// the stack reaches, and of a linked .stackorder.yaml or auto-loaded var
// file in the stack's directory, is a watch path too unless the stack's own
// directory owns it, even when the target does not exist, and so is every
// link passed on the way, including the links in a local module source the
// stack reaches. A module source through a linked directory is keyed by the
// target directory. A link to a directory is never a stack: one listed in
// stacks.include is a warning, as is one matching stacks.discover whose
// target declares an s3 backend but is not a stack.
//
// A same-repository depends_on or ignore_inferred entry without an instance
// suffix that names a directory with instances resolves to the instance of
// the dependent's own name when the target has one, else to the target's
// only stack.
//
// When root is inside a git work tree, the untracked files and directories
// git ignores are left out as if they did not exist: they are not walked,
// hashed, discovered as stacks or parsed, a module directory that keeps a
// configuration file is loaded without its ignored files, a from_var_files
// match that git ignores, itself, a link on its way or where its links lead, declares no instance and an ignored .stackorder.yaml is not read, so a
// working tree scans as a clean checkout of its changes would. Tracked
// files and the root stackorder.yaml are never ignored. Files that the configuration names, such as a
// backend_config file, a var file or a local module source in an ignored
// directory, are still read. See Tree.
//
// TreeHash is the hex SHA-256 over the line "stackorder-tree-hash 2\n",
// whose number changes with each scanner that builds a different graph from
// the same files, followed by the sorted lines
// "path\x00hex(sha256(content))\n" of every *.tf, *.tf.json, *.tofu,
// *.tofu.json, *.tfvars, *.tfvars.json, *.tfbackend, stackorder.yaml,
// .stackorder.yaml, .terraform-version, .opentofu-version and .tool-versions
// file, whatever the tool,
// outside .git, .terraform and node_modules and not ignored by git, and of
// every other file the scan read to build the graph: backend_config files,
// var files, from_var_files matches of any name and the configuration files
// of a local module in a directory the walk skips or keeps no
// configuration file of. A file that matched
// from_var_files but could not be read contributes its path with an empty
// digest. The lines "path\x00->destination\n" of every symbolic link
// outside .git, .terraform and node_modules and not ignored by git, and of
// every other link the scan resolved, follow, sorted by path, so pointing a
// link elsewhere changes the hash. The lines "path\x00submodule\n" of every
// submodule that is not checked out and holds a local module source come
// last, sorted by path, so the hash changes with the warning about one.
//
// Problems that leave the graph usable, such as a non-literal backend
// attribute or an unsupported module source, are reported in Graph.Warnings;
// an unreadable tree or an invalid configuration file is an error. So is a
// syntax error, which may hide the blocks that make a stack or an edge, in a
// file the scan parses: a configuration file of a directory matching
// stacks.discover or listed in stacks.include, of a local module or of a
// modules.paths directory, or a backend_config file. The scan parses every
// such file first and then returns one error matching ErrParse that lists
// every syntax error. The files a stack's tool does not load do not fail the
// scan. stacks.exclude only keeps a directory from being a stack: a local
// module or a modules.paths directory that it matches is still parsed.
func Scan(ctx context.Context, root string, opts Options) (*v1.Graph, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", root, err)
	}
	if abs, err = filepath.EvalSymlinks(abs); err != nil {
		return nil, fmt.Errorf("scan %s: %w", root, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", root, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("scan %s: %w", root, ErrNotDirectory)
	}
	fsys, err := os.OpenRoot(abs)
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", root, err)
	}
	defer func() { _ = fsys.Close() }()
	cfg, err := resolveConfig(fsys, opts.Config)
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", root, err)
	}
	ghHost, err := gitHubHost(opts.GitHubURL)
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", root, err)
	}
	tree, err := OpenTree(ctx, abs)
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", root, err)
	}
	s := &scanner{
		ghHost:    ghHost,
		root:      abs,
		fsys:      fsys,
		tree:      tree,
		opts:      opts,
		cfg:       cfg,
		log:       opts.Logger,
		dirs:      map[string][]string{},
		dirLinks:  map[string]string{},
		fileLinks: map[string][]fileLink{},
		linksRead: map[string]bool{},
		callLinks: map[dirKey][]string{},
		links:     map[string]string{},
		stacks:    map[string]*stackInfo{},
		stackDirs: map[string]bool{},
		external:  map[string]v1.Stack{},
		modules:   map[string]*v1.Module{},
		edges:     map[edgeID]*v1.Edge{},
		warnings:  map[string]bool{},
		failures:  map[ParseError][]dirKey{},
		loaded:    map[dirKey]*tfconfig.Module{},
		hashes:    map[string]string{},
		unchecked: map[string]bool{},

		versionFiles:      map[string][]byte{},
		unreadableVersion: map[string]bool{},
		localCalls:        map[dirKey][]localCall{},
		moduleReads:       map[dirKey][]outputRead{},
		callArgs:          map[dirKey]map[string]moduleArguments{},
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	s.submodules = readSubmodules(ctx, abs)
	s.hcl = &hclReader{fsys: fsys, parser: hclparse.NewParser(), warn: s.warn, fail: s.fail, syntax: map[string][]ParseError{}}

	if err := s.walk(ctx); err != nil {
		return nil, fmt.Errorf("scan %s: %w", root, err)
	}
	if err := s.discoverStacks(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", root, err)
	}
	if err := s.scanModules(ctx); err != nil {
		return nil, fmt.Errorf("scan %s: %w", root, err)
	}
	s.setWatchPaths()
	explicit := s.addDependsOn()
	s.inferRemoteState(explicit)
	s.inferOutputs(explicit)
	if err := s.parseError(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", root, err)
	}

	g := s.graph()
	g.TreeHash = s.treeHash()
	return g, nil
}

func resolveConfig(fsys *os.Root, cfg *v1.RepoConfig) (*v1.RepoConfig, error) {
	if cfg == nil {
		data, err := fsys.ReadFile(config.RootFile)
		if errors.Is(err, fs.ErrNotExist) {
			return config.Default(), nil
		}
		if err != nil {
			return nil, fmt.Errorf("load config: %w", err)
		}
		loaded, err := config.Parse(data)
		if err != nil {
			return nil, fmt.Errorf("load config: %w", err)
		}
		return loaded, nil
	}
	c := *cfg
	config.ApplyDefaults(&c)
	return &c, nil
}

func (s *scanner) loadStackConfig(dir string) (*v1.StackConfig, bool, error) {
	rel := path.Join(dir, config.StackFile)
	if s.tree.ignored(rel) {
		return &v1.StackConfig{}, false, nil
	}
	data, err := s.fsys.ReadFile(filepath.FromSlash(rel))
	if errors.Is(err, fs.ErrNotExist) {
		return &v1.StackConfig{}, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	cfg, err := config.ParseStack(data)
	if err != nil {
		return nil, false, err
	}
	return cfg, true, nil
}

func (s *scanner) warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if !s.warnings[msg] {
		s.log.Debug("scan warning", "warning", msg)
	}
	s.warnings[msg] = true
}

func (s *scanner) fail(e ParseError) {
	views, seen := s.failures[e]
	if !seen {
		s.log.Debug("scan syntax error", "error", e.Error())
	}
	if !slices.Contains(views, s.view) {
		s.failures[e] = append(views, s.view)
	}
}

func (s *scanner) parseError() error {
	if len(s.failures) == 0 {
		return nil
	}
	sorted := slices.SortedFunc(maps.Keys(s.failures), func(a, b ParseError) int {
		return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.Line, b.Line), cmp.Compare(a.Column, b.Column), cmp.Compare(a.Summary, b.Summary))
	})
	errs := make([]error, 0, len(sorted))
	for _, e := range sorted {
		errs = append(errs, &e)
	}
	return fmt.Errorf("%w: %w", ErrParse, errors.Join(errs...))
}

func (s *scanner) walk(ctx context.Context) error {
	err := s.tree.Walk(ctx, func(rel string, d fs.DirEntry) error {
		if d.IsDir() {
			s.dirs[rel] = nil
			s.dirOrder = append(s.dirOrder, rel)
			return nil
		}
		if warning := config.FileNameWarning(rel); warning != "" {
			s.warn("%s: %s", rel, warning)
		}
		link := d.Type()&fs.ModeSymlink != 0
		if link {
			dest, _ := s.fsys.Readlink(filepath.FromSlash(rel))
			s.links[rel] = filepath.ToSlash(dest)
			if info, err := s.fsys.Stat(filepath.FromSlash(rel)); err == nil && info.IsDir() {
				if _, target, ok := s.followLinks(rel); ok {
					s.dirLinks[rel] = target
				}
				return nil
			}
		}
		name := d.Name()
		tf := configExt(name) != ""
		if !tf && name != config.StackFile && name != config.RootFile && !isInputFile(name) && !config.IsVersionFile(name) {
			return nil
		}
		dir := path.Dir(rel)
		if dir == "." {
			dir = ""
		}
		if link {
			s.trackFileLink(dir, rel)
		}
		content, err := s.fsys.ReadFile(filepath.FromSlash(rel))
		if err != nil {
			s.warn("%s: %v", rel, pathError(err))
			if config.IsVersionFile(name) {
				s.unreadableVersion[rel] = true
			}
			return nil
		}
		s.recordInput(rel, content)
		if config.IsVersionFile(name) {
			s.versionFiles[rel] = content
		}
		if tf {
			s.dirs[dir] = append(s.dirs[dir], name)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("walk: %w", err)
	}
	return nil
}

type fileLink struct {
	name  string
	paths []string
}

func (s *scanner) trackFileLink(dir, rel string) {
	links, target, ok := s.followLinks(rel)
	if !ok {
		return
	}
	l := fileLink{name: path.Base(rel)}
	for _, p := range append(links, target) {
		if path.Dir(p) != path.Dir(rel) {
			l.paths = append(l.paths, p)
		}
	}
	s.fileLinks[dir] = append(s.fileLinks[dir], l)
}

const maxLinkHops = 255

// followLinks returns the links that resolving rel passes through and the path it reaches, which need not exist.
func (s *scanner) followLinks(rel string) ([]string, string, bool) {
	return s.resolveLinks(rel, s.links)
}

// resolveLinks is followLinks putting the links it reads in read instead of the tree hash.
func (s *scanner) resolveLinks(rel string, read map[string]string) ([]string, string, bool) {
	var links, done []string
	pending := strings.Split(rel, "/")
	for len(pending) > 0 {
		name := pending[0]
		pending = pending[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			if len(done) == 0 {
				return nil, "", false
			}
			done = done[:len(done)-1]
			continue
		}
		p := path.Join(path.Join(done...), name)
		info, err := s.fsys.Lstat(osPath(p))
		if err != nil || info.Mode()&fs.ModeSymlink == 0 {
			done = append(done, name)
			continue
		}
		if len(links) == maxLinkHops {
			return nil, "", false
		}
		dest, err := s.fsys.Readlink(osPath(p))
		if err != nil {
			return nil, "", false
		}
		read[p] = filepath.ToSlash(dest)
		if filepath.IsAbs(dest) {
			return nil, "", false
		}
		links = append(links, p)
		pending = append(strings.Split(filepath.ToSlash(dest), "/"), pending...)
	}
	return links, path.Join(done...), true
}

func (s *scanner) recordInput(rel string, content []byte) {
	sum := sha256.Sum256(content)
	s.hashes[rel] = hex.EncodeToString(sum[:])
}

func (s *scanner) hashInput(rel string) error {
	if _, ok := s.hashes[rel]; ok {
		return nil
	}
	content, err := s.fsys.ReadFile(filepath.FromSlash(rel))
	if err != nil {
		return err
	}
	s.recordInput(rel, content)
	return nil
}

// treeHashFormat changes whenever the scanner builds a different graph from the same files, so a graph of an older scanner is not reused.
const treeHashFormat = "stackorder-tree-hash 2\n"

func (s *scanner) treeHash() string {
	h := sha256.New()
	h.Write([]byte(treeHashFormat))
	for _, rel := range slices.Sorted(maps.Keys(s.hashes)) {
		h.Write([]byte(rel + "\x00" + s.hashes[rel] + "\n"))
	}
	for _, rel := range slices.Sorted(maps.Keys(s.links)) {
		h.Write([]byte(rel + "\x00->" + s.links[rel] + "\n"))
	}
	for _, sub := range slices.Sorted(maps.Keys(s.unchecked)) {
		h.Write([]byte(sub + "\x00submodule\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func isInputFile(name string) bool {
	return strings.HasSuffix(name, ".tfvars") || strings.HasSuffix(name, ".tfvars.json") || strings.HasSuffix(name, ".tfbackend")
}

const (
	tfExt       = ".tf"
	tfJSONExt   = ".tf.json"
	tofuExt     = ".tofu"
	tofuJSONExt = ".tofu.json"
)

func configExt(name string) string {
	if strings.HasPrefix(name, ".") || strings.HasSuffix(name, "~") {
		return ""
	}
	for _, ext := range []string{tfJSONExt, tofuJSONExt, tfExt, tofuExt} {
		if strings.HasSuffix(name, ext) {
			return ext
		}
	}
	return ""
}

func isTofuFile(name string) bool {
	ext := configExt(name)
	return ext == tofuExt || ext == tofuJSONExt
}

// OpenTofu loads a .tofu or .tofu.json file in place of the .tf or .tf.json file of the same base name.
func selectFiles(names []string, tool v1.Tool) []string {
	selected := make([]string, 0, len(names))
	for _, name := range names {
		ext := configExt(name)
		switch {
		case tool != v1.ToolTofu && (ext == tofuExt || ext == tofuJSONExt):
		case tool == v1.ToolTofu && (ext == tfExt || ext == tfJSONExt) &&
			slices.Contains(names, strings.TrimSuffix(name, ext)+strings.Replace(ext, tfExt, tofuExt, 1)):
		default:
			selected = append(selected, name)
		}
	}
	return selected
}

func (s *scanner) underModulePaths(dir string) bool {
	for d := dir; ; d = path.Dir(d) {
		if d == "." {
			d = ""
		}
		if matchAny(s.cfg.Modules.Paths, d) {
			return true
		}
		if d == "" {
			return false
		}
	}
}

func (s *scanner) discoverStacks() error {
	excludes := make([]string, 0, len(s.cfg.Stacks.Exclude))
	for _, g := range s.cfg.Stacks.Exclude {
		excludes = append(excludes, strings.TrimSuffix(strings.TrimPrefix(g, "./"), "/"))
	}
	included := map[string]bool{}
	for _, inc := range s.cfg.Stacks.Include {
		dir := config.NormalizePath(inc)
		if target, ok := s.dirLinks[dir]; ok {
			included[dir] = true
			s.warn("stacks.include: %s: symbolic link to %s; links to directories are not followed, list the target instead", inc, displayDir(target))
			continue
		}
		if _, ok := s.dirs[dir]; !ok {
			s.warn("stacks.include: %s: directory not found", inc)
			continue
		}
		if matchAny(excludes, dir) {
			s.warn("stacks.include: %s: excluded by stacks.exclude", inc)
			continue
		}
		included[dir] = true
	}
	for _, dir := range s.dirOrder {
		if matchAny(excludes, dir) {
			if len(s.dirs[dir]) > 0 {
				s.log.Debug("directory excluded", "dir", dir)
			}
			continue
		}
		if !included[dir] && (len(s.dirs[dir]) == 0 || s.underModulePaths(dir) || !matchAny(s.cfg.Stacks.Discover, dir)) {
			continue
		}
		if dir == "" {
			if included[dir] || s.hcl.readDir(dir, selectFiles(s.dirs[dir], s.cfg.Tool)).backendType == backendS3 {
				s.warn(".: the repository root cannot be a stack; move its configuration into a directory")
			}
			continue
		}
		stackCfg, hasCfg, cfgErr := s.loadStackConfig(dir)
		tool := s.cfg.Tool
		if cfgErr == nil {
			tool = cmp.Or(stackCfg.Tool, tool)
		}
		dc := s.hcl.readDir(dir, selectFiles(s.dirs[dir], tool))
		switch {
		case dc.backendType == backendS3:
		case cfgErr != nil && s.otherToolDeclaresS3(dir, tool):
		case included[dir]:
			s.warn("%s: listed in stacks.include but has no s3 backend", displayDir(dir))
		case dc.backendType != "":
			s.warn("%s: backend %q is not s3; not a stack", displayDir(dir), dc.backendType)
			continue
		default:
			continue
		}
		if strings.Contains(dir, ":") {
			s.warn("%s: the directory name contains ':', so it cannot be a stack key; not a stack", dir)
			continue
		}
		if cfgErr != nil {
			return fmt.Errorf("%s: %w", path.Join(dir, config.StackFile), cfgErr)
		}
		if err := s.addStack(dir, dc, stackCfg, hasCfg); err != nil {
			return err
		}
	}
	s.warnLinkedStacks(excludes, included)
	return nil
}

func (s *scanner) warnLinkedStacks(excludes []string, included map[string]bool) {
	stackDirs := map[string]bool{}
	for _, info := range s.stacks {
		stackDirs[info.stack.Path] = true
	}
	for _, link := range slices.Sorted(maps.Keys(s.dirLinks)) {
		target := s.dirLinks[link]
		if included[link] || matchAny(excludes, link) || s.underModulePaths(link) || !matchAny(s.cfg.Stacks.Discover, link) ||
			stackDirs[target] || !s.declaresS3(target, v1.ToolTerraform, v1.ToolTofu) {
			continue
		}
		s.warn("%s: symbolic link to %s; links to directories are not followed, list the target in stacks.include", link, displayDir(target))
	}
}

func (s *scanner) declaresS3(dir string, tools ...v1.Tool) bool {
	quiet := &hclReader{fsys: s.fsys, parser: hclparse.NewParser(), warn: func(string, ...any) {}}
	for _, tool := range tools {
		if quiet.readDir(dir, selectFiles(s.dirs[dir], tool)).backendType == backendS3 {
			return true
		}
	}
	return false
}

// An invalid .stackorder.yaml may name either tool, so its directory is a stack if either finds an s3 backend.
func (s *scanner) otherToolDeclaresS3(dir string, tool v1.Tool) bool {
	other := v1.ToolTofu
	if tool == v1.ToolTofu {
		other = v1.ToolTerraform
	}
	return s.declaresS3(dir, other)
}

func osPath(rel string) string {
	if rel == "" {
		return "."
	}
	return filepath.FromSlash(rel)
}

func displayDir(dir string) string {
	if dir == "" {
		return "."
	}
	return dir
}

func (s *scanner) addStack(dir string, dc dirConfig, stackCfg *v1.StackConfig, ok bool) error {
	matched, err := config.MatchVarFiles(s.cfg, filepath.Join(s.root, osPath(dir)))
	if err != nil {
		return fmt.Errorf("%s: %w", displayDir(dir), err)
	}
	s.stackDirs[dir] = true
	matched = slices.DeleteFunc(matched, func(m string) bool { return s.ignoredMatch(path.Join(dir, m)) })
	for _, m := range matched {
		if rel := path.Join(dir, m); s.hashInput(rel) != nil {
			s.hashes[rel] = ""
		}
	}
	instances, err := config.InstanceNames(s.cfg, dir, stackCfg, matched)
	if err != nil {
		return fmt.Errorf("%s: %w", displayDir(dir), err)
	}
	for _, w := range config.VarFileWarnings(s.cfg, dir, stackCfg, matched) {
		s.warn("%s", w)
	}
	tool := cmp.Or(stackCfg.Tool, s.cfg.Tool)
	declared := s.declaredToolVersion(dir, tool, dc)
	for _, instance := range instances {
		eff, err := config.ResolveDeclared(s.cfg, dir, stackCfg, instance, matched, declared)
		if err != nil {
			return err
		}
		for _, w := range eff.ToolVersionWarnings {
			s.warn("%s", w)
		}
		backend, backendFiles, err := s.effectiveBackend(eff.Key, dc.backend, eff.BackendConfig)
		if err != nil {
			return err
		}
		inputs := s.inputFiles(eff, backendFiles)
		if stackCfg.ToolVersion == "" && s.cfg.ToolVersion == "" {
			if declared.VersionFile != "" {
				inputs = append(inputs, declared.VersionFile)
			}
			for _, rel := range slices.Sorted(maps.Keys(s.unreadableVersion)) {
				if config.VersionFileAffects(dir, tool, declared.VersionFile, rel) {
					inputs = append(inputs, rel)
				}
			}
		}
		st := v1.Stack{
			Key:         eff.Key,
			Path:        eff.Path,
			Instance:    eff.Instance,
			Workspace:   eff.Workspace,
			Backend:     backend,
			Environment: eff.Environment,
			Tool:        eff.Tool,
			ToolVersion: eff.ToolVersion,
			PlanOutput:  string(eff.PlanOutput),

			ToolVersionSource: eff.ToolVersionSource,
			VersionFile:       declared.VersionFile,
			WatchGlobs:        slices.Compact(slices.Sorted(slices.Values(eff.Watch))),
		}
		if ok {
			st.Config = stackCfg
		}
		s.stacks[st.Key] = &stackInfo{
			stack:        st,
			dependsOn:    eff.DependsOn,
			ignored:      eff.IgnoreInferred,
			remoteStates: dc.remoteStates,
			outputReads:  dc.outputReads,
			inputs:       inputs,
		}
		s.log.Debug("stack discovered", "key", st.Key, "backend", dc.backendType)
	}
	return nil
}

func (s *scanner) ignoredMatch(rel string) bool {
	if s.tree.ignored(rel) {
		return true
	}
	links, target, ok := s.resolveLinks(rel, map[string]string{})
	return ok && (s.tree.ignored(target) || slices.ContainsFunc(links, s.tree.ignored))
}

func (s *scanner) sortedStackKeys() []string {
	keys := make([]string, 0, len(s.stacks))
	for k := range s.stacks {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func (s *scanner) localModuleKey(dir string) string {
	return s.opts.Repo + "//" + dir
}

func (s *scanner) scanModules(ctx context.Context) error {
	var queue []caller
	for _, key := range s.sortedStackKeys() {
		st := s.stacks[key].stack
		queue = append(queue, caller{ref: v1.StackRef(key), dir: st.Path, tool: st.Tool})
	}
	visited := map[dirKey]bool{}
	var moduleRoots []dirKey
	for _, dir := range s.dirOrder {
		if len(s.dirs[dir]) == 0 || !s.underModulePaths(dir) {
			continue
		}
		visited[dirKey{dir, s.cfg.Tool}] = true
		moduleRoots = append(moduleRoots, dirKey{dir, s.cfg.Tool})
		key := s.localModuleKey(dir)
		s.modules[key] = &v1.Module{Key: key, Kind: v1.ModuleLocal, Path: dir}
		queue = append(queue, caller{ref: v1.ModuleRef(key), dir: dir, tool: s.cfg.Tool})
	}
	children := map[dirKey][]dirKey{}
	moduleEdges := map[dirKey][]v1.Edge{}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		c := queue[0]
		queue = queue[1:]
		from := dirKey{c.dir, c.tool}
		for _, call := range s.moduleCalls(from) {
			next, e, ok := s.addModuleCall(c, call)
			switch {
			case e == nil:
			case c.ref.Kind == v1.NodeStack:
				s.addEdge(*e)
			default:
				moduleEdges[from] = append(moduleEdges[from], *e)
			}
			if k := (dirKey{next.dir, next.tool}); ok {
				children[from] = append(children[from], k)
				if !visited[k] {
					visited[k] = true
					queue = append(queue, next)
				}
			}
		}
	}
	users, tools := s.moduleUsers(children)
	s.addModuleEdges(users, tools, moduleEdges)
	s.discardUnusedViewFailures(moduleRoots, children, users, tools)
	return nil
}

func (s *scanner) moduleUsers(children map[dirKey][]dirKey) (map[dirKey][]v1.NodeRef, map[string][]v1.Tool) {
	users := map[dirKey][]v1.NodeRef{}
	tools := map[string][]v1.Tool{}
	for _, key := range s.sortedStackKeys() {
		st := s.stacks[key].stack
		queue, seen := []dirKey{{st.Path, st.Tool}}, map[dirKey]bool{}
		for len(queue) > 0 {
			k := queue[0]
			queue = queue[1:]
			for _, next := range children[k] {
				if seen[next] {
					continue
				}
				seen[next] = true
				queue = append(queue, next)
				users[next] = append(users[next], v1.StackRef(key))
				if !slices.Contains(tools[next.dir], next.tool) {
					tools[next.dir] = append(tools[next.dir], next.tool)
				}
			}
		}
	}
	return users, tools
}

// A modules.paths directory is scanned with the root tool, a view no stack loads when only the other tool's stacks call it.
func unusedView(k dirKey, users map[dirKey][]v1.NodeRef, tools map[string][]v1.Tool) bool {
	return len(users[k]) == 0 && len(tools[k.dir]) > 0
}

// An edge of a module that only one of the tools reading it sees is drawn from that tool's stacks instead.
func (s *scanner) addModuleEdges(users map[dirKey][]v1.NodeRef, tools map[string][]v1.Tool, moduleEdges map[dirKey][]v1.Edge) {
	for k, edges := range moduleEdges {
		read := tools[k.dir]
		if unusedView(k, users, tools) {
			continue
		}
		for _, e := range edges {
			if len(read) < 2 || allToolsUse(k.dir, read, moduleEdges, e.To) {
				s.addEdge(e)
				continue
			}
			for _, user := range users[k] {
				e.From = user
				s.addEdge(e)
			}
		}
	}
}

func (s *scanner) discardUnusedViewFailures(moduleRoots []dirKey, children map[dirKey][]dirKey, users map[dirKey][]v1.NodeRef, tools map[string][]v1.Tool) {
	live := map[dirKey]bool{}
	var queue []dirKey
	for _, st := range s.stacks {
		queue = append(queue, dirKey{st.stack.Path, st.stack.Tool})
	}
	for _, k := range moduleRoots {
		if !unusedView(k, users, tools) {
			queue = append(queue, k)
		}
	}
	for len(queue) > 0 {
		k := queue[0]
		queue = queue[1:]
		if live[k] {
			continue
		}
		live[k] = true
		queue = append(queue, children[k]...)
	}
	for e, views := range s.failures {
		views = slices.DeleteFunc(views, func(k dirKey) bool { return k != (dirKey{}) && !live[k] })
		if len(views) == 0 {
			delete(s.failures, e)
		} else {
			s.failures[e] = views
		}
	}
}

func allToolsUse(dir string, tools []v1.Tool, moduleEdges map[dirKey][]v1.Edge, to v1.NodeRef) bool {
	for _, tool := range tools {
		if !slices.ContainsFunc(moduleEdges[dirKey{dir, tool}], func(e v1.Edge) bool { return e.To == to }) {
			return false
		}
	}
	return true
}

func (s *scanner) moduleCalls(k dirKey) []*tfconfig.ModuleCall {
	mod, ok := s.loaded[k]
	if !ok {
		mod = s.loadModule(k)
		s.loaded[k] = mod
	}
	calls := make([]*tfconfig.ModuleCall, 0, len(mod.ModuleCalls))
	for _, c := range mod.ModuleCalls {
		calls = append(calls, c)
	}
	slices.SortFunc(calls, func(a, b *tfconfig.ModuleCall) int { return cmp.Compare(a.Name, b.Name) })
	return calls
}

// tfconfig lists only .tf and .tf.json files, so a selection with OpenTofu files is loaded file by file.
func (s *scanner) loadModule(k dirKey) *tfconfig.Module {
	s.view = k
	defer func() { s.view = dirKey{} }()
	s.trackFullReadLinks(k.dir)
	names := selectFiles(s.configFiles(k.dir), k.tool)
	s.hcl.checkTemplates(k.dir, names)
	if slices.ContainsFunc(names, isTofuFile) {
		return s.hcl.readModule(k.dir, names)
	}
	s.hcl.parseFiles(k.dir, names)
	skip := s.tree.files
	if s.readsInFull(k.dir) {
		skip = nil
	}
	mod, diags := tfconfig.LoadModuleFromFilesystem(rootFS{s.fsys, skip}, osPath(k.dir))
	for _, d := range diags {
		if d.Severity != tfconfig.DiagError {
			continue
		}
		if d.Pos != nil {
			s.warn("%s:%d: %s", filepath.ToSlash(d.Pos.Filename), d.Pos.Line, d.Summary)
		} else {
			s.warn("%s: %s", displayDir(k.dir), d.Summary)
		}
	}
	return mod
}

func (s *scanner) trackFullReadLinks(dir string) {
	if !s.readsInFull(dir) || s.linksRead[dir] {
		return
	}
	s.linksRead[dir] = true
	entries, err := fs.ReadDir(s.fsys.FS(), path.Clean("./"+dir))
	if err != nil {
		return
	}
	for _, e := range entries {
		tracked := slices.ContainsFunc(s.fileLinks[dir], func(l fileLink) bool { return l.name == e.Name() })
		if e.Type()&fs.ModeSymlink != 0 && configExt(e.Name()) != "" && !tracked {
			s.trackFileLink(dir, path.Join(dir, e.Name()))
		}
	}
}

// A module in a directory the walk skipped, or kept no configuration file of, such as one git ignores, is read as it is on disk, unless it is a stack's.
func (s *scanner) readsInFull(dir string) bool {
	names, walked := s.dirs[dir]
	return !walked || len(names) == 0 && !s.stackDirs[dir]
}

func (s *scanner) configFiles(dir string) []string {
	if !s.readsInFull(dir) {
		return s.dirs[dir]
	}
	entries, err := fs.ReadDir(s.fsys.FS(), path.Clean("./"+dir))
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && configExt(e.Name()) != "" {
			names = append(names, e.Name())
			_ = s.hashInput(path.Join(dir, e.Name()))
		}
	}
	return names
}

type rootFS struct {
	root *os.Root
	skip map[string]bool
}

func (r rootFS) Open(name string) (tfconfig.File, error) {
	f, err := r.root.Open(name)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (r rootFS) ReadFile(name string) ([]byte, error) { return r.root.ReadFile(name) }

func (r rootFS) ReadDir(name string) ([]os.FileInfo, error) {
	f, err := r.root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	infos, err := f.Readdir(-1)
	dir := filepath.ToSlash(name)
	infos = slices.DeleteFunc(infos, func(info os.FileInfo) bool { return r.skip[path.Join(dir, info.Name())] })
	slices.SortFunc(infos, func(a, b os.FileInfo) int { return cmp.Compare(a.Name(), b.Name()) })
	return infos, err
}

func (s *scanner) addModuleCall(c caller, call *tfconfig.ModuleCall) (caller, *v1.Edge, bool) {
	loc := fmt.Sprintf("%s:%d", filepath.ToSlash(call.Pos.Filename), call.Pos.Line)
	if strings.TrimSpace(call.Source) == "" {
		s.warn("%s: module %q has no source; skipped", loc, call.Name)
		return caller{}, nil, false
	}
	m, ok := parseModuleSource(call.Source, call.Version, s.ghHost)
	if !ok {
		s.warn("%s: module %q: unsupported source %q; skipped", loc, call.Name, call.Source)
		return caller{}, nil, false
	}
	var next caller
	if m.Kind == v1.ModuleLocal {
		dir := path.Join(c.dir, m.Path)
		if dir == ".." || strings.HasPrefix(dir, "../") {
			s.warn("%s: module %q: source %q is outside the repository; skipped", loc, call.Name, call.Source)
			return caller{}, nil, false
		}
		if dir == "." {
			dir = ""
		}
		info, err := s.fsys.Stat(osPath(dir))
		resolved := dir
		if _, target, ok := s.resolveLinks(dir, map[string]string{}); ok {
			resolved = target
		}
		sub := s.uncheckedSubmodule(resolved)
		if sub != "" {
			s.unchecked[sub] = true
			s.warn("%s: module %q: source %q is inside submodule %s, which is not checked out; set submodules on the reusable workflows", loc, call.Name, call.Source, sub)
		}
		if err != nil || !info.IsDir() {
			if sub == "" {
				s.warn("%s: module %q: source %q is not a directory; skipped", loc, call.Name, call.Source)
			}
			return caller{}, nil, false
		}
		links, target, ok := s.followLinks(dir)
		if ok {
			dir = target
		}
		if dir == c.dir {
			s.warn("%s: module %q: source %q is the calling directory itself; skipped", loc, call.Name, call.Source)
			return caller{}, nil, false
		}
		s.callLinks[dirKey{c.dir, c.tool}] = append(s.callLinks[dirKey{c.dir, c.tool}], links...)
		m.Path, m.Key = dir, s.localModuleKey(dir)
		next = caller{ref: v1.ModuleRef(m.Key), dir: dir, tool: c.tool}
		from := dirKey{c.dir, c.tool}
		if lc := (localCall{name: call.Name, dir: dir}); !slices.Contains(s.localCalls[from], lc) {
			s.localCalls[from] = append(s.localCalls[from], lc)
		}
	}
	old, ok := s.modules[m.Key]
	switch {
	case !ok:
		s.modules[m.Key] = &m
	case old.Kind != m.Kind:
		s.warn("%s: module %q: source %q resolves to %s, which is both a local and a git module; treated as local", loc, call.Name, call.Source, m.Key)
		if m.Kind == v1.ModuleLocal {
			*old = m
		}
	case old.Source == "" || m.Source < old.Source:
		old.Source = m.Source
	}
	e := &v1.Edge{
		From: c.ref,
		To:   v1.ModuleRef(m.Key),
		Type: v1.EdgeUsesModule,
		Meta: map[string]string{"ref": m.Ref, "source": call.Source},
	}
	return next, e, m.Kind == v1.ModuleLocal
}

func (s *scanner) addEdge(e v1.Edge) {
	id := edgeID{from: e.From, to: e.To, typ: e.Type}
	if old, ok := s.edges[id]; ok {
		if e.Meta["source"] < old.Meta["source"] {
			old.Meta = e.Meta
		}
		return
	}
	s.edges[id] = &e
}

func (s *scanner) stackKeysByDir() map[string][]string {
	dirs := map[string][]string{}
	for _, key := range s.sortedStackKeys() {
		p := s.stacks[key].stack.Path
		dirs[p] = append(dirs[p], key)
	}
	return dirs
}

func (s *scanner) addDependsOn() map[string]map[string]bool {
	explicit := map[string]map[string]bool{}
	dirs := s.stackKeysByDir()
	for _, key := range s.sortedStackKeys() {
		info := s.stacks[key]
		explicit[key] = map[string]bool{}
		for _, dep := range info.dependsOn {
			repo, target, err := config.ParseDependency(dep)
			if err != nil {
				s.warn("%s: depends_on: %v", key, err)
				continue
			}
			if repo == "" || strings.EqualFold(repo, s.opts.Repo) {
				target = s.dependencyTarget(dirs, info.stack.Instance, target)
				if target == key {
					s.warn("%s: depends_on names the stack itself; ignored", key)
					continue
				}
				if _, ok := s.stacks[target]; !ok {
					s.warn("%s: depends_on %s: no such stack in this repository", key, target)
				}
				explicit[key][target] = true
				s.addEdge(v1.Edge{From: v1.StackRef(key), To: v1.StackRef(target), Type: v1.EdgeDependsOn})
				continue
			}
			qualified := v1.QualifiedStackKey(repo, target)
			p, instance := v1.SplitStackKey(target)
			explicit[key][foldedKey(qualified)] = true
			s.external[qualified] = v1.Stack{Key: qualified, Path: p, Instance: instance, Repo: repo, External: true}
			s.addEdge(v1.Edge{From: v1.StackRef(key), To: v1.StackRef(qualified), Type: v1.EdgeDependsOn})
		}
	}
	return explicit
}

func (s *scanner) dependencyTarget(dirs map[string][]string, instance, target string) string {
	if _, ok := s.stacks[target]; ok {
		return target
	}
	p, suffix := v1.SplitStackKey(target)
	if suffix != "" {
		return target
	}
	if instance != "" {
		if k := v1.StackKey(p, instance); s.stacks[k] != nil {
			return k
		}
	}
	if keys := dirs[p]; len(keys) == 1 {
		return keys[0]
	}
	return target
}

func (s *scanner) ignoredTarget(dirs map[string][]string, instance, entry string) string {
	local := s.dependencyTarget(dirs, instance, config.NormalizePath(entry))
	repo, key := v1.SplitQualifiedStackKey(entry)
	switch {
	case s.stacks[local] != nil, strings.Count(repo, "/") != 1:
		return local
	case strings.EqualFold(repo, s.opts.Repo):
		return s.dependencyTarget(dirs, instance, config.NormalizePath(key))
	}
	return foldedKey(v1.QualifiedStackKey(repo, config.NormalizePath(key)))
}

func foldedKey(key string) string {
	repo, k := v1.SplitQualifiedStackKey(key)
	if repo == "" {
		return key
	}
	return v1.QualifiedStackKey(strings.ToLower(repo), k)
}

func (s *scanner) ignoredTargets(dirs map[string][]string, info *stackInfo) []string {
	ignored := make([]string, 0, len(info.ignored))
	for _, entry := range info.ignored {
		ignored = append(ignored, s.ignoredTarget(dirs, info.stack.Instance, entry))
	}
	return ignored
}

type stateLocation struct{ bucket, key string }

// stateWriter is a stack that keeps its state at a stateLocation, with the
// config.S3Service of its backend's endpoint.
type stateWriter struct{ key, service string }

// sameService reports whether two config.S3Service names may be the same
// service: equal, or either one left to the environment.
func sameService(a, b string) bool {
	return a == "" || b == "" || a == b
}

func (s *scanner) inferRemoteState(explicit map[string]map[string]bool) {
	writers := map[stateLocation][]stateWriter{}
	for _, key := range s.sortedStackKeys() {
		st := s.stacks[key].stack
		if st.Backend == nil || st.Backend.Bucket == "" || st.Backend.Key == "" {
			continue
		}
		loc := stateLocation{st.Backend.Bucket, config.StateObjectKey(st.Backend.WorkspaceKeyPrefix, st.Workspace, st.Backend.Key)}
		writers[loc] = append(writers[loc], stateWriter{key, config.S3Service(st.Backend.Endpoint)})
	}
	for loc, ws := range writers {
		if shared := sharingWriters(ws); len(shared) > 1 {
			s.warn("stacks %s share the state object s3://%s/%s", strings.Join(shared, ", "), loc.bucket, loc.key)
		}
	}
	dirs := s.stackKeysByDir()
	for _, key := range s.sortedStackKeys() {
		info := s.stacks[key]
		ignored := s.ignoredTargets(dirs, info)
		for _, rs := range info.remoteStates {
			if rs.problem != "" {
				s.warn("%s: data.%s.%s: cannot infer reads_state edge: %s", rs.loc, remoteStateType, rs.name, rs.problem)
				continue
			}
			if rs.backend != backendS3 {
				continue
			}
			objectKey := rs.objectKey()
			service := config.S3Service(rs.endpoint)
			for _, w := range writers[stateLocation{rs.bucket, objectKey}] {
				if !sameService(service, w.service) {
					continue
				}
				target := w.key
				switch {
				case target == key, explicit[key][target]:
				case slices.Contains(ignored, target):
					s.warn("%s: inferred reads_state edge to %s suppressed by ignore_inferred", key, target)
				default:
					s.addEdge(v1.Edge{
						From:     v1.StackRef(key),
						To:       v1.StackRef(target),
						Type:     v1.EdgeReadsState,
						Inferred: true,
						Meta:     remoteStateMeta(rs, objectKey),
					})
				}
			}
		}
	}
}

// sharingWriters returns the keys of the writers of one bucket and key that
// may share the object: all of them unless each names a different service.
func sharingWriters(ws []stateWriter) []string {
	keys := make([]string, 0, len(ws))
	seen := map[string]bool{}
	distinct := true
	for _, w := range ws {
		keys = append(keys, w.key)
		if w.service == "" || seen[w.service] {
			distinct = false
		}
		seen[w.service] = true
	}
	if distinct {
		return nil
	}
	return keys
}

func remoteStateMeta(rs remoteState, objectKey string) map[string]string {
	meta := map[string]string{"bucket": rs.bucket, "key": objectKey}
	if rs.endpoint != "" {
		meta["endpoint"] = rs.endpoint
	}
	return meta
}

func (s *scanner) inferOutputs(explicit map[string]map[string]bool) {
	dirs := s.stackKeysByDir()
	for _, key := range s.sortedStackKeys() {
		info := s.stacks[key]
		reads := append(slices.Clone(info.outputReads), s.moduleOutputReads(key, dirs)...)
		ignored := s.ignoredTargets(dirs, info)
		readTargets := map[string]bool{}
		for _, read := range reads {
			target, external, ok := s.outputsTarget(key, read)
			if !ok {
				continue
			}
			folded := foldedKey(target)
			readTargets[folded] = true
			switch {
			case explicit[key][folded]:
			case slices.Contains(ignored, folded):
				s.warn("%s: inferred reads_state edge to %s suppressed by ignore_inferred", key, target)
			default:
				if external != nil {
					s.external[target] = *external
				}
				s.addEdge(v1.Edge{
					From:     v1.StackRef(key),
					To:       v1.StackRef(target),
					Type:     v1.EdgeReadsState,
					Inferred: true,
					Meta:     map[string]string{"source": outputsType},
				})
			}
		}
		for i, target := range ignored {
			if repo, _ := v1.SplitQualifiedStackKey(target); repo != "" && !readTargets[target] {
				s.warn("%s: ignore_inferred %s: no stackorder_outputs block reads that stack", key, info.ignored[i])
			}
		}
	}
}

func (s *scanner) moduleOutputReads(key string, stackDirs map[string][]string) []outputRead {
	own, tool := s.stacks[key].stack.Path, s.stacks[key].stack.Tool
	queue, seen := []string{own}, map[string]bool{own: true}
	var reads []outputRead
	for len(queue) > 0 {
		from := queue[0]
		queue = queue[1:]
		for _, call := range s.localCalls[dirKey{from, tool}] {
			if call.dir == own {
				continue
			}
			for _, read := range s.outputReadsIn(dirKey{call.dir, tool}) {
				reads = append(reads, s.resolveModuleRead(read, dirKey{from, tool}, call, stackDirs))
			}
			if !seen[call.dir] {
				seen[call.dir] = true
				queue = append(queue, call.dir)
			}
		}
	}
	return reads
}

func (s *scanner) outputReadsIn(k dirKey) []outputRead {
	reads, ok := s.moduleReads[k]
	if !ok {
		reads = s.hcl.readModuleOutputReads(k.dir, selectFiles(s.configFiles(k.dir), k.tool))
		s.moduleReads[k] = reads
	}
	return reads
}

func (s *scanner) resolveModuleRead(read outputRead, from dirKey, call localCall, stackDirs map[string][]string) outputRead {
	if !read.literal {
		args, ok := s.callArgs[from]
		if !ok {
			args = s.hcl.readModuleArguments(from.dir, selectFiles(s.configFiles(from.dir), from.tool))
			s.callArgs[from] = args
		}
		if resolved, ok := read.resolve(args[call.name]); ok {
			return resolved
		}
	}
	read.inStackDir = len(stackDirs[call.dir]) > 0
	return read
}

func (s *scanner) outputsTarget(key string, read outputRead) (string, *v1.Stack, bool) {
	if !read.literal {
		s.warnOutputRead(read, "cannot infer reads_state edge: stack is not a literal value", "; add depends_on")
		return "", nil, false
	}
	repo, target := v1.SplitQualifiedStackKey(read.stack)
	local := repo == "" || strings.EqualFold(repo, s.opts.Repo)
	switch {
	case strings.HasPrefix(read.stack, "//"), !local && !canonicalQualifiedKey(read.stack):
		s.warnOutputRead(read, fmt.Sprintf("stack %q is not a valid stack key", read.stack), "")
	case !local:
		p, instance := v1.SplitStackKey(target)
		return read.stack, &v1.Stack{Key: read.stack, Path: p, Instance: instance, Repo: repo, External: true}, true
	case s.stacks[target] == nil:
		s.warnOutputRead(read, fmt.Sprintf("stack %q is not a stack of this repository", read.stack), "")
	case target == key && read.module != "":
		s.warn("%s: %s: stack %q calls the module itself; ignored", read.loc, read.address(), read.stack)
	case target == key:
		s.warn("%s: %s: stack %q names the stack itself; ignored", read.loc, read.address(), read.stack)
	default:
		return target, nil, true
	}
	return "", nil, false
}

func (s *scanner) warnOutputRead(read outputRead, problem, advice string) {
	if read.inStackDir {
		return
	}
	if read.module != "" {
		advice = "; only depends_on orders the stacks that call the module"
	}
	s.warn("%s: %s: %s%s", read.loc, read.address(), problem, advice)
}

func canonicalQualifiedKey(key string) bool {
	repo, k, err := config.ParseDependency(key)
	return err == nil && repoName.MatchString(repo) && v1.QualifiedStackKey(repo, k) == key
}

func (s *scanner) graph() *v1.Graph {
	g := &v1.Graph{
		Repo:    s.opts.Repo,
		SHA:     s.opts.SHA,
		Stacks:  make([]v1.Stack, 0, len(s.stacks)+len(s.external)),
		Modules: make([]v1.Module, 0, len(s.modules)),
		Edges:   make([]v1.Edge, 0, len(s.edges)),
	}
	for _, info := range s.stacks {
		g.Stacks = append(g.Stacks, info.stack)
	}
	for _, st := range s.external {
		g.Stacks = append(g.Stacks, st)
	}
	slices.SortFunc(g.Stacks, func(a, b v1.Stack) int { return cmp.Compare(a.Key, b.Key) })
	for _, m := range s.modules {
		if m.Source == "" {
			m.Source = "./" + m.Path
		}
		g.Modules = append(g.Modules, *m)
	}
	slices.SortFunc(g.Modules, func(a, b v1.Module) int { return cmp.Compare(a.Key, b.Key) })
	for _, e := range s.edges {
		g.Edges = append(g.Edges, *e)
	}
	slices.SortFunc(g.Edges, compareEdges)
	for w := range s.warnings {
		g.Warnings = append(g.Warnings, w)
	}
	slices.Sort(g.Warnings)
	return g
}

func compareEdges(a, b v1.Edge) int {
	return cmp.Or(
		cmp.Compare(a.From.Kind, b.From.Kind),
		cmp.Compare(a.From.Key, b.From.Key),
		cmp.Compare(a.Type, b.Type),
		cmp.Compare(a.To.Kind, b.To.Kind),
		cmp.Compare(a.To.Key, b.To.Key),
	)
}

// StackDirs returns the sorted, de-duplicated directories of the graph's own
// stacks, leaving out external stacks from other repositories.
func StackDirs(g *v1.Graph) []string {
	if g == nil {
		return nil
	}
	dirs := make([]string, 0, len(g.Stacks))
	for _, st := range g.Stacks {
		if !st.External {
			dirs = append(dirs, st.Path)
		}
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}

// FindStack returns the stack with the given key, or nil. The key is
// normalised first, so "./stacks/prod/vpc/" finds "stacks/prod/vpc"; a key
// qualified with the graph's own repository, in any letter case, finds the
// local stack, and one qualified with another repository finds the external
// stack.
func FindStack(g *v1.Graph, key string) *v1.Stack {
	if g == nil {
		return nil
	}
	repo, k := v1.SplitQualifiedStackKey(key)
	k = config.NormalizePath(k)
	if repo != "" && !strings.EqualFold(repo, g.Repo) {
		k = v1.QualifiedStackKey(repo, k)
	}
	for i := range g.Stacks {
		if g.Stacks[i].Key == k {
			return &g.Stacks[i]
		}
	}
	return nil
}
