package config

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bmatcuk/doublestar/v4"

	v1 "github.com/stackorder/stackorder/api/v1"
)

// Effective is the merged and rendered configuration of one instance of a
// stack directory.
type Effective struct {
	// Key is v1.StackKey(Path, Instance).
	Key  string
	Path string
	// Instance is the instance name; empty for an unnamed instance.
	Instance string
	// Workspace is the Terraform workspace to select; empty means none.
	Workspace string
	Tool      v1.Tool
	// ToolVersion is the version the stack runs with, in the order of
	// precedence ResolveDeclared applies; empty leaves the workflow's
	// tool-version input.
	ToolVersion string
	// ToolVersionSource is the file ToolVersion comes from, such as
	// "stackorder.yaml" or "stacks/app/versions.tf:2"; empty when
	// ToolVersion is.
	ToolVersionSource string
	// ToolVersionWarnings say where a configured tool_version or a version
	// file contradicts what the stack declares, or why its required_version
	// is not used.
	ToolVersionWarnings []string
	// RequiredVersions are the required_version constraints of the stack's
	// root module.
	RequiredVersions []RequiredVersion
	// Environment is the GitHub environment; never empty.
	Environment string
	// EnvironmentConfigured reports that an instance override, the stack's
	// environment or an environments entry named Environment, rather than
	// the fallback to the instance name or v1.DefaultEnvironment.
	EnvironmentConfigured bool
	PlanOutput            v1.PlanOutput
	AllowedTeams          []string
	DependsOn             []string
	IgnoreInferred        []string
	// PlanFiles lists the apply.plan_files globs of the stack, then of the
	// instance, made repository relative by PlanFileGlob.
	PlanFiles []string
	// Watch lists the watch globs of the stack, then of the instance,
	// cleaned outside their character classes and made repository relative.
	Watch []string
	// BackendConfig lists the -backend-config values for init, root first:
	// "name=value", or a file relative to the repository root.
	BackendConfig []string
	// VarFiles lists the -var-file values for plan, relative to the stack
	// directory: root, stack, the matched from_var_files file, instance.
	VarFiles []string
	// Env holds the configured environment variables per run mode; the
	// drift map already holds the plan value of a variable with no drift
	// value.
	Env map[v1.RunMode]map[string]string
	// LockTimeouts holds the state_lock_timeout per run mode, taken per
	// mode from the most specific level that sets it; nil when no level
	// does. LockTimeoutFor applies the default.
	LockTimeouts map[v1.RunMode]time.Duration
	// StateLocks holds the state_lock setting per run mode, taken per mode
	// from the most specific level that sets it; nil when no level does.
	// StateLockFor applies the default.
	StateLocks map[v1.RunMode]bool
	// NoRefresh is set when the most specific level that sets refresh sets it to false.
	NoRefresh bool
	// OutputReaders lists the rendered outputs.readers of the most specific
	// level that sets them, instance over stack over root; nil when none
	// does. Neither nil nor an empty list lets any stack read the outputs
	// (ReaderAllowed).
	OutputReaders []string
	// OutputSensitive says whether sensitive outputs are served: always
	// OutputsShare or OutputsWithhold, and withhold unless the most specific
	// level that sets sensitive says share.
	OutputSensitive v1.OutputsSensitive
}

// EnvFor returns a copy of the environment variables Resolve computed for a
// run mode, or nil when there are none.
func (e Effective) EnvFor(mode v1.RunMode) map[string]string {
	if len(e.Env[mode]) == 0 {
		return nil
	}
	return maps.Clone(e.Env[mode])
}

// DefaultStateLockTimeout is how long a run waits for a held state lock
// when no state_lock_timeout applies.
const DefaultStateLockTimeout = 5 * time.Minute

// LockTimeoutFor returns how long a run of mode waits for a held state lock.
func (e Effective) LockTimeoutFor(mode v1.RunMode) time.Duration {
	if d, ok := e.LockTimeouts[mode]; ok {
		return d
	}
	return DefaultStateLockTimeout
}

