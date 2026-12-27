// Mirror of api/v1/types.go: non-omitempty slices and maps are `| null` because Go encodes nil as null.

/** Distinguishes the two node types of the dependency graph. */
export type NodeKind = 'stack' | 'module';

/** Where a module's source lives. */
export type ModuleKind = 'local' | 'git' | 'registry';

/** One of the three edge kinds of the dependency graph. */
export type EdgeType = 'depends_on' | 'uses_module' | 'reads_state';

/** The Terraform-compatible binary a stack is run with. */
export type Tool = 'terraform' | 'tofu';

/** What a run does to its stacks. */
export type RunMode = 'plan' | 'apply' | 'drift';

/** What started a run. */
export type Trigger = 'pull_request' | 'comment' | 'push' | 'schedule' | 'rerequest' | 'manual';

/** The state of a run as a whole. */
export type RunStatus =
  | 'pending'
  | 'planning'
  | 'planned'
  | 'applying'
  | 'applied'
  | 'failed'
  | 'unconfirmed'
  | 'superseded'
  | 'cancelled';

/** The state of one stack inside a run. */
export type StackStatus =
  | 'pending'
  | 'planning'
  | 'planned'
  | 'applying'
  | 'applied'
  | 'failed'
  | 'blocked'
  | 'noop'
  | 'unconfirmed'
  | 'unknown'
  | 'skipped'
  | 'cancelled';

/** What the CLI reports for one plan, apply or drift execution. */
export type ResultStatus = 'success' | 'failure' | 'error' | 'cancelled';

/** The verdict of a named policy or cost check. */
export type CheckStatus = 'pass' | 'fail' | 'warn';

/** Why a stack is in the affected set. */
export type Reason = 'changed' | 'watch_path' | 'module' | 'reads_state' | 'dependent' | 'requested' | 'applied';

/** Every run status in state machine order. */
export const RUN_STATUSES: readonly RunStatus[] = [
  'pending',
  'planning',
  'planned',
  'applying',
  'applied',
  'failed',
  'unconfirmed',
  'superseded',
  'cancelled',
];

/** Every stack status in state machine order. */
export const STACK_STATUSES: readonly StackStatus[] = [
  'pending',
  'planning',
  'planned',
  'applying',
  'applied',
  'failed',
  'blocked',
  'noop',
  'unconfirmed',
  'unknown',
  'skipped',
  'cancelled',
];

/** Mirrors RunStatus.Terminal: no further transitions are expected. */
export function runTerminal(status: RunStatus): boolean {
  return (
    status === 'applied' ||
    status === 'failed' ||
    status === 'unconfirmed' ||
    status === 'superseded' ||
    status === 'cancelled'
  );
}

/** Mirrors StackStatus.Terminal: the stack has finished for this run. */
export function stackTerminal(status: StackStatus): boolean {
  return !(status === 'pending' || status === 'planning' || status === 'planned' || status === 'applying');
}

/** Whether a run has finished, counting a cancelled run as running until every stack it left running has finished. */
export function runSettled(run: Pick<Run, 'mode' | 'status' | 'stacks'>): boolean {
  if (run.status !== 'cancelled') return runTerminal(run.status);
  const done = (s: StackStatus) => stackTerminal(s) || (run.mode !== 'apply' && s === 'planned');
  return (run.stacks ?? []).every((s) => done(s.status));
}

/** Mirrors v1.QualifiedStackKey. */
export function qualifiedStackKey(repo: string, key: string): string {
  return `${repo}//${key}`;
}

/** Mirrors v1.SplitQualifiedStackKey; repo is empty for an unqualified key. */
export function splitQualifiedStackKey(qualified: string): { repo: string; key: string } {
  const i = qualified.indexOf('//');
  if (i < 0) return { repo: '', key: qualified };
  return { repo: qualified.slice(0, i), key: qualified.slice(i + 2) };
}

/** Where a stack keeps its state. */
export interface Backend {
  type: string;
  bucket?: string;
  key?: string;
  region?: string;
  dynamodb_table?: string;
  use_lockfile?: boolean;
  workspace_key_prefix?: string;
  endpoint?: string;
}

/** Narrows the apply policy for one stack. */
export interface StackApplyConfig {
  allowed_teams?: string[];
  plan_files?: string[];
}

/** The per-mode values of an environment variable; drift falls back to plan. */
export interface EnvModes {
  plan?: string;
  apply?: string;
  drift?: string;
}

/** The value of one environment variable: a string for every mode, or per-mode values. */
export type EnvValue = string | EnvModes;

