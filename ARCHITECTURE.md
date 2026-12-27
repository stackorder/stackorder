# Architecture

This file is the contract between the packages of this repository and the
`stackorder/actions`, `stackorder/terraform-provider-stackorder` and
`stackorder/example-infra` repositories. The
[design document](https://docs.stackorder.io/design/) is the
source of truth for behaviour; this file pins the shapes, names and library
choices that let packages be built independently and still fit together,
and records where the implementation deliberately departs from the design.
Change it in the same commit as the code it describes.

## Repositories

| Repository | Contents |
| --- | --- |
| `stackorder/stackorder` | Go module `github.com/stackorder/stackorder`: server, CLI, embedded UI, migrations, docs site, Terraform deployment module |
| `stackorder/actions` | `setup` JavaScript action, `resolve` / `plan` / `apply` / `drift` composite actions, reusable `plan.yml` and `run.yml` |
| `stackorder/terraform-provider-stackorder` | Terraform and OpenTofu provider `stackorder/stackorder`: the `stackorder_outputs` data source and ephemeral resource; imports `api/v1` |
| `stackorder/example-infra` | Demo monorepo used by the end-to-end tests |

## Layout of this repository

```text
api/v1/                    wire types shared by CLI, server, UI and tooling (JSON + YAML tags, no logic)
cmd/stackorder/            CLI main; binds internal/scan, internal/graph and internal/validate into internal/cli
cmd/stackorder-server/     server main; wiring only, plus the `migrate`, `healthcheck` and `api-key` (create/list/revoke with optional read-only, installation and expiry scope; needs DATABASE_URL) subcommands
internal/config/           stackorder.yaml and .stackorder.yaml: defaults, validation, per-stack merge
internal/scan/             HCL scanning: discover stacks, parse backends, module sources, remote state, stackorder_outputs reads; git diff
internal/graph/            pure resolution algorithm: affected set, propagation, waves, cycles, DOT output
internal/validate/         composes config, scan and graph into the `validate` command's diagnostics report
internal/report/           pure rendering of check-run output, the sticky PR comment, refusals, drift issues
internal/command/          parsing of `stackorder …` PR comment commands
internal/tf/               terraform / tofu process wrapper, plan JSON summary, metadata-only resource list from state, redaction, hooks
internal/client/           HTTP client for the server API used by the CLI, incl. runner OIDC token fetch
internal/cli/              cobra commands: resolve, plan, apply, drift, check, graph, affected, validate, unlock, version
internal/store/            pgx queries; migrations embedded from /migrations (package `migrations`, `migrations.FS`)
internal/gh/               GitHub App client: JWT, installation tokens, checks, comments, dispatch, reviews, teams
internal/gh/codeowners/    CODEOWNERS parsing with GitHub's matching semantics
internal/oidc/             verification of GitHub Actions OIDC tokens and claim binding
internal/principal/        caller identity and the error vocabulary shared by runs and api
internal/runs/             run state machine, apply gate, locks, wave dispatch, superseding, drift, reconciliation, shared outputs, resource lists
internal/webhook/          HMAC verification, delivery dedup, event persistence
internal/worker/           queue: claim events and jobs with SKIP LOCKED, retries, idempotent handlers
internal/sched/            cron scheduler for drift and housekeeping; leader by advisory lock
internal/metrics/          Prometheus registry, all metric names, HTTP and GitHub client instrumentation
internal/api/              HTTP handlers, auth middleware, sessions and OAuth, API keys, /setup manifest flow
internal/ui/               embed.FS serving of the built UI with SPA fallback
internal/server/           composition of all of the above into one http.Server; used by cmd and by tests
internal/artifacts/        optional S3 or S3-compatible store for full plan text (STACKORDER_ARTIFACT_BUCKET); Put, Get and Delete
internal/stateread/        reads only the root outputs of a state object a grant allows the producer's repository (STACKORDER_STATE_BUCKETS), at the one S3 or S3-compatible endpoint it reads from; stores and logs nothing
internal/testutil/pgtest/  Postgres for tests: TEST_DATABASE_URL or testcontainers, one database per test
internal/testutil/ghfake/  in-memory fake of the GitHub API with inspection and payload builders
internal/testutil/oidcfake/ fake OIDC issuer and runner token endpoint
internal/testutil/faketf/  fake terraform and tofu binary answering per stack from a JSON config, for CLI end-to-end tests
migrations/                golang-migrate SQL files, NNNN_name.up.sql / .down.sql, embedded as migrations.FS
ui/                        Preact + Vite + TypeScript app; `npm run build` writes internal/ui/dist
docs/                      VitePress documentation site
deploy/terraform/          ECS Fargate + RDS + ALB module; examples/ and tests/
test/integration/          server + Postgres + fake GitHub + the CLI on faketf, whole-flow tests (build tag `integration`)
test/e2e/                  real terraform + LocalStack + example-infra + server (build tag `e2e`)
Dockerfile                 multi-stage: node (ui) -> go -> gcr.io/distroless/static:nonroot
.goreleaser.yaml           CLI releases for linux/darwin/windows, amd64/arm64, checksums; server image
docker-compose.yml         local Postgres and LocalStack for development and tests
```

Dependency direction: `api/v1` <- `config` <- `scan`, `graph`, `command`,
`report`, `tf` <- `client`, `cli` (runner side); `internal/validate` composes
`config`, `scan` and `graph`, and `cmd/stackorder` binds it into `cli` with
the scanner and the graph, so `cli` imports none of the three; `api/v1` <-
`store`, `gh`,
`oidc` <- `principal` <- `runs` <- `webhook`, `worker`, `sched`, `api` <-
`server` <- `cmd`; `runs` also imports `stateread` for its `Location` and
`State` types, and `stateread` imports `config` for `S3Service`, the one
comparison of S3 endpoints that the CLI, the scanner and the server share. `runs` talks to GitHub through its `GitHub` interface
(`Client`, `ListInstallations`, `InstallationRepos`), satisfied by `*gh.App`. Nothing under `internal/` imports `internal/cli` or
`internal/server` except `cmd` and tests. `internal/graph`, `internal/report`
and `internal/command` import nothing but `api/v1`, `internal/config` and
the standard library (plus the YAML, glob and cron libraries config pulls
in). `internal/runs` never imports `internal/api` and vice versa; they share
`internal/principal`.

## Libraries

These are fixed. Do not introduce an alternative for the same job.

| Job | Library |
| --- | --- |
| HTTP routing | `net/http` ServeMux with method and wildcard patterns (`"POST /v1/runs/{id}/graph"`) |
| Postgres | `github.com/jackc/pgx/v5` with `pgxpool`; no ORM, no sqlx |
| Migrations | `github.com/golang-migrate/migrate/v4` with the `pgx/v5` database driver and the `iofs` source over an embedded FS |
| YAML | `gopkg.in/yaml.v3` |
| HCL | `github.com/hashicorp/hcl/v2` (`hclparse`, `hclsyntax`), `github.com/zclconf/go-cty` for module argument values, and `github.com/hashicorp/terraform-config-inspect/tfconfig` |
| Plan JSON | `github.com/hashicorp/terraform-json` |
| Globs | `github.com/bmatcuk/doublestar/v4` |
| JWT | `github.com/golang-jwt/jwt/v5` (App JWT signing and OIDC token parsing) |
| Cron | `github.com/robfig/cron/v3` parser and scheduler |
| CLI | `github.com/spf13/cobra` |
| Metrics | `github.com/prometheus/client_golang` |
| Tracing | `go.opentelemetry.io/otel` with the OTLP HTTP exporter, enabled only when `OTEL_EXPORTER_OTLP_ENDPOINT` is set |
| S3 (optional artifact bucket and state reads for shared outputs) | `github.com/aws/aws-sdk-go-v2` `service/s3` and `config` |
| Assumed role for state reads | `github.com/aws/aws-sdk-go-v2` `service/sts` and `credentials/stscreds` |
| Logging | `log/slog`. Server: JSON handler unless `STACKORDER_LOG_FORMAT=text`. CLI: text handler unless `STACKORDER_LOG_FORMAT=json` |
| IDs | `github.com/google/uuid` |
| Tests | standard `testing`, `github.com/stretchr/testify/require` and `assert`, `github.com/google/go-cmp/cmp` for diffs |
| Postgres in tests | `github.com/testcontainers/testcontainers-go/modules/postgres`, skipped when `TEST_DATABASE_URL` is set and used directly instead |
| GitHub API | hand written in `internal/gh` on `net/http`; no go-github |
| UI | Preact, TypeScript, Vite, `preact-iso` router, `@dagrejs/dagre` layout with hand written SVG, Vitest and Testing Library, Playwright for browser tests |
| Docs | VitePress, `vitepress-plugin-mermaid` with `mermaid` 11 |
| Actions repo | `@actions/core`, `@actions/tool-cache`, `@actions/http-client`, esbuild, TypeScript, ESLint with typescript-eslint, Vitest |
| Terraform module providers | `hashicorp/aws` ~> 6.0, `hashicorp/random` ~> 3.6, `hashicorp/http` ~> 3.4 (webhook IP ranges only) |

Go version is the one in `go.mod`; `GOTOOLCHAIN=auto` downloads it. Node 24.
`go.mod` carries `ignore node_modules` so `./...` skips the UI and docs
dependencies.

## Identities and names

- Repository: `repos.id` is GitHub's repository id, which a rename or a
  transfer keeps. `eventRepo` (every webhook handler, `HandleIssueComment`
  included) and the runner token's `repository_id` claim resolve a
  repository by id only, never by name, so a repository recreated under a
  deleted one's name never reaches the deleted one's row. When the name they
  carry differs from `repos.full_name`, as for the `repository` event's
  `renamed` and `transferred` actions, or a delivery comes from another
  installation than `repos.installation_id`, `runs.followRename` reads the
  repository back from GitHub by id, through the delivery's installation,
  under a per-repository advisory lock and
  records GitHub's current name with `store.RenameRepo`, never the carried
  one, which a delivery or a still-valid runner token from before a later
  rename makes obsolete; the API refuses a runner token still naming it
  otherwise. A delivery from another installation, `transferred` or any
  other, also moves the repository to that installation when the store
  knows it and its account owns the repository
  now, and an installation that cannot read the repository changes
  nothing. `RenameRepo` and `UpsertRepo` take
  the same per-name advisory lock and rename a different row holding the
  name to `full_name~id`. A default branch change in a delivery is recorded
  with `store.SetRepoDefaultBranch`, which leaves the name and installation
  alone, so it never writes back an identity read before a rename or
  transfer. `store.DeleteRepo` deletes a repository only while
  it is stored under the installation that removes it, holding the row lock,
  so a `removed` delivery from the installation a transfer left never
  deletes it once the new installation recorded it. The installation
  deliveries that list repositories (`installation` and
  `installation_repositories` `added`) and the daily sync still write the
  listed name and installation with `UpsertRepo`, outside the
  per-repository lock, so a stale one can still record an obsolete
  identity until the next delivery or sync. Names a person or
  configuration gives (`runs/create.go`, `crossrepo.go`, `outputs.go`, the
  human endpoints) are still looked up by name.
- Stack key inside a repo: `path` or `path:instance` (`v1.StackKey(path,
  instance)`, `v1.SplitStackKey`). Paths are repository relative, slash
  separated, no `./`, no trailing `/`. The suffix names an instance of the
  directory (see [Stack instances](#stack-instances)); it is never, by
  itself, a Terraform workspace. A stack that sets `workspace: blue` and
  declares no instances is one instance named `blue`, keyed `path:blue`,
  whose Terraform workspace is `blue`.
- Qualified stack key: `owner/repo//key`. A cross-repo `depends_on` target,
  or the `stack` of a `stackorder_outputs` block in another repository,
  becomes a `v1.Stack` with `External: true`, `Repo` set, `Path` and
  `Instance` split out, and `Key` set to the qualified key, so it can never
  collide with a local stack; the edge's `To.Key` is that qualified key.
  External stacks are never scheduled.
- Module keys: see `api/v1/doc.go`. `uses_module` edge `Meta` always has
  `ref` (empty for local modules) and `source` (the raw spelling at that
  call). The store keeps a ref-less family row per module (`modules.base_key`)
  that module versions attach to; `v1.ModuleDetail.Key` and
  `v1.ModuleConsume.ModuleKey` are the family key without `@ref`, while
  graph nodes and `v1.ModuleConsumer.Ref` carry the pinned ref.
- Inferred `reads_state` edges have `Inferred: true`. Those inferred from a
  `terraform_remote_state` data source carry `Meta` `bucket` and `key` (the
  full S3 object key, workspace prefix included), plus `endpoint` when the
  data source's `config` names an S3 endpoint (`config.S3Endpoint` form);
  a reader and a writer that both name an endpoint match only when
  `config.S3Service` names the same service for both; those inferred from a
  `stackorder_outputs` data source or ephemeral resource carry `Meta`
  `source: stackorder_outputs` and may point at an external stack. When
  both blocks infer the same edge, the remote state `Meta` is kept. A
  stack's `ignore_inferred` suppresses the edge in the scanner with a
  warning; an explicit `depends_on` to the same target replaces it.
- Resolution rules the graph package fixes: a changed path belongs to the
  deepest enclosing stack directory only, and affects every workspace of that
  directory; a changed path also changes every stack directory, local module
  directory and watched file under it, which is how the gitlink path git
  reports for a submodule bump reaches the modules inside the submodule;
  paths under `.terraform` are ignored; git and registry modules
  never match changed paths; edge direction is `From` depends on `To`, so
  `To` applies first and `wave(To) < wave(From)`.
- Server side primary keys are UUIDs (`runs.id`, `stacks.id`, `modules.id`);
  GitHub ids (`installations.id`, `repos.id`) are the GitHub numeric ids.
- Run ids appear in URLs, workflow inputs and check run output as the UUID
  string.
- Check run names: `stackorder/resolve`, `stackorder/plan`, `stackorder/plan: <key>`,
  `stackorder/apply`, `stackorder/apply: <key>`, `stackorder/<check-name>: <key>`
  for named policy checks.
- Sticky PR comment: one per PR, found by the hidden marker
  `<!-- stackorder:sticky -->` on its first line (and by the App's own login).
- Check runs (`runs.check_runs`) and an apply run's comment (`runs.comment_id`)
  record ids of GitHub objects the App created. When editing one is refused
  because it is gone or no longer the App's to edit — a 404, a 410 or a
  non–rate-limit 403, which `gh.ErrEditRefused` matches and GitHub returns
  after the App of a deployment is replaced — the server creates a fresh one
  rather than give up; a rate limit or a 5xx is transient and never does. A
  `comment_id` of 0 marks a terminal run that has no comment and gets none,
  not a live run whose comment is suppressed; a break-glass run is never
  marked so, as its comment carries the announcement.
- Plan artifact name: `v1.PlanArtifactName(key, sha)`, i.e.
  `stackorder-plan-<slug>-<sha>`, where `v1.StackKeySlug(key)` is the key
  with `/` and `:` replaced by `-`, then `-` and the first 8 hex characters
  of `sha256(key)`, so keys such as `a/b` and `a-b` never share a name
  (the design's name has no hash suffix). The name is at most
  `v1.MaxPlanArtifactNameLength` (248) bytes, so the plan file,
  `<artifact name>.tfplan`, fits in a 255-byte file name: a longer slug,
  `v1.BoundedStackKeySlug`, loses the end of the key, cut at a UTF-8
  boundary, and ends with `-` and the first 16 hex characters of
  `sha256(key)`, so keys that differ only after the cut keep different
  names; with a 40-character SHA keys of up to 182 bytes, every key that
  could be planned before the cut, keep their names. A re-plan file whose
  `<plan file>.replanned.tfplan` name would be longer than 255 bytes is
  `<v1.PlanArtifactNameWithin(key, sha, 238)>.replanned.tfplan` in a new
  `replanned-*` directory next to the plan file. The server
  stores the name the runner reports (`run_stacks.plan_artifact`) and never
  recomputes it. The plan file
  inside it is `<artifact name>.tfplan`, written under `STACKORDER_PLAN_DIR`
  (default `.stackorder/plans`) and reported as an absolute path. Next to
  it, after the `post-plan` hook, `plan` writes `<artifact name>.tgz`
  (`.tgz` keeps the name within 255 bytes, as `.tfplan` does), reported as
  the `plan-files` output: a gzip tar of the stack's `.terraform.lock.hcl`
  and the `apply.plan_files` matches, regular files only, at repository
  relative paths, leaving out what `git ls-files` lists, symbolic links,
  files reached through one, `.git` and the git directory `git rev-parse`
  names, `.stackorder/hooks`, the data directory, the plan
  directory unless it holds the stack, and the plan's own files. The
  `plan` action uploads both in one artifact. The
  artifact bucket's `runs/<run id>/<slug>/` prefix uses
  `v1.BoundedStackKeySlug` within 716 bytes, so with a
  `STACKORDER_ARTIFACT_PREFIX` of at most `store.MaxArtifactPrefixLength`
  (256) bytes with its slash every object key fits in S3's 1,024 bytes.
  Keys of up to 707 bytes keep their object keys. A longer key could have
  objects an earlier server stored under the whole slug, from a drift
  check or a plan with a short `--out`: `store.LegacyPlanArtifactKeys`
  names them, the plan text endpoint reads the one the row's `plan_url`
  ends with, so it never serves another result's text, and object deletion
  deletes them too. `artifacts.S3Store` answers
  a key over 1,024 bytes with the prefix as holding no object.
- Workflow files in user repos: `.github/workflows/stackorder-plan.yml` and
  `.github/workflows/stackorder-run.yml` (id `stackorder-run.yml` is what the
  server dispatches). `stackorder-run.yml` inputs: `run_id`, `mode`
  (`plan`, `apply` or `drift`), `wave`, `sha` (commit to check out) and
  `stacks` (JSON array of `v1.MatrixEntry`). The wrapper sets
  `run-name: stackorder ${{ inputs.mode }} ${{ inputs.run_id }} wave ${{ inputs.wave }}`
  so the server can correlate the `workflow_run` event with its dispatch.
- Stacks with no environment mapping run under `v1.DefaultEnvironment`
  (`default`), never under an empty environment name. Server-dispatched
  `plan` and `drift` jobs always run under `default` and assume the plan
  role; only `apply` dispatches carry the stack's environment.
- Hooks `.stackorder/hooks/{pre-plan,post-plan,pre-apply,post-apply}.sh` are
  run by the CLI itself, in CI and locally, with `STACKORDER_STACK`,
  `STACKORDER_STACK_PATH`, `STACKORDER_INSTANCE`, `STACKORDER_RUN_ID`,
  `STACKORDER_SERVER_URL`, `STACKORDER_REPOSITORY`, `STACKORDER_PLAN_JSON`
  and `STACKORDER_PLAN_FILE` (both file paths) set, plus the stack's
  configured `env` variables for the mode (see
  [Stack instances](#stack-instances)). The design assigns hooks to the
  reusable workflow; the CLI owns them so local and CI behaviour match.
  A hook that exits non-zero fails its job: a `pre-plan`, `post-plan` or
  `pre-apply` hook fails before or instead of the tool, and a `post-apply`
  hook fails the stack after a successful apply, reporting
  `v1.ResultFailure` with the apply's resources and state still attached so
  the server blocks the stack's dependents (the infrastructure did change).
- Release assets on `stackorder/stackorder` tags `vX.Y.Z`:
  `stackorder_X.Y.Z_<os>_<arch>.tar.gz` (`.zip` on windows) containing the
  `stackorder` binary, `os` in `linux`, `darwin`, `windows`, `arch` in
  `amd64`, `arm64`, plus `stackorder_X.Y.Z_checksums.txt` (sha256). The
  server image is `ghcr.io/stackorder/stackorder:X.Y.Z` and `:latest`.

## Stack instances

A stack directory can be deployed several times, once per **instance**: the
same code with its own state object, var files, environment variables and
GitHub environment. Every instance is a stack of its own everywhere a stack
appears: the graph, affected sets, waves, locks, runs, checks, artifacts,
drift and the UI. Nothing below needs the server to read the repository;
the CLI renders everything from the checkout and the server re-resolves
policy from the default branch with the same pure functions.

### Identity

- `v1.Stack.Instance` is the key suffix. `v1.Stack.Workspace` is the
  Terraform workspace the CLI selects after `init`; empty means none.
  `v1.RunStack`, `v1.AffectedStack`, `v1.StackDetail` and `v1.MatrixEntry`
  carry `instance` next to `workspace`. `v1.Stack.WatchPaths` lists
  repository-relative files that the stack reads at `init` or `plan`
  (backend config files, var files, the nearest version file when no
  `tool_version` is set, symbolic links and their targets) and
  that its own directory does not own under the deepest-directory rule, so
  a file inside a nested stack directory is a watch path of the enclosing
  stack that reads it. `v1.Stack.WatchGlobs` holds `Effective.Watch`,
  sorted and unique; the resolver matches them against changed paths
  itself, because a file the change deletes is not at the head commit, and
  a match inside the stack's own directory adds `watch_path` to `changed`. A
  gitlink path matches a glob whose leading literal directories hold it.
- Compatibility: an object whose `Instance` is empty but whose `Workspace`
  is set came from a CLI older than this contract; readers treat the
  workspace as the instance. Nothing derives `Workspace` from a key any
  more (`graph/resolve.go`, `graph/matrix.go`, `graph/validate.go`,
  `runs/dispatch.go`, `runs/resolve.go`, `scan.go`, `store/graphs.go` use
  `Instance`).
- Instance names match `[A-Za-z0-9][A-Za-z0-9._-]*`, are at most 64
  characters, and are never `default`. Job-name matching, comment parsing,
  artifact names and GitHub environment names all tolerate that alphabet.
- The store adds no column: `stacks.key` carries the instance and
  `store.Stack.ToV1` splits it out; `stacks.workspace` stays the Terraform
  workspace.

### Configuration

Root `stackorder.yaml` has these instance keys:

```yaml
stacks:
  exclude: ["infra/state-backend"]              # directory globs, never stacks
  instances:
    from_var_files: "workspaces/*.tfvars.json"  # stack-relative glob
backend_config:                                 # -backend-config values for init; at the root only
  - infra/state.s3.tfbackend                    # a file, repository relative        when every stack
  - 'key={{ trimPrefix "infra/" .Path }}/{{ .Instance }}.tfstate'  #                 has a partial backend
var_files: []                                   # -var-file values for plan, stack relative
env:                                            # for the tool and the hooks
  TF_VAR_environment: "{{ .Instance }}"
  TF_VAR_role: { plan: reader, apply: deployer }  # per mode; drift falls back to plan
environments:
  "infra/": "infra-{{ .Instance }}"             # prefix, prefix:instance or :instance
```

`.stackorder.yaml` has `instances`, `backend_config`, `var_files` and
`env`. `instances` is a list of names or a map from name to overrides;
JSON always uses the map form (`v1.StackConfig.Instances`, custom
(un)marshalling). An override (`v1.InstanceConfig`) may set `environment`,
`workspace`, `backend_config`, `var_files`, `watch`, `env`, `plan_output`,
`apply.allowed_teams`, `apply.plan_files`, `depends_on`, `ignore_inferred`
and `outputs`.
`workspace` on a stack with instances is a template such as
`"{{ .Instance }}"`.

- The instance set of a directory (`config.InstanceNames(root, path,
  stack, matchedVarFiles) ([]string, error)`, with `matchedVarFiles` from
  `config.MatchVarFiles(root, dir)` on disk, or `config.MatchVarFilesFS(root,
  fsys)` over any `fs.FS`) is, in order of precedence: the names
  in `instances`; else one per file matched by `from_var_files`, named by
  the file's base name up to its first `.`, sorted; else `[workspace]` when
  the stack's rendered `workspace` is neither empty nor `default` (the
  single workspace instance; the template renders with an empty `.Instance`);
  else one instance with an empty name and a suffix-less key. A derived name that
  is not a valid instance name (`default.tfvars.json`, say), two matched
  files that derive the same name, and a stack workspace that renders to
  an invalid instance name are errors naming the file; a matched file whose
  derived name is not in an explicit `instances` list is a warning
  (`config.VarFileWarnings`) and is not used. Matches are ignored when
  `from_var_files` is unset.
- Var files of an instance, in order: root `var_files`, stack `var_files`,
  the matched `from_var_files` file whose derived name equals the instance
  name, if any, then instance `var_files`, so that a later, more specific
  file wins in Terraform. Paths are relative to the stack directory.
  `backend_config` concatenates root, stack, instance; a value containing
  `=` is `name=value`, anything else is a file path relative to the
  repository root. `env` merges per variable name, instance over stack over
  root; a value is a string or an object with `plan`, `apply` and `drift`
  keys; `drift` falls back to `plan`, and a mode with no value leaves the
  variable as the job already has it. The re-plan inside `apply` runs with
  the `apply` values. `depends_on`, `ignore_inferred`, `apply.plan_files`
  and `watch` concatenate stack and instance lists;
  `Effective.PlanFiles` and `Effective.Watch` hold the globs made
  repository relative by `config.PlanFileGlob`, which escapes the stack path's glob characters
  and refuses a glob whose leading `..` elements leave the repository root;
  a `watch` glob is cleaned first, and may use `..` only before its first
  glob character.
  `workspace`, `plan_output`, `tool` and `tool_version` take the most
  specific value set; `apply.allowed_teams` takes the most specific
  non-empty list. With no `tool_version` set, `config.ResolveDeclared`
  takes the version the stack declares, a `config.DeclaredToolVersion` the
  scanner (and, through `cli.Deps.DeclaredToolVersion`,
  `scan.DeclaredToolVersion` for the CLI) reads: the nearest
  `.terraform-version` / `.opentofu-version` or `.tool-versions` line
  (`config.FindVersionFile`), else the `required_version` attributes of the
  stack directory, override files replacing them, turned into an npm
  semver range by `config.ToolVersionRange` for `setup-terraform` and
  `setup-opentofu`, which leaves out a constraint it cannot translate; `Effective.ToolVersionSource` (and
  `v1.Stack.ToolVersionSource`) names the file, and
  `Effective.ToolVersionWarnings` the contradictions. The server's
  resolution and dispatch read the node's `tool_version`, so they need no
  file access.
- `outputs` (`v1.OutputsConfig`) names the stacks that may read the root
  module outputs of a stack, in `stackorder.yaml`, in `.stackorder.yaml`
  and on an instance: `readers` lists them and `sensitive` (`share` or
  `withhold`, default `withhold`) says whether sensitive outputs are
  served. A reader is a `doublestar` pattern over the stack keys of the
  same repository (`stacks/prod/eks`, `stacks/prod/apps:*`, `**`), or
  `owner/repo//pattern` for stacks of another repository of the same
  installation, where `owner/repo` is literal; `*` does not cross `/`,
  `**` crosses `/` only as a whole path segment (`stacks/**/*:blue`
  matches every `blue` instance under `stacks`, `stacks/**:blue` only
  those one level down), `:` is an ordinary character, and repositories
  compare without regard to case. A pattern must be spelled as a stack
  key is: no surrounding space, no `./`, `//`, `..` or trailing `/`, and
  no `:default` or empty instance, else validation names the spelling to
  write; an entry with a template is checked once rendered. `readers`
  comes from the most specific level that sets it, instance over stack
  over root, and replaces the others, unlike `apply.allowed_teams`:
  `readers: []` on a stack or an instance withdraws a root grant, and
  unset at every level means the outputs are not shared. `sensitive`
  takes the most specific value set, and anything but `share` resolves
  to `withhold`. A null `outputs`, a null `readers` or a null reader is
  an error, so none of them can pass for unset or for no reader, and
  `v1.OutputsConfig.Readers` has no `omitempty`, so nil (`null`) and `[]`
  stay apart in JSON and in `repos.config`. `Effective.OutputReaders`
  (rendered; nil when unset) and `Effective.OutputSensitive` (`share` or
  `withhold`) carry the result, and `config.ReaderAllowed(readers,
  producerRepo, readerRepo, readerKey)` is the one matcher: a
  same-repository entry matches only readers of the producer's
  repository, and an invalid entry never matches. The warning of a pull
  request whose `stackorder.yaml` differs names `outputs` by sub-key, as
  it does `apply`, also when the block is added or removed whole.
- Templates are Go `text/template` with `missingkey=error`, data `.Path`,
  `.Name` (the last path segment), `.Instance` and `.Key`, and functions
  `trimPrefix prefix s`, `trimSuffix suffix s`, `base`, `dir`, `replace old
  new s`, `lower` and `upper`, plus the builtins `and`, `or`, `not`, `eq`,
  `ne`, `lt`, `le`, `gt` and `ge`, and `if` and `with`; `range`, `define`,
  `template`, `block` and every other builtin are refused, and a template
  or function whose output exceeds `config.MaxRenderedLength` (4096
  bytes) fails, so a configuration value cannot stall the server. They
  apply to `environments` values, `environment`, `workspace`,
  `backend_config`, `var_files`, `env` values, `depends_on`,
  `ignore_inferred` and `outputs.readers`. A string without `{{` is used
  as is.
  A rendering error is a validation error of the file that holds the
  template. `config.Render` is the one implementation.
- `environments` keys are `prefix`, `prefix:instance` or `:instance`. A
  key matches when its prefix matches the path (whole segments;
  an empty prefix, allowed only with an instance part, matches every path)
  and, when it has an instance part, that part equals the instance. The
  most specific key wins: one with an instance part before one without,
  then the longest prefix. The instance part must be a valid instance name;
  a prefix may not contain `:`, and two keys whose prefixes normalise to
  the same path (`infra`, `infra/`, `./infra`) with the same instance part
  are an error.
  (The actions' `aws-role-arn-map` deliberately has no `prefix:instance`
  form; an exact `path:instance` key covers that case there.)
- The GitHub environment of a stack is, in order: the instance override,
  the stack's `environment`, the `environments` match (the first of these
  that renders non-empty; `Effective.EnvironmentConfigured` reports that
  one did), the instance name, `v1.DefaultEnvironment`. An instance is
  therefore protected by the GitHub environment of its own name unless
  mapped elsewhere. A `workspace: blue` stack without instances therefore
  applies under `blue`; it sets `environment: default` to apply under
  `default`.
- `config.Resolve(root, path, stack, instance) (Effective, error)` is pure
  and, through `config.ResolveMatched(root, path, stack, instance,
  matchedVarFiles)`, which the scanner and the CLI call to add the matched
  var file, is the one place that merges and renders. `path` carries no
  suffix and an instance `default` means none. `Effective` carries
  `Instance`, `EnvironmentConfigured`, `BackendConfig`, `VarFiles` and
  `Env` (rendered, per mode; `EnvFor(mode)`), `LockTimeouts` and
  `StateLocks` (per mode, only the modes some level sets;
  `LockTimeoutFor(mode)` defaults to `DefaultStateLockTimeout`, 5m, and
  `StateLockFor(mode)` to true, always true for `apply`), and `NoRefresh`,
  the inverse of the most specific `refresh` (`RefreshFor(mode)` is true
  for `drift` whatever it says). It does not need to know
  where an instance came from: the server calls it with the instance it
  splits off a key. `config.EnvironmentFor` returns the raw, unrendered
  `environments` value and never decides an environment. Environment
  variable names match `[A-Za-z_][A-Za-z0-9_]*` and may not start with
  `STACKORDER_`, `GITHUB_`, `ACTIONS_` or `RUNNER_`, nor be `PATH` or
  `HOME`, compared without regard to case, except the GitHub provider's
  variables in `config.GitHubProviderEnvNames` (`GITHUB_TOKEN`,
  `GITHUB_OWNER`, `GITHUB_BASE_URL`, `GITHUB_APP_ID`,
  `GITHUB_APP_INSTALLATION_ID`, `GITHUB_APP_PEM_FILE`); `default` is refused as an
  instance name in any letter case, since GitHub environment names ignore
  case. A null list item under `instances`, a null `env` value, a null
  `outputs` and a null `outputs.readers` or item of it are errors.
- Validation is strict (`KnownFields`): an unknown key is an error.

### Scan and graph

- `stacks.exclude` beats both `stacks.discover` and `stacks.include`.
- Symbolic links: `filepath.WalkDir` does not follow them, and the scanner
  reads through the `os.Root`, which refuses a link out of the checkout.
  `scanner.followLinks` resolves a path one component at a time with
  `os.Root.Lstat` and `os.Root.Readlink`, and returns every link it passes
  and the repository-relative path it reaches, which need not exist; a
  path that leaves the checkout or meets an absolute link is not followed.
  A local module `source` through a link to a directory is keyed by the
  target directory, and the links passed are recorded against the calling
  directory. A link to a directory is never a stack: one in
  `stacks.include` warns, and so does one matching `stacks.discover` whose
  target declares an `s3` backend for either tool and is not a stack. For
  a file link the walk considers, readable or not, the links passed and the
  target outside the link's own directory are recorded against the link's
  directory; after `scanModules`, `setWatchPaths` adds the paths recorded
  against a stack's directory and every local module directory it reaches
  with its tool, and the links and resolved path of each backend config
  and var file.
- The scanner reads the configuration files a directory's tool loads:
  `.tf` and `.tf.json` for `terraform`, and also `.tofu` and `.tofu.json`
  for `tofu`, where a `.tofu` or `.tofu.json` file replaces the `.tf` or
  `.tf.json` file of the same base name and `override.tofu` and
  `*_override.tofu` are override files. A stack directory takes the tool
  of its `.stackorder.yaml`, else the root's. A local module directory is
  read once per tool of the stacks that reach it, so a module shared by a
  `terraform` and a `tofu` stack gives each the calls, `stackorder_outputs`
  blocks and module arguments its tool sees; a `modules.paths` directory is
  read with the root's tool and is a module node when it holds a file of
  either kind. A module node's edges are the calls of the tools stacks read
  it with: a call that only one of them sees is a `uses_module` edge from
  each stack of that tool reaching the module instead, so a change below it
  affects only those stacks, and a reading with the root's tool that no
  stack shares adds no edge to a module that stacks of the other tool
  reach. `tfconfig` lists only `.tf` and `.tf.json` files, so a
  selection with OpenTofu files is loaded file by file through
  `tfconfig.LoadModuleFromFile`. A `.stackorder.yaml` that fails to parse
  is a scan error when either tool finds an `s3` backend in its directory.
- Every configuration file the scanner reads, and every `backend_config`
  file, goes through one `hclparse.Parser` first, including the files that
  `tfconfig.LoadModuleFromFilesystem` parses again with its own parser.
  Their syntax errors are collected as `scan.ParseError`s, not warnings, and
  once every file is read `Scan` returns them, sorted, in one error matching
  `scan.ErrParse`, because a block lost to a syntax error can drop a stack
  or an edge. Each error is recorded under the module view that parsed it,
  and the errors of a view no stack loads, such as the root tool's view of a
  `modules.paths` directory that only the other tool's stacks call, are
  discarded with its edges, and so are those of the modules that only such
  a view calls. `ParseJSON` leaves the template inside a JSON
  string unparsed, so in every JSON configuration file it reads the
  scanner parses the templates of `stackorder_outputs.stack`, the
  `terraform_remote_state` attributes and module arguments other than
  `source` and `version`, whether or not a stack uses the value, and
  collects their syntax errors the same way, under the view that loaded
  the file.
  The diagnostics of a file that parses, such as a block with
  missing labels, stay warnings. `validate` turns each `ParseError` into an
  error diagnostic with its file, line and column.
- The scanner globs `from_var_files` in each stack directory, computes the
  instance set and calls `addStack` once per instance.
- The effective `v1.Backend` of an instance starts from the literals of the
  `backend "s3"` block and overlays the rendered `backend_config` entries in
  order: a file is parsed as HCL attributes and `name=value` sets one
  attribute; only `bucket`, `key`, `region`, `dynamodb_table`,
  `use_lockfile` and `workspace_key_prefix` are read, everything else is
  ignored. A missing file is a scan error. Inferred `reads_state` edges and
  the shared-state-object warning therefore work per instance, including
  two instances that render the same key.
- `WatchPaths` holds the backend config files, the var files, and the
  symbolic links and their targets that the stack's own directory does not
  own, sorted and unique. `TreeHash` covers `*.tf`, `*.tf.json`, `*.tofu`
  and `*.tofu.json` files whatever the tool, `*.tfvars`, `*.tfvars.json`
  and `*.tfbackend` files, `.terraform-version`, `.opentofu-version` and
  `.tool-versions` files, every backend config file, var file and
  `from_var_files` match the scan read, whatever its name, the configuration
  files of a local module in a directory the walk skips or keeps no
  configuration file of, and the
  destination of every symbolic link, so pointing a link elsewhere is never
  a cache hit.
- `scan.Tree` is the walk the scanner and `validate` share. It skips `.git`,
  `.terraform` and `node_modules` by name and, inside a git work tree, the
  untracked paths one `git ls-files --others --ignored --exclude-standard
  --directory` lists outside those three, except the root `stackorder.yaml`, so a working tree scans as a clean checkout of its
  changes would. The scanner also leaves ignored files out of the `tfconfig`
  load of a walked module directory that keeps a configuration file, of the `from_var_files` matches and of a
  stack's `.stackorder.yaml`; files the configuration names explicitly
  (`backend_config`, var files, a local module source in an ignored
  directory) are still read, and hashed. Outside a work tree nothing is ignored. A changed path equal to a stack's watch path, or matching
  one of its watch globs, affects that stack with reason `watch_path`, and so does a changed version file in a
  parent of a stack directory whose stack sets no `tool_version` and has no
  nearer version file (`config.VersionFileAffects`), so adding one is
  caught too; `v1.Stack.VersionFile` names the nearest one, even when it
  names no version, such as `latest`, since it still hides those above it.
- A rendered `depends_on` or `ignore_inferred` entry without a suffix that
  names a directory with instances resolves to the instance of the same
  name when the target has one, else to the target's only stack when it
  has exactly one; a `depends_on` entry that resolves to nothing is kept as
  written with a warning, as any unknown target is today, and an
  `ignore_inferred` entry that resolves to nothing suppresses nothing. A
  cross-repository entry is kept as written; it names its instance itself,
  with a template if it wants the same one. A cross-repository
  `ignore_inferred` entry, and a cross-repository `depends_on` that replaces
  an inferred edge, match the edge's target with `owner/repo` compared
  case-insensitively. An `ignore_inferred` entry qualified with this
  repository resolves as its unqualified key, and one that, cleaned as a
  path, names a stack of this repository (`stacks/prod//vpc`) keeps that
  reading. A cross-repository `ignore_inferred` entry that no
  `stackorder_outputs` block of the stack or of its local modules reads is
  a warning.
- A `data` or `ephemeral` `stackorder_outputs` block, in a configuration
  file the stack's tool loads, infers a `reads_state` edge from each
  instance of its stack when its `stack` attribute is a literal string;
  override files replace a block's `stack`. A `path` or `path:instance`, or the same qualified with this
  repository, must equal a stack key exactly; an `owner/repo//key` of
  another repository, in canonical form with an `owner/repo` of GitHub's
  name characters, becomes an external stack. A non-literal `stack` warns
  to add `depends_on`; a key that names no stack, a malformed key (an empty
  repository part included) and a stack reading its own outputs are
  warnings without an edge. Blocks are also read in every local module the
  stack reaches through module sources, transitively, and infer the same
  edges from the stack; a module no stack reaches infers nothing, and the
  stack's own directory, reached again through a module, is not read twice.
  A block in a module whose `stack` refers only to `var.<name>` values takes
  them from the literal arguments of each `module` block that calls the
  module, one level up (`stack = var.producer` with
  `producer = "stacks/vpc"` in the call); a warning about the result points
  at that `module` block, once per call. Any other warning about a block in
  a module points at the block, once per block. Each names the module's
  directory (`data.stackorder_outputs.vpc in module modules/lookup`), and
  one about a non-literal, malformed or unknown `stack` says that only
  `depends_on` orders the stacks that call the module; like a direct block's
  warning, it stays after they add `depends_on`. A module directory that is
  also a stack directory does not repeat the warnings of that stack's own
  blocks. Registry and git module sources are not fetched, so a block inside
  one infers nothing and warns nothing, and the stack needs `depends_on`;
  a module reached through a symbolic link to a directory is read at the
  link's target; `terraform_remote_state` is read only in the stack's own
  directory.
- A listed var file that does not exist is a scan warning; the CLI errors
  at plan.
- Affected reasons, in order: `changed`, `watch_path`
  (`v1.ReasonWatchPath`), `module`, `reads_state`, `dependent`,
  `requested`, `applied`. `graph.Input.Applied` marks `applied` before
  propagation, so dependents follow it. The server fills it, for the
  workflow's `UploadGraph` and for server plans of a pull request, with
  `deployedStacks`: the stacks whose lock the pull request holds and that
  one of its apply runs left `applying`, `applied`, `failed` or `unknown`,
  or that an apply run still in progress has `pending` or `planned`, since a
  dispatched job may already be running before its start is reported.

### CLI

- `--stack path:instance`, help text `stack key: path or path:instance`.
  With instances, declared in `instances` or derived from `from_var_files`,
  the suffix must name one and a bare `path` is an error listing them; with
  none, the suffix is a Terraform workspace (equal to `workspace` when set,
  ad hoc otherwise, and a valid instance name either way). `check --stack` resolves the key the same way,
  but only warns when the stack cannot be loaded for another reason, so a
  verdict can still be posted from a job without a checkout.
- `init` passes `Effective.BackendConfig`, files resolved to absolute paths
  against the repository root, followed by `STACKORDER_BACKEND_CONFIG`, and
  `-reconfigure` whenever `Effective.BackendConfig` is not empty, so two
  instances can share one checkout; in that case it also resets the
  selected workspace to the instance's own (or `default`), since the
  checkout's `.terraform` may have been left on another instance's.
- Results of every mode carry `StackResult.Backend`, read after `init` from
  `terraform.tfstate` in the tool's data directory, so `-backend-config`
  files and `STACKORDER_BACKEND_CONFIG` are already merged in, and, for an
  `s3` backend with a bucket and a key, `StackResult.State`, whose key is
  the one the S3 backend of both tools writes
  (`config.ResolvedStateObjectKey`): the backend key as written in the
  default workspace, else `path.Join` of the `workspace_key_prefix`, the
  workspace the tool uses and the backend key. That workspace is found as
  the tool finds it: a non-empty `TF_WORKSPACE` in the tool's environment
  (`EnvFor(mode)` over the process environment), else the `environment`
  file in the data directory, which workspace selection writes and an
  earlier run may have left, else `default`. `State` is left out when
  workspace selection fails. The prefix is `env:` only when it is unset
  (null in `terraform.tfstate`); an empty string is no prefix.
  `v1.Backend` cannot tell the two apart, so keys computed from it (the
  scanner, the drift report, the UI) read an empty prefix as `env:`. The
  scanner and the drift report clean the key as `State` does, but the UI's
  `stateObjectKey` (`ui/src/format.ts`) joins the parts without cleaning
  them, so in a named workspace a key or prefix with dot segments or
  doubled slashes gives a state link to a different object than `State`.
- `plan`, the re-plan inside `apply` and `drift` pass one `-var-file` per
  `Effective.VarFiles`; each must exist, and the error names it.
  `apply <planfile>` passes none. Plan-time values of non-ephemeral variables are
  frozen in the plan file; only `ephemeral` variables take the `apply`
  value of `env` on an apply from a saved plan.
- Every `plan` and `apply` the CLI runs passes `-lock-timeout` from
  `--lock-timeout`, else `LockTimeoutFor(mode)` (the re-plan inside
  `apply` uses the `apply` value; nothing when it is 0), or `-lock=false`
  and no timeout when `StateLockFor(mode)` is false (`session.lockOptions`).
  The tool puts `TF_CLI_ARGS` and `TF_CLI_ARGS_<command>` before explicit
  arguments, so a `-lock-timeout` or `-lock` either already holds, in the
  tool's environment (`EnvFor(mode)` over the process environment), is not
  passed again; an explicit `--lock-timeout` still is, even `0`. A `-lock`
  there takes the place of `StateLockFor(mode)`, and `-lock=false` passes
  no timeout. The variables are read as the tool reads them,
  `TF_CLI_ARGS_<command>` first: split into words (`shellFields`), where
  only a word that starts with `-` is a flag and the word after a flag that
  takes a value is skipped (`cliFlags`). Jobs of
  `stackorder-run.yml` queue per stack in `stackorder-stack-<key>`, but
  pull request plans run outside that group, so the wait on the state lock
  is what keeps them from failing on contention.
- `session.planOptions` passes `-refresh=false` to every plan of `plan`
  and `apply` when `RefreshFor(mode)` is false, never to `drift`.
  `plansWithoutRefresh` also counts a last `-refresh=false` in
  `TF_CLI_ARGS_plan` or `TF_CLI_ARGS` (`envCLIFlags`, read like the lock
  flags); a drift check it reaches warns. `StackResult.NoRefresh` is a
  `*bool`: plan and drift results set it only when true, and an apply
  result sets it, true or false, once a new plan produced a summary, and
  leaves it nil when the job applied the saved plan or its new plan failed.
  `resultPatch` stores it in `run_stacks.no_refresh` for plan and drift
  results, and for an apply result only when set, `startApply` copies it
  to the apply row, and `stackMarkdown` and `internal/report` mark such
  plans in the step summary, the stack check, the sticky comment and its
  refused new plans.
- Plan variants. `command.Parse` reads `--replace <address>` and
  `--refresh-only` after `stackorder plan` into `Command.Replace` and
  `Command.RefreshOnly`, and sets `Command.Invalid` for an unknown option,
  an option after another verb, an address `command.ValidAddress` refuses,
  both options, `--replace` without exactly one stack or `--refresh-only`
  without one; `HandleIssueComment` refuses an invalid command with that
  reason. `commandPlan` passes the `v1.PlanVariant`, with the commenter as
  `RequestedBy`, through `planPullRequest` into `serverPlan.variant`;
  `startServerPlanOnce` refuses it through `variantRefusal` (a replacement
  resolving to other than one stack, or a refresh-only stack whose latest
  plan of the head that is not refresh-only proposes changes while the
  pull request affects it, by a reason other than `requested` or by the
  files it changes, dependents included whatever `propagate.dependents`
  says, or that has no such plan while
  those files affect it, or that is unplanned), checks it again in the
  creation transaction (`variantStillAccepted`) against the plans of the
  head committed by then, then stores it in `run_stacks.variant` (migration 0028,
  jsonb) of every row; `startApply` copies it to the apply row. Pushes,
  re-runs and later comments without the option build rows without it.
  The dispatched plan job reads it in `session.readVariant`, only when
  its event carries a `run_id` input, from `GET /v1/runs/{id}`, and
  `planOptions` passes `Replace` and `RefreshOnly` to `tf.PlanOptions`,
  never with `-refresh=false`; an apply job takes it from its row.
  `session.summarize`, `addressSet`, `noChanges` and `sameChanges` read
  `resource_drift` for a refresh-only plan (`tf.SummarizeRefreshOnly`
  fills `PlanSummary.Drifts` and `Drifted`, which `Empty` counts and
  `SummaryAddressSet` includes). Every result echoes the variant it planned
  with in `StackResult.Variant`; `RecordResult` turns a successful plan or
  drift result whose echo differs from the row's (`PlanVariant.SamePlan`)
  into a failure (`variantMismatch`), so an older CLI cannot report an
  ordinary plan as the requested one, and `resultPatch` records the echo of
  a manual apply row that has none. `internal/report` labels the stack
  check, the sticky comment (`variantSection`) and the step summaries
  (`VariantNote`), and the run page shows it.
- Held state locks. `session.fail` parses the redacted output of a
  `tf.ExitError` with `tf.ParseStateLock`, which reads the `Lock Info`
  block after an `Error: Error acquiring the state lock` diagnostic, into
  `StackResult.StateLock` (`v1.StateLockInfo`). `resultPatch` replaces
  `run_stacks.state_lock` (migration 0029, jsonb) on every result: with
  the lock of a failed result whose id is set, each field cut to 1 KB with
  NUL as U+FFFD, the result's tool, and as `Holder` the row that
  `store.ProbableStateLockHolder` matches by time (another run's row of the
  stack that started by `created`, had not finished before it, and is
  `unknown`, `planning`, `applying` or `cancelled` or of a superseded or
  cancelled run, latest start first, with `StateLockSkew` of slack), and
  with NULL otherwise. `RunStack.ToV1` returns it with `error_text` cut to
  `MaxRunStackErrorText`, and `StackRun.ToV1` returns it in the stack
  history. `internal/report` titles a failed stack with a lock
  `<Mode> failed: state lock held` and renders `stateLockNote` in the check
  and the sticky comment's detail block; `unknownNote` keeps the
  `--force-state` advice for applies only. Stackorder never takes,
  releases or edits the state lock.
- The tool process and the hooks get the process environment without
  `STACKORDER_GITHUB_TOKEN` (`tf.EnvGitHubToken`, stripped in
  `tf.processEnv`), then `EnvFor(mode)` after the automation
  variables, and `STACKORDER_STACK` (the key), `STACKORDER_STACK_PATH`,
  `STACKORDER_INSTANCE`, `STACKORDER_RUN_ID` (the run id the CLI uses),
  `STACKORDER_SERVER_URL` (the `--server` value) and
  `STACKORDER_REPOSITORY` (`owner/repo`), each set even when empty, so an
  inherited value never disagrees with the CLI. Values of configured
  variables whose names match the secret pattern of `envSecrets` join the
  redaction set.
- The redactor masks the numbered source lines under a diagnostic's
  `on <file> line <n>:` reference when the file is not `.tf`, `.tf.json`,
  `.tofu` or `.tofu.json`, since a var file or backend config file holds
  values whatever their names. `tf.SnippetMasker` carries that state from
  line to line, for `Redact` over whole text and for `maskWriter` over the
  streamed log. Once the last-MiB capture of a command's output drops
  output, `tailBuffer` masks the numbered lines that lead what it keeps,
  since the reference they follow may be among the dropped lines.
  The reference must reach the masker intact, so `Redact` masks snippets
  before it replaces secret literals, the error text redacts a failed
  command's whole output before cutting its excerpt, and `ExitError`
  masks a snippet line it quotes on its own. `Redact` also masks the
  snippet of a configuration file whose name it masks, since a second
  pass can no longer tell that file from a var file.
- `Redact` masks secret literals by byte range rather than with a
  `strings.Replacer`: it finds every occurrence of every literal, overlapping
  ones included, merges the ranges that overlap and writes one `***` per
  merged range. A replacer never lets matches overlap, so when the end of one
  value was the start of another it left the rest of the second in clear text.
  The secret patterns report byte ranges too: when any literal occurs,
  `Redact` merges the ranges the patterns find in the original text with the
  literal ones before it runs the patterns again in order, so a merged literal
  range that takes in a `password` key or the start of an access key id does
  not stop the pattern from masking the value.

### Server

- Apply-time environment, `allowed_teams` and `plan_output` come from
  `config.Resolve(defaultBranchRoot, path, defaultBranchStackConfig,
  instance)`, never from a field read off the raw file. The stack config
  is nil when the default branch has no stack file in that directory; the
  environment recorded on the plan row is never used. Dispatch grouping
  by environment, binding and deployment protection work as for any stack.
- Runs whose keys share a directory are independent: separate locks,
  separate concurrency groups, separate artifacts.

### Actions

- `aws-role-arn-map` keys are `prefix/`, `path:instance` (an
  exact key) or `:instance` (that instance in any directory). Precedence:
  exact key, then `:instance`, then the longest prefix, then
  `aws-role-arn`. Plan and drift jobs keep the single plan role.
- New input `aws-role-session-name` on both reusable workflows: a name or
  a JSON object with `plan`, `apply` and `drift` keys, passed as
  `role-session-name` after sanitising to `[\w+=,.@-]` and 64 characters.
- The runner's credentials model for one OIDC bootstrap role and a
  provider `assume_role` chosen by an `env` variable is documented, not
  coded: the plan and apply roles are the two OIDC roles the workflows
  already take, the provider's role is `TF_VAR_<name>` with a `plan` and an
  `apply` value, and the variable is `ephemeral` so the apply value is used
  when applying a saved plan.

## Actions repository interface

Composite actions `resolve`, `plan`, `apply`, `drift` take `stack` (except
resolve), `run-id`, `server-url` (required everywhere), `working-directory`
and `github-token` (default `github.token`, passed as
`STACKORDER_GITHUB_TOKEN` and used only for the CLI's neutral fallback
checks; not on apply). `plan` adds `upload-artifact` and
`retention-days` (5); `apply` adds `plan-run-id` and `artifact`. `resolve`
outputs `matrix`, `waves`, `affected` (JSON array of stack keys), `count`,
`run-id`, `unconfirmed`, `stackorder-version`.

Reusable `plan.yml` inputs: `server-url` (required), `aws-role-arn`,
`aws-role-arn-map`, `aws-role-session-name`, `aws-role-duration-seconds`,
`aws-region` (us-east-1), `tool`, `tool-version`,
`stackorder-version`, `runner`, `max-parallel`, `working-directory`,
`base-ref`, `stacks`. Its `resolve` job needs `pull-requests: read` in
addition to the design's four permissions; the caller's job must carry the
permissions block because a called workflow cannot raise them. Fork pull
requests are skipped with a step summary; the server posts the neutral check.

Reusable `run.yml` inputs: `run-id`, `mode`, `wave`, `sha`, `stacks`
(required), `server-url` (required), `aws-role-arn-map`, `aws-role-arn`,
`aws-plan-role-arn`, `aws-role-session-name`, `aws-role-duration-seconds`,
`aws-region`, `tool`, `tool-version`, `stackorder-version`, `runner`,
`max-parallel`, `working-directory`. Every job runs under
`environment: ${{ matrix.environment }}` and in concurrency group
`stackorder-stack-<key>` without cancel-in-progress, with `queue: max`
from `stackorder/actions` v1.4.0 so that a later job
never replaces one waiting. Role selection: `apply` uses the first match of
`aws-role-arn-map`, whose keys are `prefix/`, `path:instance` or
`:instance`, in the order exact key, `:instance`, longest prefix (a key
with `:` is never a prefix), falling back to `aws-role-arn`; `plan` and `drift` use `aws-plan-role-arn`, falling
back to `aws-role-arn`. `plan.yml` selects from the map the same way.
`aws-role-session-name` is a name or a JSON object with `plan`, `apply` and
`drift` keys (`drift` falls back to `plan`; `plan.yml` uses `plan`),
sanitised to `[\w+=,.@-]` and 64 characters and passed as
`role-session-name`; empty keeps `GitHubActions`. The key forms and the session name ship in
`stackorder/actions` v1.0.0. From v1.6.0 `aws-role-duration-seconds` takes
the same two forms, must resolve to an integer from 900 to 43200 (anything
else fails the job before the role is assumed) and is passed as
`role-duration-seconds`; empty keeps the action's one hour. It lengthens
only the session the job assumes, never a role chained from it.

From `stackorder/actions` v1.5.0 each `run` job ends, whatever its result,
by uploading its stack's result (key, environment, mode, wave, job status,
drift, changes, plan summary, run attempt) as the artifact
`stackorder-result-<namespace>-<wave>-<job index>`, where the `version`
job picks `<namespace>` at random once per call so that two calls in one
workflow run never mix their results, and a `results` job with
`needs: [version, run]`, `if: always()` and `permissions: {}` merges them, in the order
of `stacks`, into the workflow outputs `results`, `failed`, `failed-stacks`,
`drifted`, `drifted-stacks` and `run-url`; a stack with no artifact is
`unknown`, and so is one whose artifact an earlier attempt uploaded when
the `version` job ran in this attempt, so every job was re-run, or when
the `run` job failed but every artifact says `success`. A job of a
later attempt first uploads its stack as `unknown` under the same name,
so a re-run job that starts but dies before it reports does not keep an
earlier attempt's result unless that upload failed too; when the
`version` job did not run again, one rejected or cancelled before its
first step ran nothing and keeps it. Callers route these to chat or incident tools from their own
`stackorder-run.yml`, so the server keeps no outbound destinations. The
job is named `results ()`, from which `jobStackValue` reads no key, and the
result steps use `continue-on-error`, so neither can fail a reported plan
or point a stack at the wrong job.

Job names carry the stack key last: `run.yml` names its jobs
`<mode> wave <n> <key>` and `plan.yml` its plan jobs `plan <key>`. The
server reads the key from these names, after the caller's `<job> / `
prefix, or from GitHub's default matrix form `<job> (<key>, …)`, to match
`workflow_job` events and to choose among dispatches that share a title.

`apply.max_parallel` in `stackorder.yaml` caps the number of stacks the
server puts in one apply dispatch; job level parallelism is the caller's
`max-parallel` input, because dispatch inputs are fixed by the wrapper file.

## Runner endpoints

Stack keys in paths are percent-encoded with `url.PathEscape` (slashes become
`%2F`); Go's ServeMux matches the escaped path and `r.PathValue` returns the
decoded key.

| Method and path | Body | Response |
| --- | --- | --- |
| `POST /v1/runs` | `v1.CreateRunRequest` | `v1.CreateRunResponse` |
| `POST /v1/runs/{id}/graph` | `v1.GraphUploadRequest` | `v1.ResolveResponse` (200 with `cycles` set when resolution fails on a cycle) |
| `POST /v1/runs/{id}/resolve-failure` | `v1.ResolveFailureRequest` | `v1.Run` (the failed run) |
| `PUT /v1/repos/{owner}/{repo}/default-graph` | `v1.RecordGraphRequest` | `v1.RecordGraphResponse` |
| `POST /v1/runs/{id}/stacks/{key}/result` | `v1.StackResult` | `v1.RunStack` |
| `POST /v1/runs/{id}/stacks/{key}/checks/{name}` | `v1.CheckVerdict` | `v1.Check` |
| `GET /v1/runs/{id}` | | `v1.Run` |
| `GET /v1/repos/{owner}/{repo}/stacks/{key}/outputs?run=&reader=` | | `v1.StackOutputs` of stack `{key}` of `{owner}/{repo}`, the producer, read as `reader`, a stack of run `run` (see Shared outputs); runner token or API key, which may omit `run` and `reader`, never a session; `Cache-Control: no-store` |
| `POST /v1/unlock` | `v1.UnlockRequest` with `repo` and `stack_key` | `v1.UnlockResponse` |

A manual run (`POST /v1/runs` with an API key, `trigger: manual`, `mode:
apply` and `stacks`) makes the server take the locks before answering and
release them when the results arrive; this is how `stackorder apply --local`
works.

Only the server reports `stackorder/plan`, so a pull request's resolve job
that fails before its graph is resolved must still reach it, or a required
`stackorder/plan` waits with no reason. `cli.runResolve` reports a failed scan
(configuration, scan, base or changed paths) and `cli.resolveWithServer` a
refused `CreateRun` or `UploadGraph`: on a `pull_request` event with a server,
the CLI registers the plan run if it has not and sends the redacted error with
`POST /v1/runs/{id}/resolve-failure`. `runs.ReportResolveFailure` checks the
token as `UploadGraph` does and, under the `planRunKey` advisory lock, moves
only a `pending` run still bound to the token's workflow run attempt (a
concurrent workflow run may have taken it over in `CreateRun`) to `failed` with the warning `the resolve job failed: …`,
then renders `stackorder/resolve` with the reason and the
`stackorder/plan` roll-up. It never fails a `planning` run, whose graph another
attempt uploaded. When the report cannot be made (unreachable server, refused
`CreateRun`, or a `404` from a server without the route) the CLI posts a failed
`stackorder/resolve` with `STACKORDER_GITHUB_TOKEN` or `GITHUB_TOKEN` (`cli.failureCheck`), and never
`stackorder/plan`, which would compete with the App's check of the same name; a
`409` posts nothing. `UploadGraph` fails the run itself, through the same
check, only for an uploaded `config` that fails validation, with the warning
`the resolve job failed: invalid config: …`: a store error is a `500` the
client retries, so failing the run there would turn a transient error into a
refused retry, and such a run is closed by `runs.closeUnreportedPlan` when its
workflow run ends. A due render of a `failed` plan run without a graph rebuilds
`stackorder/resolve` from that warning, so a check GitHub refused is created
by `runs.retryRenders`, unless a newer plan run of the same commit has started
since and owns that check.

`PUT /v1/repos/{owner}/{repo}/default-graph` makes the graph a push-triggered
resolve job scanned on the default branch the repository's default-branch
graph, so a direct push to the default branch updates the stack lists,
`/v1/overview`, removed stacks and drift scheduling at once instead of waiting
for the next planned merge, which is the only other thing that moves
`repos.default_graph_id` (`runs.recordDefaultGraph`). `runs.RecordDefaultGraph`
accepts only a `push` token (`event_name` is `push`) whose `repository` and
`repository_id` are the repository's and whose `ref` is
`refs/heads/<default branch>`; the request graph's SHA must be the token's
`sha` (it may be left empty to take it). It then reads the branch head from
GitHub under the per-repository advisory lock `default-graph:<repo id>`
(`runs.atDefaultHead`) and records the graph with `store.SaveGraph` and
`store.SetDefaultGraph` only when the head still equals that SHA; otherwise the
response has `recorded: false` and a `reason`, so an out-of-order, superseded or
force push, whose commit is no longer the head, cannot replace a newer graph,
and the last push to reach the head wins. The merge path
(`runs.recordDefaultGraph`) shares this ordering through the same
`runs.atDefaultHead`: it records the merged pull request's plan graph only while
the merge commit is still the branch head, so a delayed or redelivered merge
webhook that arrives after a newer push cannot revert the default branch to the
pull request's older graph. In `before_merge` mode the merge releases the pull
request's orchestration locks (`runs.releaseMergeLocks`) before this recording,
so a failed head read, which makes `runs.onMerged` return an error and the
queue retry the merge event, never keeps those locks held. `SetDefaultGraph` reconciles
`stacks.removed_at` in both paths. A suspended installation's runner token is refused at
authentication with 403 before the handler runs (`internal/api/auth.go`, like
every runner endpoint), so a suspended installation records nothing. The server
never scans a repository itself; the graph is always the one a resolve job
uploads. No
existing workflow posts here yet; a push trigger in `stackorder/actions` is a
follow-up, and a repository that has not adopted it keeps the previous
behaviour.

`v1.StackResult.State` is a `v1.StateObject` (`bucket`, `key` with the
workspace prefix, `region` unless the backend takes it from the
environment): the S3 object that held the stack's state after init and
workspace selection, omitted when unknown. `runs.RecordResult` records it
as the stack's `stacks.state_object` from an accepted apply or drift
result, manual runs included and whatever the outcome, since a job that
reports one got past init; never from a plan result or a graph upload. A
refused or repeated result records nothing, and neither does a result of
a run older than the run that recorded the current object. With a
`runs.StateReader`, an object that `StateReader.Allows` refuses for the
run's repository is not recorded either: `store.ClearStackStateObject`
clears the stack's object instead, under the same run order, so reads
answer `state_location_unknown` rather than serve an object the stack has
left, and the location one repository reports is never another
repository's state unless grants of different repositories overlap. An
object without a bucket or key, one no grant of the repository covers, or
a store error is logged at warn level without failing the result.

`v1.StackResult.Resources` is a `v1.ResourceList` (`total`, `truncated`,
`items` of `v1.StackResource`: `address`, `type`, `module`, `provider`,
`tainted`, `deposed`), the managed resources of the stack's persisted
state, never an attribute value. The CLI reads it with `tf.Runner.ShowStateJSONRaw`
(`show -json -no-color` with no file, through `capture`, so nothing is
streamed or written) in apply jobs whenever the tool ran, failed applies
included, after the post-apply hook, and in drift jobs after the plan
whatever its outcome once init succeeded, each read under its own 5 minute
timeout; plan jobs never set it. `tf.Resources` walks the modules without
parsing addresses, `tf.RedactResources` redacts the four strings and merges
addresses that collide, and `finalize` cuts the list with `tf.FitResources`
to `v1.MaxResultBytes` minus the result without the list minus 64 KiB. Any
failure warns and leaves it nil without changing the exit code;
`session.post` posts once more without the list on a 413, or on a 400
`invalid` whose `details.field` starts with `resources`. `runs.RecordResult`
records it for apply and drift runs, from an accepted result whatever the
outcome, manual runs and both duplicate-result branches included, so a
retry after a failed write records it; a refused result records nothing.
`cleanResources` rebuilds each item from the whitelisted fields, dropping
`last_change`, drops an item with an empty address or type, invalid UTF-8,
a control or Unicode format character, an address or module over 2048
bytes or a type or provider over 512, sorts, merges duplicates by OR-ing
their flags, clamps `total` between the item count and 10,000,000, and sets
`truncated` when anything was dropped or left out. It warns once with
counts and the first dropped item's index, field and reason, never an item's
content. The write uses a detached 10 s context, and a failure is logged at
warn level without failing the result. Unlike `state_object`, which follows
run order, a list replaces the recorded one only when its `observed_at` is
not older, computed on the database clock: `now()` for a confirmed apply
result posted for the first time, whose job reads state after the apply and
its hooks, right before posting; the stack row's `run_stacks.finished_at`,
which that first accepted post stamped, for a confirmed apply result that
arrives through either duplicate-result branch, falling back to the run's
`created_at` when it is null; and the run's `created_at` for a drift or
unconfirmed apply result, a lower bound on when its job read state.
`runs.resourceObservation` picks the rule as a `store.ResourceObservation`.
Run order would let a drift run created while an apply waited for approval,
which may read state before the apply changes it, replace the apply's
list; this rule rejects it, and any drift run created before an apply's
list was recorded, even when it posts later. Dating a repeat by its first
post means a late replay, such as an API key posting a finished manual
run's result again, never replaces a list recorded by a drift run created
or an apply posted since the stack finished, while a retry whose first
list write failed still records unless such a list exists. The cost is
discarding a drift list equal to the apply's.

`v1.StackResult.PlanText` and `ErrorText` end up in Postgres `text`
columns, which cannot hold U+0000. The CLI's `session.planText` and
`session.fail` replace each NUL with U+FFFD after redaction and before
`tf.Truncate`, and `runs.resultPatch` does the same for every client
before the artifact write and `cutUTF8`, so a NUL in the tool's output or
in an API key holder's result never makes the server refuse the result.
The replacement is three bytes long, so `resultPatch` sets
`PlanTextTruncated` whenever its own `cutUTF8` shortens the text.
`store.UpdateRunStack` still refuses a NUL with `ErrInvalid` (SQLSTATE
`22021`), for any other caller.

`v1.StackOutputs` carries the root-module outputs of a stack: `repo`,
`stack`, the state's `serial`, `lineage` and `terraform_version`,
`outputs` mapping each name to a `v1.StackOutput` (`value` and `type`, the
cty type as state writes it, both raw JSON, and `sensitive`), an empty
object rather than null when there are none, and `withheld`, the names of
the sensitive outputs the producer withholds, omitted when empty.
`api/v1/testdata/stack_outputs.json` and `stack_outputs_empty.json` pin
its wire format.

Authentication: `Authorization: Bearer <GitHub OIDC token>` for runners,
`Authorization: Bearer sk_<key>` for automation, cookie `stackorder_session`
for humans. An automation key may be scoped read-only, limited to one
installation and given an expiry (see Human and automation endpoints). Every
runner token is accepted once (its `jti` is recorded), so the CLI requests a
fresh token for every call. Errors are `v1.Error` with
codes `unauthorized` (401), `forbidden` (403), `not_found` (404), `invalid`
(400), `conflict` (409), `refused` (409, apply gate; `details.failures`),
`locked` (423, `details.conflicts`), `superseded` (409),
`unprocessable` (422), `internal` (500), `unavailable` (503, JWKS,
database or a state object unreachable). Reading a stack's outputs
refuses with the generic codes above and the `v1.ErrCode*` codes
`outputs_disabled` (404), `outputs_not_shared` (403),
`producer_unapplied` (409), `state_location_unknown` (409), `state_bucket_not_allowed` (403),
`state_not_found` (404), `state_access_denied` (403), and
`state_encrypted`, `state_unsupported`, `state_too_large` and
`state_unreadable` (422); a state read that fails for now, such as an S3
throttle or 5xx, is 503 `unavailable`. A `principal.CodedError` answers
with its own code, message and details and the status of its `Kind`:
`ErrNotFound` 404, `ErrForbidden` 403, `ErrConflict` 409,
`ErrUnprocessable` 422, `ErrUnavailable` 503, any other 500. The CLI's
`internal/client` retries network errors, timeouts, `429` (from a rate limiter
or reverse proxy in front of the server) and 5xx three times, honours a
`Retry-After` header in either form, capped at a minute, and treats a `429` or
5xx that persists through the retries as unreachable. The CLI exits 3 on
`forbidden`, `conflict`, `refused`, `locked` and `superseded`,
and on its own fail-closed decisions (an unreachable server during apply). `invalid` carries `details.field` and `details.reason` when a
field is at fault, a JSON type error in a body included, whose field is
its path without array indexes, such as `resources.items.tainted`, the
same whichever Go release built the server. A body
over its route's limit (8 MB for graph uploads, 1 MB, `1 << 20` bytes, for
every other POST under `/v1` and `/auth`, results included through
`v1.MaxResultBytes`, which has the same value) is 413 with
code `invalid`; `POST /webhooks/github` has no API limit, `internal/webhook`
bounds it.

## Human and automation endpoints

Sessions or API keys. Lists take `?limit=&cursor=` and return `v1.Page[T]`
with `next_cursor`.

| Method and path | Response |
| --- | --- |
| `GET /v1/me` | `v1.Whoami`; for an API key `login` is `apikey:<name>` and `admin` is true |
| `GET /v1/overview` | `v1.Overview` |
| `GET /v1/repos` | `v1.Page[v1.RepoSummary]` |
| `GET /v1/repos/{owner}/{repo}/graph?ref=&run=` | `v1.GraphView`; `ref` is a full commit SHA, a unique prefix of at least 7 characters of a recorded graph's SHA (ambiguous: 400 `invalid`) or `default` (the default-branch graph), never a branch name; without `ref` the repo's default-branch graph when known, else the latest |
| `GET /v1/repos/{owner}/{repo}/runs?status=&pr=&mode=` | `v1.Page[v1.Run]`, newest first |
| `GET /v1/repos/{owner}/{repo}/stacks?removed_with_resources=` | `v1.Page[v1.StackDetail]`; `true` lists the removed stacks flagged with resources left instead of the live ones |
| `GET /v1/stacks?removed_with_resources=` | `v1.Page[v1.StackDetail]`, the live stacks of every visible repo, ordered by repo full name, then key, or with `true` the flagged removed ones |
| `GET /v1/stacks/{id}` | `v1.StackDetail` |
| `GET /v1/stacks/{id}/runs` | `v1.Page[v1.RunStackRef]`, newest first |
| `GET /v1/stacks/{id}/resources` | `v1.StackResources`: the recorded list with each item's `last_change` from `store.StackResourceChanges`; 200 with `items: []`, `total` 0 and no run fields when nothing is recorded; a removed stack keeps its last list; 404 through `visibleStack`; not paged, since a result body bounds the list |
| `GET /v1/modules?q=` | `v1.Page[v1.ModuleDetail]` |
| `GET /v1/modules/{id}` | `v1.ModuleDetail` |
| `GET /v1/runs/{id}` | `v1.Run` |
| `GET /v1/runs/{id}/stacks/{key}/plan` | `text/plain`: the run stack's full plan text, read from the artifact bucket at `store.PlanTextArtifactKey` (`runs/<run id>/<slug>/plan.txt`); 404 `not_found` when the row has no `plan_url`, the server has no artifact bucket or the object is gone |
| `POST /v1/stacks/{id}/unlock` | `v1.UnlockResponse` |
| `POST /v1/stacks/{id}/acknowledge-removal` | `v1.StackDetail`; optional `v1.AcknowledgeRemovalRequest` |
| `POST /v1/runs/{id}/rerun` | `v1.CreateRunResponse` |
| `POST /v1/runs/{id}/cancel` | `v1.Run`; optional `v1.CancelRunRequest` (`interrupt`); 409 once the run finished |
| `GET /v1/audit` | `v1.Page[v1.AuditEntry]` |
| `GET /v1/freezes?repo=` | `v1.FreezeList`: the active freezes the caller sees (`store.ListActiveFreezes`), with `can_freeze` for `repo` and `can_freeze_server` |
| `POST /v1/freezes` | `v1.Freeze` (201); `v1.CreateFreezeRequest`; without `repo` an administrator API key only, with it a session with admin permission on the repo (`CanAdministerRepo`) or a key that may write and sees it; 409 when the scope is frozen |
| `DELETE /v1/freezes/{id}` | `v1.Freeze` with `lifted_at` set; same authorization as setting it; 404 once lifted |
| `GET /v1/keys` | `v1.APIKeyList`; unscoped administrator API key only |
| `POST /v1/keys` | `v1.CreatedAPIKey` (201), the secret shown once; `v1.CreateAPIKeyRequest` (optional `read_only`, `installation_id`, `expires_at`); unscoped administrator API key only |
| `DELETE /v1/keys/{id}` | `v1.APIKey` with `revoked_at` set; unscoped administrator API key only |
| `GET /auth/login?next=`, `GET /auth/callback` | redirects |
| `POST /auth/logout` | 204 |
| `GET /setup`, `GET /setup/callback`, `GET /setup/installed` | HTML |
| `POST /webhooks/github` | 202 |
| `GET /healthz`, `GET /readyz`, `GET /metrics` | see below |

A session user sees only repos whose installation account is one of the
user's organisations (or the user's own login). An unscoped API key sees
every installation; an installation-scoped key (`api_keys.installation_id`
set) sees only that installation and nothing of others — the server resolves
the installation to its account in `apiKeyIdentity` and the key then reuses
the session visibility machinery through `identity.accounts`/`identity.sees`,
so repository and stack lists, overview counts, runs, plan text, shared
outputs, resources and the audit log are all filtered, and anything of
another installation answers `404 not_found` exactly as an absent object
does, with no `404`-versus-`403` existence oracle. A key whose installation
is no longer installed sees nothing (the scope never collapses to the
every-account filter). A session records the organisations at sign-in, so a
membership change takes effect at the next sign-in. For a person,
`GET /v1/audit` keeps the entries they made and those whose `details.repo`,
or `target` (`owner/repo…` or `kind:owner/repo…`), names a repository they
see, so a page may hold fewer than `limit` items and still carry
`next_cursor`; `GET /v1/modules` sets `total` only for unscoped API keys.

A key is scoped in three independent ways (`migrations/0016_api_key_scopes`,
columns `read_only`, `installation_id`, `expires_at`, all permissive by
default so rows from before the migration stay unscoped administrators). A
read-only key (`read_only`) is refused every mutating route centrally in
`with`: an API key whose request method is not `GET`/`HEAD` is `403 forbidden`,
which covers every route in the `authRoutes` table, including one added later,
without a per-handler check. An `expires_at` in the past makes
`store.VerifyAPIKey` refuse the key exactly as a revoked one, so an expired
key is `401 unauthorized`; expiry is re-checked on every request.

State-changing human endpoints require the session cookie plus a same-origin
`Origin` or `Sec-Fetch-Site` check. The `/v1/keys` endpoints are the one
administrator-only surface: they carry the `adminKey` auth mode, which `with`
enforces after authentication, so a session is `403 forbidden`, a runner
token `401`, and only an *unscoped* API key — `identity.isAdmin`, read-write,
installation-wide and non-expiring — manages keys. A read-only,
installation-scoped or expiring key is refused, so a restricted key can
neither list, create nor revoke keys, and therefore can never obtain a broader
key, and a time-boxed key can never mint a permanent one. `isAdmin` matches
`store.APIKey.Admin` and is the single chokepoint the scope narrows. Creating and revoking a key is audited as `api_key_created`
and `api_key_revoked` with the key name as the target and the scope in
`details`; the store writes the mutation and its audit entry in one
transaction, so a key never exists without its creation entry and the audit
record is only ever written by the call that takes effect, which means a
repeated revoke of an already-revoked key records nothing. The secret is
returned once at creation and never stored in the clear. The same operations,
with the same scope flags, are available offline through
`stackorder-server api-key`.
Unknown `/v1/*` and `/auth/*` paths return a JSON 404, not the UI.
Everything else under `/` serves the embedded UI with SPA fallback to
`index.html`. `GET /metrics` is open unless
`STACKORDER_METRICS_TOKEN` is set, in which case it requires
`Authorization: Bearer <token>`. `GET /readyz` returns 200 when the database
answers, in setup mode too. Until `server.New` has run the migrations and
`Run` serves the full handler, the listener answers with `api.Starting`:
`/healthz` 200, `/readyz` 503 `unavailable` naming the start-up stage
(`waiting for the migration lock`, `migrating to version N (name)`, then
`migrations are done; setting up`), and every other request 503. `GET /setup` shows the App manifest form, in
setup mode and for `?force=1` with `STACKORDER_ALLOW_RESETUP`, only to a
browser holding the setup token: `?token=<token>`, compared in constant
time, sets the signed `stackorder_setup_auth` cookie (path `/setup`, one
hour, bound to the token) and answers 303 to the same URL without the
token; without the token or the cookie the page answers 403.
`GET /setup/callback` converts a code only with the signed state cookie the
form page set, and finishes the conversion even if the browser disconnects.
While a conversion runs, `/setup` and other callbacks answer 409 and keep
their cookies, so a reload after a failed conversion retries the same code.
Once a callback has created an App the token and its cookie
stop working on that instance until it restarts; its `/setup` then says an
App exists and its callback answers 409. The flag is in memory, so other
instances sharing the token keep accepting it until they restart, which is
why one instance during setup is the recommendation. `GET /setup/installed`
needs no token: it echoes only the installation id GitHub passes.

## Run state machine

Run status: `pending -> planning -> planned -> applying -> applied`, with
`failed` reachable from `planning` and `applying`, `unconfirmed` reachable
from `pending` and `planning`, `superseded` reachable from any non
terminal state when a new head SHA arrives for the same PR, and `cancelled`
reachable from `pending`, `planning`, `planned` (apply runs only) and
`applying`.

Stack status within a run: `pending -> planning -> planned -> applying -> applied`;
`failed` from `planning` and `applying`; `blocked` when a transitive
`depends_on` or `reads_state` predecessor failed (`v1.RunStack.BlockedBy`
names them); `noop` when a propagated or `applied`-only stack's plan is empty and no stack in its
`replan_after` changes outputs, or, for any stack, its re-plan after them is empty;
with `apply.skip_empty_plans` (`planView.skipEmpty`, read by `planViewAt` from
`repos.config`), `noopCandidate` takes any stack whose plan reports no changes
and has an empty summary, whatever its reasons;
`unconfirmed` when the CLI reported without a confirmed server round trip;
`unknown` when the job vanished; `skipped` when the requester named a subset
that excludes the stack; `cancelled` when its run was cancelled before its
job started.

Cancel (`runs/cancel.go`): `stackorder cancel`, which takes the pull
request's newest run that `cancellable` accepts, and `POST
/v1/runs/{id}/cancel` (`Service.CancelRun`) both run `cancel`. Under the
run's dispatch lock it moves the run to `cancelled` with
`store.CancelRun`, a conditional update that loses to a run already
terminal (409), records `runs.cancelled_by` and `runs.cancel_interrupt`, and moves the rows still
`pending` or `planned` (`pending` or `planning` for a plan or drift run) to
`cancelled` in the same transaction (`cancelUnsent`), except, in an apply,
those of a dispatch GitHub accepted, whose jobs may be running before
their `workflow_job` delivery arrives, and the row of a manual apply, whose
CLI applies as soon as its run exists. The guards already in place then stop
new work: `dispatchWave` and `resend` return for a terminal run,
`stillSendable` refuses a send in flight, `HandleDeploymentProtectionRule`
rejects the jobs, and the CLI refuses to apply. After the commit,
`cancelWaitingJobs` lists the jobs of each bound, open apply dispatch whose
workflow run is still on its first attempt, from that attempt, and
moves a `pending` or `planned` row whose job GitHub still lists as queued,
waiting or pending, or does not list, to `cancelled`, and leaves an
`applying` one, whose job a `workflow_job` delivery already reported in
progress or waiting, since a listing older than that delivery cannot
overrule it; a row of a dispatch not bound yet waits for
its job's result; job statuses only move forward, so such a job
reaches the CLI's run check after the cancel. A job that confirms its run
once it is `cancelled` posts the result status `cancelled` for a row still
`planned` or `applying`, which `RecordResult` accepts only for a cancelled
apply run, and not from a re-run attempt or for an `unknown` row, since an
earlier attempt may have applied it. Plan and drift runs, and an apply cancelled with `interrupt`,
also have their bound workflow runs cancelled (`gh.CancelWorkflowRun`,
audited as `workflow_run_cancelled`), and a pull request plan run its
`runs.workflow_run_id`, once and only while it still runs the attempt the
plan recorded (`cancelPlanWorkflowRun`), whose plan view then reads `cancelled` while
stacks it cancelled are unplanned; a plan dispatch bound later, or an
apply one when `runs.cancel_interrupt` is set, is cancelled once its
`workflow_run` event or reconcile binds it (`cancelLateWorkflowRun`), and
again on each reconcile pass while it is in progress, since a refused cancel
is only logged. Reconcile looks up a dispatch of a cancelled run that was
never sent by its display title, since GitHub may have accepted it before
`MarkDispatchSent` failed, and completes it (`abandonCancelled`) only once it is older than the
unbound-dispatch timeout, no send of it is under way and GitHub lists no
workflow run that may be its own; it never resends it.
`settleCancelled` runs from `cancel` or from `advance`. It first cancels
the rows still `pending` or `planned` that GitHub never accepted
(`cancelUndispatched`), which a stop between the run's move to `cancelled`
and its stacks' can leave, and settles once no row is still running:
`runs.cancel_settled_at`
(`ClaimCancelSettle`) is claimed first, so it posts the "cancelled" reply
and settles the locks at most once, and an error after the claim is not
retried, while reconcile (`settleCancelledRuns`, which pages through every
such run) settles a cancelled run that finished over a minute ago and has
not claimed its settlement, as a stop between the cancel and its settlement
leaves, and queues a render when that cancels stacks; the reply says the locks were released only when the release
succeeded. A non-comment apply releases them as on any finish; a
comment-triggered one releases them only when no apply of the pull request
reached any of its stacks (`ReachedStacks`, which skips `cancelled` rows),
else keeps them. Until it settles, `activeApply` counts a cancelled apply
with a row still running as running, so a new apply of the pull request
cannot take over its locks and overlap it. A `stackorder-run.yml` workflow run that completes
`cancelled` without Stackorder asking (`markRowsGone`) lists the jobs of
the attempt that completed and classifies each unfinished row by its job
(`neverStarted`) in the transaction in which `completeDispatch` marks the
dispatch completed, so reconcile retries a classification that failed; a
re-run attempt's completion, or a first attempt's whose workflow run GitHub
already shows on a later attempt, leaves every unfinished row `unknown`,
since another attempt may have applied it. A row is `cancelled` when
the job never reached a runner, `unknown` when it started, even if the row
was still `planned` because its `workflow_job` delivery had not arrived,
and, for a row whose job GitHub does not list, `cancelled` while it is still
`pending` or `planned` (`planning` for a plan) and `unknown` otherwise, with
a warning naming the workflow run;
`advance` then moves the run to `cancelled` (`cancelledByHand`) with an
empty `cancelled_by`, and later waves are not dispatched.

Roll-up: a run is `planned` when every stack is `planned`, `noop` or
`skipped`; `applied` when every stack is `applied`, `noop` or `skipped`;
`failed` when any stack is `failed`, `blocked` or `unknown` and no stack is
still running; `cancelled` as above, whatever its stacks.

The `stackorder/apply` check of a comment-triggered (`before_merge`) apply
is not the roll-up of one run: `applyViewAt` takes every stack of the head
commit's plan view from the newest apply run at that SHA whose row for it is
not `skipped` or `cancelled` (and, in a finished run other than a cancelled one, is terminal; a `noop` row counts only
while the stack's newest plan is still a no-op, and an older apply does
not stand in for one that no longer is), and renders that view on
the newest apply run's check. A stack no apply covered is `skipped` in the
view, even when its plan is empty, so it passes the apply gate before it counts,
or `cancelled` when the newest apply that cancelled it is the only one to name it.
The view numbers every row by its plan wave. When no stack failed, is
running or is unconfirmed, a `skipped` stack makes the check
`action_required`, so a subset apply cannot satisfy branch protection while
other affected stacks wait. Because the view depends on the plans, rendering
a plan run at the SHA renders the newest apply run's check again. A bare `stackorder apply` targets the plan-view
stacks no apply run covered as `applied` or `noop`.
The apply comment and run page keep the per-run view. `on_merge` applies
keep the per-run roll-up. A deployed stack (`deployedStacks`) that the plan
view of the head SHA leaves out fails the check, through
`report.AppliedNotPlannedCheck`, both on the newest apply run and on the
plan run's "No stacks affected" check, and the sticky comment names it.
Releasing a lock of a pull request renders its newest plan run again: the
release marks that run's `render_due_at` in the same transaction, so a
render that fails after the release is retried like any other.

When a PR merges into the default branch, its latest graph becomes the
repository's default-branch graph (`repos.default_graph_id`), which the
graph endpoint and module consumer queries prefer over the newest PR graph.
The default branch is the one the event's repository names, which also
updates `repos.default_branch`; a merge into any other branch counts as a
close without merge.

Per-stack policy (`allowed_teams`, `plan_output`) comes from the default
branch: the default-branch graph when known, else the `.stackorder.yaml`
files read through the Contents API at the default-branch head. A
default-branch `plan_output: summary` always wins over the PR's copy.
A pull request is resolved under the `stackorder.yaml` it uploads; when
that differs from `repos.config` after defaults, it is resolved under both
and the affected sets are united, stacks of the default-branch graph (else
the latest graph) that only `repos.config` discovers and finds affected
are added to the commit's graph, and the run warns with the keys that
differ. Such a stack whose directory the pull request deletes (a changed
path under it, and the directory gone at the head per the Contents API) is
left out of the graph and the run warns that it is recorded as removed.
After resolving, `runs.removedStacks` diffs the uploaded head graph (not
the stored graph the default-branch configuration extends) against the
default-branch graph (never the latest graph): a local stack of the default
graph that the uploaded graph lacks is removed when a changed path lies under
its directory, or when `stackorder.yaml` is a changed path and the directory
exists at the head (Contents API, `Service.pathAt`), with its `stack_resources.total` and `stacks.state_object`,
else the state object its default-branch backend names. The list is
returned as `removed`, kept in `runs.removed_stacks` by
`recordResolution` (`[]` for none, `NULL` on a run no upload resolved), and
rendered from there into `stackorder/resolve` (`report.Options.Removed`
from the rendered run) and the sticky comment (from the newest run of the
plan view whose column is not `NULL`). `runs.removalDependencies` then refuses a
`depends_on` edge of the uploaded graph to a removed stack, and a
`reads_state` edge of the default graph from a local stack the uploaded graph
still lists, unless the uploaded graph has that reader read the same
`bucket`/`key`/`endpoint` (a rename), even when the pull request edits the
reader. A removed reader counts as still listed under each uploaded-graph
stack new to the default branch whose backend keeps its state object
(`movedStacks`, a moved directory). A refusal, checked before a dependency cycle fails the run, fails the run
like the matrix limit, with no stack rows and the warning `the resolve job
failed: this pull request removes a stack …`, and `planPullRequest` refuses
a `stackorder plan` comment while the newest plan run of the head commit
that a graph upload resolved (`removed_stacks` not `NULL`) failed with that
warning; a newer run no upload resolved, such as a server plan,
does not lift it. A GitHub error in `pathAt` fails the run the same way,
graph recorded, with `the server could not check whether …`, so a plan
comment cannot skip the check. `stillFree` checks the same under the plan-run lock that
`recordResolution` takes, paging through every plan run of the commit to
the newest one an upload resolved rather than the plan view's 50, so a server plan of the pull request (a comment
or `Rerun`) cannot start between the refusal and its check; the apply
gate's plans layer refuses the same way, and `startApply` checks again
under that lock before it creates the apply run, so an earlier plan of the
commit cannot be applied either. `workflow_job` events of the pull-request plan workflow, matched
through `runs.workflow_run_id`, move stacks to `planning`. A plan job of
that workflow or of a plan dispatch that completes with any conclusion
but `success` or `skipped` (a skipped job ran no step, so it is another
job named after the stack) moves its stack from `planned` to `failed`
(`failReportedPlan`), also in a finished run, when the row's
`plan_run_id` and `plan_run_attempt`, recorded from the reporting job's
OIDC `run_id` and `run_attempt`, are the job's run and attempt. It finds
the plan runs through those rows (partial index `run_stacks_plan_run_idx`)
rather than `runs.workflow_run_id`, which a later workflow run of the same
head commit takes over while the run is planning, and its update is guarded
by the same run and attempt, so a newer attempt's plan is never failed; the plan
run then fails too (`advancePlan` moves a plan run from `planned` or
`unconfirmed` to `failed`). A redelivery for a row it already failed
runs `advance` and the render again, so a failure interrupted between the
row update and the run's status still finishes the run. A completed
`workflow_run` of any workflow but `stackorder-run.yml`, matched the same
way and of an attempt no older than `runs.workflow_run_attempt`, closes the
open pull request plan run it registered (`closeUnreportedPlan`): with the
pull request's head still at the run's SHA, its stacks that never reported
become `unknown` and the run takes a warning naming the workflow run, which
fails it; a run with no stacks fails with the warning alone; a moved head
supersedes the run instead. Reconcile closes such runs older than two
minutes whose workflow run GitHub reports completed, or answers 404 for,
reading 500 open plan runs of each status per pass from where the last
pass stopped, so older runs are reached behind runs it cannot close.
Named check verdicts may
not use the reserved names `resolve`, `plan` or `apply`. A pull request has
at most one apply in flight. An apply of a PR that affects nothing is
answered with a comment, while a `before_merge` PR whose head affects
nothing still gets a successful `stackorder/apply` check so branch
protection can pass. With `apply.skip_empty_plans`, `renderRollup` writes
`stackorder/apply` from the plan roll-up the same way, through
`report.EmptyPlansCheck`, when `planView.nothingToChange` holds (the head
commit's plans are `planned`, every row is a planned no-op and no named
check failed), `staleNoopKeys` finds no stale row (with the setting on it
checks every planned no-op, not only `applied` ones), every plan job
succeeded (`gatePlanJobs`) and the newest comment
apply of the head SHA, if any, is `applied`, `failed` or a settled
`cancelled` and every row's plan run was created after it settled
(`emptyPlansOnly`, `planView.plannedAfter`; a row's `started_at` is when
the server heard of its job, so it cannot show when planning began). A
`workflow_job` that ends with `success` or `skipped` renders the plan runs
its workflow run attempt planned again (`renderPlansOfJob`), and the
nothing-to-apply answer of `commandApply` renders the newest plan run too; a failed or out-of-date plan
roll-up keeps its conclusion. Once that no longer holds, as when a plan of
the same head SHA finds changes, `withdrawPassedApplyChecks` turns each
`stackorder/apply` a plan run of the head SHA carries, and no newer comment
apply of it replaced, into `action_required` (`report.ApplyAwaitedCheck`). `commandApply` answers such a PR with a
comment and `applyOnMerge` returns without an apply run (`emptyPlansGate`:
`nothingToChange` and no layer 3 failure).

## Freezes

A freeze (`freezes`, `runs/freeze.go`) covers one repository, or every
repository when `repo_id` is null; a partial unique index keeps one
unlifted freeze per scope. `store.ActiveFreeze` returns the repository's
or the server-wide freeze, whichever was set first, that is neither lifted
nor past `expires_at`. It is checked before the gate by `commandApply`
(refusal comment, command audited with reason `frozen`) and `applyOnMerge`
(refusal comment, `apply_frozen` recorded before it, which a replay of the
merge finds by repository id and merge SHA, so it is never retried), and again inside the
`startApply` and `createManualRun` transactions (`423 frozen` through a
`principal.CodedError` of kind `ErrLocked`); by `dispatchWave` for apply
runs before it advances the wave, and inside `dispatchStacks`'s dispatch
transaction, so a held run stays at its wave with its next stacks
`planned` and no dispatch; by `send`, so a dispatch is not sent, and by
`reconcileRepo` before it resends or times out an unsent dispatch, which
it keeps for after the freeze with its `held_at` moved to the pass
(`store.RestartUnsentDispatch`), as the timeout counts from the later of
`dispatched_at` and `held_at` while the search for its workflow run still
starts at `dispatched_at`, judging the freezes at the pass's time
and reading a dispatch again before it times it out, or timing out none
when the pass's expiry sweep failed, for apply waves and, under
`include_drift`, drift checks; by `HandleDeploymentProtectionRule`, which
rejects an apply; and by `ScheduleDrift` and `RunDriftStack` through
`store.ActiveDriftFreeze`, the first covering freeze with `include_drift`,
which may not be the one `ActiveFreeze` returns. Plans, unlock, cancel and reads never consult it. Lifting
(`LiftFreeze`, or `expireFreezes` in each reconcile pass, as `stackorder`)
audits `freeze_lifted` and moves the `held_at` of the unsent dispatches it
held to the lift (`store.RestartHeldDispatches`) in the transaction that
lifts it, as setting one audits `freeze_set` in the transaction that
creates it, and enqueues `JobDispatchWave` under a key of its own (`wave:<run>:<n>:lifted:<freeze>`,
as the held wave's key stays taken) for every pending or applying apply
in scope with an undispatched wave (`heldWave`) that has dispatched one
before, and renders the others, leaving an apply that never dispatched to
`recoverStalledApply`, which checks that its plans are current;
setting one renders them all so the sticky comment and the apply roll-up
show it (`report.Options.Freeze`). `stackorder_freezes_active` is
refreshed on each change and reconcile pass.

## Apply gate, in order

1. A requester is required (an empty requester fails; API keys are trusted)
   and may apply every affected stack: `allowed_teams` membership (`active`,
   nested teams count, cached 60 s) or push permission when the list is
   empty. A membership lookup GitHub refuses with a `403` that is not a rate
   limit is a refusal quoting GitHub's message; a rate limit or any other
   lookup failure is an error, so the caller retries or reports it.
   `Service.authorizeStacks` holds this check, and unlocks run it too:
   `Service.Unlock` refuses a person with `403 forbidden` after the push
   check, and `commandUnlock` lists the pull request's locks, authorizes
   their stacks, releases only the permitted ones with
   `store.ReleaseLockOfPR` and names the kept ones in its reply. API keys
   skip it.
2. The PR is open and not merged, not a draft (`draft` is false and
   `mergeable_state` is not `draft`), `mergeable` is not false and
   `mergeable_state` is not `dirty` (`blocked` is not a refusal, because
   `stackorder/apply` is itself a required check); approvals on the head SHA
   from users with push permission (a later `CHANGES_REQUESTED` or a
   dismissal cancels one) >= `require_approvals`; `four_eyes` and
   `require_codeowner_review` (owner reviews also only from users with push
   permission) when set.
3. Every affected stack has a `planned` row for the current head SHA, with
   a plan artifact when `apply.from_plan` is true, that no apply overtook.
   `gatePlanJobs` lists the jobs of each distinct `plan_run_id` and
   `plan_run_attempt` once (`actions/runs/{id}/attempts/{n}/jobs`) and
   refuses a row whose plan job, matched by name as `workflow_job` events
   are against every row of the plan view and then kept only when it
   matches a row of that attempt, has not completed or ended other than `success` or `skipped`, which covers a job still
   running steps after its report and a lost failure delivery. Every row
   of the attempt is also refused while any job of the attempt named after
   no stack, as with a hand-built job given its own `name`, has not
   completed or ended other than `success` or `skipped`, since that job may
   be its plan job and a job named after the row, such as a matrix lint
   job, need not be; a row with `plan_run_attempt` 0 and a 404 pass. With `apply.from_plan`, `gateArtifacts` then lists the
   artifacts of each distinct `plan_run_id` once and refuses the other
   rows whose `plan_artifact` the list lacks, or all of them when GitHub
   answers 404 for the workflow run, since deleting a run deletes its
   artifacts; an expired artifact passes, for the CLI's re-plan. The
   overtaken check: the newest `applied` apply row of the stack by a run
   of another pull request or a manual run (`store.LatestApplies`) must
   not have finished after the plan row started (`started_at`, else the
   plan run's `created_at`). A row the apply would mark `noop` without
   `apply.skip_empty_plans` is exempt (`overtakenPlans` keeps an empty plan
   only that setting skips, since it alone shows nothing needs applying),
   except that `staleAppliedNoops` refuses such a row with the `applied`
   reason, or with the setting on any planned no-op, when an apply run of the same pull request not taken from that
   plan row (`source_run_id`), whenever it was created, may have deployed
   the stack (`mayDeploy`) without finishing it before the plan row started
   (with the setting on, before its plan run was created), since the empty
   plan may predate what that apply changed. With
   `apply.require_current_base` (default true), `compare/{head}...{tip}`
   against the default branch tip lists no commits the head lacks that
   change an applied stack directly, through a watch path or through a
   local module, resolved over the graph the plans were made from and over
   the default-branch graph (`repos.default_graph_id`), so a local module a
   stack still uses on the default branch counts even when the pull request
   stopped using it; stacks reached only as dependents are left out. A comparison listing 300 files,
   GitHub's cut-off, refuses every applied stack. The refusal names the
   first five commits the comparison lists and, when there are more, links
   `compare/{head}...{tip}`. When the named stacks are a proper subset of
   the planned ones, `dependency order` refuses each named stack that
   reaches, over `depends_on` and `reads_state` edges of the plans' graph
   and through unnamed affected stacks (`subsetPredecessors`), an unnamed
   affected stack that is neither a planned no-op (`plannedNoop`, no apply
   of it that did not succeed is newer than the plan, and no predecessor
   it reaches through planned stacks changes outputs, by
   `replanAfter`, in the plan the comment names it with or in its applied
   row of any earlier apply of the head SHA that finished after the plan
   run was created, `applyView.loadHistory`, and no rule of
   `staleAppliedNoops` makes it stale, `staleNoopKeys`)
   nor `applied` or `noop` in the apply view of the head SHA. `startApply`
   checks it again under the `apply:<repo>:<pr>` lock that guards layer 5,
   so an apply of such a stack that fails while the comment is gated still
   refuses it.
4. Every named check on those stacks is `pass` (`warn` passes, `fail` refuses
   unless it is waived: `gateChecks` skips a `fail` whose `Check.Waiver` is set).
5. No stack the apply would lock is locked by another PR, and no other
   apply of this PR is in flight. `startApply` locks only the rows `markReplans` left
   `planned`: a `noop` row is never dispatched, so it takes no lock, and
   `gateLocks` leaves out the planned no-ops that `markReplans` would mark
   `noop` (`Service.lockedAtApply`, through the same `replansAt`), so a
   planned no-op kept `planned` to be planned again is checked as well.

All failures are collected and reported together in one PR comment naming
the failing layer and the exact reason. Policy for the gate is read from the
default branch `stackorder.yaml` (`repos.config`), never from the PR's copy.

`stackorder break-glass` runs the same gate with `gateInput.breakGlass`.
Layer 1 then needs push permission and `active` membership of an
`apply.break_glass.teams` team (`gateBreakGlass`, refused as layer 1
`break glass`), and `gateResult.overridable` moves the `allowed_teams`
failures of layer 1 (`gateAuthorization`), the review failures of layer 2
(`gateReviews`: approvals, `four_eyes`, code owner review) and every
failure of layer 4 to `gateResult.overridden`; the pull request's
state (`pullStateRefusals`) and layers 3 and 5 still refuse. With
something overridden, `startApply` stores `runs.break_glass` (migration
0026: the reason and the overridden failures) with the run and writes the
`break_glass_apply` audit entry in the transaction that creates it, then
counts `stackorder_break_glass_applies_total` before it dispatches wave
0; with nothing overridden the command is an ordinary apply and records
none of these. `report.RunComment` renders `runs.break_glass` as the
announcement in the run's comment, so the render retries of the run
deliver it, and `checkWriter.runComment` creates that comment for a
break-glass run even once it is terminal.
`HandleDeploymentProtectionRule` gates a run with `break_glass` set with
`gateInput.recorded`, which skips `gateReviews` and layer 4, so layers 1
and 2 as rechecked there need the break-glass team and the pull
request's state only, and read no reviews.
`stackorder waive <check> [stack…]` (`Service.commandWaive`) records that a
check owner accepts failed verdicts of one named check. It needs a team
that `apply.check_owners[<check>]` of the default-branch configuration
names, `active` membership of it (`inAnyTeam`, as `allowed_teams`), a
reason, an open pull request and a commenter other than its author. It
reads the plan view of the head SHA, takes the `fail` verdicts of the
check on the named stacks, or every stack, and refuses a named stack
without one. `Store.WaiveCheck` inserts one `check_waivers` row (migration
0031) per verdict, keyed like `checks` and deleted with it, holding who,
why, the verdict's summary and its `updated_at` as `verdict_at`; the
insert selects the `checks` row with that `updated_at` and `fail` status
`FOR UPDATE`, so a verdict that changed meanwhile is not waived and a waiver
of a newer verdict is never replaced; when the insert matches nothing and
`GetCheck` finds that verdict waived by another owner meanwhile, the stack
counts as already waived, and as unconfirmed when `GetCheck` fails. `ListChecks`, and with
it `RunDetail` and the plan view, join a waiver only while `verdict_at`
equals the check's `updated_at`, so a verdict reported again, which
`UpsertCheck` stamps with a later `updated_at` (at least a microsecond
after the one it replaces, even within one transaction), is no longer
waived, and a
new plan run starts with none. Each waiver re-renders the policy check run
(`report.PolicyCheck`, neutral for a waived failure), audits `waive_check`
under the qualified stack key in the same transaction and re-renders the
plan run; a stack whose waiver cannot be stored is listed as failed while
the others are kept and rendered, and the renders and the reply
(`report.WaiveReply`) run on a context detached from the command's.
In `on_merge` repositories `stackorder apply` comments are refused; the
merge evaluates layers 1 (with the merger), 3, 4 and 5, applies the merge
commit with the head commit's plans, and releases the locks on completion.
At layer 3 the merge compares the trees of the head and the merge commit
rather than the default branch tip: `compare/{head}...{merge}` and
`compare/{merge}...{head}` share a merge base, so a path differs between the
two trees when it appears on one side only, or on both with different blobs.
This holds for merge, squash and rebase merges alike; a first-parent
comparison would count a rebase merge's own earlier commits as base changes.
For a squash or rebase merge, `compare/{head}...{merge}` also lists the pull
request's own changes, so one that changes 300 files or more refuses every
stack even when the two trees match. The refusal links
`compare/{head}...{merge}`. The differing paths are resolved over the
planned graph and the default-branch graph from before the merge, read
before the merge records the planned graph as the default graph. The first
attempt to handle the merge event captures that graph in
`merge_default_graphs` (migration 0021), keyed by pull request and merge
commit, whether or not the merge commit is still the branch head, and every
attempt gates over the captured graph. Recording the planned graph sets the
row's `recorded` flag in the same transaction, so a merge event the queue
retries after a later failure, such as a rate-limited team check, does not
record it again over a graph a push recorded in between.
Plan checks, the plan roll-up and the sticky comment apply the same layer 3
rule when they render: an overtaken stack is "Stale" with `action_required`,
and so is a roll-up that would otherwise succeed or be neutral.
When `RecordResult` records an `applied` stack and `store.PlansOvertakenBy`
finds planned rows of other pull requests' plan runs that this apply is the
first to overtake, it queues an `overtaken_plans` job, which renders each of
those plan runs again when its pull request is still open at that head and
the run still holds the pull request's current plan of the stack. The
re-plan command of a refusal, a plan check or the sticky comment
(`report.ReplanCommand`) names no stack key the command parser would not
read back as one key; it falls back to a bare `stackorder plan`. A refusal
of a merged pull request, which cannot be planned again, names the
`stackorder apply --local --stack <stack>` manual run from the default
branch instead.

A push to the default branch compares `before...after`, lists the open pull
requests against the default branch and re-renders the plan of each whose
completed head plans cover a stack the push changed, over the plans' graph
and the default-branch graph. A plan whose stacks the
push did not change is compared as `compare/{head}...{after}` too and
re-rendered when that comparison reaches 300 files, since the gate then
refuses every stack. A push that turns `apply.require_current_base` off,
or that changes `stackorder.yaml` while it is off, re-renders every open
pull request's completed plan instead, so an out-of-date check clears. A
failure in any of these steps fails the push event, so the worker retries
it. Rendering a completed
plan of a pull request compares its head with the default branch tip and,
when the tip changed a planned stack and the pull request is still open
at that head, fails the `stackorder/plan` roll-up as out of date and adds the notice to
the sticky comment, also when an unconfirmed stack would leave the roll-up
neutral. When the ref lookup or comparison fails, the roll-up fails as not
compared instead of passing, and the render returns the error, so a
default-branch push that caused it is retried. Rendering an apply in `before_merge` mode rewrites the sticky comment too, so it looks up the
pull request and, while it is open at the planned head, recomputes the
notice of that head's plan. Nothing is stored:
every render recomputes it, so planning the same head again keeps the
notice, and a new head that contains the commits clears it.
Comment commands come from `issue_comment`, a submitted review's body
(`pull_request_review`) and `pull_request_review_comment`; the three
handlers share `runCommand`, which claims each command once under
`<source>:<repo id>:<id>` (`comment`, `review`, `review_comment`), since the
three id spaces are separate, and reacts only to comments, as a review has
no reactions. A review carries its `commit_id` and a diff comment its
`original_commit_id`, as GitHub moves a pending diff comment's `commit_id`
to the head on submission. A reply in a thread carries the thread's
`original_commit_id`, so an apply, break-glass or waiver in one is judged
by the `commit_id` of its own review, read with `ListReviews`.
`commandApply` refuses an apply or break-glass whose commit is not the head
the gate read. They are accepted only from users with push permission, then
rate limited to 10 per PR per minute (counted from audit rows); a command
runs at most once, and one that fails part way is answered with a comment.
A command from a GitHub App (`[bot]`) account is audited as
`command_ignored` (`bot sender`) and counted as refused, with no reaction or
reply so two Apps cannot loop; the App's own comments, whose login
`gh.Client.Login` resolves from `GET /app`, and bot comments that hold no
command are dropped without a trace.

## GitHub client

`internal/gh` talks to the REST API over `net/http`. It retries up to five
attempts with exponential backoff and jitter, honouring `Retry-After` and
`X-RateLimit-Reset`, but only for requests that are safe to repeat: reads and
the `PUT`/`DELETE` endpoints, the `PATCH` of a check run, comment or issue
(idempotent in effect, since the body sets fixed fields on a known object and
the server sends no annotations, which GitHub would append), the `POST` of a
reaction (GitHub answers `200` with the existing reaction), the installation-token
exchange (minting another token is harmless) and the deployment-protection-rule
review (a repeat is refused with `422`, which the caller already treats as
answered). A non-idempotent create — a new check run, comment, issue, or a
workflow dispatch — is retried only while the request provably has not reached
GitHub (a connection error before the request body was written, detected with
`httptrace`) or when GitHub reports it did not act (`429`, or a primary or
secondary rate limit). After any other failure the error is returned, marked
with `ErrUnknownOutcome` so a caller can tell that GitHub may have applied the
create. Only the App-manifest conversion is never retried at all, because a
code converts once.

Callers then retry whole operations, so the change removes the duplicate
object rather than moving it into the worker; where a surplus cannot be
prevented, as with a resent dispatch's workflow run, binding makes it harmless
(see Waves and dispatch). When a check-run create's outcome
is unknown, the renderer looks for a check run carrying the run's `external_id`
and adopts it before giving up. The run comment and sticky comment are found
again by their marker, a drift issue by the number its stack's previous
drift result recorded, while GitHub reports it open, or else by its title,
and a fork notice by its
check-run name before a create; the stale-lock reminder records its dedup
audit row, and a resolved drift issue is closed, before the comment is posted,
so a lost response to either cannot post it twice. The drift issue of a
removed stack is commented on first, as a marked comment kept unique like the
sticky comment, and closed after, so a retry neither loses nor repeats it. A
workflow dispatch left unsent is resent once by Reconcile, and run binding
refuses a surplus workflow run (see Waves and dispatch).

A render whose check-run or comment writes fail leaves GitHub behind the
database, and a finished run gets no later update to correct it.
`runs.render_due_at` records the gap: `UpdateRunStatus` stamps it in the
guarded statement that moves a run to `planned`, `applied`, `failed` or
`unconfirmed` and clears it on any other status, a render of a run in one of
those statuses that meets a GitHub error stamps it again with the current
time, releasing a lock of a pull request stamps its newest plan run in the
same transaction, and a render that succeeds clears it only if it still holds the value
read under the render lock, so a newer mark survives. A render of a marked
run covers every stack, whatever stacks its caller named, so a render of one
stack after a restart or a failed render cannot clear the mark while another
stack's check is behind. Reconcile renders every stack
of up to 20 runs per pass whose mark is over a minute old, oldest first,
leaving out suspended installations. Any failure of such a render, including
one that runs out the pass's time, stamps the mark again with the current time
and a pass that runs out of time stops there, so a run that keeps failing
waits behind runs marked since. The pass sets the
`stackorder_pending_renders` gauge. A completed workflow run that lets
`advance` finish a run renders it at once.

## Waves and dispatch

Waves are the longest-path layering of the affected subgraph over
`depends_on` and `reads_state` edges. The server dispatches
`stackorder-run.yml` once per (wave, environment) with inputs `run_id`,
`mode`, `wave`, `sha` and `stacks` (JSON array of `v1.MatrixEntry` carrying
`plan_run_id` and `artifact` for applies). `matrixEntries` takes `tool` and
`tool_version` from the graph node and configuration, except for an apply
row that records a `tool_version`: `resultPatch` stores the tool and exact
version a plan or drift result reports in `run_stacks.tool` and
`tool_version` whenever it records the result's artifact, or neither unless `plannedTool` finds `terraform` or `tofu`
and an exact release of at most 64 characters, `startApply` copies them to
the apply row, and the entry carries them, so the apply installs the version
that wrote the saved plan even when the configured version floats.
`dispatchGroups` cuts each
(wave, environment) into chunks in key order: at most `v1.MaxMatrixJobs`
(256, GitHub's matrix limit) stacks, at most `apply.max_parallel` for an
apply, and an encoded `stacks` input of at most 60,000 characters, which
keeps the whole dispatch under GitHub's 65,535-character input limit. A
stack a dispatch already carries is never packed again, so dispatching a
wave a second time sends nothing new even if the packing would now cut it
differently. A refused dispatch's error names its stack count and input size, and one past
the input limit is reported as that rather than as a missing workflow. A
pull request whose resolution affects more than `v1.MaxMatrixJobs` stacks
cannot be planned by `stackorder-plan.yml`'s single matrix, so `UploadGraph`
records the graph and the affected stacks on the run and fails it as a
resolve failure that points to a `stackorder plan` comment, which plans
those stacks through chunked dispatches. The stacks a failed plan run at the
head never planned, those of such a refusal or of a chunk GitHub refused
after accepting another, stay outstanding (`planView.unplanned()`) until
another plan run at the head covers them: `planView.status()` is failed, a
bare `stackorder plan` requests them, and the gate refuses a bare or
on-merge apply at layer 3; the CLI
fails `resolve` the same way on a local resolution. Wave n+1 is dispatched
when every stack of wave n is terminal and none failed. Locks are taken on every stack the apply leaves `planned`, later waves
included, before wave 0 is dispatched and released on merge (`before_merge`) or run completion
(`on_merge` and manual runs). A pull request closed without merging stops
each of its unfinished comment-triggered applies (`runs.stopApply`), a
`pending` one past the gate's grace included, unless the apply was created
after the event's `closed_at`, as after a late delivery that follows a
reopen and a new apply; when both fall in the same second, which
`closed_at` cannot split, the server reads the pull request and stops the
apply only while it is still closed. A failure to stop one apply does not
keep the close from stopping the others, and fails the delivery so it is
retried. Under the advisory lock
`dispatch:<run id>`, which `dispatchStacks` also takes before it records a
dispatch, it adds the run warning that marks the run stopped and releases,
through `store.ReleaseUnreachedLocks`, the locks of the run's stacks without
a dispatch that no apply run of the pull request dispatched or ran; a
`noop` row without a dispatch, a stack `markReplans` found unchanged before
any wave, counts as never reached. `send` holds the session-level
advisory lock `send:<dispatch id>` (`store.TryHoldKey`) from before it
reads the marker until it records the dispatch sent, and sends nothing
once the run is stopped or another send holds the lock; it reads the marker
again before the GitHub client retries a refused or unsent request
(`gh.WithRetryCheck`), so a rate-limit wait does not outlast a close. After the close
neither the rest of a wave `dispatchStacks` is sending nor a resend that
read the pull request as open reaches GitHub, while a request already on
its way may, and its stacks count as dispatched unless Reconcile abandons
a row GitHub never accepted, as below.
`advanceApply` then ends the run once no dispatched stack is still running:
`failed` when a stack is `failed`, `blocked`, `unknown` or `unconfirmed`, or
a `planned` stack was never dispatched, `applied` otherwise, so an
undispatched `noop` does not fail it, and
`finishApply` reads the marker from the row its status update returns, so a
close racing the last result still gets the "Apply stopped" comment rather
than the generic one. The comment reads `store.ReachedStacks` over the
run's stacks and the pull request's locks: it tells a stack no apply reached
that the pull request no longer locks, whoever released the lock, from a
reached one whose lock was released some other way, and a
kept lock on a reached stack from one on a stack no apply of the pull
request reached. Reconcile advances every stopped apply run on each pass,
so a run ends even when settling it after an abandon failed. `dispatchWave` reads the pull request before it
dispatches any wave, the first included, since a close handled after the
apply gate read the pull request but before the run existed finds no run
to stop, and Reconcile before it resends a dispatch whose send failed, and
both stop the run the same way when the `closed` webhook was missed. `dispatchWave` moves a run to a later wave only under that lock and while
the run is not stopped, so a close handled after its read leaves the run on
the wave it reached. Reconcile dispatches the due wave of an applying run
whose dispatch job gave up, as when every try failed to read the pull
request, and stops, rather than abandons, a stalled apply whose pull
request was closed without merging. A send GitHub refuses outright does not
fail a stopped run with the dispatch error: `failDispatch` checks the
marker under the same lock and, for a first send, hands the dispatch to
`abandonStopped`, so the run still waits for its dispatched stacks and ends
with the "Apply stopped" comment; a refused resend says nothing of the
first send, which GitHub may have accepted, so the dispatch waits for
Reconcile's lookup by title, which also keeps it, until
`UnboundDispatchTimeout`, while a completed workflow run with its title
could not be attributed. A row of a stopped run without a dispatch counts
as carried by none (`carriedBy`), rather than by every dispatch of its wave
and environment, so a sibling chunk's workflow run never claims or marks a
detached stack. A dispatch of a stopped run that GitHub never accepted,
left by a crash or a failed send, is not resent: Reconcile first looks
for its workflow run by display title, as for any unbound dispatch, and
binds it when GitHub accepted it after all, since the send may have
succeeded before the server recorded it, and keeps it while a workflow run
with its title could not be attributed. When the listing succeeds and shows
no workflow run that may be its own, since a 404 for the workflow's runs
shows nothing and keeps the dispatch, Reconcile, under the same lock and only when `store.TryLockKey`
gets `send:<dispatch id>`, so no send of it is under way, completes it
`cancelled` through `store.AbandonDispatch`, which
detaches its `planned` stacks so they count as never dispatched, and
releases their locks the same way. While the listing fails, such a
dispatch is kept until `UnboundDispatchTimeout` and then timed out like any
unbound one, its stacks `unknown` and still locked, so the run can end.
`store.SetDispatchWorkflowRun` binds no
first workflow run to a completed dispatch, so a send that races the
abandonment starts a workflow run whose claims are refused. A `stackorder plan` comment dispatches
`mode: plan` for the named stacks under environment `default`, leaving
out, with a warning on the new run, the stacks `plansInFlight` finds
`pending` or `planning` in a `pending` or `planning` plan run of the same
pull request and commit, so no second plan job of a stack queues in its
concurrency group and cancels the one pending there; `withoutInFlight`
resolves the remaining stacks again and refuses the request when none is
left or when a pull request plan run of the commit has no graph yet, and
`stillFree` repeats the check under the `planRunKey` advisory lock, which
`recordResolution` also takes, in the transaction that creates the run,
retrying the start when a concurrent request won. Check re-runs and `Rerun` take the same path, and
cross-repository plans, which have no pull request, skip it; the
scheduler dispatches `mode: drift` per stack under `default` with `sha` set
to the default branch head. `RunDriftStack` checks `store.GetLock` when the
job runs and dispatches nothing for a locked stack, and `skipLockedDrift`
checks again right before `dispatchStacks` sends a drift dispatch or
`resend` retries one, marking a locked stack `skipped`, never sending a
stack already `skipped`, and completing a dispatch left with nothing to
send once its run has advanced, so a drift job never replaces an apply
job waiting in the stack's concurrency group. A successful
drift result skips `recordDrift`, leaving the drift row and issue as they
were, while the stack is locked or when `store.AppliedSinceRun` finds an
apply of the stack that finished `applied` after the drift run was created;
the run stack, state object and resource list are recorded as usual.
`repos.archived` (migration 0019) records a repository GitHub has archived:
`recordRepos` sets it from the repository metadata when installation events
and the daily sync record a new repository, and `refreshArchival` reads it
back from `GET /repos/{owner}/{repo}` under the `repo-archival:<id>`
advisory lock on an `archived` or `unarchived` delivery, after a new
repository is recorded and whenever a listing disagrees with a stored
repository's flag, so out-of-order or
concurrent deliveries and a sync's older listing leave the current state. The scheduler,
`ScheduleDrift`, `RunDriftStack` and `RunCrossRepoPlan` skip an archived
repository as they skip a suspended installation's, `HandleCheckRun`,
`HandleIssueComment` and `onMerged` start no run for a delivery that
arrives after the archival (an unlock comment is still handled), while `eventRepo` still lets the completion
webhooks of runs dispatched before it through, `Reconcile` never resends
a dispatch left unsent before the archival: it binds the dispatch by title
to a workflow run GitHub accepted although the call failed, keeps it while
a matching workflow run cannot be looked up (a workflow file GitHub
answers 404 for counts as having no runs), and once it is unbound for
`UnboundDispatchTimeout` and the repository is still archived under the
`repo-archival:<id>` lock completes it with `AbandonUnsentDispatch`, which
binding cannot race, and marks its stacks unknown in the same transaction,
with a warning that names the archival, and `store.Overview`
and `store.RepoSummaries` leave its stacks out of the drifted counts and the
gauge; its runs, drift rows and audit entries are kept.

Dispatches are unique per (run, wave, environment, mode, chunk), where
chunks split one (wave, environment) as `dispatchGroups` describes above; `sent_at`
marks a dispatch GitHub accepted, and Reconcile resends unsent ones after
60 s, unless a workflow run is already bound to one whose `sent_at` failed
to record. An apply run (manual runs excepted) with no dispatch row two minutes
after it was created, still `pending` or `applying` with stacks of its
current wave `planned`, has that wave dispatched by Reconcile while it is
the pull request's newest apply, a comment apply's pull request is still
open at the run's commit and every planned stack keeps the head's plan;
otherwise it is failed, its locks are released (unless an earlier apply of
the pull request changed what is deployed) and the pull request gets a
comment. A plan run the server started for a pull request (trigger
`comment` or `rerequest`) still `pending` or `planning` two minutes after it
was created with no dispatch row left open, as a restart between creating
the run and its dispatch, or between completing a dispatch and settling its
stacks, leaves it, would otherwise hold its stacks in `plansInFlight` for
good; Reconcile marks its unfinished stacks `unknown` and finishes it, with
a warning when it was never dispatched. It reads the dispatch rows and marks
the stacks under the run's `dispatchKey` advisory lock, which
`dispatchStacks` also takes to create dispatch rows and which leaves out a
stack settled meanwhile, so a dispatch created late is never closed under it. Each dispatch
row binds at most one Actions `workflow_run_id`: a
`workflow_run` event's `display_title` binds only when it names a single
dispatch of that (run, wave, mode); otherwise the stacks named by the run's
jobs choose the dispatch, or the environment of a `deployment_protection_rule`
does, and Reconcile never binds by position. The first OIDC call of a job
also binds; a call that names no stack, or a stack no dispatch carries,
where the environment has several dispatches in the wave, binds by the
stacks the workflow run's jobs name. A workflow run whose dispatch is
already bound binds nothing and its jobs are refused. The `gh` client does
not retry the dispatch POST once it may have reached GitHub (see GitHub
client), so a processed 5xx no longer dispatches twice; a dispatch left
unsent by an error is resent by Reconcile, and this binding makes that
duplicate harmless when GitHub had in fact accepted the first.
Cross-repo plan runs use trigger `push` and are deduplicated per upstream
run and repository. They follow only the `applied` stacks whose apply
changed resources or outputs: `has_changes`, or a summary that is missing
or not empty.

## Shared outputs

`runs.Service.StackOutputs(principal, repo, key, run, reader)` serves the
root-module outputs of a stack as `v1.StackOutputs`, behind
`GET /v1/repos/{owner}/{repo}/stacks/{key}/outputs?run=&reader=`. It
refuses everything with `outputs_disabled` (`principal.ErrNotFound`)
unless the service has a `runs.StateReader` (`runs.WithStateReader`),
which the server passes only when `STACKORDER_STATE_BUCKETS` is set. In
order:

1. Binding. The repository, key, run id and reader are valid UTF-8 without
   control characters, else `principal.InvalidError` before anything is
   looked up. A runner token names its run and the reader, a stack of that
   run. The token carries the run's repository: a run of another repository
   id is refused with the message of a run that does not exist and the
   reason is logged, while a token that names the run's repository id under
   another name is refused with both names; the run is not superseded
   (`superseded`), not terminal, and for a `pull_request` token not
   `planned` either (`conflict`); the reader's row in the run has not
   reported (`pending`, `planning` or `unknown` in a plan or drift run;
   `pending`, `planned`, `applying` or `unknown` in an apply run) and, for
   a `workflow_dispatch` token, was dispatched; then the job binds to that
   row as for its results (`authorizeJob`), except that a read binds a
   workflow run to the reader's dispatch on first contact only when the
   workflow run's jobs name a stack of that dispatch. An API key is an
   admin: a run id and a reader, when given, are only checked for form.
   Other principals are refused.
2. Producer. The repository, matched without case, exists, is not
   suspended and, for a runner token, belongs to the reader's
   installation; the key is local and has a stack row.
3. Default branch and policy. Everything here is read through the
   Contents API with the producer's installation at `repos.config_sha`
   (cached 24 h per repository, commit and directory), or at the default
   branch, cached 60 s, when no commit is recorded. The producer must be a
   stack the default branch still has at that commit: `repos.config`
   discovers the key's directory (`stacks.discover`, `include`, `exclude`
   and `modules.paths`, as the scanner applies them), the directory
   exists (its `.stackorder.yaml` shows it, else a listing of the
   directory itself, `gh.Client.ListDir`), and the key's instance is one
   `config.InstanceNames` gives for that `.stackorder.yaml` and, when the
   stack declares no instances, for the `stacks.instances.from_var_files`
   matches `config.MatchVarFilesFS` finds in the directory's listings at
   that commit, each listing cached like the stack file. A merged pull
   request's graph (`repos.default_graph_id`), which lags the default
   branch and which pull requests upload, plays no part. A listing GitHub
   fails is an error, never a refusal.
   `outputs.readers` and `outputs.sensitive` then resolve through
   `config.Resolve` from `repos.config` and that `.stackorder.yaml`.
   Directory and instance come from the key, never from `stacks.path`,
   `stacks.config`, a graph or `GraphUploadRequest.config`, which pull
   requests write. A configuration that does not parse or render shares
   nothing. `config.ReaderAllowed` must accept the reader; API keys skip
   it.
4. Location. The stack's `stacks.state_object`, else
   `state_location_unknown` (`principal.ErrConflict`), whose message says
   whether no job reported an object or the last report was cleared as not
   granted (`stacks.state_object_at` set); `stacks.backend` is never read.

   A runner token of a pull request's run (`runs.pr_number` set) reading
   a stack of its own repository gets `producer_unapplied`
   (`principal.ErrConflict`) in place of two refusals, with a message that
   names the remedy for `apply.mode` (`unappliedProducer`): the `not_found`
   of step 3 when the run's graph has the producer's stack row, the
   repository's `default_graph_id` graph is set and does not, and the
   stack is not removed (with no default graph recorded, a deleted
   producer cannot be told from an added one, so `not_found` stays); and the `state_location_unknown` of no report at all
   (`stacks.state_object_at` null) when the run has a row of the producer
   that is not `applied` or `noop` and no run has applied it
   (`LatestApplies`), since an apply on a CLI or backend that reports no
   state object leaves the location unknown however often it reruns.
   Every such message adds that a drift check locates a producer whose
   apply is recorded `noop`, and one whose row in the run holds a reported
   plan that `noopCandidate` would record `noop` under
   `apply.skip_empty_plans` names only the drift check, since no apply job
   would run; without `drift.schedule` no drift check runs, so the message
   says to set it. It reveals nothing outside the pull request's own commit, so
   other callers keep their codes. A store error in these lookups is
   logged and keeps the refusal they would have replaced, audit included.
5. Read. `StateReader.Read` for the producer's repository, which refuses a
   location no grant of that repository, or of `*`, covers with
   `stateread.ErrNotAllowed` before any request to S3; that is
   `state_bucket_not_allowed` (`principal.ErrForbidden`), audited as a
   refusal and logged at warn level with the repository, stack, bucket and
   key. Its other sentinels map to `state_access_denied`
   (`principal.ErrForbidden`), `state_not_found` (`principal.ErrNotFound`),
   and `state_encrypted`, `state_unsupported`, `state_too_large` and
   `state_unreadable` (`principal.ErrUnprocessable`); any other error is
   `principal.ErrUnavailable`, with a generic message, and is logged.
6. Response. Sensitive outputs are left out and named, sorted, in
   `withheld` unless `outputs.sensitive` is `share`; `outputs` is never nil.

Refusals carry their code in a `principal.CodedError`, whose `Kind` is the
sentinel the API maps to a status. A reader of the producer's repository that
the policy does not list gets `outputs_not_shared` (`principal.ErrForbidden`),
naming the files to edit, as does any reader of that repository when the
policy does not resolve; a producer the default branch no longer has is
`not_found` for every caller, inside the repository too, and across
repositories every refusal of steps 2 and 3 is `not_found` with one message
for every cause. Reads are audited as `outputs_read` with the number of
outputs served, sensitive outputs served and outputs withheld, and refusals
of steps 1 to 4, and of step 5 for a location no grant covers, as
`outputs_refused` with the code as `reason`; `details.repo` is the producer
when the caller may see it, else the caller's repository, so the producer's
organisation sees reads of its stacks. Names the caller sent (repository,
stack, reader, run id) have control characters and invalid UTF-8 replaced
by U+FFFD and are then cut to 256 bytes in the audit row and its target.
Outputs are served only once their `outputs_read` row is written: a failed
write is logged at error level and the read answers
`principal.ErrUnavailable`; a refusal whose row cannot be written is
logged the same way and still refused. Nothing read from a state object is
stored, cached or logged.

## OIDC binding

GitHub's `sha` claim is the commit that triggered the workflow: the merge
commit of `refs/pull/<n>/merge` for `pull_request` events and the default
branch head for `workflow_dispatch`. It is therefore never compared with a
run's SHA. The server verifies the runner token signature against the GitHub
JWKS (cached 1 h, refreshed on unknown `kid`), then checks: `aud` equals
`STACKORDER_OIDC_AUDIENCE`; `iss` is `https://token.actions.githubusercontent.com`
(or `GITHUB_OIDC_ISSUER`); `repository_id` is a repository of a known
installation; when `repository` names it otherwise, `runs.FollowRepoName`
reads its name back from GitHub by id and records it, and the token is
refused with `403` while `repository` still differs from the stored name;
`iat` is within 10 minutes; `jti` has not been seen;
`job_workflow_ref` matches `STACKORDER_REQUIRED_WORKFLOW_REF` when set. Then
per run kind:

- Plan runs: `event_name` is `pull_request`, `ref` is
  `refs/pull/<run.pr_number>/merge`, and the PR's current head SHA fetched
  from GitHub equals the run's SHA (the CLI registers plan runs with the
  head SHA from the event payload). `pull_request` tokens reach only plan
  runs registered by a pull-request resolve job; every server-dispatched
  run, plan runs included, needs the `workflow_dispatch` binding. Results
  for a terminal run are refused, except from the stacks a cancelled apply
  left to finish, which also still read shared outputs, and for a `pull_request` token a plan run
  that is `planned` is final too: its results, check verdicts and
  `GET /v1/runs/{id}` answer 409 `conflict` (`superseded` for a superseded
  run), except a repeat of the recorded result or verdict, which gets the
  stored row. Superseding compares against the PR head
  fetched from GitHub, never against an event's SHA, and default-branch
  pushes load `stackorder.yaml` at the branch head.
