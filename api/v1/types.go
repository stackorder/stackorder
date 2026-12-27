package v1

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// NodeKind distinguishes the two node types of the dependency graph.
type NodeKind string

const (
	NodeStack  NodeKind = "stack"
	NodeModule NodeKind = "module"
)

// ModuleKind says where a module's source lives.
type ModuleKind string

const (
	ModuleLocal    ModuleKind = "local"
	ModuleGit      ModuleKind = "git"
	ModuleRegistry ModuleKind = "registry"
)

// EdgeType is one of the three edge kinds of the dependency graph.
type EdgeType string

const (
	// EdgeDependsOn is an explicit stack to stack edge from .stackorder.yaml.
	// It orders applies and propagates change.
	EdgeDependsOn EdgeType = "depends_on"
	// EdgeUsesModule is a stack or module to module edge parsed from module
	// blocks. It propagates change but does not order applies.
	EdgeUsesModule EdgeType = "uses_module"
	// EdgeReadsState is a stack to stack edge inferred from
	// terraform_remote_state data sources and stackorder_outputs blocks. It
	// orders applies softly and propagates change.
	EdgeReadsState EdgeType = "reads_state"
)

// Tool is the Terraform-compatible binary a stack is run with.
type Tool string

const (
	ToolTerraform Tool = "terraform"
	ToolTofu      Tool = "tofu"
)

// RunMode is what a run does to its stacks.
type RunMode string

const (
	ModePlan  RunMode = "plan"
	ModeApply RunMode = "apply"
	ModeDrift RunMode = "drift"
)

// Trigger records what started a run.
type Trigger string

const (
	TriggerPullRequest Trigger = "pull_request"
	TriggerComment     Trigger = "comment"
	TriggerPush        Trigger = "push"
	TriggerSchedule    Trigger = "schedule"
	TriggerRerequest   Trigger = "rerequest"
	TriggerManual      Trigger = "manual"
)

// RunStatus is the state of a run as a whole.
type RunStatus string

const (
	RunPending     RunStatus = "pending"
	RunPlanning    RunStatus = "planning"
	RunPlanned     RunStatus = "planned"
	RunApplying    RunStatus = "applying"
	RunApplied     RunStatus = "applied"
	RunFailed      RunStatus = "failed"
	RunUnconfirmed RunStatus = "unconfirmed"
	RunSuperseded  RunStatus = "superseded"
	RunCancelled   RunStatus = "cancelled"
)

// Terminal reports whether no further transitions are expected.
func (s RunStatus) Terminal() bool {
	switch s {
	case RunApplied, RunFailed, RunUnconfirmed, RunSuperseded, RunCancelled:
		return true
	}
	return false
}

// StackStatus is the state of one stack inside a run.
type StackStatus string

const (
	StackPending     StackStatus = "pending"
	StackPlanning    StackStatus = "planning"
	StackPlanned     StackStatus = "planned"
	StackApplying    StackStatus = "applying"
	StackApplied     StackStatus = "applied"
	StackFailed      StackStatus = "failed"
	StackBlocked     StackStatus = "blocked"
	StackNoop        StackStatus = "noop"
	StackUnconfirmed StackStatus = "unconfirmed"
	StackUnknown     StackStatus = "unknown"
	StackSkipped     StackStatus = "skipped"
	StackCancelled   StackStatus = "cancelled"
)

// Terminal reports whether the stack has finished for this run.
func (s StackStatus) Terminal() bool {
	switch s {
	case StackApplied, StackFailed, StackBlocked, StackNoop, StackUnconfirmed, StackUnknown, StackSkipped, StackCancelled:
		return true
	}
	return false
}

// ResultStatus is what the CLI reports for one plan, apply or drift execution.
type ResultStatus string

const (
	ResultSuccess   ResultStatus = "success"
	ResultFailure   ResultStatus = "failure"
	ResultError     ResultStatus = "error"
	ResultCancelled ResultStatus = "cancelled"
)

// CheckStatus is the verdict of a named policy or cost check.
type CheckStatus string

const (
	CheckPass CheckStatus = "pass"
	CheckFail CheckStatus = "fail"
	CheckWarn CheckStatus = "warn"
)

// StackKey builds the in-repository identity of a stack: the path, then
// ":" and the instance name when there is one. An instance of "default"
// counts as none.
func StackKey(path, instance string) string {
	path = strings.Trim(strings.TrimPrefix(path, "./"), "/")
	if instance == "" || instance == "default" {
		return path
	}
	return path + ":" + instance
}

// SplitStackKey is the inverse of StackKey: it splits "path:instance" at
// the last ":" and returns an empty instance for a key without a suffix.
func SplitStackKey(key string) (path, instance string) {
	if i := strings.LastIndex(key, ":"); i >= 0 {
		return key[:i], key[i+1:]
	}
	return key, ""
}

// QualifiedStackKey builds the cross-repository identity "owner/repo//key".
func QualifiedStackKey(repo, key string) string {
	return repo + "//" + key
}

// SplitQualifiedStackKey splits "owner/repo//key" into its parts. A key with
// no repository part returns repo == "".
func SplitQualifiedStackKey(qualified string) (repo, key string) {
	if i := strings.Index(qualified, "//"); i >= 0 {
		return qualified[:i], qualified[i+2:]
	}
	return "", qualified
}

// Backend describes where a stack keeps its state.
type Backend struct {
	Type          string `json:"type"`
	Bucket        string `json:"bucket,omitempty"`
	Key           string `json:"key,omitempty"`
	Region        string `json:"region,omitempty"`
	DynamoDBTable string `json:"dynamodb_table,omitempty"`
	UseLockfile   bool   `json:"use_lockfile,omitempty"`
	// WorkspaceKeyPrefix is the S3 backend's workspace_key_prefix, defaulting
	// to "env:" when workspaces are used.
	WorkspaceKeyPrefix string `json:"workspace_key_prefix,omitempty"`
	// Endpoint is the S3 endpoint the backend configures, endpoints.s3 or
	// the deprecated endpoint, for an S3-compatible service such as
	// Cloudflare R2 or MinIO. It is empty for AWS S3 and when the endpoint
	// comes only from the environment, such as AWS_ENDPOINT_URL_S3.
	Endpoint string `json:"endpoint,omitempty"`
}