/** Environment variable names mapped to their values. */
export type EnvConfig = Record<string, EnvValue>;

/** The per-mode state lock timeouts; drift falls back to plan. */
export interface LockTimeoutModes {
  plan?: string;
  apply?: string;
  drift?: string;
}

/** How long a run waits for a held state lock: a duration for every mode, or per-mode durations. */
export type LockTimeout = string | LockTimeoutModes;

/** The per-mode state lock settings; drift falls back to plan, and apply is always true. */
export interface StateLockModes {
  plan?: boolean;
  apply?: boolean;
  drift?: boolean;
}

/** Whether a run takes the state lock: a boolean for plan and drift, or per-mode values. */
export type StateLock = boolean | StateLockModes;

/** Stack relative globs of other files a stack or an instance reads. */
export type WatchList = string[];

/** The stacks that may read the root module outputs of a stack; null readers means not shared. */
export interface OutputsConfig {
  readers: string[] | null;
  sensitive?: string;
}

/** The overrides of one instance of a stack. */
export interface InstanceConfig {
  environment?: string;
  workspace?: string;
  backend_config?: string[];
  var_files?: string[];
  watch?: WatchList;
  env?: EnvConfig;
  plan_output?: string;
  apply?: StackApplyConfig;
  depends_on?: string[];
  ignore_inferred?: string[];
  state_lock_timeout?: LockTimeout;
  state_lock?: StateLock;
  refresh?: boolean;
  outputs?: OutputsConfig;
}

/** Instance names mapped to their overrides; JSON always uses this map form. */
export type Instances = Record<string, InstanceConfig>;

/** A per-stack .stackorder.yaml. */
export interface StackConfig {
  depends_on?: string[];
  workspace?: string;
  tool?: Tool;
  tool_version?: string;
  environment?: string;
  apply?: StackApplyConfig;
  plan_output?: string;
  ignore_inferred?: string[];
  instances?: Instances;
  backend_config?: string[];
  var_files?: string[];
  watch?: WatchList;
  env?: EnvConfig;
  state_lock_timeout?: LockTimeout;
  state_lock?: StateLock;
  refresh?: boolean;
  outputs?: OutputsConfig;
}

/** A node of the graph that Terraform runs in. */
export interface Stack {
  key: string;
  path: string;
  instance?: string;
  workspace?: string;
  repo?: string;
  backend?: Backend;
  environment?: string;
  tool?: Tool;
  tool_version?: string;
  tool_version_source?: string;
  version_file?: string;
  plan_output?: string;
  config?: StackConfig;
  external?: boolean;
  watch_paths?: string[];
  watch_globs?: string[];
}

/** A node of the graph that stacks and other modules consume. */
export interface Module {
  key: string;
  kind: ModuleKind;
  path?: string;
  source: string;
  ref?: string;
}

/** Points at a node by kind and key. */
export interface NodeRef {
  kind: NodeKind;
  key: string;
}

/** Connects two nodes. */
export interface Edge {
  from: NodeRef;
  to: NodeRef;
  type: EdgeType;
  inferred?: boolean;
  meta?: Record<string, string>;
}

/** The dependency graph of one repository at one commit. */
export interface Graph {
  repo: string;
  sha: string;
  tree_hash?: string;
  stacks: Stack[] | null;
  modules: Module[] | null;
  edges: Edge[] | null;
  warnings?: string[];
}

/** An orchestration lock. */
export interface LockInfo {
  stack_id?: string;
  stack_key?: string;
  run_id: string;
  pr_number?: number;
  taken_at: string;
  reason?: string;
}

/** One entry of a resolution result. */
export interface AffectedStack {
  key: string;
  path: string;
  instance?: string;
  workspace?: string;
  wave: number;
  reasons: Reason[] | null;
  environment?: string;
  tool?: Tool;
  tool_version?: string;
  plan_output?: string;
  via?: string[];
  locked_by?: LockInfo;
}

/** One element of the GitHub Actions matrix include list. */
export interface MatrixEntry {
  stack: string;
  key: string;
  instance?: string;
  workspace: string;
  environment: string;
  wave: number;
  tool: Tool;
  tool_version: string;
  plan_output: string;
  sha?: string;
  plan_run_id?: number;
  artifact?: string;
}

/** The JSON GitHub Actions expects in a strategy.matrix expression. */
export interface Matrix {
  include: MatrixEntry[] | null;
}

