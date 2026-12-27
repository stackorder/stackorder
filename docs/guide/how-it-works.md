---
title: How Stackorder runs Terraform on Actions
description: 'How Stackorder runs Terraform on GitHub Actions: resolve and plan on pull requests, the apply gate, applies in dependency waves, locks, drift and failures.'
---

# How it works

GitHub triggers plans natively on every pull request push. The server dispatches applies one dependency wave at a time. That split keeps the server small and keeps plans working when it is down, except those of stacks that read [shared outputs](/configuration/outputs) through it.

## System overview {#system-overview}

There are three trust zones, and by default only the GitHub zone touches the other two. The server exchanges metadata and redacted plan text with GitHub and with runner jobs. It never talks to AWS on your behalf, unless an operator turns on [shared outputs](/configuration/outputs): the server then reads the state objects the operator lists, to return their root-module outputs to the stacks that read them.

```mermaid
flowchart TB
  eng(["Engineer"])
  subgraph github ["GitHub"]
    api["GitHub API<br/>and the App"]
    runner["Actions runner<br/>stackorder CLI"]
  end
  subgraph so ["Stackorder"]
    server["stackorder-server"]
    db[("Postgres")]
  end
  subgraph aws ["Your AWS account"]
    role["IAM role"]
    s3[("S3 state")]
  end
  eng -->|"1 PRs, comments"| api
  eng -->|"8 web UI, OAuth"| server
  api -->|"2 webhooks"| server
  server -->|"3 dispatch, checks"| api
  api -->|"4 jobs"| runner
  runner -->|"5 graph, results"| server
  runner -->|"6 assume role"| role
  runner -->|"7 state, lock"| s3
  server -.->|"9 state, read-only, shared outputs only"| s3
  server --- db
```

GitHub sends webhooks to the server (2). The server answers with workflow dispatches, check runs and PR comments (3). The runner job posts its manifest and results to the server with a GitHub OIDC token (5), and assumes your IAM role with the same OIDC issuer to reach state in S3 (6, 7). Engineers reach the web UI through GitHub OAuth (8). With shared outputs on, the server reads state objects from S3 and returns only their outputs to the jobs that read them (9).

What crosses each boundary:

