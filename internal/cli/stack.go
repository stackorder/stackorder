package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	tfjson "github.com/hashicorp/terraform-json"
	"github.com/mattn/go-shellwords"
	"github.com/spf13/cobra"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/client"
	"github.com/stackorder/stackorder/internal/config"
	"github.com/stackorder/stackorder/internal/tf"
)

const (
	maxErrorText   = 64 * 1024
	errorTailLines = 40
	envDataDir     = "TF_DATA_DIR"
	envWorkspace   = "TF_WORKSPACE"
	envCLIArgs     = "TF_CLI_ARGS"
	workspaceFile  = "environment"
	stateTimeout   = 5 * time.Minute
	resultMargin   = 64 * 1024
)

var (
	reportTimeout           = 30 * time.Second
	actionsInterruptTimeout = 5 * time.Second
	actionsReportTimeout    = 3 * time.Second
)

type instanceKeyError struct{ error }

func (e instanceKeyError) Unwrap() error { return e.error }

type stack struct {
	key       string
	path      string
	workspace string
	dir       string
	cfg       *v1.RepoConfig
	eff       config.Effective
	// declared holds the warnings of reading the stack's declared tool version.
	declared []string
}

func loadStack(ctx context.Context, root, key string) (*stack, error) {
	key = config.NormalizePath(key)
	p, suffix := v1.SplitStackKey(key)
	if p == "" || p == ".." || strings.HasPrefix(p, "../") {
		return nil, fmt.Errorf("stack %q: not a repository relative directory", key)
	}
	cfg, _, err := config.Load(root)
	if err != nil {
		return nil, fmt.Errorf("loading %s: %w", config.RootFile, err)
	}
	dir := filepath.Join(root, filepath.FromSlash(p))
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("stack %s: %w", key, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("stack %s: %s is not a directory", key, dir)
	}
	sc, _, err := config.LoadStack(dir)
	if err != nil {
		return nil, fmt.Errorf("stack %s: loading %s: %w", key, config.StackFile, err)
	}
	matched, err := config.MatchVarFiles(cfg, dir)
	if err != nil {
		return nil, fmt.Errorf("stack %s: %w", key, err)
	}
	names, err := config.InstanceNames(cfg, p, sc, matched)
	if err != nil {
		return nil, fmt.Errorf("stack %s: %w", key, err)
	}
	hasInstances := len(sc.Instances) > 0 || len(matched) > 0
	instance, resolved := suffix, sc
	switch {
	case hasInstances && suffix == "":
		return nil, instanceKeyError{fmt.Errorf("stack %s has instances; name one as %s:<instance> (%s)", p, p, strings.Join(names, ", "))}
	case hasInstances && !slices.Contains(names, suffix):
		return nil, instanceKeyError{fmt.Errorf("stack %s has no instance %q; its instances are %s", p, suffix, strings.Join(names, ", "))}
	case hasInstances:
	case suffix == "":
		instance = names[0]
	case suffix != names[0]:
		if err := config.ValidateInstanceName(suffix); err != nil {
			return nil, instanceKeyError{fmt.Errorf("stack %s: %w", key, err)}
		}
		adHoc := *sc
		adHoc.Workspace = suffix
		resolved = &adHoc
	}
	declared, err := declaredToolVersion(ctx, root, p, toolOverride(cmp.Or(resolved.Tool, cfg.Tool)))
	if err != nil {
		declared = config.DeclaredToolVersion{Warnings: []string{fmt.Sprintf("stack %s: the tool version it declares cannot be read and is not checked: %v", key, err)}}
	}
	eff, err := config.ResolveDeclared(cfg, p, resolved, instance, matched, declared)
	if err != nil {
		return nil, fmt.Errorf("stack %s: %w", key, err)
	}
	return &stack{key: eff.Key, path: p, workspace: eff.Workspace, dir: dir, cfg: cfg, eff: eff, declared: declared.Warnings}, nil
}