/** The redacted, size independent digest of a plan. */
export interface PlanSummary {
  adds: number;
  changes: number;
  destroys: number;
  replaces: number;
  imports?: number;
  moves?: number;
  forgets?: number;
  added?: string[];
  changed?: string[];
  destroyed?: string[];
  replaced?: string[];
  forgotten?: string[];
  output_changes?: number;
  drifts?: number;
  drifted?: string[];
}

/** A plan a person requested with `stackorder plan --replace` or `--refresh-only`. */
export interface PlanVariant {
  replace?: string[];
  refresh_only?: boolean;
  requested_by?: string;
}

/** The probable holder of a state lock: a best-effort match by time. */
export interface StateLockHolder {
  run_id: string;
  mode?: RunMode;
  status?: StackStatus;
  job_url?: string;
}

/** The Terraform or OpenTofu state lock a job found held. */
export interface StateLockInfo {
  id: string;
  path?: string;
  operation?: string;
  who?: string;
  version?: string;
  created?: string;
  tool?: Tool;
  holder?: StateLockHolder;
}

/** A stored check verdict. */
/** A check owner's acceptance of one failed verdict for its plan run. */
export interface CheckWaiver {
  waived_by: string;
  reason: string;
  summary?: string;
  waived_at: string;
}

export interface Check {
  name: string;
  status: CheckStatus;
  summary?: string;
  details_url?: string;
  updated_at: string;
  waiver?: CheckWaiver;
}

/** One stack's row inside a run. */
export interface RunStack {
  stack_id: string;
  key: string;
  path: string;
  instance?: string;
  workspace?: string;
  environment?: string;
  wave: number;
  status: StackStatus;
  reasons?: Reason[];
  summary?: PlanSummary;
  exit_code?: number;
  job_url?: string;
  plan_artifact?: string;
  tool?: Tool;
  tool_version?: string;
  no_refresh?: boolean;
  variant?: PlanVariant;
  plan_text?: string;
  truncated?: boolean;
  checks?: Check[];
  blocked_by?: string[];
  replan_after?: string[];
  plan_output?: string;
  plan_url?: string;
  lock?: LockInfo;
  error_text?: string;
  state_lock?: StateLockInfo;
  started_at?: string;
  finished_at?: string;
}

/** The human and automation view of a run. */
export interface Run {
  id: string;
  repo: string;
  sha: string;
  base_sha?: string;
  pr_number?: number;
  trigger: Trigger;
  mode: RunMode;
  status: RunStatus;
  requested_by?: string;
  cancelled_by?: string;
  created_at: string;
  started_at?: string;
  finished_at?: string;
  waves: number;
  current_wave: number;
  stacks?: RunStack[];
  stack_count?: number;
  stack_keys?: string[];
  summary?: PlanSummary;
  warnings?: string[];
  html_url?: string;
  removed?: RemovedStack[];
  break_glass?: BreakGlass;
}

/** One reason the apply gate refused, or would have refused, an apply. */
export interface GateFailure {
  layer: number;
  name?: string;
  reason: string;
  stacks?: string[];
}

/** An apply started with `stackorder break-glass` past the gate failures it lists. */
export interface BreakGlass {
  reason: string;
  overridden?: GateFailure[];
}

/** Where a stack keeps its state. */
export interface StateObject {
  bucket: string;
  key: string;
  region?: string;
  endpoint?: string;
}

/** A stack of the default-branch graph that a pull request's head commit removes. */
export interface RemovedStack {
  key: string;
  path: string;
  resources?: number;
  state?: StateObject;
}

/** The body returned by POST /v1/runs and, for a re-run, POST /v1/runs/{id}/rerun. */
export interface CreateRunResponse {
  run_id: string;
  status: RunStatus;
  existing: boolean;
  run?: Run;
}

/** Points at one stack row in one run. */
export interface RunStackRef {
  run_id: string;
  sha: string;
  pr_number?: number;
  status: StackStatus;
  summary?: PlanSummary;
  finished_at?: string;
  job_url?: string;
  state_lock?: StateLockInfo;
}

/** The latest drift observation for a stack. */
export interface DriftStatus {
  checked_at: string;
  drifted: boolean;
  summary?: PlanSummary;
  issue_number?: number;
  issue_url?: string;
}

/** Records that a stack pins a module at a ref. */
export interface ModuleConsume {
  module_key: string;
  ref?: string;
  latest?: string;
  behind?: number;
}