// Stack is a node of the graph that Terraform runs in: one instance of a
// stack directory.
type Stack struct {
	// Key is StackKey(Path, Instance).
	Key string `json:"key"`
	// Path is the repository relative directory, slash separated, no leading
	// "./" and no trailing "/".
	Path string `json:"path"`
	// Instance names the instance of the directory; empty for a directory
	// with a single unnamed instance.
	Instance string `json:"instance,omitempty"`
	// Workspace is the Terraform workspace selected after init; empty means
	// none.
	Workspace string `json:"workspace,omitempty"`
	// Repo is "owner/repo". Empty means the repository the graph belongs to.
	Repo        string   `json:"repo,omitempty"`
	Backend     *Backend `json:"backend,omitempty"`
	Environment string   `json:"environment,omitempty"`
	Tool        Tool     `json:"tool,omitempty"`
	ToolVersion string   `json:"tool_version,omitempty"`
	// ToolVersionSource is the repository relative file ToolVersion comes
	// from: stackorder.yaml, the stack's .stackorder.yaml, a version file or
	// the file and line of each required_version it is translated from.
	ToolVersionSource string `json:"tool_version_source,omitempty"`
	// VersionFile is the repository relative path of the nearest version
	// file of the stack's tool in its directory or a parent, even one that
	// names no version, such as latest; the graph ignores changes to the
	// version files above it.
	VersionFile string `json:"version_file,omitempty"`
	PlanOutput  string `json:"plan_output,omitempty"`
	// Config is the raw per-stack .stackorder.yaml, when present.
	Config *StackConfig `json:"config,omitempty"`
	// External marks a stack referenced by a cross-repo depends_on edge, or
	// by a reads_state edge inferred from a stackorder_outputs block, that is
	// not part of this graph's repository.
	External bool `json:"external,omitempty"`
	// WatchPaths lists repository relative files the stack reads at init
	// or plan, symbolic links and their targets included, that its own
	// directory does not own, sorted and unique.
	WatchPaths []string `json:"watch_paths,omitempty"`
	// WatchGlobs lists the repository relative globs of watch, sorted and unique.
	WatchGlobs []string `json:"watch_globs,omitempty"`
}

// Module is a node of the graph that stacks and other modules consume.
type Module struct {
	Key  string     `json:"key"`
	Kind ModuleKind `json:"kind"`
	// Path is the repository relative directory for local modules.
	Path string `json:"path,omitempty"`
	// Source is the raw source string as written in the module block.
	Source string `json:"source"`
	// Ref is the git ref or registry version pinned by the consumer.
	Ref string `json:"ref,omitempty"`
}

// NodeRef points at a node by kind and key.
type NodeRef struct {
	Kind NodeKind `json:"kind"`
	Key  string   `json:"key"`
}

// StackRef builds a NodeRef for a stack key.
func StackRef(key string) NodeRef { return NodeRef{Kind: NodeStack, Key: key} }

// ModuleRef builds a NodeRef for a module key.
func ModuleRef(key string) NodeRef { return NodeRef{Kind: NodeModule, Key: key} }

// Edge connects two nodes.
type Edge struct {
	From     NodeRef  `json:"from"`
	To       NodeRef  `json:"to"`
	Type     EdgeType `json:"type"`
	Inferred bool     `json:"inferred,omitempty"`
	// Meta carries the module ref for uses_module edges. A reads_state edge
	// carries the matched bucket and key when inferred from a
	// terraform_remote_state data source, else source "stackorder_outputs".
	Meta map[string]string `json:"meta,omitempty"`
}

// Graph is the dependency graph of one repository at one commit. The runner
// builds it; the server stores it and resolves against it.
type Graph struct {
	Repo     string   `json:"repo"`
	SHA      string   `json:"sha"`
	TreeHash string   `json:"tree_hash,omitempty"`
	Stacks   []Stack  `json:"stacks"`
	Modules  []Module `json:"modules"`
	Edges    []Edge   `json:"edges"`
	Warnings []string `json:"warnings,omitempty"`
}

// Reason says why a stack is in the affected set. A stack's reasons are
// listed in the order the constants are declared.
type Reason string

const (
	ReasonChanged    Reason = "changed"
	ReasonWatchPath  Reason = "watch_path"
	ReasonModule     Reason = "module"
	ReasonReadsState Reason = "reads_state"
	ReasonDependent  Reason = "dependent"
	ReasonRequested  Reason = "requested"
	ReasonApplied    Reason = "applied"
)

// AffectedStack is one entry of a resolution result.
type AffectedStack struct {
	Key         string   `json:"key"`
	Path        string   `json:"path"`
	Instance    string   `json:"instance,omitempty"`
	Workspace   string   `json:"workspace,omitempty"`
	Wave        int      `json:"wave"`
	Reasons     []Reason `json:"reasons"`
	Environment string   `json:"environment,omitempty"`
	Tool        Tool     `json:"tool,omitempty"`
	ToolVersion string   `json:"tool_version,omitempty"`
	PlanOutput  string   `json:"plan_output,omitempty"`
	// Via lists the node keys through which the change reached this stack.
	Via []string `json:"via,omitempty"`
	// Locked names the PR holding an orchestration lock on this stack, if any.
	LockedBy *LockInfo `json:"locked_by,omitempty"`
}

// DefaultEnvironment is the GitHub environment assigned to stacks that match
// no prefix in the environments map. GitHub creates it on first use with no
// protection rules.
const DefaultEnvironment = "default"

// MatrixEntry is one element of the GitHub Actions matrix include list. The
// same shape is passed as the `stacks` input of stackorder-run.yml.
type MatrixEntry struct {
	Stack       string `json:"stack"`
	Key         string `json:"key"`
	Instance    string `json:"instance,omitempty"`
	Workspace   string `json:"workspace"`
	Environment string `json:"environment"`
	Wave        int    `json:"wave"`
	Tool        Tool   `json:"tool"`
	ToolVersion string `json:"tool_version"`
	PlanOutput  string `json:"plan_output"`
	// SHA is the commit the job must check out.
	SHA string `json:"sha,omitempty"`
	// PlanRunID is the Actions workflow run that uploaded the plan artifact,
	// and Artifact its name; both are set for apply dispatches.
	PlanRunID int64  `json:"plan_run_id,omitempty"`
	Artifact  string `json:"artifact,omitempty"`
}