func backendConfig(root string, configured []string) []string {
	out := make([]string, 0, len(configured))
	for _, v := range configured {
		if !strings.Contains(v, "=") && !filepath.IsAbs(v) {
			v = filepath.Join(root, filepath.FromSlash(v))
		}
		out = append(out, v)
	}
	for _, v := range strings.Split(os.Getenv(EnvBackendConfig), ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func readBackend(dataDir string) (*v1.Backend, string) {
	data, err := os.ReadFile(filepath.Join(dataDir, "terraform.tfstate")) //nolint:gosec
	if err != nil {
		return nil, ""
	}
	var state struct {
		Backend *struct {
			Type   string         `json:"type"`
			Config map[string]any `json:"config"`
		} `json:"backend"`
	}
	if err := json.Unmarshal(data, &state); err != nil || state.Backend == nil || state.Backend.Type == "" {
		return nil, ""
	}
	str := func(k string) string {
		s, _ := state.Backend.Config[k].(string)
		return s
	}
	lockfile, _ := state.Backend.Config["use_lockfile"].(bool)
	prefix, set := state.Backend.Config["workspace_key_prefix"].(string)
	if !set {
		prefix = config.DefaultWorkspaceKeyPrefix
	}
	return &v1.Backend{
		Type:               state.Backend.Type,
		Bucket:             str("bucket"),
		Key:                str("key"),
		Region:             str("region"),
		DynamoDBTable:      str("dynamodb_table"),
		UseLockfile:        lockfile,
		WorkspaceKeyPrefix: str("workspace_key_prefix"),
		Endpoint:           backendEndpoint(state.Backend.Config),
	}, prefix
}

// backendEndpoint returns the S3 endpoint an initialized S3 backend
// configures: endpoints.s3, else the deprecated endpoint. An endpoint the
// backend takes from the environment, such as AWS_ENDPOINT_URL_S3, is not
// in its configuration and yields "".
func backendEndpoint(cfg map[string]any) string {
	if endpoints, ok := cfg["endpoints"].(map[string]any); ok {
		if s3, _ := endpoints["s3"].(string); strings.TrimSpace(s3) != "" {
			return config.S3Endpoint(s3)
		}
	}
	endpoint, _ := cfg["endpoint"].(string)
	return config.S3Endpoint(endpoint)
}

func stateObject(be *v1.Backend, prefix, workspace string) *v1.StateObject {
	if be == nil || be.Type != "s3" || be.Bucket == "" || be.Key == "" {
		return nil
	}
	return &v1.StateObject{
		Bucket:   be.Bucket,
		Key:      config.ResolvedStateObjectKey(prefix, workspace, be.Key),
		Region:   be.Region,
		Endpoint: be.Endpoint,
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func errorExcerpt(output string) string {
	lines := strings.SplitAfter(output, "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "│╷╵")), "Error:") {
			return strings.TrimSpace(strings.Join(lines[i:], ""))
		}
	}
	if len(lines) > errorTailLines {
		lines = lines[len(lines)-errorTailLines:]
	}
	return strings.TrimSpace(strings.Join(lines, ""))
}

type session struct {
	a        *app
	gh       *Context
	root     string
	key      string
	runID    string
	st       *stack
	mode     v1.RunMode
	secrets  []string
	redactor *tf.Redactor
	out      io.Writer
	errOut   io.Writer
	masks    []*maskWriter
	flushers []func() error
	start    time.Time
	unwatch  func()
	// lockTimeout is the --lock-timeout flag; nil when it was not given.
	lockTimeout *time.Duration
	// variant is the plan variant the session plans with; nil for an ordinary plan.
	variant *v1.PlanVariant

	tool        v1.Tool
	bin         string
	toolVersion string
	// toolVersionSource is the file the version the stack wants comes from.
	toolVersionSource string
	backend           *v1.Backend
	state             *v1.StateObject
}

func (a *app) newSession(ctx context.Context, key, runID string, mode v1.RunMode) (*session, error) {
	gh, err := a.github(ctx)
	if err != nil {
		return nil, err
	}
	key = config.NormalizePath(strings.TrimSpace(key))
	if key == "" {
		return nil, failed("--stack is required")
	}
	secrets := envSecrets()
	s := &session{
		a:        a,
		gh:       gh,
		root:     a.root,
		key:      key,
		runID:    firstNonEmpty(runID, os.Getenv(EnvRunID), gh.DispatchRunID),
		mode:     mode,
		secrets:  secrets,
		redactor: tf.NewRedactor(secrets),
		out:      a.toolOut(),
		errOut:   a.stderr,
		start:    time.Now(),
	}
	if gh.CI {
		for _, cmd := range tf.MaskCommands(secrets) {
			_, _ = fmt.Fprintln(a.toolOut(), cmd)
		}
		out := newMaskWriter(a.toolOut(), s.redactor, secrets)
		errOut := newMaskWriter(a.stderr, s.redactor, secrets)
		s.out, s.errOut = out, errOut
		s.masks = []*maskWriter{out, errOut}
		s.flushers = []func() error{out.Flush, errOut.Flush}
		warned := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			defer close(warned)
			a.annotate("warning", interruptWarning(mode, key))
		})
		s.unwatch = func() {
			if !stop() {
				<-warned
			}
		}
	}
	return s, nil
}

func interruptWarning(mode v1.RunMode, key string) string {
	return fmt.Sprintf("stackorder %s of %s was interrupted, so the running terraform, tofu or hook was asked to stop and release the state lock. "+
		"If it is killed before it exits, by stackorder after the interrupt timeout or with the job by the runner, the state lock of %s may still be held: check it before the next run, "+
		"as described under \"Cancelled job left the state lock\" in the Stackorder troubleshooting docs.", mode, key, key)
}

func (s *session) close() {
	if s.unwatch != nil {
		s.unwatch()
	}
}

func (s *session) interruptTimeout() time.Duration {
	if s.gh.CI {
		return actionsInterruptTimeout
	}
	return 0
}

func (s *session) reportTimeout() time.Duration {
	if s.gh.CI {
		return actionsReportTimeout
	}
	return reportTimeout
}

func (s *session) flush() {
	for _, f := range s.flushers {
		_ = f()
	}
}

func (s *session) loadStack(ctx context.Context) error {
	st, err := loadStack(ctx, s.root, s.key)
	if err != nil {
		return err
	}
	s.st, s.key = st, st.key
	s.addSecrets(configuredSecrets(st.eff.Env))
	return nil
}

func (s *session) addSecrets(values []string) {
	var fresh []string
	for _, v := range values {
		if !slices.Contains(s.secrets, v) {
			fresh = append(fresh, v)
		}
	}
	if len(fresh) == 0 {
		return
	}
	s.secrets = append(s.secrets, fresh...)
	s.a.secrets = append(s.a.secrets, fresh...)
	slices.Sort(s.secrets)
	s.redactor = tf.NewRedactor(s.secrets)
	if s.gh.CI {
		for _, cmd := range tf.MaskCommands(fresh) {
			_, _ = fmt.Fprintln(s.a.toolOut(), cmd)
		}
	}
	for _, m := range s.masks {
		m.setRedactor(s.redactor, fresh)
	}
}

func (s *session) stackEnv() map[string]string {
	env := s.st.eff.EnvFor(s.mode)
	if env == nil {
		env = map[string]string{}
	}
	env[tf.HookEnvStack] = s.key
	env[tf.HookEnvStackPath] = s.st.path
	env[tf.HookEnvInstance] = s.st.eff.Instance
	env[tf.HookEnvRunID] = s.runID
	env[tf.HookEnvServerURL] = s.a.server
	env[tf.HookEnvRepository] = s.gh.Repository
	return env
}

func (s *session) toolEnv(name string) string {
	if v, ok := s.stackEnv()[name]; ok {
		return v
	}
	return os.Getenv(name)
}

func (s *session) dataDir() string {
	dir := s.toolEnv(envDataDir)
	switch {
	case dir == "":
		return filepath.Join(s.st.dir, ".terraform")
	case !filepath.IsAbs(dir):
		return filepath.Join(s.st.dir, dir)
	}
	return dir
}

func (s *session) toolWorkspace(dataDir string) string {
	if ws := s.toolEnv(envWorkspace); ws != "" {
		return ws
	}
	data, _ := os.ReadFile(filepath.Join(dataDir, workspaceFile))
	return strings.TrimSpace(string(data))
}

func (s *session) varFiles() ([]string, error) {
	for _, f := range s.st.eff.VarFiles {
		p := filepath.FromSlash(f)
		if !filepath.IsAbs(p) {
			p = filepath.Join(s.st.dir, p)
		}
		if !fileExists(p) {
			return nil, fmt.Errorf("stack %s: var file %s does not exist (%s)", s.key, f, p)
		}
	}
	return s.st.eff.VarFiles, nil
}

func toolOverride(configured v1.Tool) v1.Tool {
	if v := strings.TrimSpace(os.Getenv(EnvTool)); v != "" {
		return v1.Tool(strings.ToLower(v))
	}
	return configured
}

func (s *session) detectTool(ctx context.Context) error {
	tool := toolOverride(s.st.eff.Tool)
	bin, err := tf.Detect(tool)
	if err != nil {
		return err
	}
	ver, isTofu, err := tf.Version(ctx, bin)
	if err != nil {
		return err
	}
	actual := v1.ToolTerraform
	if isTofu {
		actual = v1.ToolTofu
	}
	if actual != cmp.Or(tool, v1.ToolTerraform) {
		s.a.warn(fmt.Sprintf("stack %s is configured for %s but %s reports %s %s", s.key, tool, bin, actual, ver))
	}
	for _, w := range append(slices.Clone(s.st.declared), s.st.eff.ToolVersionWarnings...) {
		s.a.warn(w)
	}
	want, source := s.st.eff.ToolVersion, s.st.eff.ToolVersionSource
	if env := strings.TrimSpace(os.Getenv(EnvToolVersion)); env != "" {
		want, source = env, EnvToolVersion
	}
	if want != "" && !config.VersionMatches(want, ver) {
		s.a.warn(fmt.Sprintf("stack %s wants %s %s but %s is %s", s.key, actual, want, bin, ver))
	}
	if r, bad := config.UnsatisfiedRequirement(ver, s.st.eff.RequiredVersions); bad {
		s.a.warn(fmt.Sprintf("stack %s requires %s %s in %s but %s is %s", s.key, actual, r.Constraint, r.Source, bin, ver))
	}
	s.tool, s.bin, s.toolVersion, s.toolVersionSource = actual, bin, ver, source
	s.a.log.Debug("detected tool", "tool", actual, "version", ver, "bin", bin)
	return nil
}

func (s *session) runner() *tf.Runner {
	env := s.stackEnv()
	vars := make([]string, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		vars = append(vars, k+"="+env[k])
	}
	return &tf.Runner{Bin: s.bin, Dir: s.st.dir, Env: vars, Stdout: s.out, Stderr: s.errOut, Workspace: s.st.workspace, InterruptTimeout: s.interruptTimeout()}
}

// lockTimeoutFlag holds the --lock-timeout flag of plan, apply and drift.
type lockTimeoutFlag struct {
	value string
}

func (f *lockTimeoutFlag) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.value, "lock-timeout", "",
		"how long to wait for a state lock another process holds, such as 10m; 0 fails at once (default state_lock_timeout, else 5m)")
}