- Default-branch graph records: `event_name` is `push`, `ref` is
  `refs/heads/<default branch>`, and the request graph's SHA is the token's
  `sha`. The server then reads the branch head from GitHub and records the
  graph only when the head still equals that SHA, so a PR token (`ref`
  `refs/pull/<n>/merge`), a fork (which cannot mint a token for the base
  repository), or a push whose commit is no longer the head records nothing.
- Dispatched runs: `event_name` is `workflow_dispatch`, `ref` is
  `refs/heads/<default branch>`, `run_id` is the workflow run of the
  dispatch that carries the stack (binding it on first contact; in an
  apply, a stack no dispatch carries takes a dispatch of its wave and a
  `skipped` stack takes none, so a job never acts for a stack of another
  wave or one the apply skips), `run_attempt` is recorded, and for `apply`
  the `environment` claim equals the stack's environment; for `plan` and
  `drift` dispatches it equals `default`.
- Stack outputs reads bind the token to the reader's row of the named run
  the same way (see Shared outputs). A `pull_request` token reaches any
  unreported stack of its pull request's unfinished plan run, so the
  reader is proven only to be a stack of that run; a `workflow_dispatch`
  token reaches only a dispatched, unreported stack of the dispatch its
  workflow run is bound to, which is exact when `apply.max_parallel` is 1.
  A read never makes that binding on the reader's word alone: a workflow
  run no dispatch holds yet is bound by a read only when its jobs name a
  stack of the reader's dispatch, so a job whose `workflow_run` webhook was
  lost or late cannot read as a stack of another chunk and take that
  chunk's dispatch. A noop or blocked stack of the same wave and
  environment, which the binding alone accepts for any chunk, is refused
  by its status, and an undispatched one because no dispatch carries it.

