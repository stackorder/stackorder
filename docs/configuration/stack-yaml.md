---
description: 'Reference for .stackorder.yaml, the optional per-stack file that declares a stack''s dependencies and instances and overrides root settings for that stack.'
---

# `.stackorder.yaml`

A `.stackorder.yaml` in a stack directory declares the stack's dependencies and instances, and overrides root settings for that stack. It is optional; add one only to stacks that have dependencies, instances or overrides.

Use the `.yaml` extension. Stackorder ignores `.stackorder.yml` and warns about it during scanning and [validation](/reference/cli#validate), even if `.stackorder.yaml` also exists.

## Example

```yaml
depends_on:
  - stacks/prod/vpc                       # same repo
  - acme/network-infra//stacks/prod/tgw   # another repo, same installation
tool: terraform                           # override
environment: production                   # override the prefix mapping
apply:
  allowed_teams: [platform-prod]          # replaces the root list for this stack
  plan_files: [build/*.zip]               # files the plan job builds that the apply needs
plan_output: summary                      # this stack's plans hold secrets
watch: [../../../config/users.yaml]       # a file the stack reads with file()
ignore_inferred: [stacks/legacy/dns]      # suppress a remote_state edge
outputs:
  readers: [stacks/prod/eks]              # stacks that may read this stack's outputs
```

A stack with instances:

```yaml
backend_config:
  - 'key=app/{{ .Instance }}.tfstate'
var_files:
  - "regions/{{ .Instance }}.tfvars"
env:
  TF_VAR_environment: "{{ .Instance }}"
instances:
  staging: {}
  production:
    apply:
      allowed_teams: [platform-prod]
```

## Keys

| Key | Type | Default | Meaning |
| --- | --- | --- | --- |
| `depends_on` | list of stack keys | `[]` | Stacks this stack depends on. Each entry creates a `depends_on` edge, which orders applies and propagates change. Entries may be templates. |
| `instances` | list of names, or map of name to overrides | none | The instances of this directory. It replaces the instances the root `from_var_files` would derive. See [Stack instances](./instances#declaring). |
| `workspace` | string | none | The Terraform workspace the CLI selects after `init`. On a stack with instances it is a template, such as `"{{ .Instance }}"`. On a stack without instances, a workspace other than `default` makes the stack one instance of that name; `default`, or a value that renders empty, is the same as none. |
| `backend_config` | list of strings | `[]` | `-backend-config` values for `init`, after the root's: `name=value`, or a file relative to the repository root. See [`backend_config`](./instances#backend-config). |
| `var_files` | list of paths | `[]` | `-var-file` values for plans, after the root's, relative to the stack directory. See [`var_files`](./instances#var-files). |
| `watch` | list of globs | `[]` | Other files the stack reads, such as the argument of a `file()`, `templatefile()` or `fileset()` call outside its directory, relative to the stack directory. A change to a matching file affects the stack. See [Watching other files](#watch). |
| `env` | map of name to string or `{plan, apply, drift}` | `{}` | Environment variables for the tool and the hooks, over the root's. See [`env`](./instances#env). |
| `tool` | `terraform` or `tofu` | root `tool` | The binary this stack runs with, and the files the scanner reads in its directory and its local modules: see [`tool`](./stackorder-yaml#top-level). |
| `tool_version` | string | root `tool_version`, else the version the stack declares | The tool version for this stack's plans and drift checks. Without it, and without a root `tool_version`, the stack plans with the version its nearest `.terraform-version` (`.opentofu-version`) or `.tool-versions` names, else with its `required_version`, else with the workflow's `tool-version`; see the [order of precedence](/guide/how-it-works#tool-version). An apply installs the [version that made the plan](/guide/how-it-works#tool-version). |
| `environment` | string | from the root `environments` map | The GitHub environment this stack's applies run under. It may be a template. |
| `apply.allowed_teams` | list of teams | root `apply.allowed_teams` | Who may request an apply that touches this stack, in the same form as the root key. A non-empty list replaces the root list. The server reads it from the default branch. |
| `apply.plan_files` | list of globs | `[]` | Files the plan job writes that the apply of the saved plan needs, relative to the stack directory, such as a zip an `archive_file` data source builds into a git-ignored directory. See [`plan_files`](#plan-files). |
| `plan_output` | `full` or `summary` | root `plan_output` | How much of this stack's plan reaches the server and the PR comment. `summary` sends no plan text, only resource counts and the addresses of changes, and leaves the [resource list](/guide/concepts#resources) of apply and drift jobs as it is. A `summary` on the default branch wins over a pull request's `full`. |
| `state_lock_timeout` | duration or `{plan, apply, drift}` | root `state_lock_timeout`, else `5m` | How long this stack's `plan`, `apply` and `drift` wait for a held state lock, per mode over the root's. See [Waiting for the state lock](./workflows#state-lock). |
| `state_lock` | `true`, `false` or `{plan, drift}` | root `state_lock`, else `true` | `false` runs this stack's plans and drift checks without the state lock, per mode over the root's. An apply always takes it. |
| `refresh` | boolean | root `refresh`, else `true` | `false` makes this stack's plans, and the new plan of its apply, skip refreshing state; its drift checks always refresh. See [Planning without refresh](./stackorder-yaml#refresh). |
| `ignore_inferred` | list of stack keys | `[]` | Inferred `reads_state` edges to suppress. Each suppressed edge is reported as a warning by the scan. Entries may be templates. |
| `outputs` | `readers` and `sensitive` | root `outputs` | The stacks that may read this stack's root-module outputs through the server, and whether sensitive outputs are served. `readers` set here, `[]` included, replaces the root list. The server reads it from the default branch. See [Shared outputs](./outputs). |

An entry of the `instances` map may set `environment`, `workspace`, `backend_config`, `var_files`, `watch`, `env`, `plan_output`, `apply.allowed_teams`, `apply.plan_files`, `depends_on`, `ignore_inferred`, `state_lock_timeout`, `state_lock`, `refresh` and `outputs` for that instance.

## `depends_on` entries {#depends-on}

An entry is a stack key, optionally qualified with a repository:

| Entry | Points at |
| --- | --- |
| `stacks/prod/vpc` | A stack in the same repository; for a directory with instances, see below |
| `infra/network:production` | One instance of a directory |
| `acme/network-infra//stacks/prod/tgw` | A stack in another repository covered by the same App installation |
| `acme/network-infra//infra/tgw:production` | An instance in another repository |

Paths are repository relative. Leading `./` and trailing `/` are removed. An entry that is absolute, starts with `..`, or names a repository that is not `owner/repo` is rejected.

An entry without a suffix that names a directory with instances resolves to the instance of the same name as the depending instance when the target has one, else to the target's only stack when it has exactly one. Otherwise it is kept as written, with a warning, like any unknown target. `infra/app:production` listing `infra/network` depends on `infra/network:production`. See [Dependencies between instances](./instances#depends-on).

A cross-repo entry is stored in the graph but cannot order a single-repository run. See [Cross-repo dependencies](./cross-repo).

## How settings merge {#merge}

For each stack, and for each instance of a stack with instances, the effective settings are:

| Setting | Effective value |
| --- | --- |
| `tool` | The stack's value if set, otherwise the root value. |
| `tool_version` | The stack's value if set, otherwise the root value, otherwise the nearest version file, otherwise the stack's `required_version` as a range; see [Tool version](/guide/how-it-works#tool-version). |
| `plan_output` | The instance's value, else the stack's, else the root value. |
| `workspace` | The instance's value, else the stack's; none when neither is set. |
| `environment` | The instance's `environment`, else the stack's, else the most specific match in the root `environments` map, else the instance name, else `default`. |
| `apply.allowed_teams` | The most specific non-empty list: the instance's, else the stack's, else the root list. |
| `backend_config` | The root list, then the stack's, then the instance's. |
| `var_files` | The root list, the stack's, the instance's `from_var_files` file, then the instance's list. |
| `env` | Per variable name, the instance's value, else the stack's, else the root's. |
| `state_lock_timeout`, `state_lock` | Per mode, the instance's value, else the stack's, else the root's, else `5m` and `true`. In the object form `drift` falls back to the `plan` value of the same level. |
| `refresh` | The instance's, else the stack's, else the root's, else `true`; drift checks always refresh. |
| `depends_on`, `ignore_inferred`, `apply.plan_files`, `watch` | The stack's list followed by the instance's; the root file has no equivalent. |
| `outputs.readers` | The list of the most specific level that sets one, `[]` included: the instance's, else the stack's, else the root list. Unset everywhere, the outputs are not shared. |
| `outputs.sensitive` | The instance's value, else the stack's, else the root value, else `withhold`. |

A run that touches several stacks requires the commenter to satisfy **every** affected stack's `allowed_teams`. To apply a subset, name it: `stackorder apply stacks/staging/vpc`. A subset still follows the dependency order of the affected stacks, so when teams split an apply, the team allowed to apply a stack applies it before the stacks that depend on it. For a directory with [instances](./instances), name each instance, as in `stackorder apply infra/app:production`: a bare directory path names no stack, and the apply is refused.

## Watching other files {#watch}

A stack is affected by a change in its directory, in a local module it uses, and in the [files it reads](./instances#change-detection) through `backend_config`, `var_files`, its version file and symbolic links. Stackorder does not read the arguments of `file()`, `templatefile()` or `fileset()` from the code, because a path built from `path.module` and variables cannot be known without evaluating it. A stack that reads such a file outside its directory lists it in `watch`, as `stacks/prod/iam` does here with `config/users.yaml` and the JSON files under `policies`:

```hcl
locals {
  users = yamldecode(file("${path.module}/../../../config/users.yaml"))
}
```

```yaml
# stacks/prod/iam/.stackorder.yaml
watch:
  - ../../../config/users.yaml
  - ../../../policies/**/*.json
```

A changed path that matches a `watch` glob affects the stack with the reason `watch_path`, as a changed var file does, and so does a matching file the pull request adds or deletes. A file inside another stack's directory, such as `stacks/shared/users.yaml`, affects both that stack and the stack that watches it. A watched file in the stack's own directory carries both `changed` and `watch_path`, and `stacks.ignore` applies first, so with the default `stacks.ignore` a watched `README.md` is still ignored. A glob matches the paths Git reports as changed and does not follow symbolic links, so when the file the stack reads is a link, also list its target and any link in between. Git reports a submodule moved to another commit by the submodule's path alone, so the stack is affected when that path is one of the glob's leading directories without glob characters, such as a submodule at `config` for `../../../config/*.yaml` in `stacks/prod/iam`. When a wildcard comes first, as in `../../../vendor/*/users.yaml` with a submodule at `vendor/shared`, also list the submodule's path, `../../../vendor/shared`.

A glob is relative to the stack directory and uses the [glob syntax](./stackorder-yaml#globs) of the root file, with `**` for any number of directories. It may use `..` elements before its first glob character but no `.` or `..` element inside braces or with an escaped dot, such as `\..`, and is cleaned, so `../../config/../policies/*.json` is `../../policies/*.json`; once cleaned it must not leave the repository root, it must not end in `/`, and it is not a template; an instance adds its own globs to the stack's. A local module that reads a file outside its directory is covered by listing the file in the `watch` of each stack that uses the module. The API lists the repository-relative globs as the stack's `watch_globs`.

## Files the apply needs {#plan-files}

With [`apply.from_plan`](./stackorder-yaml#apply), the default, a stack is planned in one job and its saved plan applied in a later job, on a fresh runner with a fresh checkout. A saved plan does not read data sources again, so a file the plan job wrote that the apply reads, and that is not committed, would be missing from the apply job. Two files travel with the plan file:

- the stack's `.terraform.lock.hcl`, when git does not track it, so the apply job's `init` selects the providers the plan recorded instead of a newer release;
- every file that matches `apply.plan_files` and that git does not track.

```hcl
data "archive_file" "handler" {
  type        = "zip"
  source_dir  = "${path.module}/src"
  output_path = "${path.module}/build/handler.zip"
}
```

```yaml
apply:
  plan_files: [build/*.zip]
```

A glob is relative to the stack directory and uses the [glob syntax](./stackorder-yaml#globs) of the root file, with `**` for any number of directories. It may start with `..` elements, as in `../shared/build/*.zip`, but not leave the repository root or end in `/`, and it is not a template; an instance adds its own globs to the stack's. Only regular files are taken: directories, symbolic links, files reached through a symbolic link, files in a `.git` directory or in the checkout's git directory, under any name for it, the [hooks](./workflows#hooks) directory `.stackorder/hooks`, the stack's data directory (`.terraform`, or `TF_DATA_DIR`), the plan directory unless it holds the stack, and the plan file, its JSON and its archive are skipped. Files git tracks, those of an initialized submodule included, are skipped too, because the apply checks out the same commit; outside a git checkout every match is taken, and in a checkout with a `.git` entry whose tracked files or git directory git cannot list the plan fails. A match whose name the apply could not restore, such as one with a backslash, fails the plan too.

[`stackorder plan`](/reference/cli#plan) writes the files to `<artifact>.tgz` next to the plan file, and the [`plan` action](/reference/actions#plan) uploads it in the plan's artifact, where it counts towards the repository's artifact storage. [`stackorder apply`](/reference/cli#apply) restores them before `init`; apply runs only in a git checkout whose `HEAD` is the run's commit, and it restores whatever archive sits next to the plan file without checking which plan wrote it, so a workflow must download the plan's own artifact, as the [`apply` action](/reference/actions#apply) does. A plan that has none of these files writes no archive.

## Inferred edges {#inferred}

When a stack reads another stack's state through `terraform_remote_state` with a matching S3 bucket and key, Stackorder infers a `reads_state` edge. The backend compared is the stack's effective backend, after its `backend_config`, so instances with a partial `backend "s3" {}` block take part.

A `data` or `ephemeral` `stackorder_outputs` block whose `stack` is a literal string infers the same edge to the stack it names, which must be a stack key of this repository exactly or `owner/repo//key` for another repository. A `stack` that is not a literal infers nothing and warns; list the stack in `depends_on`. See [Shared outputs](./outputs#ordering).

`terraform_remote_state` blocks are read only in the stack's own directory. `stackorder_outputs` blocks are also read in the local modules the stack calls, directly or through other local modules, and infer the edge from the stack; in a module, a `stack` that refers only to `var.<name>` values and calls no function takes them from the literal arguments of the `module` block that calls it. Git and registry modules are not fetched, so a stack that reads another through one of them, or through a `terraform_remote_state` block in any module, needs `depends_on`. See [Blocks in modules](./outputs#modules).

For each inferred edge, you can:

- **keep it**, and let it order applies softly and propagate change;
- **promote it**, by listing the other stack in `depends_on`;
- **suppress it**, by listing the other stack in `ignore_inferred`.

## Validation

The file is parsed strictly. It is rejected when it has:

- unknown keys, or a `tool`, `plan_output` or `outputs.sensitive` outside its allowed values;
- an invalid `depends_on` entry, or an empty `ignore_inferred` entry;
- a `workspace` containing `/`, `:`, a space or a tab, or, on a stack without instances, one that renders to an invalid instance name;
- an `environment`, here or in an instance, that renders to more than 255 characters, the most GitHub allows in an environment name;
- an instance name that is not a letter or digit followed by letters, digits, `.`, `_` and `-`, is longer than 64 characters, or is `default` in any letter case, a null item in the `instances` list, or an instance listed twice;
- a `backend_config` entry that is empty, has no name before `=`, or is an absolute file;
- a `var_files` entry that is empty or absolute;
- an `apply.plan_files` entry that is empty, absolute or not a valid glob, that has a `..` element after its start, that ends in `/`, or that leaves the repository root;
- a `watch` entry that is empty or null, absolute or not a valid glob, that has a `..` element after a glob character, a `.` or `..` element inside braces or one with an escaped dot, that ends in `/`, or that leaves the repository root once cleaned;
- an `outputs` or `outputs.readers` key with no value, here or in an instance, an empty `outputs.readers` item, or a reader that is not a valid glob, is not spelled as a stack key, or names a repository other than a literal `owner/repo`;
- an `env` name that is not a valid variable name or is reserved in any letter case, a null `env` value, an `env` object with a key other than `plan`, `apply` and `drift`, or one with none of them;
- a `state_lock_timeout`, `state_lock` or `refresh` that the [root file refuses](./stackorder-yaml#validation), here or in an instance;
- a template that does not parse, uses an action or builtin outside the [allowed set](./instances#templates), fails to render, or renders more than 4096 bytes.

An empty file is valid and changes nothing.
