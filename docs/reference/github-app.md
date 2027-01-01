---
description: 'The Stackorder GitHub App: the permissions and events its manifest requests and why, what it cannot do, the install flow, comment commands and checks.'
---

# GitHub App

The App is the server's only identity towards GitHub and the only way GitHub reaches the server. The server creates it from a manifest at [`/setup`](#install-flow), so the permissions and events below are set for you.

## Permissions {#permissions}

The manifest the server generates, in `internal/gh/manifest.go`, requests these permissions:

| Permission | Level | Why | Needed when |
| --- | --- | --- | --- |
| Metadata | Read | Required for any App | Always |
| Contents | Read | Read `stackorder.yaml`, `.stackorder.yaml` files and `CODEOWNERS` at the default branch, and branch heads. GitHub grants it on every file of an installed repository, not only these | Always |
| Pull requests | Write | The sticky comment, the comment of each apply, refusal comments, reactions to commands, reviews, mergeability and head commits | Always |
| Checks | Write | One check run per stack per phase, the roll-ups, named checks | Always |
| Actions | Write | `workflow_dispatch` of `stackorder-run.yml`; reading workflow runs and jobs to reconcile, and the plan job and plan artifact of each stack before an apply | Always |
| Issues | Write | Drift issues | `drift.open_issue: true` |
| Members | Read | Team membership | `apply.allowed_teams`, `apply.break_glass.teams`, `apply.check_owners`, or `CODEOWNERS` teams with `apply.require_codeowner_review` |
| Deployments | Read and write | Answering `deployment_protection_rule` requests | The App is a [custom deployment protection rule](/configuration/environments-and-authorization#layer-4) |

The last three are needed only for the features in the right column, but the manifest requests them so that turning a feature on needs no change to the App. Remove them in the App's settings if you will never use them. On GitHub Enterprise Server the manifest leaves out Deployments, since not every release offers custom deployment protection rules. The server treats itself as talking to Enterprise Server whenever `GITHUB_WEB_URL` is not `https://github.com`; set [`GITHUB_ENTERPRISE`](/reference/server-configuration#ghes) to `true` or `false` to decide it explicitly, for instance to keep the full manifest when reaching github.com through a proxy whose web URL differs.

### What the App cannot do {#not-requested}

The App has no `Secrets`, `Administration`, `Environments` or `Workflows` permission. It cannot change workflow files, secrets, environments or protection rules, so a compromised server cannot widen its own access.

An App also cannot be a required reviewer on an environment. Even the Deployments permission never lets the server approve a human gate; it only lets the server answer for its own protection rule.

## Events {#events}

The manifest subscribes to these events. GitHub delivers `installation` and `installation_repositories` to every App without a subscription.

| Event | Used for |
| --- | --- |
| `installation`, `installation_repositories` | Tracking installations, suspensions and the repositories they cover |
| `repository` | Recording that a repository was archived or unarchived, which stops or resumes its [drift checks](/configuration/drift#archived), recording the new name of a renamed repository and the new name and installation of a transferred one, and forgetting a deleted repository |
| `pull_request` | Superseding plans on a new head; on merge, recording the default-branch graph, releasing locks (`before_merge`) or starting the apply (`on_merge`); on close without merge, warning about held locks |
| `pull_request_review` | [Commands](#commands) in the body of a submitted review; the apply gate itself reads reviews from GitHub when it runs |
| `pull_request_review_comment` | [Commands](#commands) in a comment on the pull request's diff |
| `issue_comment` | [Comment commands](#commands) |
| `push` | Refreshing `stackorder.yaml` and the default branch name on default-branch pushes; semver tags on module repositories |
| `check_run` | Re-runs requested from the checks UI (`rerequested`) |
| `check_suite` | Check suite re-requests |
| `workflow_run` | Binding dispatches to workflow runs and closing each wave; the completion of a pull request's plan workflow run closes the plan run it registered, marking the stacks that never reported `unknown` |
| `workflow_job` | Recording a stack's job and moving the stack to `planning` or `applying` when the job starts; when a plan job ends without success, other than `skipped`, after its stack reported a plan, marking that stack `failed`. The server finds the stack in the job's name: `plan <key>` and `<mode> wave <n> <key>`, as the reusable workflows name their jobs, or GitHub's default matrix form, `<job> (<stack>, …)` |
| `deployment_protection_rule` | Approving or rejecting deployments as a custom protection rule; not on Enterprise Server |

An App created from the manifest before the server subscribed to `pull_request_review_comment` does not receive it, so a command in a comment on the diff is ignored, until the event is turned on: open the App's settings on GitHub, then **Permissions & events**, tick **Pull request review comment** under **Subscribe to events** and save. The event needs no new permission, so installations do not have to approve anything. Commands in a review body work without it.

An App created from the manifest before the server subscribed to `repository` does not receive it until the event is turned on: open the App's settings on GitHub, then **Permissions & events**, tick **Repository** under **Subscribe to events** and save. Until then the daily installation sync below records archivals and unarchivals within a day, the `installation_repositories` `removed` webhook or the sync forgets deleted repositories, and the first webhook or runner call that carries a renamed repository's new name has the server read that name back from GitHub and record it; see [Renamed, transferred or recreated repository](/operations/troubleshooting#renamed-repo).

Every minute the server also reconciles dispatches whose webhooks were lost: it resends dispatches GitHub never accepted and no workflow run picked up, binds dispatches to workflow runs by their title, marks the stacks of a dispatch unbound for 30 minutes `unknown`, and closes dispatches whose workflow run completed without every stack reporting. It closes a pull request's plan run the same way once the run is two minutes old and GitHub reports its workflow run completed or no longer has it, and closes a plan it started for a `stackorder plan` comment or a re-run that has no dispatch left open two minutes after it was created, marking its unfinished stacks `unknown`. The CLI's result call stays the source of truth.

## Install flow {#install-flow}

1. Start the server with `STACKORDER_BASE_URL` set and no App variables. It comes up in [setup mode](/reference/server-configuration#setup-mode) and logs a `setup_url` line: `https://<server>/setup?token=<token>`, with a one-time [setup token](/reference/server-configuration#setup-token).
2. Open that URL. The server trades the token for a cookie and redirects to `/setup`. Add `&org=<organisation>` to the URL to create the App in an organisation. `&name=` chooses its name, up to 34 characters; the default is `stackorder-<host>`.
3. The page posts the manifest to GitHub. Confirm the App there.
4. GitHub redirects to `/setup/callback`, which exchanges the one-time code for the App id, private key, webhook secret and OAuth client id and secret, and prints them **once**, as environment variables, with the next steps, a link to install the App and a link to its settings to upload its logo.
5. Store the values in your secret store, restart the server with them, and install the App on your repositories. GitHub then sends the browser to `/setup/installed`.
6. [Upload the App's logo](#logo).

Installations made while the server was in setup mode are learned at start-up: the server syncs the App's installations and repositories when it starts and daily at 04:00 UTC. The sync also forgets installations and repositories GitHub no longer lists, as a lost uninstall or removal webhook would have, but only after every listing succeeded. An installation the listing leaves out is forgotten, with its repositories and their history, only once `GET /app/installations/{id}` confirms it with a `404`; a `200` keeps it, and any other answer keeps it and retries at the next sync, so one short or empty listing from a proxy in front of the GitHub API or during an incident cannot delete it. A listing that leaves out a majority of the stored installations is treated as degraded and keeps every one of them, logging a warning; their repositories are still reconciled from each listed installation's own repository listing, so the guard keeps installations, not the repositories a listed installation's own complete listing no longer names. A listing that leaves out a majority of a listed installation's repositories keeps that installation's repositories, and because a repository has no per-repository confirmation, a listing that leaves out every one of them keeps them as well, so an empty or short `200` cannot delete a single-repository installation's only repository. Omission is measured against the installations and repositories stored before the sync, so repositories the same sync newly discovers do not dilute it. A repository listing whose pages hold fewer repositories than the `total_count` GitHub reports — a dropped page, or a repository removed while the pages are read — counts as a failed listing, and because any failed listing makes the whole sync forget nothing, one short page keeps every stored installation and repository, not only the installation whose pages were short; the sync tries again at the next run. The `deleted` and `installation_repositories` `removed` webhooks, and the `repository` `deleted` webhook, still forget installations and repositories at once, as the authoritative signal that GitHub removed them, except a repository the server already recorded under another installation, which a transfer moved there. The sync also records, for every repository it lists, whether it is [archived](/configuration/drift#archived).

The manifest sets the webhook URL to `<base URL>/webhooks/github`, the setup redirect to `/setup/callback`, the sign-in callback to `/auth/callback` and the post-installation page to `/setup/installed`. The App is private. On GitHub Enterprise Server set `GITHUB_API_URL` and `GITHUB_WEB_URL` before opening `/setup`; the flow is the same.

Without the token, `/setup` answers `403`, so nobody else who reaches the server between the deploy and the setup can create the App under their own account. The token stops working on the instance that created an App, and a generated one changes at every start.

Opening `/setup` on a server that already has App credentials shows a page saying so. Only with [`STACKORDER_ALLOW_RESETUP=true`](/reference/server-configuration#setup-mode) does it link to creating another App anyway (`/setup?force=1`), for instance after moving the server to a new URL, which needs the setup token too; without it `/setup?force=1` and `/setup/callback` answer `404`.

## Logo {#logo}

An App without a logo shows the avatar of the account that owns it, so its PR comments and checks look as if the person who ran `/setup` posted them. Neither the manifest nor GitHub's API can set the logo, so upload it once by hand:

1. Save the Stackorder logo from `<base URL>/setup/logo.png`, a 512×512 PNG.
2. Open the App's settings: `https://github.com/settings/apps/<slug>` for an App on a personal account, `https://github.com/organizations/<organisation>/settings/apps/<slug>` for one in an organisation. On GitHub Enterprise Server the host is `GITHUB_WEB_URL`. The page `/setup/callback` prints links to both the logo and the settings.
3. On the **General** tab, under **Display information**, choose **Upload a logo**, select the file, and save.

GitHub shows the new logo on the comments and checks the App already posted too.

## Token handling {#tokens}

- The App's private key signs a 10-minute JWT.
- The server exchanges the JWT for installation tokens, valid for one hour, cached per installation until 5 minutes before expiry.
- Every call to GitHub uses the token of the installation it concerns, so a repository in one organisation can never be touched with another organisation's token.
- Failed calls are retried with backoff, and `Retry-After` and rate-limit resets are respected. A call that creates something new — a check run, a comment, an issue or a workflow dispatch — is retried only while the request provably never reached GitHub, or when GitHub reports a rate limit and did no work, so a lost response or a server error does not post or dispatch it twice. Reads and updates, which GitHub applies the same way however often they are repeated, are always retried.

Human sign-in uses the App's OAuth client with the `read:org` scope. A session is issued only to a user whose own account or one of whose organisations has the App installed, and the UI shows only those accounts' repositories.

Rotating anything means rotating the App's private key, which runners never see. Generate a new key in the App settings, update `GITHUB_APP_PRIVATE_KEY`, redeploy, then delete the old key.

## Comment commands {#commands}

Commands are pull request comments. A command is read from a comment on the pull request's conversation, from the body of a submitted review, so a reviewer can approve and ask for the apply in one step, and from a comment on the pull request's diff, posted alone or as part of a review; each is handled the same way, with the same permission check, rate limit and replies. An edited comment or review runs nothing. The first line whose first two words are `stackorder` and a known verb, both case insensitive, is the command; lines in code blocks, indented by four spaces or quoted with `>` are ignored. Stack keys follow the verb, separated by spaces or commas, with or without backticks. A word starting with `--` is an option: `stackorder plan` takes the two [plan variant](#plan-variants) options, and any other option, or one of them after another verb, is refused with the reason. `stackorder` followed by an unknown word gets the help text.

| Command | Effect |
| --- | --- |
| `stackorder plan [key…]` | Dispatches a new run to `stackorder-run.yml` with `mode: plan`. With keys, it plans only the named stacks, even when the pull request changes no files. A named stack outside the affected set gets the reason `requested` and can then be applied by name in `before_merge` mode. Without keys, it re-plans the affected stacks of the head commit. When no stack of the head commit was planned yet, a bare `stackorder plan` works out the affected stacks from the files GitHub lists for the pull request, and is [refused](/operations/troubleshooting#plan-too-many-files) when the pull request changes more than the 3000 files GitHub lists. A stack whose plan for the head commit is still pending or planning, in the pull request's workflow or in an earlier dispatch, is not planned again: it is named in a warning on the new run, and the command is [refused](/operations/troubleshooting#plan-running) when every stack it asks for is still being planned, or while the pull request's workflow has started a plan of the head commit that has not resolved its stacks yet. A stack whose last plan ended `planned`, `failed` or `unknown` is planned again at once. |
| `stackorder apply [key…]` | Applies the planned stacks of the head commit through the [apply gate](/guide/how-it-works#apply-gate), or only the named subset; dependency waves are still honoured within the subset, and a named stack is refused while an affected stack it depends on is neither named, nor a no-op, nor applied by an earlier apply of the head commit. Without keys it applies the stacks no apply of the head commit has applied yet, every planned stack the first time, and is refused once none is left, or, with [`apply.skip_empty_plans`](/configuration/stackorder-yaml#apply), when every affected stack plans no changes. Refused in `on_merge` repositories. |
| `stackorder break-glass [key…]` | Applies like `stackorder apply` past the stacks' `allowed_teams`, missing approvals, four eyes, code owner review and failed checks, for an active member of an [`apply.break_glass`](/configuration/environments-and-authorization#break-glass) team who gives a reason on the lines below the command. Everything else the gate checks still refuses it. Its apply comment names the requester, the reason and the overridden failures, and is audited as `break_glass_apply`. Refused without a reason, in a repository that sets no `apply.break_glass`, and in `on_merge` repositories. |
| `stackorder waive <check> [key…]` | Accepts the failed verdicts of a [named check](/configuration/workflows#named-checks) on the head commit's plan, of the named stacks or of every stack whose verdict failed, with a reason after a lone `--` or on the lines below the command, so the [apply gate](/guide/how-it-works#apply-gate) treats them as passing until the stacks are planned again or the check reports a new verdict. Only an active member of a team that [`apply.check_owners`](/configuration/stackorder-yaml#apply) names for the check may waive it, and never on a pull request they opened. The verdict is kept as reported, with the waiver beside it; the check run turns `neutral`, and each waiver is audited as `waive_check`. See [Waiving a failed check](/configuration/workflows#waive). |
| `stackorder cancel` | [Cancels](/operations/troubleshooting#cancel-run) the newest plan or apply of the pull request that has not finished, or answers that there is none. No further wave or stack starts; stacks already applying finish and report as usual. A plan's workflow run is cancelled at once. Takes no stack keys. Audited as `run_cancelled`. |
| `stackorder unlock [key…]` | Releases the orchestration locks this pull request holds, all of them or the named ones, on the stacks the commenter may apply under `apply.allowed_teams`; it names the locks it kept. |
| `stackorder help` | Replies with the list of commands. In `on_merge` repositories the list leaves `stackorder apply` out and says that merging the pull request starts the apply. It lists `stackorder break-glass` only where `apply.break_glass` is set and the repository applies before merge, and `stackorder waive` only where `apply.check_owners` is set. |

```text
stackorder apply stacks/prod/vpc stacks/prod/apps
```

- Commands are accepted only from users with push permission on the repository; others are ignored, and audited as `command_ignored`.
- Commands from GitHub App accounts, whose login ends in `[bot]`, are not accepted: a command acts for the person who posts it, and an App has no push permission or team membership to check. They get no reaction or reply, so two Apps cannot answer each other, and are audited as `command_ignored` with the reason `bot sender`. The App's own comments, and other bots' comments that hold no command, are not audited.
- Each pull request may send 10 commands a minute, counted from the audit log. The first command over the limit gets a comment asking to wait.
- The App adds an eyes reaction when it accepts a command and a rocket when it dispatches, so a dropped command is visible. For an apply it then posts the apply comment under the command, edits it as the apply runs, and replies when the apply finishes, whether it succeeded or failed. Every refusal is a comment with the reason. For a command in a review or on the diff, these comments, the apply comment included, go on the pull request's conversation, not in the review or its thread. GitHub has no reactions on a review, so a command in a review body gets none, only these comments.
- An approving review that carries `stackorder apply` counts towards [`apply.require_approvals`](/configuration/stackorder-yaml#apply) and `apply.require_codeowner_review` for the commit it approves, since the gate reads the reviews from GitHub when it runs; `apply.four_eyes` still refuses the command when the reviewer opened the pull request.
- A review and a comment on the diff are written on a commit. `stackorder apply`, `stackorder break-glass` or `stackorder waive` in one written on a commit other than the pull request's head is refused, naming both commits, so a push after the review cannot be deployed, or have its failed check waived, on the reviewer's command; review the head commit and ask again.
- A comment or review runs at most once, however often GitHub delivers it. A command that fails part way is answered with a comment asking for it to be posted again.

### Plan variants {#plan-variants}

Two operations change what a plan does without any change to the code: forcing a replacement and accepting drift into state. Both are requested on the pull request as an option of `stackorder plan`, so their apply takes the orchestration lock, goes through the [apply gate](/guide/how-it-works#apply-gate) like any other, and is recorded as a run.

| Command | Plan |
| --- | --- |
| `stackorder plan <key> --replace <address> [--replace <address>…]` | Plans the one named stack with `-replace=<address>` for each address, such as `aws_instance.web`, `aws_instance.web[0]` or `module.app["blue"].aws_instance.web`, for an instance with a corrupted disk, a certificate that must be re-issued or a resource damaged outside Terraform. Exactly one stack, since addresses are relative to it; name one instance of a directory with instances as `<path>:<instance>`. An address is parsed as Terraform and OpenTofu parse a `-replace` address, and recorded as their plans write it, so `aws_instance.web["\u0061"]` is recorded as `aws_instance.web["a"]`, `aws_instance.web[01]` as `aws_instance.web[1]` and `resource.aws_instance.web` as `aws_instance.web`; one that is not the address of a managed resource, such as a data source, a wildcard or an instance key with an invalid escape or a `${…}` template, is refused before anything is dispatched. A comment's words are split at spaces, so an instance key with a space can only be replaced with the CLI flag. |
| `stackorder plan --refresh-only <key…>` | Plans each named stack with `-refresh-only`: the plan shows what changed outside Terraform or OpenTofu, and applying it writes those changes into state and changes no infrastructure. Use it for a resource deleted or replaced outside Terraform that should not come back, for [shared outputs](/configuration/outputs) that changed outside Terraform, or to bring state up to date while other changes in the code are not applied yet; see [Accepting drift](/configuration/drift#accepting-drift). A named stack only needs to be in the head commit's graph, not affected by the pull request. Refused for a stack the pull request affects while its current plan of the head commit proposes changes, failed or is missing, judged from the files the pull request changes, so a stack its workflow left out of the plan, or one that depends on a changed stack whatever `propagate.dependents` says, counts too, and an earlier refresh-only plan does not stand in for its ordinary plan, so a stack's apply never mixes the pull request's changes with a refresh-only plan: apply them first, or accept the drift in a pull request of its own. A bare `stackorder apply` still applies the other planned stacks of the pull request with it; name the stack to apply only the refresh-only plan, or, in `on_merge` repositories, where merging applies every planned stack, accept the drift in a pull request of its own. |

```text
stackorder plan stacks/prod/app --replace aws_instance.web
stackorder plan --refresh-only stacks/prod/app stacks/prod/dns
```

The two options cannot be combined, and both always plan the whole stack: Stackorder has no `-target` or `-exclude`, because the graph, the locks, the checks and the gate all treat the stack as the unit. The variant is recorded on the run's stack row with who requested it, and in the command's `command` audit entry. The stack's check run, the sticky comment, the run page and the [API](/reference/api#human) label the plan "replacement requested" or "refresh-only" and name the requested addresses, so a requested replacement is never mistaken for one that came from a configuration change; an address the plan does not replace, because the configuration destroys it or the state holds no such instance, is named too. The apply keeps the label, applies the saved plan unchanged and, when it [plans again](/guide/how-it-works#apply-gate), plans with the same variant.

A variant is tied to that plan only. A push, a later `stackorder plan` without the option, or a [re-run](/reference/api#rerun) of the plan run plans the stack as usual, while a re-run of a failed job in GitHub Actions reads the variant again, a merged pull request leaves nothing behind, and [drift checks](/configuration/drift) never use either. In `on_merge` repositories merging applies a variant plan like any planned stack.

The plan job reads the variant from the run and reports it back with its result; the server records a plan made with another variant, or without the requested one, as failed. An older CLI that ignores the variant therefore cannot report an ordinary plan as the requested one: upgrade the CLI and comment the command again.

## Checks and comments {#checks}

| Check run | Meaning |
| --- | --- |
| `stackorder/resolve` | The graph was resolved; fails on a dependency cycle, with the cycle spelled out, and with the error when the resolve job failed before the graph was resolved. When the server took the job's report, `stackorder/plan` fails too; when the CLI could not report, it posts the failed `stackorder/resolve` with `GITHUB_TOKEN` and no `stackorder/plan`, and a job that failed before the CLI ran posts neither ([`stackorder/plan` never appears](/operations/troubleshooting#plan-missing)) |
| `stackorder/plan: <key>` | The plan for one stack |
| `stackorder/plan` | Roll-up of every stack's plan for the head commit |
| `stackorder/apply: <key>` | The apply for one stack |
| `stackorder/apply` | Roll-up of the apply. In `before_merge` mode it covers every apply of the head commit and is green only when every affected stack is `applied` or `noop`, possibly across several subset applies; while stacks remain it is `action_required` and names them ([Run states](/guide/how-it-works#run-states)). Green for a `before_merge` pull request that affects nothing, and, with [`apply.skip_empty_plans`](/configuration/stackorder-yaml#apply), for one whose affected stacks all plan no changes at the head commit, once the plan jobs succeeded, with no failed named check, titled `Nothing to apply: every plan is empty`. In `on_merge` mode, green when the last wave of the apply is green |
| `stackorder/<check-name>: <key>` | A named policy or cost check reported with `stackorder check`: `pass` succeeds, `warn` is neutral, `fail` fails |

Require `stackorder/plan` in branch protection, and `stackorder/apply` too in `before_merge` mode. In `on_merge` mode the apply runs after the merge, so a required `stackorder/apply` check would block every merge. Stackorder reports; GitHub enforces the merge.

Each pull request has one sticky comment, found by the hidden marker `<!-- stackorder:sticky -->` on its first line and by the App's own login. It shows the plans of the head commit, with a collapsible section per stack, lists the stacks the head commit [removes](/guide/concepts#removing-a-stack) under **Removed stacks**, with their last resource count and state location, and lists the pull request's applies under **Applies**, each linking its apply comment, or the run details when it has none. It ends with the list of commands, which follows `apply.mode` in `stackorder.yaml` on the default branch: in `on_merge` repositories it leaves `stackorder apply` out and says that merging the pull request starts the apply.

Each apply run of a pull request has at most one comment, whose first line is the hidden marker `<!-- stackorder:run:<run id> -->`. It shows the waves, the pending environment approvals and a row per stack, and the server edits it as the apply runs. An apply that finishes before its first update gets none, and its reply is its only comment: every stack was a no-op, GitHub refused the dispatch, or the server abandoned the apply before dispatching it. The server records the comment's id, so a run never gets a second comment while it can edit the one it has. If editing is refused because the comment is gone or no longer the App's — for a running apply whose comment was deleted, or whose comment and check runs the App can no longer edit after the App was replaced — the server posts a fresh comment and creates fresh check runs. It finds its own comment by its marker, so it posts at most one, and records each new check run's id so later updates reuse it. Only a finished run keeps no comment.

After the App of a deployment is replaced, so that the installation runs under a new App id — a new App registration, or a database restored onto a server configured with a different App — GitHub refuses edits of the old App's check runs and comments with `403`. Open runs recover on their next update, each getting new check runs and a new comment under the new App; the old objects, which the new App cannot edit or delete, are left in place.

## Fork pull requests {#forks}

The `pull_request` trigger gives forks a read-only `GITHUB_TOKEN` and no `id-token` permission, so neither the AWS role nor the Stackorder API can be reached from a fork. The reusable `plan.yml` runs nothing for a fork but a job that explains this in its summary, and the server posts a neutral check. See [Workflows](/configuration/workflows#forks).
