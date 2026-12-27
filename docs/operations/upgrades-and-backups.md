---
description: 'How the Stackorder server image, CLI and actions are versioned and upgraded, how to back up and restore Postgres, its only state, and how to rotate secrets.'
---

# Upgrades and backups

Three things carry versions: the server image, the CLI, and the actions. Postgres is the only state to back up.

## What is versioned {#versions}

| Component | Where | Versions |
| --- | --- | --- |
| Server | `ghcr.io/stackorder/stackorder` | `X.Y.Z` and `latest`, from tags `vX.Y.Z` on `stackorder/stackorder` |
| CLI | Release assets on `stackorder/stackorder` | `stackorder_X.Y.Z_<os>_<arch>.tar.gz` with a SHA-256 checksum file |
| Actions and reusable workflows | `stackorder/actions` | `v1` and `v1.x.y`; the `v1` tag moves independently of server releases |

Workflows reference the reusable workflows at `@v1`. The `stackorder-version` input pins the CLI release that `setup` installs; it defaults to `latest`.

The API between the CLI and the server is `v1`. Fields are only ever added and both sides ignore fields they do not know, so the server and the CLI can be upgraded independently within `v1`.

## Upgrading the server {#server}

1. Read the release notes for the new version.
2. Take a database snapshot if the release includes migrations.
3. Deploy the new image tag.
4. The new instance runs pending migrations at start-up, under a migration lock, so only one instance applies them. While it waits for the lock and migrates, `/healthz` answers `200` and `/readyz` answers `503` naming the stage, such as `migrating to version N`, and the log shows each migration as it starts.
5. The previous instance keeps serving until the new one passes `/readyz`.

Health checks must not restart an instance that is still migrating: a migration killed part way leaves the schema `dirty` (see below). Liveness checks on `/healthz` pass throughout, but a platform that replaces an instance that stays unready, such as ECS after its health check grace period, can still cut a long migration short. When the release notes warn of a migration whose cost grows with the size of a table, raise that limit or run `migrate` first.

