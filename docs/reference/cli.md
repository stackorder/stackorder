---
title: stackorder CLI reference
description: 'Reference for the stackorder CLI: resolve, plan, apply, drift, check, graph, affected, validate, unlock and version, with its flags, stack keys and local use.'
---

# CLI

All runner-side logic lives in one static Go binary, `stackorder`. The actions in `stackorder/actions` are thin wrappers around it, and the same binary works on a laptop: `stackorder graph`, `stackorder affected --base main` and `stackorder plan --stack stacks/prod/vpc` behave the same locally and in CI.

The help blocks on this page are the output of `stackorder --help` and `stackorder <command> --help`, copied verbatim from the binary.

## Commands

```text
$ stackorder --help
Order and run Terraform and OpenTofu stacks on GitHub Actions

Usage:
  stackorder [command]

Available Commands:
  affected    Print the stacks a change affects, by wave; exits 2 when any stack is affected
  apply       Apply one stack's plan after confirming the run, its commit and its lock with the server
  check       Record a named policy or cost check verdict on a stack
  drift       Check one stack for drift; exits 2 when it drifted
  graph       Scan the repository and print its dependency graph (--format text, json or dot)
  help        Help about any command
  plan        Plan one stack, summarize and redact the plan, and report it to the server
  resolve     Scan the repository, resolve the affected stacks with the server and write the plan matrix
  unlock      Release orchestration locks through the server, audited
  validate    Check stackorder.yaml, the .stackorder.yaml files and the dependency graph; needs no server
  version     Print the stackorder version

Flags:
      --format string      output format: text, json, or dot where it applies (default "text")
  -h, --help               help for stackorder
      --repo-root string   repository root (default GITHUB_WORKSPACE, else the git top level)
      --server string      server base URL; empty means local mode (env STACKORDER_SERVER_URL)
  -v, --verbose            log debug output

Use "stackorder [command] --help" for more information about a command.
```

