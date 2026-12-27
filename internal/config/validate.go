package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"

	v1 "github.com/stackorder/stackorder/api/v1"
)

// MaxInstanceNameLength is the longest instance name accepted.
const MaxInstanceNameLength = 64

// MaxEnvironmentNameLength is the longest GitHub environment name, in
// characters, that a stack's environment may render to.
const MaxEnvironmentNameLength = 255

var (
	instanceNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	envNamePattern      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// ReservedEnvPrefixes are the prefixes an env variable configured in
// stackorder.yaml or .stackorder.yaml may not start with.
var ReservedEnvPrefixes = []string{"STACKORDER_", "GITHUB_", "ACTIONS_", "RUNNER_"}

// ReservedEnvNames are the env variable names that may not be configured.
var ReservedEnvNames = []string{"PATH", "HOME"}

// GitHubProviderEnvNames are the GitHub Terraform provider's variables, which
// may be configured although they start with the reserved GITHUB_ prefix.
// The CLI reads only GITHUB_TOKEN for itself, from its own process
// environment, as the fallback checks' token when STACKORDER_GITHUB_TOKEN is
// unset or empty; a configured env value reaches the tool and the hooks only.
var GitHubProviderEnvNames = []string{
	"GITHUB_TOKEN", "GITHUB_OWNER", "GITHUB_BASE_URL",
	"GITHUB_APP_ID", "GITHUB_APP_INSTALLATION_ID", "GITHUB_APP_PEM_FILE",
}

// ValidateInstanceName checks an instance name: [A-Za-z0-9][A-Za-z0-9._-]*,
// at most MaxInstanceNameLength characters and never "default" in any
// letter case.
func ValidateInstanceName(name string) error {
	switch {
	case name == "":
		return errors.New("empty instance name")
	case len(name) > MaxInstanceNameLength:
		return fmt.Errorf("instance name %q is longer than %d characters", name, MaxInstanceNameLength)
	case strings.EqualFold(name, v1.DefaultEnvironment):
		return fmt.Errorf("instance name %q is reserved", name)
	case !instanceNamePattern.MatchString(name):
		return fmt.Errorf("instance name %q must match [A-Za-z0-9][A-Za-z0-9._-]*", name)
	}
	return nil
}

// ValidateEnvName checks the name of a configured env variable:
// [A-Za-z_][A-Za-z0-9_]*, not starting with a ReservedEnvPrefixes entry
// unless it is one of GitHubProviderEnvNames, and not one of
// ReservedEnvNames, all compared without regard to case.
func ValidateEnvName(name string) error {
	if !envNamePattern.MatchString(name) {
		return fmt.Errorf("variable name %q must match [A-Za-z_][A-Za-z0-9_]*", name)
	}
	upper := strings.ToUpper(name)
	if slices.Contains(GitHubProviderEnvNames, upper) {
		return nil
	}
	for _, prefix := range ReservedEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return fmt.Errorf("variable name %q uses the reserved prefix %s", name, prefix)
		}
	}
	if slices.Contains(ReservedEnvNames, upper) {
		return fmt.Errorf("variable name %q is reserved", name)
	}
	return nil
}

type addFunc func(format string, args ...any)

func isAbsPath(p string) bool {
	return strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") || filepath.IsAbs(p)
}

func validateTemplateField(add addFunc, key, value string) {
	if err := checkTemplate(value); err != nil {
		add("%s: %v", key, err)
	}
}

func validateWorkspace(add addFunc, key, ws string) {
	if isTemplate(ws) {
		validateTemplateField(add, key, ws)
		return
	}
	if strings.ContainsAny(ws, "/: \t") {
		add("%s: %q contains invalid characters", key, ws)
	}
}

func validateDependsOn(add addFunc, key string, deps []string) {
	for i, d := range deps {
		rendered, err := Render(d, sampleTemplateData)
		if err != nil {
			add("%s[%d]: %v", key, i, err)
			continue
		}
		if _, _, err := ParseDependency(rendered); err != nil {
			add("%s[%d]: %v", key, i, err)
		}
	}
}

func validateIgnoreInferred(add addFunc, key string, keys []string) {
	for i, k := range keys {
		if k == "" {
			add("%s[%d]: empty stack key", key, i)
			continue
		}
		validateTemplateField(add, fmt.Sprintf("%s[%d]", key, i), k)
	}
}