// StateLockFor reports whether a run of mode takes the state lock; an apply
// always does.
func (e Effective) StateLockFor(mode v1.RunMode) bool {
	if mode == v1.ModeApply {
		return true
	}
	if lock, ok := e.StateLocks[mode]; ok {
		return lock
	}
	return true
}

// RefreshFor reports whether a plan of a run of mode refreshes state; a drift check always does.
func (e Effective) RefreshFor(mode v1.RunMode) bool {
	return mode == v1.ModeDrift || !e.NoRefresh
}

// InstanceOf returns the instance of a v1 object that carries an instance
// and a workspace: the instance when set, else the workspace, because an
// object whose Instance is empty but whose Workspace is set comes from a
// client older than instances. A workspace of "default" counts as none.
func InstanceOf(instance, workspace string) string {
	if instance != "" || workspace == "default" {
		return instance
	}
	return workspace
}

// DefaultWorkspaceKeyPrefix is the workspace_key_prefix of an S3 backend
// that does not set one.
const DefaultWorkspaceKeyPrefix = "env:"

// StateObjectKey returns the S3 object key of a stack's state for the
// workspace_key_prefix of a v1.Backend, where an empty prefix stands for an
// unset one, DefaultWorkspaceKeyPrefix. A caller that knows the backend set
// the prefix, even to "", uses ResolvedStateObjectKey.
func StateObjectKey(prefix, workspace, key string) string {
	return ResolvedStateObjectKey(cmp.Or(prefix, DefaultWorkspaceKeyPrefix), workspace, key)
}

// ResolvedStateObjectKey returns the S3 object key that the S3 backend of
// Terraform and OpenTofu keeps a workspace's state in, given the backend's
// workspace_key_prefix after defaulting: key in the default workspace
// (workspace empty or "default"), else path.Join(prefix, workspace, key),
// which drops an empty prefix and cleans the result.
func ResolvedStateObjectKey(prefix, workspace, key string) string {
	if workspace == "" || workspace == "default" {
		return key
	}
	return path.Join(prefix, workspace, key)
}

// VarFileInstance names the instance a from_var_files match stands for: the
// file's base name up to its first ".".
func VarFileInstance(file string) string {
	name, _, _ := strings.Cut(path.Base(strings.ReplaceAll(file, "\\", "/")), ".")
	return name
}

// MatchVarFiles globs the root's stacks.instances.from_var_files in the
// stack directory dir, a path on disk, and returns the matching files
// relative to dir, slash separated and sorted; nil when the glob is unset.
func MatchVarFiles(root *v1.RepoConfig, dir string) ([]string, error) {
	return MatchVarFilesFS(root, os.DirFS(dir))
}

// MatchVarFilesFS is MatchVarFiles over fsys, a stack directory: the
// server globs a commit's tree with it. Directories fsys cannot read are
// skipped, as on disk.
func MatchVarFilesFS(root *v1.RepoConfig, fsys fs.FS) ([]string, error) {
	if root == nil || root.Stacks.Instances.FromVarFiles == "" {
		return nil, nil
	}
	pattern := strings.TrimPrefix(root.Stacks.Instances.FromVarFiles, "./")
	matches, err := doublestar.Glob(fsys, pattern, doublestar.WithFilesOnly())
	if err != nil {
		return nil, fmt.Errorf("%s: stacks.instances.from_var_files: %w", RootFile, err)
	}
	slices.Sort(matches)
	return matches, nil
}

func usableMatches(root *v1.RepoConfig, matched []string) []string {
	if root == nil || root.Stacks.Instances.FromVarFiles == "" {
		return nil
	}
	out := make([]string, 0, len(matched))
	for _, f := range matched {
		out = append(out, strings.ReplaceAll(f, "\\", "/"))
	}
	slices.Sort(out)
	return out
}

