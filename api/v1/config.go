package v1

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
)

// ApplyMode says when applies happen relative to the merge.
type ApplyMode string

const (
	ApplyBeforeMerge ApplyMode = "before_merge"
	ApplyOnMerge     ApplyMode = "on_merge"
)

// CrossRepoMode says what happens to external dependents after an apply.
type CrossRepoMode string

const (
	CrossRepoOff  CrossRepoMode = "off"
	CrossRepoPlan CrossRepoMode = "plan"
)

// PlanOutput says how much of a plan reaches the server and the PR comment.
type PlanOutput string

const (
	PlanOutputFull    PlanOutput = "full"
	PlanOutputSummary PlanOutput = "summary"
)

// OutputsSensitive says whether the sensitive outputs of a stack reach the
// readers of its outputs.
type OutputsSensitive string

const (
	OutputsWithhold OutputsSensitive = "withhold"
	OutputsShare    OutputsSensitive = "share"
)

// RepoConfig is the root stackorder.yaml. Field defaults are applied by
// internal/config; the zero value is not valid on its own.
type RepoConfig struct {
	Version     int           `json:"version" yaml:"version"`
	Stacks      StacksConfig  `json:"stacks" yaml:"stacks"`
	Modules     ModulesConfig `json:"modules" yaml:"modules"`
	Tool        Tool          `json:"tool" yaml:"tool"`
	ToolVersion string        `json:"tool_version,omitempty" yaml:"tool_version"`
	// Environments maps path prefixes to GitHub environments. A key is
	// "prefix", "prefix:instance" or ":instance"; a value is a template.
	Environments map[string]string `json:"environments,omitempty" yaml:"environments"`
	Apply        ApplyConfig       `json:"apply" yaml:"apply"`
	Propagate    PropagateConfig   `json:"propagate" yaml:"propagate"`
	Drift        DriftConfig       `json:"drift" yaml:"drift"`
	PlanOutput   PlanOutput        `json:"plan_output" yaml:"plan_output"`
	// BackendConfig lists -backend-config values for init, before those of
	// the stack and the instance: "name=value", or a repository relative
	// file.
	BackendConfig []string `json:"backend_config,omitempty" yaml:"backend_config"`
	// VarFiles lists stack relative -var-file values for plan, before those
	// of the stack and the instance.
	VarFiles []string `json:"var_files,omitempty" yaml:"var_files"`
	// Env sets environment variables for the tool and the hooks.
	Env EnvConfig `json:"env,omitempty" yaml:"env"`
	// StateLockTimeout is how long plan, apply and drift wait for a state
	// lock another process holds.
	StateLockTimeout *LockTimeout `json:"state_lock_timeout,omitempty" yaml:"state_lock_timeout"`
	// StateLock set to false makes plan and drift run without taking the
	// state lock; an apply always takes it.
	StateLock *StateLock `json:"state_lock,omitempty" yaml:"state_lock"`
	// Refresh set to false makes plans skip refreshing state; drift checks always refresh.
	Refresh *bool `json:"refresh,omitempty" yaml:"refresh"`
	// Outputs shares the outputs of every stack; the readers of a stack or
	// an instance that sets its own replace these.
	Outputs *OutputsConfig `json:"outputs,omitempty" yaml:"outputs,omitempty"`
}

// StacksConfig controls stack discovery.
type StacksConfig struct {
	// Discover lists directory globs; a match is a stack when it contains a
	// terraform block with an s3 backend.
	Discover []string `json:"discover" yaml:"discover"`
	// Include lists directories that are stacks regardless of discovery.
	Include []string `json:"include,omitempty" yaml:"include"`
	// Ignore lists file globs whose changes never affect a stack.
	Ignore []string `json:"ignore" yaml:"ignore"`
	// IgnoreLockfile adds .terraform.lock.hcl to Ignore.
	IgnoreLockfile bool `json:"ignore_lockfile,omitempty" yaml:"ignore_lockfile"`
	// Exclude lists directory globs that are never stacks; it beats
	// Discover and Include.
	Exclude []string `json:"exclude,omitempty" yaml:"exclude"`
	// Instances derives the instances of stacks that declare none.
	Instances InstancesConfig `json:"instances,omitzero" yaml:"instances"`
}

