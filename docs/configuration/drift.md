---
title: Terraform drift detection on a schedule
description: 'Run terraform plan -detailed-exitcode for every stack on a cron schedule from GitHub Actions, and keep one GitHub issue per drifted stack until it is fixed.'
---

# Drift detection

Drift is a difference between what a stack's code on the default branch says and what is deployed. Stackorder finds it by running a plan on a schedule. The scheduled check only reports drift. Use a pull request to [reconcile it](#reconciling-drift).

## Enable it

Set a schedule in `stackorder.yaml`. Empty, the default, disables drift runs.

```yaml
drift:
  schedule: "0 6 * * 1-5"   # 06:00, Monday to Friday
  open_issue: true
```

| Key | Type | Default | Meaning |
| --- | --- | --- | --- |
| `drift.schedule` | five-field cron expression | empty | When drift checks run: minute, hour, day of month, month, day of week, in UTC. Prefix `CRON_TZ=Europe/Paris ` for another time zone. |
| `drift.open_issue` | boolean | `false` | Open or update one GitHub issue per drifted stack. |

`open_issue` needs the App's optional `Issues: Write` permission.

## What happens on schedule {#flow}

1. At each time the cron expression fires (in UTC, unless it starts with `CRON_TZ=`), the server's scheduler takes the repository's current graph, the default-branch graph when known, and enqueues one drift check per stack in it, each [instance](./instances) counting as a stack, spread evenly across the next hour, so a large repository does not start every job at once.
2. Each check skips a stack that holds a [lock](/guide/concepts#locks) at the time it runs; see [Stacks Stackorder applied](#applied). Otherwise it reads the head of the default branch and creates a drift run for the stack, trigger `schedule`, or reuses the one it created in the same hour. It dispatches `stackorder-run.yml` with `mode: drift`, wave `0` and `sha` set to that head.
3. The job runs `stackorder drift --stack <key>`, which runs `plan -detailed-exitcode` with the stack's var files and the `drift` values of its `env` (the `plan` values where a variable has no `drift` value), and posts the result.
4. Exit code 0 means no drift. Exit code 2 marks the stack drifted and records the plan summary. Whatever the outcome, once `init` has succeeded, the job also reports the stack's [resource list](/guide/concepts#resources), read from the state as stored, so a resource deleted outside Terraform stays listed and is marked drifted.
5. With `open_issue: true`, the server opens an issue titled `Drift detected in <key>`, labelled `stackorder-drift`, for a drifted stack, or updates the open one. GitHub allows 256 characters in a title, so for a key longer than 238 characters the title keeps the first 220 characters of the key and ends with `… <hash>`, where the hash is the first 16 hex characters of the key's SHA-256, so the title stays the same from one check to the next and still tells apart keys that start alike; the issue body names the full key. When a later check finds no drift, it comments on the issue and closes it. There is at most one open issue per stack. The server follows the issue it opened by its number for as long as the issue stays open, so retitling it or changing its labels is safe: later checks update only its body, never its title or labels, and close it when drift clears. An issue closed by hand while the stack is still drifted stays closed, and the next check that finds drift opens a new one. When drift clears, any other open issue with the stack's drift title and label, such as a duplicate an earlier release opened after the first issue was retitled, is closed with the same comment.
6. When the [default-branch graph](./workflows#default-graph) stops listing a drifted stack, after the merge of a pull request that had a plan run or a graph the `resolve` job records on a push to the default branch, the server comments on the stack's open issue, naming the commit, and closes it, because no further drift check runs for the stack. It does so even if `open_issue` has since been turned off, and leaves alone an issue that is already closed or no longer has the drift title and label. Any other open issue with the stack's drift title and label is closed the same way. If the stack returns to the default branch, drift checks resume: an issue that was left open, such as a retitled one, is followed again as in step 5, and otherwise a new issue is opened when drift is found.

### Stacks Stackorder applied {#applied}

While an apply holds a stack's lock, what is deployed can come from a commit the default branch does not have yet: in `before_merge` mode, the pull request keeps its locks from its apply until it merges. A plan of the default branch would then report the pull request's own change as drift. So:

- A locked stack is not drift-checked. The check is skipped when it would run, not when the schedule fires, and checks resume on the first schedule after the lock is released, by the merge, the end of an `on_merge` or manual run, or `stackorder unlock`. A stack gets at most one check per clock hour, counted from when the schedule fires, so with a schedule that fires more than once an hour, that is the first fire in a later hour than the one that scheduled the skipped check. Skipping it also keeps a drift job out of the stack's [concurrency group](./workflows#run), where it could replace an apply job waiting there. The lock is checked again right before the drift run is dispatched, and before a dispatch GitHub did not accept is retried: a stack locked by then is marked `skipped` in its drift run and is not sent.
- A drift result is not recorded as drift when the stack is locked by the time it arrives, or when an apply of the stack succeeded after its drift run was created, since the job may have planned a commit without the applied change.

A skipped check or result leaves the stack's latest drift result and its drift issue as they were: it neither marks the stack drifted, nor opens, updates or closes the issue. The drift run of a skipped result still completes. The server logs each skip at info level and counts it in `stackorder_drift_checks_skipped_total`, by `reason`: `locked` or `applied` ([metrics](/reference/metrics)). A pull request closed without merging after an apply keeps its locks, so its stacks are not drift-checked until someone runs `stackorder unlock`; the warning comment and the daily stale-lock reminder flag it, and the stack page shows the lock beside the latest drift result.

Drift jobs run in `stackorder-run.yml` under the environment `default`, whatever the stack's own environment, and assume `aws-plan-role-arn` (falling back to `aws-role-arn`), never an apply role. They never wait for an environment's reviewers, and the plan role's trust policy must admit `repo:<owner>/<repo>:environment:default`, written with the repository's own [subject prefix](/operations/security-hardening#immutable-subjects); see [Security hardening](/operations/security-hardening#trust-policies).

Only one server instance schedules at a time; the scheduler is elected leader with a Postgres advisory lock, and any instance can execute the work. A new leader catches up on missed schedules over the [catch-up window](/reference/server-configuration#scheduler-catch-up), `STACKORDER_SCHEDULER_CATCH_UP` and one hour by default, enqueuing only the latest fire of each. Widen it past your longest expected outage to resume a stack's drift checks on recovery rather than at their next scheduled time.

## Archived repositories {#archived}

An archived repository is read-only on GitHub: it cannot run a workflow dispatch or take a commit that would turn its `drift.schedule` off. The server keeps it, with its runs, drift results and audit entries, but treats it as read-only:

- No drift check is scheduled or dispatched for it, and a check already queued when it was archived dispatches nothing. A run whose dispatch failed before the archival is not retried: unless GitHub started its workflow run although the call failed, its stacks are marked unknown once no workflow run picked the dispatch up within 30 minutes, with a warning that the repository was archived.
- No [cross-repo plan](#cross-repo) is dispatched to it.
- No plan or apply starts from a webhook GitHub delivers after the archival: a check re-run, a `stackorder` comment or, with `apply.mode: on_merge`, a merge. A run dispatched before the archival still completes, and `stackorder unlock` still releases a pull request's orchestration locks.
- Its stacks leave the drifted counts of `GET /v1/overview`, `GET /v1/repos` and the drifted-stacks gauge. `GET /v1/repos` marks it `archived`, the web UI's repository list labels it, and each stack page still shows its latest drift result.

Checks resume at the first schedule after the repository is unarchived, with nothing to do on the server. The server learns of an archival from the App's `repository` webhook and from the daily [installation sync](/reference/github-app#install-flow). An App created before the server subscribed to `repository` needs that event turned on in its settings; see [Events](/reference/github-app#events). Until it is, the sync records an archival or an unarchival within a day.

## Where drift shows up {#where}

- The web UI's org overview counts drifted stacks; each stack page shows its latest drift result, and marks drifted the [resources](/guide/concepts#resources) its plan names.
- `GET /v1/stacks/{id}` returns the latest observation under `drift`: `checked_at`, `drifted`, the plan `summary`, and the issue number and URL when there is one.
- `GET /v1/overview` and `GET /v1/repos` report drifted counts, leaving out [archived repositories](#archived).
- The drifted-stacks gauge in [metrics](/reference/metrics), per repository.
- The outputs of `run.yml`, from `stackorder/actions` v1.5.0, which a job of your own in `stackorder-run.yml` can send to a chat channel or an incident tool: see [Routing results](/configuration/workflows#results).

The drift check's job succeeds when it finds drift, so GitHub shows no failed job for it. The gauge says that some stack drifted; the workflow outputs say which.

<Screenshot
  name="ui-stack-drift"
  alt="A stack page in the web UI for stacks/prod/eks: its environment, tool and state location, then cards for the last apply, the last plan, a drift result marked drifted with one resource to change, checked two days ago, with issue #57, and the stack lock held by PR #42."
  :width="768"
  :height="603"
  caption="A stack page in the web UI, with sample data. The Drift card shows the latest drift check and its issue."
/>

The UI shows the latest row per stack. Drift history is kept 90 days by default, set by `STACKORDER_DRIFT_RETENTION`; the latest result of each stack, and its latest result that names a drift issue, are always kept, so the issue can still be closed when the stack is removed.

## Reconciling drift {#reconciling-drift}

Choose which version to keep. Both routes use the usual [apply gate](/guide/how-it-works#apply-gate).

- **Restore the infrastructure to match the code.** Open a pull request. With refresh enabled and a key the command can name, an empty commit is enough. Wait for the plan workflow to upload the graph for the head commit, then comment `stackorder plan stacks/prod/vpc` on the pull request, using the exact key from the drift issue. For an instance, include its name, for example `stackorder plan infra/kyc:production`. The named stack gets a plan even when no changed file affects it. Review the proposed changes before applying.
- **Keep what is deployed.** Change the configuration in a pull request to describe what is running. Check that the stack has an empty plan. If only the state needs updating, see [Accepting drift](#accepting-drift).

If the key contains a space or comma, a comment would name several stacks. When a comment cannot name the stack, the issue suggests a separate pull request changing only a comment in a `.tf` file, a `.tofu` file or `.stackorder.yaml` in that stack's directory. Choose an existing file that `stacks.ignore` does not match. Check that the plan includes the stack. Other instances or dependents may be planned too.

If the plan says **Planned without refresh**, [enable refresh](./stackorder-yaml#refresh) and plan again. A scheduled check can find drift that a plan with `refresh: false` misses.

Finish according to the repository's [apply mode](/configuration/stackorder-yaml#apply).

| Mode | After review |
| --- | --- |
| `before_merge` | Comment `stackorder apply stacks/prod/vpc` with the same key. If a comment cannot name it, use `stackorder apply` only after reviewing all remaining planned stacks, as it applies them all. Merge after the apply succeeds. If the repository skips empty plans and there is nothing to apply, merge after the checks pass. |
| `on_merge` | Review all planned stacks, then merge the pull request to start the apply. |

The next scheduled check closes the issue when the stack matches its configuration again. A manual [`stackorder apply --local`](/reference/cli#apply) uses an API key and bypasses the pull request's review and apply gate.

## Accepting drift {#accepting-drift}

An ordinary plan and apply reconcile drift by putting back what the code says. Sometimes the change made outside Terraform or OpenTofu should stay instead:

- a resource deleted or replaced outside Terraform that should not come back, which a normal apply creates again and the drift check keeps marking drifted, since a removed object stays in the [resource list](/guide/concepts#resources) until an apply removes it;
- producer outputs that changed outside Terraform, which [shared outputs](./outputs) keep serving from the stored state until an apply happens to run;
- state that should be brought up to date while other changes in the code are not applied yet.

For these, comment on a pull request:

```text
stackorder plan --refresh-only stacks/prod/vpc
```

The stack is planned with `-refresh-only`: the plan, its check run and the sticky comment show the objects changed outside Terraform or OpenTofu, and applying it, through the [apply gate](/guide/how-it-works#apply-gate) like any apply, writes them into state and changes no infrastructure. The stack does not need to be affected by the pull request, so a pull request with no code change, or one about something else, can carry it. For a stack the pull request does affect, judged from the files it changes, a stack that depends on a changed one included whatever [`propagate.dependents`](./stackorder-yaml#propagate) says, the request is refused while the stack's current plan proposes changes or there is none, so the apply of that stack never mixes the pull request's changes with the accepted drift: apply those changes first, or accept the drift in a pull request of its own. Other stacks keep their own plans: a bare `stackorder apply` applies every planned stack of the pull request, the refresh-only one with the rest, so name the stack, as in `stackorder apply stacks/prod/vpc`, to apply only the accepted drift. In an `on_merge` repository, where that command is refused and merging applies every planned stack, accept the drift in a pull request of its own instead.

After the apply, the job's resource list and state location are recorded as for any apply, so shared outputs serve the refreshed values, and the next drift check closes the stack's `stackorder-drift` issue if no drift remains. See [Plan variants](/reference/github-app#plan-variants) for the rules both variants follow, and `stackorder plan <key> --replace <address>` for the other one, forcing a replacement. Running `terraform apply -refresh-only` from a laptop instead bypasses the orchestration lock, the apply gate and the run history.

A refresh-only apply changes state only, never the configuration. For a resource deleted outside Terraform or OpenTofu that should not come back, also remove its declaration from the code: while the code still declares it, the next drift check reports it as drift again and the next ordinary apply creates it again.

## Drift from upstream changes {#cross-repo}

A stack can drift because a stack it depends on in another repository changed. With `propagate.cross_repo: plan`, the server dispatches a plan-only run on each external dependent right after an upstream apply that changed resources or outputs, or reported no plan summary, so this kind of drift shows up within minutes. See [Cross-repo dependencies](./cross-repo).

## Checking drift locally {#local}

The same command works on a laptop, with credentials that can read the stack's state:

```sh
stackorder drift --stack stacks/prod/vpc
echo $?   # 0: no drift, 2: drift, 1: error, 3: refused by the server
```

With `--format json` the result is machine readable. See the [CLI reference](/reference/cli#drift).
