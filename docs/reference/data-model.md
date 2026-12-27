---
description: 'The Postgres schema behind the Stackorder server: graph, run, queue and access tables, the work queue, database size, retention and schema migrations.'
---

# Data model

Postgres is the server's only stateful dependency. It holds the graphs, the run history, the locks, the audit log and the work queue. Nothing in it is needed to operate Terraform, except by stacks that read [shared outputs](/configuration/outputs): wiping the database loses history and locks, never state. It also loses where each stack's state lives, so shared outputs answer `state_location_unknown` for a stack until its next apply or drift job, and the plans of the stacks that read its outputs fail until then. Each stack's resource list is gone too until its next apply or drift job reports it again.

All timestamps are UTC `timestamptz`. Stackorder's own ids (`runs.id`, `stacks.id`, `modules.id`, `graphs.id`, `dispatches.id`) are UUIDs; `installations.id` and `repos.id` are GitHub's numeric ids. The schema is created by the migrations in `migrations/`, `0001_graph` to `0031_check_waivers`. `repos` and `graphs` reference each other (`repos.default_graph_id` → `graphs`, `graphs.repo_id` → `repos`), and `repos.default_graph_id` is `DEFERRABLE INITIALLY DEFERRED` so a data-only dump of both tables restores in a single transaction; see [Upgrades and backups](/operations/upgrades-and-backups#data-only).

## Tables {#tables}

### Graph {#graph-tables}

| Table | Key columns | Notes |
| --- | --- | --- |
| `installations` | `id`, `account`, `account_type`, `suspended_at`, `suspend_observed_at` | One per GitHub App installation. `suspend_observed_at` is the observation time of the last `suspend`/`unsuspend` applied — a webhook delivery's `received_at`, or the database time the daily sync read before listing — so an `installation` event observed earlier but processed later is ignored and the suspension follows the most recently observed one |
| `repos` | `id`, `installation_id`, `full_name` (unique), `default_branch`, `config` (jsonb), `config_sha`, `private`, `default_graph_id`, `archived` | `id` is GitHub's repository id, which a rename or a transfer keeps, and `full_name` follows renames; a row whose name another repository took is renamed `full_name~id` until it is forgotten. `config` is the parsed `stackorder.yaml` of the default branch at `config_sha`; `default_graph_id` is the graph of the last merged pull request; `archived` (migration 0019) is `true` while GitHub has the repository archived, and stops its [drift checks](/configuration/drift#archived) |
| `graphs` | `id`, `repo_id`, `sha`, `tree_hash`, `warnings`, `external_stacks`, `created_at` | One row per repository and commit (`UNIQUE (repo_id, sha)`); `tree_hash` enables cache hits |
| `merge_default_graphs` | `repo_id`, `pr_number`, `merge_sha`, `previous_graph_id`, `recorded`, `captured_at` | One row per `on_merge` merge (migration 0021), written when its event is first handled: `previous_graph_id` is the default graph found then, which is the graph from before the merge unless a push already recorded a newer one, null when there was none, and `recorded` says whether the merge has recorded its pull request's graph as the default graph. A retried merge event checks the [current base](/guide/how-it-works#apply-gate) over `previous_graph_id` and, once `recorded` is true, does not record the graph again |
| `stacks` | `id`, `repo_id`, `key`, `path`, `workspace`, `backend` (jsonb), `environment`, `tool`, `config` (jsonb), `state_object` (jsonb), `state_object_run_id`, `state_object_at`, `first_seen_at`, `last_seen_at`, `removed_at`, `removed_with_resources` | Stable identity per repository and key (`UNIQUE (repo_id, key)`), so history survives commits. `key` is `path` or `path:instance`, so each [instance](/configuration/instances) of a directory has its own row, and the instance is split off the key rather than stored in a column; `workspace` is the Terraform workspace the CLI selects, empty for none. `backend` holds the effective S3 bucket, key, region, endpoint and lock settings, after `backend_config`. `state_object` is the bucket, key, region and, when the backend names one, S3 endpoint where the newest apply or drift job that reported one found the stack's state, with that job's run and the time it was recorded; [shared outputs](/configuration/outputs#state-location) read the state from there. With shared outputs on, the object must lie under an entry of `STACKORDER_STATE_BUCKETS` granted to the stack's repository: a report of any other object leaves `state_object` null, with that job's run and time. Saving a graph rewrites `backend` and `config` but never `state_object`. `first_seen_at` and `last_seen_at` bound when a graph last carried the stack. `removed_at` is set when the repository's default-branch graph (`repos.default_graph_id`) no longer lists the stack and cleared when it lists it again, so the stack lists and [`/v1/overview`](/reference/api#overview) leave removed stacks out while their history, runs and last resource list stay; a stack reached directly by id is still served. `removed_with_resources` (migration 0023) is set `true` when a stack is stamped removed while its last resource list in `stack_resources` holds a resource, and reset to `NULL` when the stack returns or someone [acknowledges](/reference/api#acknowledge-removal) the removal; stacks removed before the migration have `NULL`, and the flag counts only while `removed_at` is set, as after a restore by an older release |
| `graph_stacks` | `graph_id`, `stack_id`, `node` (jsonb) | Which stacks a graph has, with the stack node as scanned, including its `instance`, `watch_paths` and `watch_globs` |
| `modules` | `id`, `source_key` (unique), `base_key`, `kind` (`local`, `git`, `registry`), `source`, `path`, `ref` | One row per pinned module (`key@ref`) and one ref-less family row per `base_key`, which versions attach to |
| `graph_modules` | `graph_id`, `module_id`, `node` (jsonb) | Which modules a graph has |
| `edges` | `graph_id`, `from_kind`, `from_key`, `to_kind`, `to_key`, `type`, `inferred`, `meta` (jsonb) | Keys rather than ids, so an edge can point at a stack in another repository; `meta` holds `ref` and `source` for module edges, `bucket`, `key` and, when the reader names one, `endpoint` for a `reads_state` edge inferred from `terraform_remote_state`, and `source` `stackorder_outputs` for one inferred from a `stackorder_outputs` block |
| `module_versions` | `module_id`, `version`, `sha`, `tagged_at` | Semver tags pushed to module repositories |

### Runs {#run-tables}

| Table | Key columns | Notes |
| --- | --- | --- |
| `runs` | `id`, `repo_id`, `sha`, `base_sha`, `pr_number`, `trigger`, `mode`, `status`, `requested_by`, `graph_id`, `waves`, `current_wave`, `warnings`, `workflow_run_id`, `workflow_run_attempt`, `check_runs` (jsonb), `comment_id`, `created_at`, `started_at`, `finished_at`, `render_due_at`, `removed_stacks` (jsonb), `cancelled_by`, `cancel_settled_at`, `cancel_interrupt`, `break_glass` (jsonb) | `trigger` is `pull_request`, `comment`, `push`, `schedule`, `rerequest` or `manual`; `check_runs` records the GitHub check run ids the server created; `comment_id` is the GitHub id of the pull request comment that tracks an apply run, `NULL` until the server looks it up and a positive id once posted; it is `0` only for a terminal run that has no such comment and gets none, never for a [break-glass](/configuration/environments-and-authorization#break-glass) run, whose comment carries its announcement, and a run still in progress whose comment was deleted or belongs to a replaced App is given a new one; `render_due_at` (migration 0018) is set when the run becomes `planned`, `applied`, `failed`, `unconfirmed` or `cancelled`, moved to the current time when a render of it in one of those statuses fails, and cleared by the first render to GitHub that succeeds after it, and every render of a run so marked covers every stack, so the reconcile job renders again a finished run whose checks and comments may still show it in progress (partial index `runs_render_due_idx`); `removed_stacks` (migration 0023) holds the stacks a pull request plan run's head commit [removes](/guide/concepts#removing-a-stack), with their resource count and state location at the graph upload, `[]` when it removes none and `NULL` on a run no graph upload resolved; `cancelled_by` (migration 0024) is who [cancelled](/reference/api#cancel) the run, empty when nobody did or its workflow run was cancelled in GitHub, `cancel_settled_at` when a cancelled run claimed its settlement, just before it posts its reply and settles its locks, so it does both at most once; the reconcile job settles a cancelled run that has not claimed it once no stack of it is still running, and an error after the claim is not retried (see [Stop a run in progress](/operations/troubleshooting#cancel-run)), and `cancel_interrupt` whether the cancel asked to interrupt the run's applies, so a workflow run bound after it is cancelled too; `break_glass` (migration 0026) holds, on an apply started with [`stackorder break-glass`](/configuration/environments-and-authorization#break-glass), the reason given and the gate failures it overrode, and is `NULL` on every other run. The [unfinished-work gauges](/reference/metrics#unfinished) read the runs still open through the partial index `runs_open_idx` (migration 0030) |
| `run_stacks` | `run_id`, `stack_id`, `wave`, `mode`, `status`, `reasons`, `via`, `environment`, `adds`, `changes`, `destroys`, `replaces`, `has_changes`, `exit_code`, `job_url`, `plan_artifact`, `plan_run_id`, `plan_run_attempt`, `tool`, `tool_version`, `no_refresh`, `variant` (jsonb), `state_lock` (jsonb), `summary` (jsonb), `plan_text`, `plan_text_truncated`, `plan_url`, `plan_output`, `error_text`, `blocked_by`, `replan_after`, `replan_refused`, `source_run_id`, `dispatch_id`, `started_at`, `finished_at`, `updated_at` | One row per stack per run; the observability core. `via` lists the modules or stacks the change reached the stack through, as the graph replay shows it. `replan_after` lists, in an apply run, the stacks before this one whose plans change outputs; `replan_refused` says the apply job refused the new plan it made after them. `source_run_id` is the plan run an apply row took its plan from. `tool` and `tool_version` are the exact tool and version that made the plan, as the plan job reported them; an apply row copies them from its plan, and its dispatch installs that version. `no_refresh` (migration 0027) says the plan skipped refreshing state, through [`refresh: false`](/configuration/stackorder-yaml#refresh) or a `-refresh=false` in `TF_CLI_ARGS` or `TF_CLI_ARGS_plan`; an apply row copies it from its plan and takes its job's value instead when the job planned again and recorded the new plan's summary, so a new plan that failed or was refused before its summary was recorded leaves the saved plan's value. `variant` (migration 0028) is the [plan variant](/reference/github-app#plan-variants) a person requested with `stackorder plan --replace` or `--refresh-only`, as `{"replace": [...], "refresh_only": true, "requested_by": "<login>"}`, and `NULL` for an ordinary plan; an apply row copies it from its plan, and a manual apply row takes it from a `stackorder apply --local` that planned with one. `state_lock` (migration 0029) is the [state lock](/operations/troubleshooting#state-lock-held) the row's job failed to take, as `{"id": ..., "path": ..., "operation": ..., "who": ..., "version": ..., "created": ..., "tool": ..., "holder": {"run_id": ..., "mode": ..., "status": ..., "job_url": ...}}`, with `holder` the row of the stack whose job most probably took the lock, matched by time when the result was recorded, and `NULL` when the job did not fail on a held lock; every result replaces it. `plan_run_id` and `plan_run_attempt` are the Actions workflow run, and its attempt, whose job reported the plan; a plan job that ends without success finds the rows it reported through the partial index `run_stacks_plan_run_idx`. `plan_text` is capped at 256 KB, or 8 KB with the artifact bucket. The [unfinished-work gauges](/reference/metrics#unfinished) read the rows planning or applying through the partial index `run_stacks_in_flight_idx` (migration 0030) |
| `checks` | `run_id`, `stack_id`, `name`, `status`, `summary`, `details`, `details_url`, `updated_at` | Named check verdicts, one per stack, run and name |
| `check_waivers` | `run_id`, `stack_id`, `name`, `waived_by`, `reason`, `summary`, `verdict_at`, `created_at` | A check owner's [waiver](/configuration/workflows#waive) of one failed verdict (migration 0031), at most one per check row and deleted with it; `summary` is the verdict's summary when it was waived, and the waiver counts only while `verdict_at` equals the check's `updated_at`, so a verdict reported again, even an identical one, is no longer waived |
| `dispatches` | `id`, `run_id`, `wave`, `environment`, `mode`, `chunk`, `workflow_run_id`, `dispatched_at`, `sent_at`, `completed_at`, `conclusion`, `held_at` | One row per `workflow_dispatch`, unique per (run, wave, environment, mode, chunk); a workflow run id belongs to at most one dispatch; `held_at` (migration 0025) is the last time a [freeze](/operations/freezes) held the dispatch back unsent, and the timeout of a dispatch never sent counts from it when it is later than `dispatched_at` |
| `locks` | `stack_id`, `run_id`, `pr_number`, `taken_at`, `reason` | Primary key on `stack_id`, so a lock is unique by construction |
| `drift` | `id`, `stack_id`, `run_id`, `checked_at`, `drifted`, `summary` (jsonb), `issue_number` | One row per drift check; the latest per stack is what the UI shows |
| `stack_resources` | `stack_id`, `run_id`, `run_mode`, `sha`, `observed_at`, `reported_at`, `changed_at`, `total`, `truncated`, `digest`, `resources` (jsonb) | One row per stack (primary key `stack_id`): the [resource list](/guide/concepts#resources) the stack's apply or drift job last reported from its state, each managed resource's address, type, module, provider and tainted and deposed flags, never an attribute value. `run_id` names that job's run and becomes `NULL` if the run is deleted. A list replaces the recorded one only when its `observed_at` is not older: the time a confirmed apply result first arrives, its `run_stacks.finished_at` when the same result arrives again, otherwise its run's `created_at`. `digest` is the SHA-256 of the list, and `changed_at` moves only when it differs. The last change of each resource is not stored: the server derives it from the `summary` of the stack's applied `run_stacks` rows, read through the partial index `run_stacks_applied_idx` |

### Queue and access {#queue-tables}

| Table | Key columns | Notes |
| --- | --- | --- |
| `events` | `id` (the delivery id), `kind`, `payload`, `received_at`, `claimed_by`, `claimed_at`, `attempts`, `run_after`, `done_at`, `last_error`, `trace_context` | Webhook deliveries; the delivery id as primary key deduplicates redeliveries |
| `jobs` | `id`, `kind`, `payload`, `dedupe_key` (unique), `run_after`, `claimed_by`, `claimed_at`, `attempts`, `done_at`, `last_error`, `created_at`, `trace_context` | Scheduled and internal work |
| `object_deletions` | `run_id`, `stack_key`, `enqueued_at`, `attempts`, `last_error` | Plan objects (`plan.txt` and `plan.json`) waiting to be removed from the [artifact bucket](/reference/server-configuration#artifact-bucket) after pruning plan text or removing a repository (migration 0012). No foreign key, so a row outlives the run it names; the prune job sweeps it and the [`stackorder_pending_object_deletions`](/reference/metrics) gauge counts it |
| `oidc_jtis` | `jti`, `expires_at` | Runner token ids already accepted, so a token is used once |
| `sessions` | `id`, `login`, `user_id`, `avatar_url`, `orgs`, `created_at`, `expires_at` | `id` is the SHA-256 of the session token |
| `api_keys` | `id`, `name`, `key_hash` (unique), `prefix`, `created_by`, `created_at`, `last_used_at`, `revoked_at`, `read_only`, `installation_id`, `expires_at` | `key_hash` is the SHA-256 of the key, `prefix` its first 10 characters; `read_only` (default false), `installation_id` (null = every installation) and `expires_at` (null = never) scope the key |
| `freezes` | `id`, `repo_id`, `reason`, `include_drift`, `created_by`, `created_at`, `expires_at`, `lifted_by`, `lifted_at` | One row per [freeze](/operations/freezes) set, kept once lifted; the freezes of a repository are deleted with its row. `repo_id` null is a server-wide freeze. A unique index on the scope of rows with `lifted_at` null keeps one unlifted freeze per repository and one server-wide; `reason` holds 1 to 500 characters, and a freeze lifted by its expiry has `lifted_by` `stackorder` |
| `audit` | `id`, `at`, `actor`, `action`, `target`, `details` (jsonb) | Unlocks, re-runs, manual applies, commands, reads of a stack's outputs (`outputs_read`, `outputs_refused`, with counts and never values) and other audited actions |

`trace_context` (added in migration 0015) holds the [W3C trace context](/reference/metrics#tracing) of the request or job that queued the row, as a JSON object, so the worker span continues that trace; it is `NULL` when tracing is off and on rows queued before the upgrade.

`golang-migrate` adds its own `schema_migrations` table.

```mermaid
erDiagram
  installations ||--o{ repos : covers
  repos ||--o{ graphs : "resolved at"
  repos ||--o{ stacks : holds
  repos ||--o{ runs : has
  graphs ||--o{ graph_stacks : lists
  stacks ||--o{ graph_stacks : "appears in"
  graphs ||--o{ graph_modules : lists
  modules ||--o{ graph_modules : "appears in"
  graphs ||--o{ edges : contains
  runs ||--o{ run_stacks : includes
  stacks ||--o{ run_stacks : "appears in"
  run_stacks ||--o{ checks : carries
  checks ||--o| check_waivers : "waived by"
  runs ||--o{ dispatches : "dispatched as"
  dispatches ||--o{ run_stacks : carries
  stacks ||--o| locks : "held on"
  runs ||--o{ locks : takes
  stacks ||--o{ drift : "checked in"
  stacks ||--o| stack_resources : "listed in"
  runs |o--o{ stack_resources : reported
  runs |o--o{ stacks : "located the state of"
  modules ||--o{ module_versions : releases
```

Edges point at stacks and modules by kind and key, so they are not drawn as foreign keys above.

## The queue {#queue}

`events` and `jobs` replace a message queue. Webhooks are written to `events` and acknowledged at once. Workers claim rows with `SELECT ... FOR UPDATE SKIP LOCKED`, and every handler is idempotent, so the work of a crashed instance is simply claimed again: a claim older than 10 minutes is released, and a handler runs at most 5 minutes. `attempts` and `run_after` drive retries after 1 min, 5 min, 30 min and 2 h; after 5 attempts a row is a dead letter. A job's `dedupe_key` stays taken until the job is pruned, so recurring jobs put a time slot in their key.

Rows are claimed oldest-due first with no ordering per installation, so several workers and replicas can process the events of one installation at once or out of receive order, and a failed event is retried after later ones have run. Handlers are idempotent, and the order-sensitive one, the installation `suspend` and `unsuspend`, resolves the ordering itself: it stamps `installations.suspend_observed_at` with the delivery's `received_at` and takes effect only when that time is no earlier than the last applied, as a single compare-and-set, so the suspension converges on the most recently observed delivery whatever order the workers ran. A `suspend` seen before the installation's `created` records the installation itself, so a later `created` with an earlier receive time does not revive it. The daily installation sync records each suspension with the database time it read before listing, so a delivery received after the listing still wins over it. The compare-and-set binds writers on the same version; a replica still on v0.5.0 during a [rolling upgrade](/operations/upgrades-and-backups#server) writes last-processed-wins, which the sync reconciles.

## Size {#size}

A 300-stack monorepo with 2,000 edges is well under a megabyte per graph. The resolve job sends a tree hash of the paths it scanned, so a re-run on the same tree is a cache hit and stores nothing new.

Plan text is cut at 256 KB by the CLI. With `STACKORDER_ARTIFACT_BUCKET` set, the full text goes to that bucket and Postgres keeps its first 8 KB; see [Artifact bucket](/reference/server-configuration#artifact-bucket).

## Retention {#retention}

An hourly `prune` job applies the retention settings:

| Data | Kept | Setting |
| --- | --- | --- |
| Plan text in `run_stacks` | 30 days after the row last changed; the summary stays. With an [artifact bucket](/reference/server-configuration#artifact-bucket), `plan_url` is cleared and the stack's `plan.txt` and `plan.json` objects are queued in `object_deletions` and deleted by the same prune job. A row an older server left with a `plan_url` after clearing only its plan text is reclaimed the same way (migration 0013 indexes those rows), so an upgrade or a mixed-version prune cannot strand its objects | `STACKORDER_PLAN_TEXT_RETENTION`, default `720h` |
| Webhook events | 7 days after they were received, once done or never claimed | `STACKORDER_EVENT_RETENTION`, default `168h` |
| Finished jobs | 7 days after they finished | `STACKORDER_EVENT_RETENTION` |
| Drift history | 90 days, always keeping the latest result of each stack and its latest result that names a drift issue | `STACKORDER_DRIFT_RETENTION`, default `2160h` |
| Accepted runner token ids | Until the token expires | |
| Sessions | Until they expire, 7 days after sign-in by default | `STACKORDER_SESSION_TTL`, default `168h` |
| Locks | Until released | |
| Resource list of a stack | Until a newer list replaces it, or the stack's repository is deleted; it outlives its run | |
| Runs, stack rows, summaries, checks, check waivers, graphs, API keys, freezes, audit log | Indefinitely | |

## Migrations {#migrations}

Migrations are `golang-migrate` SQL files, `NNNN_name.up.sql` and `NNNN_name.down.sql`, embedded in the binary. The server runs the up files at start-up under a Postgres advisory lock, so several instances starting together apply each migration once, and it refuses to start if a migration fails or the schema is at a version it does not embed. It never runs the down files itself; every migration has one, and an operator rolling back to an older release runs them explicitly with [`stackorder-server migrate --down`](/reference/server-configuration#migrate). See [Upgrades and backups](/operations/upgrades-and-backups).