// MaxPlanArtifactNameLength is the longest plan artifact name in bytes, so
// that the plan file, <artifact>.tfplan, fits in the 255 bytes Linux and
// macOS allow in a file name.
const MaxPlanArtifactNameLength = 255 - len(".tfplan")

const planArtifactPrefix = "stackorder-plan-"

// PlanArtifactName builds the workflow artifact name for a stack's plan
// file: PlanArtifactNameWithin MaxPlanArtifactNameLength.
func PlanArtifactName(stackKey, sha string) string {
	return PlanArtifactNameWithin(stackKey, sha, MaxPlanArtifactNameLength)
}

// PlanArtifactNameWithin builds stackorder-plan-<slug>-<sha>, where the
// slug is BoundedStackKeySlug, so the name is at most limit bytes.
func PlanArtifactNameWithin(stackKey, sha string, limit int) string {
	room := limit - len(planArtifactPrefix) - len("-"+sha)
	return planArtifactPrefix + BoundedStackKeySlug(stackKey, room) + "-" + sha
}

// StackKeySlug names a stack in artifact names and object keys: the key
// with / and : replaced by -, then - and the first 8 hex characters of the
// key's SHA-256, so keys such as a/b and a-b get different slugs.
func StackKeySlug(stackKey string) string {
	return keySlugBody(stackKey) + keySlugSuffix(stackKey, 4)
}

// BoundedStackKeySlug is StackKeySlug when that is at most limit bytes. A
// longer slug keeps the start of the key, cut at a UTF-8 boundary, and
// ends with - and the first 16 hex characters of the key's SHA-256, so
// keys that differ only after the cut get different slugs.
func BoundedStackKeySlug(stackKey string, limit int) string {
	if slug := StackKeySlug(stackKey); len(slug) <= limit {
		return slug
	}
	body, suffix := keySlugBody(stackKey), keySlugSuffix(stackKey, 8)
	keep := min(max(limit-len(suffix), 0), len(body))
	for keep > 0 && keep < len(body) && !utf8.RuneStart(body[keep]) {
		keep--
	}
	return body[:keep] + suffix
}

func keySlugBody(stackKey string) string {
	return strings.NewReplacer("/", "-", ":", "-").Replace(stackKey)
}

func keySlugSuffix(stackKey string, hashBytes int) string {
	sum := sha256.Sum256([]byte(stackKey))
	return "-" + hex.EncodeToString(sum[:hashBytes])
}

// MaxMatrixJobs is the most jobs GitHub Actions generates from one matrix.
const MaxMatrixJobs = 256

// Matrix is the JSON GitHub Actions expects in a strategy.matrix expression.
type Matrix struct {
	Include []MatrixEntry `json:"include"`
}

// CreateRunRequest is the body of POST /v1/runs.
type CreateRunRequest struct {
	Repo     string  `json:"repo"`
	SHA      string  `json:"sha"`
	BaseSHA  string  `json:"base_sha,omitempty"`
	PRNumber int     `json:"pr_number,omitempty"`
	Mode     RunMode `json:"mode"`
	Trigger  Trigger `json:"trigger,omitempty"`
	// WorkflowRunID and Attempt identify the Actions run posting results.
	WorkflowRunID int64 `json:"workflow_run_id,omitempty"`
	Attempt       int   `json:"workflow_run_attempt,omitempty"`
	// RunID is set when the workflow was dispatched by the server for an
	// existing run and the runner is only registering itself.
	RunID string `json:"run_id,omitempty"`
	// Stacks names the stacks of a manual run started with an API key from
	// outside Actions; the server takes their locks before answering.
	Stacks []string `json:"stacks,omitempty"`
}

// CreateRunResponse is the body returned by POST /v1/runs.
type CreateRunResponse struct {
	RunID    string    `json:"run_id"`
	Status   RunStatus `json:"status"`
	Existing bool      `json:"existing"`
	Run      *Run      `json:"run,omitempty"`
}

// GraphUploadRequest is the body of POST /v1/runs/{id}/graph.
type GraphUploadRequest struct {
	Graph        Graph       `json:"graph"`
	ChangedPaths []string    `json:"changed_paths"`
	BaseSHA      string      `json:"base_sha,omitempty"`
	Config       *RepoConfig `json:"config,omitempty"`
	// Stacks restricts the run to these stack keys, for a
	// "stackorder plan stacks/a stacks/b" comment.
	Stacks []string `json:"stacks,omitempty"`
}

// ResolveFailureRequest is the body of POST /v1/runs/{id}/resolve-failure,
// which the resolve job of a pull request sends when it fails before it can
// upload a graph. Error is the reason, as the job log shows it.
type ResolveFailureRequest struct {
	Error string `json:"error"`
}

// RecordGraphRequest is the body of PUT /v1/repos/{owner}/{repo}/default-graph.
// It carries the graph a push-triggered resolve job scanned on the default
// branch; the graph's SHA must be the pushed commit the token is for, or may
// be left empty to take it from the token.
type RecordGraphRequest struct {
	Graph Graph `json:"graph"`
}