func (f *lockTimeoutFlag) parse(cmd *cobra.Command) (*time.Duration, error) {
	if !cmd.Flags().Changed("lock-timeout") {
		return nil, nil
	}
	d, err := config.ParseLockTimeout(f.value)
	if err != nil {
		return nil, failed("--lock-timeout: %w", err)
	}
	return &d, nil
}

// lockOptions returns the -lock and -lock-timeout values for a plan or an
// apply command. TF_CLI_ARGS and TF_CLI_ARGS_<command> come before the
// arguments the CLI passes, so a flag they already carry is not passed
// again, except a --lock-timeout given on the command line, which is passed
// even when it is 0. A -lock they carry decides whether the command locks.
func (s *session) lockOptions(command string) (*bool, *time.Duration) {
	flags := s.envCLIFlags(command)
	envLock, envSetsLock := cliBool(flags, "lock")
	switch {
	case !envSetsLock && !s.st.eff.StateLockFor(s.mode):
		return tf.Bool(false), nil
	case envSetsLock && !envLock:
		return nil, nil
	case s.lockTimeout != nil:
		return nil, s.lockTimeout
	case cliFlagSet(flags, "lock-timeout"):
		return nil, nil
	}
	if d := s.st.eff.LockTimeoutFor(s.mode); d > 0 {
		return nil, &d
	}
	return nil, nil
}

