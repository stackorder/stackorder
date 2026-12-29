---
description: 'Reference for the root stackorder.yaml: stack discovery, instances, tool, backend and variables, environments, apply policy, propagation and drift schedule.'
---

# `stackorder.yaml`

The root `stackorder.yaml` sets the repository's discovery rules, stack instances, tool, backend and variable defaults, environment mapping, apply policy, propagation, drift schedule and shared outputs. Every key has a default, so the smallest valid file is one line:

```yaml
version: 1
```

Use the `.yaml` extension. Stackorder ignores a root `stackorder.yml` and warns about it during scanning and [validation](/reference/cli#validate), even if `stackorder.yaml` also exists.

The apply gate reads its policy from the copy of this file on the **default branch**, never from the copy in a pull request. A PR cannot loosen its own gate.

The server reads the file through the GitHub Contents API when it first sees a repository and on every push to the default branch. A missing file means the defaults. An invalid file on the default branch is ignored: the server keeps the previous configuration, logs a warning and records a `config_invalid` entry in the [audit log](/reference/api#audit). In a pull request, the CLI parses the PR's own copy and fails the resolve job when it is invalid.

| Setting | Read from |
| --- | --- |
| `stacks`, `modules`, `tool`, `tool_version`, `propagate.dependents` | The pull request's copy, for that pull request's plans; when it differs from the default branch's, the stacks the default branch's copy finds affected are planned too, with a warning, so a PR cannot drop stacks from its own plan |
| `apply`, `environments` for applies, `plan_output: summary`, `propagate.cross_repo`, `drift`, `outputs` | The default branch |
| `backend_config`, `var_files`, `env`, `state_lock_timeout`, `state_lock`, `refresh` | The commit being planned or applied, read by the CLI from its checkout |

## Full example

```yaml
version: 1

stacks:
  discover: ["stacks/**"]        # dirs with a terraform { backend "s3" {} } block
  exclude: ["stacks/bootstrap"]   # never stacks, whatever discover and include say
  ignore: ["**/*.md", "**/README*"]

modules:
  paths: ["modules/**"]           # module directories, never discovered as stacks

tool: tofu                        # or terraform; per-stack override allowed
tool_version: "1.9.0"

environments:                     # stack path prefix -> GitHub environment
  "stacks/prod/": production
  "stacks/staging/": staging

apply:
  mode: before_merge              # or on_merge
  require_approvals: 1
  require_codeowner_review: true  # an APPROVED review from the owning team, on head SHA
  allowed_teams: [platform-eng]   # who may comment `stackorder apply`; default is anyone with write
  four_eyes: true                 # applier must not be the PR author
  from_plan: true
  require_current_base: true      # refuse a plan the default branch changed since
  max_parallel: 6
  break_glass:
    teams: [acme/sre-oncall]      # who may comment `stackorder break-glass` during an incident
  skip_empty_plans: false         # true: a stack whose plan is empty is not applied
  check_owners:
    policy: [acme/security]       # who may comment `stackorder waive policy` on someone else's PR

propagate:
  dependents: true
  cross_repo: plan                # off | plan

drift:
  schedule: "0 6 * * 1-5"
  open_issue: true

plan_output: full                 # or summary

outputs:                          # who may read every stack's outputs through the server
  readers: ["stacks/prod/**"]     # unset shares nothing
  sensitive: withhold             # or share
```

## Keys

### Top level

| Key | Type | Default | Meaning |
| --- | --- | --- | --- |
| `version` | integer | `1` | Schema version. Only `1` is supported. |
| `tool` | `terraform` or `tofu` | `terraform` | The binary stacks run with. The CLI expects it on `PATH`. Overridable per stack. It also sets the files the scanner reads, as the tool loads them: `.tf` and `.tf.json` for `terraform`, and also `.tofu` and `.tofu.json` for `tofu`, where a `.tofu` or `.tofu.json` file replaces the `.tf` or `.tf.json` file of the same base name. A local module is read with the tool of each stack that calls it. |
| `tool_version` | string | empty | The tool version for this repository's stacks. It travels in each stack's matrix entry, where the reusable workflows install it, and the CLI warns when the binary it runs reports another version. Empty, each stack without its own `tool_version` plans with the version it declares: its nearest `.terraform-version` (`.opentofu-version` for `tofu`) or asdf `.tool-versions`, in its directory or a parent, else its `required_version` as a semver range, else the workflow's `tool-version` input; see the [order of precedence](/guide/how-it-works#tool-version). A value set here wins over those, with a warning when it differs from a stack's version file or does not satisfy its `required_version`. An apply installs the exact version that made the stack's plan instead (see [Tool version](/guide/how-it-works#tool-version)); pin an exact version, such as `"1.10.6"`, so plans are reproducible. Overridable per stack. |
| `environments` | map of key to environment name | `{}` | The GitHub environment each stack's applies run under. A key is a path prefix, `prefix:instance` or `:instance`; a value may be a template. See [Environment mapping](#environments). |
| `backend_config` | list of strings | `[]` | `-backend-config` values for `init`, for every stack: `name=value`, or a file relative to the repository root. Templates. It overlays every stack's `backend` block, so set it here only when every discovered stack has a partial `backend "s3" {}` block; otherwise set it in the `.stackorder.yaml` of the stacks that need it. See [Where to put it](./instances#backend-config-scope). |
| `var_files` | list of paths | `[]` | `-var-file` values for every plan, relative to each stack directory. Templates. See [`var_files`](./instances#var-files). |
| `env` | map of name to string or `{plan, apply, drift}` | `{}` | Environment variables for the tool and the hooks, for every stack. Templates. See [`env`](./instances#env). |
| `plan_output` | `full` or `summary` | `full` | How much of a plan reaches the server and the PR comment. `summary` sends no plan text, only resource counts and the addresses of changes; apply and drift jobs still report the stack's [resource list](/guide/concepts#resources). Overridable per stack. |
| `state_lock_timeout` | duration or `{plan, apply, drift}` | `5m` | How long `plan`, `apply` and `drift` wait for a state lock another job holds before failing, such as `90s` or `10m`; `0` fails at once. In the object form `drift` falls back to `plan`. Overridable per stack and instance, per mode. See [Waiting for the state lock](./workflows#state-lock). |
| `state_lock` | `true`, `false` or `{plan, drift}` | `true` | `false` runs plans and drift checks without taking the state lock, so the plan role can be read-only on state. An apply always takes it. Overridable per stack and instance, per mode. See [Waiting for the state lock](./workflows#state-lock). |
| `refresh` | boolean | `true` | `false` makes plans skip refreshing state: the plans of pull requests and the new plan an apply job makes pass `-refresh=false`. Drift checks always refresh. Overridable per stack and instance. See [Planning without refresh](#refresh). |
| `outputs` | `readers` and `sensitive` | unset | The stacks that may read the root-module outputs of every stack through the server, and whether sensitive outputs are served. A stack or an instance that sets its own `readers` replaces these. Read from the default branch. See [Shared outputs](./outputs). |

### `stacks`

| Key | Type | Default | Meaning |
| --- | --- | --- | --- |
| `stacks.discover` | list of directory globs | `["stacks/**"]` | A matching directory is a stack when it contains a `terraform` block with a `backend "s3"`. An empty list falls back to the default. |
| `stacks.include` | list of paths | `[]` | Directories that are stacks regardless of discovery. Paths are repository relative. A symbolic link to a directory is not followed: list its target. |
| `stacks.exclude` | list of directory globs | `[]` | Directories that are never stacks. It wins over both `stacks.discover` and `stacks.include`. |
| `stacks.instances.from_var_files` | glob | empty | A glob relative to each stack directory, such as `workspaces/*.tfvars.json`. Each matching file declares an instance, named by the file's base name up to its first `.`, and is that instance's var file, after the root and stack `var_files`. A name that is not a valid instance name is an error. A stack's own `instances` list wins over it, and a matched file it does not list is a warning. A file that git ignores declares nothing. See [Stack instances](./instances#from-var-files). |
| `stacks.ignore` | list of file globs | `["**/*.md", "**/README*"]` | Changed files matching these never affect a stack. Set `[]` to ignore nothing. |
| `stacks.ignore_lockfile` | boolean | `false` | Adds `**/.terraform.lock.hcl` to `stacks.ignore`, so provider lock file updates alone do not trigger plans. |

### `modules`

| Key | Type | Default | Meaning |
| --- | --- | --- | --- |
| `modules.paths` | list of directory globs | `["modules/**"]` | Directories that hold modules. They are never discovered as stacks, even with a `backend` block, and every one with `.tf`, `.tf.json`, `.tofu` or `.tofu.json` files is a local module node in the graph. Changes propagate from any local module a stack uses, inside these paths or not. An empty list falls back to the default. |

### `apply`

| Key | Type | Default | Meaning |
| --- | --- | --- | --- |
| `apply.mode` | `before_merge` or `on_merge` | `before_merge` | When applies happen. `before_merge` applies on the PR after a `stackorder apply` comment and keeps the default branch deployable. `on_merge` applies after the merge. |
| `apply.require_approvals` | integer, 0 or more | `0` | Approving reviews on the head commit the PR needs before an apply. Only reviews from users with push permission count, never the author's own, and a later `CHANGES_REQUESTED` review or a dismissal on the same commit cancels an approval. |
| `apply.require_codeowner_review` | boolean | `false` | Each affected stack needs an `APPROVED` review on the current head SHA from one of its owners in the default branch's `CODEOWNERS`, the owners GitHub assigns to the stack's `main.tf` (a listed user, or a member of a listed team) who also has push permission. A stack no rule owns passes, and a missing `CODEOWNERS` file is a refusal. |
| `apply.allowed_teams` | list of teams | `[]` | Who may request an apply: an active member of any listed team, nested teams included. A team is `slug` (in the repository owner's organisation) or `org/slug`, with or without a leading `@`. Empty means anyone with push permission on the repository. Needs the App's `Members: Read` permission. |
| `apply.four_eyes` | boolean | `false` | Refuse an apply requested by the PR author. |
| `apply.from_plan` | boolean | `true` | Apply the saved plan file, and require every affected stack to have a plan artifact before an apply starts: the artifact the stack reported must be listed in its plan's workflow run, expired or not, or the [apply gate](/guide/how-it-works#apply-gate) refuses the stack. If the artifact has expired, the CLI re-plans and refuses unless the resource-address set matches the recorded plan. Files the plan job writes that the saved plan needs at apply, such as an archive a data source builds, travel with the plan file when the stack lists them in [`apply.plan_files`](./stack-yaml#plan-files); an untracked `.terraform.lock.hcl` always does. `false` always re-plans at apply time and compares the same way, which does not catch a plan another apply overtook, since the addresses can match while the values differ; the apply gate refuses such [stale plans](/guide/how-it-works#stale-plans) with either setting. With either setting, a stack after one whose plan changes outputs in the same run is planned again and its new plan compared with the reviewed one value by value (see [Waves](/guide/how-it-works#waves)). |
| `apply.require_current_base` | boolean | `true` | Refuse an apply when the default branch has commits the planned head commit does not contain and those commits change a stack being applied, directly, through a watch path or through a local module, because applying the plan would undo them. Commits that change only other stacks, or only stacks that depend on an applied one, do not refuse. When a push to the default branch changes the stacks an open PR planned, its `stackorder/plan` check fails as out of date and the sticky comment says so until a new head that contains those commits is planned. In `on_merge` mode the merge commit is not applied when it differs from the planned head commit in an applied stack. See [Apply gate](/guide/how-it-works#apply-gate). |
| `apply.break_glass.teams` | list of teams, at least one | unset | Who may comment [`stackorder break-glass`](./environments-and-authorization#break-glass) to apply past missing approvals, four eyes, code owner review and failed checks, with a reason: an active member of any listed team, written as in `allowed_teams`, who has push permission, whatever the stacks' `allowed_teams` say. Without `apply.break_glass` nobody can. Root `stackorder.yaml` only, read from the default branch. Needs the App's `Members: Read` permission. |
| `apply.check_owners` | map of check name to a list of teams, at least one each | unset | Who may comment [`stackorder waive <check>`](./workflows#waive) to accept a failed verdict of that [named check](./workflows#named-checks) for the head commit's plan of a pull request they did not open: an active member of any listed team, written as in `allowed_teams`, who has push permission. The apply gate then treats the waived verdict as passing until the stack is planned again or the check reports a new verdict. A check that is not listed cannot be waived. A key must be a check name, 1 to 64 letters, digits, `-`, `_` or `.`, and not `resolve`, `plan`, `apply` or `--`. Root `stackorder.yaml` only, read from the default branch. Needs the App's `Members: Read` permission. |
| `apply.skip_empty_plans` | boolean | `false` | Treat a stack whose plan of the head commit is empty as nothing to apply, whatever the reason it is affected: a refactor, a `moved` block Terraform reconciles or a comment change in a stack the pull request changes plans no changes and is recorded as `noop` at apply, so it is not dispatched, needs no environment approval and takes no lock. A plan that changes outputs is not empty. In `before_merge` mode, when every affected stack's plan of the head commit succeeded and is empty, the plan jobs that reported them succeeded and no named check failed, `stackorder/apply` turns green from the plan, without an apply, and `stackorder apply` answers that there is nothing to apply; in `on_merge` mode the merge applies nothing. Off, only [propagated](#propagate) stacks and stacks the pull request already applied skip an empty plan. Applying an empty plan can still write refreshed attribute values or provider schema upgrades to state; with this on, those writes wait for the next apply that changes the stack. Turning it off does not withdraw a `stackorder/apply` check it already passed; a push, or a `stackorder plan` comment once its plans report, renders the pull request again and withdraws it. Read from the default branch only. |
| `apply.max_parallel` | integer, 1 or more | `6` | The most stacks the server puts in one dispatch of `stackorder-run.yml`. A wave with more stacks for one environment is split into several dispatches. Values above 256, the most jobs a GitHub Actions matrix runs, act as 256, and a dispatch whose `stacks` input would pass GitHub's input limit is split further: see [Large repositories](./workflows#large-repositories). How many jobs of one dispatch run at once is the calling workflow's `max-parallel` input. |

Upgrade the CLI and the server before setting `apply.break_glass`, `apply.skip_empty_plans` or `apply.check_owners`: earlier releases reject the unknown key, the CLI by failing the resolve job of every pull request. Upgrade the CLI before setting `apply.require_current_base`: v0.6.0 and earlier reject the unknown key, which fails the resolve job of every pull request. Leaving the key out keeps the default, `true`, with any CLI. The reusable workflows install the latest release unless [`stackorder-version`](./workflows#inputs) pins one.

### `propagate`

| Key | Type | Default | Meaning |
| --- | --- | --- | --- |
| `propagate.dependents` | boolean | `true` | Add the transitive dependents of changed stacks, over `depends_on` and `reads_state`, to the affected set. They are planned so reviewers see the downstream effect, and an apply skips them as `noop` if their plan is empty (with [`apply.skip_empty_plans`](#apply), any affected stack with an empty plan), unless a stack before them in the run changes outputs: then they are [planned again](/guide/how-it-works#waves) after it applies and are `noop` only if the new plan is empty. |
| `propagate.cross_repo` | `off` or `plan` | `off` | After an upstream stack's apply changes resources or outputs, `plan` dispatches a plan-only run on each dependent stack in other repositories. See [Cross-repo dependencies](./cross-repo). |

### `drift`

| Key | Type | Default | Meaning |
| --- | --- | --- | --- |
| `drift.schedule` | five-field cron expression | empty | When the server dispatches drift checks: minute, hour, day of month, month, day of week, in UTC unless the expression starts with `CRON_TZ=<zone> `. Descriptors such as `@daily` are not accepted. Empty disables drift runs. See [Drift detection](./drift). |
| `drift.open_issue` | boolean | `false` | Open or update one GitHub issue per drifted stack. Needs the App's optional `Issues: Write` permission. |

## Environment mapping {#environments}

`environments` maps stacks to the GitHub environment their applies run under. A key takes one of three forms:

| Key | Matches |
| --- | --- |
| `stacks/prod/` | Every stack under `stacks/prod/` |
| `infra/:production` | The `production` instance of every stack under `infra/` |
| `:production` | The `production` instance in any directory |

- Prefixes match whole path segments. `stacks/prod/` matches `stacks/prod/vpc` but not `stacks/production/vpc`. The trailing slash is optional. An empty prefix, as in `:production`, matches every path.
- The most specific key wins: a key with an instance part before one without, then the longest prefix.
- A key with an empty prefix needs an instance part, a prefix may not contain `:`, and two keys whose prefixes name the same path (`infra`, `infra/`, `./infra`) with the same instance part are an error.
- A value is a [template](./instances#templates), such as `"infra-{{ .Instance }}"`. GitHub allows 255 characters in an environment name, so a value that renders longer for a stack, as `"{{ .Key }}"` can for a deep path, fails the `resolve` job and the `stackorder/resolve` check, naming the key that produced it, before anything is dispatched.
- A stack's own `environment` in `.stackorder.yaml`, or an instance's, overrides the map.
- A stack that matches nothing runs under the environment of its instance name, and a stack with no instance under `default`, which GitHub creates on first use with no protection rules.

The environment is what lets GitHub environment protection rules and the AWS trust policy gate applies per stack. See [Environments and authorization](./environments-and-authorization).

## Planning without refresh {#refresh}

Every plan first refreshes state: it reads each resource back from its provider, so the plan also shows and the apply corrects a change made outside Terraform or OpenTofu. On a stack with thousands of resources, such as a DNS zone with many records, refresh takes most of each plan, and during a regional cloud outage its calls fail or time out, so no plan can be made, including the plan of the change that moves traffic away from the failed region.

`refresh: false` makes these plans pass `-refresh=false`:

- the plan of each pull request, and of a `stackorder plan` comment;
- the new plan an apply job makes when [`apply.from_plan`](#apply) is `false` or the plan file is missing, and the one it makes after [earlier stacks changed outputs](/guide/how-it-works#waves).

```yaml
# stacks/prod/dns/.stackorder.yaml
refresh: false
```

Set it in `stackorder.yaml` for every stack, in a stack's [`.stackorder.yaml`](./stack-yaml), or for one [instance](./instances#overrides); the most specific level that sets it wins. Like `env` and `var_files`, it is read from the commit being planned, so a pull request can turn refresh off during an outage without first changing the default branch.

A plan without refresh is computed against the stored state. A change made outside Terraform or OpenTofu since the stack's last refresh is neither shown in the plan nor corrected by its apply, and the plan can propose a change the resource already has. Reviewers see which plans these are: the stack's check title ends in "(without refresh)", its check summary, the sticky comment and the job's step summary say "Planned without refresh", the run page marks the stack, and the API returns `no_refresh: true` on its row of the run. The apply gate treats such a plan like any other.

Drift checks ignore `refresh` and always refresh, since a drift check without refresh compares the configuration with the stored state only and finds no change made outside the tool. Scheduled drift checks therefore keep catching what plans without refresh leave out.

`-refresh=false` in `TF_CLI_ARGS` or `TF_CLI_ARGS_plan`, set in the job or through [`env`](./instances#env), also skips refresh, and such plans are marked the same way. A plain `env` value, or a `plan` value with no `drift` value, reaches drift checks too: each such drift check warns in the job log and is marked "Checked without refresh". Use `refresh: false` instead.

## Layouts {#layouts}

`stacks.discover` and `modules.paths` describe where stacks and modules live. The defaults fit a repository with its stacks under `stacks/` and its shared modules under `modules/`. A flat repository, where each top-level directory is a stack and keeps its own modules beside it, needs two settings.

| | Nested, the default | Flat |
| --- | --- | --- |
| Stacks | Any directory under `stacks/` | Top-level directories |
| Modules | Under `modules/` | Under `modules/`, and under a stack's own `modules/` |
| `stacks.discover` | `["stacks/**"]` | `["*"]` |
| `modules.paths` | `["modules/**"]` | `["modules/**", "*/modules/**"]` |

The nested layout needs no `stacks` or `modules` keys:

```text
acme/infra
├── stackorder.yaml
├── modules/
│   └── vpc/
└── stacks/
    ├── prod/
    │   └── vpc/
    └── staging/
        └── vpc/
```

The flat layout:

```text
acme/infra
├── stackorder.yaml
├── modules/
│   └── tags/
├── network/
│   ├── main.tf
│   └── modules/
│       └── subnet/
└── app/
    ├── main.tf
    └── modules/
        └── svc/
```

```yaml
stacks:
  discover: ["*"]
modules:
  paths: ["modules/**", "*/modules/**"]
environments:
  "network/": production
  "app/": production
```

- `*` matches one path segment, so only top-level directories are candidates, and each one with a `backend "s3"` block is a stack, keyed by its name: `network`, `app`. A directory nested inside one, such as `app/modules/svc`, is never a stack.
- `modules/` matches `*` too, but `modules/**` also matches the `modules` directory itself, so it stays a module directory even with a `backend` block.
- A module a stack calls, such as `./modules/svc` or `../modules/tags`, is a module node without any `modules.paths` entry, and a change to it plans the stacks that use it. `*/modules/**` adds the component-local modules no stack calls yet to the graph as well.
- A top-level directory without a `backend` block, such as `examples/`, is skipped silently. One with another backend, such as a `bootstrap/` directory on local state, is skipped with a warning on every scan; add it to `stacks.exclude` to silence it.
- Environment keys are path prefixes as in any layout, so `"network/"` maps the `network` stack.

`stackorder graph` prints the stacks and modules a configuration finds, without a server. See [`graph`](/reference/cli#graph).

## Globs

Globs use `**` for any number of directories and `*` within one path segment. Stack paths are repository relative, slash separated, with no leading `./` and no trailing `/`.

## Validation

The file is parsed strictly. The CLI and the server reject:

- an empty file (the minimum is `version: 1`);
- unknown keys;
- a `version` other than `1`;
- a `tool`, `apply.mode`, `propagate.cross_repo` or `plan_output` outside its allowed values;
- a negative `apply.require_approvals`, or an `apply.max_parallel` below 1;
- a `drift.schedule` that is not a valid five-field cron expression;
- an `environments` key with an empty prefix (`""`, `/` or `./`) and no instance part, a prefix containing `:`, an instance part that is not a valid [instance name](./instances#keys), or two keys whose prefixes normalise to the same path with the same instance part;
- an empty environment name, or one longer than 255 characters, the most GitHub allows, as rendered for a stack, whether it comes from `environments` or from a stack's or instance's `environment`;
- an empty `stacks.discover` or `stacks.exclude` glob or `apply.allowed_teams` entry;
- a `stacks.exclude` or `stacks.instances.from_var_files` glob that is absolute or not a valid glob;
- a `stacks.include` path that is absolute or starts with `..`;
- a template that does not parse, uses an action or builtin outside the [allowed set](./instances#templates), fails to render for a stack, or renders more than 4096 bytes;
- a `backend_config` entry that is empty, has no name before `=`, or is an absolute file;
- a `var_files` entry that is empty or absolute;
- a `refresh` that is not `true` or `false`;
- a `state_lock_timeout` that is not a duration such as `5m`, or is negative, an object with a key other than `plan`, `apply` and `drift`, or one with none of them;
- a `state_lock` that is not `true`, `false` or an object with `plan`, `apply` and `drift` keys, one with none of them, or `apply: false`;
- an `env` name that is not a valid variable name or is reserved (`STACKORDER_*`, `GITHUB_*` other than the [GitHub provider's variables](./instances#env), `ACTIONS_*`, `RUNNER_*`, `PATH`, `HOME`, in any letter case), a null `env` value, an `env` object with a key other than `plan`, `apply` and `drift`, or one with none of them;
- a `from_var_files` match whose derived name is not a valid instance name, or two matches in one stack that derive the same name;
- an `outputs` or `outputs.readers` key with no value, an empty `outputs.readers` item, a reader that is not a valid glob, is not spelled as a stack key, or names a repository other than a literal `owner/repo`, or an `outputs.sensitive` other than `share` or `withhold`.

All problems are reported together, each with the key that caused it.

## Per-stack overrides

A `.stackorder.yaml` in a stack directory declares dependencies and instances, adds `backend_config`, `var_files`, `env` and the [files the apply needs](./stack-yaml#plan-files) (`apply.plan_files`), and overrides `tool`, `tool_version`, `workspace`, `environment`, `plan_output`, `apply.allowed_teams`, `state_lock_timeout`, `state_lock`, `refresh` and `outputs` for that stack. See [`.stackorder.yaml`](./stack-yaml) and [Stack instances](./instances).
