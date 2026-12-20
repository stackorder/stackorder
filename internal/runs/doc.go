// Package runs is the run state machine of the stackorder server: it
// registers and resolves plan runs, records results, evaluates the apply
// gate, takes and releases orchestration locks, dispatches
// stackorder-run.yml wave by wave, supersedes stale plans, executes pull
// request comment commands, schedules drift checks, reconciles lost
// workflow_run webhooks, re-learns the App's installations, plans
// cross-repository dependents and serves stack outputs to their readers.
//
// # Runs
//
// A plan run belongs to one pull request head commit. The resolve job of
// stackorder-plan.yml creates it (CreateRun) and uploads the scanned graph
// (UploadGraph); each plan job reports its stack (RecordResult). A new head
// commit supersedes the plan runs of older commits. "stackorder plan" and
// check re-runs start further plan runs on the same commit, dispatched by
// the server; the stacks of every plan run of a head commit merge, newest
// row first, into the view the plan roll-up check, the sticky comment and
// the apply gate read. Such a plan leaves out the stacks still pending or
// planning in an unfinished plan run of the same pull request and commit,
// and is refused when none is left or while the pull request's own plan run
// of the commit has not resolved its stacks.
//
// An apply run is started by "stackorder apply" (before_merge), by the
// merge (on_merge) or by an API key (manual, run by the CLI itself). It
// copies the plans of the head commit, takes the locks of its stacks, and
// is dispatched one wave at a time: wave n+1 when every stack of wave n is
// terminal and none failed. A failed stack blocks its transitive
// dependents; the run then fails, and its locks stay held unless it was an
// on_merge or manual run. An apply run of a pull request gets one comment,
// posted when its first wave is dispatched and edited as it runs. Drift
// runs check one stack on the default branch head.
//
// # Shared outputs
//
// With a StateReader (WithStateReader), StackOutputs serves the root module
// outputs of a stack to the stacks its default branch lists under
// outputs.readers. The policy resolves as plan_output does, from the stored
// default-branch stackorder.yaml and the stack's .stackorder.yaml read at
// the commit that configuration was read at, never from a graph or a pull
// request, and the producer must be a stack the default branch still has at
// that commit; the state object is the one an apply or drift job last
// reported for the stack, never its backend, and is recorded and read only
// when a grant of the operator covers it for the stack's repository. A
// runner job reads as a stack of its run whose job has not reported yet,
// bound as for its results. Across repositories, which must share an
// installation, every refusal answers as if the stack did not exist. Values
// are never stored, cached or logged; the audit rows of reads and refusals
// hold counts and names only.
//
// # Consistency across workers and servers
//
// Every handler may run concurrently with others for the same run, on any
// server, and may be retried after a crash, so the package never relies on
// in-process state for correctness:
//
//   - State changes are single guarded statements: a stack row moves only
//     from the statuses a transition allows, a run's status only from the
//     statuses its target allows, and its wave only forward. Only the caller
//     whose guarded update succeeded performs the one-time effects of a
//     transition, such as the failure comment or releasing locks.
//   - A dispatch row is unique per (run, wave, environment, mode, chunk).
//     Only the caller that created it sends the workflow_dispatch call and
//     marks it sent; Reconcile resends dispatches left unsent by a crash,
//     and a duplicated workflow run is refused when its jobs try to bind.
//   - Find-or-create steps (the plan run of a commit, the drift run of an
//     hour, the apply of a merge, the execution of a comment) run in a
//     transaction holding an advisory lock on their identity; so does the
//     start of an apply, which a pull request runs one at a time, and the
//     start of a server plan of a pull request, which takes the lock of
//     the commit's plan run and checks again that no stack it plans is
//     still being planned.
//   - GitHub check runs, the sticky comment and the comment of an apply
//     run are rewritten from the current database state while holding an
//     advisory lock per pull request (per run outside pull requests), in a
//     transaction that also records the ids of created check runs and of
//     the apply run's comment. The last writer therefore always renders the
//     newest state, and a check run or an apply's comment is never created
//     twice; an apply's comment lost between its creation and the commit is
//     found again by its marker. A run entering planned or a terminal
//     status other than superseded is marked render-due in the same
//     statement, a render of such a run that meets a GitHub error marks it
//     again with the current time, a render of a marked run covers every
//     stack, and only a render that succeeds clears the mark it read, so
//     Reconcile renders a finished run again when its last render failed or
//     never ran, even though no further event reaches it.
//
// Re-delivered events and duplicated result posts find their work done and
// return nil. Timestamps stored by Postgres are compared with
// Config.Clock, which tests replace.
package runs