func stackFileOf(stackPath string) string {
	return path.Join(NormalizePath(stackPath), StackFile)
}

// InstanceNames returns the instance set of the stack directory stackPath,
// in order of precedence: the names in the stack's instances, sorted; else
// one name per file matched by the root's stacks.instances.from_var_files
// (matchedVarFiles, stack relative), derived by VarFileInstance and sorted;
// else the stack's workspace rendered with an empty .Instance, when that is
// neither empty nor "default" (the legacy single instance); else one
// unnamed instance "". A derived name that is not a valid instance name,
// two matches that derive the same name and a legacy workspace that is not
// a valid instance name are errors. Matches are ignored when
// from_var_files is unset.
func InstanceNames(root *v1.RepoConfig, stackPath string, stack *v1.StackConfig, matchedVarFiles []string) ([]string, error) {
	if stack == nil {
		stack = &v1.StackConfig{}
	}
	if len(stack.Instances) > 0 {
		return stack.Instances.Names(), nil
	}
	if matched := usableMatches(root, matchedVarFiles); len(matched) > 0 {
		var errs []error
		from := map[string]string{}
		for _, f := range matched {
			file := path.Join(NormalizePath(stackPath), f)
			name := VarFileInstance(f)
			if err := ValidateInstanceName(name); err != nil {
				errs = append(errs, fmt.Errorf("stacks.instances.from_var_files: %s: %w", file, err))
				continue
			}
			if other, dup := from[name]; dup {
				errs = append(errs, fmt.Errorf("stacks.instances.from_var_files: %s and %s both name instance %q", other, file, name))
				continue
			}
			from[name] = file
		}
		if err := errors.Join(errs...); err != nil {
			return nil, err
		}
		return slices.Sorted(maps.Keys(from)), nil
	}
	if stack.Workspace != "" {
		ws, err := Render(stack.Workspace, TemplateDataFor(stackPath, ""))
		if err != nil {
			return nil, fmt.Errorf("%s: workspace: %w", stackFileOf(stackPath), err)
		}
		if ws != "" && ws != "default" {
			if err := ValidateInstanceName(ws); err != nil {
				return nil, fmt.Errorf("%s: workspace: %q names the stack's only instance: %w", stackFileOf(stackPath), ws, err)
			}
			return []string{ws}, nil
		}
	}
	return []string{""}, nil
}

// VarFileWarnings returns the warnings of the from_var_files matches of a
// stack directory: one for every match in the directory itself that
// Terraform auto-loads (terraform.tfvars, terraform.tfvars.json,
// *.auto.tfvars and *.auto.tfvars.json), because Terraform loads it for
// every instance; and, when the stack declares its instances, one for every
// match naming an instance it does not declare, because that file is not
// used. Each warning names the file.
func VarFileWarnings(root *v1.RepoConfig, stackPath string, stack *v1.StackConfig, matchedVarFiles []string) []string {
	var out []string
	for _, f := range usableMatches(root, matchedVarFiles) {
		file := path.Join(NormalizePath(stackPath), f)
		if AutoLoaded(f) {
			out = append(out, fmt.Sprintf("%s: Terraform auto-loads it for every instance of the stack; stacks.instances.from_var_files should not match it", file))
		}
		if stack == nil || len(stack.Instances) == 0 {
			continue
		}
		name := VarFileInstance(f)
		if _, ok := stack.Instances[name]; !ok {
			out = append(out, fmt.Sprintf("%s: names instance %q, which %s does not declare; the file is not used",
				file, name, stackFileOf(stackPath)))
		}
	}
	return out
}

// AutoLoaded reports whether Terraform loads the stack relative var file
// without a -var-file flag: terraform.tfvars, terraform.tfvars.json,
// *.auto.tfvars and *.auto.tfvars.json in the stack directory itself.
func AutoLoaded(file string) bool {
	if strings.Contains(file, "/") {
		return false
	}
	switch {
	case file == "terraform.tfvars", file == "terraform.tfvars.json":
		return true
	case strings.HasSuffix(file, ".auto.tfvars"), strings.HasSuffix(file, ".auto.tfvars.json"):
		return true
	}
	return false
}