`actor` is recorded as `requested_by`. `pull_request_target` plans are not
supported; fork pull requests get a neutral check from the server.

## Metrics

All names carry the `stackorder_` prefix: `runs_total{repo,status,trigger,mode}`
(each status a run enters, so a transition count, not a run count),
`runs_created_total{repo,trigger,mode}` (one per run row created),
`stack_finished_total{repo,mode,status}`, `stack_duration_seconds{repo,mode}`,
`dispatches_total{repo,mode,result}`, `drifted_stacks{repo}`,
`drift_checks_skipped_total{reason}` (`locked` or `applied`), `locks_held`,
`runs_open{mode,status}`, `run_oldest_open_seconds{mode,status}`,
`stacks_in_flight{mode,status}`, `stack_oldest_in_flight_seconds{mode,status}`,
`dispatches_open{mode}`, `dispatch_oldest_open_seconds{mode}`,
`lock_oldest_held_seconds` (the unfinished work, set for every mode and status
on each read so finished work drops to `0`; `locks_held` is set by the tick
and after each lock change from a count begun after `Registry.LockMark`, and
a count begun before one already set is discarded),
`commands_total{verb,accepted}`, `webhook_received_total{event}`,
`webhook_duplicates_total`, `webhook_lag_seconds` (received to a worker
starting on the event), `events_processed_total{kind,result}`,
`events_dead_total{kind}`, `jobs_processed_total{kind,result}`,
`queue_depth{queue}` (refreshed once a minute),
`artifact_operations_total{operation,result}` (reads and writes against the
artifact bucket), `github_requests_total{route,status}`,
`github_request_duration_seconds{route}` (routes as `METHOD /template`),
`github_rate_limit_remaining{installation}` (the installation id, or `app`
for the App JWT), `scheduler_leader`,
`http_requests_total{route,method,status}`, `http_request_duration_seconds`,
`build_info{version,commit}`. Label values outside a known set are counted
as `other`, except `installation`, which is recorded verbatim and so is
unbounded. `repo` is the full name of the stored repository row the run
belongs to, never a value from a webhook or a runner, so it is bounded by the
repositories the server stores; `drifted_stacks` is set per repository from
`Store.RepoSummaries`, and a repository a later read no longer lists is
deleted from it and from the run, stack and dispatch vectors; a rename reads
it again, and a read that began before one already set is discarded, so an
overlapping older read cannot restore the old name. `STACKORDER_METRICS_REPO_LABEL=false` records `repo`
as the empty string. Counters with a closed label set are exported at `0` from
start-up so `increase()` sees the first failure after the first scrape:
`metrics.New` creates the command series, the server's start-up has
`Registry.InitRepos` create the dispatch, stack-finished, run-created and
failed-run series of every stored repository (a repository added later gets
them when it is first recorded, and without the label `metrics.New` creates
them once with an empty `repo`), `worker.Pool` creates the processing series of each event and job kind
it registers a handler for, and the server creates the artifact series only
when a bucket is set.