// envCLIFlags returns the flags TF_CLI_ARGS_<command> and TF_CLI_ARGS pass, in the order the tool reads them.
func (s *session) envCLIFlags(command string) []string {
	return cliFlags(append(shellFields(s.toolEnv(envCLIArgs+"_"+command)), shellFields(s.toolEnv(envCLIArgs))...))
}

var cliValueFlags = map[string]bool{
	"backup": true, "exclude": true, "exclude-file": true, "generate-config-out": true, "lock-timeout": true, "out": true,
	"parallelism": true, "replace": true, "state": true, "state-out": true, "target": true, "target-file": true, "var": true, "var-file": true,
}

// cliFlags returns the flags in args without their dashes, skipping the word
// after a flag that takes a value, which the tool reads as that value.
func cliFlags(args []string) []string {
	var flags []string
	for i := 0; i < len(args); i++ {
		if !strings.HasPrefix(args[i], "-") {
			continue
		}
		flag := strings.TrimLeft(args[i], "-")
		flags = append(flags, flag)
		if name, _, hasValue := strings.Cut(flag, "="); !hasValue && cliValueFlags[name] {
			i++
		}
	}
	return flags
}

func cliFlagSet(flags []string, name string) bool {
	return slices.ContainsFunc(flags, func(f string) bool {
		n, _, _ := strings.Cut(f, "=")
		return n == name
	})
}