| Boundary | What crosses it |
| --- | --- |
| GitHub to server | Webhook payloads (HMAC-signed) and, from runners, JSON manifests and result summaries, with the [resource list](./concepts#resources) of apply and drift jobs: addresses, types, modules and providers read from state, never attribute values. From the GitHub API, the contents of `stackorder.yaml`, `.stackorder.yaml` files and `CODEOWNERS`; no other repository contents beyond file paths and parsed dependency edges. |
| Server to GitHub | Calls made with App installation tokens, scoped to one installation and expiring within an hour: `workflow_dispatch`, check runs and comments. |
| Runner to AWS | Your role, assumed with `aws-actions/configure-aws-credentials` and a trust policy pinned to the repository and environment. State, lock and plan files never leave this zone, except the state objects the server reads for shared outputs. |
| Server to your state buckets | Only with [shared outputs](/configuration/outputs) on: reads of the state objects under the buckets and prefixes the operator lists, with the server's own role or one it assumes. The server keeps the `outputs` block, returns the outputs the producer shares to the reading job or API key, and writes nothing back. See [Security model](/reference/security-model#shared-outputs). |
| Server to anything else | Nothing, except Postgres, GitHub's OIDC signing keys, and, when enabled, an S3 bucket for the server's own plan text and an OTLP endpoint for traces. This keeps the server's network rules and IAM role trivial. |

## Execution model {#execution-model}

Two workflow files live in your repository. Both are thin wrappers around reusable workflows in `stackorder/actions`.

| File | Trigger | What it does |
| --- | --- | --- |
| `stackorder-plan.yml` | `pull_request` (opened, synchronize, reopened) | Job `resolve` scans the repository, posts the graph and gets the matrix back. Job `plan` runs one stack per matrix entry. `concurrency` cancels superseded runs for the same PR. |
| `stackorder-run.yml` | `workflow_dispatch` only, called by the server | Inputs `run_id`, `mode` (`plan`, `apply` or `drift`), `wave`, `sha` (the commit to check out) and `stacks` (JSON array, each entry carrying its GitHub environment). Never cancels in progress. |

The file contents are on the [Workflows](/configuration/workflows) page.

### Resolve

The resolve job runs `stackorder resolve`. It scans the `stacks.discover` paths and module directories, parses `module` sources, `terraform_remote_state` blocks and `stackorder_outputs` blocks, diffs base to head, and posts the graph with the changed paths. The server answers with the affected stacks, their waves, any warnings and the plan matrix. The job sends a tree hash of the paths it scanned, so a re-run on the same tree is a cache hit.

A dependency cycle fails the `stackorder/resolve` check with the cycle spelled out. A Terraform or OpenTofu file the scan reads that does not parse fails the resolve job before it posts the graph, with every [syntax error](./concepts#stacks) in one error annotation, so nothing is planned. A resolve job that fails before the server resolves the commit, on such an error, an invalid `stackorder.yaml` or a refused graph upload, reports the failure to the server, which fails `stackorder/resolve` with the reason and `stackorder/plan` with it, so a required `stackorder/plan` fails instead of waiting. See [`stackorder/plan` never appears](/operations/troubleshooting#plan-missing).

### Plan

For each stack, `stackorder plan --stack <key>`:

1. runs the `pre-plan` hook, then `init` against the stack's S3 backend;
2. runs `plan -out` and `show -json`, then the `post-plan` hook;
3. builds a summary: adds, changes, destroys, replaces and their addresses;
4. redacts the output and posts the summary and a plan text capped at 256 KB to the server.

The `plan` action then uploads the binary plan file as a workflow artifact, named `stackorder-plan-<slug>-<sha>`, where the slug is the key with `/` and `:` replaced by `-`, then `-` and the first 8 hex characters of the key's SHA-256 (`stackorder-plan-stacks-prod-vpc-69df0ef0-<sha>`), so keys such as `a/b` and `a-b` get different artifacts. A key too long for a file name loses its end and gets a 16-character hash suffix; see [`stackorder plan`](/reference/cli#plan). The server creates one check run per stack, such as `stackorder/plan: stacks/prod/vpc`, plus a roll-up `stackorder/plan`. It keeps one sticky PR comment with a collapsible section per stack.

### Apply gate {#apply-gate}

A `stackorder apply [stack…]` comment starts an apply in `before_merge` mode; a merge starts it in `on_merge` mode. The server checks, in order:

1. The commenter may apply every affected stack: active membership of `apply.allowed_teams` (nested teams count, cached 60 s), or push permission when the list is empty.
2. The PR is open, not a draft, not merged and mergeable (a draft refuses until it is marked ready for review; a `dirty` merge state refuses; `blocked` does not, since `stackorder/apply` is itself a required check), has `apply.require_approvals` approvals on the head commit from users with push permission, and satisfies `four_eyes` and `require_codeowner_review` when set.
3. Every affected stack has a `planned` result for the current head SHA, with a plan artifact when `apply.from_plan` is true, and no other pull request or manual run has applied the stack since that plan started (see [stale plans](#stale-plans)). A plan counts only once the whole job that reported it has succeeded, including the artifact upload and any later step: when a plan job fails or is cancelled after `stackorder plan` reported, the server marks the stack `failed`, and the gate refuses a stack whose plan job is still running or, as GitHub lists it, ended without success. A skipped job named after the stack, such as a conditional matrix lint job, ran no step, so it is not the plan job and counts as neither. The gate also refuses the stack while any job of that run named after no stack, as with a [hand-built job](/reference/actions#custom) given its own `name`, is still running or ended without success or `skipped`, since it may be the plan job, even when another job such as a matrix lint job is named after the stack. With `apply.from_plan`, the plan artifact must also be listed in the plan's workflow run, expired or not, so a plan whose artifact was never uploaded or was deleted, or whose workflow run was deleted, is refused. With `apply.require_current_base`, the default, the default branch has no commits that the head commit lacks and that change an affected stack directly, through a watch path or through a local module; such commits refuse the stacks they change, since applying the plan would undo them, and the refusal names them. A local module counts when the default branch's stack uses it, even if the PR stopped using it. Commits that change other paths, or only stacks that depend on an affected one, do not refuse, so a PR need not be rebased for unrelated work. When GitHub lists 300 changed files, the most a comparison returns, every affected stack is refused, because the overlap cannot be ruled out. A subset apply also honours the dependency order of every affected stack: a named stack is refused while an affected stack it depends on, directly or through other affected stacks, over `depends_on` and `reads_state`, is neither named in the same comment, nor planned as a no-op, nor `applied` or `noop` in an earlier apply of the head commit. The refusal names the stack and the stacks it waits for. A stack whose last apply failed keeps the stacks after it refused until it is applied, and a no-op plan counts only while no stack before it that an earlier apply applied after that plan, or that the same comment names, changes outputs, since such a plan is [planned again](#waves) when it is applied, and while it is not the stale no-op plan of an `applied` stack described in [stale plans](#stale-plans).
4. Every named check on those stacks passes. `warn` passes; `fail` refuses, unless a member of a team [`apply.check_owners`](/configuration/stackorder-yaml#apply) names for the check, other than the PR's author, [waived](/configuration/workflows#waive) that verdict of the head commit's plan with `stackorder waive`.
5. No stack the apply locks is locked by another PR, and no other apply of this PR is in flight. A stack the apply records as [`noop`](#run-states) when it starts is not locked, so another PR's lock on it does not refuse the apply; a stack with an empty plan that the apply [plans again](#waves), because a stack before it changes outputs, stays `planned` and is locked.

All failures are collected and reported together in one PR comment naming each failing layer and the exact reason, never a silent no-op. Before any layer, the server refuses every apply while a [freeze](/operations/freezes) covers the repository, naming the freeze, its reason, who set it and when; a freeze also holds back the next wave of an apply already running until it is lifted. Gate policy is read from `stackorder.yaml` on the default branch, never from the PR's copy. In `on_merge` repositories `stackorder apply` comments are refused; the merge itself starts the apply of the merge commit with the head commit's plans, checking layers 1 (for the person who merged), 3, 4 and 5. With `apply.require_current_base`, the default, the merge commit must match the planned head commit at layer 3 in every stack it applies: when the default branch changed one of them after the branch was planned, the merge commit is not applied, and the refusal comment says so. With the key on, a squash or rebase merge of a PR that changes 300 files or more is always refused at layer 3, because GitHub's comparison stops at 300 files and the merge commit cannot be shown to match; apply the default branch with a [manual run](/reference/cli#apply) after such a merge.

With the key on, a push to the default branch that changes stacks an open PR has planned marks that plan out of date: its `stackorder/plan` roll-up check fails, naming the default-branch commit, and the sticky comment says which stacks changed. In `on_merge` repositories where `stackorder/plan` is a required check, this stops the merge before a revert can be applied. The check fails this way even when an unconfirmed stack would otherwise leave it neutral, and it fails as not compared when the server cannot compare the head commit with the default branch. Planning the same head again keeps it out of date; a push that brings the default branch's commits into the PR plans afresh and clears it.

During an incident, a member of a team listed in `apply.break_glass` can comment `stackorder break-glass [stack…]` with a reason on the lines below it. That apply needs the requester in one of those teams, and it goes past the stacks' `allowed_teams` of layer 1, the review checks of layer 2 (`require_approvals`, `four_eyes`, `require_codeowner_review`) and the failed checks of layer 4, while every other check still refuses it. The run, the audit log and a comment on the pull request record the reason and the failures it went past. See [Break-glass applies](/configuration/environments-and-authorization#break-glass).

A plan made with a [plan variant](/reference/github-app#plan-variants), `stackorder plan <stack> --replace <address>` to force a replacement or `stackorder plan --refresh-only <stack…>` to accept drift into state, goes through the same gate as any plan, and its apply is ordered, locked and recorded the same way. The variant is recorded on the plan's stack row and labelled in its check, the sticky comment and the run page, so a requested replacement is never mistaken for one that came from the code. It is tied to that plan: the next push, or the next `stackorder plan` without the option, plans the stack as usual.

These checks are the fast, friendly layer. The hard stops are the GitHub environment gate and the IAM trust policy. See [Environments and authorization](/configuration/environments-and-authorization).

### Waves {#waves}

Waves are the longest-path layering of the affected stacks over `depends_on` and `reads_state` edges. The server dispatches `stackorder-run.yml` once per wave and environment, so a mixed run does not hold staging behind a production reviewer, and splits a dispatch that would carry more than `apply.max_parallel` stacks, or more than GitHub's matrix and input limits allow (see [Large repositories](/configuration/workflows#large-repositories)).

- Wave n+1 is dispatched only when every stack of wave n has finished and none failed, and no [freeze](/operations/freezes) covers the repository; a freeze holds the run at wave n until it is lifted.
- Within a wave the matrix runs with `fail-fast: false`, so unrelated stacks complete.
- A failed stack marks every transitive dependent `blocked`, and the run ends after the current wave.
- Closing the pull request without merging stops a `stackorder apply` run: the stacks already dispatched finish, because stopping a Terraform apply midway is worse than letting it end, and no further stack is dispatched, apart from a dispatch request already on its way to GitHub when the server handled the close, which the reconcile job waits for rather than abandons. A dispatch whose first send GitHub refused counts as never dispatched. One left unsent by a failed send or a server restart, or whose retry GitHub refused, is not retried once the server has handled the close; the reconcile job looks for its workflow run, since GitHub may have accepted an earlier send, and its stacks count as never dispatched only when it finds none that may be its own. Where the App is a [layer 4](/configuration/environments-and-authorization#layer-4) protection rule, it still refuses a dispatched job it has not approved yet, as it refuses any job of a closed pull request, so that job applies nothing and its stack ends `unknown` and keeps its lock. The run then ends `failed` when a stack failed, was blocked or ended `unknown` or `unconfirmed`, or a stack it still had to run was never dispatched, and `applied` otherwise. The stacks it never dispatched stay `planned` and their checks read "Not run: the run ended before this stack's turn", those a failed stack blocked stay `blocked`, and a stack whose plan had no changes and needed no new plan stays `noop`, and the pull request gets one comment that lists the stacks applied and not applied and the [locks](#locks) it keeps. The server also reads the pull request before each wave, the first included, and before it retries a failed dispatch, so a missed `closed` webhook, or one handled while the apply was starting, stops the run too, with or without a [layer 4](/configuration/environments-and-authorization#layer-4) protection rule.

<Screenshot
  name="ui-run-waves"
  alt="A run page in the web UI for a failed apply of PR #42: wave 0 with both VPC stacks applied, wave 1 with stacks/prod/eks failed and stacks/staging/eks applied, and wave 2 with stacks/prod/apps blocked and not dispatched."
  :width="880"
  :height="710"
  caption="The run page of the web UI, with sample data: stacks/prod/eks failed in wave 1, so stacks/prod/apps is blocked and wave 2 was never dispatched. The PR keeps its locks."
/>

With `apply.from_plan: true`, the default, the apply job applies the saved plan file. If the artifact has expired, the CLI re-plans and refuses to apply unless the new plan's resource-address set matches the recorded one. A re-plan of a [plan variant](/reference/github-app#plan-variants) is made with the same `-replace` or `-refresh-only`, and a refresh-only plan's set holds the resources it found changed outside Terraform or OpenTofu. An artifact that was never uploaded does not reach this fallback: the [apply gate](#apply-gate) refuses the stack first. Once the tool has run, the job reads the stack's [resource list](./concepts#resources) from its state and reports it with the result.

Every plan of a pull request reads the outputs of the stacks it depends on as their last apply left them. When the plan of a stack in the run changes outputs, the stacks after it in the run, over `depends_on` and `reads_state`, would apply values read before it applied. The server marks each of them when the run starts, with the stacks it follows in the row's `replan_after`, and keeps it `planned` even when its plan is empty. Its apply job plans it again once those stacks have applied, whatever `apply.from_plan` says:

- The new plan is complete and changes nothing: nothing is applied, no apply hook runs, and the stack is recorded as `noop`, which the `stackorder/apply` check counts as done and which does not make other pull requests' plans of the stack [stale](#stale-plans).
- The new plan makes the same resource and output changes, invokes the same actions and defers the same data source reads, with the same configuration, as the reviewed plan, with the same planned values and, where the provider reports no resource identity, destroys the same objects: it is applied.
- Otherwise, including a plan Terraform did not complete, such as one with deferred changes, the job refuses with exit 3 and "the plan of stacks/prod/eks changed after stacks/prod/vpc applied and changed outputs; review the new plan and apply again", and reports the new plan's summary and text, which the stack's `stackorder/apply` check and the sticky comment show. Its dependents are blocked, the run fails and, in `before_merge` mode, the pull request keeps its locks. Comment `stackorder plan`, review the new plans, which now read the applied outputs, and comment `stackorder apply`, which applies the stacks not applied yet. In `on_merge` mode, see [Plan changed after an earlier wave](/operations/troubleshooting#replan-after).

Stacks after predecessors whose plans change no outputs apply their saved plans as before. Only predecessors the run applies, or an earlier apply of the same commit applied, count: a stack a subset apply leaves out, and no earlier apply applied, changes no outputs in it. So `stackorder apply` again without a new plan plans a refused stack again and refuses it again; after `stackorder plan`, its new plan already reads the applied outputs and is applied. An earlier apply counts only while the newest plan of the stack it applied still changes outputs, so after a `stackorder plan` of only that stack, plan the stacks after it again too before applying them. Consumers in other repositories are outside the run's waves.

### Tool version {#tool-version}

The scanner picks the version each stack plans with, in this order, and puts it in the stack's matrix entry:

1. `tool_version` in the stack's [`.stackorder.yaml`](/configuration/stack-yaml);
2. `tool_version` in the root [`stackorder.yaml`](/configuration/stackorder-yaml#top-level);
3. the nearest version file: in the stack directory, then in each parent up to the repository root, `.terraform-version` (`.opentofu-version` for a `tofu` stack) comes first and then the `terraform` (`opentofu`) line of an asdf `.tool-versions`; a `.tool-versions` without that line is passed over. A file that says `latest` or `latest-allowed` names no version and hides the files above it, and so does one naming anything else that is not a version, such as `latest:^1.9`, with a warning;
4. the `required_version` of the stack's root module, every `terraform` block of the configuration files the stack's tool loads, as the newest release that satisfies all of them, written as the semver range `hashicorp/setup-terraform` and `opentofu/setup-opentofu` install from: `">= 1.11"` becomes `>=1.11.0`, `"~> 1.9.0"` `>=1.9.0 <1.10.0`, `"~> 1.9"` `>=1.9.0 <2.0.0`, `"1.9.2"` `1.9.2`, `"!= 1.9.3"` `<1.9.3 || >1.9.3`, and a comma or a second `required_version` intersects. An override file that sets `required_version` replaces the others, as in Terraform. A constraint that cannot be written as a range, such as `~>` with a pre-release, or one that is not a literal string, is left out of the range, with a warning, and the others still make it;
5. the reusable workflow's `tool-version` input, `latest` by default.

So a stack whose `versions.tf` says `required_version = "~> 1.9.0"`, or whose directory holds a `.terraform-version` of `1.9.8`, plans with that version without repeating it in `tool_version`. The graph's stack node names the file the version comes from in `tool_version_source`, and the CLI's step summary shows it next to **Tool:**. A configured `tool_version` still wins, and the scan, [`stackorder validate`](/reference/cli#validate) and the plan job warn when it differs from the stack's version file or, being an exact release, does not satisfy its `required_version`; the plan job also warns when the binary it runs does not satisfy `required_version`. A change to a version file in a parent of a stack directory affects, with the reason `watch_path`, the stacks that configure no `tool_version` and whose version it can change, those for which no version file nearer the stack takes precedence, even one that says `latest`. The stack node names that nearest version file in `version_file`.

Each plan job installs the version in its matrix entry, or the reusable workflow's `tool-version` input when the entry has none, and reports the exact version it ran. The server records it with the plan, and the run page shows it. An apply installs that recorded version, whatever `tool_version` or `tool-version` says by then, because Terraform and OpenTofu refuse a plan file another version wrote. So a release published between the plan and the apply, or a `tool_version` changed on the default branch meanwhile, does not make the saved plan unusable. An apply that plans again, after an expired artifact, with `apply.from_plan: false` or after earlier stacks changed outputs, runs the recorded version too. If that release can no longer be installed, the apply job fails in its setup step, also with `apply.from_plan: false`; comment `stackorder plan` to plan with a release that installs, or, after an `on_merge` merge, apply the remaining stacks with a manual run as in [Plan made by another tool version](/operations/troubleshooting#tool-version). A plan recorded by a server older than v0.8.0 carries no version, and its apply installs the configured one, as does an apply wave that a replica of the older release dispatches during a rolling upgrade.

Before it reads a saved plan, `stackorder apply` compares the tool and version it runs with the recorded ones and [refuses](/operations/troubleshooting#tool-version) with exit 3 when they differ, so a workflow that installs another version gets a refusal that names both instead of the tool's error.

A floating version, such as `latest`, `"1.9"` or a range taken from `required_version`, is resolved by each plan job when it starts, so two plans of one run can use different releases when one is published while the run waits for a free runner. Each stack's apply still runs the version of its own plan. Pin an exact version, such as `tool_version: "1.10.6"` or a `.terraform-version` of `1.10.6`, so plans are reproducible.

### Locks {#locks}

A stack lock is an orchestration lock in Postgres, separate from the S3 state lock. The server takes locks on every stack an apply leaves `planned`, later waves included, before it dispatches wave 0, so a stack of a later wave that a failure stops from being dispatched keeps its lock; a stack recorded as [`noop`](#run-states) when the apply starts takes none. It releases them when the PR merges (`before_merge`) or when the run completes (`on_merge` and manual runs).

Plans on a locked stack still run, with a warning on the check, and become [stale](#stale-plans) once the apply that holds the lock succeeds. Scheduled drift checks skip a locked stack, and a drift result whose run predates a successful apply of the stack is not recorded as drift; see [Stacks Stackorder applied](/configuration/drift#applied). A PR closed without merging after an apply keeps its locks and gets a warning comment, because the default branch no longer matches what is deployed, and a daily reminder at 08:00 UTC while its locks are more than a day old. The comment lists apart the locked stacks no apply of the PR dispatched or ran, which the PR did not change. When the close [stops a running apply](#waves), the server releases at once the run's own locks on the stacks it had not dispatched and no earlier apply of the PR reached, audited as `unlock` with `details.via` `closed`; the stacks of a dispatch GitHub had not accepted keep their locks until the reconcile job finds no workflow run for it, a minute or more later. The comment comes when the run ends. A `stackorder unlock` comment, the UI, or `stackorder unlock` with an API key releases them; a person needs the same [authorization as for an apply](/configuration/environments-and-authorization#layer-1) of each stack, and a comment keeps, and names, the locks of the stacks its author may not apply.

### Stale plans {#stale-plans}

A saved plan records the state it was made against, so it no longer applies once anything else has applied the stack. When an apply of another pull request, an `on_merge` apply of another merge or a manual run applies a stack successfully, every open pull request whose plan of that stack started before the apply finished is out of date. The plan's start counts, not its end, so a plan that was running while the other apply finished is out of date too. The pull request's own applies do not count, and neither do propagated stacks, or stacks the pull request already applied, that the apply would skip as `noop`; with [`apply.skip_empty_plans`](/configuration/stackorder-yaml#apply) the empty plan of any other stack still counts, since it alone shows that the stack needs no apply. There is one more exception: a no-op plan of a stack the pull request [keeps affected](#pr-lifecycle) as `applied` that started before an earlier apply of the pull request finished, as when a revert is pushed while that apply runs, may not undo what the apply changed, so apply gate layer 3 refuses the stack until `stackorder plan` plans it again. With [`apply.skip_empty_plans`](/configuration/stackorder-yaml#apply) the same holds for the no-op plan of any affected stack that an earlier apply of the pull request still deploys, or finished deploying after that plan's run was created.

The server re-renders those pull requests at once: the stack's `stackorder/plan: <stack>` check becomes "Stale: applied by #41" with the `action_required` conclusion, the `stackorder/plan` roll-up needs action too, so a required plan check stops the merge, and the sticky comment lists the stacks with the apply that overtook each one. Apply gate layer 3 refuses those stacks, in both apply modes, before any lock is taken. Plan them again with `stackorder plan <stack…>`, after updating the branch from the default branch if it does not contain the other change; a new push re-plans as well. A pull request already merged in `on_merge` mode cannot be planned again, and the refused apply applied none of its stacks: the refusal names a manual run, `stackorder apply --local`, from the default branch (see [stale plans](/operations/troubleshooting#stale-plan)).

### Drift

On `drift.schedule`, the server dispatches `mode: drift` per stack, staggered across the hour, at the head of the default branch, under the environment `default` and with the plan role. The CLI runs `plan -detailed-exitcode`. Exit code 2 marks the stack drifted and records the summary; the server can open or update one GitHub issue per stack. The job also reports the stack's [resource list](./concepts#resources), read from its state after the plan. See [Drift detection](/configuration/drift).

## Pull request lifecycle {#pr-lifecycle}

This is `before_merge` mode, the default. Applies happen on the PR, and the PR merges once every wave is green. The plan workflow is `stackorder-plan.yml`; the run workflow is `stackorder-run.yml`.

```mermaid
sequenceDiagram
  actor Dev as Engineer
  participant GH as GitHub
  participant Plan as Plan workflow
  participant S as Stackorder server
  participant Run as Run workflow
  Dev->>GH: Push to the pull request
  GH->>Plan: pull_request event
  Plan->>S: resolve posts the graph and changed paths
  S-->>Plan: affected stacks, waves and plan matrix
  Plan->>S: one plan result per stack
  S->>GH: check runs and the sticky PR comment
  Dev->>GH: Approve, and comment "stackorder apply" or write it in the approving review
  GH->>S: issue_comment or pull_request_review webhook
  alt the apply gate refuses
    S->>GH: comment naming the failing layer and the reason
  else the apply gate passes
    S->>S: take locks on every stack it leaves planned
    S->>GH: apply comment under the command, edited as each wave runs
    loop each wave, in order
      S->>Run: workflow_dispatch, mode apply, wave n
      Note over Run: one job per stack, under its GitHub environment
      Run->>S: apply result per stack
      break a stack failed
        S->>GH: dependents blocked, stackorder/apply red, locks held
        S->>GH: reply naming the failed stack
      end
    end
    S->>GH: stackorder/apply green and a reply under the apply comment
    Dev->>GH: Merge the pull request once stackorder/apply is green
    GH->>S: pull_request closed, locks released
  end
```

The resolve job posts the repository's graph for the commit. The server answers with the affected stacks, and the plan matrix fans out one job per stack. After approval, the server takes stack locks and dispatches `stackorder-run.yml` per wave. A red wave blocks its dependents and stops the run. Once every affected stack is applied, in one apply or across several subset applies, the `stackorder/apply` check turns green, so the PR can merge. Wait for it before merging: the merge releases the PR's locks, so the jobs of a wave not yet dispatched would refuse to apply.

A stack the PR has applied stays in every later plan of the PR, with the reason `applied`, as long as the PR holds its lock, even when a later commit reverts its files: its plan then shows what undoing the apply takes, and `stackorder/apply` waits for that plan to be applied, so the PR cannot merge with a change deployed that the default branch does not get. A stack whose apply failed or vanished counts too, since nobody knows how far it got, and so does one an apply still in progress has not reported on yet; one that was blocked, skipped or `noop` does not. When the head commit no longer has such a stack, for example because the PR deleted its directory, nothing can plan it: the resolve check warns, the sticky comment says so, and `stackorder/apply` fails with the title `Not planned: <stack>, which this pull request applied`. Restore the stack and push, or destroy its resources and release its lock with `stackorder unlock <stack>`, which renders the checks again. Releasing the lock of a stack also drops it from the PR's next plans.

The sticky comment holds the plans of the head commit. An apply does not rewrite it, apart from its list of applies, which links each apply's own comment, and the new plans of stacks an apply [planned again](#waves) and refused, each shown until a later apply that does not skip the stack, or a new plan of the stack. Each apply of a pull request gets one comment, posted under its command, or after the merge in `on_merge` mode, and edited as the waves run: it shows the current wave, the pending environment approvals and a row per stack. When the apply succeeds or fails, the App replies with the result.

In `on_merge` mode the gate runs when the PR merges, and the waves apply the merged commit. Branch protection and required reviews then gate the merge itself.

## Run states {#run-states}

A run moves through these states. `superseded` is reachable from any non-terminal state when a new head SHA arrives for the same PR. `cancelled` is reachable from `pending`, `planning`, `planned` and `applying` when someone [cancels the run](/operations/troubleshooting#cancel-run), with `stackorder cancel`, [`POST /v1/runs/{id}/cancel`](/reference/api#cancel) or the run page, or cancels its workflow run in GitHub. A plan or drift run that reached `planned` has finished and cannot be cancelled.

```mermaid
stateDiagram-v2
  direction LR
  [*] --> pending
  pending --> planning
  planning --> planned
  planned --> applying
  applying --> applied
  planning --> failed
  applying --> failed
  pending --> unconfirmed
  planning --> unconfirmed
  pending --> superseded
  planning --> superseded
  planned --> superseded
  applying --> superseded
  pending --> cancelled
  planning --> cancelled
  planned --> cancelled
  applying --> cancelled
```

Each stack in a run has its own status:

| Stack status | Meaning |
| --- | --- |
| `pending`, `planning`, `planned`, `applying`, `applied` | The normal path. |
| `failed` | The plan or apply failed. |
| `blocked` | A transitive `depends_on` or `reads_state` predecessor failed. |
| `noop` | A propagated stack, or one an earlier apply of the pull request [applied](#pr-lifecycle) and the head commit no longer changes, with nothing to apply: its pull request plan is empty and no stack before it in the run changes outputs, so it is not dispatched, or its apply job [planned it again](#waves) after such a stack applied and the new plan is empty. A stack the pull request changes is `noop` only in that last case, unless [`apply.skip_empty_plans`](/configuration/stackorder-yaml#apply) is on: then any affected stack whose plan is empty, with no stack before it in the run changing outputs, is `noop`. A stack recorded as `noop` when the apply starts is not locked; one its apply job planned again keeps the lock it took. |
| `unconfirmed` | The CLI reported without a confirmed round trip to the server. |
| `unknown` | The job vanished, for example because the runner died mid-apply. |
| `skipped` | The requester named a subset that excludes the stack. |
| `cancelled` | The run was cancelled before the stack's apply job applied anything, or before its plan finished, so nothing was applied or planned for it. |

A run is `planned` when every stack is `planned`, `noop` or `skipped`, and `applied` when every stack is `applied`, `noop` or `skipped`. It is `failed` when any stack is `failed` or `blocked` and no stack is still running. It is `cancelled` when someone cancelled it, or when one of its workflow runs was cancelled in GitHub, even after every stack it carried had started; a cancelled apply still waits for the stacks that were applying to report before it posts its reply and settles its locks. `cancelled` is a new value of `/v1`: API clients that switch on run or stack statuses must accept it.

In `before_merge` mode the `stackorder/apply` check of a pull request rolls up every apply of the head commit, not one run. Each stack planned at that commit takes its status from the newest apply at the commit that did not skip it, so the stacks of several subset applies add up. The check passes only when every one of them is `applied` or `noop` in an apply; a propagated stack with an empty plan still needs an apply to record it as `noop`. With [`apply.skip_empty_plans`](/configuration/stackorder-yaml#apply), a head commit whose affected stacks all plan no changes, with no failed named check, passes the check without an apply, titled `Nothing to apply: every plan is empty`; a push plans again and re-renders it, a plan the default branch made [out of date](/configuration/stackorder-yaml#apply) fails it, and an empty plan taken while an earlier apply of the pull request was still running keeps it pending. The check waits until the plan jobs that reported those plans have succeeded, as [gate layer 3](#apply-gate) does, and an empty plan another apply overtook is [stale](#stale-plans). After an apply of the head commit failed, or was cancelled and the stacks it was applying finished, empty plans of a plan run created after that pass the check again. A later plan of the head commit that finds changes, or whose named check fails, turns the check back to `action_required` until an apply. While a stack is still not applied, and nothing failed, the check completes as `action_required`, which branch protection does not accept, with a title such as `Applied 1 of 3 stacks; 2 not applied: stacks/prod/eks, stacks/prod/apps` and the command that applies the rest. A bare `stackorder apply` after a subset apply applies only the stacks not applied yet. The apply comment and the run page still show each run's own result, with the stacks outside its subset as `skipped`.

## Failure handling {#failure-handling}

| Failure | Behaviour |
| --- | --- |
| Plan fails on one stack | Other stacks continue; the roll-up check is red; apply is refused until it is fixed. |
| A pull request's plan job ends without reporting | A step before the CLI failed, such as checkout, the tool setup or the AWS credentials, or the runner was lost. When the pull request's workflow run completes, each stack that did not report becomes `unknown` and the run fails with a warning naming the workflow run, so `stackorder/plan` completes instead of staying in progress. Re-run the stack's check, comment `stackorder plan`, re-run all jobs or push to plan again. See [Plan job ended without reporting](/operations/troubleshooting#plan-unreported). |
| Apply fails in wave n | Unrelated stacks in wave n finish; dependents are blocked; the run fails; locks are held. |
| Pull request closed without merging during an apply | Dispatched stacks finish, with a dispatch request already on its way to GitHub; no further stack is dispatched; the run fails if a stack failed, was blocked or ended `unknown` or `unconfirmed`, or a stack it still had to run was never dispatched; the run's own locks on stacks no apply of the PR reached are released, the others are held, including a lock an earlier apply of the PR left on a stack this run does not include; one comment lists what was and was not applied. See [Locks after a closed PR](/operations/troubleshooting#locks-after-close). |
| Server unreachable during plan | The CLI computes the affected set locally, plans, and sets a neutral `unconfirmed` check with `GITHUB_TOKEN`; apply is refused. A stack that reads [shared outputs](/configuration/outputs#consumer) fails its plan instead, since its provider needs the server. |
| Server unreachable during apply | The CLI cannot confirm the lock and refuses to apply (fail closed). |
| Webhook lost | Every minute the server reconciles open dispatches with GitHub: it resends dispatches GitHub never accepted and no workflow run picked up, binds workflow runs by their title, and marks stacks `unknown` whose dispatch no workflow run picked up within 30 minutes or whose workflow run ended without reporting. It does the same for a pull request's plan run older than two minutes once GitHub reports its workflow run completed or no longer has it, and closes a plan the server started for a comment or a re-run that has no dispatch left open after two minutes, marking its unfinished stacks `unknown`. The CLI's result call is the source of truth. |
| Runner dies mid-apply | The stack is marked `unknown`; the S3 lock is left as is; a human runs `stackorder unlock --force-state`. A runner lost during a pull request's plan leaves its stack `unknown` the same way, with no lock to release. |
| Head SHA changes after plan | Plans are invalidated, `stackorder apply` refuses, and the new push re-plans. |
| Another pull request or a manual run applied a stack after this plan started | The plan check and roll-up need action, the sticky comment says which apply overtook the plan, and the apply gate refuses the stack until it is planned again. See [stale plans](#stale-plans). |

[Troubleshooting](/operations/troubleshooting) turns each row into symptoms and fixes.