func validateOutputs(add addFunc, prefix string, o *v1.OutputsConfig) {
	if o == nil {
		return
	}
	validateReaders(add, prefix+"readers", o.Readers)
	switch o.Sensitive {
	case "", v1.OutputsShare, v1.OutputsWithhold:
	default:
		add("%ssensitive: %q is not one of share, withhold", prefix, o.Sensitive)
	}
}

func validateReaders(add addFunc, key string, readers []string) {
	for i, r := range readers {
		k := fmt.Sprintf("%s[%d]", key, i)
		if isTemplate(r) {
			validateTemplateField(add, k, r)
			continue
		}
		if _, _, err := parseReader(r); err != nil {
			add("%s: %v", k, err)
		}
	}
}

func validateTeams(add addFunc, key string, teams []string) {
	for i, t := range teams {
		if t == "" {
			add("%s[%d]: empty team", key, i)
		}
	}
}

func validateBackendConfig(add addFunc, key string, values []string) {
	for i, v := range values {
		k := fmt.Sprintf("%s[%d]", key, i)
		switch name, _, isPair := strings.Cut(v, "="); {
		case strings.TrimSpace(v) == "":
			add("%s: empty entry", k)
		case isTemplate(v):
			validateTemplateField(add, k, v)
		case isPair && strings.TrimSpace(name) == "":
			add("%s: %q has no attribute name before =", k, v)
		case !isPair && isAbsPath(v):
			add("%s: %q must be a repository relative file", k, v)
		}
	}
}

func validateVarFiles(add addFunc, key string, values []string) {
	for i, v := range values {
		k := fmt.Sprintf("%s[%d]", key, i)
		switch {
		case strings.TrimSpace(v) == "":
			add("%s: empty path", k)
		case isTemplate(v):
			validateTemplateField(add, k, v)
		case isAbsPath(v):
			add("%s: %q must be a stack relative file", k, v)
		}
	}
}

func validatePlanFiles(add addFunc, key string, patterns []string) {
	for i, p := range patterns {
		k := fmt.Sprintf("%s[%d]", key, i)
		switch {
		case strings.TrimSpace(p) == "":
			add("%s: empty glob", k)
		case isAbsPath(p):
			add("%s: %q must be a stack relative glob", k, p)
		case !doublestar.ValidatePattern(p):
			add("%s: %q is not a valid glob", k, p)
		case innerParent(p):
			add("%s: %q may use .. only at its start", k, p)
		case strings.HasSuffix(p, "/"):
			add("%s: %q matches only directories, and only files are archived", k, p)
		}
	}
}

func validateWatch(add addFunc, key string, patterns []string) {
	for i, p := range patterns {
		k := fmt.Sprintf("%s[%d]", key, i)
		switch {
		case strings.TrimSpace(p) == "":
			add("%s: empty glob", k)
		case strings.HasPrefix(p, "/") || filepath.IsAbs(p):
			add("%s: %q must be a stack relative glob", k, p)
		case !doublestar.ValidatePattern(p):
			add("%s: %q is not a valid glob", k, p)
		case parentAfterWildcard(p):
			add("%s: %q may use .. only before its glob characters", k, p)
		case dotInBraces(p):
			add("%s: %q may not use . or .. elements inside braces", k, p)
		case escapedDot(p):
			add("%s: %q may not escape the dots of a . or .. element", k, p)
		case strings.HasSuffix(p, "/"):
			add("%s: %q matches only directories, and only changed files are matched", k, p)
		}
	}
}

func dotInBraces(pattern string) bool {
	depth, class, start := 0, false, 0
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch {
		case c == '\\':
			i++
			continue
		case class:
			class = c != ']'
			continue
		case c == '[':
			class = true
			continue
		case c != '/' && c != '{' && (depth == 0 || c != ',' && c != '}'):
			continue
		}
		if e := unescapeGlob(pattern[start:i]); depth > 0 && (e == "." || e == "..") {
			return true
		}
		start = i + 1
		switch c {
		case '{':
			depth++
		case '}':
			depth--
		}
	}
	return false
}

func escapedDot(pattern string) bool {
	for _, e := range globElements(pattern) {
		if u := unescapeGlob(e); u != e && (u == "." || u == "..") {
			return true
		}
	}
	return false
}