// InstancesConfig derives the instance set of stacks that declare none.
type InstancesConfig struct {
	// FromVarFiles is a stack relative glob; every matching file is an
	// instance named by the file's base name up to its first ".".
	FromVarFiles string `json:"from_var_files,omitempty" yaml:"from_var_files"`
}

// ModulesConfig controls local module discovery.
type ModulesConfig struct {
	Paths []string `json:"paths" yaml:"paths"`
}

// ApplyConfig is the apply gate policy.
type ApplyConfig struct {
	Mode                   ApplyMode `json:"mode" yaml:"mode"`
	RequireApprovals       int       `json:"require_approvals" yaml:"require_approvals"`
	RequireCodeownerReview bool      `json:"require_codeowner_review,omitempty" yaml:"require_codeowner_review"`
	AllowedTeams           []string  `json:"allowed_teams,omitempty" yaml:"allowed_teams"`
	FourEyes               bool      `json:"four_eyes,omitempty" yaml:"four_eyes"`
	FromPlan               *bool     `json:"from_plan,omitempty" yaml:"from_plan"`
	// RequireCurrentBase refuses an apply when the default branch has
	// commits the planned head lacks that change a stack being applied.
	RequireCurrentBase *bool             `json:"require_current_base,omitempty" yaml:"require_current_base"`
	MaxParallel        int               `json:"max_parallel" yaml:"max_parallel"`
	BreakGlass         *BreakGlassConfig `json:"break_glass,omitempty" yaml:"break_glass"`
	SkipEmptyPlans     bool              `json:"skip_empty_plans,omitempty" yaml:"skip_empty_plans"`
	// CheckOwners maps a named check to the teams whose members may waive
	// its failed verdicts with "stackorder waive".
	CheckOwners map[string][]string `json:"check_owners,omitempty" yaml:"check_owners"`
}

// BreakGlassConfig names the teams whose members may comment "stackorder break-glass".
type BreakGlassConfig struct {
	Teams []string `json:"teams" yaml:"teams"`
}

// FromPlanEnabled returns FromPlan with its default of true.
func (a ApplyConfig) FromPlanEnabled() bool { return a.FromPlan == nil || *a.FromPlan }

// RequireCurrentBaseEnabled returns RequireCurrentBase with its default of
// true.
func (a ApplyConfig) RequireCurrentBaseEnabled() bool {
	return a.RequireCurrentBase == nil || *a.RequireCurrentBase
}

// PropagateConfig controls how changes ripple through the graph.
type PropagateConfig struct {
	Dependents *bool         `json:"dependents,omitempty" yaml:"dependents"`
	CrossRepo  CrossRepoMode `json:"cross_repo" yaml:"cross_repo"`
}

// DependentsEnabled returns Dependents with its default of true.
func (p PropagateConfig) DependentsEnabled() bool { return p.Dependents == nil || *p.Dependents }

// DriftConfig controls scheduled drift detection.
type DriftConfig struct {
	// Schedule is a five field cron expression; empty disables drift runs.
	Schedule  string `json:"schedule,omitempty" yaml:"schedule"`
	OpenIssue bool   `json:"open_issue,omitempty" yaml:"open_issue"`
}