// RecordGraphResponse is the body returned by
// PUT /v1/repos/{owner}/{repo}/default-graph. Recorded is true when the graph
// became the repository's default-branch graph, and false when the pushed
// commit is no longer the head of the default branch, which an out-of-order,
// superseded or force push causes; Reason then explains why.
type RecordGraphResponse struct {
	Recorded bool   `json:"recorded"`
	SHA      string `json:"sha"`
	// Head is the current head of the default branch the record was checked
	// against, when the server read it.
	Head   string `json:"head,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// ResolveResponse is what the server returns from a graph upload and what the
// CLI computes locally when the server is unreachable.
type ResolveResponse struct {
	RunID    string          `json:"run_id,omitempty"`
	Affected []AffectedStack `json:"affected"`
	// Waves lists stack keys by wave index.
	Waves    [][]string `json:"waves"`
	Warnings []string   `json:"warnings,omitempty"`
	// Cycles is non-empty when resolution failed; each entry spells one cycle.
	Cycles [][]string `json:"cycles,omitempty"`
	// External lists cross-repo dependents recorded on the run.
	External []string `json:"external,omitempty"`
	Matrix   Matrix   `json:"matrix"`
	// Cached is true when the tree hash matched a stored graph.
	Cached bool `json:"cached"`
	// Unconfirmed is true when the CLI produced this locally.
	Unconfirmed bool `json:"unconfirmed,omitempty"`
	// Removed lists the stacks of the default-branch graph that the change
	// removes. They are not affected, except one the change's stackorder.yaml
	// stops discovering that the default branch's configuration still finds
	// affected.
	Removed []RemovedStack `json:"removed,omitempty"`
}

// RemovedStack is a stack of the default-branch graph that a pull request
// removes: the head commit's graph no longer lists it and the pull request
// changes files in its directory, as deleting the directory does, or
// changes the root stackorder.yaml while the directory stays. Removing a
// stack destroys nothing.
type RemovedStack struct {
	Key  string `json:"key"`
	Path string `json:"path"`
	// Resources counts the resources of the stack's last recorded resource
	// list; nil when no apply or drift job has reported one.
	Resources *int `json:"resources,omitempty"`
	// State is where the stack keeps its state: the location an apply or
	// drift job last recorded, else the one its default-branch backend
	// names; nil when neither is known.
	State *StateObject `json:"state,omitempty"`
}

// PlanSummary is the redacted, size independent digest of a plan.
type PlanSummary struct {
	Adds     int `json:"adds"`
	Changes  int `json:"changes"`
	Destroys int `json:"destroys"`
	Replaces int `json:"replaces"`
	// Imports, Moves and Forgets are reported when the tool supports them.
	Imports int `json:"imports,omitempty"`
	Moves   int `json:"moves,omitempty"`
	Forgets int `json:"forgets,omitempty"`
	// Addresses lists resource addresses by action.
	Added     []string `json:"added,omitempty"`
	Changed   []string `json:"changed,omitempty"`
	Destroyed []string `json:"destroyed,omitempty"`
	Replaced  []string `json:"replaced,omitempty"`
	Forgotten []string `json:"forgotten,omitempty"`
	// OutputChanges counts changed outputs.
	OutputChanges int `json:"output_changes,omitempty"`
	// Drifts counts, in a refresh-only plan, the managed resources changed
	// or deleted outside Terraform or OpenTofu, which applying the plan
	// writes into state; Drifted lists their addresses. Other plans leave
	// both empty.
	Drifts  int      `json:"drifts,omitempty"`
	Drifted []string `json:"drifted,omitempty"`
}

// Total returns the number of resource actions in the summary.
func (s PlanSummary) Total() int {
	return s.Adds + s.Changes + s.Destroys + s.Replaces + s.Imports + s.Moves + s.Forgets
}

// Empty reports whether the plan is a no-op.
func (s PlanSummary) Empty() bool { return s.Total() == 0 && s.OutputChanges == 0 && s.Drifts == 0 }

// StackResult is the body of POST /v1/runs/{id}/stacks/{key}/result.
type StackResult struct {
	Mode        RunMode      `json:"mode"`
	Status      ResultStatus `json:"status"`
	ExitCode    int          `json:"exit_code"`
	HasChanges  bool         `json:"has_changes"`
	Summary     *PlanSummary `json:"summary,omitempty"`
	PlanText    string       `json:"plan_text,omitempty"`
	Truncated   bool         `json:"truncated,omitempty"`
	ErrorText   string       `json:"error_text,omitempty"`
	Artifact    string       `json:"plan_artifact,omitempty"`
	JobURL      string       `json:"job_url,omitempty"`
	Tool        Tool         `json:"tool,omitempty"`
	ToolVersion string       `json:"tool_version,omitempty"`
	DurationMS  int64        `json:"duration_ms,omitempty"`
	// Backend is reported so the UI can link a stack to its state object.
	Backend *Backend `json:"backend,omitempty"`
	// State is the S3 object the job found the stack's state in, when it
	// knows one.
	State *StateObject `json:"state,omitempty"`
	// Resources lists the managed resources an apply or drift job found in
	// the stack's state; nil when the job read none.
	Resources *ResourceList `json:"resources,omitempty"`
	// Unconfirmed is set when the CLI could not reach the server during the
	// run and is reporting late.
	Unconfirmed bool `json:"unconfirmed,omitempty"`
	// ReplanRefused is set when the CLI refused to apply the new plan it made
	// after the stacks in replan_after applied; Summary and PlanText are that plan's.
	ReplanRefused bool `json:"replan_refused,omitempty"`
	// NoRefresh says whether the plan this result carries skipped refreshing
	// state. Plan and drift jobs set it only when true. An apply job sets it
	// when it made a new plan and leaves it nil when it applied the saved plan.
	NoRefresh *bool `json:"no_refresh,omitempty"`
	// Variant is the plan variant the job planned with: the variant of its
	// stack's row, which a plan job reads from GET /v1/runs/{id}. A plan
	// result whose variant differs from the row's is recorded as failed.
	// RequestedBy is ignored.
	Variant *PlanVariant `json:"variant,omitempty"`
	// StateLock is set on a failed result whose tool could not take the
	// stack's state lock because another operation holds it.
	StateLock *StateLockInfo `json:"state_lock,omitempty"`
}

// StateLockInfo is the Terraform or OpenTofu state lock a job found held, as
// the tool's "Lock Info" block described it. Stackorder never takes,
// releases or edits it.
type StateLockInfo struct {
	ID        string     `json:"id"`
	Path      string     `json:"path,omitempty"`
	Operation string     `json:"operation,omitempty"`
	Who       string     `json:"who,omitempty"`
	Version   string     `json:"version,omitempty"`
	Created   *time.Time `json:"created,omitempty"`
	// Tool is the tool that failed to take the lock, which the server
	// copies from the result, so the release command can name it.
	Tool Tool `json:"tool,omitempty"`
	// Holder is the earlier run of the stack whose job was most probably
	// running when the lock was created; only the server sets it, and a
	// job's value is ignored.
	Holder *StateLockHolder `json:"holder,omitempty"`
}

// StateLockHolder is the probable holder of a state lock: a best-effort
// match by time, not a proof.
type StateLockHolder struct {
	RunID  string      `json:"run_id"`
	Mode   RunMode     `json:"mode,omitempty"`
	Status StackStatus `json:"status,omitempty"`
	JobURL string      `json:"job_url,omitempty"`
}

// PlanVariant is a plan a person requested with an option of the
// stackorder plan comment command, made with -replace or -refresh-only.
// It always covers the whole stack.
type PlanVariant struct {
	// Replace lists the resource addresses the plan forces to be replaced,
	// each passed as -replace=<address>.
	Replace []string `json:"replace,omitempty"`
	// RefreshOnly says the plan was made with -refresh-only.
	RefreshOnly bool `json:"refresh_only,omitempty"`
	// RequestedBy is the GitHub login that requested the variant.
	RequestedBy string `json:"requested_by,omitempty"`
}

// SamePlan reports whether a and b, either of which may be nil for an
// ordinary plan, make the same plan, whoever requested them.
func (a *PlanVariant) SamePlan(b *PlanVariant) bool {
	var ar, br []string
	var ao, bo bool
	if a != nil {
		ar, ao = a.Replace, a.RefreshOnly
	}
	if b != nil {
		br, bo = b.Replace, b.RefreshOnly
	}
	return ao == bo && slices.Equal(ar, br)
}

// Active reports whether v requests anything other than an ordinary plan.
func (v *PlanVariant) Active() bool { return v != nil && (len(v.Replace) > 0 || v.RefreshOnly) }

// WithoutRefresh reports whether the plan the result carries skipped refreshing state.
func (r StackResult) WithoutRefresh() bool { return r.NoRefresh != nil && *r.NoRefresh }

// MaxResultBytes is the largest StackResult body the server accepts.
const MaxResultBytes = 1 << 20

// ResourceList is the managed resources a job found in a stack's state,
// sorted by address, without any of their values.
type ResourceList struct {
	// Total counts every resource in the state; Items may hold fewer.
	Total     int             `json:"total"`
	Truncated bool            `json:"truncated,omitempty"`
	Items     []StackResource `json:"items"`
}

// StackResource is one managed resource of a stack: where it sits and what
// it is, never what it holds.
type StackResource struct {
	Address string `json:"address"`
	Type    string `json:"type"`
	// Module is the address of the module that holds the resource, empty
	// in the root module.
	Module string `json:"module,omitempty"`
	// Provider is the provider's source address, such as
	// registry.terraform.io/hashicorp/aws.
	Provider string `json:"provider,omitempty"`
	Tainted  bool   `json:"tainted,omitempty"`
	// Deposed is set when the state also holds a deposed object at the
	// address.
	Deposed bool `json:"deposed,omitempty"`
	// LastChange is set by the server, never by a job.
	LastChange *ResourceChange `json:"last_change,omitempty"`
}

// ResourceAction is how an applied plan changed a resource.
type ResourceAction string

const (
	ResourceCreate  ResourceAction = "create"
	ResourceUpdate  ResourceAction = "update"
	ResourceReplace ResourceAction = "replace"
)

// ResourceChange is the applied run whose plan last created, updated or
// replaced a resource.
type ResourceChange struct {
	Action     ResourceAction `json:"action"`
	RunID      string         `json:"run_id"`
	SHA        string         `json:"sha"`
	PRNumber   int            `json:"pr_number,omitempty"`
	FinishedAt *time.Time     `json:"finished_at,omitempty"`
}

// StackResources is the body of GET /v1/stacks/{id}/resources.
type StackResources struct {
	// RunID, Mode and SHA name the apply or drift run whose job reported
	// the list; they are empty when no job has.
	RunID      string     `json:"run_id,omitempty"`
	Mode       RunMode    `json:"mode,omitempty"`
	SHA        string     `json:"sha,omitempty"`
	ReportedAt *time.Time `json:"reported_at,omitempty"`
	// ChangedAt is when the recorded list last differed from the one
	// before it.
	ChangedAt *time.Time `json:"changed_at,omitempty"`
	Total     int        `json:"total"`
	Truncated bool       `json:"truncated,omitempty"`
	// Items is never null: it is empty when no job has reported a list.
	Items []StackResource `json:"items"`
}

// StateObject is the S3 object that holds a stack's state after init and
// workspace selection.
type StateObject struct {
	Bucket string `json:"bucket"`
	// Key is the full object key, workspace prefix included.
	Key string `json:"key"`
	// Region is empty when the backend takes it from the environment.
	Region string `json:"region,omitempty"`
	// Endpoint is the backend's S3 endpoint, as in Backend.Endpoint: empty
	// when the backend configures none.
	Endpoint string `json:"endpoint,omitempty"`
}

// StackOutputs is the body of GET /v1/repos/{owner}/{repo}/stacks/{key}/outputs:
// the root-module outputs of a stack, read from its state.
type StackOutputs struct {
	// Repo is "owner/repo" and Stack the key of the stack the outputs
	// belong to.
	Repo  string `json:"repo"`
	Stack string `json:"stack"`
	// Serial, Lineage and TerraformVersion are those of the state.
	Serial           uint64 `json:"serial"`
	Lineage          string `json:"lineage"`
	TerraformVersion string `json:"terraform_version"`
	// Outputs maps output names to their values. It is always a JSON object,
	// never null, so a producer with nothing to share sets an empty map.
	Outputs map[string]StackOutput `json:"outputs"`
	// Withheld names the sensitive outputs the producer withholds; they are
	// absent from Outputs.
	Withheld []string `json:"withheld,omitempty"`
}

// StackOutput is one root-module output of a stack.
type StackOutput struct {
	// Value is the output value as JSON.
	Value json.RawMessage `json:"value"`
	// Type is the output's cty type as Terraform writes it in state, such
	// as "string" or ["object",{"id":"string"}].
	Type json.RawMessage `json:"type"`
	// Sensitive mirrors the output's sensitive flag in state.
	Sensitive bool `json:"sensitive"`
}

// CheckVerdict is the body of POST /v1/runs/{id}/stacks/{key}/checks/{name}.
type CheckVerdict struct {
	Status     CheckStatus `json:"status"`
	Summary    string      `json:"summary,omitempty"`
	Details    string      `json:"details,omitempty"`
	DetailsURL string      `json:"details_url,omitempty"`
}

// Check is a stored check verdict.
type Check struct {
	Name       string      `json:"name"`
	Status     CheckStatus `json:"status"`
	Summary    string      `json:"summary,omitempty"`
	DetailsURL string      `json:"details_url,omitempty"`
	UpdatedAt  time.Time   `json:"updated_at"`
	// Waiver is set when a member of a team apply.check_owners names for
	// the check waived this failed verdict for its plan run.
	Waiver *CheckWaiver `json:"waiver,omitempty"`
}

// CheckWaiver records who accepted a failed check verdict, and why. Summary
// is the verdict's summary when it was waived.
type CheckWaiver struct {
	WaivedBy string    `json:"waived_by"`
	Reason   string    `json:"reason"`
	Summary  string    `json:"summary,omitempty"`
	WaivedAt time.Time `json:"waived_at"`
}

// LockInfo describes an orchestration lock.
type LockInfo struct {
	StackID  string    `json:"stack_id,omitempty"`
	StackKey string    `json:"stack_key,omitempty"`
	RunID    string    `json:"run_id"`
	PRNumber int       `json:"pr_number,omitempty"`
	TakenAt  time.Time `json:"taken_at"`
	Reason   string    `json:"reason,omitempty"`
}

// Run is the human and automation view of a run.
type Run struct {
	ID          string     `json:"id"`
	Repo        string     `json:"repo"`
	SHA         string     `json:"sha"`
	BaseSHA     string     `json:"base_sha,omitempty"`
	PRNumber    int        `json:"pr_number,omitempty"`
	Trigger     Trigger    `json:"trigger"`
	Mode        RunMode    `json:"mode"`
	Status      RunStatus  `json:"status"`
	RequestedBy string     `json:"requested_by,omitempty"`
	CancelledBy string     `json:"cancelled_by,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	Waves       int        `json:"waves"`
	CurrentWave int        `json:"current_wave"`
	Stacks      []RunStack `json:"stacks,omitempty"`
	// StackCount, StackKeys and Summary sum up the stacks of a run in run
	// lists, which omit Stacks: how many the run covers, the first of their
	// keys in wave order, and their summed plan summaries once one has any.
	StackCount int          `json:"stack_count,omitempty"`
	StackKeys  []string     `json:"stack_keys,omitempty"`
	Summary    *PlanSummary `json:"summary,omitempty"`
	Warnings   []string     `json:"warnings,omitempty"`
	HTMLURL    string       `json:"html_url,omitempty"`
	// Removed lists the stacks of the default-branch graph that the plan
	// run's head commit removes.
	Removed    []RemovedStack `json:"removed,omitempty"`
	BreakGlass *BreakGlass    `json:"break_glass,omitempty"`
}