// Resolve merges and renders the configuration of one instance of a stack
// directory; stack may be nil. It is ResolveMatched without from_var_files
// matches, which is all the server needs for environment and policy.
func Resolve(root *v1.RepoConfig, stackPath string, stack *v1.StackConfig, instance string) (Effective, error) {
	return ResolveMatched(root, stackPath, stack, instance, nil)
}

// ResolveMatched merges the root configuration, the stack's own file and the
// instance's overrides, and renders their templates. matchedVarFiles are the
// stack relative files the root's from_var_files glob matched in the stack
// directory (MatchVarFiles); the one whose VarFileInstance equals instance
// joins VarFiles after the root and stack var_files and before the
// instance's. They are ignored when from_var_files is unset, and two that
// name the instance are an error. stackPath carries no instance suffix, and
// an instance of "default" means none.
//
// Lists concatenate root, stack, instance (backend_config, var_files) or
// stack, instance (depends_on, ignore_inferred); env merges per variable,
// instance over stack over root; workspace, plan_output, tool,
// tool_version, refresh and outputs.sensitive (withhold unless it is share)
// take the most specific value set, apply.allowed_teams the most specific
// non-empty list, and outputs.readers the list of the most specific level
// that sets one, even an empty one. The environment is the first of the
// instance override, the stack's environment and the environments match
// that renders non-empty, else the instance name, else
// v1.DefaultEnvironment. A workspace of "default" means none; the
// workspace is never derived from the instance. Rendering errors name the
// file and key that hold the template and are all reported together.
func ResolveMatched(root *v1.RepoConfig, stackPath string, stack *v1.StackConfig, instance string, matchedVarFiles []string) (Effective, error) {
	return ResolveDeclared(root, stackPath, stack, instance, matchedVarFiles, DeclaredToolVersion{})
}