## Server configuration

| Variable | Purpose |
| --- | --- |
| `STACKORDER_BASE_URL` | Public URL, used for OAuth callbacks, OIDC audience default and links |
| `STACKORDER_LISTEN` | Listen address, default `:8080` |
| `DATABASE_URL` | Postgres DSN; `sslmode=require` is accepted |
| `GITHUB_APP_ID`, `GITHUB_APP_PRIVATE_KEY`, `GITHUB_WEBHOOK_SECRET` | App identity; all three absent puts the server in setup mode |
| `GITHUB_OAUTH_CLIENT_ID`, `GITHUB_OAUTH_CLIENT_SECRET` | Human sign-in |
| `GITHUB_API_URL`, `GITHUB_WEB_URL` | Default `https://api.github.com` and `https://github.com`; GHES sets its own |
| `GITHUB_ENTERPRISE` | `true` or `false` forces whether the server is treated as talking to GitHub Enterprise Server; unset infers it from `GITHUB_WEB_URL`, every root other than `https://github.com` counting as Enterprise Server. It decides what `internal/gh.IsEnterprise` returns, which drives the App manifest the setup flow offers |
| `GITHUB_OIDC_ISSUER`, `GITHUB_OIDC_JWKS_URL` | Overrides for GHES and tests |
| `STACKORDER_OIDC_AUDIENCE` | Default `STACKORDER_BASE_URL` |
| `STACKORDER_REQUIRED_WORKFLOW_REF` | Optional glob pinning `job_workflow_ref`, validated at start-up |
| `STACKORDER_ARTIFACT_BUCKET`, `STACKORDER_ARTIFACT_PREFIX` | Optional S3 bucket (and key prefix) for full plan text |
| `STACKORDER_STATE_BUCKETS` | Comma-separated `owner/repo=bucket` or `owner/repo=bucket/prefix` entries, `*` in place of `owner/repo` for every repository: the state objects the server may read to serve the stack outputs of each repository; unset turns shared outputs off |
| `STACKORDER_STATE_ROLE_ARN` | Optional IAM role the server assumes to read those state objects; requires `STACKORDER_STATE_BUCKETS` |
| `STACKORDER_STATE_EXTERNAL_ID` | Optional `sts:ExternalId` sent when assuming `STACKORDER_STATE_ROLE_ARN`; requires it |
| `STACKORDER_SESSION_KEY` | 32 byte hex key for cookie signing; generated and logged as a warning when absent |
| `STACKORDER_SESSION_TTL` | Session cookie and server-side lifetime, default `168h`, between `5m` and `8760h` |
| `STACKORDER_METRICS_TOKEN` | When set, `/metrics` requires this bearer token |
| `STACKORDER_METRICS_REPO_LABEL` | Default `true`; `false` records the `repo` label of the run, stack, dispatch and drift metrics as the empty string |
| `STACKORDER_HSTS_MAX_AGE`, `STACKORDER_HSTS_INCLUDE_SUBDOMAINS`, `STACKORDER_HSTS_PRELOAD` | Optional `Strict-Transport-Security`; max-age unset sends no header, sent only when the base URL is https, and set with an http base URL is an error; preload needs includeSubDomains and a max-age of at least `8760h` |
| `STACKORDER_ALLOW_RESETUP` | `true` lets a server with App credentials create another App through `/setup?force=1`; default `false`, and then `/setup?force=1` and `/setup/callback` answer 404 outside setup mode |
| `STACKORDER_SETUP_TOKEN` | One-time bootstrap token `/setup` requires, at least 32 URL-safe characters; when unset and `/setup` can create an App, 32 random bytes, base64url encoded, generated at start |
| `STACKORDER_PLAN_TEXT_RETENTION`, `STACKORDER_EVENT_RETENTION`, `STACKORDER_DRIFT_RETENTION` | Durations, defaults `720h`, `168h`, `2160h` |
| `STACKORDER_SCHEDULER_CATCH_UP` | How far a new scheduler leader looks back for missed schedules, default `1h`, at most `168h`; only the latest fire of each schedule in the window is enqueued |
| `STACKORDER_WORKERS` | Worker goroutines, default 4; the pgx pool gets this many connections plus 8 unless `DATABASE_URL` sets `pool_max_conns` |
| `STACKORDER_LOG_LEVEL`, `STACKORDER_LOG_FORMAT` | `info` / `json` by default |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | Enables tracing; spans carry `stackorder.run_id` |

