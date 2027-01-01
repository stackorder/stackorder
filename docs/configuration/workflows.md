---
description: 'The two GitHub Actions workflow files Stackorder needs, stackorder-plan.yml and stackorder-run.yml: triggers, inputs, AWS roles, permissions and hooks.'
---

# Workflows

A repository has two workflow files. Each is a short wrapper that calls a reusable workflow from `stackorder/actions`. The plan workflow runs on every pull request push; the run workflow runs only when the server dispatches it.

## `stackorder-plan.yml` {#plan}

```yaml
name: stackorder plan
on:
  pull_request:
    types: [opened, synchronize, reopened]
concurrency:
  group: stackorder-plan-${{ github.event.pull_request.number }}
  cancel-in-progress: true
jobs:
  plan:
    permissions:
      id-token: write
      contents: read
      actions: read
      checks: write
      pull-requests: read
    uses: stackorder/actions/.github/workflows/plan.yml@v1
    with:
      server-url: ${{ vars.STACKORDER_SERVER_URL }}
      aws-role-arn: arn:aws:iam::123456789012:role/stackorder-plan
      tool: tofu
```

- **Trigger.** `pull_request` on `opened`, `synchronize` and `reopened`. Plans never wait for the server: GitHub starts them.
- **Concurrency.** One group per PR with `cancel-in-progress: true`, so a new push cancels the plan of the previous one. A cancelled plan that held the state lock can leave it behind; see [Cancelling a job](#cancel).
- **Jobs.** The reusable `plan.yml` runs a `resolve` job, which checks out the full history, scans the repository, posts the graph and gets the matrix back, and a `plan` job with one matrix entry per affected stack, which checks out the entry's `sha`. Plan jobs declare no `environment`, so planning is never held behind an environment's reviewers. For a pull request from a fork it runs neither; see [Fork pull requests](#forks).

### Validating the configuration {#validate}

The reusable `plan.yml` has no step for [`stackorder validate`](/reference/cli#validate). To have each configuration problem annotated on the pull request's files, add a job of your own beside `plan` in `stackorder-plan.yml`:

```yaml
  validate:
    runs-on: ubuntu-latest
    permissions:
      contents: read
    steps:
      - uses: actions/checkout@v5
      - uses: stackorder/actions/setup@v1
      - run: stackorder validate
```

It needs no server and no credentials. Pin `setup`'s `version` to the `stackorder-version` the plan job uses, if it pins one.

### The default-branch graph {#default-graph}

The server's picture of the default branch — the stack lists, the overview counts, which stacks are removed, and what drift checks and cross-repository plans schedule — comes from the graph of the default branch. A merged pull request that had a plan run moves it, but a direct push to the default branch, or a merge of a pull request that had no plan, leaves it stale until the next planned merge.

To keep it current, the `resolve` job records the graph it scans as the default-branch graph when it runs on a push to the default branch (`PUT /v1/repos/{owner}/{repo}/default-graph`; see the [API reference](/reference/api#default-graph)). The server accepts it only from a `push` token whose ref is the default branch and whose commit is still the branch head, so an out-of-order or force push cannot record a stale graph.

Triggering the plan workflow on such a push is a change to `stackorder/actions` and is not yet released; until then only merges move the default-branch graph, as before. A repository on an older `stackorder/actions` keeps working unchanged. When the trigger ships, add a `push` trigger on the default branch to `stackorder-plan.yml`:

```yaml
on:
  pull_request:
    types: [opened, synchronize, reopened]
  push:
    branches: [main]
```

The push job needs the `resolve` job's permissions (`id-token: write`, `contents: read`). It plans nothing and dispatches nothing; it only records the graph.

## `stackorder-run.yml` {#run}

```yaml
name: stackorder run
run-name: stackorder ${{ inputs.mode }} ${{ inputs.run_id }} wave ${{ inputs.wave }}
on:
  workflow_dispatch:
    inputs:
      run_id: { type: string, required: true }
      mode: { type: string, required: true }
      wave: { type: string, required: false }
      sha: { type: string, required: false }
      stacks: { type: string, required: true }
jobs:
  run:
    permissions:
      id-token: write
      contents: read
      actions: read
      checks: write
    uses: stackorder/actions/.github/workflows/run.yml@v1
    with:
      server-url: ${{ vars.STACKORDER_SERVER_URL }}
      run-id: ${{ inputs.run_id }}
      mode: ${{ inputs.mode }}
      wave: ${{ inputs.wave }}
      sha: ${{ inputs.sha }}
      stacks: ${{ inputs.stacks }}
      aws-plan-role-arn: arn:aws:iam::123456789012:role/stackorder-plan
      aws-role-arn-map: '{"stacks/prod/": "arn:aws:iam::123456789012:role/stackorder-apply-prod", "stacks/staging/": "arn:aws:iam::123456789012:role/stackorder-apply-staging"}'
```

The server dispatches this workflow by its file name, `stackorder-run.yml`, on the default branch, so keep that name and keep the file on the default branch. It sends all five inputs, `run_id`, `mode`, `wave`, `sha` and `stacks`, so the file must declare all five: GitHub refuses a dispatch with an input the workflow does not declare, and the server then records a warning on the run naming the inputs it expects.

The `run-name` line matters. The server recognises the workflow runs it dispatched by their title, `stackorder <mode> <run id> wave <n>`, and binds each one to its dispatch as soon as GitHub reports it. Without it, a dispatch is bound only when one of its jobs first calls the server, which is too late in two cases:

- An App registered as a [deployment protection rule](/configuration/environments-and-authorization#layer-4) rejects the deployment, because GitHub asks it before any job has run.
- A dispatch that no job has called within 30 minutes, such as an apply waiting for an environment's reviewers, is taken for lost: its stacks become `unknown` and the run gets the warning `workflow run not found`.

The file has no `concurrency` group and is never cancelled in progress. Inside `run.yml`, each stack's job joins the concurrency group `stackorder-stack-<key>` without `cancel-in-progress`; keep your own concurrency groups clear of that prefix. The group orders the jobs the server dispatches for one stack, its plans, applies and drift checks, so that they run one at a time. From `stackorder/actions` v1.4.0 it sets `queue: max`: up to 100 jobs wait in the group, in the order they were queued, and a later job no longer replaces one already waiting. With v1.3.2 or earlier GitHub keeps one job waiting and a newer one cancels it, so a `stackorder plan` comment or a re-run queued behind a running job of the stack cancels an apply job waiting for its turn, and the stack becomes `unknown`. Either way the server dispatches no [drift check](/configuration/drift#applied) for a locked stack. GitHub Enterprise Server documents no `queue` key up to 3.23, and a workflow with a key GitHub does not know is refused as a whole; on a server that refuses it, call `run.yml` at `v1.3.2`.

The group does not cover pull request plans: `stackorder-plan.yml` runs them in the caller's `stackorder-plan-<number>` group, so a plan of one pull request can run while another's apply holds the stack's state lock. Every plan, apply and drift job waits for the state lock instead; see [Waiting for the state lock](#state-lock).

| Dispatch input | Meaning |
| --- | --- |
| `run_id` | The Stackorder run id, a UUID. |
| `mode` | `plan`, `apply` or `drift`. Any other value fails the job before checkout. |
| `wave` | The wave index this dispatch covers, `0` for plan and drift dispatches. |
| `sha` | The commit the run is for, which each job checks out: the pull request head for a pull request's plans and `before_merge` applies, the merge commit for an `on_merge` apply, the head of the default branch for drift checks and cross-repository plans. |
| `stacks` | A JSON array of [matrix entries](/reference/actions#matrix-entry), one per stack. Each entry carries the stack's key, directory and instance, its GitHub environment, tool and, for applies, the workflow run and artifact that hold its plan file. |

### Which environment and role a job gets {#environments}

| Mode | Dispatched for | Environment | AWS role |
| --- | --- | --- | --- |
| `apply` | A `stackorder apply` comment, a merge in `on_merge` mode | The stack's environment: from its instance override or `.stackorder.yaml`, else the `environments` map, else its instance name, else `default` | The first match in `aws-role-arn-map` (exact key, then `:instance`, then the longest prefix), else `aws-role-arn` |
| `plan` | A `stackorder plan` comment, a re-run from the UI or the checks tab, a cross-repository plan | Always `default` | `aws-plan-role-arn`, else `aws-role-arn` |
| `drift` | The drift schedule | Always `default` | `aws-plan-role-arn`, else `aws-role-arn` |

An apply is dispatched once per wave and environment, at most `apply.max_parallel` stacks per dispatch, and a plan or drift dispatch is split the same way to stay within GitHub's limits (see [Large repositories](#large-repositories)). Each job declares `environment: ${{ matrix.environment }}`, so that environment's protection rules gate the job and its OIDC token carries `environment:<name>` in its subject. Plan and drift dispatches run under `default` so that an environment with required reviewers never holds a read-only job, and so that the plan role's trust policy covers them: see [Security hardening](/operations/security-hardening#trust-policies).

### Routing results {#results}

The server reports runs to pull requests, checks, the [drift issues](/configuration/drift#where) when they are on, its UI and API and its [metrics](/reference/metrics). None of these sends a failed apply, or a stack that drifted, to a chat channel or an incident tool, and GitHub's own notice of a failed workflow run goes to the run's actor, which for a dispatch is the App, so it reaches nobody. Drift never fails a job, so a caller job with `if: failure()` does not see it either.

From `stackorder/actions` v1.5.0, `run.yml` has [outputs](/reference/actions#run-yml-outputs) that say what each stack's job did. A job of your own in `stackorder-run.yml` reads them and sends them on, whether or not the run belongs to a pull request and whether or not drift issues are on:

```yaml
  notify:
    needs: run
    if: always() && (needs.run.outputs.failed != 'false' || needs.run.outputs.drifted == 'true')
    runs-on: ubuntu-latest
    permissions: {}
    steps:
      - env:
          WEBHOOK_URL: ${{ secrets.ACME_ALERTS_WEBHOOK }}
          TEXT: "stackorder ${{ inputs.mode }} in ${{ github.repository }}: failed ${{ needs.run.outputs.failed-stacks }}, drifted ${{ needs.run.outputs.drifted-stacks }}, ${{ needs.run.outputs.run-url }}"
        run: |
          jq -n --arg text "$TEXT" '{text: $text}' | curl -fsS -X POST -H 'Content-Type: application/json' -d @- "$WEBHOOK_URL"
```

Add it under `jobs:`, next to `run`. `always()` makes it run after a failed or cancelled `run` job, and `failed != 'false'` also notifies when the outputs are empty because the `results` job of `run.yml` did not finish, or because `run.yml` is older than v1.5.0. For PagerDuty or Opsgenie, send the same text, or the `results` array, to their events API instead; `fromJSON(needs.run.outputs.results)` reads single entries in an expression. Destinations and their secrets stay in the repository's workflow and secrets: the server makes no outbound call for them (see [Network](/reference/server-configuration#network)).

A stack is `failed` when its job failed or was cancelled, and also when its job left no result, which `results` reports as `outcome: unknown`: a job cancelled while it waited for an environment's reviewers, or one that never started because the `version` job failed. After a re-run of the failed jobs, or of one job, the jobs the re-run leaves alone keep their earlier results. A job it re-ran starts by marking its stack `unknown`, so one that dies after it started does not keep an older result, unless that mark could not be uploaded either; one rejected at its environment's review before its first step ran nothing and keeps it. When the re-run failed but every result says `success`, those older results are reported `unknown` instead. After a re-run of all jobs, only results of the new attempt count, and a stack whose job left none is `unknown`. Plan dispatches report too, so the same job hears about a failed `stackorder plan` comment or cross-repository plan; filter on `inputs.mode` to notify only for applies or drift checks. A manual apply with `stackorder apply --local` runs where the command runs, not in `stackorder-run.yml`, so it never reaches this job.

## Large repositories {#large-repositories}

GitHub Actions sets two limits that a change to a widely used module can reach in a repository with a few hundred stacks:

- a matrix generates at most 256 jobs in one workflow run;
- the inputs of one `workflow_dispatch` take at most 65,535 characters in all.

Stackorder stays within them as follows.

- **Dispatches of `stackorder-run.yml`.** The server splits every plan, drift and apply dispatch, in stack key order, into chunks of at most 256 stacks whose `stacks` input stays within 60,000 characters, which leaves room for `run_id`, `mode`, `wave` and `sha`. An apply chunk also holds at most [`apply.max_parallel`](./stackorder-yaml#apply) stacks; values above 256 act as 256. A plan entry for a key such as `stacks/prod/eu-west-1/network` takes about 220 characters, and two more for each further character of the key, so 256 plan entries fit in one dispatch only while keys stay under about 35 characters. An apply entry, which also names its plan's workflow run and artifact, takes about 360 characters for that key, so an apply chunk holds at most about 165 such stacks, however high `apply.max_parallel` is set. A `stackorder plan` comment of any size therefore starts several workflow runs, each a chunk of the plan. If GitHub refuses one chunk after accepting another, the run fails and the stacks of the refused chunk stay unplanned: `stackorder/plan` fails, an apply of the whole pull request is refused, and a bare `stackorder plan` plans them again.
- **Pull request plans in `stackorder-plan.yml`.** The `plan` job expands the matrix the `resolve` job writes in one workflow run, so it cannot plan more than 256 stacks. When a commit affects more, the server fails the plan run and the `stackorder/resolve` and `stackorder/plan` checks with the count and the limit, and the sticky comment says the same, instead of leaving GitHub to refuse the matrix. Comment `stackorder plan` to have the server plan every affected stack through `stackorder-run.yml` in chunks, as above, or split the pull request; `stackorder/plan` stays failed, and an apply of the whole pull request is refused, until every refused stack has a plan. Without a server, `resolve` fails the same way and posts a failed `stackorder/resolve` check.

Two settings bound how much of this runs at once, and they are not the same:

| Setting | Where | Bounds |
| --- | --- | --- |
| `max-parallel` | The caller's `stackorder-plan.yml` and `stackorder-run.yml` | The jobs of one workflow run that run at once. Several chunks of one plan or wave run side by side, each up to this many jobs. |
| `apply.max_parallel` | `stackorder.yaml` | The stacks in one apply dispatch, so the size of one workflow run and, for an environment with required reviewers, what one approval covers. |

Two limits outside Stackorder apply as well:

- **Concurrent jobs.** GitHub caps the jobs that run at once across the account or organization, by plan, for GitHub-hosted runners. Jobs above it queue; they do not fail. Self-hosted runners are bounded by the runners available.
- **The installation's GitHub API budget.** The server creates and updates a `stackorder/plan: <key>` check for every stack and reads the jobs of a workflow run to tell apart chunks that share its title, so the requests grow with the number of stacks a change plans. Watch `stackorder_github_rate_limit_remaining` (see [Metrics](/reference/metrics)) when changes regularly affect hundreds of stacks.

For a repository with 500 or more stacks, such as `acme/infrastructure`:

- keep shared modules versioned, or split them into narrower modules, so that one change affects fewer stacks; a pull request that affects more than 256 still has to be planned by comment;
- set `max-parallel` in both caller workflows to what the account's concurrent-job limit and your state backend tolerate, remembering that several chunks run side by side;
- leave `apply.max_parallel` at its default, or raise it for environments without required reviewers so that a wave takes fewer workflow runs;
- expect a `stackorder plan` comment of 600 stacks to start three workflow runs of `stackorder-run.yml`.

## Waiting for the state lock {#state-lock}

Terraform and OpenTofu take a stack's state lock for every plan and apply: the `<key>.tflock` object with `use_lockfile`, or the DynamoDB lock item. Jobs Stackorder starts can reach one stack's state at the same time: a pull request plan and an apply of another pull request, plans of two pull requests pushed at about the same time, or a drift check and a pull request plan. `stackorder plan`, `apply` and `drift` therefore wait up to 5 minutes for a lock another job holds before failing. The timeout is set by `state_lock_timeout`, in `stackorder.yaml`, in a stack's `.stackorder.yaml` or for an instance, as a duration or per mode:

```yaml
state_lock_timeout:
  plan: 2m
  apply: 15m        # drift takes the plan value
```

Each mode takes the value of the most specific level that sets it, the instance's, else the stack's, else the root's; in the object form `drift` falls back to `plan`. `0` fails at once on a held lock. `--lock-timeout` on the command overrides the setting for one run. When the wait runs out, the stack fails with the tool's `Error acquiring the state lock`, which names the holder; see [State lock held](/operations/troubleshooting#state-lock-held).

- **`TF_CLI_ARGS`.** A repository that already sets `-lock-timeout` in `TF_CLI_ARGS`, `TF_CLI_ARGS_plan` or `TF_CLI_ARGS_apply`, in the job's environment or through [`env`](./instances#env), keeps its value: the CLI passes no `-lock-timeout` when the variable for the command holds one, since the tool puts those variables before the CLI's arguments and the CLI's value would win. A `-lock` there decides whether the command takes the lock, over `state_lock`: with `-lock=true` the CLI waits as above, and with `-lock=false` the command, an apply included, runs without the lock.
- **Plans without the lock.** `state_lock: false` makes plans and drift checks run with `-lock=false`, so the plan role needs no write access to the state lock, unless `TF_CLI_ARGS` or `TF_CLI_ARGS_plan` sets `-lock=true` (see [Security hardening](/operations/security-hardening#plan-role)). It takes `true`, `false` or `{ plan, drift }` and merges like `state_lock_timeout`. `state_lock` never turns off the lock of an apply, and `state_lock: { apply: false }` is refused. A plan made without the lock can read a state that an apply is replacing at that moment. Terraform and OpenTofu refuse to apply a saved plan whose state has changed since, so the apply job of such a plan fails with `Saved plan is stale` instead of applying it; with `apply.from_plan: false` the apply job plans again under the lock, as it always does. A drift check has no such guard: one made without the lock while a process outside Stackorder writes the state can report drift, or no drift, from that state. Keep `drift: true` for a stack whose state something else writes.

## Cancelling a job {#cancel}

GitHub cancels a job when a newer push supersedes a plan under `cancel-in-progress: true`, when someone cancels the workflow run, and when the job reaches its `timeout-minutes`. The runner then sends `SIGINT` to the running step, `SIGTERM` 7.5 s later, and kills it about 10 s after the first signal. The CLI passes the interrupt on to `terraform` or `tofu` at once, kills the tool if it has not exited after 5 s, reports the result within 3 s, and writes a warning annotation naming the stack; the [CLI reference](/reference/cli#cancel) has the details. From `stackorder/actions` v1.3.2 the composite actions pass the signal on to the CLI: `plan` and `apply` run it as the step's own process, and `drift` forwards the signal to it.

- **Plans.** Terraform and OpenTofu take the state lock during a plan. A plan cancelled by a newer push usually exits in time and releases it, but one still running when the CLI or the runner kills it leaves the `.tflock` object or the DynamoDB lock item behind, and the next plan or drift check of the stack waits out its [lock timeout](#state-lock) and fails with `Error acquiring the state lock`. See [Cancelled job left the state lock](/operations/troubleshooting#cancelled-job).
- **Applies.** Do not cancel a `stackorder-run.yml` run while an apply is in progress. An apply interrupted while it creates resources rarely finishes within the window, so resources can exist without being in state, and the state lock can stay held.

## Reusable workflow inputs {#inputs}

| Input | Workflows | Default | Meaning |
| --- | --- | --- | --- |
| `server-url` | both | required | The server's base URL. The CLI also requests it as the OIDC audience, so it must equal the server's `STACKORDER_OIDC_AUDIENCE`, the base URL by default. |
| `aws-role-arn` | both | empty | The IAM role for stacks that match nothing in `aws-role-arn-map`, and for plan and drift dispatches when `aws-plan-role-arn` is empty. |
| `aws-role-arn-map` | both | empty | A JSON object from key to IAM role ARN. A key is a path prefix (`stacks/prod/`), an exact stack key (`infra/network:production`) or an instance in any directory (`:production`). The exact key wins, then `:instance`, then the longest prefix; a key with `:` is never a prefix. In `run.yml` only apply jobs use it. |
| `aws-plan-role-arn` | `run.yml` | empty | The IAM role for plan and drift dispatches, which run under the `default` environment. |
| `aws-role-session-name` | both | empty | The AWS role session name: a name, or a JSON object with `plan`, `apply` and `drift` keys, `drift` falling back to `plan`; `plan.yml` uses `plan`. Every character outside `[A-Za-z0-9_+=,.@-]` becomes `-` and the name is cut at 64 characters. Empty keeps the credentials action's default, `GitHubActions`. |
| `aws-role-duration-seconds` | both | empty | How long the AWS role session lasts, in seconds, from `900` to `43200`: a number, or a JSON object with `plan`, `apply` and `drift` keys, `drift` falling back to `plan`; `plan.yml` uses `plan`. The role's `MaxSessionDuration` must be at least the value, or the job fails to assume it. Any other value fails the job before it assumes the role. Empty keeps the credentials action's default of one hour. See [Long applies](./instances#session-duration). From `stackorder/actions` v1.6.0. |
| `aws-region` | both | `us-east-1` | The AWS region for the credentials. |
| `tool` | both | `terraform` | `terraform` or `tofu`, for stacks whose matrix entry names no tool. |
| `tool-version` | both | `latest` | The tool version to install, for stacks whose matrix entry pins none: those that set no `tool_version` and declare no version in a version file or `required_version` (see [Tool version](/guide/how-it-works#tool-version)). An apply's matrix entry pins the exact version that made the stack's plan, so this applies to plans and drift checks; see [Tool version](/guide/how-it-works#tool-version). |
| `stackorder-version` | both | `latest` | The `stackorder` CLI release to install: `1.2.3`, `v1.2.3` or `latest`. `plan.yml` resolves `latest` once, in the resolve job. |
| `runner` | both | `ubuntu-latest` | The runner label jobs run on, or a JSON array or object for `runs-on`. |
| `max-parallel` | both | `6` | The most matrix jobs that run at once. |
| `working-directory` | both | `.` | The directory the jobs run the CLI in, relative to the repository root. |
| `base-ref` | `plan.yml` | empty | The ref to diff against; empty uses the pull request base. |
| `stacks` | `plan.yml` | empty | Comma separated stack keys to restrict the plan to. |
| `env` | both | empty | Environment variables that are not secret, as `KEY=VALUE` lines or `KEY<<DELIMITER` multi-line values. See [Provider credentials](#env). |
| `git-app-client-id` | both | empty | The client ID of a GitHub App that can read the module repositories. With the `git-app-private-key` secret, each job fetches git modules from the owner's other private repositories with a read-only installation token. See [Modules in other private repositories](#private-modules). From `stackorder/actions` v1.5.0. |
| `git-repositories` | both | empty | Comma separated repositories of the owner that the App's token covers, such as `terraform-modules,policy-modules`; empty covers every repository the App's installation can read. From `stackorder/actions` v1.5.0. |
| `submodules` | both | `false` | Whether every checkout, the `resolve` job's included, checks out git submodules: `false`, `true` for the submodules of the repository, or `recursive` for theirs too, in any letter case. See [Submodules and Git LFS](#submodules). From `stackorder/actions` v1.6.0. |
| `lfs` | both | `false` | Whether every checkout, the `resolve` job's included, downloads Git LFS objects in place of their pointer files. See [Submodules and Git LFS](#submodules). From `stackorder/actions` v1.6.0. |
| `run-id`, `mode`, `wave`, `sha`, `stacks` | `run.yml` | | The dispatch inputs, passed through. `run-id`, `mode` and `stacks` are required. |

Instances select their apply role with the key forms of `aws-role-arn-map`, name their AWS session with `aws-role-session-name`, and lengthen it with `aws-role-duration-seconds`; see [AWS roles](./instances#aws-roles). When no role applies to a stack, the job logs a notice and skips AWS credentials, which suits self-hosted runners with an instance role. Reading `aws-role-arn-map` needs `jq` on the runner.

Both workflows also declare optional secrets: `env`, for environment variables whose values are secret, in the syntax of the `env` input (see [Provider credentials](#env)), and from `stackorder/actions` v1.5.0 `git-app-private-key`, the private key of the App of `git-app-client-id`, and `git-token`, a token git uses when no App is set (see [Modules in other private repositories](#private-modules)), and from `stackorder/actions` v1.6.0 `checkout-token`, a token every checkout uses in place of the job's `GITHUB_TOKEN` (see [Submodules and Git LFS](#submodules)).

Every job installs the stack's tool with `hashicorp/setup-terraform@v3` or `opentofu/setup-opentofu@v1` (wrapper disabled), sets `STACKORDER_TOOL` to it, installs `stackorder` with the [`setup` action](/reference/actions#setup), and points `TF_PLUGIN_CACHE_DIR` at `$RUNNER_TEMP/terraform-plugin-cache`, which it caches with `actions/cache@v4` (see [Provider plugin cache](#plugin-cache)).

The files above read `server-url` from the Actions variable `STACKORDER_SERVER_URL`. Set it for the organization or the repository. If it is empty, the CLI runs in local mode: plans are `unconfirmed` and applies are refused.

### Provider plugin cache {#plugin-cache}

The plugin cache is keyed on the runner's OS and architecture, the tool and the hash of the stack's `.terraform.lock.hcl` under `working-directory`. From `stackorder/actions` v1.3.2, only an entry with exactly that key is restored, so an entry holds the providers of one lock file and does not grow, and a stack without a lock file is not cached. v1.3.1 and earlier cache every stack, those without a lock file under one shared key, and restore the latest entry with the same prefix when the exact key misses.

Terraform 1.4 and later, and OpenTofu, install a provider from the cache only when the lock file already holds a checksum that matches the cached copy. Cached providers are unpacked, so only an `h1:` checksum for the runner's own platform matches. The cache therefore helps only when the lock file is committed with checksums for every platform that runs `init`, your runners and your workstations:

```sh
terraform providers lock -platform=linux_amd64 -platform=linux_arm64 -platform=darwin_arm64
```

`providers lock` keeps the checksums the file already has and changes nothing if any platform fails, so leave out a platform for which a provider publishes no package. It asks the providers' origin registries; for providers you install from a mirror, add the `-fs-mirror=<dir>` or `-net-mirror=<url>` option that names it. The option applies to every provider of the command, so when some providers come from a mirror and others from a registry, run one command per source and list that source's provider addresses after the options.

A lock file created by `init` on a workstation has `h1:` checksums for that platform only. On a runner of another platform, such as a Linux runner for a lock file created on macOS, `init` then downloads every provider from the registry on each run and adds the runner's checksums to its copy of the file. The CLI notices and writes a warning that names the stack, the platform, the providers and the `providers lock -platform=<platform>` command, with `terraform` or `tofu`, that adds the checksums for that platform; outside Actions it logs the same warning. A lock file created by `init` from a mirror holds only the checksums of the packages it installed, without the registry's `zh:` checksums for other platforms, so on another platform `init` cannot verify the provider it downloads and fails, before the CLI can warn; run `providers lock` for the runner's platform before the stack's next run.

[`stacks.ignore_lockfile`](./stackorder-yaml#stacks) changes only which changes trigger plans; it has no effect on the cache. A repository that cannot commit a lock file, such as one whose stacks run under both Terraform and OpenTofu, gets nothing from the cache. A provider network mirror, or providers installed on self-hosted runners, serves it better than setting `TF_PLUGIN_CACHE_MAY_BREAK_DEPENDENCY_LOCK_FILE`, which lets `init` use cached providers that no checksum vouches for.

## Provider credentials and other environment variables {#env}

AWS credentials come from the OIDC role. A provider that needs another credential, such as a Cloudflare API token, gets it from the `env` secret of the reusable workflows. The [`env` key](./instances#env) of `stackorder.yaml` is not the place: its values are literal and committed to the repository.

The `env` input and the `env` secret take the syntax of `$GITHUB_ENV`: one `KEY=VALUE` per line, or a multi-line value such as a PEM key between `KEY<<DELIMITER` and a line holding only `DELIMITER`. Put values that are not secret, such as an account id or `TF_LOG`, in the input and credentials in the secret. `TF_LOG` output goes to the job log in full, however verbose; the CLI keeps only the last MiB of what a command prints, from which a failure's error text is taken.

```yaml
    with:
      env: |
        CLOUDFLARE_ACCOUNT_ID=0123456789abcdef0123456789abcdef
    secrets:
      env: ${{ secrets.STACKORDER_ENV }}
```

Here the repository secret `STACKORDER_ENV` holds `CLOUDFLARE_API_TOKEN=<token>`, and more lines for more variables.

- **Where they apply.** The plan jobs of `plan.yml` and the jobs of `run.yml` export both, the input first, right after installing `stackorder` and before the AWS credentials step. Every later step sees them: the credentials step, the CLI, Terraform or OpenTofu and the [hooks](#hooks). The `resolve` job never gets them. For a name in both, the secret's value wins, and a variable from a stack's `env` key wins over both for the processes the CLI runs.
- **Masking.** Every line of every value of the secret is registered with `::add-mask::` before anything is exported, so the job log shows `***` instead. Keep values that are not secret in the input: a short value such as `1` or `true` in the secret would be replaced wherever it appears in the log. What the CLI sends to the server is redacted by variable name, not by this mask: give a secret variable a name with a `TOKEN`, `SECRET`, `PASSWORD` or `API_KEY` component, or mark the Terraform variable `sensitive` (see [Secrets](/reference/cli#secrets)).
- **Reserved names.** Names starting with `GITHUB_`, `RUNNER_`, `ACTIONS_`, `STACKORDER_` or `LD_`, and `PATH`, `HOME`, `NODE_OPTIONS`, `BASH_ENV`, `BASHOPTS`, `SHELLOPTS` and `PS4`, are refused in any letter case: they would redirect the runner, the later steps or the CLI. From `stackorder/actions` v1.4.0, the [GitHub provider's variables](#github-provider) `GITHUB_TOKEN`, `GITHUB_OWNER`, `GITHUB_BASE_URL`, `GITHUB_APP_ID`, `GITHUB_APP_INSTALLATION_ID` and `GITHUB_APP_PEM_FILE` are accepted. A reserved name fails the job with an error naming it; a malformed line fails it with the line's number, never its text. Nothing is exported when there is an error. The list guards against mistakes, not against the stack's own code, which runs in the same job.
- **Set later.** When the job assumes a role, the credentials step sets `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`, `AWS_REGION` and `AWS_DEFAULT_REGION` after the export, replacing any of the same name. Without a role the step is skipped and those names keep their `env` values. The job sets `TF_PLUGIN_CACHE_DIR` after the export too. Other `AWS_` variables, such as `AWS_PROFILE`, stay set and change how the AWS SDKs and the S3 backend find credentials.

### Passing the secret {#env-secret}

`secrets: inherit` passes nothing to these workflows. GitHub passes inherited secrets only to a reusable workflow in the caller's own organization or enterprise, and `stackorder/actions` is in the `stackorder` organization, so pass the secret by name as above. The files on this page leave `secrets: inherit` out for that reason.

GitHub also gives a called job that declares a GitHub environment that environment's secret in place of the caller's secret of the same name. The jobs of `run.yml` declare the stack's environment, so an environment secret named `ENV`, when it exists, replaces the whole `env` secret, without merging, for the jobs under that environment: applies under `production` read the `ENV` secret of `production`, and plan and drift dispatches, which run under `default`, read the one of `default`. Plan jobs of `plan.yml` declare no environment and get only what the calling workflow passes.

The environment secret takes effect only for a secret the caller passes, so pass `env` even when `STACKORDER_ENV` is unset. Without it, the job gets an empty `env` secret. This is the runner's observed behaviour, not a guarantee: GitHub's documentation does not cover it.

### What a plan may hold {#env-plans}

A pull request plan runs the pull request's code, and so does a plan the server dispatches for a pull request. That code can read every variable of its job and send it anywhere, and a pull request can edit its own calling workflow to pass any repository or organization secret. Treat provider tokens like the AWS roles:

- Pass plans a read-only token, from a repository secret or the `ENV` secret of `default`. The `ENV` secret of `default` replaces the passed secret for dispatched plans and drift checks, when it exists, so keep it read-only too.
- Keep a token that can change infrastructure only in the `ENV` secret of the environments whose protection rules gate applies. The job gets it after those rules pass. A private repository on GitHub Free has no environment secrets, so keep every token it passes through `env` read-only; see [Personal accounts and GitHub Free](/configuration/environments-and-authorization#free-plan).

A credential read by the provider from its own environment variable, such as `CLOUDFLARE_API_TOKEN`, never reaches the plan file. A credential passed as a Terraform variable through `TF_VAR_` does, unless the variable is [ephemeral](./instances#ephemeral): the saved plan stores the value, the `plan` action uploads the plan file as a workflow artifact that anyone who can read the repository can download, and the apply reuses the plan-time value. Declare such a variable `ephemeral`:

```hcl
variable "cloudflare_api_token" {
  type      = string
  sensitive = true
  ephemeral = true
}

provider "cloudflare" {
  api_token = var.cloudflare_api_token
}
```

The secret then holds `TF_VAR_cloudflare_api_token=<token>`.

### The GitHub provider {#github-provider}

A stack that manages GitHub itself, such as the repositories, teams and branch protection of the `acme` organization with the `integrations/github` provider, gets its credentials from the `env` secret too. The provider reads `GITHUB_TOKEN`, `GITHUB_OWNER` and `GITHUB_BASE_URL` when its `token`, `owner` and `base_url` arguments are not set, and `GITHUB_APP_ID`, `GITHUB_APP_INSTALLATION_ID` and `GITHUB_APP_PEM_FILE`, the contents of the App's private key, for GitHub App authentication. The `env` input and secret accept these six names from `stackorder/actions` v1.4.0, and the [`env` key](./instances#env) accepts them from stackorder v0.8.0.

```yaml
    with:
      env: |
        GITHUB_OWNER=acme
    secrets:
      env: ${{ secrets.STACKORDER_ENV }}
```

Here `STACKORDER_ENV` holds `GITHUB_TOKEN=<token>`, a token that can read what the stacks manage, and the `ENV` secret of the environments that gate applies holds one that can change it, as [above](#env-plans).

The job's own token never reaches the provider: the `resolve`, `plan` and `drift` actions pass their `github-token` input to the CLI as `STACKORDER_GITHUB_TOKEN`, for the fallback checks only, and the CLI removes it from the environment of Terraform, OpenTofu and the hooks; the `apply` action passes none. So the provider gets the same credentials in plan, apply and drift jobs: the ones the `env` input and secret give it, or none. With `stackorder/actions` v1.3.2 or earlier, the `plan` and `drift` actions set `GITHUB_TOKEN` to the job's token, which covers only the calling repository with the job's permissions: a provider without its own `token` read other repositories and the organization's settings with it, and failed with `403` or `404` or planned against what it could see, while the apply job had no `GITHUB_TOKEN` at all.

## Modules in other private repositories {#private-modules}

The scanner and the server never fetch a [module from another repository](./cross-repo#modules), but `init` in the plan, apply and drift jobs does. When the module repository is private, such as `acme/terraform-modules`, the job's `GITHUB_TOKEN` cannot read it, since it covers only the calling repository, and `init` fails with an authentication error; see [Module download failed](/operations/troubleshooting#module-download). From `stackorder/actions` v1.5.0, both reusable workflows take credentials for git, best given as a GitHub App:

1. Create a GitHub App owned by the organization, with its webhook turned off and one repository permission, **Contents: Read-only**, to which GitHub adds **Metadata: Read-only**. Keep it apart from the Stackorder server's App.
2. Install it on the module repositories only.
3. Store its client ID as the Actions variable `STACKORDER_GIT_APP_CLIENT_ID` and one of its private keys as the secret `STACKORDER_GIT_APP_PRIVATE_KEY`, and add to both workflow files:

```yaml
    with:
      git-app-client-id: ${{ vars.STACKORDER_GIT_APP_CLIENT_ID }}
      git-repositories: terraform-modules,policy-modules
    secrets:
      git-app-private-key: ${{ secrets.STACKORDER_GIT_APP_PRIVATE_KEY }}
```

Each plan, apply and drift job then mints an installation token with `actions/create-github-app-token` for the repository's owner, with `contents: read` only, for the repositories that `git-repositories` lists, or for every repository the installation covers when it is empty. The token lasts one hour, the same limit as a chained AWS role session, and is revoked when the job ends. The job masks it and points git at it for every source that starts with `https://github.com/acme/`, `ssh://git@github.com/acme/` or `git@github.com:acme/`, so `git::https://`, `git::ssh://` and `github.com/acme/...` sources all work; on GitHub Enterprise Server the host is the server's own. Sources of other owners and other hosts are left alone, and the `resolve` job, which fetches no module, gets none of it.

- **Pass the key by name.** `secrets: inherit` passes nothing to these workflows, as for the [`env` secret](#env-secret). A `git-app-client-id` without the key, or the key without it, fails the job with an error that says so.
- **What a plan can read.** A pull request plan runs the pull request's code, which can read the token like any variable of its job, and a pull request from a branch of the calling repository can edit its calling workflow to read the App's private key as well; see [What a plan may hold](#env-plans). With the key it can mint tokens for every repository the App is installed on, not only those `git-repositories` lists, until the key is revoked. So give the App no permission beyond **Contents: Read-only**, and install it only on module repositories that everyone who can push a branch to the calling repository may read. The server's own App is not used for this: a pull request that changed a module `source` could then read any repository the server's installation covers.
- **A personal access token.** Where an App cannot be used, pass a fine-grained personal access token with **Contents: Read-only** on the module repositories as the `git-token` secret instead. It belongs to a person and lasts until it expires. When both are set, the App's token is used.
- **Letter case.** git compares the source with each prefix letter for letter, so write the owner in module sources as GitHub spells it.
- **What a saved plan holds.** A plan file holds the configuration of every module the stack uses, and the plan job uploads it as a workflow artifact that anyone who can read the calling repository can download. Fetch only modules that everyone who can read the calling repository may read.
- **The calling repository.** The token covers every source of the owner, the calling repository's too, so a hook that fetches the calling repository over HTTPS uses it and needs it to read that repository. The job also keeps the `GITHUB_TOKEN` that `actions/checkout` leaves in the checkout's git configuration off these sources, since git commands run inside the checkout would otherwise send it in place of this token.
- **The runner.** The job adds its git configuration to the job's environment through `GIT_CONFIG_COUNT`, after any `GIT_CONFIG_*` entries of the `env` input or secret, and writes nothing to the runner's own git configuration, so a later job never finds it. The token still passes through the file behind `GITHUB_ENV` in the runner's temporary directory, like every value a step exports, so on a self-hosted runner that is not ephemeral, whoever can read the runner's files can read it until the runner cleans up. It needs git 2.31 or later, and fails on an older git.

With an older `stackorder/actions`, or for modules of another owner or host, git can be configured by hand through the [`env` secret](#env), with a token that lasts, since nothing mints a short-lived one there:

```text
GIT_CONFIG_COUNT=1
GIT_CONFIG_KEY_0=url.https://x-access-token:<token>@github.com/acme/.insteadOf
GIT_CONFIG_VALUE_0=https://github.com/acme/
```

This covers HTTPS sources only; add a `GIT_CONFIG_KEY_1` with the same key and `GIT_CONFIG_VALUE_1=ssh://git@github.com/acme/`, and set `GIT_CONFIG_COUNT=2`, for SSH sources.

## Submodules and Git LFS {#submodules}

The reusable workflows check out the commit with `actions/checkout`, which leaves a git submodule as an empty directory and a Git LFS file as its pointer text unless told otherwise. A stack that calls a module inside a submodule, such as `source = "../../../modules/shared/vpc"` with `modules/shared` a submodule of `acme/terraform-modules`, then fails `init` in every plan, apply and drift check. A stack that reads an LFS file with `file()`, `filebase64sha256()` or `templatefile()`, or uploads one as a Lambda deployment package through `filename`, plans against the pointer file, an apply would upload the pointer, and a drift check reports drift on every run. From `stackorder/actions` v1.6.0, say so once, in both workflow files:

```yaml
    with:
      submodules: recursive
      lfs: true
```

Both inputs reach every checkout: the `resolve` job's, the plan jobs' and the jobs of plan, apply and drift dispatches, so each job has the files a developer has locally. `submodules` takes `false`, `true` or `recursive`, in any letter case, and any other value fails the job before it checks anything out; `actions/checkout` would treat it as `false`.

- **The scan.** The `resolve` job scans what it checked out. Without `submodules` it cannot see a module inside a submodule, leaves the module out of the graph and warns `source "../../../modules/shared/vpc" is inside submodule modules/shared, which is not checked out; set submodules on the reusable workflows`. The scanner reads the submodule paths from the `.gitmodules` file at the top of the repository, also when it scans a [`working-directory`](#inputs) below it; from stackorder v0.10.0, before which the warning said only `is not a directory; skipped`.
- **Moving a submodule.** git and the pull request files API report a submodule moved to another commit as the submodule's path alone, `modules/shared`. From stackorder v0.10.0 the resolver takes a changed path to change every stack directory, local module directory and watched file under it, so a pull request that bumps the submodule plans every stack that uses a module inside it, as an edit to the module's files would, even when `.gitmodules` sets `ignore = all` for the submodule. An older CLI or server warns `changed path modules/shared is inside no stack or module` and plans nothing.
- **Private submodules and LFS objects.** The job's `GITHUB_TOKEN` reads only the calling repository. For a submodule, or LFS objects, in another private repository, pass a token that can read the calling repository and those repositories, such as a fine-grained personal access token with **Contents: Read-only**, as the `checkout-token` secret, by name, since `secrets: inherit` passes nothing to these workflows (see [Passing the secret](#env-secret)):

  ```yaml
      secrets:
        checkout-token: ${{ secrets.STACKORDER_CHECKOUT_TOKEN }}
  ```

  Every checkout then uses it and sets `persist-credentials: false`, so the token is not left in `.git/config`, where hooks and Terraform could read it; git commands that hooks run inside the checkout then have no credentials from it. Without the secret, the checkout uses the job's `GITHUB_TOKEN` and leaves it in `.git/config`, as before. `actions/checkout` turns `git@github.com:` submodule URLs into HTTPS ones and authenticates only to the GitHub host the workflow runs on. The git credentials of [Modules in other private repositories](#private-modules) are set up after the checkout and do not cover it. A pull request can edit its calling workflow to read the secret, as described under [What a plan may hold](#env-plans), so give the token read access only to repositories everyone who can push a branch to the calling repository may read. A plan file also holds the configuration of every module the stack uses, including those inside submodules, and the plan job uploads it as a workflow artifact that anyone who can read the calling repository can download, so check out only submodules that everyone who can read the calling repository may read, as for [modules in other private repositories](#private-modules).
- **LFS files inside submodules.** `actions/checkout` sets up Git LFS in the repository's own `.git/config` and downloads the repository's LFS objects, but checks submodules out with a plain `git submodule update`, which replaces a submodule's pointer files only when the Git LFS filters are set in the runner's system or global git configuration. GitHub-hosted Ubuntu runners have them. On a self-hosted runner, install `git-lfs` and run `git lfs install --system` once. With `lfs: true` and `submodules` set, the plan and run jobs check every file tracked by LFS inside a checked-out submodule right after the checkout and fail before Terraform or OpenTofu runs when one is still pointer text, naming each such file, so an apply never uploads a pointer in place of the file.
- **Why hooks are no substitute.** `pre-plan.sh` runs before `init` and could run `git submodule update` for a plan, but `pre-apply.sh` runs after `init` and `stackorder drift` runs no [hooks](#hooks), so applies and drift checks would still find empty directories and pointer files.

## Permissions {#permissions}

The reusable workflows set `permissions: {}` at the top and the minimum on each job:

| Workflow | Job | `id-token` | `contents` | `checks` | `pull-requests` | `actions` |
| --- | --- | --- | --- | --- | --- | --- |
| `plan.yml` | `resolve` | write | read | write | read | |
| `plan.yml` | `plan` | write | read | write | | read |
| `plan.yml` | `fork-notice` | | | | | |
| `run.yml` | `run` | write | read | write | | read |
| `run.yml` | `results` | | | | | |

`id-token: write` is for OIDC to AWS and to the server, `contents: read` for checkout, `checks: write` for the neutral fallback check when the server is unreachable, `pull-requests: read` for the pull request's base and head, and `actions: read` for downloading the plan artifact from the plan run. The `results` job of `run.yml` downloads only the result artifacts of its own workflow run, which needs no token permission.

A called workflow can only keep or narrow the permissions of the `GITHUB_TOKEN` its caller grants. Grant the union on the calling job, as the files above do: all five for `stackorder-plan.yml`, the four of `run` for `stackorder-run.yml`. A called job that asks for more than its caller grants does not start, and `id-token: write` is never part of the default token permissions.

There are no shared secrets between the runner and the server. The CLI requests an OIDC token with the server's base URL as audience and sends it as a bearer token; the server checks its claims against the run. See [OIDC binding](/reference/api#oidc-binding).

## Hooks {#hooks}

If any of these files exist, the CLI runs them around plan and apply, in CI and locally:

```text
.stackorder/hooks/pre-plan.sh
.stackorder/hooks/post-plan.sh
.stackorder/hooks/pre-apply.sh
.stackorder/hooks/post-apply.sh
```

| Hook | Runs | A non-zero exit |
| --- | --- | --- |
| `pre-plan.sh` | After the tool is detected, before `init`; also before `init` in an apply that [plans a stack again](/guide/how-it-works#waves) after earlier stacks changed outputs | Fails the plan, or the apply; nothing is applied |
| `post-plan.sh` | After `plan` and `show -json` | Fails the plan |
| `pre-apply.sh` | After `init` and the choice of plan file, before `apply` | Fails the apply; nothing is applied |
| `post-apply.sh` | After a successful `apply` | Fails the stack: the apply's resources and state are still reported, but the stack is recorded as `failed`, its dependents in later waves are blocked, and the command exits 1 |

`stackorder drift` runs no hooks.

Each hook runs with `bash`, from the repository root, with the job's environment, the stack's [`env`](./instances#env) for the command's mode, and:

| Variable | Value |
| --- | --- |
| `STACKORDER_STACK` | The stack key, such as `infra/network:production`. |
| `STACKORDER_STACK_PATH` | The stack directory, such as `infra/network`. |
| `STACKORDER_INSTANCE` | The instance name, such as `production`; empty for a stack with no instances. |
| `STACKORDER_RUN_ID` | The Stackorder run id; empty when there is none, such as a local plan. |
| `STACKORDER_SERVER_URL` | The server URL the CLI was given with `--server` or `STACKORDER_SERVER_URL`; empty in local mode. |
| `STACKORDER_REPOSITORY` | The repository as `owner/repo`, from `GITHUB_REPOSITORY`, the event payload or the `origin` remote; empty when none of them tells it. |
| `STACKORDER_PLAN_FILE` | The path of the binary plan file; empty for `pre-plan`. |
| `STACKORDER_PLAN_JSON` | The path of the plan as JSON, from `show -json`; empty for `pre-plan`. |

Commit hooks with the executable bit set (`git update-index --chmod=+x`): a hook file without it is an error, not a skipped hook. Their output goes to the job log, through the same redaction as Terraform's in Actions, and when a hook fails the tail of that output is also kept in the result's error text and the job step summary.

A hook that writes secrets into a var file, by decrypting a committed file or reading a secret store, leaves them where Terraform quotes them: an error or a warning that points into the file prints its source lines. The CLI masks those lines in the job log, the error text and the step summary (see [Secrets](/reference/cli#secrets)), but the value is still in a file on the runner for the rest of the job. Where you can, pass such secrets instead as `TF_VAR_` variables through the [`env` secret](#env), with names that have a `TOKEN`, `SECRET`, `PASSWORD` or `API_KEY` component so that the CLI redacts their values wherever they appear, or as `ephemeral` variables, which keep them out of the plan and the state.

Hooks are where OPA or conftest, Checkov or Infracost run.

### Named checks {#named-checks}

A hook reports a verdict with `stackorder check`. The server shows it as its own check run on the stack, `stackorder/<name>: <key>`, and the apply gate honours it: `pass` and `warn` let the apply through, `fail` refuses it.

The pull request's sticky comment lists each stack's named checks in the **Checks** column. Expand a stack to read the summaries, even if the plan has no changes. A check name links to the details URL when the hook supplies one. A failed policy check can block the apply while the plan still shows `planned`.

```sh
#!/usr/bin/env bash
set -euo pipefail

if conftest test --policy policy "$STACKORDER_PLAN_JSON"; then
  status=pass
else
  status=fail
fi

stackorder check \
  --stack "$STACKORDER_STACK" \
  --run-id "$STACKORDER_RUN_ID" \
  --name policy \
  --status "$status" \
  --summary "conftest: $status"
```

As a `post-plan.sh` hook, this produces the check `stackorder/policy: stacks/prod/vpc` on every planned stack. The hook runs before `stackorder plan` reports the stack's result, which is what makes the verdict count: once every stack of a pull request's plan run has reported, the run is final and a later verdict from the pull request's jobs is refused. `--details-url` can link to a full report and `--details-file` attaches one. `stackorder check` needs a run id, so skip it when `STACKORDER_RUN_ID` is empty if the hook also runs locally. See the [CLI reference](/reference/cli#check).

#### Waiving a failed check {#waive}

Stackorder does not judge a verdict; the hook does. When the team answerable for a check has reviewed a failure and accepts it for one change, such as a temporary security group rule for a migration in `stacks/prod/vpc`, it can say so on the pull request instead of editing the policy or the hook to let the change through. Name the teams that own each check in the root `stackorder.yaml` on the default branch:

```yaml
apply:
  check_owners:
    policy: [acme/security]
    cost: [platform-eng]
```

An active member of an owning team with push permission then comments, on a pull request they did not open:

```text
stackorder waive policy stacks/prod/vpc -- SEC-7: temporary rule for the migration, removed in #412
```

The reason follows a lone `--` or goes on the lines below the command, and is required, up to 500 characters. Without stack keys the command covers every stack whose `policy` verdict failed in the plan of the head commit. The server refuses it, in one comment, for a check `apply.check_owners` does not list, a commenter outside its teams, the pull request's author, a closed or merged pull request, a [review or comment on the diff](/reference/github-app#commands) written on a commit other than the head, and a named stack whose plan of the head commit has no failed verdict of the check.

A waived verdict is not rewritten: its status, summary and details stay as the hook reported them, and the waiver is recorded beside them, with who waived it, the reason and the verdict's summary then. The [apply gate](/guide/how-it-works#apply-gate) treats it as passing at layer 4, for `stackorder apply` and for an `on_merge` merge waived before it is merged; every other layer still applies, so a waiver gives no one the right to apply. The check run `stackorder/policy: stacks/prod/vpc` turns `neutral`, titled `Waived by <login>`, so a branch protection rule that requires it accepts it, and the stack's plan check, the sticky comment, the run page and the run's `checks` in the [API](/reference/api#get-run) show the waiver. If GitHub does not take the check run update, the reply says so, and commenting the command again shows the waiver on the check run without waiving the verdict twice. Each waiver is audited as `waive_check` under the qualified stack key, in the same transaction that records it, so a waiver the audit log cannot record is not kept. When that happens to some of the command's stacks, the reply lists them as not waived and the others stay waived; when it happens to all of them, the command fails with a reply asking for it again.

A waiver belongs to one plan of one stack and one check. It lapses when the stack is planned again, after a push or a `stackorder plan`, and when the check reports a new verdict for that plan; a new failure has to be waived again. There are no standing exemptions, no waivers by path or by rule and no expiry dates. To apply past every failed check, approvals included, during an incident, see [break-glass applies](./environments-and-authorization#break-glass).

## Fork pull requests {#forks}

The `pull_request` trigger gives workflows from forks a read-only `GITHUB_TOKEN` and no `id-token` permission. Neither the AWS role nor the Stackorder API is reachable from a fork.

The reusable `plan.yml` skips its `resolve` and `plan` jobs when `github.event.pull_request.head.repo.fork` is true and runs only `fork-notice`, which explains why in the job summary. The server, which receives the `pull_request` webhook, posts a single neutral `stackorder/plan` check titled `Not run: pull request from a fork`, unless the commit already has one. The CLI posts a neutral `stackorder/resolve` check titled `Fork pull request: not planned` if `stackorder resolve` runs on a fork's pull request some other way.

To get plans for a fork's change, a maintainer pushes the branch to the repository itself and opens the pull request from there. Switching the plan workflow to `pull_request_target` does not help: `plan.yml` skips forks whatever the event, and the server's OIDC binding accepts plan results only from `pull_request` events. It would also run code from the fork with the base repository's permissions and secrets.