On AWS with the Terraform module, this is a change of the image tag and an apply. See [Deploy on AWS](./deploy-aws#upgrades).

To apply the migrations as a separate step before the server rolls — so a schema change lands under your control, not as a side effect of the first new instance starting — run the new image's `migrate` command against the same database first:

```sh
docker run --rm -e DATABASE_URL="$DATABASE_URL" \
  ghcr.io/stackorder/stackorder:X.Y.Z migrate
```

It takes the same migration lock as start-up, so it is safe while the old instances keep serving, and `stackorder-server migrate --status` reports whether a database is already at the image's version (exit `0`), has migrations pending (exit `2`) or is `dirty` or ahead of the image's version (exit `1`). This is optional; without it the new instance migrates at start-up as before. See [Migrating](/reference/server-configuration#migrate).

If a migration fails — whether at start-up or from `migrate` — it leaves the schema marked `dirty`, and every later start and `migrate` refuses the database until the flag is cleared, so the backup from step 2 is what you roll back to. Each migration runs in one transaction, so a failed one rolls back and leaves the schema at the previous version. To clear the flag after checking or repairing the schema, use `stackorder-server migrate --force N` with the version the schema is at; see [Recover from a dirty migration](/operations/troubleshooting#dirty-migration) for the full procedure.

In-flight runs survive an upgrade. Work is queued in Postgres and every handler is idempotent: on `SIGTERM` an instance hands unstarted work back to the queue and gives running handlers 30 s, and anything a killed instance had claimed is claimed again after 10 minutes. The per-minute reconciliation catches any wave that finished during the switch. GitHub does not retry a failed webhook delivery by itself; redeliver it from the App's delivery log if needed.

Upgrading from v0.5.0 crosses a window where old and new replicas share the database. A v0.5.0 replica clears a stack's `removed_at` on every plan save; a v0.6.0 replica clears it only when a merge moves the default-branch graph. So while a v0.5.0 replica is still serving, an open pull request it replans can revive a stack that a merged pull request already deleted from the default branch, and because that stack is no longer on the default branch no later merge re-marks it — it stays in the stack lists and the overview count until its directory returns to the default branch. Complete the rollout promptly to keep the window short; the effect is cosmetic (a deleted stack counted as live) and touches no run or state.

The server applies an installation's `suspend` and `unsuspend` webhooks in receive order (see the [data model](/reference/data-model#queue)). This guarantee holds once every replica runs v0.6.0 or later. While a v0.5.0 replica and a new one run together during the rollover, a `suspend` or `unsuspend` the old replica processes still takes effect in the order it is processed, as v0.5.0 always did, not by receive time; the daily installation sync and the finished upgrade settle it, so no action is required. To avoid even that transient, drain the old replicas before the new ones serve.

[API key scopes](/reference/api#api-key-scopes) are enforced only by a replica on v0.6.0 or later. Migration `0016_api_key_scopes` stores a scoped or expiring key in the same table, and under the same SHA-256 hash, that v0.5.0 accepts, and a v0.5.0 replica reads neither the scope columns nor the expiry: it authenticates every unrevoked key as a full, installation-wide, never-expiring administrator. So during the rolling upgrade a read-only, installation-scoped or expired key minted by a new replica is honoured as an unrestricted administrator, including past its expiry, by any v0.5.0 replica still serving. Existing keys are unaffected — they are unscoped administrators already — so mint and hand out scoped or expiring keys only once every replica runs v0.6.0 or later. Before rolling back to a version without scope enforcement, revoke every scoped or expiring key you issued, because that version ignores all three restrictions (see [Rolling back](#rollback)).

A stack whose key is longer than 707 bytes, or 238 characters for its drift issue, also crosses a window when you upgrade from v0.7.0 or earlier. A newer replica stores such a stack's plan text under a cut object key and titles its drift issue with the start of the key and a hash, and a v0.7.0 replica, still serving or rolled back to, knows neither. It serves no full plan text for such a stack, or the text of an earlier result of the same run still under the uncut key in place of the newer one. Its prune can delete only the uncut object keys and forget the queued deletion, leaving the cut objects in the bucket until a lifecycle rule expires them or you delete them. And it neither updates nor closes a drift issue with a cut title, which stays open until a newer replica's next clean check of the stack closes it, or, for a stack removed meanwhile, until you close it. Shorter keys are unaffected. Complete the rollout promptly, or drain the old replicas first.

The [apply gate's plan job check](/guide/how-it-works#apply-gate) crosses a window too when you upgrade from v0.7.0 or earlier. A replica of the older release records no workflow run attempt with a plan it accepts and ignores a plan job that fails after reporting, so a plan reported to it during the rollout is checked, like one reported before the upgrade, only against its artifact, not its job: a job that uploaded the artifact and then failed a later step leaves a plan the gate accepts. Drain the old replicas before the new ones serve, or comment `stackorder plan` on the pull requests planned during the rollout before applying them.

An `on_merge` merge also crosses a window when you upgrade from v0.7.0 or earlier. A newer replica keeps the default-branch graph from before each merge for retries of the merge event. A replica of the older release that picks up such a retry, for instance after the newer one hit a rate-limited team check, does not read the kept graph. It reads the current default graph, which the first attempt may already have replaced with the pull request's own graph, and can miss a change the default branch made after the plan. Drain the old replicas before the new ones serve, or check the applies of merges retried during the rollout.

A pull request plan that fails before it plans all of its stacks crosses a window too when you upgrade from v0.7.0 or earlier: one refused because the commit affects more than 256 stacks, or a server plan whose later chunk GitHub refused. A newer replica keeps the stacks such a run never planned outstanding, so `stackorder/plan` fails and an apply of the whole pull request is refused until another plan covers them. A replica of the older release, still serving or rolled back to, ignores them, so after a plan of only some of them it can pass `stackorder/plan` and apply the planned stacks alone, by comment or on merge. Complete the rollout promptly, or drain the old replicas first. After a rollback, a bare `stackorder plan` on such a pull request plans only the stacks the older release shows, so plan the rest by name before you apply it: the failed run's page in the UI lists every stack it never planned, and each `stackorder plan <key>…` comment should name at most 200 of them, since the older release sends one dispatch per comment and GitHub limits its matrix and inputs; with long stack keys, name fewer when GitHub refuses a comment's dispatch. Apply only once every listed stack has a finished, successful plan of the head commit.

[Stopping an apply](/guide/how-it-works#waves) when its pull request is closed without merging crosses a window too when you upgrade from v0.7.0 or earlier. A replica of the older release does not know the run warning that marks an apply stopped, so while one still serves, it can dispatch a stopped apply's next wave, or resend a dispatch of it GitHub had not accepted, and apply stacks of the closed pull request, as v0.7.0 always did. Drain the old replicas before the new ones serve.

[Freezes](/operations/freezes) cross a window too when you upgrade from v0.8.0 or earlier. A replica of the older release does not read the `freezes` table, so while one still serves it can start an apply a freeze refuses, dispatch a wave a freeze holds back, approve a pending deployment and schedule drift checks. Do not rely on a freeze until every replica runs the new release.

[Plan variants](/reference/github-app#plan-variants) cross a window too when you upgrade from v0.8.0 or earlier. A replica of the older release reads the options of `stackorder plan --replace` and `--refresh-only` as stack keys and refuses the comment, and records the result of a requested replacement or refresh-only plan as an ordinary plan, so its checks and the sticky comment do not label it. Comment neither option until every replica runs the new release.

During a rolling deploy already-running old replicas keep serving and draining normally, but a replica of the previous version cannot start once the new one has migrated the database: its start-up migration refuses a schema newer than it knows. So do not count on restarting or rescheduling an old replica after the migration has run without first rolling the schema back or restoring the snapshot.

To go back to a previous release, see [Rolling back](#rollback).

## Rolling back {#rollback}

The server only migrates up: an older image refuses to start when the schema is at a version it does not embed. So before you redeploy a previous image, revert the schema to that release's version with the **newer** image's `migrate --down` — it embeds the down migrations the older one does not:

1. Read the table below for the schema version of the release you are going back to, and what reverting to it drops.
2. If the rollback reverts migration 0016 — any target below schema 16 — revoke every read-only, installation-scoped or expiring API key **first**. Reverting 0016 drops the scope columns, so the older schema and release honour every surviving key as a full, never-expiring administrator (see the version 15 row below). List the keys and their scopes with `stackorder-server api-key list` and revoke each restricted one with `stackorder-server api-key revoke <id>`.
3. Take a database snapshot if the downgrade drops data you want to keep.
4. Wait until no apply that its pull request's close [stopped](/guide/how-it-works#waves) is still running. Such a run is `pending`, `planned` or `applying` and carries the warning "Pull request #N was closed without merging during this apply"; list each repository's unfinished apply runs in the UI or with [`GET /v1/repos/{owner}/{repo}/runs`](/reference/api#repo-runs)`?mode=apply&status=applying`, and the same for `planned` and `pending`. A release that does not stop applies ignores the warning, so once it takes over it would dispatch such a run's next wave, or resend a dispatch of it GitHub had not accepted, and apply stacks of the closed pull request. A stopped run ends once its dispatched stacks finish.
5. Stop every instance of the newer release, or scale it to zero. A newer instance left running fails once the columns and tables it uses are gone, and keeps writing data the older schema has no place for. Then check again for unfinished stopped applies, since a pull request closed between the two steps can have stopped one. With no server running, the UI and the API are down, so query the database:

   ```sql
   SELECT p.full_name, r.pr_number, r.id, r.status
   FROM runs r JOIN repos p ON p.id = r.repo_id
   WHERE r.mode = 'apply' AND r.status IN ('pending', 'planned', 'applying')
     AND EXISTS (SELECT 1 FROM jsonb_array_elements_text(r.warnings) w
                 WHERE w LIKE 'Pull request #% was closed without merging during this apply%');
   ```

   If it returns a row, start the newer release again, wait for that run to finish, and repeat from step 4.
6. Preview the plan, then apply it, with the image you are rolling back **from**:

   ```sh
   docker run --rm -e DATABASE_URL="$DATABASE_URL" \
     ghcr.io/stackorder/stackorder:X.Y.Z migrate --down --to N
   docker run --rm -e DATABASE_URL="$DATABASE_URL" \
     ghcr.io/stackorder/stackorder:X.Y.Z migrate --down --to N --yes
   ```

   Without `--yes` it lists the migrations it would revert and the data each loses and changes nothing; `--yes` reverts. It takes the same [migration lock](/reference/server-configuration#migrate) as start-up, so it is safe beside a starting server, but not beside a running one — stop them in step 5.
7. Deploy the previous image. It starts because the schema is now at or below the version it embeds, and does not migrate.

A downgrade is purely additive to undo only when every migration it reverts is additive; where it drops data, that data is gone unless you restored a snapshot. Reverting below the oldest release's version is a teardown, not a rollback, and `migrate --down` refuses `--to 0`.

| Release | Schema version |
| --- | --- |
| v0.1.0, v0.2.0 | 6 |
| v0.3.0 | 7 |
| v0.4.0 | 8 |
| v0.5.0 | 9 |
| v0.6.0 | 16 |
| v0.7.0 | 17 |
| v0.8.0 | 22 |
| v0.9.0 | 29 |
| This release | 31 |

Reverting down from version 31 drops, one version at a time:

| To version | Reverting drops |
| --- | --- |
| 30 | Every [check waiver](/configuration/workflows#waive) (`check_waivers`): who waived which failed verdict of a named check, why, and the verdict's summary then. The older release refuses an apply past a failed check whatever was waived, and its run page and API show the verdicts without their waivers; their `waive_check` [audit](/reference/api#audit) entries stay. The older release and CLI also reject the unknown `apply.check_owners` key, so first remove it from the default branch's `stackorder.yaml`, which stops new waivers; if you also downgrade the CLI, a pull request whose `stackorder.yaml` still has the key fails its resolve job until the key is removed from its branch. An older CLI also refuses the commit of an apply already running, since every later wave and every re-sent job reads the run's commit, and removing the key from a branch does not change that commit, so let every apply of a commit that sets `apply.check_owners` finish before downgrading the CLI. Reverting does not touch GitHub either: a check run that shows a waiver stays `neutral`, so a branch protection rule that requires it still accepts it while the older release refuses the apply. So, after removing the key, comment `stackorder plan` on each open pull request that `SELECT DISTINCT repos.full_name, runs.pr_number FROM check_waivers w JOIN runs ON runs.id = w.run_id JOIN repos ON repos.id = runs.repo_id WHERE runs.status <> 'superseded' AND runs.pr_number > 0` lists, and let its plan report the checks again, before reverting. |
| 29 | Nothing: the `runs_open_idx` and `run_stacks_in_flight_idx` indexes that the [unfinished-work gauges](/reference/metrics#unfinished) read; the older release does not read them, and the next upgrade re-creates them. |
| 28 | Which plans, drift checks and applies failed on a [held state lock](/operations/troubleshooting#state-lock-held), with the lock's details and the run that probably holds it (`run_stacks.state_lock`); the checks, the sticky comment and the run page of the older release show such a failure like any other. The state locks themselves are in the state backend and are not touched. |
| 27 | Which plans were requested with [`stackorder plan --replace` or `--refresh-only`](/reference/github-app#plan-variants), and who requested them (`run_stacks.variant`); the checks, the sticky comment, the run page and the API of the older release show such a plan, and the apply copied from it, like any other. A saved plan keeps what it was made with, so an apply of a requested replacement already planned still replaces, and one of a refresh-only plan still changes nothing but state. The older release also reads the options of `stackorder plan` as stack keys and refuses them, and records the result of a variant plan still in flight as an ordinary plan, so let the plans and applies of variants finish first: `SELECT count(*) FROM run_stacks p JOIN runs r ON r.id = p.run_id WHERE p.variant IS NOT NULL AND (p.status IN ('pending', 'planning', 'applying') OR p.status = 'planned' AND r.status <> 'superseded' AND NOT EXISTS (SELECT 1 FROM run_stacks a WHERE a.source_run_id = p.run_id AND a.stack_id = p.stack_id AND a.status IN ('applied', 'noop')))` counts the plans of variants still running or not yet applied and the applies of them still running; a planned row of a closed pull request stays in the count, since nobody will apply it, so check the pull requests of the rows left. |
| 26 | Which plans skipped refreshing state (`run_stacks.no_refresh`); the checks, the sticky comment and the run page of the older release show such a plan like any other. The older release and CLI also reject the unknown [`refresh`](/configuration/stackorder-yaml#refresh) key, so the older server keeps the previous configuration and an older CLI fails every resolve job: remove `refresh` from `stackorder.yaml` and every `.stackorder.yaml` of the default branch first, instance overrides included, and remove it from each pull request that sets it: merging the default branch into a pull request is enough only when that removes every occurrence, and not when the pull request added the key itself. An older CLI also refuses the commit of an apply already running, since every later wave and every re-sent job reads the run's commit, so let every apply of a commit that sets `refresh` finish before downgrading the CLI; one that cannot finish is reconciled as in [Runner died mid-apply](/operations/troubleshooting#force-state) and planned again from a commit without the key. |
| 25 | Which applies went past the apply gate with [`stackorder break-glass`](/configuration/environments-and-authorization#break-glass), with their reasons and the gate failures they overrode (`runs.break_glass`); the run page and the API no longer show them, but their `break_glass_apply` [audit](/reference/api#audit) entries stay. The older release's deployment protection rule checks the approvals of every comment-triggered apply, so it rejects the jobs of a break-glass apply still in flight, and it renders a break-glass apply's comment without the announcement. The older release and CLI also reject the unknown `apply.break_glass` key; otherwise the older server keeps the previous configuration and an older CLI fails every resolve job. So first remove `apply.break_glass` from the default branch's `stackorder.yaml`, which stops new break-glass requests, then let every break-glass apply finish and its comment post (its `runs.render_due_at` is empty) before stopping the newer server. If you also downgrade the CLI, a pull request whose `stackorder.yaml` still has the key fails its resolve job until the key is removed from its branch, for instance by merging the default branch into it. |
| 24 | Every [freeze](/operations/freezes), active or lifted (`freezes`). The older release enforces none, so applies, later waves of applies already running and drift checks of every frozen repository start again at once; lift or let every freeze expire, and check that nothing waits on one, before reverting. |
| 23 | Who cancelled each run, whether a cancelled run settled and whether its cancel interrupts its applies (`runs.cancelled_by`, `runs.cancel_settled_at`, `runs.cancel_interrupt`). Every `cancelled` run becomes `failed` and every `cancelled` stack `skipped`, since the older release knows neither status; their checks and comments keep what they showed. The older release ignores a `failed` run's stacks still applying, so it would let another apply of the pull request take their locks and overlap them. So before reverting, with the newer release still running, drain the cancelled applies. First, `SELECT count(*) FROM runs WHERE mode = 'apply' AND status = 'cancelled' AND cancel_settled_at IS NULL` returns 0 once no cancelled apply has stacks still applying or a settlement still to start, which the reconcile job starts within a minute or two once its stacks have finished; a manual apply's stack counts until its result arrives, so once you are sure its `stackorder apply --local` process stopped without reporting, go on despite it. The count trusts what GitHub listed at the cancel, so also check in GitHub that every `stackorder-run.yml` workflow run of the cancelled applies has completed. The reconcile job skips the repositories of a suspended installation, so a cancelled apply of one stays in the count until the installation is unsuspended in GitHub; if it has no stack still applying, you may go on despite it and treat its locks as in the second check. Second, a count of 0 does not prove every settlement finished: a server stopped just after claiming one posts no "Apply cancelled" reply and may keep locks it should have released, so check the locks cancelled applies still hold whether or not a reply was posted. `SELECT p.full_name, r.pr_number, r.trigger, r.id, s.key FROM locks l JOIN runs r ON r.id = l.run_id JOIN repos p ON p.id = r.repo_id JOIN stacks s ON s.id = l.stack_id WHERE r.mode = 'apply' AND r.status = 'cancelled'` lists them as candidates only: keep those the rule of a failed apply in [Stop a run in progress](/operations/troubleshooting#cancel-run) keeps, which after a comment-triggered apply are the pull request's locks once any apply of it, this one or an earlier one, reached a stack. Release the others one at a time, and start no apply of their stacks until you are done, since `stackorder unlock` releases a lock whoever holds it by then: no `stackorder apply` comment, no merge of an `on_merge` pull request touching them and no `stackorder apply --local`, and let the comments and merges already delivered finish first: `SELECT count(*) FROM events WHERE kind IN ('issue_comment', 'pull_request') AND done_at IS NULL` returns 0 once none is queued. For each, run the query again to check that the candidate run still holds the lock, check the stack's state and state lock as in [Runner died mid-apply](/operations/troubleshooting#force-state) where the apply may have changed it, as a manual apply that stopped without reporting may have, then run `stackorder unlock <key>` with `GITHUB_REPOSITORY` set to the candidate's `full_name`, since the CLI otherwise takes the repository from the `origin` remote. A settled run whose reply says its locks could not be released is one of these too. Run both checks again after step 5; releasing a lock goes through the server, so if either finds work left, start the newer release again, finish it, and repeat step 5. |
| 22 | The stacks each pull request plan run removes (`runs.removed_stacks`) and which removed stacks left resources behind (`stacks.removed_with_resources`); the older release lists no removed stack in the sticky comment and the repository page, and lets a pull request remove a stack that another still depends on. |
| 21 | The tool and version that made each plan (`run_stacks.tool`, `run_stacks.tool_version`); the older release dispatches an apply with the configured `tool_version` instead of the [plan's version](/guide/how-it-works#tool-version), so with a floating version such as `latest`, a release published between the plan and the apply makes the saved plan unusable again. |
| 20 | The link from each `on_merge` merge to the default-branch graph from before it (`merge_default_graphs`; the graphs themselves are kept). A merge event retried after the downgrade, such as one whose team check GitHub rate limited, checks the [current base](/guide/how-it-works#apply-gate) over the default graph it reads then, as the older release does. That can be the pull request's own graph, which its first attempt recorded, or a graph a later push recorded, so a change the default branch made after the plan, to a module or watch path that only the graph from before the merge tied to an applied stack, is missed. So before reverting, let the merge events the queue is still retrying finish: `SELECT count(*) FROM events WHERE kind = 'pull_request' AND done_at IS NULL` returns 0 once none is left. |
| 19 | The workflow run attempt whose job reported each plan (`run_stacks.plan_run_attempt` and its index `run_stacks_plan_run_idx`); the older release neither fails a stack whose plan job ended without success after reporting its plan nor makes the [apply gate](/guide/how-it-works#apply-gate) wait for that job to succeed, so a plan whose plan file never uploaded, or whose job was cancelled or failed a later step, passes the gate again. |
| 18 | Which repositories are [archived](/configuration/drift#archived) (`repos.archived`); the older release schedules drift checks and cross-repo plans for an archived repository again, which GitHub refuses, so each fails, and counts its stacks as drifted. |
| 17 | Which finished runs still wait for their checks and comments on GitHub to show their final status (`runs.render_due_at`); a run whose last render failed before the downgrade keeps its checks as they were, `in_progress` included, and the older release does not [render it again](/operations/troubleshooting#lost-webhooks). |
| 16 | The stacks each apply run [plans again](/guide/how-it-works#waves) after (`run_stacks.replan_after`) and which new plans an apply refused (`run_stacks.replan_refused`), and the plan run each apply row took its plan from (`run_stacks.source_run_id`); a stack of an apply still in flight that was to be planned again after earlier stacks changed outputs applies its saved plan instead, as the older release does. |
| 15 | **The API-key scopes, and with them every restriction on every key.** `api_keys.read_only`, `api_keys.installation_id` and `api_keys.expires_at` are dropped, so once the schema is below 16 — and under the older release, which never read these columns — every read-only, installation-scoped or expiring key is honoured as a full, installation-wide, never-expiring administrator, including past its expiry. **Revoke every scoped or expiring key _before_ you run `migrate --down` below 16**: list the keys and their scopes with `stackorder-server api-key list` and revoke each restricted one with `stackorder-server api-key revoke <id>`. Unscoped keys are unaffected — they were full administrators already. |
| 14 | The trace context carried across the work queue (`events.trace_context` and `jobs.trace_context`); queued and in-flight rows lose the stored W3C trace context, so a worker span no longer continues the trace of the request or job that enqueued the row. Observability only — no run or state data is affected. |
| 13 | The observation time that orders each installation's `suspend`/`unsuspend` webhooks in receive order (`installations.suspend_observed_at`); the older release resolves `suspend` and `unsuspend` by processing order again, as v0.5.0 did, and the daily installation sync settles each installation's suspension on its next run. |
| 12 | Nothing: the `run_stacks_stranded_idx` index that finds stranded plan objects to reclaim; the next upgrade re-creates it. |
| 11 | The `object_deletions` queue and every row in it: objects already unreferenced in Postgres but not yet deleted from the [artifact bucket](/reference/server-configuration#artifact-bucket) are then never deleted and stay orphaned there, so reclaim their space out of band (for example with a bucket lifecycle rule) if you need it. |
| 10 | Nothing is dropped, but the `repos.default_graph_id` foreign key becomes `NOT DEFERRABLE` again, so the single-transaction [data-only restore](#data-only) no longer works; restore a full snapshot instead. |
| 9 | Nothing is dropped; the one-time `stacks.removed_at` reconcile is simply not re-run. |
| 8 | Every stack's [resource list](/guide/concepts#resources) (`stack_resources`); each stack's next apply or drift job records it again. |
| 7 | Where each stack's [state object](/configuration/outputs#state-location) lives (`stacks.state_object`); until each producer's next apply or drift job records it again, stacks that read shared outputs fail to plan. |
| 6 | The comment id tying a run to its pull-request comment (`runs.comment_id`); the next run opens a new comment instead of editing the old one. |
| 5 | The node keys a change reached each stack through (`run_stacks.via`). |

Going below version 5 drops the run-service columns, then the authentication, queue, run and graph tables in turn — a full teardown rather than a release downgrade.

## Upgrading the CLI and actions {#cli}

- Set `stackorder-version` in the calling workflows to pin the CLI, and bump it to move. Left at `latest`, every run installs the newest release.
- The `v1` tag of `stackorder/actions` moves on its own. Calling `plan.yml@v1.x.y` instead of `@v1` pins the workflow file, but the reusable workflows still call the actions at `@v1`.
- If the server sets `STACKORDER_REQUIRED_WORKFLOW_REF` or the AWS roles pin `job_workflow_ref`, keep the pinned pattern in step with the tags you use. `refs/tags/v1*` covers every `v1` release.
- CLI v0.5.0 and later report each stack's [resource list](/guide/concepts#resources) from apply and drift jobs. An older server ignores it, and a stack's page shows no list until a job on such a release has reported one.

## Backups {#backups}

Postgres holds the graphs, the run history, the locks, drift results, sessions, API keys, the work queue, where each stack's state object lives and each stack's resource list, with no attribute values. Terraform state itself is never there.

- **RDS or Aurora:** turn on automated backups with point-in-time recovery.
- **Elsewhere:** use your platform's snapshots or `pg_dump` on a schedule.

### Data-only dumps {#data-only}

A snapshot or a plain `pg_dump` restores the whole database, schema included. If instead you keep a data-only dump (`pg_dump --data-only`) to load into a database the server has already migrated, dump everything but the migration bookkeeping and restore it in a single transaction:

```sh
pg_dump --data-only --no-owner --no-privileges \
  --exclude-table-data=schema_migrations "$SOURCE_URL" -f stackorder-data.sql
psql --single-transaction -v ON_ERROR_STOP=1 "$TARGET_URL" -f stackorder-data.sql
```

`repos` and `graphs` reference each other, so no load order satisfies both foreign keys row by row. `repos.default_graph_id` is `DEFERRABLE INITIALLY DEFERRED`, so the cycle is checked once at commit instead: the whole dump must load in one transaction, which `--single-transaction` (or `pg_restore --single-transaction` for a custom-format dump) does. This needs no superuser, so it works on a managed Postgres where `pg_restore --disable-triggers` is not available.

Restore into a database migrated to the same version the dump was taken at. `--exclude-table-data=schema_migrations` leaves out the migration bookkeeping row the target already has; without it the load fails on a duplicate key in `schema_migrations`.

What a lost database costs you: history, drift results, locks, and the state locations [shared outputs](/configuration/outputs#state-location) read from and the resource lists, which each stack's next apply or drift job records again. Plans and applies keep working against your S3 state once a new database is in place, because nothing in the server is needed to operate Terraform, except by stacks that read shared outputs: their plans fail until each producer's next apply or drift job records its state location again.

## Restoring {#restore}

1. Stop the server, or scale it to zero.
2. Restore the database to the chosen point.
3. Start the server. It runs any migrations the restored schema is missing.
4. Check `GET /v1/overview` for locks held, and compare them with open pull requests. A lock restored from before an apply finished, or a lock lost in the restore, needs a human decision: re-apply from the pull request, or release it with `stackorder unlock`.
5. Push to open pull requests, or comment `stackorder plan`, to re-plan anything whose results were lost.

## Rotating secrets {#rotation}

| Secret | How to rotate |
| --- | --- |
| App private key | Generate a new key in the App settings, update `GITHUB_APP_PRIVATE_KEY`, redeploy, then delete the old key. Runners never see it. |
| Webhook secret | Change it in the App settings and in `GITHUB_WEBHOOK_SECRET` together; deliveries in between fail signature checks and can be redelivered from the App's delivery log. |
| OAuth client secret | Generate a new one in the App settings, update `GITHUB_OAUTH_CLIENT_SECRET`, redeploy. |
| Session key | Change `STACKORDER_SESSION_KEY` on every instance at once. Everyone is signed out. |
| API keys | Only their SHA-256 is stored. Create a new key, switch the automation to it, then revoke the old one; see [API keys](/reference/server-configuration#api-keys). |

With the [Terraform module](./deploy-aws#secrets), a new value in one of its ephemeral inputs reaches the App secret only in an apply that also increases `secrets_version`, and `db_password_version` rotates the database password. Each increase of `secrets_version` also generates a new session key and metrics token unless `session_key` and `metrics_token` are set: everyone signs in again, and scrapers must read the new token.

There are no runner-side secrets to rotate: runners authenticate with short-lived OIDC tokens.