// StackConfig is a per-stack .stackorder.yaml.
type StackConfig struct {
	// DependsOn lists stack keys, optionally qualified with "owner/repo//".
	DependsOn      []string          `json:"depends_on,omitempty" yaml:"depends_on"`
	Workspace      string            `json:"workspace,omitempty" yaml:"workspace"`
	Tool           Tool              `json:"tool,omitempty" yaml:"tool"`
	ToolVersion    string            `json:"tool_version,omitempty" yaml:"tool_version"`
	Environment    string            `json:"environment,omitempty" yaml:"environment"`
	Apply          *StackApplyConfig `json:"apply,omitempty" yaml:"apply"`
	PlanOutput     PlanOutput        `json:"plan_output,omitempty" yaml:"plan_output"`
	IgnoreInferred []string          `json:"ignore_inferred,omitempty" yaml:"ignore_inferred"`
	// Instances declares the instances of the directory, as a list of
	// names or a map from name to overrides.
	Instances     Instances `json:"instances,omitempty" yaml:"instances"`
	BackendConfig []string  `json:"backend_config,omitempty" yaml:"backend_config"`
	VarFiles      []string  `json:"var_files,omitempty" yaml:"var_files"`
	// Watch lists stack relative globs of other files the stack reads.
	Watch WatchList `json:"watch,omitempty" yaml:"watch"`
	Env   EnvConfig `json:"env,omitempty" yaml:"env"`
	// StateLockTimeout and StateLock replace the root's per run mode.
	StateLockTimeout *LockTimeout `json:"state_lock_timeout,omitempty" yaml:"state_lock_timeout"`
	StateLock        *StateLock   `json:"state_lock,omitempty" yaml:"state_lock"`
	// Refresh replaces the root's.
	Refresh *bool `json:"refresh,omitempty" yaml:"refresh"`
	// Outputs shares the outputs of every instance of the stack; its
	// readers replace the root's, and an instance that sets readers
	// replaces them.
	Outputs *OutputsConfig `json:"outputs,omitempty" yaml:"outputs,omitempty"`
}

// StackApplyConfig narrows the apply policy for one stack.
type StackApplyConfig struct {
	AllowedTeams []string `json:"allowed_teams,omitempty" yaml:"allowed_teams"`
	// PlanFiles lists stack relative globs of files the plan job writes
	// and the apply of the saved plan needs, such as archives built by a
	// data source; they travel with the plan file to the apply job.
	PlanFiles []string `json:"plan_files,omitempty" yaml:"plan_files"`
}

// InstanceConfig overrides the stack settings for one instance.
type InstanceConfig struct {
	Environment    string            `json:"environment,omitempty" yaml:"environment"`
	Workspace      string            `json:"workspace,omitempty" yaml:"workspace"`
	BackendConfig  []string          `json:"backend_config,omitempty" yaml:"backend_config"`
	VarFiles       []string          `json:"var_files,omitempty" yaml:"var_files"`
	Watch          WatchList         `json:"watch,omitempty" yaml:"watch"`
	Env            EnvConfig         `json:"env,omitempty" yaml:"env"`
	PlanOutput     PlanOutput        `json:"plan_output,omitempty" yaml:"plan_output"`
	Apply          *StackApplyConfig `json:"apply,omitempty" yaml:"apply"`
	DependsOn      []string          `json:"depends_on,omitempty" yaml:"depends_on"`
	IgnoreInferred []string          `json:"ignore_inferred,omitempty" yaml:"ignore_inferred"`
	// StateLockTimeout and StateLock replace those of the stack and the
	// root per run mode.
	StateLockTimeout *LockTimeout `json:"state_lock_timeout,omitempty" yaml:"state_lock_timeout"`
	StateLock        *StateLock   `json:"state_lock,omitempty" yaml:"state_lock"`
	// Refresh replaces those of the stack and the root.
	Refresh *bool `json:"refresh,omitempty" yaml:"refresh"`
	// Outputs shares the outputs of the instance; its readers replace
	// those of the stack and the root.
	Outputs *OutputsConfig `json:"outputs,omitempty" yaml:"outputs,omitempty"`
}

// WatchList is the watch setting of a stack or an instance.
type WatchList []string

// UnmarshalYAML refuses a null item, which yaml.v3 would drop.
func (w *WatchList) UnmarshalYAML(unmarshal func(any) error) error {
	var raw []any
	if err := unmarshal(&raw); err == nil {
		for i, item := range raw {
			if item == nil {
				return fmt.Errorf("watch[%d]: no value", i)
			}
		}
	}
	var list []string
	if err := unmarshal(&list); err != nil {
		return err
	}
	*w = list
	return nil
}

