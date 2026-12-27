---
description: 'Reference for stackorder/actions: the setup JavaScript action, the resolve, plan, apply and drift composite actions, and the reusable plan.yml and run.yml.'
---

# Actions and reusable workflows

The `stackorder/actions` repository holds one JavaScript action that installs the CLI, four composite actions that call it, and two reusable workflows. Nothing is Docker-based, so a job pays about one second of overhead, and self-hosted runners without a Docker socket work unchanged.

Releases are tagged `vX.Y.Z`, and the major tag `v1` moves to the newest stable `v1.x.y`. The tags move independently of the server and CLI releases.

| Path | Kind | What it does |
| --- | --- | --- |
| [`setup`](#setup) | JavaScript (`node24`) | Installs the `stackorder` CLI and adds it to `PATH` |
| [`resolve`](#resolve) | Composite | Runs `stackorder resolve` and exposes the matrix |
| [`plan`](#plan) | Composite | Runs `stackorder plan` for one stack and uploads the plan file and the files the apply needs |
| [`apply`](#apply) | Composite | Downloads a stack's plan artifact, then runs `stackorder apply` |
| [`drift`](#drift) | Composite | Runs `stackorder drift` for one stack; drift is an output, not a failure |
| [`.github/workflows/plan.yml`](#plan-yml) | Reusable workflow | Pull request plans: resolve, then one plan job per affected stack |
| [`.github/workflows/run.yml`](#run-yml) | Reusable workflow | Server-dispatched plan, apply or drift for one wave of stacks |

The composite actions pass inputs to the CLI through environment variables, never interpolated into scripts, and expect `stackorder` on `PATH`, installed by `setup`. Apart from `drift`, they contain no logic beyond that, so `resolve`, `plan` and `apply` can each be replaced by a direct `run: exec stackorder …` step: `exec` makes the CLI the step's own process, so a cancelled job interrupts it and Terraform can release the state lock (see [Cancelling a job](/reference/cli#cancel)). `drift` also turns exit code 2 into a passing step, which a direct `exec` cannot do, so a step that replaces it has to run the CLI in the background and forward the runner's signal to it, as the action does. The flags and outputs of each command are in the [CLI reference](/reference/cli).

## `setup` {#setup}

Maps the runner to `linux`, `darwin` or `windows` and `amd64` or `arm64`, downloads `stackorder_<version>_<os>_<arch>.tar.gz` (`.zip` on Windows) from the `stackorder/stackorder` release `v<version>`, checks its SHA-256 against `stackorder_<version>_checksums.txt`, extracts it, caches it with `@actions/tool-cache` and adds it to `PATH`. A version already in the runner's tool cache is used without downloading. It is built with esbuild into a committed `dist/index.js`.

| Input | Default | Meaning |
| --- | --- | --- |
| `version` | `latest` | The release to install, as `1.2.3` or `v1.2.3`, or `latest` for the newest published release |
| `token` | `github.token` on github.com, empty elsewhere | The github.com token sent when resolving `latest`. A GitHub Enterprise Server token is never sent to github.com; pass a github.com token there, or pin `version`, to avoid anonymous rate limits |
| `checksum` | `true` | Verify the archive against the release's checksum file: `true` or `false`; any other value fails the step |

| Output | Meaning |
| --- | --- |
| `version` | The installed version, without the leading `v` |
| `path` | The absolute path of the installed binary |

```yaml
- uses: stackorder/actions/setup@v1
  with:
    version: 1.2.3
```

## `resolve` {#resolve}

Runs `stackorder resolve --server <server-url> [--base <base-ref>] [--stacks <stacks>]`. The checkout needs enough history to find the merge base, so check out with `fetch-depth: 0`.

| Input | Default | Meaning |
| --- | --- | --- |
| `server-url` | required | The server's base URL |
| `base-ref` | empty | The ref to diff against; empty lets the CLI use the pull request base |
| `stacks` | empty | Comma separated stack keys to restrict the run to |
| `working-directory` | `.` | The directory to run `stackorder` in |
| `github-token` | `${{ github.token }}` | The token for the neutral check when the server is unreachable, passed to the CLI as `STACKORDER_GITHUB_TOKEN` (`GITHUB_TOKEN` up to v1.3.2) |

| Output | Meaning |
| --- | --- |
| `matrix` | `{"include": [...]}`, one [entry](#matrix-entry) per affected stack, for `strategy.matrix` |
| `waves` | The stack keys by wave, as a JSON array of arrays |
| `affected` | The affected stack keys, as a JSON array |
| `count` | The number of affected stacks |
| `run-id` | The Stackorder run id |
| `unconfirmed` | `true` when the server was unreachable and the CLI resolved locally |

```yaml
- uses: actions/checkout@v5
  with:
    fetch-depth: 0
- uses: stackorder/actions/setup@v1
- id: resolve
  uses: stackorder/actions/resolve@v1
  with:
    server-url: ${{ vars.STACKORDER_SERVER_URL }}
```

## `plan` {#plan}

Runs `stackorder plan --stack <stack> --run-id <run-id> --server <server-url>` with `STACKORDER_PLAN_DIR` set to `$GITHUB_WORKSPACE/.stackorder/plans`, then uploads the plan file with `actions/upload-artifact@v4` under the name the CLI reports, `stackorder-plan-<slug>-<sha>`, where the slug is the key with `/` and `:` replaced by `-`, then `-` and the first 8 hex characters of the key's SHA-256 (`stackorder-plan-stacks-prod-vpc-69df0ef0-<sha>`), so keys such as `a/b` and `a-b` get different artifacts; a key too long for a file name is cut, as described under [`stackorder plan`](/reference/cli#plan). The same artifact holds `<artifact>.tgz` when the CLI writes it: the stack's untracked `.terraform.lock.hcl` and the untracked files matching its [`apply.plan_files`](/configuration/stack-yaml#plan-files), which count towards the repository's artifact storage. A missing plan file fails the upload. The `plan` action uploads the archive from v1.4.0; an earlier one uploads the plan file alone, and the apply then misses the files the archive would have restored.

| Input | Default | Meaning |
| --- | --- | --- |
| `stack` | required | The stack key, `path` or `path:instance` |
| `run-id` | required | The Stackorder run id |
| `server-url` | required | The server's base URL |
| `working-directory` | `.` | The directory to run `stackorder` in |
| `upload-artifact` | `true` | Upload the plan file and the archive of files the apply needs; only `true` uploads |
| `retention-days` | `5` | Days to keep the plan artifact |
| `github-token` | `${{ github.token }}` | The token for the neutral check when the server is unreachable, passed to the CLI as `STACKORDER_GITHUB_TOKEN` (`GITHUB_TOKEN` up to v1.3.2) |

| Output | Meaning |
| --- | --- |
| `has-changes` | `true` when the plan changes resources or outputs |
| `artifact` | The plan artifact's name |
| `plan-file` | The path of the binary plan file |
| `plan-files` | The path of the archive of files the apply needs, `<artifact>.tgz`, or empty when there is none |
| `summary` | The plan summary, as JSON |
| `unconfirmed` | `true` when the result was not confirmed by the server |

```yaml
- uses: stackorder/actions/plan@v1
  with:
    stack: ${{ matrix.key }}
    run-id: ${{ needs.resolve.outputs.run-id }}
    server-url: ${{ vars.STACKORDER_SERVER_URL }}
```

## `apply` {#apply}

Downloads the artifact `artifact` from workflow run `plan-run-id` with `actions/download-artifact@v4` into `$GITHUB_WORKSPACE/.stackorder/plans`, then runs `stackorder apply --stack <stack> --run-id <run-id> --server <server-url> --plan-file $GITHUB_WORKSPACE/.stackorder/plans/<artifact>.tfplan`, which restores the files of `<artifact>.tgz`, when the artifact holds one, before `init`. The dispatched matrix entry names the plan run (`plan_run_id`) and the artifact (`artifact`); reading another run's artifacts is why the job needs `actions: read`. The download continues on error: when the artifact has expired the CLI finds no plan file, re-plans, and refuses to apply unless the new plan's resource addresses match the recorded plan.

| Input | Default | Meaning |
| --- | --- | --- |
| `stack` | required | The stack key |
| `run-id` | required | The Stackorder run id |
| `server-url` | required | The server's base URL |
| `plan-run-id` | required | The Actions workflow run that uploaded the plan artifact |
| `artifact` | required | The plan artifact's name; the files inside are `<artifact>.tfplan` and, when the plan wrote one, `<artifact>.tgz` |
| `working-directory` | `.` | The directory to run `stackorder` in |
| `token` | `${{ github.token }}` | The token for the artifact download; needs `actions: read` |

| Output | Meaning |
| --- | --- |
| `summary` | The applied plan's summary, as JSON |

`apply` has no `github-token` input: an apply never falls back to a neutral check, it fails closed.

```yaml
- uses: stackorder/actions/apply@v1
  with:
    stack: ${{ matrix.key }}
    run-id: ${{ inputs.run-id }}
    server-url: ${{ vars.STACKORDER_SERVER_URL }}
    plan-run-id: ${{ matrix.plan_run_id }}
    artifact: ${{ matrix.artifact }}
```

## `drift` {#drift}

Runs `stackorder drift --stack <stack> --run-id <run-id> --server <server-url>`. Exit code 2, drift found, is recorded in the outputs and the step succeeds; any other non-zero exit code fails it.

| Input | Default | Meaning |
| --- | --- | --- |
| `stack` | required | The stack key |
| `run-id` | required | The Stackorder run id |
| `server-url` | required | The server's base URL |
| `working-directory` | `.` | The directory to run `stackorder` in |
| `github-token` | `${{ github.token }}` | The token for the neutral check when the server is unreachable, passed to the CLI as `STACKORDER_GITHUB_TOKEN` (`GITHUB_TOKEN` up to v1.3.2) |

| Output | Meaning |
| --- | --- |
| `drifted` | `true` when real infrastructure differs from the configuration |
| `summary` | The plan summary, as JSON |
| `exit-code` | The exit code of `stackorder drift`: `0` for no drift, `2` for drift |

```yaml
- uses: stackorder/actions/drift@v1
  with:
    stack: ${{ matrix.key }}
    run-id: ${{ inputs.run-id }}
    server-url: ${{ vars.STACKORDER_SERVER_URL }}
```

## Reusable workflows {#reusable-workflows}

`plan.yml` and `run.yml` combine the actions into complete jobs, so a repository's own workflow files are a few lines each. See [Workflows](/configuration/workflows) for the calling files, the inputs with their defaults, and the permissions the caller must grant.

### `plan.yml` {#plan-yml}

Called from `stackorder-plan.yml` on `pull_request`.

| Job | Runs when | Does |
| --- | --- | --- |
| `resolve` | The head repository is not a fork | Checks out with full history, installs `stackorder`, runs the `resolve` action, and exposes `matrix`, `count`, `run-id`, `unconfirmed` and the installed `stackorder-version` |
| `plan` | `count` is above zero | One job per matrix entry, named `plan <key>`, with `fail-fast: false` and `max-parallel`: checks out the entry's `sha`, installs the tool, installs the same `stackorder` version, exports `env`, selects and assumes the AWS role, restores the [plugin cache](/configuration/workflows#plugin-cache) (from v1.3.2, only when the stack has a lock file), runs the `plan` action |
| `fork-notice` | The head repository is a fork | Writes the reason nothing was planned to the job summary |

Inputs: `server-url` (required), `aws-role-arn`, `aws-role-arn-map`, `aws-role-session-name`, `aws-region`, `tool`, `tool-version`, `stackorder-version`, `runner`, `max-parallel`, `working-directory`, `base-ref`, `stacks`, `env`, from v1.5.0 `git-app-client-id` and `git-repositories`, and from v1.6.0 `aws-role-duration-seconds`. Secrets: `env`, and from v1.5.0 `git-app-private-key` and `git-token`, all optional.

### `run.yml` {#run-yml}

Called from `stackorder-run.yml`, which the server dispatches once per wave and environment. A `version` job resolves the `stackorder` release once, then one job, `run`, fans out over the `stacks` input with `fail-fast: false` and `max-parallel`, named `<mode> wave <n> <key>`. Each job:

- runs under `environment: ${{ matrix.environment }}` and in the concurrency group `stackorder-stack-<key>`, without cancel-in-progress, and from v1.4.0 with `queue: max`, so up to 100 jobs of a stack wait in the order they were queued instead of a later one replacing the one waiting. The group orders only the jobs the server dispatches; pull request plans from `plan.yml` run outside it and wait for the state lock instead (see [Waiting for the state lock](/configuration/workflows#state-lock));
- from v1.5.0, in a re-run, first records its stack as `unknown` under the result artifact named below, so a re-run job that starts but dies before it records a result does not keep an earlier attempt's, unless that first upload failed too, since every result step is best-effort. After a re-run of the failed jobs or of one job, a re-run job that never reaches its first step, such as one rejected at its environment's review, runs nothing and keeps the earlier result; after a re-run of all jobs it is `unknown`;
- fails before checkout unless `mode` is `plan`, `apply` or `drift`;
- checks out `sha`, falling back to the entry's `sha`, then to the dispatched ref;
- installs the entry's tool and `stackorder`, exports `env`, selects and assumes the AWS role, restores the [plugin cache](/configuration/workflows#plugin-cache) (from v1.3.2, only when the stack has a lock file);
- runs exactly one of the `plan`, `apply` or `drift` actions, according to `mode`;
- from v1.5.0, whatever the result, records the stack's result as a small JSON file and uploads it as the artifact `stackorder-result-<namespace>-<wave>-<job index>`, kept 30 days so that a re-run of the failed jobs still finds the results of the others. The `version` job picks `<namespace>` at random once per call of `run.yml`, so two calls in one workflow run never read each other's results. Neither step can fail the job.

From v1.5.0 a `results` job, named `results ()` so that the server reads no stack key from its name, runs after every `run` job, even when some failed or were cancelled, with no environment and `permissions: {}`. It downloads the result artifacts of its call of `run.yml` and sets the [outputs](#run-yml-outputs). It needs `jq` on the runner, as the result step does.

Inputs: `run-id`, `mode` and `stacks` (required), `wave`, `sha`, `server-url` (required), `aws-role-arn-map`, `aws-role-arn`, `aws-plan-role-arn`, `aws-role-session-name`, `aws-region`, `tool`, `tool-version`, `stackorder-version`, `runner`, `max-parallel`, `working-directory`, `env`, from v1.5.0 `git-app-client-id` and `git-repositories`, and from v1.6.0 `aws-role-duration-seconds`. Secrets: `env`, and from v1.5.0 `git-app-private-key` and `git-token`, all optional. An environment secret named `ENV` on the job's GitHub environment takes its place, but only when the caller passes `env`, even from an unset secret; without it the job gets an empty value. This is the runner's observed behaviour, which GitHub does not document. See [Passing the secret](/configuration/workflows#env-secret).

**Role selection.** For `mode: apply` the role comes from `aws-role-arn-map`, whose keys are path prefixes (`infra/`), exact stack keys (`infra/network:production`) or instances in any directory (`:production`). The first match wins, in this order: the exact key, then `:instance`, then the longest prefix the stack path starts with, whole segments only (a key containing `:` is never a prefix); else `aws-role-arn`. The `:instance` rule reads the entry's `instance`, or its `workspace` for an entry from an older CLI. For `mode: plan` and `mode: drift` the map is ignored: those dispatches run under the `default` environment and assume `aws-plan-role-arn`, else `aws-role-arn`. When no role results, the job logs a notice and skips AWS credentials. `plan.yml` selects roles the same way as an apply, from the map and then `aws-role-arn`.

**Session name.** `aws-role-session-name` is passed to `configure-aws-credentials` as `role-session-name`. It is a name, or a JSON object, recognised by its leading `{`, with `plan`, `apply` and `drift` keys from which the job's mode picks one: `drift` falls back to `plan`, and `plan.yml` always uses `plan`. Every byte outside `[A-Za-z0-9_+=,.@-]` becomes `-`, and the name is cut at 64 characters. Nothing is added, so every stack of a job's mode gets the same name. An empty result keeps the action's default, `GitHubActions`.

**Session duration.** From v1.6.0, `aws-role-duration-seconds` is passed to `configure-aws-credentials` as `role-duration-seconds`. It is a number of seconds, or a JSON object, recognised by its leading `{`, with `plan`, `apply` and `drift` keys picked as for the session name. The result must be a whole number from `900` to `43200`, the range AWS accepts; any other value, or an object that is not valid JSON, fails the job with an error naming the input before it assumes the role. An empty result keeps the action's default of one hour. AWS refuses a duration above the role's `MaxSessionDuration`, and a session chained from this one lasts at most one hour whatever was asked here (see [Long applies](/configuration/instances#session-duration)).

**Environment variables.** The `env` input and the `env` secret hold environment variables as `KEY=VALUE` lines or `KEY<<DELIMITER` multi-line values, the syntax of `$GITHUB_ENV`. A step after `setup` and before the AWS credentials step masks every value of the secret, then appends the input and the secret, in that order, to `$GITHUB_ENV`. It refuses the prefixes `GITHUB_`, `RUNNER_`, `ACTIONS_`, `STACKORDER_` and `LD_` and the names `PATH`, `HOME`, `NODE_OPTIONS`, `BASH_ENV`, `BASHOPTS`, `SHELLOPTS` and `PS4`, in any letter case, except, from v1.4.0, the [GitHub provider's variables](/configuration/workflows#github-provider) `GITHUB_TOKEN`, `GITHUB_OWNER`, `GITHUB_BASE_URL`, `GITHUB_APP_ID`, `GITHUB_APP_INSTALLATION_ID` and `GITHUB_APP_PEM_FILE`, failing the job with an error that names the variable and exporting nothing. `plan.yml` runs the same step in its plan jobs, never in `resolve`. See [Provider credentials](/configuration/workflows#env).

**Git credentials.** From v1.5.0, when `git-app-client-id` and the `git-app-private-key` secret are set, a step after the `env` export mints an installation token with `actions/create-github-app-token` for `github.repository_owner`, with `contents: read` only and for the repositories in `git-repositories`, or every repository of the installation when it is empty; else the `git-token` secret, when set, is the token. A client ID without the key, or the key without a client ID, fails the job. The token is masked and added to the job's environment as `url.<base>.insteadOf` entries through `GIT_CONFIG_COUNT`, after any `GIT_CONFIG_*` entries from `env`, so git fetches sources that start with `https://<host>/<owner>/`, `ssh://git@<host>/<owner>/` or `git@<host>:<owner>/` over HTTPS with it, `<host>` being that of `github.server_url`, and an empty `http.<scheme>://x-access-token@<host>/<owner>/.extraheader` keeps the checkout's `GITHUB_TOKEN` header off those URLs. It needs git 2.31 or later on the runner. With none of these set, the steps do nothing. `plan.yml` runs the same steps in its plan jobs, never in `resolve`. See [Modules in other private repositories](/configuration/workflows#private-modules).

#### Outputs {#run-yml-outputs}

From v1.5.0, for a job in the caller with `needs: run`; see [Routing results](/configuration/workflows#results).

| Output | Meaning |
| --- | --- |
| `results` | A JSON array with one entry per `stacks` entry, in its order |
| `failed` | `true` when a stack's `outcome` is not `success`, or a `run` job did not succeed; otherwise `false` |
| `failed-stacks` | A JSON array of the keys of the stacks whose `outcome` is not `success` |
| `drifted` | `true` when a stack drifted; otherwise `false` |
| `drifted-stacks` | A JSON array of the keys of the stacks that drifted |
| `run-url` | The run's page on the server, `<server-url>/runs/<run-id>`; empty when `server-url` is empty |

```json
[
  {
    "key": "stacks/prod/eks",
    "environment": "default",
    "mode": "drift",
    "wave": "0",
    "outcome": "success",
    "drifted": true,
    "has_changes": true,
    "unconfirmed": false,
    "summary": { "adds": 0, "changes": 1, "destroys": 0, "replaces": 0, "changed": ["aws_eks_cluster.main"] }
  }
]
```

| Field | Meaning |
| --- | --- |
| `key`, `environment` | The stack key and the GitHub environment of its job, from its matrix entry |
| `mode`, `wave` | The dispatch inputs, as passed |
| `outcome` | `success`, `failure` or `cancelled`: the status of the stack's job once its `plan`, `apply` or `drift` step ended. `unknown` when the job left no result, such as a job cancelled while it waited for an environment's reviewers or a re-run job that started but died before it recorded one (after a re-run of the failed jobs or of one job, a re-run job rejected or cancelled before its first step ran nothing and keeps the result an earlier attempt recorded), when a re-run of all jobs left the stack only a result an earlier attempt recorded, and when a re-run of the failed jobs failed while every stack still has a successful result: then a result recorded by an earlier attempt may belong to the job that failed |
| `drifted` | `true` when a drift check found drift. Drift never fails a job, so this is where it shows |
| `has_changes` | For a plan, the `plan` action's `has-changes`; for a drift check, `drifted`; for an apply, whether its summary counts any change |
| `unconfirmed` | `true` when the server could not confirm a plan; `false` for applies and drift checks |
| `summary` | The plan summary the CLI writes as the `summary` output: counts and resource addresses, never attribute values. `null` when the step wrote none. When the outputs would exceed the 1 MB GitHub allows a job's outputs, counted in UTF-16, which is about half a million characters of JSON, the address lists are left out of every summary and the job warns |

### Hooks {#hooks}

The CLI runs `.stackorder/hooks/pre-plan.sh`, `post-plan.sh`, `pre-apply.sh` and `post-apply.sh` itself when they exist, so they need no workflow step. See [Hooks](/configuration/workflows#hooks).

## Matrix entry {#matrix-entry}

Each element of the `matrix` output, and of the `stacks` dispatch input, has this shape (`v1.MatrixEntry`):

```json
{
  "stack": "infra/network",
  "key": "infra/network:production",
  "instance": "production",
  "workspace": "",
  "environment": "production",
  "wave": 0,
  "tool": "tofu",
  "tool_version": "1.10.0",
  "plan_output": "full",
  "sha": "9b2f7c1d4e5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c",
  "plan_run_id": 12345678901,
  "artifact": "stackorder-plan-infra-network-production-2ebae875-9b2f7c1d4e5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c"
}
```

| Field | Meaning |
| --- | --- |
| `stack` | The stack directory |
| `key` | The stack key, `path` or `path:instance` |
| `instance` | The [instance](/configuration/instances) name; empty for a stack with no instances |
| `workspace` | The Terraform workspace the CLI selects; empty for none |
| `environment` | The GitHub environment the job runs under: the stack's own for an apply, `default` for plan and drift dispatches. A stack's own environment is its instance name when nothing maps it, and `default` for an unmapped stack with no instance |
| `wave` | The wave index |
| `tool`, `tool_version` | The tool and version for the stack. `tool_version` is the stack's `tool_version`, else the root's, else the version its nearest version file names, else its `required_version` as a semver range such as `>=1.9.0 <1.10.0`, else empty, which leaves the workflow's `tool-version` input; see [Tool version](/guide/how-it-works#tool-version). An apply dispatch carries the exact version that made the plan |
| `plan_output` | `full` or `summary` |
| `sha` | The commit the job checks out |
| `plan_run_id`, `artifact` | Apply dispatches only: the Actions run that uploaded the plan, and the artifact's name |

## Building your own jobs {#custom}

The reusable workflows are a convenience. A plan workflow built from the actions directly looks like this:

```yaml
name: stackorder plan
on:
  pull_request:
    types: [opened, synchronize, reopened]
concurrency:
  group: stackorder-plan-${{ github.event.pull_request.number }}
  cancel-in-progress: true
permissions:
  id-token: write
  contents: read
  actions: read
  checks: write
  pull-requests: read
jobs:
  resolve:
    if: github.event.pull_request.head.repo.fork == false
    runs-on: ubuntu-latest
    outputs:
      matrix: ${{ steps.resolve.outputs.matrix }}
      count: ${{ steps.resolve.outputs.count }}
      run-id: ${{ steps.resolve.outputs.run-id }}
    steps:
      - uses: actions/checkout@v5
        with:
          fetch-depth: 0
      - uses: stackorder/actions/setup@v1
      - id: resolve
        uses: stackorder/actions/resolve@v1
        with:
          server-url: ${{ vars.STACKORDER_SERVER_URL }}
  plan:
    needs: resolve
    if: needs.resolve.outputs.count > 0
    runs-on: ubuntu-latest
    strategy:
      fail-fast: false
      matrix: ${{ fromJSON(needs.resolve.outputs.matrix) }}
    steps:
      - uses: actions/checkout@v5
        with:
          ref: ${{ matrix.sha }}
      - uses: aws-actions/configure-aws-credentials@v4
        with:
          role-to-assume: arn:aws:iam::123456789012:role/stackorder-plan
          aws-region: us-east-1
      - uses: opentofu/setup-opentofu@v1
        with:
          tofu_version: ${{ matrix.tool_version }}
          tofu_wrapper: false
      - uses: stackorder/actions/setup@v1
      - uses: stackorder/actions/plan@v1
        with:
          stack: ${{ matrix.key }}
          run-id: ${{ needs.resolve.outputs.run-id }}
          server-url: ${{ vars.STACKORDER_SERVER_URL }}
```

If the server sets `STACKORDER_REQUIRED_WORKFLOW_REF`, it accepts runner tokens only from the canonical reusable workflows, so hand-built jobs like this one work only without that pin.