// BreakGlass records the reason and the overridden gate failures of a break-glass apply.
type BreakGlass struct {
	Reason     string        `json:"reason"`
	Overridden []GateFailure `json:"overridden,omitempty"`
}

// GateFailure is one reason the apply gate refused, or would have refused, an apply.
type GateFailure struct {
	Layer  int      `json:"layer"`
	Name   string   `json:"name,omitempty"`
	Reason string   `json:"reason"`
	Stacks []string `json:"stacks,omitempty"`
}

// RunStack is one stack's row inside a run.
type RunStack struct {
	StackID      string       `json:"stack_id"`
	Key          string       `json:"key"`
	Path         string       `json:"path"`
	Instance     string       `json:"instance,omitempty"`
	Workspace    string       `json:"workspace,omitempty"`
	Environment  string       `json:"environment,omitempty"`
	Wave         int          `json:"wave"`
	Status       StackStatus  `json:"status"`
	Reasons      []Reason     `json:"reasons,omitempty"`
	Summary      *PlanSummary `json:"summary,omitempty"`
	ExitCode     *int         `json:"exit_code,omitempty"`
	JobURL       string       `json:"job_url,omitempty"`
	PlanArtifact string       `json:"plan_artifact,omitempty"`
	// Tool and ToolVersion are the exact tool and version that made the stack's plan.
	Tool        Tool       `json:"tool,omitempty"`
	ToolVersion string     `json:"tool_version,omitempty"`
	PlanText    string     `json:"plan_text,omitempty"`
	Truncated   bool       `json:"truncated,omitempty"`
	Checks      []Check    `json:"checks,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	// BlockedBy lists the keys of the failed predecessors that put a
	// blocked stack in that state.
	BlockedBy []string `json:"blocked_by,omitempty"`
	// ReplanAfter lists the earlier stacks of an apply run whose plans change outputs.
	ReplanAfter []string `json:"replan_after,omitempty"`
	// PlanOutput is the stack's effective plan_output; "summary" means plan
	// text must never be rendered for it.
	PlanOutput string `json:"plan_output,omitempty"`
	// PlanURL links to the full plan text when the server keeps it in its
	// artifact bucket; PlanText then holds only the beginning.
	PlanURL string `json:"plan_url,omitempty"`
	// NoRefresh is set when the stack's plan skipped refreshing state.
	NoRefresh bool `json:"no_refresh,omitempty"`
	// Variant is the plan variant a person requested for the stack's plan;
	// nil for an ordinary plan. An apply row copies it from its plan.
	Variant *PlanVariant `json:"variant,omitempty"`
	// Lock is the orchestration lock on the stack now, whichever run holds
	// it; an apply job applies only while its own run holds it.
	Lock *LockInfo `json:"lock,omitempty"`
	// ErrorText is the start of the error the stack's job reported, cut to
	// MaxRunStackErrorText bytes.
	ErrorText string `json:"error_text,omitempty"`
	// StateLock is the state lock the stack's job failed to take.
	StateLock *StateLockInfo `json:"state_lock,omitempty"`
}

// MaxRunStackErrorText is the most of a stack's error text a RunStack carries.
const MaxRunStackErrorText = 8 << 10

// StackDetail is the body of GET /v1/stacks/{id}.
type StackDetail struct {
	ID          string          `json:"id"`
	Repo        string          `json:"repo"`
	Key         string          `json:"key"`
	Path        string          `json:"path"`
	Instance    string          `json:"instance,omitempty"`
	Workspace   string          `json:"workspace,omitempty"`
	Environment string          `json:"environment,omitempty"`
	Backend     *Backend        `json:"backend,omitempty"`
	Tool        Tool            `json:"tool,omitempty"`
	LastApply   *RunStackRef    `json:"last_apply,omitempty"`
	LastPlan    *RunStackRef    `json:"last_plan,omitempty"`
	LastDrift   *RunStackRef    `json:"last_drift,omitempty"`
	Drift       *DriftStatus    `json:"drift,omitempty"`
	Lock        *LockInfo       `json:"lock,omitempty"`
	DependsOn   []string        `json:"depends_on,omitempty"`
	Dependents  []string        `json:"dependents,omitempty"`
	Modules     []ModuleConsume `json:"modules,omitempty"`
	// RemovedAt is when the default-branch graph stopped listing the stack.
	RemovedAt *time.Time `json:"removed_at,omitempty"`
	// RemovedWithResources is true for a removed stack whose last recorded
	// resource list was not empty, until someone acknowledges the removal.
	RemovedWithResources bool `json:"removed_with_resources,omitempty"`
}

// AcknowledgeRemovalRequest is the optional body of
// POST /v1/stacks/{id}/acknowledge-removal.
type AcknowledgeRemovalRequest struct {
	Reason string `json:"reason,omitempty"`
	// RemovedAt is the removed_at of the removal being acknowledged; when
	// set, a stack removed at another time is refused.
	RemovedAt *time.Time `json:"removed_at,omitempty"`
}

// RunStackRef points at one stack row in one run.
type RunStackRef struct {
	RunID      string         `json:"run_id"`
	SHA        string         `json:"sha"`
	PRNumber   int            `json:"pr_number,omitempty"`
	Status     StackStatus    `json:"status"`
	Summary    *PlanSummary   `json:"summary,omitempty"`
	FinishedAt *time.Time     `json:"finished_at,omitempty"`
	JobURL     string         `json:"job_url,omitempty"`
	StateLock  *StateLockInfo `json:"state_lock,omitempty"`
}

// DriftStatus is the latest drift observation for a stack.
type DriftStatus struct {
	CheckedAt   time.Time    `json:"checked_at"`
	Drifted     bool         `json:"drifted"`
	Summary     *PlanSummary `json:"summary,omitempty"`
	IssueNumber int          `json:"issue_number,omitempty"`
	IssueURL    string       `json:"issue_url,omitempty"`
}

// ModuleConsume records that a stack pins a module at a ref.
type ModuleConsume struct {
	ModuleKey string `json:"module_key"`
	Ref       string `json:"ref,omitempty"`
	Latest    string `json:"latest,omitempty"`
	// Behind is the number of released versions newer than Ref, when known.
	Behind int `json:"behind,omitempty"`
}

// ModuleDetail is the body of GET /v1/modules/{id}.
type ModuleDetail struct {
	ID     string     `json:"id"`
	Key    string     `json:"key"`
	Kind   ModuleKind `json:"kind"`
	Source string     `json:"source"`
	// Latest is the newest stable version by semver, else the newest pre-release.
	Latest    string           `json:"latest,omitempty"`
	Versions  []ModuleVersion  `json:"versions,omitempty"`
	Consumers []ModuleConsumer `json:"consumers,omitempty"`
}

// ModuleVersion is one released version of a git module.
type ModuleVersion struct {
	Version  string    `json:"version"`
	SHA      string    `json:"sha,omitempty"`
	TaggedAt time.Time `json:"tagged_at"`
}

// ModuleConsumer is a stack that uses a module.
type ModuleConsumer struct {
	StackID  string `json:"stack_id"`
	Repo     string `json:"repo"`
	StackKey string `json:"stack_key"`
	Ref      string `json:"ref,omitempty"`
	Behind   int    `json:"behind,omitempty"`
}

// GraphView is the body of GET /v1/repos/{owner}/{repo}/graph.
type GraphView struct {
	Repo  string `json:"repo"`
	SHA   string `json:"sha"`
	Graph Graph  `json:"graph"`
	// StackIDs maps stack keys to server stack ids.
	StackIDs map[string]string `json:"stack_ids,omitempty"`
	// Affected and Waves replay a run's resolution when ?run= is given.
	Affected []AffectedStack `json:"affected,omitempty"`
	Waves    [][]string      `json:"waves,omitempty"`
}

// Overview is the body of GET /v1/overview. Drifted leaves out the stacks
// of archived repositories.
type Overview struct {
	Repos          int                 `json:"repos"`
	Stacks         int                 `json:"stacks"`
	Drifted        int                 `json:"drifted"`
	LocksHeld      int                 `json:"locks_held"`
	RunsByStatus   map[RunStatus]int   `json:"runs_by_status"`
	StacksByStatus map[StackStatus]int `json:"stacks_by_status"`
	RecentRuns     []Run               `json:"recent_runs,omitempty"`
}

// RepoSummary is one row of GET /v1/repos. Drifted is 0 for an archived
// repository, whose drift is no longer checked.
type RepoSummary struct {
	ID            int64      `json:"id"`
	FullName      string     `json:"full_name"`
	DefaultBranch string     `json:"default_branch"`
	Archived      bool       `json:"archived"`
	Stacks        int        `json:"stacks"`
	Drifted       int        `json:"drifted"`
	LocksHeld     int        `json:"locks_held"`
	LastRunAt     *time.Time `json:"last_run_at,omitempty"`
}

// UnlockRequest is the body of POST /v1/stacks/{id}/unlock and of
// POST /v1/unlock, which addresses the stack by repository and key instead.
type UnlockRequest struct {
	Repo       string `json:"repo,omitempty"`
	StackKey   string `json:"stack_key,omitempty"`
	Reason     string `json:"reason,omitempty"`
	ForceState bool   `json:"force_state,omitempty"`
}

// CancelRunRequest is the body of POST /v1/runs/{id}/cancel.
type CancelRunRequest struct {
	Interrupt bool `json:"interrupt,omitempty"`
}

// UnlockResponse is returned by the unlock endpoints.
type UnlockResponse struct {
	Released []LockInfo `json:"released"`
}

// Error is the body of every non-2xx response.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details,omitempty"`
}