// ResolveDeclared is ResolveMatched for a stack whose own files declare the
// tool version d. ToolVersion is the first of the stack's tool_version, the
// root's, d.File and the npm range of d.Required (ToolVersionRange) that is
// set, and ToolVersionSource names its file. ToolVersionWarnings lists a
// configured tool_version that differs from d.File, a configured exact
// release or d.File that does not satisfy d.Required, and each constraint of
// a d.Required that would be used but cannot be turned into a range, which
// is then left out of it.
func ResolveDeclared(root *v1.RepoConfig, stackPath string, stack *v1.StackConfig, instance string, matchedVarFiles []string, d DeclaredToolVersion) (Effective, error) {
	if root == nil {
		root = Default()
	}
	if stack == nil {
		stack = &v1.StackConfig{}
	}
	if instance == "default" {
		instance = ""
	}
	stackPath, suffix := v1.SplitStackKey(NormalizePath(stackPath))
	if suffix != "" {
		return Effective{}, fmt.Errorf("stack path %q carries an instance suffix", v1.StackKey(stackPath, suffix))
	}
	ov := stack.Instances[instance]
	r := &renderer{data: TemplateDataFor(stackPath, instance), stackFile: path.Join(stackPath, StackFile)}
	inst := "instances." + instance + "."

	e := Effective{
		Key:        v1.StackKey(stackPath, instance),
		Path:       stackPath,
		Instance:   instance,
		Tool:       root.Tool,
		PlanOutput: root.PlanOutput,
	}
	if stack.Tool != "" {
		e.Tool = stack.Tool
	}
	e.ToolVersion, e.ToolVersionSource, e.ToolVersionWarnings = resolveToolVersion(root, stack, stackPath, d)
	e.RequiredVersions = d.Required
	e.PlanOutput = firstSet(ov.PlanOutput, stack.PlanOutput, e.PlanOutput)

	e.AllowedTeams = append([]string(nil), root.Apply.AllowedTeams...)
	if stack.Apply != nil && len(stack.Apply.AllowedTeams) > 0 {
		e.AllowedTeams = append([]string(nil), stack.Apply.AllowedTeams...)
	}
	if ov.Apply != nil && len(ov.Apply.AllowedTeams) > 0 {
		e.AllowedTeams = append([]string(nil), ov.Apply.AllowedTeams...)
	}

	if stack.Apply != nil {
		e.PlanFiles = r.stackGlobs(stackPath, "apply.plan_files", stack.Apply.PlanFiles, nil, PlanFileGlob)
	}
	if ov.Apply != nil {
		e.PlanFiles = r.stackGlobs(stackPath, inst+"apply.plan_files", ov.Apply.PlanFiles, e.PlanFiles, PlanFileGlob)
	}

	e.Watch = r.stackGlobs(stackPath, "watch", stack.Watch, nil, watchGlob)
	e.Watch = r.stackGlobs(stackPath, inst+"watch", ov.Watch, e.Watch, watchGlob)

	wsKey, wsText := "workspace", stack.Workspace
	if ov.Workspace != "" {
		wsKey, wsText = inst+"workspace", ov.Workspace
	}
	if e.Workspace = r.stack(wsKey, wsText); e.Workspace == "default" {
		e.Workspace = ""
	}
	if strings.ContainsAny(e.Workspace, "/: \t") {
		r.fail(r.stackFile, wsKey, fmt.Errorf("%q contains invalid characters", e.Workspace))
	}

	envKey, envValue := matchEnvironment(root.Environments, stackPath, instance)
	for _, c := range []struct{ file, key, text string }{
		{r.stackFile, inst + "environment", ov.Environment},
		{r.stackFile, "environment", stack.Environment},
		{RootFile, fmt.Sprintf("environments[%q]", envKey), envValue},
	} {
		if c.text == "" {
			continue
		}
		if v := r.render(c.file, c.key, c.text); v != "" {
			if n := utf8.RuneCountInString(v); n > MaxEnvironmentNameLength {
				r.fail(c.file, c.key, fmt.Errorf("environment name is %d characters; GitHub allows %d", n, MaxEnvironmentNameLength))
			}
			e.Environment, e.EnvironmentConfigured = v, true
			break
		}
	}
	if e.Environment == "" {
		e.Environment = cmp.Or(instance, v1.DefaultEnvironment)
	}

	e.DependsOn = r.dependencies("depends_on", stack.DependsOn, nil)
	e.DependsOn = r.dependencies(inst+"depends_on", ov.DependsOn, e.DependsOn)
	e.IgnoreInferred = r.stackList("ignore_inferred", stack.IgnoreInferred, nil)
	e.IgnoreInferred = r.stackList(inst+"ignore_inferred", ov.IgnoreInferred, e.IgnoreInferred)

	e.BackendConfig = r.rootList("backend_config", root.BackendConfig, nil)
	e.BackendConfig = r.stackList("backend_config", stack.BackendConfig, e.BackendConfig)
	e.BackendConfig = r.stackList(inst+"backend_config", ov.BackendConfig, e.BackendConfig)

	e.VarFiles = r.rootList("var_files", root.VarFiles, nil)
	e.VarFiles = r.stackList("var_files", stack.VarFiles, e.VarFiles)
	switch files := instanceVarFiles(usableMatches(root, matchedVarFiles), instance); len(files) {
	case 0:
	case 1:
		e.VarFiles = append(e.VarFiles, files[0])
	default:
		r.errs = append(r.errs, fmt.Errorf("%s: stacks.instances.from_var_files: %s all name instance %q",
			RootFile, strings.Join(files, ", "), instance))
	}
	e.VarFiles = r.stackList(inst+"var_files", ov.VarFiles, e.VarFiles)

	e.Env = r.env(root.Env, stack.Env, ov.Env, inst)
	e.LockTimeouts = r.lockTimeouts([]lockTimeoutLayer{
		{RootFile, "state_lock_timeout", root.StateLockTimeout},
		{r.stackFile, "state_lock_timeout", stack.StateLockTimeout},
		{r.stackFile, inst + "state_lock_timeout", ov.StateLockTimeout},
	})
	e.StateLocks = stateLocks(root.StateLock, stack.StateLock, ov.StateLock)
	if refresh := cmp.Or(ov.Refresh, stack.Refresh, root.Refresh); refresh != nil {
		e.NoRefresh = !*refresh
	}

	switch {
	case ov.Outputs != nil && ov.Outputs.Readers != nil:
		e.OutputReaders = r.readers(r.stackFile, inst+"outputs.readers", ov.Outputs.Readers)
	case stack.Outputs != nil && stack.Outputs.Readers != nil:
		e.OutputReaders = r.readers(r.stackFile, "outputs.readers", stack.Outputs.Readers)
	case root.Outputs != nil && root.Outputs.Readers != nil:
		e.OutputReaders = r.readers(RootFile, "outputs.readers", root.Outputs.Readers)
	}
	e.OutputSensitive = v1.OutputsWithhold
	if firstSet(outputsSensitive(ov.Outputs), outputsSensitive(stack.Outputs), outputsSensitive(root.Outputs)) == v1.OutputsShare {
		e.OutputSensitive = v1.OutputsShare
	}

	if err := errors.Join(r.errs...); err != nil {
		return Effective{}, err
	}
	return e, nil
}

