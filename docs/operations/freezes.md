---
description: 'Freeze Stackorder applies of one repository or the whole server during an incident or a change freeze, with a reason, an optional expiry and drift checks.'
---

# Freezing applies

A freeze stops applies of one repository, or of every repository the server serves, while an incident, a change freeze or maintenance of the server or its backends is under way. It carries a reason, who set it and when, and optionally when it lifts itself. Nothing changes until one is set.

## What a freeze stops {#effects}

While a freeze covers a repository:

| Entry point | What happens |
| --- | --- |
| A `stackorder apply` comment | Refused with a comment that names the freeze, its reason, who set it and when. The command is audited with `details.reason` `frozen`. Nothing is planned, locked or dispatched. |
| An `on_merge` merge | No apply starts. The comment says the merge is not applied when the freeze is lifted: apply the stacks it changes afterwards with a manual run from the default branch, `stackorder apply --local --stack <stack>`, wave by wave, as for any other refused on-merge apply. The refusal is audited as `apply_frozen`. |
| A manual apply, `stackorder apply --local` or `POST /v1/runs` | Refused with [`423 frozen`](/reference/api#errors); the CLI exits with code 3. A manual apply that started before the freeze runs to its end on the machine that started it, outside GitHub Actions, so no workflow run shows it: before maintenance of a backend, find the manual runs still `applying` on the repository page of the UI or with [`GET /v1/repos/{owner}/{repo}/runs?status=applying`](/reference/api#repo-runs) and wait for them. |
| An apply already running | The jobs already dispatched run to the end. No further wave is dispatched, and a dispatch GitHub refused before the freeze is not retried: the run stays `applying` at its current wave, with its later stacks `planned` and its locks held, until the freeze is lifted. A freeze cannot recall a `workflow_dispatch` request already on its way to GitHub when it is set, so GitHub can still start that one wave. Before maintenance of a backend, wait a minute after setting the freeze so such a request has been answered, then check the repository's `stackorder-run.yml` workflow runs for one still queued or in progress. |
| A pending deployment the App is asked to approve, as a [deployment protection rule](/configuration/environments-and-authorization#layer-4) | Rejected with the freeze's reason, so the job does not run. When its workflow run ends, its stacks become `unknown` and the apply fails; once the freeze is lifted, check them as in [Runner died mid-apply](/operations/troubleshooting#force-state) and apply them again. |
| Scheduled drift checks | Keep running, unless the freeze was set with `include_drift`. Then no drift check is scheduled, dispatched or retried. `stackorder_drift_checks_skipped_total{reason="frozen"}` counts the checks of a stack already queued when the freeze stops them; a repository whose scheduled pass the freeze skips, and a held retry, are not counted. |

Plans, re-runs of plans, `stackorder unlock`, `stackorder cancel` and every read keep working, so pull requests stay reviewable, a stuck lock can still be released and a running apply can still be cancelled.

The freeze shows on the UI's overview and repository pages, and on the sticky comment and the `stackorder/apply` check of a pull request each time they are rendered. Setting a freeze renders the applies it holds back again at once; other pull requests show it from their next update, and keep showing a lifted freeze until then. The `stackorder_freezes_active` gauge counts the active freezes by `scope`, `repository` or `server`; see [Metrics](/reference/metrics).

A repository holds at most one freeze, and the server one server-wide freeze. When both cover a repository, the one set first is the one refusals name, its applies stay held until both are lifted, and its drift checks stop while either of them has `include_drift`.

## Set and lift a freeze {#set-and-lift}

| Scope | From the UI | From the API |
| --- | --- | --- |
| One repository | **Freeze applies…** and **Lift freeze** on the repository page, for a person with admin permission on the repository in GitHub | [`POST /v1/freezes`](/reference/api#set-freeze) with `repo`, and [`DELETE /v1/freezes/{id}`](/reference/api#lift-freeze), with an [API key](/reference/server-configuration#api-keys) that is not read-only and sees the repository's installation |
| Every repository | Not available to a session | The same endpoints without `repo`, with an administrator API key: unscoped, read-write and not expiring |

```sh
curl -sS -X POST "$STACKORDER_URL/v1/freezes" \
  -H "Authorization: Bearer $STACKORDER_API_KEY" -H 'Content-Type: application/json' \
  -d '{"repo": "acme/infra", "reason": "incident 42: database failover in progress", "expires_at": "2026-12-24T18:00:00Z"}'
```

The reason is required and holds at most 500 characters. Setting and lifting are audited as `freeze_set` and `freeze_lifted`. [`GET /v1/freezes`](/reference/api#list-freezes) lists the active freezes the caller can see.

Lifting a freeze dispatches the next wave of every apply it held back, unless another freeze still covers its repository; a dispatch whose retry it held back is sent again by the next reconcile pass. An apply that was admitted just before the freeze and never dispatched a wave is left to the next reconcile pass. That pass abandons it with a comment when a newer apply of the pull request has started or a plan it would apply has changed, and, for a `stackorder apply` comment, also when the pull request is no longer open or has moved to another head; an `on_merge` apply of a merged pull request is not abandoned for being merged. Otherwise it dispatches it. An abandoned apply releases its locks, unless an earlier apply of the pull request applied a stack, which keeps them all. A refused comment apply is not retried: comment `stackorder apply` again. A refused `on_merge` merge is not retried either; see the table above.

## Expiry {#expiry}

A freeze set with `expires_at` stops refusing at that time. The next reconcile pass, about a minute later, lifts it as `stackorder`, audits `freeze_lifted` with `details.expired`, and dispatches what it held back, so a forgotten freeze does not outlive its window.

## Upgrades and rollbacks {#upgrades}

Freezes are enforced by the server, so a CLI of any version is refused. During a rolling upgrade a replica on the previous release does not see freezes: do not rely on one until every replica runs this release. Rolling back below [schema version 25](/operations/upgrades-and-backups#rollback) drops every freeze, and the older release enforces none, so lift them first and check that no apply waits on one.