// OutputsConfig names the stacks that may read the root module outputs of a
// stack. The most specific level that sets Readers, instance over stack over
// root, replaces the others.
type OutputsConfig struct {
	// Readers lists patterns over the stack keys of this repository, or
	// "owner/repo//pattern" for stacks of another repository of the same
	// installation. Unset (nil) means the outputs are not shared; an empty
	// list shares them with no stack and withdraws a broader grant. JSON
	// encodes nil as null, apart from the empty list.
	Readers []string `json:"readers" yaml:"readers"`
	// Sensitive says whether sensitive outputs are served; empty means
	// OutputsWithhold.
	Sensitive OutputsSensitive `json:"sensitive,omitempty" yaml:"sensitive"`
}

// UnmarshalYAML decodes readers and sensitive, strictly when the decoder is
// strict, and refuses a null readers, which would read as unset (no reader
// is spelled []), and a null item, which yaml.v3 would drop.
func (o *OutputsConfig) UnmarshalYAML(unmarshal func(any) error) error {
	var raw map[string]any
	if err := unmarshal(&raw); err == nil {
		readers, ok := raw["readers"]
		if ok && readers == nil {
			return errors.New("outputs.readers: no value; write [] to share the outputs with no stack")
		}
		if list, ok := readers.([]any); ok {
			for i, item := range list {
				if item == nil {
					return fmt.Errorf("outputs.readers[%d]: no value", i)
				}
			}
		}
	}
	type plain OutputsConfig
	var p plain
	if err := unmarshal(&p); err != nil {
		return err
	}
	*o = OutputsConfig(p)
	return nil
}

// MarshalYAML leaves out unset readers, which yaml.v3 would encode as an
// empty list.
func (o OutputsConfig) MarshalYAML() (any, error) {
	out := struct {
		Readers   *[]string        `yaml:"readers,omitempty"`
		Sensitive OutputsSensitive `yaml:"sensitive,omitempty"`
	}{Sensitive: o.Sensitive}
	if o.Readers != nil {
		out.Readers = &o.Readers
	}
	return out, nil
}

// Instances maps instance names to their overrides. YAML and JSON accept
// a list of names or a map; JSON and YAML always encode the map form.
type Instances map[string]InstanceConfig