// cliBool reports whether flags set the boolean flag name, and its last value.
func cliBool(flags []string, name string) (value, set bool) {
	for _, f := range flags {
		n, v, hasValue := strings.Cut(f, "=")
		if n != name {
			continue
		}
		set, value = true, true
		if b, err := strconv.ParseBool(v); hasValue && err == nil {
			value = b
		}
	}
	return value, set
}

// shellFields splits s into words with the parser and options the tool uses
// for TF_CLI_ARGS.
func shellFields(s string) []string {
	fields, err := shellwords.Parse(s)
	if err != nil {
		return nil
	}
	return fields
}

func (s *session) planOptions(out string, varFiles []string) tf.PlanOptions {
	lock, timeout := s.lockOptions("plan")
	opts := tf.PlanOptions{Out: out, DetailedExitCode: true, VarFiles: varFiles, Lock: lock, LockTimeout: timeout}
	if s.variant != nil {
		opts.Replace, opts.RefreshOnly = s.variant.Replace, s.variant.RefreshOnly
	}
	switch {
	case opts.RefreshOnly && s.envSkipsRefresh():
		opts.Refresh = tf.Bool(true)
	case !opts.RefreshOnly && !s.st.eff.RefreshFor(s.mode):
		opts.Refresh = tf.Bool(false)
	}
	return opts
}

