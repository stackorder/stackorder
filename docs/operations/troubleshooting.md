---
description: 'Fix common Stackorder problems from what you see: unconfirmed checks, refused applies, failed waves, locks after a closed pull request, OIDC errors and more.'
---

# Troubleshooting

Stackorder degrades gracefully but never silently. Every refusal is a PR comment or a check with the reason, and every fallback is marked `unconfirmed`. Start from what you see.

| You see | Go to |
| --- | --- |
| A neutral `unconfirmed` check | [Unconfirmed checks](#unconfirmed) |
| A comment refusing `stackorder apply` | [Apply refused](#apply-refused) |
| A refusal saying "Applies are frozen", `423 frozen`, or an apply that stopped between waves | [Applies frozen](#frozen) |
| `stackorder/apply` red, stacks `blocked` | [Apply failed in a wave](#apply-failed) |
| An apply or plan that must stop, or a run `cancelled` | [Stop a run in progress](#cancel-run) |
| Applies refused with `locked` after a PR was closed | [Locks after a closed PR](#locks-after-close) |
| A stack stuck in `unknown` | [Runner died mid-apply](#force-state) |
| A stack `applying` for hours, or a `StackorderApplyStuck`, `StackorderApplyDispatchOpen` or `StackorderLockHeldLong` alert | [Runner died mid-apply](#force-state) |
| `stackorder/plan` in progress after the plan workflow run finished, or a plan check titled `Result unknown: the job ended without reporting` | [Plan job ended without reporting](#plan-unreported) |
| A plan check failed with "the plan job ended (…) after it reported the plan", or an apply refused because "the plan job … has not finished", "job … of workflow run … is named after no stack", "the plan artifact is missing" or "workflow run … that made the plan no longer exists" | [Plan job failed after reporting](#plan-job-failed) |
| A plan, apply or drift job failed in `init` with `Failed to download module` and a git authentication error | [Module download failed](#module-download) |
| A check titled `Plan failed: state lock held` or `Apply failed: state lock held`, a stack page whose Drift card lists a held state lock, or a job that failed with `Error acquiring the state lock` | [State lock held](#state-lock-held) |
| `Error acquiring the state lock` after a cancelled plan, or a warning that a stack's state lock may still be held | [Cancelled job left the state lock](#cancelled-job) |
| A wave finished but nothing happened next | [Lost webhooks](#lost-webhooks) |
| No reaction to a comment command | [Command ignored](#command-ignored) |
| A repository was renamed, transferred, or deleted and created again under the same name | [Renamed, transferred or recreated repository](#renamed-repo) |
| An apply of a saved plan failed on a file that existed at plan time, such as `unable to load "build/handler.zip"`, or Terraform refused the saved plan because the dependency lock file changed | [Apply misses a file the plan wrote](#plan-files) |
| `stackorder/resolve` failed with a cycle spelled out | [Dependency cycle](#cycle) |
| `stackorder/plan` never appears or shows `Expected`, or `stackorder/resolve` failed as `Resolve failed` | [`stackorder/plan` never appears](#plan-missing) |
| The `resolve` job failed with an error that lists `file:line` syntax errors | [Syntax error in a scanned file](#scan-syntax) |
| A comment refusing `stackorder plan` because GitHub lists only some of the pull request's files | [Too many changed files to plan](#plan-too-many-files) |
| `stackorder/resolve` failed because the commit "affects 300 stacks, more than the 256 jobs GitHub Actions runs from one matrix" | [Too many stacks for one matrix](#too-many-stacks) |
| API errors `unauthorized` or `forbidden` in a job log | [OIDC rejected](#oidc) |
| A `stackorder_outputs` read refused, such as `outputs_not_shared`, `producer_unapplied` or `state_location_unknown` | [Shared outputs refused](#shared-outputs) |
| The server serves only `/setup` | [Server start-up](#server-start) |
| `/setup` answers `403` "Setup needs the setup token" | [Server start-up](#server-start) |
| The server exits at start saying the schema is `dirty` | [Recover from a dirty migration](#dirty-migration) |

## Where to look {#where-to-look}

| Source | What it tells you |
| --- | --- |
| The check run output, the sticky PR comment and the apply's PR comment | What the server decided, and why |
| The Actions job log | What the CLI did, and the error it got from the server or from Terraform |
| The web UI run page | Waves, per-stack status, and links to job logs |
| The App's delivery log on GitHub | Whether GitHub delivered a webhook, and the server's response |
| Server logs | JSON by default; set `STACKORDER_LOG_LEVEL=debug` for more detail. Every request logs its `request_id`, which the response carries as `X-Request-Id` |
| The run's `warnings` in `GET /v1/runs/{id}` | Dispatches GitHub refused, external dependents that were not scheduled |
| `GET /v1/audit` | Commands ignored or rate limited, unlocks, `config_invalid` for a default-branch `stackorder.yaml` the server could not parse, `outputs_read` and `outputs_refused` for reads of a stack's outputs |
| `GET /readyz` and `GET /metrics` | Whether the database is reachable; queue depth, webhook lag and rate limit. `/metrics` needs `Authorization: Bearer <STACKORDER_METRICS_TOKEN>` when the token is set, which the Terraform module always does |

## Unconfirmed checks {#unconfirmed}

**Symptom.** Plans ran, but the checks are neutral and say `unconfirmed`. `stackorder apply` is refused.

**Why.** The CLI could not reach the server: a network error, a timeout, a `429 Too Many Requests` from a rate limiter or reverse proxy in front of the server, or a 5xx answer, three retries later, or an empty `server-url`. It honours a `Retry-After` header on a `429` or 5xx, waiting up to a minute before each retry, and gives up at once when the header asks for longer. It computed the affected set locally, planned, and set a neutral check with the job's `GITHUB_TOKEN`, so nobody mistakes the fallback for a green light. Applies are refused because the server never confirmed the plans.

**Fix.**

1. Check the server: `curl -fsS https://stackorder.example.com/readyz`.
2. Read the resolve step in the job log. It shows whether the CLI ran in local mode or got an error from the server.
3. If the CLI ran in local mode, the workflow passed an empty `server-url`: check that the `STACKORDER_SERVER_URL` Actions variable is set for the repository or its organization.
4. A server that answers `unauthorized` or `forbidden` does not produce an unconfirmed check: the job fails, with a failed `stackorder/resolve` check. See [OIDC rejected](#oidc).
5. Once the cause is fixed, re-plan: push to the PR or comment `stackorder plan`.

## Apply refused {#apply-refused}

**Symptom.** A comment on the PR refuses `stackorder apply`, naming the failing layer and the reason. The CLI exits with code 3 when the server refuses.

The gate checks every layer and reports all failures in one comment:

| Refusal | Fix |
| --- | --- |
| The commenter is not in a required team, or lacks push permission | Ask a member of every affected stack's `allowed_teams`, or apply a subset you are allowed to: `stackorder apply stacks/staging/vpc`. |
| Not enough approvals, or the PR is a draft or not mergeable | Get the approvals `apply.require_approvals` asks for, on the head commit, from users with push permission; mark a draft ready for review; resolve conflicts. |
| No code-owner approval on the head SHA | With `require_codeowner_review`, an approval from the owning team must be on the current head commit. Re-request review after a push. |
| The requester is the PR author | With `four_eyes`, someone else must comment `stackorder apply`. |
| A stack has no plan for the head SHA | Wait for the plans of the latest push, or fix the stack whose plan failed. |
| `dependency order`: a named stack depends on an affected stack that is not applied at the head commit | Name the stacks it waits for in the same comment, as in `stackorder apply stacks/prod/vpc stacks/prod/apps`, or apply them first. A stack whose apply failed holds back the stacks after it until it is applied. |
| `current base`: the default branch has commits the head commit does not contain, and they change these stacks | Another PR changed the stacks after this branch was planned, so this plan would undo its changes. Update the branch with the default branch (merge or rebase) and push; the new head is planned and the refusal clears. Commenting `stackorder plan` on the same head does not help. See [Plan out of date](#plan-out-of-date). |
| `current base`: the default branch has commits the head commit does not contain, and they change more than 299 files, so they may change these stacks | GitHub's comparison stops at 300 files, so the server cannot rule out that the commits change the stacks. Update the branch and push, as above. |
| `current base` on merge: the merge commit differs from the planned head commit | In `on_merge` mode the default branch changed the stacks after the branch was planned, so the merge commit was not applied. Apply each stack it changed, wave by wave as the `stackorder/plan` check lists them, with a [manual run](/reference/cli#apply) from a checkout of the default branch (`stackorder apply --local --stack <stack>`), or open a PR that changes the stacks and merge it. Make `stackorder/plan` a required check so an out-of-date plan cannot be merged. |
| `current base` on merge: the merge commit and the planned head commit differ in more than 299 files | GitHub's comparison stops at 300 files. A squash or rebase merge lists the PR's own changes in it, so a PR that changes 300 files or more gets this even when nothing on the default branch touched its stacks. The merge commit was not applied: apply each stack it changed, wave by wave, with a [manual run](/reference/cli#apply) from a checkout of the default branch (`stackorder apply --local --stack <stack>`). Merging such a PR with a merge commit usually avoids it, since that comparison then lists only the default branch's changes. |
| A named check failed | Fix what the check reported. `warn` does not block; `fail` does. |
| A stack is locked by another PR | Wait for that PR to merge, or see [Locks after a closed PR](#locks-after-close). |
| Another apply of this PR is in flight | Wait for it to finish. An apply the server recorded but never dispatched is dispatched by the server within about three minutes, or, when its plans are no longer the head's, failed with its locks released and a comment. The locks stay held when an earlier apply of the PR changed what is deployed. |
| `apply.mode` is `on_merge` | Merge the PR; the merge starts the apply. |
| Applies are frozen | See [Applies frozen](#frozen). |

Gate policy comes from `stackorder.yaml` on the default branch. Changing it in the PR does not change the gate for that PR.

## Applies frozen {#frozen}

**Symptom.** A comment refuses `stackorder apply`, or `stackorder apply (on merge)`, with "Applies are frozen for this repository" or "on every repository of this Stackorder server", naming who set the freeze, when and why. A manual apply exits with code 3 and `423 frozen`. Or an apply stays `applying` after a wave finished, its sticky comment and `stackorder/apply` check showing **Frozen**.

**Why.** An operator [froze applies](/operations/freezes) of the repository or of the whole server. A freeze refuses every new apply and dispatches no further wave of an apply already running until it is lifted or expires.

**Fix.** Wait for the freeze to be lifted, or ask whoever set it. The overview and repository pages of the UI, and [`GET /v1/freezes`](/reference/api#list-freezes), list the active freezes. Once it is lifted, a held apply dispatches its next wave by itself; comment `stackorder apply` again for a refused comment; for a refused `on_merge` merge, apply the stacks it changes with a manual run from the default branch, `stackorder apply --local --stack <stack>`, wave by wave. A freeze that should already have expired is lifted by the next reconcile pass, about a minute after its expiry; until then it no longer refuses anything.

## Plan out of date {#plan-out-of-date}

**Symptom.** The `stackorder/plan` check of a PR turned red after it passed, titled `Out of date: main changed 1 planned stack`, and the sticky comment starts with **Out of date with `main`**. `stackorder apply` is refused at layer 3, `current base`.

**Why.** A push to the default branch, usually another PR's merge, changed stacks this PR has planned. The plan was made from a head commit without those changes, so applying it would revert them. With `apply.require_current_base`, the default, the server refuses such an apply and marks the plan out of date. Only stacks the push changes directly, through a watch path or through a local module count; a stack that merely depends on one does not, and a push to unrelated paths leaves the plan as it is.

**Fix.** Update the branch with the default branch, by merging it in or rebasing, and push. The new head is planned and the check clears once its plans are green. Planning the same head again with `stackorder plan` keeps it out of date, because the commits are still missing. To turn the check off for a repository, set `apply.require_current_base: false` in `stackorder.yaml` on the default branch; the push clears the out-of-date checks of open pull requests.

A check titled `Out of date: main may have changed the planned stacks` means the default-branch commits the head commit lacks change more files than GitHub's comparison lists, so the server cannot tell which stacks they change and counts every planned stack; the fix is the same.

A check titled `Out of date: could not compare with main`, with **Not compared with `main`** in the sticky comment, means the server could not look up the default branch or compare the head commit with it, so it cannot rule out that the default branch changed the planned stacks. The server log has the GitHub error as `runs: compare plan <run id> with the default branch: …`, in an `update github for run` warning, or in a `handler failed; will retry` warning when a webhook event, such as the push, caused the render; that event is retried. Once GitHub answers again, comment `stackorder plan` to compare again.

## Apply failed in a wave {#apply-failed}

**Symptom.** One stack's apply job failed. `stackorder/apply` is red; its dependents are `blocked`; unrelated stacks in the same wave finished.

**Why.** A failed stack blocks every transitive dependent, and the run ends after the current wave. The PR keeps its locks, so nobody else can apply those stacks meanwhile.

**Fix.** Read the failed job's log, fix the code and push. The push invalidates the old plans and re-plans. Comment `stackorder apply` again; stacks that already applied plan as no-ops or small diffs, and the waves run from the start.

## Stop a run in progress {#cancel-run}

**Symptom.** Something looks wrong after a wave, and the next waves must not start; or a plan or drift run is no longer wanted. Or a run is `cancelled`, with an "Apply cancelled" or "Plan cancelled" reply.

**Why.** Without a cancel, a run dispatches each wave as soon as the one before it finishes cleanly. A cancel stops that. It moves the run to `cancelled` at once, so no further wave is dispatched and no stack whose job has not started applies: every stack not dispatched yet, and every dispatched stack whose job GitHub still lists as queued or does not list yet, becomes `cancelled`, a stack of a dispatch whose workflow run the server has not seen yet stays until its job reports, one whose job waits for a deployment review stays until the review ends or the workflow run is cancelled (cancel it in GitHub, or cancel with `interrupt`), and one whose workflow run the server never finds becomes `unknown` once the reconcile job times its dispatch out, 30 minutes after it was sent by default, and a job that starts later refuses to apply and reports its stack `cancelled` too (with a CLI older than the server the job only refuses, and the stack becomes `unknown` when its workflow run ends). A manual apply, `stackorder apply --local`, applies as soon as its run exists, so its stack stays until its result arrives. By default a cancel never interrupts Terraform: jobs that already confirmed their run with the server run to the end and report as usual, and the run posts its reply once they have. Until then a new `stackorder apply` on the pull request is refused, as while any apply of it runs, so it cannot overlap them. A plan or drift run, which writes nothing, also has its workflow runs cancelled; for a pull request plan that is the workflow run of the pull request that registered it, so other jobs in that workflow run are cancelled too. Cancelling the `stackorder-run.yml` workflow run in GitHub has the same effect on the stacks of that workflow run: those whose job never started are `cancelled`, only those whose job had started are `unknown`, and the run ends `cancelled` with a warning that names the workflow run. When the workflow run had been re-run, every stack of it that had not reported is `unknown`, since an earlier attempt may have applied it.

**Fix.**

1. Cancel the run. With push permission, comment `stackorder cancel` on the pull request, which cancels its newest plan or apply that has not finished, or press **Cancel run** on the run page. With an [API key](/reference/server-configuration#api-keys) that is not read-only, call [`POST /v1/runs/{id}/cancel`](/reference/api#cancel). Every cancel is audited as `run_cancelled`.
2. To stop stacks that are applying too, call the endpoint with `{"interrupt": true}` instead of step 1: a comment or the run page cancel without interrupting, and once the run is `cancelled` the endpoint answers `409`, so for a run already cancelled cancel its `stackorder-run.yml` workflow runs in GitHub instead. The interrupt also cancels the apply's workflow runs, including one the server only sees after the cancel, so GitHub interrupts the running jobs; the CLI forwards one interrupt to Terraform or OpenTofu. An interrupted stack is `failed` when its result arrives, and `unknown` otherwise. When GitHub refuses a cancel, the endpoint still answers `200` and the server logs `cancel workflow run`; the reconcile job asks again each minute while the workflow run is in progress. Check in GitHub that the workflow runs stopped, and cancel one there if it did not. A manual apply has no workflow run to cancel: stop its process yourself. A pull request plan's own workflow run is asked to cancel once, and not when a re-run attempt has started since; a plan writes nothing, but check it in GitHub, and cancel it there if it still runs the attempt the cancelled plan started; leave a newer re-run attempt alone.
3. Read the reply. It lists the stacks applied, cancelled, failed and still unknown. A `cancelled` stack was not applied and needs nothing. Treat an `unknown` stack as in [Runner died mid-apply](#force-state): check its state and state lock, then, if the cancelled run or its pull request still holds its lock (an `on_merge` run may have released it already), release it with `stackorder unlock --force-state <stack>`. A `failed` stack whose apply the interrupt stopped may have resources outside state and its state lock still held: follow [Cancelled job left the state lock](#cancelled-job) before applying it again.
4. Locks follow the rule of a failed apply. After a `stackorder apply` comment the pull request keeps its locks once any apply of it reached a stack; when none did, because every stack was cancelled before it applied, the run releases them. An `on_merge` or manual apply releases its locks when it ends. Comment `stackorder apply` to apply the rest, or `stackorder unlock` to give the stacks up. The run settles its locks and posts its reply once; the reconcile job settles a cancelled run that has not started settling within a minute or so, but does not retry a settlement that failed part way: a reply that says the locks could not be released, or no reply a few minutes after every stack has reported, means the locks may still be held. Check that no stack is still applying, see on their stack pages in the UI which of the run's stacks are still locked by the cancelled run or its pull request, then release only those. For a comment-triggered apply, comment `stackorder unlock` on its pull request, which releases only that pull request's locks, but all of them, those of a later apply of it included: first check that no apply of the pull request is running. Otherwise use `stackorder unlock <stack>`, which releases the lock whoever holds it by then, so check that the run it reports releasing is the cancelled one.

## Locks after a closed PR {#locks-after-close}

**Symptom.** A PR that applied was closed without merging. It got a warning comment, or an "Apply stopped" comment when it was closed while `stackorder apply` ran, and other PRs touching the same stacks are refused with `locked`.

**Why.** After an apply, the deployed infrastructure matches the closed PR, not the default branch. The locks stay so nobody builds on a mismatch without noticing. A close during an apply lets the dispatched stacks finish, with a dispatch request already on its way to GitHub, and dispatches nothing more; the stacks it never dispatched, including those blocked by a failed stack and those whose plans had no changes, and that no earlier apply of the PR reached, are unlocked right away if the stopped run holds their locks, or for a dispatch GitHub had not accepted once the reconcile job settles it, and the comment names the stacks no apply reached that this pull request no longer locks. The warning comment lists apart the locked stacks no apply of the PR reached: the PR changed nothing in them, so releasing their locks leaves nothing of this PR to reconcile, though the stack may still differ from the default branch for other reasons, such as drift.

**Fix.**

1. Decide how to bring the default branch and the deployment back in line: reopen and merge the PR, or open a new PR that changes the stacks back to what the default branch should deploy.
2. Release the locks. Comment `stackorder unlock` on the closed PR, which releases its locks, or use the UI; either needs push permission and, for each stack, its [`apply.allowed_teams`](/configuration/environments-and-authorization#layer-1), and a comment names the locks it kept for lack of them. With an [API key](/reference/server-configuration#api-keys), run the CLI:

   ```sh
   export STACKORDER_SERVER_URL=https://stackorder.example.com STACKORDER_API_KEY=sk_...
   stackorder unlock stacks/prod/vpc stacks/prod/apps --reason "PR 41 closed; reverting in PR 43"
   ```

3. Apply the reconciling PR. Until then, a drift check reports the stacks as drifted.

## Runner died mid-apply {#force-state}

**Symptom.** A stack is `unknown` in the run. Its orchestration lock is held, and the S3 state lock may be too.

**Why.** The job vanished before reporting a result: its workflow run completed without the stack reporting, or no workflow run picked the dispatch up within 30 minutes. If the stacks became `unknown` while the apply was still waiting for an environment's reviewers, with the warning `workflow run not found`, the wrapper lacks the [`run-name` line](/configuration/workflows#run) and nothing was applied. Otherwise nobody knows how far `apply` got. Stackorder leaves the S3 lock as is; it never touches state locks. A result that arrives late still lands on an `unknown` stack.

**Fix.**

1. Read what the job log shows of the apply.
2. Check the state lock. With `use_lockfile`, a `<key>.tflock` object sits next to the state in the bucket; with DynamoDB, there is a lock item. If the lock is stale, release it from the stack directory with credentials that can write it, after `init` with the backend configuration the job used, the root's [`backend_config`](/configuration/instances#backend-config), then the stack's, then the instance's, then any `STACKORDER_BACKEND_CONFIG` of the job, and with the workspace the job used selected: the instance's `workspace`, or the `TF_WORKSPACE` of the stack's `env` or of the job, so that the command reaches the state that holds the lock:

   ```sh
   tofu force-unlock <LOCK_ID>
   ```

   The lock id is in the error any later `plan` prints while the lock is held, and on that plan's check, titled `Plan failed: state lock held`; see [State lock held](#state-lock-held).

3. Release the orchestration lock. `--force-state` releases it like any unlock, and records in the audit log and in the PR comment that a runner died mid-apply and the state lock needs checking:

   ```sh
   stackorder unlock stacks/prod/vpc --force-state --reason "runner lost during apply"
   ```

4. Re-plan the PR, push or comment `stackorder plan`, and apply again to converge.

An apply whose workflow run never completes does not get this far: queued with no runner to take it, waiting for an environment's reviewers, or with a job that hangs, it keeps its run `applying` and its locks held, and Stackorder never times out a dispatch bound to a workflow run. Its stacks are `applying` once their job starts or waits for reviewers, and stay `pending` or `planned` while it is queued. The sample `StackorderApplyStuck`, `StackorderApplyDispatchOpen` and `StackorderLockHeldLong` rules in [Alerts worth having](/reference/metrics#alerts) fire on it. The alerts name no repository, and a stack has a job link only once GitHub has reported its job, so find the run without it: [`GET /v1/stacks`](/reference/api#stacks) lists every stack with its repository and, while one is held, its lock, [`GET /v1/repos/{owner}/{repo}/runs?mode=apply&status=applying`](/reference/api#repo-runs) lists that repository's open applies, and the repository's **Actions** tab in GitHub lists the `stackorder-run.yml` workflow run as queued or waiting. Approve, cancel or re-run that workflow run in GitHub. Once it completes, each stack that did not report becomes `unknown`, or `cancelled` when the workflow run was cancelled before the stack's job started; follow the steps above for an `unknown` one.

## Plan job ended without reporting {#plan-unreported}

**Symptom.** A stack of a pull request's plan run is `unknown`, its `stackorder/plan: <key>` check reads `Result unknown: the job ended without reporting`, `stackorder/plan` fails, and the run carries a warning such as ``workflow run 123 ended (failure) without reporting the plan of `stacks/prod/vpc` ``.

**Why.** The plan job ended before the CLI could report: a step before it failed, such as `actions/checkout`, the Terraform or OpenTofu setup, `Export env` on a reserved or malformed variable, or `aws-actions/configure-aws-credentials` when the role's trust policy refuses the token, or the runner was lost. A `resolve` job that dies after registering the run leaves no stacks, and the run fails with a warning that the workflow run never reported the affected stacks. When the pull request's workflow run completes, the server marks every stack that did not report `unknown` and fails the run. If that webhook is lost, the per-minute reconcile does the same once the run is two minutes old and GitHub reports the workflow run completed or no longer has it. A run whose pull request has moved on to another commit is superseded instead.

The check's summary also says that a plan applies nothing and holds no orchestration lock, so `stackorder unlock --force-state` is not needed, but that a plan job killed while it held the state lock leaves that lock behind; the next plan of the stack then fails as in [Cancelled job left the state lock](#cancelled-job).

**Fix.** Read the failed job's log and fix the cause, then plan again: re-run the stack's `stackorder/plan: <key>` check, or `stackorder/plan` for every affected stack, comment `stackorder plan`, re-run all jobs of the workflow run, or push. "Re-run failed jobs" reports to the finished run and its plan job gets `409 conflict`, as for any [finished plan run](#oidc).

## Module download failed {#module-download}

**Symptom.** `init` fails in a plan, apply or drift job with `Failed to download module`, and git's error below it, such as `could not read Username for 'https://github.com': terminal prompts disabled` or `Repository not found` for an HTTPS source, or `Permission denied (publickey)` for an SSH source. The `resolve` job and the graph showed the module without complaint.

**Why.** The module's `source` is a git repository the job cannot read. The scanner and the server never fetch modules, so nothing fails before `init`. The job's `GITHUB_TOKEN` covers only the calling repository, and a GitHub-hosted runner has no SSH key.

**Fix.** Give the jobs read access to the module repositories with a GitHub App, as in [Modules in other private repositories](/configuration/workflows#private-modules). If they already have it:

- Check that the App is installed on the module repository and that `git-repositories`, when set, lists it.
- Check the owner in the `source`: only sources of the calling repository's owner, spelled with the same letter case, get the token. A module of another owner needs the [`GIT_CONFIG_*` route](/configuration/workflows#private-modules) through the `env` secret, with a token for that owner.
- If the `Select git credentials` step failed because the `git-app-private-key` secret is empty, pass the secret by name under `secrets:`; `secrets: inherit` passes nothing to the reusable workflows.
- If the `Configure git credentials` step failed asking for git 2.31 or later, upgrade git on the self-hosted runner.

## State lock held {#state-lock-held}

**Symptom.** A plan, apply or drift job failed with `Error acquiring the state lock` followed by the tool's `Lock Info` block, and, for a plan or apply, its stack's check is titled `Plan failed: state lock held` or `Apply failed: state lock held`. The check, the pull request's sticky comment or, for an apply, the apply's comment, the run page and the stack page list the lock as the tool reported it: its id, path, operation, who took it, the tool version and when it was created. A scheduled drift check has no check run, so for one only the run page and the stack page's Drift card list it. Where they can, they also name the run whose job probably took it, with a link to its job log: the stack's latest job, in another run, that had started when the lock was created, had not finished before it, and ended `unknown` or `cancelled`, is still `planning` or `applying`, or belongs to a superseded or cancelled run. That is a match by time, not proof: a lock taken outside Stackorder, from a laptop for instance, can match a job that never held it. The lock is shown only when the CLI that ran the job and the server are of v0.9.0 or later; with older ones the job log and the job's step summary still show the tool's lock info.

**Why.** Every plan, apply and drift job waits for a state lock another process holds, up to its [lock timeout](/configuration/workflows#state-lock), 5 minutes by default, and fails when the lock is still held after that. Two causes look the same:

- **Contention.** Another job used the stack for longer than the timeout: an apply of another pull request, a pull request plan, which runs outside the per-stack concurrency group of `stackorder-run.yml`, or a drift check. The lock info shows a job that is still running or has just finished. Nothing is wrong with the stack.
- **A stale lock.** A job died while it held the lock and nobody releases it; every later job of the stack fails the same way after waiting. The lock info names a job that ended long ago. See [Cancelled job left the state lock](#cancelled-job) and [Runner died mid-apply](#force-state).

An `Error acquiring the state lock` without a `Lock Info` block, such as one with `AccessDenied` or another error from the backend, is not a held lock: the job could not reach the lock at all, for instance because its role cannot write the `<key>.tflock` object or the DynamoDB item (see [the plan role](/operations/security-hardening#plan-role)). The check and the pages then show the failure like any other, with its error and no lock; fix the error it names instead of waiting or releasing a lock.

**Fix.**

- For contention, run the job again once the other one has finished. For a plan, push or comment `stackorder plan`. For an apply after a `stackorder apply` comment, comment `stackorder apply` again; the pull request kept its locks as in [Apply failed in a wave](#apply-failed). For an apply in `on_merge` mode, where `stackorder apply` is refused and the run released its locks when it ended, apply the failed stack and the stacks it blocked, wave by wave, with a [manual run](/reference/cli#apply) from a checkout of the default branch, `stackorder apply --local --stack <stack>`. If the other job regularly holds the lock for longer than the timeout, raise `state_lock_timeout` for the mode that timed out, `plan`, `apply` or `drift`, or for every mode, in `stackorder.yaml` or the stack's `.stackorder.yaml`.
- For a stale lock, make sure no job is using the stack's state and release the lock as in step 2 of [Runner died mid-apply](#force-state), then run the job again. The check gives the command for the stack's tool, `tofu force-unlock <LOCK_ID>` or `terraform force-unlock <LOCK_ID>`, to run from the stack's directory after `init` with the job's backend configuration and with its workspace, if it used one, selected, as in that step. The caller needs to delete the lock: `s3:DeleteObject` on the `<key>.tflock` object with `use_lockfile`, or `dynamodb:DeleteItem` on the lock table with DynamoDB locking. Stackorder never takes, releases or edits a state lock itself.

To tell the two apart, compare the lock's `Created` time and `Who` with the jobs of the stack. A lock whose probable holder is still `planning` or `applying` in a run that is still going, or whose `Who` is a runner that is still running a job of the stack, is in use: wait. A lock whose probable holder is `unknown` or `cancelled`, or belongs to a superseded run, was most likely left behind by a job that was killed, typically a pull request plan that a newer push cancelled under `cancel-in-progress`; see [Cancelled job left the state lock](#cancelled-job).

A timeout of `0` makes jobs fail at once on a held lock, as before Stackorder waited for it. A `-lock-timeout` in `TF_CLI_ARGS`, `TF_CLI_ARGS_plan` or `TF_CLI_ARGS_apply` takes the place of the setting; see [The state lock](/reference/cli#state-lock).

## Cancelled job left the state lock {#cancelled-job}

**Symptom.** A plan or drift check fails with `Error acquiring the state lock`, a plan's check titled `Plan failed: state lock held` and a drift check's lock on the stack page's Drift card, after waiting out its [lock timeout](/configuration/workflows#state-lock), after a newer push cancelled a plan of the same stack, or a cancelled job's log has the warning `stackorder <mode> of <stack> was interrupted`. The check usually names the cancelled plan's run as the probable holder of the lock.

**Why.** When GitHub cancels a job, the runner gives it about 10 s before killing it. The CLI passes the interrupt on to Terraform or OpenTofu, which normally stops and releases the state lock in that time (see [Cancelling a job](/reference/cli#cancel)). A tool still refreshing or applying 5 s after the interrupt is killed by the CLI, or with the job by the runner, and leaves the lock held: the `<key>.tflock` object with `use_lockfile`, or the DynamoDB lock item. With `stackorder/actions` v1.3.1 or earlier the interrupt never reaches the CLI, so any cancelled job that held the lock leaves it.

**Fix.**

1. Make sure no other job is using the stack's state. A plan that is still running holds the lock legitimately.
2. Release the stale lock as in step 2 of [Runner died mid-apply](#force-state), with `tofu force-unlock <LOCK_ID>` or `terraform force-unlock <LOCK_ID>` from the stack directory. The lock id is in the `Error acquiring the state lock` message.
3. Push again or comment `stackorder plan` to re-plan.

If the cancelled job was an apply, check its state in either case: resources it was creating may exist without being in state. A stack whose apply the interrupt stopped is `failed` once its result reaches the server. After a `stackorder apply` comment the pull request keeps its Stackorder locks as in [Apply failed in a wave](#apply-failed); an `on_merge` or manual apply releases them when its run ends, so nothing stops another apply of the stack while you check it. Neither releases the backend's state lock, which the steps above cover. A stack whose job had not started when the workflow run was cancelled is `cancelled` and was not touched (see [Stop a run in progress](#cancel-run)), unless the workflow run had been re-run: then every stack that had not reported is `unknown`. A stack of a comment-requested or `on_merge` apply whose job had started and whose result did not arrive is `unknown`; follow [Runner died mid-apply](#force-state) before applying again. A manual apply, `stackorder apply --local`, has no workflow run whose end could mark it `unknown`: without its result the run stays `applying` and keeps the stack's Stackorder lock. Check the state and the state lock as in steps 1 and 2 of [Runner died mid-apply](#force-state), then release the Stackorder lock with `stackorder unlock --force-state <stack>`.

## Apply failed with expired credentials {#expired-credentials}

**Symptom.** An apply job failed about an hour after it assumed its AWS role. The log shows provider calls failing with `ExpiredToken` or `The security token included in the request is expired`, then `Failed to save state` with a note that the state was written to `errored.tfstate`, and `Error releasing the state lock`. The stack is `failed` and its dependents are `blocked`.

**Why.** The session `configure-aws-credentials` assumes lasts one hour unless the workflow asks for longer, and a role chained from it, such as a provider's `assume_role` role, lasts at most one hour whatever is asked. Once the credentials expire, every later provider call fails, so resources created or changed since the last state write can exist without being in state. Terraform or OpenTofu cannot write the new state to S3 and writes it to `errored.tfstate` in the stack directory on the runner, which is lost when the job ends: neither the CLI nor the workflows keep it. It cannot release the state lock either, so the `<key>.tflock` object or the DynamoDB lock item stays held, and Stackorder never touches state locks.

**Fix.**

1. Release the stale state lock as in step 2 of [Runner died mid-apply](#force-state). The lock id is in the `Error releasing the state lock` message in the job log, and in the error of any later plan. In `on_merge` mode the run released its Stackorder locks when it ended, so another merge that changes the stack could apply it against the incomplete state: first [freeze applies](/operations/freezes) of the repository and check, as that page says, that none is still running, and lift the freeze once step 2 is done. In `before_merge` mode the pull request keeps its locks, so nothing else applies the stack meanwhile.
2. Reconcile the state with what the apply did. The job log names each resource it created or changed before the credentials expired; import those missing from state, or delete them, so the next apply does not try to create them again. Import with `terraform import` or `tofu import`, run as the `force-unlock` of step 1 with the job's backend configuration and workspace, and with the variables the job used, since the import evaluates the provider configuration: the stack's [var files](/configuration/instances#var-files) as `-var-file` options, and the `apply` values of its [`env`](/configuration/instances#env) and of the workflow's [`env`](/configuration/workflows#env) in the environment. Use the command rather than an `import` block, which changes the state only when an apply runs, so in `on_merge` mode the state would still be incomplete when the freeze is lifted.
3. Give the apply a longer session. From `stackorder/actions` v1.6.0, set [`aws-role-duration-seconds`](/configuration/instances#session-duration) for applies in `stackorder-run.yml`, such as `'{"apply": 10800}'`, and raise the apply role's `MaxSessionDuration` to at least that value, or the job fails to assume the role. When the provider's chained session expired, as with [one bootstrap role and a provider role per account](/configuration/instances#bootstrap-limits), a longer session does not help the provider: split the stack.
4. Apply again. In `before_merge` mode, once the change to `stackorder-run.yml` is on the default branch, which the server dispatches it from, re-plan the pull request, by pushing or commenting `stackorder plan`, and comment `stackorder apply` again; the pull request keeps its Stackorder locks meanwhile, as in [Apply failed in a wave](#apply-failed). In `on_merge` mode the pull request is merged, so it can no longer be planned and `stackorder apply` is refused: apply every stack the run left unapplied, wave by wave as the apply comment lists them, which is the failed stack, the stacks it blocked and the stacks of later waves still `planned`, since the run ended after the wave that failed. Use a [manual run](/reference/cli#apply) from a checkout of the default branch, `stackorder apply --local --stack <stack>`. The CLI applies the stack's own var files and `env`, but not what the workflow's [`env`](/configuration/workflows#env) input and secret gave the job, so set those values that the stack needs, such as `STACKORDER_BACKEND_CONFIG`, `TF_WORKSPACE`, `TF_VAR_` values and provider credentials, in your environment without writing secrets to disk, so the run reaches the same state the failed job wrote with the same configuration. A manual run uses your own credentials rather than the workflow's, so make sure they last as long as the apply.

## Lost webhooks {#lost-webhooks}

**Symptom.** A wave's jobs finished but the next wave did not start straight away, or a check stayed pending.

**Why.** GitHub delayed or dropped a webhook. The server does not depend on it: every minute it reconciles open dispatches with GitHub, resending dispatches GitHub never accepted and binding workflow runs by their `run-name`, and the CLI's result call is the source of truth. A run moves on within about a minute even with no webhooks at all.

A check can also stay `in_progress` on a run that has finished, because the server failed to update GitHub right after the run's last result: GitHub answered errors past the client's retries, the installation's rate limit ran out, or the server restarted in between. The run page already shows the final status. The same per-minute pass writes the checks, the apply comment and the sticky comment of such a run again once its last update is over a minute old, and retries every minute while GitHub keeps failing, so the check completes within a few minutes of GitHub recovering. [`stackorder_pending_renders`](/reference/metrics) counts the runs still waiting; it stays above zero while the installation's rate limit is exhausted, and the server logs `render finished run again` with the error at warn level. Runs of a suspended installation wait until it is unsuspended.

A comment-triggered apply can also wait before a wave because the server could not read its pull request. It reads the pull request before every wave and before it resends a dispatch, so that a close it missed stops the apply, and while GitHub keeps failing that read, during an outage or after the App lost access to the repository, it dispatches nothing more: the run stays `applying` with its locks held. The `dispatch_wave` job retries and then gives up, counted in [`stackorder_jobs_processed_total`](/reference/metrics) with `kind` `dispatch_wave` and `result` `error`, then `dead`, and the per-minute pass tries the wave again; the server logs each failure with an error naming the pull request, such as `runs: pull request acme/infra#42: ...`.

**Fix.** Usually none. If a comment command got no reaction, open the App's delivery log on GitHub. A delivery that failed can be redelivered; the server deduplicates by delivery id, so an event it already processed is not processed twice. Deliveries that fail the signature check point at a `GITHUB_WEBHOOK_SECRET` that does not match the App's. For an apply waiting on a pull request read, restore the read: check on GitHub that the App's installation still has access to the repository, with its pull request permission, and that GitHub is not degraded; the next pass after the read works dispatches the wave. To end the apply instead, close the pull request without merging: the close webhook [stops it](#locks-after-close) without reading the pull request, unless the close falls in the second the apply started. Releasing its locks with `stackorder unlock` does not end the run.

## Command ignored {#command-ignored}

The App adds an eyes reaction when it receives a command, and a rocket when it dispatches.

| What you see | Cause |
| --- | --- |
| No reaction | The command is in a review body, which GitHub gives no reactions, so look for the reply comment; the command is in a comment on the diff and the App is not subscribed to `pull_request_review_comment` (see [Events](/reference/github-app#events)); the webhook did not arrive (see above); the commenter has no push permission (audited as `command_ignored`); the commenter is a GitHub App account, such as `acme-deploy[bot]`, whose commands are not accepted (audited as `command_ignored` with the reason `bot sender`); the command is inside a code block or a quote; or the first two words of the line are not `stackorder` and a known verb |
| A comment asking to wait | More than 10 commands in a minute on this PR |
| Eyes, no rocket | The command was refused, or needed no dispatch (`help`, `unlock`); look for the reply comment |
| Rocket on an apply, no reply yet | The apply is still running, or a wave is waiting for an environment approval. The apply comment under the command shows the current wave and links each pending approval, and the run details page lists every stack. The App replies when the apply succeeds or fails. |
| Rocket, but no apply comment | Every stack of the apply was a no-op, so it finished before its first update and the reply is its only comment; GitHub refused the dispatch, and the reply says the apply could not start (see the row below); or GitHub refused the comment, logged as `update github for run`, and the next update of the run posts it. A running apply whose comment was deleted, or whose comment the App can no longer edit after the App was replaced, is posted again on the next update; only a finished run keeps no comment. |
| Rocket, nothing in Actions | Check that `.github/workflows/stackorder-run.yml` exists on the default branch and declares the inputs `run_id`, `mode`, `wave`, `sha` and `stacks`. A dispatch GitHub refuses is recorded as a warning on the run that names its stack count and input size; one whose inputs pass GitHub's 65,535-character limit says so instead (see [Large repositories](/configuration/workflows#large-repositories)). |

The command is the first line whose first word is `stackorder` and second word a known verb, both case insensitive.

## Renamed, transferred or recreated repository {#renamed-repo}

The server knows a repository by its GitHub id, which a rename or a transfer keeps.

**What the server follows by itself.**

- A rename. The first webhook, comment command or runner call that carries the new name, or the App's `repository` event (`renamed`), has the server read the repository's current name back from GitHub by its id and record it. These never take the name from the delivery or token itself, so one sent before a later rename does not restore the old name; only the installation deliveries that list repositories and the daily sync record the name they list. Runner tokens are matched by their `repository_id` claim, so plan, apply, drift and graph calls keep working under the new name. Pages and API paths under the old name answer `404` from then on.
- A transfer. The new installation's `installation_repositories` `added` delivery, the `repository` event (`transferred`), or the first other webhook or comment command the new installation delivers, moves the repository to that installation with its configuration, graph, runs, locks and drift history. A `removed` delivery from the old installation does not delete a repository the server already recorded under the new one. When the `removed` delivery is processed first, the repository is forgotten as any removal forgets it, and the `added` delivery records it again with no history. Who can see it in the web UI and the API then follows the new owner account.
- A repository deleted and created again under the same name. The new repository has a new id, so the server never uses the deleted repository's configuration, graph or locks for it. Its webhooks are ignored and its runner calls are refused with `403 repository_id "…" is not the id of acme/infra` until it is installed: the `installation_repositories` `added` delivery or the [daily sync](/reference/github-app#install-flow) records it, and moves the deleted repository aside as `acme/infra~<id>` until the deletion is seen.

Without the `repository` event, which an App created before the server subscribed to it must have turned on (see [Events](/reference/github-app#events)), the other deliveries and the daily sync still record a rename or transfer.

**What you still change by hand.** These name the repository and do not follow it:

- Cross-repository `depends_on` entries, `readers` entries and git module sources in other repositories that name it, as `acme/infra//stacks/prod/vpc` or `git::https://github.com/acme/infra.git`. See [Cross-repo dependencies](/configuration/cross-repo) and [Readers](/configuration/outputs#readers). A cross-repository dependency also needs both repositories under the same installation, so a transfer to another account breaks it.
- [`STACKORDER_STATE_BUCKETS`](/reference/server-configuration#variables) entries `owner/repo=bucket/prefix`, and the `shared_outputs_state` repositories of the [Terraform module](/operations/deploy-aws#shared-outputs) that set them.
- The AWS [trust policies](/operations/security-hardening#trust-policies) of the repository's roles, whose `sub` names it. A repository renamed or transferred after July 15, 2026 also switches to [immutable subjects](/operations/security-hardening#immutable-subjects).

Removing a repository from the App installation, or deleting it, still deletes its history on the server.

## Dependency cycle {#cycle}

**Symptom.** `stackorder/resolve` failed, and its output spells out the stacks that form a cycle.

**Fix.** Remove one `depends_on` entry in the cycle. If an inferred `reads_state` edge closes the cycle, suppress it with `ignore_inferred` in the reading stack's `.stackorder.yaml`. Check locally with `stackorder graph`.

## Syntax error in a scanned file {#scan-syntax}

**Symptom.** The `resolve` job of the plan workflow failed with one error annotation that starts with `scanning` and lists each syntax error as `file:line: summary`. Nothing was planned.

**Why.** A Terraform or OpenTofu file the scan reads, or a `backend_config` file, does not parse. A syntax error can hide the block that makes a directory a stack or creates an edge, so the scan builds no graph; see [Stacks](/guide/concepts#stacks) for the files it reads.

**Fix.** Fix the file and push. Move a template that is not meant to parse out of the scanned paths. `stackorder validate` reports each syntax error locally with its line and column.

## `stackorder/plan` never appears {#plan-missing}

**Symptom.** The `resolve` job of the plan workflow failed and its `plan` jobs were skipped. `stackorder/resolve` failed as `Resolve failed`, or the required `stackorder/plan` check shows `Expected — Waiting for status to be reported`.

**Why.** Only the server reports `stackorder/plan`, and it hears of a head commit from the resolve job. When that job fails before the server resolves the commit:

- **The CLI ran and reached the server.** An invalid `stackorder.yaml` or `.stackorder.yaml`, a [syntax error](#scan-syntax), a git error finding the base or the changed paths, or a refused graph upload. The CLI registers the plan run and reports the error to the server, which fails the run: `stackorder/resolve` fails with the error, `stackorder/plan` fails as `Run failed` with the warning `the resolve job failed: …`, and the sticky comment and the run page show it. `stackorder/apply` stays expected in `before_merge` mode, as after any failed plan.
- **The CLI ran but could not report.** The server is unreachable, refuses to register the run, as on `unauthorized` or `forbidden` ([OIDC rejected](#oidc)), or predates the report. The CLI creates a failed `stackorder/resolve` check with the job's `GITHUB_TOKEN`, naming the error and why it was not reported, and `stackorder/plan` stays expected: the CLI never creates that check, since a second `stackorder/plan` from another app would compete with the App's once the cause is fixed. Without `GITHUB_TOKEN` or `checks: write` it only warns in the job log.
- **The CLI never ran.** `actions/checkout` failed, or `stackorder/actions/setup` could not install the CLI. Nothing reaches the server or GitHub, so `stackorder/plan` stays expected and only the job log shows the cause.

A server error the CLI retries past its limit does not fail the run: the job plans [unconfirmed](#unconfirmed), and the run it registered is closed when its workflow run ends ([Plan job ended without reporting](#plan-unreported)).

**Fix.** Read the `resolve` job's log; its error annotation names the cause. Fix it and push, or, when the cause was outside the repository, such as the server or the App installation, re-run the workflow run. The new attempt registers a new plan run, whose checks replace the failed ones. Commenting `stackorder plan` does not help, because the server has no graph of the head commit.

## Too many changed files to plan {#plan-too-many-files}

**Symptom.** A bare `stackorder plan` comment, or a re-run of the `stackorder/plan` check, is refused with "This pull request changes 4210 files, but GitHub's API lists only 3000 of them".

**Why.** When no stack of the head commit has been planned yet, for example because the workflow's plan failed before it planned any stack, the server works out the affected stacks from the files GitHub lists for the pull request. GitHub lists at most 3000, so for a larger pull request, such as a provider upgrade that rewrites every `.terraform.lock.hcl`, the server cannot tell which stacks it affects and refuses rather than plan a subset.

**Fix.** Push a commit so the workflow plans the pull request: it reads the changes with git, which has no such limit. Or name the stacks to plan, such as `stackorder plan stacks/prod/vpc stacks/prod/eks`.

## Too many stacks for one matrix {#too-many-stacks}

**Symptom.** The `resolve` job of a pull request failed, and `stackorder/resolve`, `stackorder/plan` and the sticky comment say the commit "affects 300 stacks, more than the 256 jobs GitHub Actions runs from one matrix".

**Why.** The plan workflow plans the affected stacks as one matrix, and GitHub generates at most 256 jobs from a matrix. A change to a module that hundreds of stacks use goes past that, so the server fails the plan run rather than hand the `plan` job a matrix GitHub refuses to expand. The run keeps the commit's graph and its affected stacks, so the server can plan them without listing the pull request's files again.

**Fix.** Comment `stackorder plan`. The server plans every affected stack through `stackorder-run.yml`, split into dispatches of at most 256 stacks, and reports them on the `stackorder/plan` checks and the sticky comment. Until every refused stack has a plan, `stackorder/plan` stays failed and apply gate layer 3 refuses an apply of the whole pull request, by comment or on merge; `stackorder plan <key>…` for some of them does not clear it. `stackorder/resolve` keeps the refusal, because it reports the plan workflow's resolution, which the comment does not repeat; require `stackorder/plan`, not `stackorder/resolve`, in branch protection. Or split the pull request so each part affects fewer stacks. See [Large repositories](/configuration/workflows#large-repositories).

## Plan already running {#plan-running}

**Symptom.** `stackorder plan`, or a re-run of a `stackorder/plan` check, is refused with "A plan of `stacks/prod/vpc` for abc1234 is already running (run `…`); wait for it to finish, or push a new commit", `POST /v1/runs/{id}/rerun` answers `409 conflict` with that reason, or is refused with "A plan of abc1234 is already running (run `…`) and has not resolved its stacks yet", or a new plan run carries the warning "stacks/prod/vpc was not planned again: its plan for abc1234 is still running in run …".

**Why.** A stack is planned once at a time for each head commit. While its plan, from the pull request's workflow or from an earlier `stackorder plan`, is `pending` or `planning`, another plan would spend the runner time again, hide the finished plans behind its own pending rows until it ends, and, queued in the stack's `stackorder-stack-<key>` concurrency group, cancel a plan job already pending there and leave the stack `unknown`. A request that also names stacks not being planned plans those and leaves the others out. While the pull request's workflow has started a plan of the head commit but not yet resolved which stacks it plans, every plan request waits for it.

**Fix.** Wait for the running plan to finish, then ask again if you still need a new plan, for instance to pick up a state change made outside Stackorder; a stack whose plan ended `planned`, `failed` or `unknown` is planned again at once. Pushing a new commit plans it afresh. A stack stuck in `planning` because its job was lost becomes `unknown` once its workflow run completes, or once the per-minute reconcile finds the workflow run [ended without reporting](#plan-unreported) or [lost](#lost-webhooks), and can then be planned again. A plan the server created but never dispatched, as after a restart, is closed by the reconcile two minutes after it was created, with its stacks `unknown` and the warning "the server stopped before dispatching this plan; ask for it again".

## Plans invalidated by a push {#head-sha}

**Symptom.** `stackorder apply` is refused right after a push.

**Why.** Plans belong to a head SHA. A new push invalidates them, supersedes the run, and re-plans.

**Fix.** Wait for the new plans, then comment `stackorder apply` again.

## Saved plan is stale {#stale-plan}

**Symptom.** `stackorder apply` is refused at layer 3 with "applied by #41 … after this plan started", or the `stackorder/plan` check of a stack says "Stale: applied by #41". An apply job that started before this check existed failed with `Saved plan is stale`.

**Why.** Another pull request, an `on_merge` apply of another merge or a manual run applied the stack after this pull request's plan of it started. The saved plan was made against the state before that apply, so Terraform and OpenTofu refuse it, and a re-plan of a branch without the other change could undo it. See [stale plans](/guide/how-it-works#stale-plans).

**Fix.** Update the branch from the default branch if it does not contain the other change; the push re-plans. Otherwise comment the `stackorder plan` command the refusal, the stack's check or the sticky comment names, review the new plan, and apply again. When a stack key holds a comma, whitespace or a backtick, they name a bare `stackorder plan`, which plans every stack again.

When the refusal came after the merge, in `on_merge` mode, the pull request can no longer be planned or applied, and the refused apply dispatched nothing, so none of its change is applied, not only the stale stacks. Apply each stack it changed, wave by wave as the `stackorder/plan` check lists them, with a [manual run](/reference/cli#apply) from an up-to-date checkout of the default branch, which plans afresh: `stackorder apply --local --stack <stack>`, with `STACKORDER_SERVER_URL` and an API key that is not read-only in `STACKORDER_API_KEY`.

## Plan changed after an earlier wave {#replan-after}

**Symptom.** An apply job in a later wave failed with exit 3 and "the plan of stacks/prod/eks changed after stacks/prod/vpc applied and changed outputs". The stack's `stackorder/apply` check shows a new plan; its dependents are `blocked`.

**Why.** A stack earlier in the run, or applied by an earlier apply of the commit, changed outputs this stack reads, so its apply job [planned it again](/guide/how-it-works#waves) after that stack applied. The new plan differs from the one reviewed, or the reviewed plan file was not available to compare it with, so nothing was applied to the stack.

**Fix.** Comment `stackorder plan`, review the new plans, and comment `stackorder apply`; the stacks already applied are not applied again. Applying again without a new plan refuses the stack again. In `on_merge` mode, the refusal also stopped every later wave of the apply, including stacks that do not depend on the refused one: after reviewing the new plan, apply every stack the apply left `planned` or `blocked`, wave by wave as the apply comment lists them, with a [manual run](/reference/cli#apply) from the default branch, `stackorder apply --local --stack <stack>`.

## Apply misses a file the plan wrote {#plan-files}

**Symptom.** The plan and the pull request comment look right, but the apply job fails on a file: the provider cannot open `build/handler.zip` that an `archive_file` data source built, or Terraform or OpenTofu refuses the saved plan because the provider dependency selections differ from those the plan recorded. The stack is `failed` and its dependents in later waves are `blocked`.

**Why.** With `apply.from_plan: true`, the apply job runs on a fresh runner with a fresh checkout and applies the saved plan, which does not read data sources again. Of the files the plan job wrote, only those the stack lists in `apply.plan_files` and its untracked lock file reach the apply job, and only with a CLI of v0.8.0 or later and a `plan` action of v1.4.0 or later; earlier releases pass the plan file alone. A git-ignored file that does not travel is missing, and a stack with no committed `.terraform.lock.hcl` gets a new one from the apply job's `init`, which can select a provider release published after the plan.

**Fix.** List the files in the stack's [`apply.plan_files`](/configuration/stack-yaml#plan-files):

```yaml
apply:
  plan_files: [build/*.zip]
```

The lock file needs no entry. Upgrade the CLI and the [`plan` action](/reference/actions#plan) if they are older than that. Then comment `stackorder plan`, review the new plan and apply again; the plan job writes the files to `<artifact>.tgz`, which the `plan` action uploads in the plan's artifact and `stackorder apply` restores before `init`. Committing the lock file, with checksums for every platform that runs `init`, remains the better fix for the second case, since it also lets the [provider plugin cache](/configuration/workflows#plugin-cache) serve the providers. Rebuilding the file in `pre-apply.sh` works only if it reproduces the file byte for byte, because the plan recorded its hash.

## Plan made by another tool version {#tool-version}

**Symptom.** An apply job failed with exit 3 and "the plan of stacks/prod/vpc was made with terraform 1.9.5 but this job runs terraform 1.9.6, and a saved plan can only be applied by the version that made it". Or, for a plan recorded before the server recorded tool versions, Terraform or OpenTofu itself failed the apply: the plan file was created by another version, and "plan files cannot be transferred between different Terraform versions". The stack is `failed` and its dependents are `blocked`.

**Why.** The apply job ran another tool or version than the plan job that wrote the saved plan, and neither tool applies such a plan. The server dispatches each apply with the exact version that made its plan, so the refusal comes from a workflow that installs the tool itself, or ignores `matrix.tool_version`, or sets `STACKORDER_TOOL` to the other tool. The tool's own error comes from a plan an older server recorded without its version: with a floating `tool_version` or `tool-version`, such as the default `latest`, its apply installed a release published after the plan. See [Tool version](/guide/how-it-works#tool-version).

**Fix.** Make the apply job install `matrix.tool_version` of its matrix entry. Then comment `stackorder plan`, review the new plan and comment `stackorder apply`; the stacks already applied are not applied again. Pin an exact version, such as `tool_version: "1.10.6"` in `stackorder.yaml`, so plans are reproducible. In `on_merge` mode the pull request can no longer be planned: apply each stack the apply left `planned`, `failed` or `blocked`, wave by wave as the apply comment lists them, with a [manual run](/reference/cli#apply) from the default branch, `stackorder apply --local --stack <stack>`, which plans afresh.

## Expired plan artifacts {#artifact-expired}

**Symptom.** An apply re-planned instead of using the saved plan, then refused.

**Why.** With `apply.from_plan: true`, the CLI applies the saved plan file. When the artifact has expired it re-plans, and refuses unless the new plan touches the same resource addresses as the recorded one.

**Fix.** Re-plan the PR (push or comment `stackorder plan`), review the new plan, and apply again. The reusable `plan.yml` keeps plan artifacts for 5 days, so an apply requested later than that always meets an expired artifact; the repository's artifact retention setting cannot extend it.

## Plan job failed after reporting {#plan-job-failed}

**Symptom.** A stack's `stackorder/plan: <key>` check shows a plan but fails with "the plan job ended (failure) after it reported the plan, so the plan artifact may not have been uploaded", or `stackorder apply` is refused at layer 3 with "the plan did not succeed", "the plan job in workflow run 123 has not finished; wait for it to succeed and try again", "the plan job in workflow run 123 ended (failure) after it reported the plan", "job `Terraform validation` of workflow run 123 is named after no stack, so it may be the plan job, and it ended (failure)", "the plan artifact is missing from workflow run 123: the plan job has not uploaded it, or it was deleted" or "workflow run 123 that made the plan no longer exists, and its plan artifact went with it".

**Why.** `stackorder plan` reports the plan to the server before the `plan` action uploads the plan file, so a job can report a good plan and still fail afterwards: the artifact storage quota is used up, the artifact service has an error, the job is cancelled, or a step the workflow runs after the `plan` action fails. When such a job ends without success, the server marks its stack `failed`; a skipped job named after the stack ran no step, so it is another job and leaves the plan alone. The apply gate also looks up the plan job of each stack and refuses the stack until that job has succeeded, which covers a job still running steps after its report and a lost `workflow_job` delivery that would have failed the stack. The server finds a stack's job by its name, as for [`workflow_job` events](/reference/github-app#events); since a job named after the stack, such as a matrix lint job, need not be the one that reported its plan, the gate also refuses every stack of the run until each job of the run that is named after no stack, as with a hand-built job given its own `name`, has succeeded or been skipped, and a failure of such a job does not mark the stack `failed`. An unrelated job that fails in the plan's workflow run therefore blocks the apply until the stack is planned again in a workflow run where that job succeeds. With `apply.from_plan: true`, the gate also checks that the plan's workflow run lists the artifact the stack reported, so a plan whose artifact was never uploaded, or was deleted with or without its workflow run, is refused rather than planned again at apply time, where `post-plan.sh` and the policy checks would never see the new plan. This also covers a workflow that passes `upload-artifact: 'false'`.

**Fix.** Find the failed step in the plan job, which the check links, and fix its cause, such as freeing artifact storage under the repository's or organisation's **Actions** settings. Then comment `stackorder plan`, push, or re-run all jobs of the workflow run, review the new plan, and apply again. Re-running only the failed job does not replace the plan, because the results of a finished plan run are final. If the plan job had not finished, wait for it to succeed and apply again. In `on_merge` mode the merge is the apply, so a merge made while the plan job was still running after its report is refused and applies none of its stacks: apply each with a [manual run](/reference/cli#apply) from the default branch, `stackorder apply --local --stack <stack>`, and wait for the plan's workflow run to finish before merging, since the `stackorder/plan` check turns green when the plans are reported. A job reports no id of its own, so the server cannot tell a plan job from another job of the same workflow run named after the stack: when such a job, as a matrix lint job given the stack's key in its `name`, fails, the stack is marked `failed` even if its plan job succeeded. Give such jobs a name that holds no stack key, or plan again once they pass.

## OIDC rejected {#oidc}

**Symptom.** A job log shows the server answering `unauthorized` or `forbidden`.

| Cause | Answer | Fix |
| --- | --- | --- |
| The job has no `id-token: write` | The CLI cannot get a token | Grant it on the job that calls the reusable workflow. A called workflow cannot widen its caller's permissions. |
| Wrong audience | `401` | The CLI requests the `server-url` it was given as audience, with any trailing slash removed; it must equal `STACKORDER_OIDC_AUDIENCE`, which defaults to `STACKORDER_BASE_URL` without a trailing slash. |
| Token too old, or reused | `401` | Tokens issued more than 10 minutes ago and tokens already seen are refused. The CLI requests a new one for every call, so this points at a clock problem or a replay. |
| Repository unknown or suspended | `403` | Install the App on the repository, or unsuspend the installation. The server learns installations from webhooks, at start-up and daily. The server finds the repository by the token's `repository_id`, so a renamed repository needs nothing; `repository_id "…" is not the id of …` means the repository was deleted and created again under that name, and `repository_id "…" is the id of …, not …` that GitHub does not give the repository the token's name through the installation the server has it under: either the token was issued before a rename or transfer, so run the job again, or the repository was transferred and the server has not recorded the receiving installation yet, so check that the App is installed on the new owner account and wait for its `repository` or `installation_repositories` delivery or the daily sync before running the job again; see [Renamed, transferred or recreated repository](#renamed-repo). |
| `job_workflow_ref` does not match | `403` | With `STACKORDER_REQUIRED_WORKFLOW_REF` set, only the pinned reusable workflows can register runs and post results. |
| Wrong environment | `403` | A dispatched apply job must run under the stack's environment, and a plan or drift job under `default`. |
| Re-running a completed workflow run | `403` | A re-run of a workflow run whose dispatch already completed is refused. Start a new run: push, comment `stackorder plan` or `stackorder apply`. |
| A superseded run | `409 superseded` | A newer commit replaced the run; its jobs' results are refused. |
| A finished plan run | `409 conflict` | Once a pull request's plan run is `planned` or `failed`, its `pull_request` jobs can no longer post results or check verdicts. Post verdicts from a `post-plan.sh` hook, before the result. "Re-run failed jobs" reports to the finished run; re-run all jobs, push or comment `stackorder plan` to plan again. |
| Fork pull request | | Forks get no `id-token` permission. Stackorder posts a neutral check and runs nothing. |

## Shared outputs refused {#shared-outputs}

**Symptom.** A plan or apply fails at a `data` or `ephemeral` `stackorder_outputs` block, with an error code from the server. See [Shared outputs](/configuration/outputs).

The reading stack is the consumer and the stack it names is the producer. Refusals of the caller, the run, the producer or its policy, `producer_unapplied` and `state_location_unknown` included, and a state location that no grant of the producer's repository covers, `state_bucket_not_allowed`, are in the audit log as `outputs_refused`, with the code as `details.reason`. `outputs_disabled` and the other codes of the state read are not.

| Code | Cause | Fix |
| --- | --- | --- |
| `outputs_disabled` (404) | The server reads no state: `STACKORDER_STATE_BUCKETS` is not set. | Set it to `owner/repo=bucket/prefix` entries for the buckets and prefixes that hold each producer repository's state, with `shared_outputs_state` in the [Terraform module](/operations/deploy-aws#shared-outputs), and restart the server. |
| `outputs_not_shared` (403) | The producer's default-branch `outputs.readers` does not list the consumer, or the producer's `outputs` configuration does not parse or render. | Add the consumer's key, or a pattern that matches it, to `outputs.readers` in the producer's `.stackorder.yaml`, its instance override or `stackorder.yaml`, and merge it: a pull request's copy does not count. Check that a more specific level does not set its own `readers`, such as `readers: []`. An instance needs its suffix, as in `stacks/prod/apps:blue` or `stacks/prod/apps:*`. |
| `not_found` (404) | The producer is not a stack its repository's default branch still has: `stackorder.yaml` does not discover its directory, the directory was deleted on the default branch, or the instance is no longer declared, or no longer has its var file. Or the key or repository is misspelled, or the repository is suspended or in another installation. For a consumer in another repository, also a producer that does not list it, or whose `outputs` configuration does not resolve. | Check the `stack` attribute, and merge the producer before reading it: a pull request that adds the producer gets `producer_unapplied` instead, see below. Check that `stackorder.yaml` on the default branch discovers it and that the instance is declared there, or has its var file. List a consumer of another repository with its repository, as `acme/infra//stacks/prod/eks`. Both repositories must be covered by the same App installation. |
| `producer_unapplied` (409) | The producer is a stack of the consumer's own pull request that reads cannot find yet: the pull request adds it, or adds its instance, so the default branch does not have it, or the default branch has it, it has never been applied, so no apply has reported where its state is, and the pull request plans it. The pull request cannot pass the apply gate while the consumer fails to plan. | Split the change, as in [A producer and its consumer in one pull request](/configuration/outputs#same-pull-request): first a pull request with the producer, the consumer under its `outputs.readers` and no read of it, applied and merged; then a pull request with the read. When the default branch already has the producer and `apply.mode` is `before_merge`, comment `stackorder apply` with the producer's key, then plan the consumer again. When its plan changes nothing and an apply records it `noop`, as `apply.skip_empty_plans` does, no job reports its state: let a [drift check](/configuration/drift) of the producer locate it, setting `drift.schedule` on the default branch if the repository has none, then plan the consumer again. |
| `state_location_unknown` (409) | No apply or drift job of the producer has reported where its state is: none has run on a CLI that reports it, the producer's backend is not `s3` with a bucket and a key, so no job reports its state object, or the last object reported lay outside the entries of `STACKORDER_STATE_BUCKETS` for the producer's repository, which the server does not record: it clears the location it had, logs the object at `warn` level, and says so in the message. | Run an apply or drift job of the producer with a CLI that reports the state object: its next apply, a scheduled [drift check](/configuration/drift), which records the location without changing anything, or `stackorder apply --local`. A producer whose backend is not `s3` cannot share its outputs. If the server logged the object as not granted, first add an entry for the producer's repository that covers it, then run one of those jobs. |
| `state_bucket_not_allowed` (403) | The producer's recorded state object is outside every entry of `STACKORDER_STATE_BUCKETS` granted to the producer's repository or to `*`. The server records only a location the entries cover, so the entries or the repository's name changed since, or shared outputs were off when it was recorded: its bucket or key is not listed, the location is granted to another repository, or the key only starts like a prefix without being under it, as `stacks/production/` for `stacks/prod`. The server logs the repository, the stack, the bucket and the key at `warn` level. | Add an entry for the producer's repository, `owner/repo=bucket/prefix`, whose bucket and prefix cover the key, to `STACKORDER_STATE_BUCKETS`, and grant the server read access to it. If the location belongs to another repository's state, the producer's backend is pointed at the wrong object: fix the backend and run an apply or drift job of the producer. |
| `state_access_denied` (403) | S3, or KMS through S3, refused the server's credentials, or STS refused to let the server assume `STACKORDER_STATE_ROLE_ARN`. Without `s3:ListBucket` on the prefix, S3 answers a request for a missing object this way too. | Grant `s3:GetObject` on the objects, `s3:ListBucket` limited to the prefix and `kms:Decrypt` on the bucket's KMS key to the task role, or to `STACKORDER_STATE_ROLE_ARN`; a bucket or key in another account must also allow that role in its policy. With a role, check that its trust policy admits the server's task role and that the task role has `sts:AssumeRole` on it, which the module grants with `shared_outputs_role_arn`. When the trust policy requires an external ID, set `STACKORDER_STATE_EXTERNAL_ID` (`shared_outputs_external_id`) to the value its `sts:ExternalId` condition expects. With the `s3:ListBucket` grant in place, a missing object answers `state_not_found` instead, which tells the two causes apart. |
| `state_not_found` (404) | The object, or its bucket, does not exist where the producer's last apply or drift job found it: the backend key changed, or the state was moved or deleted. | Run an apply or drift job of the producer so that it reports where its state is now. |
| `state_encrypted` (422) | OpenTofu encrypts the producer's state. | The server never decrypts state, so shared outputs cannot read this stack; keep `terraform_remote_state` for it. |
| `state_unsupported` (422) | The producer's state has a format version other than 4. | Apply the producer with a Terraform or OpenTofu release that writes version 4 state. |
| `state_too_large` (422) | More than 64 MiB of the state precede its outputs, or the outputs, or a single string or number before them, exceed 4 MiB. | Move large values out of the producer's outputs, or split the stack. |
| `state_unreadable` (422) | The object is not valid state JSON, its recorded region is not a valid region, or S3 refused the request for another reason. | Check that the object is the producer's state and that its backend's `region` is right, then run an apply or drift job of the producer. |
| `unavailable` (503) | S3 throttled the read or answered with a server error, the read waited more than 20 s for one of the server's 4 read slots, or it did not finish within 30 s of getting one. Or the server could not write the read's `outputs_read` audit row, so it served nothing. | Retry. The server logs the S3 error, never state content. For the audit row, it logs `record audit` at `error` level with the database error: check the database, then retry. |
| `forbidden` (403) | The token does not prove the consumer: the run id or the stack key is missing or wrong, the stack is not one of the run's, its job already reported, or a dispatched job's stack has not been dispatched. | Read from the consumer's own Stackorder plan, apply or drift job, where the CLI sets `STACKORDER_RUN_ID` and `STACKORDER_STACK`. |
| `conflict` (409), `superseded` (409) | The run finished, a pull request's plan run is already `planned`, or a newer commit superseded the run. | Plan again: push, or comment `stackorder plan`. |

## Server start-up {#server-start}

| Symptom | Cause |
| --- | --- |
| The server exits at start | The log lists every invalid variable: `DATABASE_URL` or `STACKORDER_BASE_URL` missing, only some of the three `GITHUB_APP_*` variables set, a malformed private key, `STACKORDER_ARTIFACT_PREFIX` without a bucket or longer than 255 bytes, an entry of `STACKORDER_STATE_BUCKETS` without a repository or a valid bucket name, or with a `.` or `..` segment in its prefix, a `STACKORDER_STATE_ROLE_ARN` that is not a role ARN or is set without `STACKORDER_STATE_BUCKETS`, a bad duration or pattern. Or the database cannot be reached or migrated. |
| The server exits at start saying the schema is `dirty` at a version | A migration failed on an earlier start or `migrate` run and left the schema marked unfinished. The server refuses to start a half-migrated database. See [Recover from a dirty migration](#dirty-migration). |
| Only `/setup`, `/healthz` and `/readyz` respond | Setup mode: the GitHub App variables are not set. |
| `/setup` answers `403` "Setup needs the setup token" | `/setup` needs the one-time [setup token](/reference/server-configuration#setup-token). Open the `setup_url` from the server's log, in the same browser for the whole setup. A generated token changes at every start, so take the latest line; with two instances, each has its own token. With `STACKORDER_LOG_LEVEL=error` the line is not logged: use `info` or `warn`, or set `STACKORDER_SETUP_TOKEN`. |
| `/setup` says the server already has a GitHub App, but it runs in setup mode | An App was already created with this start's token. Restart the server with that App's credentials; if they were lost, delete the App in its GitHub settings and restart the server for a new token. |
| `/healthz` passes, `/readyz` fails with `the server is starting` | The instance is waiting for the migration lock, held by another instance or a `migrate` run, is applying the migration the message names, or, with `migrations are done; setting up`, has finished them and is building its components. Every other request answers `503` until it is done. Let it finish: a migration killed part way leaves the schema [dirty](#dirty-migration). |
| `/healthz` passes, `/readyz` fails | The database is unreachable. |
| Everyone was signed out | `STACKORDER_SESSION_KEY` changed, or differs between instances. |

## Recover from a dirty migration {#dirty-migration}

**Symptom.** A server exits at start, or `stackorder-server migrate` exits `1`, with an error like:

```text
schema is dirty at version 7: a previous migration did not finish and left the schema marked unfinished
```

`stackorder-server migrate --status` prints `dirty=true` and exits `1`.

**Why.** Migrations record their progress in a `schema_migrations` table: version `N` is marked *dirty* before migration `N` runs and the flag is cleared when it finishes. A migration that fails — a statement errored, or the process was killed mid-migration — leaves the flag set. Every later migration and every server start then refuse the database until the flag is cleared, so a half-migrated schema is never served.

**What state the database is in.** Each migration file runs in a single transaction. A migration that fails rolls its own changes back, so the schema is left at the version *before* the one that failed, and only the dirty flag remains. Confirm nothing from the failed migration survived before clearing the flag; a migration killed by a crash rolls back the same way.

**Fix.**

1. **Take a backup** (or a snapshot) before touching the database.
2. **Read the error for the dirty version `N`** and find migration `N` in the server's logs or the release notes to see what it was doing.
3. **Check the schema.** Because migration `N` runs in one transaction, a failed `N` leaves the schema at version `N-1`, with none of `N`'s objects present. Verify that is so — look for the tables, columns or indexes `N` would have added — and, if a crash left anything behind, drop it so the schema matches version `N-1` exactly.
4. **Record the recovered version and clear the flag** with the new image's `migrate --force`, against the same database:

   ```sh
   docker run --rm -e DATABASE_URL="$DATABASE_URL" \
     ghcr.io/stackorder/stackorder:X.Y.Z migrate --force N-1
   ```

   Pass the version the schema is actually at. After a rolled-back migration `N` that is `N-1`; `migrate --force 0` records "no migration applied", for a failed first migration. Force version `N` itself **only** if you finished migration `N` by hand instead of reverting it. `--force` changes nothing but the bookkeeping row, and refuses a database that is not dirty.
5. **Migrate the rest** and start the server:

   ```sh
   docker run --rm -e DATABASE_URL="$DATABASE_URL" \
     ghcr.io/stackorder/stackorder:X.Y.Z migrate
   ```

   With `--force N-1`, this re-applies migration `N` and any later ones; `migrate --status` should then print `dirty=false` and the current version. Start the server as usual.

Fix the cause of the original failure — commonly data the migration could not transform, or a disk or connection lost mid-run — before the next attempt, or `N` fails and marks the schema dirty again.