// Names returns the instance names in sorted order.
func (in Instances) Names() []string {
	names := make([]string, 0, len(in))
	for name := range in {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// UnmarshalYAML decodes a sequence of names or a mapping of overrides. It
// implements yaml.v3's function-based interface so that a strict decoder
// stays strict for the overrides. A null outputs of an override is refused,
// since it would read as unset and keep a broader grant.
func (in *Instances) UnmarshalYAML(unmarshal func(any) error) error {
	var raw any
	if err := unmarshal(&raw); err != nil {
		return err
	}
	switch list := raw.(type) {
	case []any:
		for i, item := range list {
			if item == nil {
				return fmt.Errorf("instances[%d]: empty instance name", i)
			}
		}
		var names []string
		if err := unmarshal(&names); err != nil {
			return err
		}
		return in.fromNames(names)
	case map[string]any, map[any]any:
		if err := refuseNullOutputs(raw); err != nil {
			return err
		}
		m := map[string]InstanceConfig{}
		if err := unmarshal(&m); err != nil {
			return err
		}
		*in = m
		return nil
	default:
		return errors.New("instances must be a list of names or a map from name to overrides")
	}
}

// UnmarshalJSON decodes an array of names or an object of overrides.
func (in *Instances) UnmarshalJSON(data []byte) error {
	switch trimmed := bytes.TrimSpace(data); {
	case bytes.Equal(trimmed, []byte("null")):
		*in = nil
		return nil
	case len(trimmed) > 0 && trimmed[0] == '[':
		var names []string
		if err := json.Unmarshal(trimmed, &names); err != nil {
			return err
		}
		return in.fromNames(names)
	default:
		var m map[string]InstanceConfig
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return err
		}
		*in = m
		return nil
	}
}

func refuseNullOutputs(raw any) error {
	overrides, _ := raw.(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(overrides)) {
		if o, ok := overrides[name].(map[string]any); ok {
			if outputs, set := o["outputs"]; set && outputs == nil {
				return fmt.Errorf("instances.%s.outputs: no value; write { readers: [] } to share the outputs with no stack", name)
			}
		}
	}
	return nil
}

func (in *Instances) fromNames(names []string) error {
	m := make(Instances, len(names))
	for _, name := range names {
		if _, dup := m[name]; dup {
			return fmt.Errorf("instances: %q is listed twice", name)
		}
		m[name] = InstanceConfig{}
	}
	*in = m
	return nil
}

// EnvConfig maps environment variable names to their values.
type EnvConfig map[string]EnvValue

// UnmarshalYAML decodes a mapping of names to values and refuses a null
// value, which is spelled "" for an empty string.
func (c *EnvConfig) UnmarshalYAML(unmarshal func(any) error) error {
	var raw map[string]any
	if err := unmarshal(&raw); err == nil {
		for _, name := range slices.Sorted(maps.Keys(raw)) {
			if raw[name] == nil {
				return fmt.Errorf("env.%s: no value; write \"\" for an empty string", name)
			}
		}
	}
	var m map[string]EnvValue
	if err := unmarshal(&m); err != nil {
		return err
	}
	*c = m
	return nil
}

// EnvValue is the value of one environment variable: a string for every
// mode, or per-mode values where a mode with no value leaves the variable
// unset.
type EnvValue struct {
	// Value is the string form, used when Modes is nil.
	Value string
	// Modes is the object form.
	Modes *EnvModes
}

// EnvModes holds the per-mode values of an environment variable; a drift
// run falls back to Plan.
type EnvModes struct {
	Plan  *string `json:"plan,omitempty" yaml:"plan"`
	Apply *string `json:"apply,omitempty" yaml:"apply"`
	Drift *string `json:"drift,omitempty" yaml:"drift"`
}

// EnvString returns the string form of an environment variable value.
func EnvString(s string) EnvValue { return EnvValue{Value: s} }

// MarshalYAML encodes the string or the object form, whichever was set.
func (v EnvValue) MarshalYAML() (any, error) {
	if v.Modes != nil {
		return v.Modes, nil
	}
	return v.Value, nil
}

// UnmarshalYAML decodes a scalar or a mapping with plan, apply and drift
// keys, strictly when the decoder is strict.
func (v *EnvValue) UnmarshalYAML(unmarshal func(any) error) error {
	var raw any
	if err := unmarshal(&raw); err != nil {
		return err
	}
	switch raw.(type) {
	case []any:
		return errors.New("an env value must be a string or a map with plan, apply and drift")
	case map[string]any, map[any]any:
		modes := &EnvModes{}
		if err := unmarshal(modes); err != nil {
			return err
		}
		*v = EnvValue{Modes: modes}
		return nil
	default:
		var s string
		if err := unmarshal(&s); err != nil {
			return err
		}
		*v = EnvValue{Value: s}
		return nil
	}
}

// MarshalJSON encodes the string or the object form, whichever was set.
func (v EnvValue) MarshalJSON() ([]byte, error) {
	if v.Modes != nil {
		return json.Marshal(v.Modes)
	}
	return json.Marshal(v.Value)
}

// UnmarshalJSON decodes a string or an object with plan, apply and drift
// keys.
func (v *EnvValue) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		modes := &EnvModes{}
		if err := json.Unmarshal(trimmed, modes); err != nil {
			return err
		}
		*v = EnvValue{Modes: modes}
		return nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return fmt.Errorf("an env value must be a string or an object with plan, apply and drift: %w", err)
	}
	*v = EnvValue{Value: s}
	return nil
}

// LockTimeout is how long a run waits for a held state lock: a duration
// such as "5m" for every mode, or per-mode durations where a drift run falls
// back to Plan.
type LockTimeout struct {
	// Value is the string form, used when Modes is nil.
	Value string
	// Modes is the object form.
	Modes *LockTimeoutModes
}

// LockTimeoutModes holds the per-mode state lock timeouts.
type LockTimeoutModes struct {
	Plan  *string `json:"plan,omitempty" yaml:"plan"`
	Apply *string `json:"apply,omitempty" yaml:"apply"`
	Drift *string `json:"drift,omitempty" yaml:"drift"`
}