func (s *session) refreshOnly() bool { return s.variant != nil && s.variant.RefreshOnly }

// summarize digests a plan the session made or is applying, reading its
// drift when it is a refresh-only plan.
func (s *session) summarize(p *tfjson.Plan) v1.PlanSummary {
	if s.refreshOnly() {
		return tf.SummarizeRefreshOnly(p)
	}
	return tf.Summarize(p)
}

func (s *session) addressSet(p *tfjson.Plan) []string {
	if s.refreshOnly() {
		return tf.RefreshOnlyAddressSet(p)
	}
	return tf.AddressSet(p)
}

func (s *session) noChanges(p *tfjson.Plan) bool {
	if s.refreshOnly() {
		return tf.NoRefreshOnlyChanges(p)
	}
	return tf.NoChanges(p)
}

func (s *session) sameChanges(a, b *tfjson.Plan) bool {
	if s.refreshOnly() {
		return tf.SameRefreshOnlyChanges(a, b)
	}
	return tf.SameChanges(a, b)
}

// echoedVariant is the variant a result reports its job planned with.
func (s *session) echoedVariant() *v1.PlanVariant {
	if !s.variant.Active() {
		return nil
	}
	return &v1.PlanVariant{Replace: s.variant.Replace, RefreshOnly: s.variant.RefreshOnly}
}

// envSkipsRefresh reports whether TF_CLI_ARGS or TF_CLI_ARGS_plan pass -refresh=false.
func (s *session) envSkipsRefresh() bool {
	refresh, set := cliBool(s.envCLIFlags("plan"), "refresh")
	return set && !refresh
}

// plansWithoutRefresh reports whether the plans of the session skip refreshing state.
func (s *session) plansWithoutRefresh() bool {
	return !s.refreshOnly() && (!s.st.eff.RefreshFor(s.mode) || s.envSkipsRefresh())
}

func (s *session) noRefreshMark() *bool {
	if s.plansWithoutRefresh() {
		return tf.Bool(true)
	}
	return nil
}

func (s *session) init(ctx context.Context, r *tf.Runner) error {
	dataDir := s.dataDir()
	opts := tf.InitOptions{Reconfigure: len(s.st.eff.BackendConfig) > 0}
	if opts.Reconfigure {
		if err := os.Remove(filepath.Join(dataDir, workspaceFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("resetting the selected workspace: %w", err)
		}
	}
	locked, lockErr := tf.LockedH1Hashes(s.st.dir)
	if lockErr != nil && !errors.Is(lockErr, fs.ErrNotExist) {
		s.a.log.Debug("not checking the lock file", "stack", s.key, "err", lockErr)
	}
	if err := r.Init(ctx, backendConfig(s.root, s.st.eff.BackendConfig), opts); err != nil {
		return err
	}
	if lockErr == nil {
		s.checkLockFile(locked)
	}
	var prefix string
	s.backend, prefix = readBackend(dataDir)
	if s.st.workspace != "" {
		if err := r.SelectWorkspace(ctx); err != nil {
			return err
		}
	}
	s.state = stateObject(s.backend, prefix, s.toolWorkspace(dataDir))
	return nil
}

func (s *session) checkLockFile(before map[string][]string) {
	after, err := tf.LockedH1Hashes(s.st.dir)
	if err != nil {
		return
	}
	if gained := tf.ProvidersGainingH1(before, after); len(gained) > 0 {
		s.a.warn(lockFileWarning(s.key, s.st.path, s.tool, gained))
	}
}

func lockFileWarning(key, path string, tool v1.Tool, providers []string) string {
	platform := runtime.GOOS + "_" + runtime.GOARCH
	command := string(cmp.Or(tool, v1.ToolTerraform)) + " providers lock -platform=" + platform
	return fmt.Sprintf("stack %s: %s has no %s checksum for %s, so init could not install them from the provider plugin cache and downloaded them. "+
		"Run `%s` in %s and commit %s, so that runs on %s can use the cache.",
		key, tf.LockFileName, platform, strings.Join(providers, ", "), command, cmp.Or(path, "."), tf.LockFileName, platform)
}

func (s *session) runHook(ctx context.Context, name, planFile, planJSON string) error {
	env := s.stackEnv()
	env[tf.HookEnvPlanFile] = planFile
	env[tf.HookEnvPlanJSON] = planJSON
	ran, err := tf.RunHook(ctx, s.root, name, env, s.out, s.errOut, s.interruptTimeout())
	if ran {
		s.a.log.Info("ran hook", "hook", name, "stack", s.key)
	}
	if err != nil {
		return fmt.Errorf("%s hook: %w", name, err)
	}
	return nil
}

func (s *session) planDir() (string, error) {
	dir := firstNonEmpty(os.Getenv(EnvPlanDir), DefaultPlanDir)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(s.root, filepath.FromSlash(dir))
	}
	if err := os.MkdirAll(dir, 0o750); err != nil { //nolint:gosec
		return "", fmt.Errorf("creating the plan directory: %w", err)
	}
	return dir, nil
}