func instanceVarFiles(matched []string, instance string) []string {
	if instance == "" {
		return nil
	}
	var out []string
	for _, f := range matched {
		if VarFileInstance(f) == instance {
			out = append(out, f)
		}
	}
	return out
}

func outputsSensitive(o *v1.OutputsConfig) v1.OutputsSensitive {
	if o == nil {
		return ""
	}
	return o.Sensitive
}

func firstSet[T ~string](values ...T) T {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

type renderer struct {
	data      TemplateData
	stackFile string
	errs      []error
}

func (r *renderer) fail(file, key string, err error) {
	r.errs = append(r.errs, fmt.Errorf("%s: %s: %w", file, key, err))
}

func (r *renderer) render(file, key, text string) string {
	out, err := Render(text, r.data)
	if err != nil {
		r.fail(file, key, err)
	}
	return out
}

func (r *renderer) stack(key, text string) string { return r.render(r.stackFile, key, text) }

func (r *renderer) list(file, key string, values, out []string) []string {
	for i, v := range values {
		out = append(out, r.render(file, fmt.Sprintf("%s[%d]", key, i), v))
	}
	return out
}

func (r *renderer) dependencies(key string, values, out []string) []string {
	for i, v := range values {
		k := fmt.Sprintf("%s[%d]", key, i)
		d := r.stack(k, v)
		if _, _, err := ParseDependency(d); err != nil && isTemplate(v) {
			r.fail(r.stackFile, k, err)
		}
		out = append(out, d)
	}
	return out
}

func (r *renderer) readers(file, key string, values []string) []string {
	out := make([]string, 0, len(values))
	for i, v := range values {
		reader, err := Render(v, r.data)
		if err == nil && isTemplate(v) {
			_, _, err = parseReader(reader)
		}
		if err != nil {
			r.fail(file, fmt.Sprintf("%s[%d]", key, i), err)
		}
		out = append(out, reader)
	}
	return out
}

func (r *renderer) stackGlobs(stackPath, key string, patterns, out []string, glob func(string, string) (string, error)) []string {
	for i, p := range patterns {
		g, err := glob(stackPath, p)
		if err != nil {
			r.fail(r.stackFile, fmt.Sprintf("%s[%d]", key, i), err)
			continue
		}
		out = append(out, g)
	}
	return out
}

// PlanFileGlob joins a stack relative apply.plan_files glob to the stack
// path, with the glob characters of the stack path escaped, and returns the
// repository relative glob. Leading ".." elements step out of the stack
// directory; a glob that would leave the repository root is an error.
func PlanFileGlob(stackPath, pattern string) (string, error) {
	elems := strings.Split(strings.TrimPrefix(pattern, "./"), "/")
	ups := 0
	for ups < len(elems) && elems[ups] == ".." {
		ups++
	}
	var base []string
	if stackPath = NormalizePath(stackPath); stackPath != "" {
		base = strings.Split(stackPath, "/")
	}
	if ups > len(base) {
		return "", fmt.Errorf("%q leaves the repository root", pattern)
	}
	escaped := make([]string, 0, len(base)-ups)
	for _, e := range base[:len(base)-ups] {
		escaped = append(escaped, globEscaper.Replace(e))
	}
	return path.Join(path.Join(escaped...), path.Join(elems[ups:]...)), nil
}

func watchGlob(stackPath, pattern string) (string, error) {
	var literal, rest []string
	for _, e := range globElements(pattern) {
		switch {
		case len(rest) == 0 && !strings.ContainsAny(e, globChars):
			literal = append(literal, e)
		case e != "." && e != "":
			rest = append(rest, e)
		}
	}
	base, err := PlanFileGlob(stackPath, path.Clean(strings.Join(literal, "/")))
	if err != nil {
		return "", fmt.Errorf("%q leaves the repository root", pattern)
	}
	if base != "." && base != "" {
		rest = append([]string{base}, rest...)
	}
	return strings.Join(rest, "/"), nil
}

// globElements splits a glob at the slashes outside its character classes.
func globElements(pattern string) []string {
	var out []string
	start, class := 0, false
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			i++
		case '[':
			class = true
		case ']':
			class = false
		case '/':
			if !class {
				out = append(out, pattern[start:i])
				start = i + 1
			}
		}
	}
	return append(out, pattern[start:])
}