// Error implements the error interface.
func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Codes of the Error that refuses a request for a stack's outputs, beside
// the generic codes such as not_found and forbidden.
const (
	// ErrCodeOutputsDisabled means the server is not configured to read
	// state objects.
	ErrCodeOutputsDisabled = "outputs_disabled"
	// ErrCodeOutputsNotShared means the stack's outputs configuration on
	// its default branch does not list the reader.
	ErrCodeOutputsNotShared = "outputs_not_shared"
	// ErrCodeStateLocationUnknown means the server does not know which
	// object holds the stack's state.
	ErrCodeStateLocationUnknown = "state_location_unknown"
	// ErrCodeProducerUnapplied means the producer is a stack of the
	// reader's own pull request that reads cannot find yet.
	ErrCodeProducerUnapplied = "producer_unapplied"
	// ErrCodeStateBucketNotAllowed means the state object lies outside the
	// buckets and prefixes the server may read for the producer's
	// repository.
	ErrCodeStateBucketNotAllowed = "state_bucket_not_allowed"
	// ErrCodeStateNotFound means the state object does not exist.
	ErrCodeStateNotFound = "state_not_found"
	// ErrCodeStateAccessDenied means S3 or KMS denied the server access to
	// the state object.
	ErrCodeStateAccessDenied = "state_access_denied"
	// ErrCodeStateEncrypted means the state is encrypted by OpenTofu, which
	// the server does not decrypt.
	ErrCodeStateEncrypted = "state_encrypted"
	// ErrCodeStateUnsupported means the state's format version is not one
	// the server reads.
	ErrCodeStateUnsupported = "state_unsupported"
	// ErrCodeStateTooLarge means the state object or its outputs exceed the
	// server's limits.
	ErrCodeStateTooLarge = "state_too_large"
	// ErrCodeStateUnreadable means the server could not decode the state
	// object.
	ErrCodeStateUnreadable = "state_unreadable"
)