The server refuses to start without `DATABASE_URL` and `STACKORDER_BASE_URL`;
retentions must be positive durations, as must `STACKORDER_SCHEDULER_CATCH_UP`,
which is also at most `168h`; `STACKORDER_SESSION_TTL` must be a duration between
`5m` and `8760h`; `STACKORDER_HSTS_MAX_AGE` set with an `http` base URL, or the
HSTS sub-settings set without it, are errors; `STACKORDER_ARTIFACT_PREFIX`
without a bucket, or longer than 255 bytes without its slashes, is an error; a partial set of the three `GITHUB_APP_*` variables
is an error. Without all three it starts in setup mode, runs migrations, and serves
only `/setup*`, `/healthz` and `/readyz`. Whenever `/setup` can create an
App, in setup mode or with `STACKORDER_ALLOW_RESETUP`, the server logs
`setup_url` at warn level once at start-up: the setup URL with the
generated token, or with a `<STACKORDER_SETUP_TOKEN>` placeholder when the
operator passed the token. The default OIDC audience is the
base URL with trailing slashes removed, and the `/setup` page tells operators
to use that exact value as the Actions `server-url`. A generated session key
is warned about, never logged. With an artifact bucket or state buckets,
`AWS_ENDPOINT_URL_S3` switches the artifact store and the state reader to
path-style addressing at that endpoint (LocalStack); the state reader's STS
requests for `STACKORDER_STATE_ROLE_ARN` keep the SDK's own endpoint
resolution (`AWS_ENDPOINT_URL_STS`), so an S3 endpoint does not redirect the
role assumption. Artifact URLs are `s3://bucket/key`. Each entry of
`STACKORDER_STATE_BUCKETS` is a `stateread.Grant`: a repository, `owner/repo`
compared without case or `*` alone for every repository, then `=` and a
valid S3 bucket name, optionally followed by `/` and a key prefix without a
`.` or `..` segment; a bare `bucket[/prefix]` entry is an error that shows
the accepted forms. A prefix covers a key that equals it or continues it
past a `/` boundary, so `stacks/prod` does not cover `stacks/production/x`.
`STACKORDER_STATE_ROLE_ARN` must be the ARN of one IAM role, and setting it
without `STACKORDER_STATE_BUCKETS` is an error. `STACKORDER_STATE_EXTERNAL_ID`
must be 2 to 1224 of the characters AWS allows in an STS external ID and is
sent as the `ExternalId` of the role assumption; setting it without
`STACKORDER_STATE_ROLE_ARN` is an error, and the server never logs its value.
With state buckets the
server builds a `stateread.Reader` for the listed grants, assuming
`STACKORDER_STATE_ROLE_ARN` when set, with `STACKORDER_STATE_EXTERNAL_ID` as
its external ID, passes it to the run service and logs
once at start-up, at info level, that shared outputs are on, with the
number of grants, the entries as `repository=bucket/prefix` and the role,
then, at warn level, each pair of grants of different repositories that
`stateread.Grant.Overlaps` finds, since the stacks of either repository
can then be pointed at the objects both cover.
`stackorder-server healthcheck` GETs `/healthz` on the
listen port (an unspecified host maps to `127.0.0.1`) and exits 0 on 200,
for container health checks in images without a shell; the Dockerfile
declares it as `HEALTHCHECK`. `stackorder-server migrate` applies the
embedded migrations to `DATABASE_URL` and exits, under the migration lock,
needing neither `STACKORDER_BASE_URL` nor the GitHub App settings; `--to N`
stops at a version, `--status` reports the applied and target version and
exits 0 up to date, 2 pending, 1 dirty or ahead of the embedded latest, and
`--down --to N` reverts the schema to version N for an operator rolling back
to an older release, printing the plan and the data each step drops unless
`--yes` is given. `--force N` records version N and clears the dirty flag on a
dirty database, for recovering a migration that failed. At start-up, and daily
at 04:00 UTC, the server
syncs installations and their repositories from the App API (adding and
refreshing, reading `stackorder.yaml` only for repositories not seen before)
so installations made in setup mode or lost webhooks are learned; when the
installation listing and the repository listing of every unsuspended
installation succeed, it also forgets a stored installation the App no
longer lists, but only after `GET /app/installations/{id}` confirms it with
a `404` (a `200` or any other answer keeps it), and stored repositories of
an unsuspended installation that no listing names. Omission is measured
against the installations and repositories stored before the sync, so
repositories the same sync newly discovers do not dilute it. A listing that
omits a majority of the stored installations is treated as degraded and keeps
every one of them, though their repositories are still reconciled from each
listed installation's own listing; a listing that omits a majority of a
listed installation's repositories keeps that installation's repositories, and
because a repository has no per-repository confirmation, a listing that omits
all of them keeps them as well, so an empty or short `200` cannot delete a
single-repository installation's only repository. When any listing fails it
forgets nothing; `InstallationRepos`
fails a repository listing whose pages hold fewer repositories than the
`total_count` GitHub reports. Traces
carry `stackorder.run_id`, `stackorder.event`, `stackorder.delivery`,
`stackorder.job` and `stackorder.job_id`; `/healthz`, `/readyz` and
`/metrics` are not traced. A queued row keeps the W3C trace context of the
request or job that enqueued it in its `trace_context` jsonb column
(migration 0015, nil when tracing is off); the webhook handler and
`worker.Pool.Enqueue` capture it through `Server.injectTrace`, and
`Server.extractTrace` makes each worker span a child of that remote parent,
so a delivery or job and its handler share one trace id, a retry is a new
child, and rows from before the upgrade stay root spans. `server.NewLogger`
wraps the slog handler so records logged with a span in context also carry
`trace_id` and `span_id`. The pgx pool has `STACKORDER_WORKERS` + 8
connections (`server.PoolConnsBeyondWorkers`) unless the DSN's
`pool_max_conns` sizes it; the scheduler's leader lock takes one further
connection outside the pool (`store.TryAdvisoryLock` opens its own
`pgx.Conn`), and so does each send of a comment-triggered apply's dispatch
for `send:<dispatch id>` (`store.TryHoldKey`), at most one per worker, so a
running instance opens at most `pool_max_conns` + 1 + `STACKORDER_WORKERS`. The
leader holds its connection; a non-leader opens and closes one every tick
(30 s) to test the lock. The start-up migration lock (`store.MigrateWithProgress`) takes a
dedicated connection the same way, before the scheduler and the workers run,
so it never overlaps with the others.