func unescapeGlob(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func parentAfterWildcard(pattern string) bool {
	wildcard := false
	for _, e := range globElements(pattern) {
		if e == ".." && wildcard {
			return true
		}
		wildcard = wildcard || strings.ContainsAny(e, globChars)
	}
	return false
}

func innerParent(pattern string) bool {
	elems := strings.Split(pattern, "/")
	i := 0
	for i < len(elems) && elems[i] == ".." {
		i++
	}
	return slices.Contains(elems[i:], "..")
}

func validateEnv(add addFunc, key string, env v1.EnvConfig) {
	for _, name := range sortedKeys(env) {
		k := key + "." + name
		if err := ValidateEnvName(name); err != nil {
			add("%s: %v", k, err)
		}
		value := env[name]
		if value.Modes == nil {
			validateTemplateField(add, k, value.Value)
			continue
		}
		if value.Modes.Plan == nil && value.Modes.Apply == nil && value.Modes.Drift == nil {
			add("%s: set at least one of plan, apply and drift", k)
		}
		for _, mv := range envModeValues(value.Modes) {
			validateTemplateField(add, k+"."+string(mv.mode), mv.value)
		}
	}
}

func validateInstance(add addFunc, prefix string, ic v1.InstanceConfig) {
	validateTemplateField(add, prefix+"environment", ic.Environment)
	validateWorkspace(add, prefix+"workspace", ic.Workspace)
	validateBackendConfig(add, prefix+"backend_config", ic.BackendConfig)
	validateVarFiles(add, prefix+"var_files", ic.VarFiles)
	validateWatch(add, prefix+"watch", ic.Watch)
	validateEnv(add, prefix+"env", ic.Env)
	validateStateLock(add, prefix, ic.StateLockTimeout, ic.StateLock)
	if ic.PlanOutput != "" && !validPlanOutput(ic.PlanOutput) {
		add("%splan_output: %q is not one of full, summary", prefix, ic.PlanOutput)
	}
	if ic.Apply != nil {
		validateTeams(add, prefix+"apply.allowed_teams", ic.Apply.AllowedTeams)
		validatePlanFiles(add, prefix+"apply.plan_files", ic.Apply.PlanFiles)
	}
	validateDependsOn(add, prefix+"depends_on", ic.DependsOn)
	validateIgnoreInferred(add, prefix+"ignore_inferred", ic.IgnoreInferred)
	validateOutputs(add, prefix+"outputs.", ic.Outputs)
}

// ParseLockTimeout parses a state lock timeout: a non-negative duration
// such as 5m or 90s, where 0 fails at once on a held lock.
func ParseLockTimeout(s string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("%q is not a duration such as 5m or 90s", s)
	}
	if d < 0 {
		return 0, fmt.Errorf("%q is negative", s)
	}
	return d, nil
}

func validateStateLock(add addFunc, prefix string, timeout *v1.LockTimeout, lock *v1.StateLock) {
	if timeout != nil {
		key := prefix + "state_lock_timeout"
		if timeout.Modes == nil {
			if _, err := ParseLockTimeout(timeout.Value); err != nil {
				add("%s: %v", key, err)
			}
		} else {
			modes := lockTimeoutModeValues(timeout.Modes)
			if len(modes) == 0 {
				add("%s: set at least one of plan, apply and drift", key)
			}
			for _, mv := range modes {
				if _, err := ParseLockTimeout(mv.value); err != nil {
					add("%s.%s: %v", key, mv.mode, err)
				}
			}
		}
	}
	if lock == nil || lock.Modes == nil {
		return
	}
	key := prefix + "state_lock"
	if lock.Modes.Plan == nil && lock.Modes.Apply == nil && lock.Modes.Drift == nil {
		add("%s: set at least one of plan, apply and drift", key)
	}
	if lock.Modes.Apply != nil && !*lock.Modes.Apply {
		add("%s.apply: an apply always takes the state lock; only plan and drift can run without it", key)
	}
}

func lockTimeoutModeValues(m *v1.LockTimeoutModes) []modeValue {
	return envModeValues(&v1.EnvModes{Plan: m.Plan, Apply: m.Apply, Drift: m.Drift})
}

type modeValue struct {
	mode  v1.RunMode
	value string
}

func envModeValues(m *v1.EnvModes) []modeValue {
	var out []modeValue
	for _, mv := range []struct {
		mode  v1.RunMode
		value *string
	}{{v1.ModePlan, m.Plan}, {v1.ModeApply, m.Apply}, {v1.ModeDrift, m.Drift}} {
		if mv.value != nil {
			out = append(out, modeValue{mv.mode, *mv.value})
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