// Page wraps list responses.
type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
	Total      int    `json:"total,omitempty"`
}

// Whoami is the body of GET /v1/me.
type Whoami struct {
	Login     string   `json:"login"`
	AvatarURL string   `json:"avatar_url,omitempty"`
	Orgs      []string `json:"orgs"`
	Admin     bool     `json:"admin,omitempty"`
}

// APIKey is the metadata of an automation key, as listed by GET /v1/keys
// and returned by POST /v1/keys and DELETE /v1/keys/{id}. It never carries
// the secret.
type APIKey struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	CreatedBy  string     `json:"created_by,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	// ReadOnly is true when the key is refused every mutating route.
	ReadOnly bool `json:"read_only,omitempty"`
	// InstallationID, when set, is the one installation the key may see.
	InstallationID *int64 `json:"installation_id,omitempty"`
	// ExpiresAt, when set, is when the key stops authenticating.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// CreateAPIKeyRequest is the body of POST /v1/keys. A key is an unscoped
// administrator unless the request narrows it: ReadOnly refuses it every
// mutating route, InstallationID limits it to one installation (zero means
// every installation), and ExpiresAt sets an expiry that must be in the
// future. A restricted key can never create keys, so only an administrator
// key reaches this endpoint.
type CreateAPIKeyRequest struct {
	Name           string     `json:"name"`
	ReadOnly       bool       `json:"read_only,omitempty"`
	InstallationID int64      `json:"installation_id,omitempty"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
}

