---
description: 'Prometheus metrics with the stackorder_ prefix for runs, stacks, dispatches, drift, locks and GitHub requests, plus OpenTelemetry tracing and structured logs.'
---

# Metrics and tracing

The server exposes Prometheus metrics at `GET /metrics` and exports OpenTelemetry traces when an OTLP endpoint is configured. Logs are structured JSON by default.

## Metric names {#names}

Every metric is defined in `internal/metrics` and carries the `stackorder_` prefix. Label values that could come from outside, such as event names or HTTP methods, are bounded: a value outside the known set is counted as `other` (`OTHER` for methods). The `installation` label on `stackorder_github_rate_limit_remaining` is the exception: it is recorded verbatim, so its cardinality is unbounded. The `repo` label is bounded by the repositories the server stores; see [The repository label](#repo).

### Runs and stacks {#runs}

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `stackorder_runs_created_total` | counter | `repo`, `trigger`, `mode` | Runs created, by trigger and mode; incremented once per run row, at every trigger: `pull_request` (a pull request's plan, and an `on_merge` apply after the merge), `comment` (a `plan` or `apply` comment), `rerequest` (a re-run from a check run or [`POST /v1/runs/{id}/rerun`](/reference/api#rerun)), `push` (a cross-repository plan of the stacks that depend on an upstream apply), `manual` (a manual apply) and `schedule` (a scheduled drift check) |
| `stackorder_runs_total` | counter | `repo`, `status`, `trigger`, `mode` | Each status a run enters, by trigger and mode; a run contributes to several series over its life, so this counts status transitions, not runs. Count runs with `stackorder_runs_created_total` |
| `stackorder_stack_finished_total` | counter | `repo`, `mode`, `status` | Stacks reaching a terminal status within a run: `applied`, `planned` for plan runs, `failed`, `blocked`, `noop`, `unconfirmed`, `unknown`, `skipped`, `cancelled` |
| `stackorder_stack_duration_seconds` | histogram | `repo`, `mode` | Duration of each stack's plan, apply or drift job, from the row's start and finish times or the CLI's reported `duration_ms`; buckets from 5 s to 2 h |
| `stackorder_dispatches_total` | counter | `repo`, `mode`, `result` | `workflow_dispatch` calls to `stackorder-run.yml`; `result` is `ok` or `error` |
| `stackorder_drifted_stacks` | gauge | `repo` | Stacks still on the default branch whose latest drift check found drift, per repository the server stores; an archived repository is exported at `0`, and a repository the server forgets stops being exported |
| `stackorder_drift_checks_skipped_total` | counter | `reason` | [Drift checks](/configuration/drift#applied) not dispatched, or drift results not recorded as drift, because Stackorder applied the stack or a freeze stops drift checks; `reason` is `locked` (the stack holds a lock), `applied` (an apply of the stack succeeded after the drift run was created) or `frozen` (a [freeze](/operations/freezes) with `include_drift` covers the repository when a stack's queued check runs; the repositories a scheduled pass skips under such a freeze are not counted) |
| `stackorder_freezes_active` | gauge | `scope` | Active [freezes](/operations/freezes): `scope` `repository` counts the repositories frozen on their own, `server` is `1` while a server-wide freeze holds |
| `stackorder_locks_held` | gauge | | Orchestration locks held; read with the [unfinished work](#unfinished) once a minute, and again by the instance that takes or releases a lock |
| `stackorder_pending_renders` | gauge | | Finished runs whose check runs, apply comment and sticky comment on GitHub wait to be written again with their final status, because the update after the run's last change failed or never ran; the [reconcile job](/operations/troubleshooting#lost-webhooks) retries them every minute, and runs of suspended installations are not counted |
| `stackorder_stacks_removed_with_resources` | gauge | | Stacks [removed](/guide/concepts#removing-a-stack) from the default branch whose last recorded resource list was not empty and whose removal nobody has acknowledged |
| `stackorder_pending_object_deletions` | gauge | | Plan objects waiting to be removed from the [artifact bucket](/reference/server-configuration#artifact-bucket) after the last prune; stays above zero when the server's role lacks `s3:DeleteObject` |
| `stackorder_commands_total` | counter | `verb`, `accepted` | Pull request comment commands; `verb` is `plan`, `apply`, `break-glass`, `waive`, `cancel`, `unlock`, `help` or `other`, `accepted` is `true` or `false` |
| `stackorder_break_glass_applies_total` | counter | `repo` | Applies started with [`stackorder break-glass`](/configuration/environments-and-authorization#break-glass) past apply gate failures, by repository (`owner/name`); a series appears with a repository's first one |

`stackorder_drifted_stacks`, `stackorder_pending_object_deletions`, `stackorder_pending_renders`, `stackorder_stacks_removed_with_resources` and `stackorder_freezes_active` are read from the database by the instance that records a drift result, sets or lifts a freeze, records a default-branch graph that removes or restores a stack, records a repository's archival, unarchival, rename, transfer to a new name, deletion or removal from its installation or an installation's deletion, runs the daily installation sync, acknowledges a stack's removal, last ran the prune job, or last ran the reconcile job. An instance that has not done so since it started reports `0`, and, with [the repository label](#repo) on, no `stackorder_drifted_stacks` series at all, so aggregate them with `max()` across instances, and `stackorder_drifted_stacks` with `max by (repo)`. An instance keeps the value it last read until it does so again, and the reconcile job runs on any instance, so after one instance lifts a freeze, `max()` of `stackorder_freezes_active` can still count it until every instance that read it has run the reconcile job again; [`GET /v1/freezes`](/reference/api#list-freezes) is authoritative.

### Unfinished work {#unfinished}

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `stackorder_runs_open` | gauge | `mode`, `status` | Runs that have not finished: `status` is `pending`, `planning` or `applying` for every `mode`, and also `planned` for `apply`, which the server treats as an apply still in progress |
| `stackorder_run_oldest_open_seconds` | gauge | `mode`, `status` | Age of the oldest such run, from its creation; `0` when there is none |
| `stackorder_stacks_in_flight` | gauge | `mode`, `status` | Run stacks `planning` or `applying` whose run still takes their results: a run `pending`, `planning` or `applying`, or an apply run of any other status but `superseded`, so a stack still applying in a cancelled apply counts |
| `stackorder_stack_oldest_in_flight_seconds` | gauge | `mode`, `status` | Age of the oldest such run stack, from when it started planning or applying, or from its last change when no start was recorded; `0` when there is none |
| `stackorder_dispatches_open` | gauge | `mode` | Dispatches of `stackorder-run.yml` whose workflow run the server has not seen complete, those not yet bound to a workflow run included |
| `stackorder_dispatch_oldest_open_seconds` | gauge | `mode` | Age of the oldest open dispatch, from its creation; `0` when there is none |
| `stackorder_lock_oldest_held_seconds` | gauge | | Age of the oldest [orchestration lock](/guide/concepts#locks), from when it was taken, whether its pull request is open or closed; `0` when none is held |

A counter shows that work started, and `stackorder_stack_duration_seconds` is observed only when a stack finishes, so neither shows work that never finishes. These gauges do. Every instance reads them, with `stackorder_locks_held`, in one query once a minute on its worker pool's maintenance tick, the first when the pool starts, and measures every age against the database clock, so all instances report the same values and `max()` across instances is correct whichever instance last handled a lock. Each read sets every `mode` and `status` listed above, at `0` when it finds none, so a series drops to `0` when its work finishes rather than going stale; the label values are fixed, so the series count does not grow. An instance whose read fails logs `read unfinished work failed` and keeps the values it last read.

A plan or drift run that finished planning is `planned` and is not counted: it waits for `stackorder apply` or a merge by design. A superseded run is not counted either, nor are its stacks, since the server refuses their results. Some unfinished work also waits by design, so set thresholds per `mode` and `status`: an apply dispatch stays open while its workflow run waits for an environment's reviewers, and a lock of a `before_merge` apply stays held from the apply until its pull request merges. The server never times out a dispatch bound to a workflow run, so a workflow run queued with no runner to take it, waiting for reviewers, or with a job that hangs keeps its dispatch open, its run `applying` and its locks held until someone acts; see [Runner died mid-apply](/operations/troubleshooting#force-state). Its stacks become `applying` only once their job starts or waits for reviewers, so the stacks of a job still queued stay `pending` or `planned` and are not in `stackorder_stacks_in_flight`; `stackorder_dispatch_oldest_open_seconds` counts that apply as well.

### The repository label {#repo}

`repo` is the repository's full name as the server stores it, `owner/name` as GitHub spells it, such as `acme/infra-network`, the same value as on `stackorder_break_glass_applies_total`. The server takes it from its own repository row, never from a webhook or a runner, so a repository the App is not installed on never appears. A renamed repository starts new series under its new name. When an instance reads `stackorder_drifted_stacks` again (see above), it stops exporting every series of a repository the server no longer stores under that name, renamed, deleted, removed from its installation or uninstalled, so the series stay bounded by the stored repositories; a counter it stopped exporting starts again from `0` if the repository is recorded again. There is no stack label: stack keys are far more numerous and belong in the run history.

Each repository adds, per instance, the 69 series of its [closed label sets](#zero), one `stackorder_drifted_stacks` series, the other `stackorder_runs_total` statuses as runs enter them, and 14 series of `stackorder_stack_duration_seconds` per `mode` it runs (the 11 bucket bounds, `+Inf`, `_sum` and `_count`): about 150 series for a repository that plans, applies and checks drift. A server installed on many hundreds of repositories may prefer to turn the label off with [`STACKORDER_METRICS_REPO_LABEL=false`](/reference/server-configuration#variables) (with the Terraform module, through `extra_environment`). The label is then recorded as the empty string, which Prometheus stores as no label at all, so the series count is the same as without a repository label, the closed label sets are exported at `0` from start-up once, and `stackorder_drifted_stacks` is the sum over every repository.

Aggregating queries such as `sum(...)`, `sum by (mode) (...)` or `histogram_quantile(0.95, sum by (le) (...))` return what they returned before the label. Queries and recording rules that select series without aggregating them see one series per repository and need `sum without (repo) (...)`. Break results down with `by (repo)`:

```promql
sum by (repo) (increase(stackorder_stack_finished_total{mode="apply",status="failed"}[1h]))
histogram_quantile(0.95, sum by (repo, le) (rate(stackorder_stack_duration_seconds_bucket{mode="plan"}[1h])))
```

### Artifact store {#artifacts}

These appear only when `STACKORDER_ARTIFACT_BUCKET` is set, and then from start-up, at `0` for every `operation` and `result`; see [Server configuration](/reference/server-configuration#artifact-bucket).

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `stackorder_artifact_operations_total` | counter | `operation`, `result` | Reads and writes against the artifact store; `operation` is `write` or `read`, `result` is `ok` or `error` |

The server writes a stack's full plan text and plan JSON to the bucket and reads the plan text back to serve `GET /v1/runs/{id}/stacks/{key}/plan`. A failed write (`operation="write",result="error"`) marks any bucket `Put` that failed, of the plan text or the plan JSON, which a broken bucket policy or credentials cause silently; only a failed plan-text write makes the server fall back to keeping the truncated plan text in Postgres, while a failed plan-JSON write still serves the full plan text from the bucket. A read of an object that is gone counts as `ok`, as the store answered. Compute an error rate with `sum by (operation) (rate(stackorder_artifact_operations_total{result="error"}[5m])) / sum by (operation) (rate(stackorder_artifact_operations_total[5m]))`; aggregating the `result` label away on both sides keeps the division from matching the error series against itself.

### Webhooks and the queue {#queue}

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `stackorder_webhook_received_total` | counter | `event` | Deliveries whose signature verified, by event |
| `stackorder_webhook_duplicates_total` | counter | | Deliveries whose id was already queued |
| `stackorder_webhook_lag_seconds` | histogram | | Time from receiving a webhook to a worker first starting on it; buckets from 10 ms to 10 min |
| `stackorder_events_processed_total` | counter | `kind`, `result` | Queued webhook events processed; `result` is `ok`, `error` (retried), `dead` or `ignored` (no handler) |
| `stackorder_events_dead_total` | counter | `kind` | Events given up after their last attempt |
| `stackorder_jobs_processed_total` | counter | `kind`, `result` | Queued jobs processed, by job kind, with the same results |
| `stackorder_queue_depth` | gauge | `queue` | Due rows no worker has claimed yet, for `events` and `jobs`; refreshed once a minute |
| `stackorder_scheduler_leader` | gauge | | `1` while this instance holds the scheduler's advisory lock |

A failed event or job is retried after 1 min, 5 min, 30 min and 2 h, and becomes a dead letter after 5 attempts. Job kinds are `dispatch_wave`, `drift_stack`, `schedule_drift`, `close_drift_issue`, `cross_repo_plan`, `reconcile`, `prune`, `stale_locks`, `sync_installations` and `overtaken_plans`.

### GitHub API {#github}

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `stackorder_github_requests_total` | counter | `route`, `status` | GitHub API request attempts; `route` is `METHOD /template`, such as `POST /repos/{owner}/{repo}/check-runs`, and `status` is the HTTP status, `0` when no response arrived |
| `stackorder_github_request_duration_seconds` | histogram | `route` | Latency of each attempt; buckets from 50 ms to 30 s |
| `stackorder_github_rate_limit_remaining` | gauge | `installation` | `X-RateLimit-Remaining` of the last GitHub API response drawn from that budget; `installation` is the installation id, or `app` for the App JWT. Absent until the first response, and so never zero on a freshly started server. Requests made with a user access token (the sign-in flow) are not tracked |

### HTTP and build {#http}

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `stackorder_http_requests_total` | counter | `route`, `method`, `status` | Requests served; `route` is the route pattern, such as `POST /v1/runs/{id}/graph`, or `/` for the UI |
| `stackorder_http_request_duration_seconds` | histogram | `route`, `method` | Request latency, with the Prometheus default buckets |
| `stackorder_build_info` | gauge | `version`, `commit` | Always `1`; the labels carry the build |

The Go runtime and process collectors of `prometheus/client_golang` are registered too, as `go_*` and `process_*`.

### Series exported at zero {#zero}

Counters whose label values form a closed set are exported at `0` from start-up, so the first failure on a freshly started instance is a step from `0` to `1` that `increase()` and `rate()` see once Prometheus has scraped the series at `0`. A failure before the instance's first scrape is still missed, because the first sample is already `1`:

- `stackorder_dispatches_total` for each `mode` (`plan`, `apply`, `drift`) and `result`.
- `stackorder_stack_finished_total` for each `mode` and each terminal stack status listed [above](#runs).
- `stackorder_runs_created_total` for each `trigger` and `mode`, and `stackorder_runs_total` with `status="failed"` for each `trigger` and `mode`.
- `stackorder_commands_total` for each `verb` and `accepted`.
- `stackorder_events_processed_total` with `result` `ok`, `error` and `dead`, and `stackorder_events_dead_total`, for each event kind the server has a handler for, and `stackorder_events_processed_total{kind="other",result="ignored"}`.
- `stackorder_jobs_processed_total` with `result` `ok`, `error` and `dead` for each [job kind](#queue).
- `stackorder_artifact_operations_total` for each `operation` and `result`, when the [artifact bucket](#artifacts) is set.

The dispatch, stack-finished, run-created and failed-run counters above are exported for each `repo`: at start-up for every repository the server stores, and for a repository added later when it is first recorded, so the first failure of a repository the App was just installed on can still be missed until the next start. With [the repository label](#repo) off they are exported once, with an empty `repo`, from start-up.

The [unfinished-work gauges](#unfinished) are not counters and are not exported at start-up: each `mode` and `status` appears, at its value or at `0`, with the instance's first read of them, as soon as its worker pool starts.

Every other labelled series, including the other `stackorder_runs_total` statuses, `stackorder_webhook_received_total`, `stackorder_drift_checks_skipped_total`, the GitHub API and HTTP metrics, `github_rate_limit_remaining` and the histograms, appears only once a value has been observed for its label set, as their label values come from outside the server or are not a closed set.

## Scraping {#scraping}

```yaml
scrape_configs:
  - job_name: stackorder
    scheme: https
    metrics_path: /metrics
    static_configs:
      - targets: ["stackorder.example.com"]
```

With more than one instance, scrape each instance directly rather than through the load balancer, so every instance's counters are collected. `GET /metrics` is open unless `STACKORDER_METRICS_TOKEN` is set, in which case the scrape needs `Authorization: Bearer <token>`; see [Security hardening](/operations/security-hardening#metrics) for the Prometheus configuration.

## Alerts worth having {#alerts}

```yaml
groups:
  - name: stackorder
    rules:
      - alert: StackorderStacksDrifted
        expr: max by (repo) (stackorder_drifted_stacks) > 0
        for: 1h
      - alert: StackorderWebhookLag
        expr: histogram_quantile(0.95, sum by (le) (rate(stackorder_webhook_lag_seconds_bucket[10m]))) > 60
        for: 10m
      - alert: StackorderGitHubRateLimitLow
        expr: min by (installation) (stackorder_github_rate_limit_remaining{installation!=""}) < 500
        for: 5m
      - alert: StackorderQueueBacklog
        expr: max by (queue) (stackorder_queue_depth) > 100
        for: 15m
      - alert: StackorderDeadLetters
        expr: sum(increase(stackorder_events_dead_total[1h])) > 0
      - alert: StackorderDispatchErrors
        expr: sum by (repo) (increase(stackorder_dispatches_total{result="error"}[15m])) > 0
      - alert: StackorderApplyFailures
        expr: sum by (repo) (increase(stackorder_stack_finished_total{mode="apply",status="failed"}[1h])) > 0
      - alert: StackorderArtifactWriteErrors
        expr: sum(increase(stackorder_artifact_operations_total{operation="write",result="error"}[15m])) > 0
      - alert: StackorderNoSchedulerLeader
        expr: max(stackorder_scheduler_leader) < 1
        for: 10m
      - alert: StackorderPendingRenders
        expr: max(stackorder_pending_renders) > 0
        for: 15m
      - alert: StackorderApplyStuck
        expr: max(stackorder_stack_oldest_in_flight_seconds{mode="apply",status="applying"}) > 4 * 3600
        for: 10m
      - alert: StackorderApplyDispatchOpen
        expr: max(stackorder_dispatch_oldest_open_seconds{mode="apply"}) > 4 * 3600
        for: 10m
      - alert: StackorderLockHeldLong
        expr: max(stackorder_lock_oldest_held_seconds) > 3 * 86400
```

`StackorderApplyStuck` fires when a stack has been `applying` for longer than any apply should take, four hours here, and `StackorderApplyDispatchOpen` when an apply wave's workflow run has not completed in that time, which also covers a workflow run queued with no runner to take it, whose stacks never start `applying`; raise both above your slowest apply and the time your environments' reviewers take to approve. `StackorderLockHeldLong` fires on a lock held for three days, whether its pull request is open, closed or its apply never finished; a `before_merge` pull request that stays open for days after its apply holds its locks that long by design. See [Runner died mid-apply](/operations/troubleshooting#force-state) and [Locks after a closed PR](/operations/troubleshooting#locks-after-close).

`StackorderStacksDrifted`, `StackorderDispatchErrors` and `StackorderApplyFailures` fire once per repository and carry its `repo` label, so an alert can name `acme/infra-network` and be routed to the team that owns it. The `increase()` rules fire on the first dead letter, failed dispatch or failed plan-object write of an instance, including soon after a restart or deploy, because those series are [exported at `0`](#zero) from start-up. The rule needs a sample from before the failure in its window, so a failure before Prometheus first scrapes the new instance is missed. A replica of v0.6.0 or earlier still running during a rolling upgrade creates them on first use and misses its first failure of each kind.

`StackorderGitHubRateLimitLow` matches `installation!=""` so that a v0.5.0 replica still running during a rolling upgrade, which exports the gauge unlabelled and at `0` while idle, does not group under an empty `installation` and trip the alert; once every replica is on v0.6.0 or later the matcher is a no-op.

Also alert on `/readyz`: it fails when the database is unreachable.

The metrics have no stack label: `stackorder_drifted_stacks` and `stackorder_stack_finished_total` say which repository has a stack that drifted or failed, not which stack. To be told which, add a job to `stackorder-run.yml` that reads the outputs of `run.yml` and posts them where your team looks; see [Routing results](/configuration/workflows#results).

## Tracing {#tracing}

Tracing uses OpenTelemetry with the OTLP HTTP exporter. It is enabled only when `OTEL_EXPORTER_OTLP_ENDPOINT` is set, to the collector's base URL; spans are sent to `<endpoint>/v1/traces`. The exporter's other standard `OTEL_EXPORTER_OTLP_*` variables, such as headers, still apply.

```sh
OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318
```

| Span | Name | Attributes |
| --- | --- | --- |
| HTTP request | The route pattern, such as `POST /v1/runs/{id}/graph` | `http.route`; `stackorder.run_id` on routes under `/v1/runs/{id}` |
| Webhook event | `event <name>`, such as `event pull_request` | `stackorder.event`, `stackorder.delivery` |
| Job | `job <kind>`, such as `job dispatch_wave` | `stackorder.job`, `stackorder.job_id`, and `stackorder.run_id` when the job belongs to a run |

The resource's `service.name` is `stackorder-server`, with the build version as `service.version`. W3C trace context and baggage are propagated from incoming requests. `/healthz`, `/readyz` and `/metrics` are not traced.

A webhook delivery and the worker that later handles it, and a job and the worker that runs it, are one trace: the trace context of the request or job that queued a row is stored with it and continued when the row is claimed, so the worker span is a child of the span that queued the work and shares its trace id. A retry is a new child span under the same trace, and a span that starts long after its parent ended shows the queue delay. Rows queued before v0.6.0, and rows queued while tracing is off, carry no context, and their worker spans are roots as before.

## Logs {#logs}

The server logs with `log/slog` to standard error: JSON by default, text with `STACKORDER_LOG_FORMAT=text`. `STACKORDER_LOG_LEVEL` sets the level, `info` by default. Every request is logged once, as `http request`, with its `request_id` (also returned in `X-Request-Id`), route, status, duration and the kind of caller (`oidc`, `apikey`, `session` or `none`).

When tracing is on, every log record written inside a span, the access log and the event and job handlers included, also carries `trace_id` and `span_id`, so a log line can be matched to its trace and, through the stored trace context, to the request or job that queued the work. Records written outside any span, such as start-up and shutdown lines, carry neither.