func (s *session) artifact(sha string) string {
	return v1.PlanArtifactName(s.key, cmp.Or(sha, "local"))
}

func planJSONPath(planFile string) string {
	return strings.TrimSuffix(planFile, filepath.Ext(planFile)) + ".json"
}

func (s *session) writePlanJSON(ctx context.Context, r *tf.Runner, planFile, jsonFile string) (*tfjson.Plan, error) {
	raw, err := r.ShowJSONRaw(ctx, planFile)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(jsonFile, raw, 0o600); err != nil {
		return nil, fmt.Errorf("writing the plan JSON: %w", err)
	}
	return tf.ParsePlanJSON(raw)
}

func (s *session) planText(ctx context.Context, r *tf.Runner, planFile string) (string, bool, error) {
	if s.st.eff.PlanOutput == v1.PlanOutputSummary {
		return "", false, nil
	}
	text, err := r.ShowText(ctx, planFile)
	if err != nil {
		return "", false, err
	}
	out, cut := tf.Truncate(visibleNUL(s.redactor.Redact(text)), tf.MaxPlanText)
	return out, cut, nil
}

func (s *session) readResources(ctx context.Context, r *tf.Runner) *v1.ResourceList {
	if ctx.Err() != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, stateTimeout)
	defer cancel()
	items, err := stateResources(ctx, r)
	if err != nil {
		s.a.warn(fmt.Sprintf("reading the resource list of %s from its state failed, so the result carries none: %v", s.key, err))
		return nil
	}
	items = tf.RedactResources(items, s.redactor)
	return &v1.ResourceList{Total: len(items), Items: items}
}

func stateResources(ctx context.Context, r *tf.Runner) ([]v1.StackResource, error) {
	raw, err := r.ShowStateJSONRaw(ctx)
	if err != nil {
		return nil, err
	}
	state, err := tf.ParseStateJSON(raw)
	if err != nil {
		return nil, err
	}
	if state.Values == nil {
		return tf.Resources(nil), nil
	}
	return tf.Resources(state.Values.RootModule), nil
}

func resourceBudget(res v1.StackResult) int {
	res.Resources = nil
	data, err := json.Marshal(res)
	if err != nil {
		return 0
	}
	return v1.MaxResultBytes - len(data) - resultMargin
}

func (s *session) fail(res *v1.StackResult, err error) {
	res.Status = v1.ResultError
	text := err.Error()
	var exitErr *tf.ExitError
	var refusal *ExitError
	switch {
	case errors.As(err, &exitErr):
		res.Status = v1.ResultFailure
		res.ExitCode = exitErr.ExitCode
		if exitErr.Output != "" {
			output := s.redactor.Redact(exitErr.Output)
			text += "\n\n" + errorExcerpt(output)
			if !exitErr.FromHook() {
				res.StateLock = tf.ParseStateLock(visibleNUL(output))
			}
		}
	case errors.As(err, &refusal) && refusal.Code == ExitRefused:
		res.Status = v1.ResultFailure
		res.ExitCode = ExitRefused
	default:
		res.ExitCode = ExitFailure
	}
	res.ErrorText, _ = tf.Truncate(visibleNUL(s.redactor.Redact(text)), maxErrorText)
}