// CreatedAPIKey is the body of POST /v1/keys: the key's metadata and, in
// Secret, the full `sk_` key shown exactly once.
type CreatedAPIKey struct {
	APIKey
	Secret string `json:"secret"`
}

// APIKeyList is the body of GET /v1/keys, newest first.
type APIKeyList struct {
	Keys []APIKey `json:"keys"`
}

// MaxFreezeReason is the longest reason a freeze may carry, in characters.
const MaxFreezeReason = 500

// ErrCodeFrozen is the code of the 423 Error that refuses a manual apply
// while a freeze covers its repository; its details carry the freeze under
// "freeze".
const ErrCodeFrozen = "frozen"

// Freeze stops every new apply of one repository, or of every repository
// when Repo is empty, until it is lifted or expires, and holds back the
// later waves of applies already running. IncludeDrift also stops
// scheduled drift checks.
type Freeze struct {
	ID           string     `json:"id"`
	Repo         string     `json:"repo,omitempty"`
	Reason       string     `json:"reason"`
	IncludeDrift bool       `json:"include_drift"`
	CreatedBy    string     `json:"created_by"`
	CreatedAt    time.Time  `json:"created_at"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	LiftedBy     string     `json:"lifted_by,omitempty"`
	LiftedAt     *time.Time `json:"lifted_at,omitempty"`
}

// FreezeList is the body of GET /v1/freezes: the active freezes the caller
// can see, server-wide first, then by repository. CanFreeze, present when
// the request named a repository, says whether the caller may set and
// lift a freeze of it; CanFreezeServer says whether the caller may set and
// lift a server-wide freeze.
type FreezeList struct {
	Freezes         []Freeze `json:"freezes"`
	CanFreeze       *bool    `json:"can_freeze,omitempty"`
	CanFreezeServer bool     `json:"can_freeze_server"`
}

// CreateFreezeRequest is the body of POST /v1/freezes. An empty Repo
// freezes every repository of the server. Reason is required, and
// ExpiresAt, when set, must be in the future.
type CreateFreezeRequest struct {
	Repo         string     `json:"repo,omitempty"`
	Reason       string     `json:"reason"`
	IncludeDrift bool       `json:"include_drift,omitempty"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
}

// AuditEntry is one audited action, such as an unlock or a re-run, as
// listed by GET /v1/audit.
type AuditEntry struct {
	At     time.Time `json:"at"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	// Target names what the action was applied to, such as a stack or a
	// run.
	Target  string         `json:"target,omitempty"`
	Details map[string]any `json:"details,omitempty"`
}

// DiagnosticSeverity is the severity of a configuration or graph Diagnostic.
type DiagnosticSeverity string

const (
	// SeverityError marks a problem that makes the configuration invalid:
	// the same problems the graph and affected commands reject.
	SeverityError DiagnosticSeverity = "error"
	// SeverityWarning marks a problem that leaves the configuration usable,
	// the same warnings a scan reports.
	SeverityWarning DiagnosticSeverity = "warning"
)

// Diagnostic is one problem the validate command found in the configuration
// files or the dependency graph. File is repository relative with forward
// slashes, empty when the problem belongs to no single file. Line and Column
// are 1 based and 0 when the loader does not know them.
type Diagnostic struct {
	Severity DiagnosticSeverity `json:"severity"`
	Message  string             `json:"message"`
	File     string             `json:"file,omitempty"`
	Line     int                `json:"line,omitempty"`
	Column   int                `json:"column,omitempty"`
}

// ValidationReport is the result of validating a repository: every
// Diagnostic the validate command found, sorted by file, line, column,
// severity then message, with the error and warning counts. Valid is true
// when there are no error diagnostics. It is the stable shape of
// `stackorder validate --format json`.
type ValidationReport struct {
	Valid       bool         `json:"valid"`
	Errors      int          `json:"errors"`
	Warnings    int          `json:"warnings"`
	Diagnostics []Diagnostic `json:"diagnostics"`
}