| Command | In GitHub Actions | On a laptop |
| --- | --- | --- |
| [`resolve`](#resolve) | Scans the repository, diffs base to head, registers the run, posts the graph and writes the matrix to `GITHUB_OUTPUT` | Resolves locally and prints the affected set and waves; use `affected` instead (see the warning under [`resolve`](#resolve)) |
| [`plan`](#plan) | `init`, `plan`, `show -json`, summary, redaction, hooks, result upload | The same; the result is posted only when a server, a run id and an API key are all set |
| [`apply`](#apply) | Confirms the run, its commit and its lock with the server, applies the saved plan, uploads the result | Refused unless `--local`, a server and `STACKORDER_API_KEY` are given; the server then takes the lock |
| [`drift`](#drift) | `plan -detailed-exitcode`, result upload; exits 2 on drift | The same |
| [`check`](#check) | Records a named check verdict, usually from a hook | The same, with `STACKORDER_API_KEY` |
| [`graph`](#graph), [`affected`](#affected) | Inspection | Inspection and debugging; `--format dot` for Graphviz |
| [`validate`](#validate) | Checks the configuration and the graph before a run, with annotations | The same; needs no server |
| [`unlock`](#unlock) | Not used | Releases orchestration locks through the API, audited; needs `STACKORDER_API_KEY` |
| [`version`](#version) | Prints the version | The same |

The CLI never uploads or downloads workflow artifacts itself. The [`plan` action](/reference/actions#plan) uploads the plan file after `stackorder plan`, and the [`apply` action](/reference/actions#apply) downloads it before `stackorder apply`.

## Global flags {#global-flags}

| Flag | Default | Meaning |
| --- | --- | --- |
| `--server` | `STACKORDER_SERVER_URL` | Server base URL. Empty means local mode. |
| `--repo-root` | `GITHUB_WORKSPACE`, else the git top level, else the current directory | The repository to scan. |
| `-v`, `--verbose` | off | Log at debug level. |
| `--format` | `text` | `text` or `json`; `dot` only for `graph` and `affected`. Any other value, or `dot` on another command, exits 1. |

With `--format json`, standard output carries only the JSON result; Terraform's own output moves to standard error. Logs always go to standard error, as `slog` text lines, or JSON lines with `STACKORDER_LOG_FORMAT=json`.

### Where the facts come from {#context}

In GitHub Actions (`GITHUB_ACTIONS=true`) the CLI reads the repository, commit, event, pull request number, workflow run id and attempt from the `GITHUB_*` variables and the event payload at `GITHUB_EVENT_PATH`:

| Fact | Source |
| --- | --- |
| Repository | `GITHUB_REPOSITORY`, else the payload's `repository.full_name`, else the `origin` remote |
| Commit | The pull request head SHA from the payload for pull request events (`GITHUB_SHA` is the merge commit there), the `sha` input of a dispatched workflow, else `GITHUB_SHA` |
| Pull request | The payload's `pull_request.number`, else `refs/pull/<n>/…` in `GITHUB_REF` |
| Base | The pull request's base SHA, or the `before` commit of a push |
| Run id | `--run-id`, else `STACKORDER_RUN_ID`, else the `run_id` input of a dispatched workflow |
| Default branch | The payload's `repository.default_branch`, else `origin/HEAD` |

Outside Actions the commit is `HEAD`, the repository comes from the `origin` remote (`github.com:owner/repo.git` or `https://github.com/owner/repo`), and the default branch from `origin/HEAD`. Step outputs go to `GITHUB_OUTPUT` and a Markdown summary to `GITHUB_STEP_SUMMARY`, when those variables are set.

### Talking to the server {#server}

In Actions the CLI requests an OIDC token from `ACTIONS_ID_TOKEN_REQUEST_URL` for every call, with the audience `STACKORDER_OIDC_AUDIENCE` or, when that is unset, the server URL with any trailing slash removed, and sends it as `Authorization: Bearer <token>`. Outside Actions it sends `STACKORDER_API_KEY` instead.

Network errors, timeouts, `429 Too Many Requests` (from a rate limiter or reverse proxy in front of the server) and 5xx answers are retried three times, after 200 ms, 800 ms and 2 s, each attempt bounded by 30 s. When a retried answer carries a `Retry-After` header, in either its seconds or its HTTP-date form, the CLI waits the longer of it and the backoff, capped at one minute; a header that asks for longer stops the retries at once. A server that still does not answer is *unreachable*: `resolve`, `plan` and `drift` degrade to a local, `unconfirmed` result, and `apply` refuses (exit 3). Every other 4xx answer is never retried. Each attempt requests a fresh OIDC token, so a retry never replays one.

When a result is unconfirmed in Actions, the CLI creates a neutral check run with `STACKORDER_GITHUB_TOKEN`, or `GITHUB_TOKEN` when that is unset or empty (`stackorder/resolve` or `stackorder/plan: <key>`), so the pull request shows why, and writes a warning annotation. When a failed [`resolve`](#resolve) cannot be reported to the server, it creates a failed `stackorder/resolve` check the same way. Without either token it only warns.

### Stack keys {#stack-keys}

`--stack` takes a stack key: the directory, `infra/network`, or the directory and an instance, `infra/network:production`. For a directory with [instances](/configuration/instances), declared in `instances` or derived from `from_var_files`, the suffix must name one of them, and a bare path is an error that lists them. For a directory without, the suffix is a Terraform workspace: the stack's `workspace` when it sets one, or an ad hoc workspace otherwise. An ad hoc suffix must be a valid [instance name](/configuration/instances#keys): a letter or digit followed by letters, digits, `.`, `_` and `-`, at most 64 characters, and not `default` in any letter case.

The CLI loads the stack's effective configuration for that instance, from the root `stackorder.yaml` and the directory's `.stackorder.yaml` in the checkout: its backend configuration, var files, environment variables and workspace.

## `resolve` {#resolve}

```text
$ stackorder resolve --help
Scan the repository, resolve the affected stacks with the server and write the plan matrix

Usage:
  stackorder resolve [flags]

Flags:
      --base string      base ref to diff against (default: the pull request base, else the merge base with origin/<default branch>)
  -h, --help             help for resolve
      --stacks strings   restrict the run to these stack keys, comma separated

Global Flags:
      --format string      output format: text, json, or dot where it applies (default "text")
      --repo-root string   repository root (default GITHUB_WORKSPACE, else the git top level)
      --server string      server base URL; empty means local mode (env STACKORDER_SERVER_URL)
  -v, --verbose            log debug output
```

Loads `stackorder.yaml`, scans the `stacks.discover` paths and module directories, parses `module` sources, `terraform_remote_state` blocks and `stackorder_outputs` blocks, and lists the paths changed between the merge base of the base ref and `HEAD`. Only committed changes count.

A Terraform or OpenTofu file that the scan reads and cannot parse fails the command before anything is resolved, with every [syntax error](/guide/concepts#stacks) as `file:line: summary`, so nothing is planned and, on a push to the default branch, no graph is recorded. [`graph`](#graph), [`affected`](#affected) and [`validate`](#validate) fail on the same files.

The base is, in order: `--base`; the pull request's base SHA; the `before` commit of a push; the merge base of `origin/<default branch>` (or `origin/main` when the default branch is unknown) and `HEAD`. Without any of them the command fails with `no base to diff against; pass --base`.

In Actions, with a server, it registers the run (`POST /v1/runs`), uploads the graph (`POST /v1/runs/{id}/graph`) and writes the server's answer. Without a server, or when the server is unreachable, it resolves locally with the same algorithm and marks the result `unconfirmed`. Any other server error fails the command.

When the command fails on a `pull_request` event with a server before the server has resolved the commit, because the configuration, the scan, the base, the changed paths or the server's answer failed, it registers the run if it has not, and reports the error, redacted and cut to 4 KB, with [`POST /v1/runs/{id}/resolve-failure`](/reference/api#resolve-failure). The server fails the run, `stackorder/resolve` and `stackorder/plan`, so a required `stackorder/plan` fails with the reason instead of waiting. When the server is unreachable, refuses to register the run or the report, or predates the endpoint, the CLI creates a failed `stackorder/resolve` check with `GITHUB_TOKEN` that names both errors; it never creates `stackorder/plan`, which only the App reports. A `409` answer, for a pull request that has moved on or a run already closed, reports nothing. The command exits non-zero either way. See [`stackorder/plan` never appears](/operations/troubleshooting#plan-missing).

On a push to the default branch in Actions, `resolve` does not resolve a pull request: it scans the repository and records the scanned graph as the repository's default-branch graph with [`PUT /v1/repos/{owner}/{repo}/default-graph`](/reference/api#default-graph), then prints whether it was recorded. It writes no matrix, diffs no paths, and never resolves locally. The server records the graph only when the pushed commit is still the branch head, so a superseded or force push records nothing. Without a server, or when the server is unreachable, it records nothing and succeeds.

::: warning Outside Actions
Outside Actions, `resolve` asks the server only when both a server and `STACKORDER_API_KEY` are set, and the server refuses to register a plan run for an API key (`400 invalid`, "a manual run applies"), so the command exits 1. On a laptop, use [`affected`](#affected), which never talks to the server, or unset `STACKORDER_SERVER_URL` or `STACKORDER_API_KEY` for `resolve`.
:::

For a pull request from a fork it plans nothing: it writes empty outputs with `unconfirmed=true`, a notice, and a neutral `stackorder/resolve` check. A dependency cycle prints each cycle, `cycle: a -> b -> a`, and exits 1. In Actions, a matrix of more than 256 entries, the most jobs GitHub Actions generates from one matrix, exits 1 with the count and writes no outputs; a local resolution also creates a failed `stackorder/resolve` check. The server refuses such a graph upload itself and fails the run, so the command fails on the server's answer. See [Large repositories](/configuration/workflows#large-repositories).

The text output is the run id, when there is one, and a table:

```text
WAVE  STACK                REASONS      ENVIRONMENT
0     stacks/prod/vpc      module       production
0     stacks/staging/vpc   module       staging
1     stacks/prod/apps     reads_state  production
1     stacks/prod/eks      reads_state  production
1     stacks/staging/apps  dependent    staging
```

A stack locked by another pull request gets a fifth column, `locked by PR #41`. `--format json` prints the [`ResolveResponse`](/reference/api#upload-graph).

| Output | Meaning |
| --- | --- |
| `run-id` | The Stackorder run id; empty when resolved locally |
| `matrix` | `{"include": [...]}`, one [matrix entry](/reference/actions#matrix-entry) per affected stack |
| `waves` | The stack keys by wave index, as a JSON array of arrays |
| `affected` | The affected stack keys, as a JSON array, sorted by wave then key |
| `count` | The number of affected stacks |
| `unconfirmed` | `true` when the result was computed locally |

`resolve` exits 0 whether or not stacks are affected.

## `plan` {#plan}

```text
$ stackorder plan --help
Plan one stack, summarize and redact the plan, and report it to the server

Usage:
  stackorder plan --stack <key> [flags]

Flags:
  -h, --help                  help for plan
      --lock-timeout string   how long to wait for a state lock another process holds, such as 10m; 0 fails at once (default state_lock_timeout, else 5m)
      --out string            plan file to write (default <plan dir>/<artifact>.tfplan)
      --refresh-only          plan with -refresh-only, so the apply writes the changes made outside Terraform or OpenTofu into state
      --replace stringArray   plan with -replace=<address> for this resource address; repeat for more
      --run-id string         server run id (env STACKORDER_RUN_ID)
      --stack string          stack key: path or path:instance

Global Flags:
      --format string      output format: text, json, or dot where it applies (default "text")
      --repo-root string   repository root (default GITHUB_WORKSPACE, else the git top level)
      --server string      server base URL; empty means local mode (env STACKORDER_SERVER_URL)
  -v, --verbose            log debug output
```

1. Loads the stack's effective configuration and detects the tool (see [Tool selection](#tool)). Every step below runs with the `plan` values of the stack's [`env`](/configuration/instances#env). In a job the server dispatched, one whose event carries a `run_id` input, it reads the run with `GET /v1/runs/{id}` and takes the [plan variant](#variants) of the stack's row.
2. Runs the `pre-plan` [hook](/configuration/workflows#hooks).
3. Runs `init -input=false -no-color`, with one `-backend-config=<value>` per entry of the stack's [`backend_config`](/configuration/instances#backend-config) (files as absolute paths), then one per item of `STACKORDER_BACKEND_CONFIG`, and `-reconfigure` when the stack has a `backend_config`. Then, for a stack with a workspace, it runs `workspace select -or-create <workspace>`. When the stack had a `.terraform.lock.hcl` and `init` added an `h1:` checksum to it, the CLI warns that the [provider plugin cache](/configuration/workflows#plugin-cache) could not serve those providers.
4. Runs `plan -input=false -no-color -detailed-exitcode -out=<plan file>`, with `-refresh-only` or one `-replace=<address>` per address of a [plan variant](#variants), then one `-var-file=<path>` per [var file](/configuration/instances#var-files) of the stack, then the [state lock flags](#state-lock). A var file that does not exist fails the plan with an error that names it.
5. Writes `show -json` of the plan next to the plan file, as `<artifact>.json`, and builds the summary: adds, changes, destroys, replaces, imports, moves, forgets, output changes and the addresses of each, and, for a refresh-only plan, the managed resources its `resource_drift` changes or deletes.
6. Unless the stack's `plan_output` is `summary`, captures `show -no-color`, redacts it and cuts it at 256 KB.
7. Runs the `post-plan` hook, with `STACKORDER_PLAN_FILE` and `STACKORDER_PLAN_JSON` set.
8. Writes the [files the apply needs](/configuration/stack-yaml#plan-files) next to the plan file, as `<artifact>.tgz`: the stack's `.terraform.lock.hcl` and the files matching its `apply.plan_files`, leaving out those git tracks, at their paths relative to the repository root. With `--out`, the archive takes the plan file's name with `.tgz` in place of its extension, or with `.tgz` added when the extension already is `.tgz` in any letter case. With none, it writes no archive and removes an earlier one.
9. Posts the result to `POST /v1/runs/{id}/stacks/{key}/result`, when a server and a run id are set (and, outside Actions, `STACKORDER_API_KEY`). Otherwise the result is `unconfirmed`.

Every result, of `plan`, `apply` and `drift`, carries the backend `init` recorded, with the stack's `backend_config` and `STACKORDER_BACKEND_CONFIG` merged in, as `backend`. For an `s3` backend with a bucket and a key it also carries `state`: the bucket, the full object key, with the `workspace_key_prefix` and workspace when the tool uses a workspace other than `default`, the region, and the S3 `endpoint` when the backend names one. The workspace is found as the tool finds it: a non-empty `TF_WORKSPACE`, else the workspace `init` and `workspace select` left in the data directory, else `default`. `state` is left out when workspace selection fails. The server records it from apply and drift results as the place to read the stack's [shared outputs](/configuration/outputs#state-location) from.

Results of `apply` and `drift` also carry `resources`, the stack's [resource list](/guide/concepts#resources), read from its state as their steps below say; `plan` never reads one. The CLI runs `show -json -no-color` without a plan file and captures the state it prints without streaming it to the job log or writing it to disk, since it holds every attribute value in clear text. It keeps only each managed resource's address, type, module address, provider, and tainted and deposed flags, then drops the state. A read has 5 minutes and is skipped once the job is cancelled. A failed read only warns: the result carries no list and the exit code is unchanged. The list is cut to fit 64 KB under the server's 1 MB result limit, keeping the first items by address and setting `truncated`. If the server still answers `413`, or `400 invalid` with a `details.field` starting with `resources`, the CLI warns and posts the result once more without the list. The list is part of `result` in `--format json` output, but never goes to `GITHUB_OUTPUT`, the step summary or a file.

The plan file is `<plan dir>/<artifact>.tfplan`, where the plan dir is `STACKORDER_PLAN_DIR` (default `.stackorder/plans`, relative to the repository root, so local plans write their files under `.stackorder/plans/` in the checkout; add it to `.gitignore`) and the artifact is `stackorder-plan-<slug>-<sha>`, where the slug is the key with `/` and `:` replaced by `-`, then `-` and the first 8 hex characters of the key's SHA-256 (`stackorder-plan-stacks-prod-vpc-69df0ef0-<sha>`), so keys such as `a/b` and `a-b` get different artifacts. Outside a git checkout the SHA part is `local`. A key too long for a file name is cut: the slug loses the end of the key, cut at a UTF-8 boundary, and ends with `-` and the first 16 hex characters of the key's SHA-256 in place of 8, so keys that differ only after the cut still get different artifacts, and the artifact name is at most 248 bytes, so `<artifact>.tfplan` fits in the 255 bytes Linux and macOS allow in a file name. With a 40-character SHA, keys of up to 182 bytes are never cut.

The text output is one line, `stacks/prod/vpc: 4 to add, 0 to change, 0 to destroy, 0 to replace, 2 output changes`, after Terraform's own output. The four counts are always there; `N to import`, `N moved`, `N to forget`, `N changed outside Terraform or OpenTofu` and `N output changes` follow, in that order, only when they are not zero, and a plan with no changes reads `no changes`. `--format json` prints `{"stack", "run_id", "plan_file", "plan_files", "unconfirmed", "result"}`, where `plan_files` is the archive's path, left out when there is none, and `result` is the [`StackResult`](/reference/api#stack-result) that was, or would have been, posted.

| Output | Meaning |
| --- | --- |
| `has-changes` | `true` when the plan changes resources or outputs |
| `plan-file` | The absolute path of the plan file |
| `plan-files` | The absolute path of the archive of files the apply needs, `<artifact>.tgz`, or empty when there is none |
| `artifact` | The artifact name for the plan file |
| `summary` | The plan summary, as JSON, or `null` when the plan failed |
| `unconfirmed` | `true` when the result was not confirmed by the server |

`plan` exits 0 when the plan succeeds, whether or not it has changes, and also when the server was unreachable and the result is `unconfirmed`. A failed `init`, `plan` or hook exits 1 after the failure is reported. A result the server refuses, such as one for a superseded run, exits 3.

## `apply` {#apply}

```text
$ stackorder apply --help
Apply one stack's plan after confirming the run, its commit and its lock with the server

Usage:
  stackorder apply --stack <key> --run-id <id> [flags]

Flags:
  -h, --help                  help for apply
      --local                 apply from outside GitHub Actions through a manual run; needs STACKORDER_API_KEY
      --lock-timeout string   how long to wait for a state lock another process holds, such as 10m; 0 fails at once (default state_lock_timeout, else 5m)
      --plan-file string      saved plan to apply (default <plan dir>/<artifact>.tfplan)
      --refresh-only          plan with -refresh-only, so the apply writes the changes made outside Terraform or OpenTofu into state
      --replace stringArray   plan with -replace=<address> for this resource address; repeat for more
      --run-id string         server run id (env STACKORDER_RUN_ID)
      --stack string          stack key: path or path:instance

Global Flags:
      --format string      output format: text, json, or dot where it applies (default "text")
      --repo-root string   repository root (default GITHUB_WORKSPACE, else the git top level)
      --server string      server base URL; empty means local mode (env STACKORDER_SERVER_URL)
  -v, --verbose            log debug output
```

In Actions, before touching anything, `apply` confirms with `GET /v1/runs/{id}` that:

- the run is `planned` or `applying`, and the stack is part of it and `planned` or `applying`;
- the run still holds the stack's orchestration lock (the row's `lock` names this run), so a stack unlocked or taken by another run mid-apply is not applied;
- the run's SHA equals the job's commit (the dispatch `sha` input, falling back to `GITHUB_SHA`) and the checkout's `HEAD`.

Any mismatch, no server, or an unreachable server is a refusal: exit 3, fail closed.

When it is about to read a saved plan file, because the file exists and either `apply.from_plan` is `true` or the row lists `replan_after` stacks, `apply` also compares the tool and version it runs, as `version -json` reports them, with the `tool` and `tool_version` the run row records for the plan. They must be equal, so `1.9` does not match `1.9.5`: Terraform and OpenTofu refuse a plan file another version wrote. On a mismatch it refuses with exit 3, before `init`, naming both versions and asking for `stackorder plan`. A row without a recorded version, from a plan an older server recorded, is not compared. See [Tool version](/guide/how-it-works#tool-version).

When the plan file exists and `<artifact>.tgz` sits next to it, as the [`apply` action](/reference/actions#apply) downloads them together, `apply` first restores the [files the plan wrote](/configuration/stack-yaml#plan-files) into the checkout, so `init` uses the plan's lock file and the apply finds the files the plan read. It keeps the checkout's copy of a file git tracks, with a warning, also inside a submodule, also when the archive names it in another letter case on a case-insensitive filesystem, and replaces an untracked one with a new file, so a hard link to it is left alone. An entry that is not a regular file, is not a clean repository relative path, is inside a `.git` directory in any letter case, the checkout's git directory, `.stackorder/hooks` or the stack's data directory, would be written through a symbolic link, would replace something that is not a regular file, the plan file, its JSON, the archive or the Terraform or OpenTofu binary apply runs, or names a file another entry sits under is refused with exit 3, before `init` and before any file of the archive is written, as is an archive that does not read, including one whose gzip checksum fails, or a checkout whose tracked files or git directory git cannot list, or whose `.stackorder/hooks` or data directory is a symbolic link that does not resolve. The one exception is a file and a directory whose names differ only in letter case, which a plan on a case-insensitive filesystem cannot write: restoring such an archive on a case-insensitive filesystem fails when it reaches the second of them, after earlier files are written, and still before `init`. It restores them whatever `apply.from_plan` says and before a re-plan too, since a new plan made with the reviewed lock file selects the same providers.

Then it runs `init`, with the same backend configuration as `plan`, and chooses what to apply. A row with `replan_after` stacks runs the `pre-plan` hook before `init`, as `plan` does, so a var file the hook writes is there for the new plan. Every step runs with the `apply` values of the stack's `env`, the re-plan included.

| Situation | What happens |
| --- | --- |
| The run row lists stacks in `replan_after`, whose plans change outputs and which applied before it | The stack is planned again whatever `apply.from_plan` says, with a warning, into `<plan file>.replanned.tfplan`, or, when that name would be longer than 255 bytes, `<name>.replanned.tfplan` in a new `replanned-*` directory next to the plan file, where the name is the artifact name cut the same way to 238 bytes, so the saved plan stays as reviewed. A complete new plan that changes nothing, counting forgets, moves, imports and outputs, is not applied, and neither apply hook runs. A new plan that makes the same resource and output changes as the saved plan, with the same planned values, import ids and resource identities, the same destroyed and forgotten objects where the provider reports no identity, and the same action invocations, is applied. A plan Terraform did not complete, such as one with deferred changes, is refused like any other. |
| The plan file exists and `apply.from_plan` is `true` (the default) | The saved plan is applied. |
| The plan file exists and `apply.from_plan` is `false` | The stack is planned again, and applied only if the new plan's resource address set, the addresses it creates, updates, destroys, replaces or forgets, equals the one recorded in the run. |
| The plan file is missing, such as an expired artifact | The same re-plan and comparison, with a warning. With `apply.from_plan` `true`, the apply gate refuses a stack whose artifact its plan's workflow run does not list, so this covers an artifact that expired or could not be downloaded. |

A re-plan passes the stack's var files. `apply <plan file>` passes none: the plan file holds the values of every variable, and only [ephemeral variables](/configuration/instances#ephemeral) take their value from the apply's environment.

A re-plan whose addresses differ, or a run that recorded no summary to compare with, is refused with exit 3 and the differing addresses. A re-plan after `replan_after` stacks whose changes differ from the saved plan, or with no saved plan to compare with, is refused with exit 3, names those stacks, and reports the new plan's summary and text. The `pre-apply` hook runs before `apply -input=false -no-color <plan file>`, with the [state lock flags](#state-lock) before the plan file, and the `post-apply` hook after a successful apply. Once the tool has run, whether the apply succeeded or failed, `apply` reads the resource list from the stack's state, after the `post-apply` hook, as its last step before reporting. An apply that stops before the tool runs, refused or failing in `init` or the `pre-apply` hook, reads none. Once the run is confirmed, the result is posted whatever happens: a failed apply exits 1 after reporting, and a failed post after a successful apply exits 1. A failing `post-apply` hook reports the stack as `failed` too, with the hook's exit code and its output as the error text; the apply's resources and state are still reported, because the state did change, but the server blocks the stack's dependents in later waves, and the command exits 1.

A row with a [plan variant](#variants) is planned again with it, and a refresh-only plan's address set includes the resources it found changed outside Terraform or OpenTofu, so an ordinary new plan never matches it.

**`--local`.** Outside Actions, `apply` needs `--local`, a server and `STACKORDER_API_KEY`, and takes neither `--run-id` nor `--plan-file`. `--replace` and `--refresh-only` are taken only with `--local`, which plans with them and reports them, so the manual run records the variant. It starts a manual run with `POST /v1/runs` (`trigger: manual`, `mode: apply`, `stacks: [<key>]`), which makes the server take the stack's lock before it answers, plans afresh, applies, and posts the result, which releases the lock. It warns when the working tree has uncommitted changes, because it applies what is on disk. An unreachable server is a refusal, exit 3.

| Output | Meaning |
| --- | --- |
| `summary` | The applied plan's summary, as JSON |

## `drift` {#drift}

```text
$ stackorder drift --help
Check one stack for drift; exits 2 when it drifted

Usage:
  stackorder drift --stack <key> [flags]

Flags:
  -h, --help                  help for drift
      --lock-timeout string   how long to wait for a state lock another process holds, such as 10m; 0 fails at once (default state_lock_timeout, else 5m)
      --run-id string         server run id (env STACKORDER_RUN_ID)
      --stack string          stack key: path or path:instance

Global Flags:
      --format string      output format: text, json, or dot where it applies (default "text")
      --repo-root string   repository root (default GITHUB_WORKSPACE, else the git top level)
      --server string      server base URL; empty means local mode (env STACKORDER_SERVER_URL)
  -v, --verbose            log debug output
```

Runs `init` and `plan -detailed-exitcode` into a temporary plan file, with the same backend configuration and var files as `plan`, the `drift` values of the stack's `env` and the `drift` values of its [state lock settings](#state-lock), summarizes it, and posts the result like `plan` does. It runs no hooks. After the plan, whatever its outcome, as long as `init` succeeded, it reads the resource list from the stack's state as `apply` does. That is the state as stored, not the plan's refreshed copy, so a resource deleted outside Terraform stays listed and the drift summary marks it. The text output is `stacks/prod/vpc: no drift` or `stacks/prod/vpc: drifted: …`.

| Output | Meaning |
| --- | --- |
| `drifted` | `true` when the plan found changes |
| `summary` | The plan summary, as JSON |

`drift` exits 0 without drift, 2 with drift, and 1 when the check itself failed. The [`drift` action](/reference/actions#drift) turns exit 2 into a successful step.

## `check` {#check}

```text
$ stackorder check --help
Record a named policy or cost check verdict on a stack

Usage:
  stackorder check --stack <key> --run-id <id> --name <n> --status pass|fail|warn [flags]

Flags:
      --details-file string   file whose contents are sent as the details
      --details-url string    link to the full report
  -h, --help                  help for check
      --name string           check name, shown as stackorder/<name>: <stack>
      --run-id string         server run id (env STACKORDER_RUN_ID)
      --stack string          stack key: path or path:instance
      --status string         verdict: pass, fail or warn
      --summary string        one line summary

Global Flags:
      --format string      output format: text, json, or dot where it applies (default "text")
      --repo-root string   repository root (default GITHUB_WORKSPACE, else the git top level)
      --server string      server base URL; empty means local mode (env STACKORDER_SERVER_URL)
  -v, --verbose            log debug output
```

Posts a named verdict to `POST /v1/runs/{id}/stacks/{key}/checks/{name}`, usually from a [hook](/configuration/workflows#named-checks). It needs a server, a run id (`--run-id`, `STACKORDER_RUN_ID` or the dispatch input) and, outside Actions, `STACKORDER_API_KEY`. `--summary` is cut at 4 KB and the contents of `--details-file` at 64 KB, both redacted.

The server shows the verdict as the check run `stackorder/<name>: <key>`, `pass` as success, `warn` as neutral and `fail` as failure, and the apply gate honours it: `pass` and `warn` pass, `fail` refuses. Names are letters, digits, `-`, `_` and `.`, up to 64 characters; `resolve`, `plan` and `apply` are reserved.

The text output is `stackorder/policy: stacks/prod/vpc: pass`; `--format json` prints the stored [`Check`](/reference/api#check-verdict).

## `graph` {#graph}

```text
$ stackorder graph --help
Scan the repository and print its dependency graph (--format text, json or dot)

Usage:
  stackorder graph [flags]

Flags:
  -h, --help   help for graph

Global Flags:
      --format string      output format: text, json, or dot where it applies (default "text")
      --repo-root string   repository root (default GITHUB_WORKSPACE, else the git top level)
      --server string      server base URL; empty means local mode (env STACKORDER_SERVER_URL)
  -v, --verbose            log debug output
```

Scans the repository and prints the dependency graph. It needs no server and no credentials.

### What the scan reads {#scan-scope}

Inside a git work tree, the scan that `graph`, `affected`, `validate` and `resolve` run skips the untracked files and directories that git ignores through `.gitignore`, `.git/info/exclude` or `core.excludesFile`, as well as every `.git`, `.terraform` and `node_modules` directory. A working tree therefore yields the graph the resolve job would build from a clean checkout of the same changes: a gitignored copy of a stack's configuration, a gitignored `*_override.tf` file, a gitignored `from_var_files` match, a gitignored `.stackorder.yaml` and a gitignored `.terraform-version`, `.opentofu-version` or `.tool-versions` are not read, hashed or discovered, and git does not list the contents of an ignored directory either. Tracked files are always scanned, and so are untracked files that git does not ignore, such as a new stack that is not staged yet. The root `stackorder.yaml` is read even when git ignores it, as every command reads it. A file that the configuration names, such as a `backend_config` file or a var file, and a local module `source` inside an ignored directory, are still read. Outside a git work tree, or without git, every file is scanned.

```text
6 stacks, 3 modules, 7 edges

stacks/prod/apps
  reads_state  stacks/prod/vpc (inferred)

stacks/prod/eks
  reads_state  stacks/prod/vpc (inferred)
  uses_module  stackorder/example-infra//modules/eks

stackorder/example-infra//modules/eks (local module)
  uses_module  stackorder/example-infra//modules/common
```

Each node lists its outgoing edges, pointing at what it depends on. Git module edges show their `@ref`; cross-repository stacks are marked `(external)`. `--format json` prints the [`Graph`](/reference/api#upload-graph), and `--format dot` writes Graphviz:

```sh
stackorder graph --format dot | dot -Tsvg > graph.svg
```

## `affected` {#affected}

```text
$ stackorder affected --help
Print the stacks a change affects, by wave; exits 2 when any stack is affected

Usage:
  stackorder affected --base <ref> [flags]

Flags:
      --base string   base ref to diff HEAD against (default: the pull request base, else the merge base with origin/<default branch>)
  -h, --help          help for affected

Global Flags:
      --format string      output format: text, json, or dot where it applies (default "text")
      --repo-root string   repository root (default GITHUB_WORKSPACE, else the git top level)
      --server string      server base URL; empty means local mode (env STACKORDER_SERVER_URL)
  -v, --verbose            log debug output
```

Resolves locally, like `resolve` without a server, and prints the same table. `--format json` prints the `ResolveResponse`; `--format dot` prints the graph with the affected stacks highlighted and labelled with their wave. It never talks to the server and writes no step outputs.

`affected` exits 2 when at least one stack is affected, 0 when none is, and 1 on a cycle or an error.

## `validate` {#validate}

```text
$ stackorder validate --help
Check stackorder.yaml, the .stackorder.yaml files and the dependency graph; needs no server

Usage:
  stackorder validate [flags]

Flags:
  -h, --help     help for validate
      --strict   exit 1 on warnings as well as errors

Global Flags:
      --format string      output format: text, json, or dot where it applies (default "text")
      --repo-root string   repository root (default GITHUB_WORKSPACE, else the git top level)
      --server string      server base URL; empty means local mode (env STACKORDER_SERVER_URL)
  -v, --verbose            log debug output
```

Parses the root `stackorder.yaml` and every `.stackorder.yaml` file, then scans the repository and checks the graph, reporting everything [`graph`](#graph) and [`affected`](#affected) would reject — unsupported versions, unknown keys, invalid globs and patterns, and dependency cycles — and every warning a scan reports. It is the check to run in a pull request or a pre-commit hook before anything talks to the server; it needs no server and no credentials. It reads the files the [scan](#scan-scope) reads, so files that git ignores are neither parsed nor scanned.

`validate` warns about `stackorder.yml` at the repository root and `.stackorder.yml` in any scanned directory, even when another file fails to parse. Stackorder ignores these files. If both extensions are present, copy any settings you want to keep into the corresponding `.yaml` file.

Each problem is one diagnostic with a severity, a message, and, where the loader knows them, the file and the line. Errors are the problems that make the configuration invalid; warnings leave it usable. The command parses every configuration file before it stops, so one run reports the problems of several files at once. When a `stackorder.yaml` or `.stackorder.yaml` file does not parse it is not possible to build the graph, so the graph checks are skipped until the files parse. A Terraform or OpenTofu file that the scan reads and cannot parse is an error with its file, line and column, one per syntax error, and the graph checks and other scan warnings wait until it parses too.

```text
stackorder.yaml:7: error: unknown field "paralel"
stacks/prod/vpc/.stackorder.yaml: error: depends_on[0]: "/abs": stack path must be repository relative
invalid: 2 errors, 0 warnings
```

A Terraform syntax error, such as a `locals {` left open above the `terraform` block, reads:

```text
stacks/prod/app/backend.tf:1:8: error: Unclosed configuration block
invalid: 1 error, 0 warnings
```

Once the files parse, the graph checks run, so a clean-parse repository reports its cycles and the scan's warnings instead:

```text
error: dependency cycle: stacks/prod/eks -> stacks/prod/vpc -> stacks/prod/eks
warning: stacks/prod/db: var file stacks/prod/db/prod.tfvars does not exist
invalid: 1 error, 1 warning
```

`--format json` prints a `ValidationReport`: `valid`, the `errors` and `warnings` counts, and `diagnostics`, each a `{severity, message, file, line, column}` where `file` is repository relative, and `line` and `column` are 1-based and left out when the loader does not know them. The shape is stable; fields are only ever added.

```json
{
  "valid": false,
  "errors": 1,
  "warnings": 0,
  "diagnostics": [
    { "severity": "error", "message": "unknown field \"paralel\"", "file": "stackorder.yaml", "line": 7 }
  ]
}
```

In GitHub Actions `validate` also writes each diagnostic as a [workflow annotation](https://docs.github.com/actions/using-workflows/workflow-commands-for-github-actions) (`::error file=…,line=…::` or `::warning::`), so the problems appear on the pull request's files and in the run's summary. The reusable plan workflow has no step for it, so run it in a job of its own beside the plan job, as [Workflows](/configuration/workflows#validate) shows, or as a step before `resolve` in a workflow [built from the actions](/reference/actions#custom).

`validate` exits 0 when there are no errors, and 1 when there is at least one error. Warnings do not fail the command unless `--strict` is given, which also exits 1 when there are only warnings; the summary line then reads `failing: 0 errors, N warnings (--strict)` so the last line agrees with the exit code.

## `unlock` {#unlock}

```text
$ stackorder unlock --help
Release orchestration locks through the server, audited

Usage:
  stackorder unlock <key>... [flags]

Flags:
      --force-state     release a lock left by a job that died mid-apply
  -h, --help            help for unlock
      --reason string   why the lock is released, recorded in the audit log

Global Flags:
      --format string      output format: text, json, or dot where it applies (default "text")
      --repo-root string   repository root (default GITHUB_WORKSPACE, else the git top level)
      --server string      server base URL; empty means local mode (env STACKORDER_SERVER_URL)
  -v, --verbose            log debug output
```

Releases the orchestration lock on each named stack with `POST /v1/unlock`, whoever holds it. It needs a server and `STACKORDER_API_KEY`, and a repository it can tell from `GITHUB_REPOSITORY` or the `origin` remote. Every release is audited, and the pull request that held the lock gets a comment.

```text
released stacks/prod/vpc (run 5b8e1f2a-3c4d-4e5f-8a9b-0c1d2e3f4a5b, PR #41, taken 2026-09-27T16:02:11Z)
stacks/prod/apps: no lock held
```

`--force-state` does not change what is released: it marks the release as following a runner that died mid-apply, and the comment on the pull request asks for the S3 state lock to be checked. Stackorder never touches the state lock. `--format json` prints one [`UnlockResponse`](/reference/api#unlock-by-key) with every released lock.

## `version` {#version}

```text
$ stackorder version --help
Print the stackorder version

Usage:
  stackorder version [flags]

Flags:
  -h, --help   help for version

Global Flags:
      --format string      output format: text, json, or dot where it applies (default "text")
      --repo-root string   repository root (default GITHUB_WORKSPACE, else the git top level)
      --server string      server base URL; empty means local mode (env STACKORDER_SERVER_URL)
  -v, --verbose            log debug output
```

```text
stackorder 1.0.0 (a1b2c3d, 2026-09-28T09:00:00Z, go1.26.0, linux/amd64)
```

`--format json` prints `{"version", "commit", "date", "go", "platform"}`.

## Exit codes {#exit-codes}

| Code | Meaning |
| --- | --- |
| `0` | Success. |
| `1` | Error: bad flags, a failed Terraform command or hook, a dependency cycle, a server error other than a refusal. |
| `2` | Changes found: `affected` found affected stacks, `drift` found drift. |
| `3` | Refused: the server answered `forbidden`, `conflict`, `refused`, `locked` or `superseded`, or `apply` failed closed. |

[Exit codes](/reference/exit-codes) has the full table, command by command.

## The state lock {#state-lock}

Terraform and OpenTofu take the stack's state lock for every `plan` and `apply`. `plan`, `apply` and `drift` pass `-lock-timeout=<duration>`, so a command that finds the lock held by another job waits for it instead of failing at once. The duration is `--lock-timeout` when given, else the stack's [`state_lock_timeout`](/configuration/stackorder-yaml#top-level) for the command's mode, else 5 minutes. A `state_lock_timeout` of `0` passes nothing, and the tool fails at once as it does by default; `--lock-timeout=0` passes `-lock-timeout=0s`. A re-plan inside `apply` uses the `apply` value. When the wait runs out, the stack fails with the tool's `Error acquiring the state lock`, whose lock info names the holder, unchanged in the result's error text.

With [`state_lock: false`](/configuration/workflows#state-lock) for the mode, `plan` and `drift` pass `-lock=false` and no timeout. `state_lock` never turns off the lock of `apply`.

The tool reads `TF_CLI_ARGS` and `TF_CLI_ARGS_plan` or `TF_CLI_ARGS_apply` from its environment, the job's or the stack's [`env`](/configuration/instances#env), and puts them before the arguments the CLI passes, `TF_CLI_ARGS_plan` or `TF_CLI_ARGS_apply` first, so a flag the CLI passed would override one set there, and one in `TF_CLI_ARGS` overrides one in the command's variable. The CLI reads them as the tool does: split into words, quotes included, where only a word that starts with `-` is a flag and the word after a flag that takes a value, such as `-var` or `-var-file`, is that value. `-var lock=true` is therefore not the `-lock` flag. When either variable already holds `-lock-timeout`, the CLI passes no timeout unless `--lock-timeout` is given, `0` included. The `-lock` the tool would use, the last one in that order, takes the place of `state_lock`: with `-lock` or `-lock=true` the CLI passes no `-lock=false` and sets the timeout as above, and with `-lock=false` it passes neither flag, so the command, `apply` included, runs without the lock.

## Refresh {#refresh}

`plan` passes `-refresh=false` when the stack's [`refresh`](/configuration/stackorder-yaml#refresh) is `false`, and so does `apply` for each new plan it makes: when `apply.from_plan` is `false`, when the plan file is missing, and after earlier stacks changed outputs. `drift` never passes it. The CLI reads `TF_CLI_ARGS` and `TF_CLI_ARGS_plan` as for [the state lock](#state-lock): when the last `-refresh` there is `-refresh=false`, the plan skips refresh too, and `drift` warns that it cannot find changes made outside Terraform or OpenTofu. Either way the result reports `no_refresh: true`, and the step summary says the plan was made without refresh. `apply` reports `no_refresh` only for a new plan that produced a summary, `false` when that plan refreshed, and leaves it out when it applies the saved plan, so the run keeps the refresh of the plan it applies.

## Plan variants {#variants}

A [plan variant](/reference/github-app#plan-variants) is requested on the pull request with `stackorder plan <key> --replace <address>` or `stackorder plan --refresh-only <key…>`, and travels with the run, so the workflows pass nothing for it. A `plan` job the server dispatched reads it from its stack's row in `GET /v1/runs/{id}`, plans with `-replace=<address>` for each address or with `-refresh-only`, and reports it back as the result's `variant`; the server records a result whose variant differs from the row's as failed. When the run cannot be read, the job warns and plans an ordinary plan, which the server refuses for a row with a variant. A plan in the pull request's own workflow never reads the run, since only the plans the server dispatches carry a variant. `apply` takes the variant of its row for each new plan it makes, and applies a saved plan, which holds its variant, unchanged.

`--replace <address>`, repeatable, and `--refresh-only` set the variant of `plan` and `apply --local` by hand; they cannot be combined, and an address that is not a managed resource address is refused with exit 1. On a dispatched `plan` whose run requests another variant, they are refused too. A refresh-only plan never passes `-refresh=false`, which Terraform and OpenTofu refuse with `-refresh-only`, so [`refresh: false`](#refresh) does not apply to it, and when `TF_CLI_ARGS` or `TF_CLI_ARGS_plan` passes `-refresh=false` it passes `-refresh=true` after it. [`drift`](#drift) never plans a variant.

## Cancelling a job {#cancel}

When `plan`, `apply` or `drift` gets `SIGINT` or `SIGTERM`, it sends a single interrupt to the running `terraform`, `tofu` or [hook](/configuration/workflows#hooks), so it can stop and release the state lock, and ignores any later signal. A tool that has not exited when the interrupt timeout runs out is killed. In Actions on Linux and macOS so is any process that an interrupted tool or hook leaves running in its process group, but not one that started its own session or process group, such as a daemon a hook started, which can keep using the state and the infrastructure after the job is cancelled. The CLI stops reading the output of such a process when the interrupt timeout runs out, so it does not hold up the report. On Windows, which has no interrupt to send, the CLI kills the tool at once, but not the processes it started, so a cancelled job there can leave the state lock held. A plan, apply or drift check that the interrupt stopped has the status `error` and an `interrupted` error text; one that had already finished keeps its result, without the [resource list](/guide/concepts#resources) when the interrupt cut short the read of the state that follows it. The CLI reports the result within the report timeout:

| | In GitHub Actions | Elsewhere |
| --- | --- | --- |
| Interrupt timeout, for `terraform`, `tofu` and hooks | 5 s | 2 min |
| Report timeout | 3 s | 30 s |

When GitHub Actions cancels a job, because a newer push cancelled it under `cancel-in-progress: true`, someone cancelled the workflow run, or the job reached its `timeout-minutes`, the runner sends `SIGINT` to each running step, `SIGTERM` 7.5 s later, and kills the step about 10 s after the first signal. The shorter timeouts fit the interrupt and the report inside that window. As soon as it is interrupted in Actions, the CLI also writes a warning annotation naming the mode and the stack: if the tool is killed before it exits, by the CLI after the interrupt timeout or with the job by the runner, the state lock may still be held. [Cancelled job left the state lock](/operations/troubleshooting#cancelled-job) says how to check it.

The signal reaches the CLI only when the step runs it as its own process, or passes the signal on to it, since the step's shell does not pass a signal on to a command it waits for. The composite actions of `stackorder/actions` do this from v1.3.2: `plan` and `apply` `exec` the CLI, and `drift`, which needs its exit code afterwards, runs it in the background and forwards `SIGINT` or `SIGTERM` to it as `SIGTERM`; with v1.3.1 or earlier a cancelled job kills the CLI and the tool without an interrupt or a result.

Do not cancel an apply in progress. Terraform seldom finishes the operations it has under way within 5 s, so resources it was creating can exist without being in state. A stack whose apply the interrupt stopped is `failed` once its result reaches the server, and one whose apply had already finished keeps its result; one whose result did not reach the server before the kill becomes `unknown` (see [Runner died mid-apply](/operations/troubleshooting#force-state)), except in a manual run, which stays `applying` with its lock held (see [Cancelled job left the state lock](/operations/troubleshooting#cancelled-job)).

## Environment {#environment}

| Variable | Purpose |
| --- | --- |
| `STACKORDER_SERVER_URL` | Server base URL, the default of `--server`; unset means local mode. |
| `STACKORDER_API_KEY` | Automation key for `apply --local`, `unlock`, `check`, and result posting outside Actions. |
| `STACKORDER_OIDC_AUDIENCE` | Audience requested for the runner token; defaults to the server URL with any trailing slash removed. When set, it is used as given, trimmed only of surrounding whitespace, with any trailing slash kept. It must equal the server's `STACKORDER_OIDC_AUDIENCE`. |
| `STACKORDER_RUN_ID` | Run id from the resolve step or the dispatch input, the default of `--run-id`. |
| `STACKORDER_TOOL`, `STACKORDER_TOOL_VERSION` | Override the configured tool and the expected version. |
| `STACKORDER_TERRAFORM_BIN`, `STACKORDER_TOFU_BIN` | The binary to run, as a name on `PATH` or a path. |
| `STACKORDER_BACKEND_CONFIG` | Extra `-backend-config` values for `init`, comma separated. |
| `STACKORDER_PLAN_DIR` | Where plan files are written, default `.stackorder/plans`; relative paths are taken from the repository root. Add `.stackorder/plans/` to the repository's `.gitignore`: local plans write there. |
| `STACKORDER_LOG_FORMAT` | `json` switches the logs on standard error to JSON. |
| `GITHUB_ACTIONS`, `GITHUB_*`, `ACTIONS_ID_TOKEN_REQUEST_URL`, `ACTIONS_ID_TOKEN_REQUEST_TOKEN`, `GITHUB_OUTPUT`, `GITHUB_STEP_SUMMARY` | Provided by the runner. |
| `STACKORDER_GITHUB_TOKEN` | The token for the fallback checks, from v0.8.0. The `resolve`, `plan` and `drift` actions set it from their `github-token` input, from `stackorder/actions` v1.4.0. The CLI removes it from the environment of Terraform, OpenTofu and the hooks, so a stack's providers never see it. `STACKORDER_GITHUB_TOKEN` cannot be set through `env`. |
| `GITHUB_TOKEN` | The token for the fallback checks when `STACKORDER_GITHUB_TOKEN` is unset or empty, as with `stackorder/actions` v1.3.2 or earlier, which set `GITHUB_TOKEN` to the `github-token` input. The CLI leaves it in the environment of Terraform, OpenTofu and the hooks, where the [GitHub provider](/configuration/workflows#github-provider) reads it when its `token` argument is not set. |

Terraform and OpenTofu run with the process environment without `STACKORDER_GITHUB_TOKEN`, then `TF_IN_AUTOMATION=1`, `TF_INPUT=0` and `CHECKPOINT_DISABLE=1`, then the stack's [`env`](/configuration/instances#env) for the command's mode, then the variables below. The [hooks](/configuration/workflows#hooks) get the process environment without `STACKORDER_GITHUB_TOKEN`, the stack's `env` and the same variables, without the three automation variables:

| Variable | Value |
| --- | --- |
| `STACKORDER_STACK` | The stack key, such as `infra/network:production` |
| `STACKORDER_STACK_PATH` | The stack directory, such as `infra/network` |
| `STACKORDER_INSTANCE` | The instance name, such as `production`; empty for a stack with no instances |
| `STACKORDER_RUN_ID` | The run id the CLI uses; empty when there is none |
| `STACKORDER_SERVER_URL` | The `--server` value; empty in local mode |
| `STACKORDER_REPOSITORY` | The repository as `owner/repo`, from `GITHUB_REPOSITORY`, the event payload or the `origin` remote; empty when none of them tells it |

The CLI sets each of these even when it is empty, so a value inherited from the job never disagrees with what the CLI uses. They are what the [`stackorder` provider](/configuration/outputs#consumer) reads to call the server from a stack's job.

## Tool selection {#tool}

The CLI runs `terraform` or `tofu` according to `tool` in the stack's effective configuration (default `terraform`), or `STACKORDER_TOOL` when set. It expects the binary on `PATH`, or in `STACKORDER_TERRAFORM_BIN` / `STACKORDER_TOFU_BIN`; install it with `hashicorp/setup-terraform` or `opentofu/setup-opentofu`. It runs `version -json` first, and warns when the binary is the other tool, does not match the stack's [tool version](/guide/how-it-works#tool-version), or does not satisfy the stack's `required_version`, and when a configured `tool_version` contradicts the stack's version file or `required_version`. `plan` and `drift` show the version and the file it comes from next to **Tool:** in the step summary. `apply` of a saved plan [refuses](#apply) instead when the binary is not the exact tool and version that made the plan.

## Secrets {#secrets}

The text the CLI sends to the server, the step summary or a fallback check (plan text, error text, check summaries and details) is redacted first. The redactor masks, as `***`:

- the bodies of PEM private key blocks, JSON web tokens, AWS access key ids and secret access key assignments, GitHub tokens (`ghp_`, `gho_`, `ghu_`, `ghs_`, `ghr_`, `github_pat_`) and Slack tokens;
- from v0.8.0, the password in a URL's userinfo, such as `postgres://app:***@db.acme.internal:5432/app` or a module source `git::https://acme-ci:***@git.acme.example/modules.git//vpc`, as written, so a percent-encoded password is masked encoded; the scheme, user name, host, port and path stay readable, and a URL with only a user name, such as `ssh://git@github.com/acme/infra.git`, is left as it is;
- quoted values assigned to names ending in `password`, `passwd`, `secret` or `token`, and `…PASSWORD=`, `…SECRET=` or `…TOKEN=` assignments;
- the value of every environment variable, from the process environment or the stack's `env`, whose name has a `SECRET`, `TOKEN`, `PASSWORD`, `PASSWD`, `PASSPHRASE`, `APIKEY`, `API_KEY`, `PRIVATE_KEY`, `PEM` or `CREDENTIAL(S)` component, such as `GITHUB_TOKEN`, `GITHUB_APP_PEM_FILE` or `DB_PASSWORD`, unless it is shorter than 4 characters, a boolean or a number. Where occurrences of these values overlap, such as one value that ends with the characters another starts with, the whole span they cover is masked as one `***`, together with any of the patterns above that it overlaps.
- the source lines a Terraform or OpenTofu diagnostic quotes from any file other than a `.tf`, `.tf.json`, `.tofu` or `.tofu.json` configuration file, such as a var file or a `backend_config` file. The `on <file> line <n>:` reference and the line numbers stay, so `   1: {"api_key":"…"}` becomes `   1: ***`. When output longer than a MiB loses the reference to the cut, the numbered lines that lead the kept output are masked whatever file they quote.

The resource list's addresses, types, module addresses and providers go through the same redactor. The list holds no attribute values, so this only guards against a secret in a `for_each` key of a resource or a module; items whose addresses become identical once masked are merged. The addresses in a plan summary are not redacted, because the re-plan before an apply compares them with the recorded ones. A resource whose address the redactor masked therefore matches no summary address, so it gets no drifted badge and no last change.

In Actions those environment values are also registered with `::add-mask::` before Terraform runs, and the output Terraform streams to the job log goes through the same redactor; each quoted source line it masks is registered with `::add-mask::` as well. Terraform itself masks the values of variables marked `sensitive` where it renders them, but not in the source lines of a var file it quotes under an error or a warning, which hold every value on those lines: a JSON var file written on one line puts all of them under any diagnostic that points into it.

## Installing

Releases on `stackorder/stackorder` tags `vX.Y.Z` ship `stackorder_X.Y.Z_<os>_<arch>.tar.gz` (`.zip` on Windows) for `linux`, `darwin` and `windows` on `amd64` and `arm64`, plus `stackorder_X.Y.Z_checksums.txt` with SHA-256 sums. In Actions, the [`setup` action](/reference/actions#setup) downloads and verifies the binary. From a checkout, `make build-cli` writes `bin/stackorder`.