// visibleNUL replaces each NUL, which the server cannot store, with U+FFFD.
func visibleNUL(text string) string {
	return strings.ReplaceAll(text, "\x00", "\uFFFD")
}

func (s *session) finalize(res *v1.StackResult) {
	res.JobURL = s.gh.JobURL()
	res.Tool = s.tool
	res.ToolVersion = s.toolVersion
	res.Backend = s.backend
	res.State = s.state
	res.DurationMS = time.Since(s.start).Milliseconds()
	res.Resources = tf.FitResources(res.Resources, resourceBudget(*res))
}

func (s *session) post(ctx context.Context, res *v1.StackResult) error {
	cl, err := s.a.newClient(s.gh, !s.gh.CI)
	if err != nil {
		return err
	}
	err = postResult(ctx, cl, s.reportTimeout(), s.runID, s.key, *res)
	if apiErr, ok := resourcesRefused(err); ok && res.Resources != nil {
		s.a.warn(fmt.Sprintf("the server refused the %s result of %s with its resource list (%d %s), so it is reported again without the list", res.Mode, s.key, apiErr.Status, apiErr.Code))
		res.Resources = nil
		err = postResult(ctx, cl, s.reportTimeout(), s.runID, s.key, *res)
	}
	if err != nil {
		return fmt.Errorf("reporting the %s result of %s to run %s: %w", res.Mode, s.key, s.runID, err)
	}
	return nil
}

func postResult(ctx context.Context, cl *client.Client, timeout time.Duration, runID, key string, res v1.StackResult) error {
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
	}
	_, err := cl.PostResult(ctx, runID, key, res)
	return err
}

func resourcesRefused(err error) (*client.Error, bool) {
	var apiErr *client.Error
	if !errors.As(err, &apiErr) {
		return nil, false
	}
	if apiErr.Status == http.StatusRequestEntityTooLarge {
		return apiErr, true
	}
	if apiErr.Status != http.StatusBadRequest || apiErr.Code != client.CodeInvalid {
		return nil, false
	}
	details, _ := apiErr.Details.(map[string]any)
	field, _ := details["field"].(string)
	return apiErr, strings.HasPrefix(field, "resources")
}

func (s *session) report(ctx context.Context, res *v1.StackResult) (unconfirmed bool, reason string, err error) {
	switch {
	case s.a.server == "":
		return true, "no server is configured", nil
	case s.runID == "":
		return true, "no run id was given, so the result was not reported", nil
	case !s.gh.CI && strings.TrimSpace(os.Getenv(EnvAPIKey)) == "":
		return true, "outside GitHub Actions the server needs " + EnvAPIKey, nil
	}
	err = s.post(ctx, res)
	switch {
	case err == nil:
		return false, "", nil
	case isUnreachable(err):
		return true, "the server is unreachable: " + err.Error(), nil
	}
	return true, "", err
}

type stackOutput struct {
	Stack       string         `json:"stack"`
	RunID       string         `json:"run_id,omitempty"`
	PlanFile    string         `json:"plan_file,omitempty"`
	PlanFiles   string         `json:"plan_files,omitempty"`
	Unconfirmed bool           `json:"unconfirmed"`
	Result      v1.StackResult `json:"result"`
}

func (s *session) print(out stackOutput, line string) error {
	if s.a.format == formatJSON {
		out.Stack, out.RunID = s.key, s.runID
		return s.a.writeJSON(out)
	}
	_, err := fmt.Fprintf(s.a.stdout, "%s: %s\n", s.key, line)
	return err
}