const globChars = `*?[]{}\`

var globEscaper = strings.NewReplacer("*", `\*`, "?", `\?`, "[", `\[`, "]", `\]`, "{", `\{`, "}", `\}`)

func (r *renderer) rootList(key string, values, out []string) []string {
	return r.list(RootFile, key, values, out)
}

func (r *renderer) stackList(key string, values, out []string) []string {
	return r.list(r.stackFile, key, values, out)
}

func (r *renderer) env(root, stack, instance v1.EnvConfig, inst string) map[v1.RunMode]map[string]string {
	type source struct {
		file, key string
		value     v1.EnvValue
	}
	merged := map[string]source{}
	for _, layer := range []struct {
		file, key string
		env       v1.EnvConfig
	}{{RootFile, "env", root}, {r.stackFile, "env", stack}, {r.stackFile, inst + "env", instance}} {
		for name, value := range layer.env {
			merged[name] = source{layer.file, layer.key + "." + name, value}
		}
	}
	if len(merged) == 0 {
		return nil
	}
	out := map[v1.RunMode]map[string]string{v1.ModePlan: {}, v1.ModeApply: {}, v1.ModeDrift: {}}
	for _, name := range sortedKeys(merged) {
		src := merged[name]
		if src.value.Modes == nil {
			v := r.render(src.file, src.key, src.value.Value)
			for mode := range out {
				out[mode][name] = v
			}
			continue
		}
		for _, mv := range envModeValues(src.value.Modes) {
			out[mv.mode][name] = r.render(src.file, src.key+"."+string(mv.mode), mv.value)
		}
		if src.value.Modes.Drift == nil {
			if v, ok := out[v1.ModePlan][name]; ok {
				out[v1.ModeDrift][name] = v
			}
		}
	}
	return out
}

type lockTimeoutLayer struct {
	file, key string
	value     *v1.LockTimeout
}

func (r *renderer) lockTimeouts(layers []lockTimeoutLayer) map[v1.RunMode]time.Duration {
	var out map[v1.RunMode]time.Duration
	for _, l := range layers {
		if l.value == nil {
			continue
		}
		key := func(v1.RunMode) string { return l.key }
		values := []modeValue{{v1.ModePlan, l.value.Value}, {v1.ModeApply, l.value.Value}, {v1.ModeDrift, l.value.Value}}
		if l.value.Modes != nil {
			key = func(mode v1.RunMode) string { return l.key + "." + string(mode) }
			values = withDriftFallback(lockTimeoutModeValues(l.value.Modes))
		}
		for _, mv := range values {
			d, err := ParseLockTimeout(mv.value)
			if err != nil {
				r.fail(l.file, key(mv.mode), err)
				continue
			}
			if out == nil {
				out = map[v1.RunMode]time.Duration{}
			}
			out[mv.mode] = d
		}
	}
	return out
}

func withDriftFallback(values []modeValue) []modeValue {
	var plan *modeValue
	for i := range values {
		switch values[i].mode {
		case v1.ModeDrift:
			return values
		case v1.ModePlan:
			plan = &values[i]
		}
	}
	if plan != nil {
		values = append(values, modeValue{v1.ModeDrift, plan.value})
	}
	return values
}

func stateLocks(layers ...*v1.StateLock) map[v1.RunMode]bool {
	var out map[v1.RunMode]bool
	set := func(mode v1.RunMode, lock *bool) {
		if lock == nil {
			return
		}
		if out == nil {
			out = map[v1.RunMode]bool{}
		}
		out[mode] = *lock
	}
	for _, l := range layers {
		switch {
		case l == nil:
		case l.Modes == nil:
			set(v1.ModePlan, &l.Value)
			set(v1.ModeDrift, &l.Value)
		default:
			set(v1.ModePlan, l.Modes.Plan)
			set(v1.ModeApply, l.Modes.Apply)
			set(v1.ModeDrift, cmp.Or(l.Modes.Drift, l.Modes.Plan))
		}
	}
	return out
}

// EnvironmentFor picks the environments entry for one instance of a stack
// directory and returns its raw value, which may be an unrendered template,
// or "" when no key matches; Resolve renders it and is what decides the
// environment a stack runs under. Keys are "prefix", "prefix:instance" or
// ":instance"; a prefix matches whole path segments, an empty prefix (only
// valid with an instance part) matches every path, and an instance part
// must equal the instance. A key with an instance part beats one without,
// then the longest prefix wins.
func EnvironmentFor(environments map[string]string, stackPath, instance string) string {
	_, value := matchEnvironment(environments, stackPath, instance)
	return value
}

func splitEnvironmentKey(key string) (prefix, instance string, hasInstance bool) {
	if i := strings.LastIndex(key, ":"); i >= 0 {
		return key[:i], key[i+1:], true
	}
	return key, "", false
}

func normalizeEnvironmentPrefix(prefix string) string {
	p := strings.Trim(strings.TrimPrefix(strings.ReplaceAll(prefix, "\\", "/"), "./"), "/")
	if p == "." {
		return ""
	}
	return p
}

func matchEnvironment(environments map[string]string, stackPath, instance string) (key, value string) {
	stackPath, _ = v1.SplitStackKey(NormalizePath(stackPath))
	stackPath += "/"
	ok, bestLen, bestInstance := false, -1, false
	for _, k := range sortedKeys(environments) {
		prefix, inst, hasInstance := splitEnvironmentKey(k)
		if hasInstance && inst != instance {
			continue
		}
		p := normalizeEnvironmentPrefix(prefix)
		switch {
		case p != "":
			p += "/"
		case !hasInstance:
			continue
		}
		if !strings.HasPrefix(stackPath, p) {
			continue
		}
		if !ok || (hasInstance && !bestInstance) || (hasInstance == bestInstance && len(p) > bestLen) {
			key, value, ok, bestLen, bestInstance = k, environments[k], true, len(p), hasInstance
		}
	}
	return key, value
}