// MarshalYAML encodes the string or the object form, whichever was set.
func (v LockTimeout) MarshalYAML() (any, error) {
	if v.Modes != nil {
		return v.Modes, nil
	}
	return v.Value, nil
}

// UnmarshalYAML decodes a scalar or a mapping with plan, apply and drift
// keys, strictly when the decoder is strict.
func (v *LockTimeout) UnmarshalYAML(unmarshal func(any) error) error {
	var raw any
	if err := unmarshal(&raw); err != nil {
		return err
	}
	switch raw.(type) {
	case []any:
		return errors.New("state_lock_timeout must be a duration or a map with plan, apply and drift")
	case map[string]any, map[any]any:
		modes := &LockTimeoutModes{}
		if err := unmarshal(modes); err != nil {
			return err
		}
		*v = LockTimeout{Modes: modes}
		return nil
	default:
		var s string
		if err := unmarshal(&s); err != nil {
			return err
		}
		*v = LockTimeout{Value: s}
		return nil
	}
}

// MarshalJSON encodes the string or the object form, whichever was set.
func (v LockTimeout) MarshalJSON() ([]byte, error) {
	if v.Modes != nil {
		return json.Marshal(v.Modes)
	}
	return json.Marshal(v.Value)
}

// UnmarshalJSON decodes a string or an object with plan, apply and drift
// keys.
func (v *LockTimeout) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		modes := &LockTimeoutModes{}
		if err := json.Unmarshal(trimmed, modes); err != nil {
			return err
		}
		*v = LockTimeout{Modes: modes}
		return nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return fmt.Errorf("state_lock_timeout must be a duration or an object with plan, apply and drift: %w", err)
	}
	*v = LockTimeout{Value: s}
	return nil
}

// StateLock says whether a run takes the state lock: a boolean for plan and
// drift, or per-mode values where a drift run falls back to Plan. An apply
// always takes the lock, so Apply may only be true.
type StateLock struct {
	// Value is the boolean form, used when Modes is nil.
	Value bool
	// Modes is the object form.
	Modes *StateLockModes
}

// StateLockModes holds the per-mode state lock settings.
type StateLockModes struct {
	Plan  *bool `json:"plan,omitempty" yaml:"plan"`
	Apply *bool `json:"apply,omitempty" yaml:"apply"`
	Drift *bool `json:"drift,omitempty" yaml:"drift"`
}

// MarshalYAML encodes the boolean or the object form, whichever was set.
func (v StateLock) MarshalYAML() (any, error) {
	if v.Modes != nil {
		return v.Modes, nil
	}
	return v.Value, nil
}

// UnmarshalYAML decodes a boolean or a mapping with plan, apply and drift
// keys, strictly when the decoder is strict.
func (v *StateLock) UnmarshalYAML(unmarshal func(any) error) error {
	var raw any
	if err := unmarshal(&raw); err != nil {
		return err
	}
	switch r := raw.(type) {
	case bool:
		*v = StateLock{Value: r}
		return nil
	case map[string]any, map[any]any:
		modes := &StateLockModes{}
		if err := unmarshal(modes); err != nil {
			return err
		}
		*v = StateLock{Modes: modes}
		return nil
	default:
		return errors.New("state_lock must be true, false or a map with plan, apply and drift")
	}
}

// MarshalJSON encodes the boolean or the object form, whichever was set.
func (v StateLock) MarshalJSON() ([]byte, error) {
	if v.Modes != nil {
		return json.Marshal(v.Modes)
	}
	return json.Marshal(v.Value)
}

// UnmarshalJSON decodes a boolean or an object with plan, apply and drift
// keys.
func (v *StateLock) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		modes := &StateLockModes{}
		if err := json.Unmarshal(trimmed, modes); err != nil {
			return err
		}
		*v = StateLock{Modes: modes}
		return nil
	}
	var b bool
	if err := json.Unmarshal(trimmed, &b); err != nil {
		return fmt.Errorf("state_lock must be true, false or an object with plan, apply and drift: %w", err)
	}
	*v = StateLock{Value: b}
	return nil
}