/** The body of GET /v1/stacks/{id}. */
export interface StackDetail {
  id: string;
  repo: string;
  key: string;
  path: string;
  instance?: string;
  workspace?: string;
  environment?: string;
  backend?: Backend;
  tool?: Tool;
  last_apply?: RunStackRef;
  last_plan?: RunStackRef;
  last_drift?: RunStackRef;
  drift?: DriftStatus;
  lock?: LockInfo;
  depends_on?: string[];
  dependents?: string[];
  modules?: ModuleConsume[];
  removed_at?: string;
  removed_with_resources?: boolean;
}

/** The optional body of POST /v1/stacks/{id}/acknowledge-removal. */
export interface AcknowledgeRemovalRequest {
  reason?: string;
  removed_at?: string;
}

/** How an applied plan changed a resource. */
export type ResourceAction = 'create' | 'update' | 'replace';

/** The applied run whose plan last created, updated or replaced a resource. */
export interface ResourceChange {
  action: ResourceAction;
  run_id: string;
  sha: string;
  pr_number?: number;
  finished_at?: string;
}

/** One managed resource of a stack: where it sits and what it is, never what it holds. */
export interface StackResource {
  address: string;
  type: string;
  module?: string;
  provider?: string;
  tainted?: boolean;
  deposed?: boolean;
  last_change?: ResourceChange;
}

/** The body of GET /v1/stacks/{id}/resources. */
export interface StackResources {
  run_id?: string;
  mode?: RunMode;
  sha?: string;
  reported_at?: string;
  changed_at?: string;
  total: number;
  truncated?: boolean;
  items: StackResource[] | null;
}

/** One released version of a git module. */
export interface ModuleVersion {
  version: string;
  sha?: string;
  tagged_at: string;
}

/** A stack that uses a module. */
export interface ModuleConsumer {
  stack_id: string;
  repo: string;
  stack_key: string;
  ref?: string;
  behind?: number;
}

/** The body of GET /v1/modules/{id}. */
export interface ModuleDetail {
  id: string;
  key: string;
  kind: ModuleKind;
  source: string;
  latest?: string;
  versions?: ModuleVersion[];
  consumers?: ModuleConsumer[];
}

/** The body of GET /v1/repos/{owner}/{repo}/graph. */
export interface GraphView {
  repo: string;
  sha: string;
  graph: Graph;
  stack_ids?: Record<string, string>;
  affected?: AffectedStack[];
  waves?: string[][];
}

/** The body of GET /v1/overview. */
export interface Overview {
  repos: number;
  stacks: number;
  drifted: number;
  locks_held: number;
  runs_by_status: Partial<Record<RunStatus, number>> | null;
  stacks_by_status: Partial<Record<StackStatus, number>> | null;
  recent_runs?: Run[];
}

/** One row of GET /v1/repos. */
export interface RepoSummary {
  id: number;
  full_name: string;
  default_branch: string;
  archived: boolean;
  stacks: number;
  drifted: number;
  locks_held: number;
  last_run_at?: string;
}

/** The body of POST /v1/runs/{id}/cancel. */
export interface CancelRunRequest {
  interrupt?: boolean;
}

/** The body of POST /v1/stacks/{id}/unlock. */
export interface UnlockRequest {
  repo?: string;
  stack_key?: string;
  reason?: string;
  force_state?: boolean;
}

/** Returned by the unlock endpoints. */
export interface UnlockResponse {
  released: LockInfo[] | null;
}

/** A freeze of applies, of one repository or, without repo, of the whole server. */
export interface Freeze {
  id: string;
  repo?: string;
  reason: string;
  include_drift: boolean;
  created_by: string;
  created_at: string;
  expires_at?: string;
  lifted_by?: string;
  lifted_at?: string;
}

/** GET /v1/freezes: the active freezes the caller can see. */
export interface FreezeList {
  freezes: Freeze[] | null;
  can_freeze?: boolean;
  can_freeze_server: boolean;
}

/** Body of POST /v1/freezes; without repo it freezes the whole server. */
export interface CreateFreezeRequest {
  repo?: string;
  reason: string;
  include_drift?: boolean;
  expires_at?: string;
}

/** One row of GET /v1/audit. */
export interface AuditEntry {
  at: string;
  actor: string;
  action: string;
  target?: string;
  details?: Record<string, unknown>;
}

/** The body of every non-2xx response (v1.Error). */
export interface ApiErrorBody {
  code: string;
  message: string;
  details?: unknown;
}

/** Wraps list responses. */
export interface Page<T> {
  items: T[] | null;
  next_cursor?: string;
  total?: number;
}

/** The body of GET /v1/me. */
export interface Whoami {
  login: string;
  avatar_url?: string;
  orgs: string[] | null;
  admin?: boolean;
}
