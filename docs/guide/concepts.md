---
title: 'Concepts: stacks, edges, waves and locks'
description: 'Stacks, modules, instances and the three edge kinds of Stackorder''s dependency graph, and how it computes the affected set, apply waves and stack locks.'
---

# Concepts

Stackorder works on a dependency graph. The graph has two node kinds, stacks and modules, and three edge kinds. A stack directory deployed several times is several stacks, one per instance. The runner builds the graph; the server stores it and computes the affected set and the apply order from it.

## Stacks {#stacks}

A stack is a directory that Terraform or OpenTofu runs in, with its own state.

- **Discovery.** A directory matching `stacks.discover` (default `stacks/**`) is a stack when it contains a `terraform` block with a `backend "s3"`. Directories listed in `stacks.include` are stacks regardless. A symbolic link to a directory is never followed, so it is not a stack: a link listed in `stacks.include`, or one matching `stacks.discover` whose target has an `s3` backend but is not a stack itself, is a scan warning that asks you to list the target instead.
- **Syntax errors.** A `.tf`, `.tf.json`, `.tofu` or `.tofu.json` file that the scan reads, in a directory matching `stacks.discover` or listed in `stacks.include`, in a local module or in a `modules.paths` directory, fails the scan when it does not parse, and so does a `backend_config` file. A syntax error can hide the very block that makes a directory a stack or creates an edge, so Stackorder reports every file and line instead of building a graph without them. `stacks.exclude` keeps a directory from being discovered as a stack, so its files are not read unless it is a local module that a stack calls or lies under `modules.paths`; move a broken file out of those to keep it from failing the scan.
- **Identity.** Inside a repository a stack is identified by its key: the repository-relative path, slash separated, with no `./` and no trailing `/`, followed by `:instance` for an [instance](#instances) of the directory.
- **Environment.** Each stack runs its applies under one GitHub environment, taken from the stack's own `environment` setting or the `environments` map, else its instance name. A stack with no instance that matches nothing runs under the environment named `default`, never under an empty name.
- **Tool.** Each stack runs with `terraform` or `tofu`, set at the root and overridable per stack. The CLI expects that binary on `PATH`.

```text
stacks/prod/vpc                        a stack in this repository
infra/network:production               the production instance of infra/network
acme/network-infra//stacks/prod/tgw    a stack in another repository
```

The server keeps a stable identity per stack across graphs, so a stack's history survives from commit to commit.

## Instances {#instances}

An instance is one deployment of a stack directory: the same code with its own state object, var files, environment variables and GitHub environment. `infra/network:production` and `infra/network:staging` are two instances of `infra/network`.

- **Declaring.** Instances come from a stack's `instances` list, from one var file per instance matched by the root `stacks.instances.from_var_files` glob, or, for a stack that sets a Terraform `workspace`, from that workspace's name.
- **A stack of its own.** Every instance is a separate node in the graph, with its own locks, runs, checks, plan artifacts and drift results. Instances of one directory apply in parallel unless a dependency orders them.
- **Not a workspace.** The suffix names an instance; the instance selects a Terraform workspace only when its `workspace` says so. Most instances differ by the state key their `backend_config` renders.
- **Environment.** An instance applies under the GitHub environment of its own name unless it is mapped elsewhere.

See [Stack instances](/configuration/instances).

## Modules {#modules}

A module is anything a `module` block points at. Its key depends on where the source lives.

| Kind | Key | Discovered by |
| --- | --- | --- |
| Local | `owner/repo//path` | A `module` block whose `source` is a relative path |
| Git | `owner/repo//path@ref`, or `host/owner/repo//path@ref` off the GitHub instance Stackorder is installed on | A `module` block with a `git::` or `github.com/` source; the `ref` is part of the identity |
| Registry | `registry:namespace/name/provider@version` | A registry `module` block; recorded so the UI can list consumers, and never "changed by a PR" |

```text
acme/infra//modules/vpc                      local module
acme/modules//vpc@v1.2.0                     git module on GitHub
gitlab.com/acme/modules//vpc@v1.2.0          git module on another host
registry:terraform-aws-modules/vpc/aws@5.1   registry module
```

Only local modules propagate changes: a changed path under a local module's directory affects every stack that reaches the module over `uses_module` edges, wherever the module lives in the repository. A `source` that passes through a symbolic link to a directory is keyed by the link's target, so `./mods` linked to `modules/zone` is the module `//modules/zone`. Directories matching `modules.paths` (default `modules/**`) are never discovered as stacks, and appear in the graph as local modules even when no stack uses them yet.

## Edges {#edges}

| Edge | Direction | Source | Affects order | Propagates change |
| --- | --- | --- | --- | --- |
| `depends_on` | stack to stack | `.stackorder.yaml` in the stack directory; may name a stack in another repo | Yes | Yes |
| `uses_module` | stack or module to module | Parsed from `module` block sources, transitively through nested local modules | No | Yes |
| `reads_state` | stack to stack | Inferred from `terraform_remote_state` data sources whose S3 bucket and key match another stack's backend, unless the two name different S3 services, and from `stackorder_outputs` blocks whose `stack` names another stack | Yes (soft) | Yes |

A `uses_module` edge carries the pinned git `ref` of the module. A `reads_state` edge carries the matched bucket and key, with the reader's S3 `endpoint` when its `config` names one, or `source: stackorder_outputs` when a [`stackorder_outputs`](/configuration/outputs#ordering) block inferred it. A `stackorder_outputs` block may name a stack of another repository, which then appears in the graph as an external stack.

### Inferred edges {#inferred-edges}

`reads_state` is the only inferred edge. The UI draws it dashed and the API marks it `inferred: true`. Buckets of the same name at different S3 services, such as AWS S3 and Cloudflare R2, do not match: a `terraform_remote_state` whose `config` names an endpoint, in `endpoints.s3` or `endpoint`, matches only a backend that names the same service or none, and one that names none matches any. A stack can promote an inferred edge by listing the stack in `depends_on`, or suppress it with `ignore_inferred`.

No other inference is attempted. Stackorder does not parse `aws_ssm_parameter` lookups or similar; the aim is a graph people can predict.

## An example graph {#example-graph}

Two modules and five stacks. Arrows point from a node to what it depends on. The changed module has a thick outline in the accent colour, affected stacks a bold outline, and the untouched module a dashed grey one, with its edges in grey.

```mermaid
flowchart BT
  subgraph mods ["modules"]
    mvpc{{"modules/vpc"}}
    meks{{"modules/eks"}}
  end
  subgraph w0 ["wave 0"]
    svpc["stacks/staging/vpc"]
    pvpc["stacks/prod/vpc"]
  end
  subgraph w1 ["wave 1"]
    seks["stacks/staging/eks"]
    peks["stacks/prod/eks"]
  end
  subgraph w2 ["wave 2"]
    papps["stacks/prod/apps"]
  end
  svpc -->|uses_module| mvpc
  pvpc -->|uses_module| mvpc
  seks -->|uses_module| meks
  peks -->|uses_module| meks
  seks ==>|depends_on| svpc
  peks ==>|depends_on| pvpc
  papps -. "reads_state (inferred)" .-> peks
  classDef changed stroke-width:3px
  classDef affected stroke-width:2px
  classDef untouched stroke:#7d8684,stroke-dasharray:4 3
  class mvpc changed
  class svpc,pvpc,seks,peks,papps affected
  class meks untouched
  linkStyle 2,3 stroke:#7d8684
```

A PR that edits `modules/vpc` affects both VPC stacks through their module edges. The change then reaches the EKS stacks through `depends_on`, and `stacks/prod/apps` through its inferred remote-state edge. `modules/eks` and its edges are recorded but untouched. Waves are the longest path from the roots of the affected subgraph, so the VPC stacks apply first and `stacks/prod/apps` last.

The repository page of the web UI draws the same graph and can replay any run on it. Its arrows point the other way, from a dependency to what depends on it, which is the order a change travels and applies run. Replaying the plan of a PR that edits `modules/vpc` colours each affected stack by its status and badges it with its wave, and dims the nodes the change did not reach.

<Screenshot
  name="ui-graph-replay"
  alt="The dependency graph in the web UI replaying a change to modules/vpc: both VPC stacks in wave 0, both EKS stacks in wave 1 and stacks/prod/apps in wave 2, all planned, with modules/eks and a git module dimmed."
  :width="852"
  :height="201"
  caption="The example graph replayed in the web UI, with sample data. Solid arrows are depends_on, the dashed arrow is the inferred reads_state edge, and dotted arrows are uses_module. The sample repository also has a git module that modules/eks uses."
/>

## The affected set {#affected-set}

Given a graph at a commit and the list of changed paths, the server resolves the affected set in five steps. For a pull request it also counts the stacks the pull request has already applied, so that a later commit cannot drop them from the set.

1. **Directly changed stacks.** Any changed path under a stack directory, after the `stacks.ignore` globs. A path belongs to the deepest stack directory that contains it, so a change inside a nested stack does not affect the stack around it; every instance of that directory is affected. A changed file outside every stack directory that a stack reads, a backend configuration file, a var file, or a symbolic link it reads through or that link's target, affects that stack as a [watch path](/configuration/instances#change-detection), and so does a changed path that matches one of the stack's [`watch`](/configuration/stack-yaml#watch) globs, which list the files it reads with `file()` or `templatefile()`: Stackorder does not infer those from the code. Paths with a `.terraform` segment are ignored. A changed path also changes everything under it, so a pull request that moves a git submodule to another commit, which git reports as the submodule's path alone, affects every stack directory inside the submodule; see [Submodules and Git LFS](/configuration/workflows#submodules). The defaults ignore `**/*.md` and `**/README*`; `.terraform.lock.hcl` is ignored only when `stacks.ignore_lockfile` is set.
2. **Module-affected stacks.** For every changed path under a local module directory (the deepest one containing it), and for every local module directory under a changed path, such as the modules inside a submodule whose commit changed, every stack with a path to that module over `uses_module` edges, through any number of nested modules. Git and registry modules have no directory in the repository and never match here: a change in the module repository does not change consumers until they bump `ref`, which is a change to the consumer itself. Every stack that an apply of the pull request applied, or may have changed because the apply failed, vanished or is still in progress, is affected too while the pull request holds its [lock](./how-it-works#locks), whatever the changed paths say: a commit that reverts its files plans what undoing the apply takes. A stack the head commit no longer has, such as one whose directory the pull request deleted, cannot be planned: the resolve check warns about it and the `stackorder/apply` check fails (see [Pull request lifecycle](./how-it-works#pr-lifecycle)).
3. **Propagation.** Dependents of the set above over `depends_on` and `reads_state`, transitively, when `propagate.dependents` is true (the default). These stacks are planned so reviewers see the downstream effect. An apply records a propagated stack whose plan is a no-op as `noop` and skips it, unless a stack before it in the run changes outputs; then its apply job plans it again once that stack has applied, and it is `noop` only if the new plan is empty too (see [Waves](./how-it-works#waves)).
4. **Ordering.** A topological sort of the affected set over `depends_on` and `reads_state`. Every edge points from the dependent to what it depends on, so for an edge from A to B, B applies first: `wave(B) < wave(A)`. Edges to unaffected or external stacks are dropped. Waves are assigned by longest path from a root. A cycle fails the resolve check with the cycle spelled out, as `a -> b -> a`.
5. **Cross-repo.** `depends_on` edges to stacks in other repositories are stored but cannot order a single-repository run. See [Cross-repo dependencies](/configuration/cross-repo).

Each affected stack carries its reasons, in this order: `changed`, `watch_path`, `module`, `reads_state`, `dependent`, `requested` and `applied`, and the node keys the change travelled through. A stack gets the reason `requested` when a `stackorder plan <key>` comment names it and the pull request would otherwise leave it out. This lets you [reconcile drift](/configuration/drift#reconciling-drift) without editing the stack. An `applied` stack whose plan is a no-op is recorded as `noop` and skipped at apply, as a propagated one is. With [`apply.skip_empty_plans`](/configuration/stackorder-yaml#apply), so is a stack of any reason, so a pull request that changes a stack's code without changing what it deploys needs no apply.

## Waves {#waves}

A wave is a set of stacks that can apply at the same time. Wave 0 holds the stacks with no affected predecessors; wave n holds the stacks whose longest path from a root has length n. The server dispatches one wave at a time and starts wave n+1 only when every stack of wave n has finished and none failed.

A comment that names a subset, such as `stackorder apply stacks/prod/vpc`, still honours dependency waves within the subset, and the dependency order of every affected stack: a named stack is refused while an affected stack it depends on is neither named too, nor planned as a no-op, nor applied by an earlier apply of the head commit ([apply gate](/guide/how-it-works#apply-gate)). Stacks outside the subset are `skipped` in that run. The `stackorder/apply` check passes only once every affected stack of the head commit is applied, across as many subset applies as needed, and a bare `stackorder apply` applies the stacks still left (see [Run states](/guide/how-it-works#run-states)).

## Locks {#locks}

A lock is an orchestration lock on one stack, held in Postgres. It is not the S3 state lock; Stackorder never touches that.

- Taken on every stack the apply leaves `planned`, later waves included, all or nothing, before its first wave is dispatched. A stack the apply records as `noop` when it starts is never dispatched and takes no lock; one it dispatches to [plan again](#waves) keeps its lock even when the new plan is empty.
- Released when the PR merges (`before_merge`) or when the run completes (`on_merge` and manual runs).
- Unique by construction: one lock per stack.
- An apply is refused while another PR holds a lock on any stack it would lock. Plans still run, with a warning.
- A locked stack is not [drift-checked](/configuration/drift#applied), since what is deployed may not be on the default branch yet. Checks resume on the first schedule after the lock is released that falls in a later clock hour than the one that scheduled the skipped check.
- Released explicitly with a `stackorder unlock` comment, the UI, the API, or the `stackorder unlock` command with an API key. A person may release a stack's lock only if they may apply the stack: push permission and the stack's [`apply.allowed_teams`](/configuration/environments-and-authorization#layer-1). Every release is audited.

## Drift {#drift}

Drift is a difference between a stack's state and its code on the default branch. The server's scheduler dispatches a drift run per stack on `drift.schedule`; the CLI runs `plan -detailed-exitcode`, and exit code 2 marks the stack drifted. The UI shows the latest result per stack, and the server can keep one GitHub issue open per drifted stack.

## Resources {#resources}

A stack's resource list is the managed resources its state holds: the address, type, module and provider of each, and whether it is tainted or has a deposed object, with no attribute values. Data sources are left out. Apply jobs read it from the state once the tool has run, failed applies included, and drift jobs after their plan; plan jobs never do. The CLI reads the state on the runner and reports only the list with the result. The server keeps the latest list of each stack, and the stack page shows it grouped by module, with a filter on the address.

<Screenshot
  name="ui-stack-resources"
  alt="The Resources section of the stacks/prod/eks page in the web UI: the list from a drift check two days ago, a filter showing 11 of 11, and open groups for the root module, module.eks and module.eks.module.addons, with aws_eks_node_group.default marked drifted, aws_launch_template.nodes marked tainted, and two EKS add-ons created by run 9e1a3c5e of pull request #38."
  :width="776"
  :height="866"
  caption="The Resources section of a stack page, with sample data."
/>

- **Last change.** For each listed address, the server finds the newest applied run whose plan created, updated or replaced it, and links that run and its pull request, unless a later applied run destroyed or forgot it. It derives this from the plan summaries it already keeps and stores nothing for it, so a resource imported, moved, created by a failed apply or outside Stackorder, or last changed before Stackorder ran the stack, shows none. Neither does a resource whose address the [redactor](/reference/cli#secrets) masked, and it gets no drifted badge either, since plan summaries keep the unmasked address.
- **Drifted, tainted, deposed.** A resource is marked drifted when the stack's latest drift check found drift and its plan names the address. A tainted resource is one the next plan replaces. Deposed means the state still holds an old object at the address, left by a `create_before_destroy` replacement that did not finish destroying it.
- **Stored state, not refreshed state.** The list is the state as stored, not as a plan refreshes it, so a resource deleted outside Terraform stays listed until an apply removes it, and the drift check marks it drifted, since its plan would create it again.
- **A report, not proof.** The jobs that send the list run the repository's code, a pull request's code for an apply before merge, so it shows what they reported. See [Security model](/reference/security-model#resource-lists).
- **Size.** The list fits in one result of at most 1 MB. For a larger state, the CLI keeps the first resources by address and the page says how many of the total it shows.
- **When it starts.** CLI v0.5.0 and later report the list. Until a stack's first apply or drift job on such a release, its page says there is no resource list yet; a [scheduled drift check](/configuration/drift) fills it in without changing anything.

## Removing a stack {#removing-a-stack}

Deleting a stack's directory, or the file that declares an [instance](/configuration/instances), takes the stack out of the graph. It destroys nothing: the resources and the state object stay where they are. Stackorder plans and applies only the stacks of the graph, and planning a destroy is not part of what it does today.

- **What the pull request shows.** The server compares the head commit's graph with the default branch's. A stack of the default-branch graph that the head graph no longer lists is removed when the pull request changes files in its directory, moves a git submodule at or above it to another commit, or changes the root `stackorder.yaml` while the directory is still there at the head commit, as when `stacks.discover` or `stacks.instances.from_var_files` stops matching it. The `stackorder/resolve` check and the sticky comment list each removed stack under **Removed stacks**, with the number of resources in its last recorded [resource list](#resources) and its state location, and say that deleting the directory does not destroy these resources. A removed stack is not affected: it gets no plan and no `stackorder/plan: <key>` check. The exception is a stack the pull request's `stackorder.yaml` stops discovering while the pull request also changes what it covers: the default branch's configuration still finds it affected, so it is [planned](/reference/api#upload-graph) and listed as removed. A renamed or moved stack shows as removed under its old key and is planned under its new one. A stack the default branch added in a new directory after the pull request's base is not removed by it, since the pull request changes nothing in that directory and the head commit does not have it. Until the repository has recorded a default-branch graph, as before its first planned merge, the server knows no stack of the default branch, so it lists none as removed and refuses no removal.
- **Dependents block the removal.** The pull request cannot remove a stack that a stack left in the graph still depends on. A `depends_on` entry of the head commit that names a removed stack, or a `reads_state` edge of the default-branch graph from a stack the head graph still lists, fails `stackorder/resolve` and the plan run, and the check names both stacks; a `stackorder plan` comment on the same commit, and an apply of an earlier plan of it, are refused with the same reason. When the reader keeps reading the same state object under a new key, as after a rename, nothing is refused. A reader stays refused when the pull request also edits it, since the head graph has no `reads_state` edge to a stack it no longer lists and so cannot show that the read is gone: drop the read in a pull request merged first. A reader the pull request moves to another directory with the same backend state object counts as the same reader, and the check names it under its new key. A `depends_on` entry naming a key that was never a stack only warns, as before.
- **After the merge.** The stack leaves the stack lists, the overview and drift checks. When its last recorded resource list was not empty, it is flagged *removed with resources left*: the repository page lists it under **Removed, resources left**, `GET /v1/stacks/{id}` returns `removed_with_resources`, the stack lists take a [`removed_with_resources=true`](/reference/api#repo-stacks) filter, and [`stackorder_stacks_removed_with_resources`](/reference/metrics) counts it. Once its resources are destroyed or moved, someone with push permission acknowledges the removal on the repository page or with [`POST /v1/stacks/{id}/acknowledge-removal`](/reference/api#acknowledge-removal); both are audited. A stack with no recorded resource list, or an empty one, is not flagged.
- **Removing a stack today.** Empty a stack before deleting it, dependents before what they depend on, one pull request per layer: make the dependents stop reading or depending on it and merge that, destroy its resources outside Stackorder, for instance with `terraform destroy` in the stack directory, or hand them to another stack, then delete the directory. A removed stack keeps its history, runs and last resource list, and is still served by id.
- **Unconfirmed resolutions.** When the resolve job cannot reach the server, it resolves on the runner, which has no default-branch graph, so it lists no removed stack and refuses no removal. The plan stays unconfirmed, and applies wait for the server.

## Module version tracking {#module-versions}

A git module edge carries its `ref`. When a module repository that has the App installed pushes a semver tag, the server records the version. The UI then shows every consumer stack with the ref it pins and how many releases it is behind.

Bumping is left to Renovate or Dependabot. Stackorder only makes the lag visible.

## Runs {#runs}

A run is one pass over a set of stacks at one commit: a plan for a PR, an apply, a drift check or a manual run. A run has a trigger (`pull_request`, `comment`, `push`, `schedule`, `rerequest` or `manual`), a mode (`plan`, `apply` or `drift`) and a status. See [Run states](./how-it-works#run-states).

## Identities and names {#identities}

| Thing | Form |
| --- | --- |
| Stack key | `path` or `path:instance` |
| Qualified stack key | `owner/repo//key` |
| Run id | A UUID, used in URLs, workflow inputs and check run output |
| Check runs | `stackorder/resolve`, `stackorder/plan`, `stackorder/plan: <key>`, `stackorder/apply`, `stackorder/apply: <key>`, and `stackorder/<check-name>: <key>` for named checks |
| Sticky PR comment | One per PR, found by the hidden marker `<!-- stackorder:sticky -->` on its first line |
| Apply PR comment | At most one per apply run of a pull request, found by the hidden marker `<!-- stackorder:run:<run id> -->` on its first line |
| Plan artifact | `stackorder-plan-<slug>-<sha>`, the slug being the key with `/` and `:` replaced by `-`, then `-` and the first 8 hex characters of the key's SHA-256, with the end of a key too long for a file name cut and a 16-character hash ([details](/reference/cli#plan)); the file inside is `<artifact name>.tfplan` |
| Default environment | The instance name for an instance nothing maps; `default` for a stack with no instance that matches no prefix |