## Store notes

`/migrations` is a Go package exposing `migrations.FS`;
`store.LatestMigration` reports the highest embedded version without a
database. `store.Migrate` takes `store.MigrationLockKey`; `store.MigrateUp`
takes the same lock, reads the applied version under it and migrates up to a
given version, reporting whether it applied anything and refusing a dirty
schema with a `store.SchemaDirtyError`, or one already above the target with a
`store.SchemaAheadError`, instead of reverting anything; `store.Migrate` (the
start-up path) refuses a dirty schema the same way. `store.ForceVersion`
reads the dirty flag and records a version, clearing the flag, in one locked
operation without running a migration (version 0 means no migration applied),
returning the version the schema was dirty at, for recovering a dirty schema
after the operator has brought it to a known version; it refuses a schema that
is not dirty with a `store.SchemaNotDirtyError` so a delayed or concurrent
recovery cannot rewind an already-clean database. A migration file runs as one
implicit transaction under the `pgx/v5` driver, so a failed migration rolls
back and leaves only the dirty flag at the previous version.
`store.SchemaVersion` reports the applied
version and whether it is dirty, reading `schema_migrations` under the lock
without creating it. `store.MigrateDownTo` takes the same lock and reverts to
a given version (version 0, like `store.MigrateDown`, reverts everything),
refusing a dirty schema and refusing to migrate up with a
`store.SchemaBehindError`; `store.Migrations` lists every embedded migration's
version and name. The `stackorder-server migrate` subcommand applies
them up to the latest or a `--to` version, reverts with `--down --to N`,
reports `--status`, or recovers a dirty database with `--force`, needing only
`DATABASE_URL`. The scheduler takes `store.SchedulerLockKey`
through `store.TryAdvisoryLock`, which returns `(*AdvisoryLock, acquired,
err)` with `Held(ctx)` and `Release()`. Dispatches are unique per (run, wave,
environment, mode) and a workflow run id belongs to at most one dispatch.
Sessions store `sha256(token)`; API keys are `sk_` plus 43 base64url
characters with the sha256 stored and a 10 character display prefix. Edges
store `from_key` and `to_key` text so they can point at external stacks;
backends are a `backend` jsonb column. Job `dedupe_key` stays taken until the
job is pruned, so recurring jobs put a time slot in the key.
`store.ReleaseLockOfPR` checks the holder and deletes in one statement.
Queue: worker ids are `host:pid:n`; a failed row retries after 1 m, 5 m,
30 m and 2 h and becomes a dead letter after 5 attempts; shutdown hands
unstarted claims back through `store.ReleaseClaims` and cancels handlers
after a 30 s drain; the stale claim age (10 m) exceeds the handler timeout
(5 m); every pool's maintenance tick, once a minute, feeds the queue gauges
from `store.QueueDepth` and the unfinished-work gauges and `locks_held` from
`store.Backlog`, one query aged on the database clock that reads the partial
indexes `runs_open_idx` and `run_stacks_in_flight_idx`. Scheduler: cron runs in UTC
unless the expression carries a `CRON_TZ=` prefix; a new leader catches up
over `STACKORDER_SCHEDULER_CATCH_UP` (`1h` by default, at most `168h`),
keeping the latest fire per window; dedupe keys are
`reconcile:<minute>`, `prune:<hour>`, `stale_locks:<day>`,
`schedule_drift:<repo>:<fire unix>`, `drift:<stack>:<hour>`,
`dispatch_wave:<run>:<wave>`, `overtaken:<run>:<stack>`,
`drift-removed:<stack>:<commit>:<removed at unix µs>`,
`drift-removed:<stack>:drift:<drift row>`,
`sync_installations:<fire unix>` and
`sync_installations:start:<minute unix>`. `store.UpsertRepo` takes a
transaction-level advisory lock on the lowercased full name so two workers
recording the same new repository do not race the unique index.
`store.SetDefaultGraph` records `repos.default_graph_id` (the runs service
calls it when a PR merges) and `store.GetDefaultGraph` reads it back;
in the same transaction `SetDefaultGraph` takes the repository row with
`SELECT ... FOR UPDATE` before reading the previous default graph, so two
merges to one repository reconcile against each other's committed result
rather than a shared stale predecessor, and reconciles `stacks.removed_at`
to the change, stamping removed a stack the previous default graph listed
and the new one does not, and clearing `removed_at` on a stack the new one
lists, so the stack lists and `/v1/overview`, which filter on
`removed_at IS NULL`, follow the default branch; a stack never on the
default branch, such as one an open pull request proposes, is left alone.
It returns the ids of the stacks it newly stamped removed, with their
removal time, and of those it restored. A stack it stamps removed while its
`stack_resources.total` is above zero gets `removed_with_resources = true`,
and a restored stack loses it; `store.AcknowledgeRemoval` resets it for
`POST /v1/stacks/{id}/acknowledge-removal` (`runs.AcknowledgeRemoval`, audited
as `acknowledge_removal`), and `store.ListRemovedWithResources` serves the
`removed_with_resources=true` stack lists. Once the transaction commits, the runs service refreshes the
drifted-stacks gauge and `stackorder_stacks_removed_with_resources` if either list is non-empty, and enqueues one
`close_drift_issue` job per newly removed stack; the job reads the
newest drift row that names an issue (`store.LatestDriftIssue`) and, while
the stack is still removed by the removal the job carries (its
`removed_at`), that row found drift and GitHub reports the
issue open with the drift label and title, comments and closes it whatever `drift.open_issue` now says.
While the stack is still removed, it then closes every other open issue that carries the stack's
drift label and title, even when that row found no drift, and logs a GitHub refusal per issue
while any other failure is retried. Right before each close it reads the issue and the stack
again, and stops once the stack is no longer removed by that removal.
The removal time in the job's dedupe key tells apart two removals by
the same commit, such as a force push back to it after the stack
returned. A drift result for a stack already removed is recorded but
never opens, updates or closes an issue. After syncing an issue, a drift
result reads the stack again and, if a removal committed meanwhile,
enqueues its own `close_drift_issue` job, since the removal's job may
have run before the issue was recorded.
Saving a non-default graph (`store.SaveGraph`, from any plan run) never
clears `removed_at`, so a stack deleted from the default branch stays
removed even while an open pull request's plan still lists it; this holds
only once every replica runs v0.6.0 or later, since a v0.5.0 replica's
`upsertStacks` still clears `removed_at` on every save and can revive an
already-removed stack during a rolling upgrade.
Migration `0010_reconcile_removed_stacks` repairs existing rows once,
marking removed a stack absent from its repository's current default graph
unless a graph newer than that default still lists it. `repos.default_graph_id`'s
foreign key to `graphs` is `DEFERRABLE INITIALLY DEFERRED` so the
`repos`/`graphs` cycle survives a data-only dump restored in one transaction.
`ModuleConsumers` and `StackModules` read each repository's
default-branch graph, falling back to its latest graph. `stacks.state_object`
(`v1.StateObject` as jsonb, with `state_object_run_id` and `state_object_at`)
is where an apply or drift job of the newest run that reported one found the
stack's state; only `store.SetStackStateObject` writes it, and
`store.ClearStackStateObject` clears it for a report the run service may not
record, both for apply and drift runs of the stack's repository, ignoring a
late report from an older run. Saving a graph, which rewrites the PR-writable
`stacks.backend` and `stacks.config`, leaves it alone. `stack_resources`
holds one row per stack with its latest resource list as jsonb; `run_id` is
`ON DELETE SET NULL`, so the list outlives its run. Only
`store.SetStackResources` writes it, for apply and drift runs of the stack's
repository (`ErrInvalid` otherwise, `ErrNotFound` for an unknown stack or
run), under the `observed_at` rule of the runner endpoints: the caller
passes a `store.ResourceObservation`, `ObservedNow`, `ObservedAtStackFinish`
or `ObservedAtRunCreation` (`ErrInvalid` for any other), and the store
computes the time in the same statement, on the database clock, always
using `created_at` for a drift run. `digest` is the
SHA-256 of the canonical JSON of `total`, `truncated` and the sorted items;
on an unchanged digest the old `resources` datum and `changed_at` are kept
and the other columns updated. `store.StackResourceChanges` derives each
item's last change in one query, storing nothing: `DISTINCT ON (address)`
over the stack's `run_stacks` rows with `mode = 'apply' AND status =
'applied'` (partial index `run_stacks_applied_idx`), expanding the
summary's `added`, `changed`, `replaced` and `destroyed`, newest run first
(`runs.created_at DESC, runs.id DESC`), with create, update and replace
before destroy within a run; an address whose winner is a destroy gets no
entry. This relies on summaries never being pruned: the prune job clears
plan text and keeps them.

With an artifact bucket, clearing a stack's `plan_text` also clears its
`plan_url` and queues the stack's `plan.txt` and `plan.json` objects in the
`object_deletions` table in the same statement; a row an older server left
with a `plan_url` after clearing only its plan text is reclaimed the same
way, so an upgrade or a mixed-version prune strands nothing. Deleting a
repository or an installation deletes its stack rows explicitly and queues
the objects from the deleted rows, so a `plan_url` a concurrent result
records up to the moment of deletion is captured rather than escaping
through the cascade; `object_deletions` has no foreign key to the run, so it
outlives it. The prune job then sweeps the queue, deleting each object
through `artifacts.S3Store.Delete` and clearing the row; a delete that
fails, such as when the role lacks `s3:DeleteObject`, is logged and left for
the next sweep rather than failing the prune, and the sweep attempts each
object once per pass, so a failure left at the head of the queue is not
re-attempted until the next sweep. `store.CountObjectDeletions` feeds the
`pending_object_deletions` gauge. Two instances sweeping at once only repeat
a harmless delete, since the object delete is idempotent and the row is
cleared after it.

## CLI environment

| Variable | Purpose |
| --- | --- |
| `STACKORDER_SERVER_URL` | Server base URL; unset means local mode. The CLI sets it for the tool and the hooks to the `--server` value, empty in local mode |
| `STACKORDER_API_KEY` | Automation key for local `apply`, `unlock` and result posting outside Actions |
| `STACKORDER_OIDC_AUDIENCE` | Audience requested for the runner token; a set value is used as given (surrounding whitespace trimmed, any trailing slash kept), else the server URL with any trailing slash removed |
| `STACKORDER_RUN_ID` | Run id from the resolve step or the dispatch input. The CLI sets it for the tool and the hooks to the run id it uses, empty when there is none |
| `STACKORDER_REPOSITORY` | Not read. The CLI sets it for the tool and the hooks to `owner/repo`, from `GITHUB_REPOSITORY`, the event payload or the `origin` remote; empty when none tells it |
| `STACKORDER_TOOL`, `STACKORDER_TOOL_VERSION` | Override the configured tool |
| `STACKORDER_TERRAFORM_BIN`, `STACKORDER_TOFU_BIN` | Binary name on `PATH` or path, overriding detection |
| `STACKORDER_BACKEND_CONFIG` | Extra `-backend-config` values, comma separated, for `init`, after the stack's `backend_config` |
| `STACKORDER_PLAN_DIR` | Where plan files are written, default `.stackorder/plans` |
| `STACKORDER_LOG_FORMAT` | `json` switches the CLI's text logs to JSON |
| `STACKORDER_GITHUB_TOKEN` | Token for the fallback checks, set by the actions from `github-token`; removed from the environment of the tool and the hooks |
| `GITHUB_*`, `ACTIONS_ID_TOKEN_REQUEST_URL`, `ACTIONS_ID_TOKEN_REQUEST_TOKEN`, `GITHUB_OUTPUT`, `GITHUB_STEP_SUMMARY`, `GITHUB_TOKEN` | Provided by the runner; `GITHUB_TOKEN` is the fallback checks' token when `STACKORDER_GITHUB_TOKEN` is unset or empty, and reaches the tool and the hooks unchanged |

Exit codes: 0 success, 1 error, 2 plan has changes (`affected`, `drift`),
3 refused by the server (gate, lock, unconfirmed, fail closed).

## CLI commands

Global flags: `--server` (`STACKORDER_SERVER_URL`), `--repo-root` (default
`GITHUB_WORKSPACE` or the git top level), `--verbose`, `--format`
(`text`, `json`, `dot` where it applies). In Actions the CLI reads the
repository, SHA, event, PR number, run id and attempt from the `GITHUB_*`
variables and the event payload; for `pull_request` events the run SHA is
the PR head SHA from the payload, not `GITHUB_SHA`. Outputs go to
`GITHUB_OUTPUT` and a Markdown summary to `GITHUB_STEP_SUMMARY`.

| Command | Flags | Outputs |
| --- | --- | --- |
| `resolve` | `--base <ref>` (default: PR base SHA, then the push's `before`, then the merge base with `origin/<default branch>`), `--stacks a,b` | `run-id`, `matrix`, `waves`, `affected` (JSON array of keys), `count`, `unconfirmed` |
| `plan --stack <key>` | `--run-id`, `--out <file>` | `has-changes`, `plan-file` (absolute), `artifact`, `summary`, `unconfirmed` |
| `apply --stack <key> --run-id <id>` | `--plan-file`, `--local` | `summary` |
| `drift --stack <key>` | `--run-id` | `drifted`, `summary` |
| `check --stack <key> --run-id <id> --name <n> --status pass\|fail\|warn` | `--summary`, `--details-url`, `--details-file` | |
| `graph` | `--format` | |
| `affected --base <ref>` | `--format` | |
| `validate` | `--strict`, `--format` | |
| `unlock <key>…` | `--reason`, `--force-state` | |
| `version` | | |

`apply` compares the run's SHA with the dispatch `sha` input (falling back
to `GITHUB_SHA`) and with the checkout's HEAD, never with `GITHUB_SHA` alone,
and refuses unless the stack row's `lock` (`store.RunDetail` fills it with
the stack's current lock) names the run. Before it restores or reads a saved
plan file, which it does when `apply.from_plan` is true or the row has
`replan_after`, `checkPlanTool` refuses (exit 3) when the row records a
`tool_version` and the binary `detectTool` found is another tool or reports
another version, compared exactly rather than with the prefix match of
`versionMatches`, which only warns.
When the plan file exists and `<artifact name>.tgz` sits next to it,
`apply` restores it through an `os.Root` of the checkout before the
`pre-plan` hook and `init`, on every path including the re-plans: it
keeps tracked files, submodules' included, replaces untracked ones with new files, and refuses (exit 3) an
entry that is not a regular file, not a clean local path, inside `.git`
or the git directory `git rev-parse` names, in `.stackorder/hooks` or the
data directory, under a symbolic link or over
something that is not a regular file, and an archive that does not read
through its gzip trailer; it reads the whole archive once to check it
before a second pass writes any file.
With `--plan-file` missing (an expired artifact; the gate refuses one never
uploaded) it plans again and applies
only when the new plan's resource address set matches the recorded summary;
`apply.from_plan: false` always re-plans and compares. A row with
`replan_after` (set by `startApply` from `replanAfter`: the stacks of the
run, or applied by an earlier apply run of the commit (`applyView.withStatus`),
before it over `depends_on` and `reads_state` between those stacks and the
stacks an earlier apply run left `noop`, whose
summary in the plan view has `output_changes`) is never marked `noop`
at creation; its job runs the `pre-plan` hook before `init`, so a var
file the hook writes exists, and always re-plans into `<plan file>.replanned.tfplan`,
keeping the saved plan, applies nothing when `tf.NoChanges` holds, applies
the new plan when `tf.SameChanges` holds against the saved plan, which
compares data source reads deferred to apply as well (both are false for a
plan whose `complete` is false or that has `deferred_changes`), and
otherwise refuses with exit 3 and posts the new plan's summary and text
with `replan_refused`. `resultStatus` records a successful empty result of
such a row as `noop`, a stack the pull request changes too, so it blocks
nothing and is no apply that overtakes other pull requests' plans, and
`applyViewAt` counts that `noop` as done only while the stack's newest plan
is the one the row was created from: its plan run is the row's
`source_run_id`, and it has the row's `plan_artifact` and `plan_run_id`. So
neither a plan made while the job planned the stack again nor a rerun of the
plan workflow, which keeps the last two, is counted. `startApply` reads the earlier
applies and marks the rows inside the transaction that holds the pull
request's apply lock, after the check for a running apply. The sticky comment
(`report.Options.Replanned`) lists, per stack, the row with `replan_refused`
of the newest apply that did not skip the stack, when that apply started
after the plan run of the stack's newest plan. Outside Actions,
`plan` and `drift` post results only when a server, a run id and an API key
are all set.

## Conventions

- Errors wrap with `%w` and a short context; sentinel errors are exported
  variables named `ErrX`, except `oidc.ErrBinding`, a struct type matched
  with `errors.As`. HTTP handlers map errors to `v1.Error` codes in one
  place.
- Every exported type and function has a doc comment. Code comments are
  otherwise avoided; rationale goes in commit messages.
- All times are UTC `timestamptz`. JSON times are RFC 3339.
- Handlers and workers take `context.Context` first and are idempotent.
- Tests are table driven where there is a table. Integration tests carry the
  `integration` build tag; end-to-end tests carry `e2e`. `go test ./...`
  must pass with no Docker, no network and no Postgres.
- Commits follow Conventional Commits with a scope: `feat(graph): …`,
  `fix(cli): …`, `test(store): …`, `docs(site): …`, `chore(deps): …`,
  `ci: …`, `build(docker): …`.
