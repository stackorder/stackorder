//go:build integration

package runs_test

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/runs"
	"github.com/stackorder/stackorder/internal/store"
	"github.com/stackorder/stackorder/internal/testutil/ghfake"
)

func (e *env) dispatchOf(key string) ghfake.Dispatch {
	e.t.Helper()
	for _, d := range e.gh.Dispatches() {
		if slices.Contains(entryKeys(entries(e.t, d)), key) {
			return d
		}
	}
	e.t.Fatalf("no dispatch carries %s", key)
	return ghfake.Dispatch{}
}

func (e *env) setJob(d ghfake.Dispatch, key, status string) {
	e.t.Helper()
	jobs := matrixJobs(d)
	for i, j := range jobs {
		if strings.Contains(j.Name, "("+key+", ") {
			jobs[i].Status = status
			e.gh.SetJobs(d.Repo, d.RunID, jobs)
			require.NoError(e.t, e.svc.HandleWorkflowJob(e.ctx, e.gh.WorkflowJobEvent(status, repoName, jobs[i])))
			return
		}
	}
	e.t.Fatalf("no job of %s in workflow run %d", key, d.RunID)
}

func (e *env) bind(d ghfake.Dispatch) {
	e.t.Helper()
	require.NoError(e.t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("requested", repoName, gh.WorkflowRun{ID: d.RunID})))
}

func (e *env) endWorkflowRun(d ghfake.Dispatch, conclusion string) {
	e.t.Helper()
	e.gh.CompleteWorkflowRun(repoName, d.RunID, conclusion)
	require.NoError(e.t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("completed", repoName, gh.WorkflowRun{ID: d.RunID})))
}

func (e *env) cancelJobs(d ghfake.Dispatch, started ...string) {
	e.t.Helper()
	jobs := matrixJobs(d)
	for i := range jobs {
		jobs[i].Status, jobs[i].Conclusion = gh.RunStatusCompleted, gh.ConclusionCancelled
		if slices.ContainsFunc(started, func(key string) bool { return strings.Contains(jobs[i].Name, "("+key+", ") }) {
			jobs[i].RunnerName = "runner-1"
		}
	}
	e.gh.SetJobs(d.Repo, d.RunID, jobs)
}

func (e *env) startedApply() v1.Run {
	e.t.Helper()
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	require.Len(e.t, e.gh.Dispatches(), 2, "wave 0 is dispatched")
	for _, d := range e.gh.Dispatches() {
		e.bind(d)
	}
	return e.applyRun(7)
}

func cancelledResult() v1.StackResult {
	return v1.StackResult{Mode: v1.ModeApply, Status: v1.ResultCancelled, ExitCode: 3}
}

func TestCancelCommandStopsAnApplyBeforeAnyJobStarted(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	require.Len(t, e.locks(), 4)

	e.comment(7, applier, "stackorder cancel")

	r := e.run(apply.ID)
	assert.Equal(t, v1.RunCancelled, r.Status)
	assert.Equal(t, applier, r.CancelledBy)
	assert.NotNil(t, r.FinishedAt)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackCancelled, staging: v1.StackCancelled, eks: v1.StackCancelled, apps: v1.StackCancelled},
		stackStatuses(r), "stacks whose job had not started are cancelled, not unknown")
	assert.Empty(t, e.gh.CancelledWorkflowRuns(repoName), "an apply's workflow runs are left to refuse on their own")
	assert.Empty(t, e.locks(), "a comment-triggered apply that reached no stack releases its locks")

	body := e.lastComment(7)
	assert.Contains(t, body, "**Apply cancelled** by @octocat in wave 0 of `"+headSHA[:7]+"`.")
	assert.Contains(t, body, "- Cancelled: `"+vpc+"`, `"+staging+"`, `"+eks+"`, `"+apps+"`")
	assert.Contains(t, body, "No apply of this pull request reached its stacks, so the run's orchestration locks were released.")
	assert.NotContains(t, body, "unknown")
	check := e.check(report.CheckApply)
	assert.Equal(t, gh.ConclusionCancelled, check.Conclusion)
	assert.Contains(t, check.Output.Title, "Cancelled by @octocat: 4 cancelled")
	assert.Equal(t, gh.ConclusionCancelled, e.check(report.StackCheckName(report.CheckApply, vpc)).Conclusion)
	assert.Contains(t, e.runComment(7, apply.ID).Body, "### Stackorder apply: cancelled")

	audit := e.audit("run_cancelled")
	require.Len(t, audit, 1)
	assert.Equal(t, applier, audit[0].Actor)
	assert.Len(t, e.audit("command"), 2, "the cancel command goes through the usual audit path, as the apply did")

	comments := len(e.comments(7))
	d := e.dispatchOf(vpc)
	_, err := e.svc.RecordResult(e.ctx, e.dispatchJob(d.RunID, "production"), apply.ID, vpc, cancelledResult())
	require.NoError(t, err, "a job that refused because the run was cancelled reports a duplicate")
	e.endWorkflowRun(d, gh.ConclusionFailure)
	e.endWorkflowRun(e.dispatchOf(staging), gh.ConclusionFailure)
	r = e.run(apply.ID)
	assert.Equal(t, v1.RunCancelled, r.Status)
	assert.Equal(t, v1.StackCancelled, stackStatuses(r)[vpc], "the refused jobs' failures change nothing")
	assert.Len(t, e.comments(7), comments, "the cancel is reported once")
	assert.Len(t, e.gh.Dispatches(), 2, "no later wave is dispatched")

	e.comment(7, applier, "stackorder cancel")
	assert.Contains(t, e.lastComment(7), "**Nothing to cancel.** No plan or apply of this pull request is in progress.")
	_, err = e.svc.CancelRun(e.ctx, applier, apply.ID, v1.CancelRunRequest{})
	require.ErrorIs(t, err, principal.ErrConflict, "a finished run cannot be cancelled again")
}

func TestCancelLetsApplyingStacksFinishAndKeepsTheLocks(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	e.setJob(prod, vpc, gh.RunStatusInProgress)
	e.setJob(stage, staging, gh.RunStatusInProgress)
	require.Equal(t, v1.StackApplying, stackStatuses(e.run(apply.ID))[vpc])

	out, err := e.svc.CancelRun(e.ctx, applier, apply.ID, v1.CancelRunRequest{})
	require.NoError(t, err)
	assert.Equal(t, v1.RunCancelled, out.Status)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplying, staging: v1.StackApplying, eks: v1.StackCancelled, apps: v1.StackCancelled},
		stackStatuses(*out))
	assert.Contains(t, e.lastComment(7), "**Cancelling the apply** of `"+headSHA[:7]+"` by @octocat. No further stack starts. 2 stacks already applying finish first")
	running := e.check(report.CheckApply)
	assert.Equal(t, gh.CheckRunInProgress, running.Status, "the apply check waits for the stacks still applying")
	assert.Equal(t, "Cancelled by @octocat: 2 stacks still applying", running.Output.Title)
	assert.Empty(t, e.gh.CancelledWorkflowRuns(repoName))

	_, err = e.svc.RecordResult(e.ctx, e.dispatchJob(prod.RunID, "production"), apply.ID, vpc, applyResult(true))
	require.NoError(t, err, "a stack applying when its run was cancelled still reports")
	_, err = e.svc.RecordResult(e.ctx, e.dispatchJob(stage.RunID, "staging"), apply.ID, staging, cancelledResult())
	require.NoError(t, err, "a job that refused to apply reports its stack cancelled")

	r := e.run(apply.ID)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, staging: v1.StackCancelled, eks: v1.StackCancelled, apps: v1.StackCancelled},
		stackStatuses(r))
	body := e.lastComment(7)
	assert.Contains(t, body, "**Apply cancelled** by @octocat in wave 0")
	assert.Contains(t, body, "- Applied: `"+vpc+"`")
	assert.Contains(t, body, "- Cancelled: `"+staging+"`, `"+eks+"`, `"+apps+"`")
	assert.Contains(t, body, "The orchestration locks stay held")
	assert.Len(t, e.locks(), 4, "locks stay held once a stack of the pull request was applied")
	check := e.check(report.CheckApply)
	assert.Equal(t, gh.ConclusionCancelled, check.Conclusion)
	assert.Contains(t, check.Output.Title, "Cancelled by @octocat: 1 applied, 3 cancelled")
	assert.Len(t, e.gh.Dispatches(), 2, "no later wave is dispatched")
}

func TestCancelledResultIsRefusedForARunThatWasNotCancelled(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod := e.dispatchOf(vpc)
	e.setJob(prod, vpc, gh.RunStatusInProgress)

	_, err := e.svc.RecordResult(e.ctx, e.dispatchJob(prod.RunID, "production"), apply.ID, vpc, cancelledResult())
	require.ErrorIs(t, err, principal.ErrConflict)
	assert.Equal(t, v1.StackApplying, stackStatuses(e.run(apply.ID))[vpc])
}

func TestCancelMovesStacksWhoseJobIsStillQueuedToCancelled(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	e.setJob(prod, vpc, gh.RunStatusInProgress)
	e.gh.SetJobs(repoName, prod.RunID, matrixJobs(prod))
	e.gh.SetJobs(repoName, stage.RunID, matrixJobs(stage))

	out, err := e.svc.CancelRun(e.ctx, applier, apply.ID, v1.CancelRunRequest{})
	require.NoError(t, err)
	assert.Equal(t, v1.StackCancelled, stackStatuses(*out)[staging], "a job GitHub still lists as queued has not started applying")
	assert.Equal(t, v1.StackApplying, stackStatuses(*out)[vpc], "a queued listing of a job GitHub reported in progress is stale")
}

func TestCancelLeavesAStackWhoseJobAwaitsADeploymentReview(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod := e.dispatchOf(vpc)
	e.setJob(prod, vpc, gh.RunStatusWaiting)

	out, err := e.svc.CancelRun(e.ctx, applier, apply.ID, v1.CancelRunRequest{})
	require.NoError(t, err)
	assert.Equal(t, v1.StackApplying, stackStatuses(*out)[vpc], "the job reports, or its workflow run ends, once the review ends")
	assert.Len(t, e.locks(), 4)

	_, err = e.svc.RecordResult(e.ctx, e.dispatchJob(prod.RunID, "production"), apply.ID, vpc, cancelledResult())
	require.NoError(t, err, "an approved job refuses to apply and reports its stack cancelled")
	assert.Equal(t, v1.StackCancelled, stackStatuses(e.run(apply.ID))[vpc])
}

func TestReconcileFinishesACancelInGitHubBeforeItDispatchesTheNextWave(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	for _, stmt := range []string{
		`UPDATE run_stacks SET status = 'cancelled', finished_at = now() WHERE run_id = '` + apply.ID + `' AND wave = 0`,
		`UPDATE dispatches SET completed_at = now(), conclusion = 'cancelled' WHERE workflow_run_id IN (` + strconv.FormatInt(prod.RunID, 10) + `, ` + strconv.FormatInt(stage.RunID, 10) + `)`,
	} {
		_, err := e.st.Pool().Exec(e.ctx, stmt)
		require.NoError(t, err, "the workflow runs' cancel was recorded, and the server stopped before it moved the run")
	}
	require.Equal(t, v1.RunApplying, e.run(apply.ID).Status)

	e.clock.Advance(5 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))

	assert.Len(t, e.gh.Dispatches(), 2, "the next wave is not dispatched")
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunCancelled, r.Status)
	assert.Equal(t, v1.StackCancelled, stackStatuses(r)[eks])
}

func TestReconcileFinishesACancelInGitHubWhileAFreezeHoldsTheNextWave(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	_, err := e.svc.SetFreeze(e.ctx, "alice", &e.repo, v1.CreateFreezeRequest{Reason: "incident 42"})
	require.NoError(t, err)
	for _, stmt := range []string{
		`UPDATE run_stacks SET status = 'cancelled', finished_at = now() WHERE run_id = '` + apply.ID + `' AND wave = 0`,
		`UPDATE dispatches SET completed_at = now(), conclusion = 'cancelled' WHERE workflow_run_id IN (` + strconv.FormatInt(prod.RunID, 10) + `, ` + strconv.FormatInt(stage.RunID, 10) + `)`,
	} {
		_, err := e.st.Pool().Exec(e.ctx, stmt)
		require.NoError(t, err, "the workflow runs' cancel was recorded, and the server stopped before it moved the run")
	}

	e.clock.Advance(5 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))

	assert.Len(t, e.gh.Dispatches(), 2, "the next wave is not dispatched")
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunCancelled, r.Status, "a freeze does not keep reconcile from finishing the cancel")
	assert.Equal(t, v1.StackCancelled, stackStatuses(r)[eks])
}

func TestCancelKeepsADispatchedStackWhoseJobStartedBeforeItsWebhook(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod := e.dispatchOf(vpc)
	jobs := matrixJobs(prod)
	jobs[0].Status = gh.RunStatusInProgress
	e.gh.SetJobs(repoName, prod.RunID, jobs)
	require.Equal(t, v1.StackPlanned, stackStatuses(e.run(apply.ID))[vpc], "the workflow_job delivery has not arrived")

	out, err := e.svc.CancelRun(e.ctx, applier, apply.ID, v1.CancelRunRequest{})
	require.NoError(t, err)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackPlanned, staging: v1.StackCancelled, eks: v1.StackCancelled, apps: v1.StackCancelled},
		stackStatuses(*out), "a stack whose job GitHub lists as started stays until it reports")
	assert.Len(t, e.locks(), 4, "the locks stay held while a stack may still apply")
	assert.Contains(t, e.lastComment(7), "1 stack already applying finishes first: `"+vpc+"`")

	_, err = e.svc.RecordResult(e.ctx, e.dispatchJob(prod.RunID, "production"), apply.ID, vpc, applyResult(true))
	require.NoError(t, err)
	assert.Equal(t, v1.StackApplied, stackStatuses(e.run(apply.ID))[vpc])
	assert.Contains(t, e.lastComment(7), "**Apply cancelled** by @octocat in wave 0")
	assert.Len(t, e.locks(), 4, "locks stay held once a stack of the pull request was applied")
}

func TestCancelKeepsTheStacksOfADispatchNotBoundYet(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	require.Len(t, e.gh.Dispatches(), 2)

	out, err := e.svc.CancelRun(e.ctx, applier, apply.ID, v1.CancelRunRequest{})
	require.NoError(t, err)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackPlanned, staging: v1.StackPlanned, eks: v1.StackCancelled, apps: v1.StackCancelled},
		stackStatuses(*out), "GitHub accepted the dispatch, so its jobs may already run")
	assert.Len(t, e.locks(), 4)

	for key, env := range map[string]string{vpc: "production", staging: "staging"} {
		d := e.dispatchOf(key)
		e.gh.SetWorkflowRunStatus(repoName, d.RunID, gh.RunStatusInProgress)
		e.bind(d)
		assert.NotContains(t, e.gh.CancelledWorkflowRuns(repoName), d.RunID, "an apply cancelled without interrupt lets its jobs run")
		_, err = e.svc.RecordResult(e.ctx, e.dispatchJob(d.RunID, env), apply.ID, key, cancelledResult())
		require.NoError(t, err, "a job that refused because the run was cancelled reports its stack cancelled")
	}
	r := e.run(apply.ID)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackCancelled, staging: v1.StackCancelled, eks: v1.StackCancelled, apps: v1.StackCancelled},
		stackStatuses(r))
	assert.Contains(t, e.lastComment(7), "No apply of this pull request reached its stacks, so the run's orchestration locks were released.")
	assert.Empty(t, e.locks())
}

func TestApplyIsRefusedWhileACancelledApplyStillApplies(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	e.setJob(prod, vpc, gh.RunStatusInProgress)
	e.setJob(stage, staging, gh.RunStatusInProgress)
	_, err := e.svc.CancelRun(e.ctx, applier, apply.ID, v1.CancelRunRequest{})
	require.NoError(t, err)

	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "apply run "+apply.ID+" of this pull request was cancelled, but stacks it started are still applying")
	assert.Len(t, e.gh.Dispatches(), 2, "no overlapping apply is dispatched")
	assert.Equal(t, apply.ID, e.applyRun(7).ID)

	_, err = e.svc.RecordResult(e.ctx, e.dispatchJob(prod.RunID, "production"), apply.ID, vpc, applyResult(true))
	require.NoError(t, err)
	_, err = e.svc.RecordResult(e.ctx, e.dispatchJob(stage.RunID, "staging"), apply.ID, staging, applyResult(true))
	require.NoError(t, err)
	e.comment(7, applier, "stackorder apply")
	assert.NotEqual(t, apply.ID, e.applyRun(7).ID, "an apply starts once the cancelled one settled")
}

func TestCancelWithInterruptCancelsTheApplyWorkflowRuns(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	e.setJob(prod, vpc, gh.RunStatusInProgress)

	_, err := e.svc.CancelRun(e.ctx, applier, apply.ID, v1.CancelRunRequest{Interrupt: true})
	require.NoError(t, err)
	assert.ElementsMatch(t, []int64{prod.RunID, stage.RunID}, e.gh.CancelledWorkflowRuns(repoName))
	assert.Contains(t, e.lastComment(7), "1 stack already applying is interrupted first")
	cancelled := e.audit("workflow_run_cancelled")
	assert.Len(t, cancelled, 2)

	e.endWorkflowRun(prod, gh.ConclusionCancelled)
	e.endWorkflowRun(stage, gh.ConclusionCancelled)
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunCancelled, r.Status)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackUnknown, staging: v1.StackCancelled, eks: v1.StackCancelled, apps: v1.StackCancelled},
		stackStatuses(r), "an interrupted stack without a result is unknown")
	assert.Empty(t, r.Warnings, "a cancel Stackorder made is not reported as one made in GitHub")
	body := e.lastComment(7)
	assert.Contains(t, body, "- Result unknown: `"+vpc+"`")
	assert.Contains(t, body, "stackorder unlock --force-state "+vpc)
	assert.Len(t, e.locks(), 4)
}

func TestCancelWithInterruptCancelsAnApplyWorkflowRunBoundAfterIt(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)

	_, err := e.svc.CancelRun(e.ctx, applier, apply.ID, v1.CancelRunRequest{Interrupt: true})
	require.NoError(t, err)
	assert.Empty(t, e.gh.CancelledWorkflowRuns(repoName), "an unbound dispatch has no workflow run to cancel yet")

	e.gh.SetWorkflowRunStatus(repoName, prod.RunID, gh.RunStatusInProgress)
	e.bind(prod)
	assert.Equal(t, []int64{prod.RunID}, e.gh.CancelledWorkflowRuns(repoName), "a job that confirmed its run before the cancel is interrupted")

	e.gh.SetWorkflowRunStatus(repoName, stage.RunID, gh.RunStatusInProgress)
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	cancelled := e.gh.CancelledWorkflowRuns(repoName)
	slices.Sort(cancelled)
	assert.ElementsMatch(t, []int64{prod.RunID, stage.RunID}, slices.Compact(cancelled), "reconcile binds and cancels the other one, and cancels the first again while it runs")
}

func TestWorkflowRunCancelledInGitHubCancelsTheStacksThatNeverStarted(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	e.setJob(prod, vpc, gh.RunStatusInProgress)

	e.endWorkflowRun(stage, gh.ConclusionCancelled)
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunApplying, r.Status, "the run waits for the rest of its wave")
	assert.Equal(t, v1.StackCancelled, stackStatuses(r)[staging], "a stack whose job never started is cancelled, not unknown")

	e.endWorkflowRun(prod, gh.ConclusionCancelled)
	r = e.run(apply.ID)
	assert.Equal(t, v1.RunCancelled, r.Status)
	assert.Empty(t, r.CancelledBy)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackUnknown, staging: v1.StackCancelled, eks: v1.StackBlocked, apps: v1.StackBlocked},
		stackStatuses(r), "only the stack whose job started is unknown, and its dependents are blocked")
	assert.Contains(t, r.Warnings, "workflow run "+strconv.FormatInt(stage.RunID, 10)+" of the wave 0 dispatch was cancelled in GitHub")
	body := e.lastComment(7)
	assert.Contains(t, body, "**Apply cancelled** in GitHub in wave 0")
	assert.Contains(t, body, "- Result unknown: `"+vpc+"`")
	assert.NotContains(t, body, "**Apply failed**")
	assert.Len(t, e.gh.Dispatches(), 2, "no later wave is dispatched")
	assert.Len(t, e.locks(), 4, "the locks of a stack that may be half-applied stay held")
	audit := e.audit("run_cancelled")
	require.Len(t, audit, 1)
	assert.Equal(t, "workflow_run", audit[0].Details["via"])
}

func TestWorkflowRunCancelledInGitHubKeepsAStackWhoseJobStartedBeforeItsWebhook(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	e.cancelJobs(prod, vpc)
	e.cancelJobs(stage)
	require.Equal(t, v1.StackPlanned, stackStatuses(e.run(apply.ID))[vpc], "the workflow_job delivery has not arrived")

	e.endWorkflowRun(prod, gh.ConclusionCancelled)
	e.endWorkflowRun(stage, gh.ConclusionCancelled)
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunCancelled, r.Status)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackUnknown, staging: v1.StackCancelled, eks: v1.StackBlocked, apps: v1.StackBlocked},
		stackStatuses(r), "a job that ran on a runner may have applied, whatever its stack last recorded")
	assert.Len(t, e.locks(), 4, "the locks of a stack that may be half-applied stay held")
}

func TestWorkflowRunCancelledInGitHubWhileItsJobsAwaitApprovalCancelsTheirStacks(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	e.setJob(prod, vpc, gh.RunStatusWaiting)
	e.setJob(stage, staging, gh.RunStatusWaiting)
	require.Equal(t, v1.StackApplying, stackStatuses(e.run(apply.ID))[vpc])
	e.cancelJobs(prod)
	e.cancelJobs(stage)

	e.endWorkflowRun(prod, gh.ConclusionCancelled)
	e.endWorkflowRun(stage, gh.ConclusionCancelled)
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunCancelled, r.Status)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackCancelled, staging: v1.StackCancelled, eks: v1.StackCancelled, apps: v1.StackCancelled},
		stackStatuses(r), "a job cancelled while it awaited approval never ran on a runner")
	assert.Contains(t, e.lastComment(7), "No apply of this pull request reached its stacks, so the run's orchestration locks were released.")
	assert.Empty(t, e.locks())
}

func TestWorkflowRunCancelledInGitHubWhileEveryStackAppliesCancelsTheRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	e.setJob(prod, vpc, gh.RunStatusInProgress)
	e.setJob(stage, staging, gh.RunStatusInProgress)

	e.endWorkflowRun(stage, gh.ConclusionCancelled)
	e.endWorkflowRun(prod, gh.ConclusionCancelled)
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunCancelled, r.Status, "no stack was cancelled, but the workflow runs were")
	assert.Equal(t, v1.StackUnknown, stackStatuses(r)[vpc])
	assert.Equal(t, v1.StackUnknown, stackStatuses(r)[staging])
	body := e.lastComment(7)
	assert.Contains(t, body, "**Apply cancelled** in GitHub in wave 0")
	assert.NotContains(t, body, "**Apply failed**")
	assert.Len(t, e.gh.Dispatches(), 2, "no later wave is dispatched")
	audit := e.audit("run_cancelled")
	require.Len(t, audit, 1)
	assert.Equal(t, "workflow_run", audit[0].Details["via"])
}

func TestCancelCommandStopsAPlanAndItsWorkflowRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder plan "+vpc)
	require.Len(t, e.gh.Dispatches(), 1)
	d := e.gh.Dispatches()[0]
	e.bind(d)
	runID := d.Inputs["run_id"]

	e.comment(7, applier, "stackorder cancel")

	r := e.run(runID)
	assert.Equal(t, v1.RunCancelled, r.Status)
	assert.Equal(t, v1.StackCancelled, stackStatuses(r)[vpc])
	assert.Equal(t, []int64{d.RunID}, e.gh.CancelledWorkflowRuns(repoName), "a read-only run's workflow run is cancelled")
	assert.Contains(t, e.lastComment(7), "**Plan cancelled** by @octocat of `"+headSHA[:7]+"`.")

	e.endWorkflowRun(d, gh.ConclusionCancelled)
	assert.Equal(t, v1.RunCancelled, e.run(runID).Status)
	assert.Len(t, e.audit("run_cancelled"), 1)
}

func TestCancelOfAPlanCancelsItsWorkflowRunOnceItIsBound(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder plan "+vpc)
	d := e.gh.Dispatches()[0]

	_, err := e.svc.CancelRun(e.ctx, applier, d.Inputs["run_id"], v1.CancelRunRequest{})
	require.NoError(t, err)
	assert.Empty(t, e.gh.CancelledWorkflowRuns(repoName), "an unbound dispatch has no workflow run to cancel yet")

	e.gh.SetWorkflowRunStatus(repoName, d.RunID, gh.RunStatusInProgress)
	e.bind(d)
	assert.Equal(t, []int64{d.RunID}, e.gh.CancelledWorkflowRuns(repoName))
}

func TestCancelCommandRefusals(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)

	e.comment(7, applier, "stackorder cancel")
	assert.Contains(t, e.lastComment(7), "**Nothing to cancel.**", "a finished plan is not in progress")

	apply := e.startedApply()
	e.comment(7, applier, "stackorder cancel "+vpc)
	assert.Contains(t, e.lastComment(7), "`stackorder cancel` takes no stack keys")
	assert.Equal(t, v1.RunApplying, e.run(apply.ID).Status)

	e.gh.SetCollaboratorPermission(repoName, "reader", "read")
	e.comment(7, "reader", "stackorder cancel")
	assert.Equal(t, v1.RunApplying, e.run(apply.ID).Status, "cancelling needs write permission")

	_, err := e.svc.CancelRun(e.ctx, "reader", apply.ID, v1.CancelRunRequest{})
	require.ErrorIs(t, err, principal.ErrForbidden)
	_, err = e.svc.CancelRun(e.ctx, applier, uuid.NewString(), v1.CancelRunRequest{})
	require.ErrorIs(t, err, principal.ErrNotFound)
}

func TestReconcileClosesAnUnsentDispatchOfACancelledRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.FailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusServiceUnavailable, 10)
	e.comment(7, applier, "stackorder plan "+vpc)
	e.gh.ClearFailures()
	require.Empty(t, e.gh.Dispatches())
	plans, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModePlan, Limit: 1})
	require.NoError(t, err)
	runID := plans[0].ID

	_, err = e.svc.CancelRun(e.ctx, applier, runID.String(), v1.CancelRunRequest{})
	require.NoError(t, err)
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Empty(t, e.gh.Dispatches(), "a dispatch of a cancelled run is not resent")
	ds, err := e.st.ListDispatches(e.ctx, runID)
	require.NoError(t, err)
	require.Len(t, ds, 1)
	assert.Nil(t, ds[0].CompletedAt, "a workflow run GitHub accepted may not be listed yet, so the dispatch stays open to bind it")

	e.clock.Advance(runs.DefaultUnboundDispatchTimeout)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Empty(t, e.gh.Dispatches(), "a dispatch of a cancelled run is not resent")
	ds, err = e.st.ListDispatches(e.ctx, runID)
	require.NoError(t, err)
	require.Len(t, ds, 1)
	assert.NotNil(t, ds[0].CompletedAt)
	assert.Equal(t, gh.ConclusionCancelled, ds[0].Conclusion)
	assert.Equal(t, v1.RunCancelled, e.run(runID.String()).Status)
}

func TestCancelOfAPullRequestPlanCancelsItsWorkflowRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	_, runID, resp := e.startPlan(7, headSHA)
	require.NotEmpty(t, resp.Affected)
	wr := e.storedRun(runID).WorkflowRunID
	require.NotZero(t, wr)
	e.gh.AddWorkflowRun(repoName, gh.WorkflowRun{ID: wr, Status: gh.RunStatusInProgress})

	e.comment(7, applier, "stackorder cancel")

	r := e.run(runID)
	assert.Equal(t, v1.RunCancelled, r.Status)
	for key, status := range stackStatuses(r) {
		assert.Equal(t, v1.StackCancelled, status, key)
	}
	assert.Equal(t, []int64{wr}, e.gh.CancelledWorkflowRuns(repoName), "the pull request's plan workflow run is cancelled")
	plan := e.check(report.CheckPlan)
	assert.Equal(t, gh.ConclusionCancelled, plan.Conclusion, "the pull request's plan check shows the cancel, and still blocks the merge")
	assert.Contains(t, plan.Output.Title, "Cancelled by @octocat")

	e.comment(7, applier, "stackorder plan")
	assert.NotEmpty(t, e.gh.Dispatches(), "the cancelled stacks are planned again")
}

func TestCancelOfAPullRequestPlanLeavesAReRunAttemptOfItsWorkflowRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	_, runID, _ := e.startPlan(7, headSHA)
	stored := e.storedRun(runID)
	require.NotZero(t, stored.WorkflowRunID)
	e.gh.AddWorkflowRun(repoName, gh.WorkflowRun{ID: stored.WorkflowRunID, RunAttempt: stored.WorkflowRunAttempt + 1, Status: gh.RunStatusInProgress})

	_, err := e.svc.CancelRun(e.ctx, applier, runID, v1.CancelRunRequest{})
	require.NoError(t, err)

	assert.Equal(t, v1.RunCancelled, e.run(runID).Status)
	assert.Empty(t, e.gh.CancelledWorkflowRuns(repoName), "a re-run attempt is not the plan that was cancelled")
}

func TestCancelledApplyLetsItsApplyingStacksReadSharedOutputs(t *testing.T) {
	c := newChunkedApply(t)
	c.e.setRowStatus(c.apply.ID, eks, v1.StackApplying)
	_, err := c.e.svc.CancelRun(c.e.ctx, applier, c.apply.ID, v1.CancelRunRequest{})
	require.NoError(t, err)
	require.Equal(t, v1.RunCancelled, c.e.run(c.apply.ID).Status)

	require.NoError(t, c.read(c.eksJob, eks), "a stack left to finish its apply still reads the outputs it needs")
	c.e.setRowStatus(c.apply.ID, prodCache, v1.StackCancelled)
	require.ErrorIs(t, c.read(c.cacheJob, prodCache), principal.ErrForbidden, "a cancelled stack reads nothing")
}

func TestCancelOfAManualApplyKeepsItsStackAndLocksUntilItsResult(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	manual, err := e.svc.CreateRun(e.ctx, apiKey(), v1.CreateRunRequest{Repo: repoName, SHA: mainSHA, Mode: v1.ModeApply, Trigger: v1.TriggerManual, Stacks: []string{vpc}})
	require.NoError(t, err)

	_, err = e.svc.CancelRun(e.ctx, applier, manual.RunID, v1.CancelRunRequest{})
	require.NoError(t, err)
	r := e.run(manual.RunID)
	assert.Equal(t, v1.RunCancelled, r.Status)
	assert.Equal(t, v1.StackPlanned, stackStatuses(r)[vpc], "a manual apply runs from outside GitHub as soon as its run exists")
	assert.Equal(t, map[string]int{vpc: 0}, e.locks(), "the lock stays held while the manual apply may still run")

	row, err := e.svc.RecordResult(e.ctx, apiKey(), manual.RunID, vpc, applyResult(true))
	require.NoError(t, err)
	assert.Equal(t, v1.StackApplied, row.Status)
	assert.Equal(t, v1.RunCancelled, e.run(manual.RunID).Status)
	assert.Empty(t, e.locks(), "the result settles the cancelled manual run")
}

func TestReconcileCancelsAWorkflowRunGitHubAcceptedForADispatchOfACancelledRunNotMarkedSent(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.FailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusServiceUnavailable, 10)
	e.comment(7, applier, "stackorder plan "+vpc)
	e.gh.ClearFailures()
	plans, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModePlan, Limit: 1})
	require.NoError(t, err)
	runID := plans[0].ID
	ds, err := e.st.ListDispatches(e.ctx, runID)
	require.NoError(t, err)
	require.Len(t, ds, 1)
	require.Nil(t, ds[0].SentAt)
	accepted := e.gh.AddWorkflowRun(repoName, gh.WorkflowRun{Path: ".github/workflows/stackorder-run.yml", Event: "workflow_dispatch",
		DisplayTitle: "stackorder plan " + runID.String() + " wave " + strconv.Itoa(ds[0].Wave), Status: gh.RunStatusInProgress})

	_, err = e.svc.CancelRun(e.ctx, applier, runID.String(), v1.CancelRunRequest{})
	require.NoError(t, err)
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))

	assert.Equal(t, []int64{accepted.ID}, e.gh.CancelledWorkflowRuns(repoName), "reconcile finds the workflow run GitHub accepted and cancels it")
	assert.Empty(t, e.gh.Dispatches(), "a dispatch of a cancelled run is not resent")
	bound, err := e.st.FindDispatchByWorkflowRun(e.ctx, accepted.ID)
	require.NoError(t, err)
	assert.Equal(t, ds[0].ID, bound.ID)
}

func TestReconcileRetriesAnInterruptGitHubRefused(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	e.setJob(prod, vpc, gh.RunStatusInProgress)
	e.gh.SetWorkflowRunStatus(repoName, prod.RunID, gh.RunStatusInProgress)
	e.gh.SetWorkflowRunStatus(repoName, stage.RunID, gh.RunStatusInProgress)
	e.gh.FailNext("POST /repos/{owner}/{repo}/actions/runs/{run_id}/cancel", http.StatusUnprocessableEntity, 2)

	_, err := e.svc.CancelRun(e.ctx, applier, apply.ID, v1.CancelRunRequest{Interrupt: true})
	require.NoError(t, err)
	require.Empty(t, e.gh.CancelledWorkflowRuns(repoName))

	e.gh.ClearFailures()
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.ElementsMatch(t, []int64{prod.RunID, stage.RunID}, e.gh.CancelledWorkflowRuns(repoName), "reconcile cancels the workflow runs again")
}

func TestCancelCommandThatFailsAfterTheCancelSaysTheRunWasCancelled(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	for _, stmt := range []string{
		`CREATE FUNCTION refuse_settle() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'settle refused'; END $$`,
		`CREATE TRIGGER refuse_settle BEFORE UPDATE OF cancel_settled_at ON runs FOR EACH ROW EXECUTE FUNCTION refuse_settle()`,
	} {
		_, err := e.st.Pool().Exec(e.ctx, stmt)
		require.NoError(t, err)
	}

	e.comment(7, applier, "stackorder cancel")

	assert.Equal(t, v1.RunCancelled, e.run(apply.ID).Status)
	body := e.lastComment(7)
	assert.Contains(t, body, "**The apply run "+apply.ID+" was cancelled**")
	assert.Contains(t, body, "Do not comment `stackorder cancel` again")
	assert.NotContains(t, body, "Comment the command again")
}

func TestCancelledRunLeavesAReRunOfACompletedDispatchsWorkflowRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder plan "+vpc)
	d := e.gh.Dispatches()[0]
	e.gh.SetWorkflowRunStatus(repoName, d.RunID, gh.RunStatusInProgress)
	e.bind(d)

	_, err := e.svc.CancelRun(e.ctx, applier, d.Inputs["run_id"], v1.CancelRunRequest{})
	require.NoError(t, err)
	require.Equal(t, []int64{d.RunID}, e.gh.CancelledWorkflowRuns(repoName))
	e.endWorkflowRun(d, gh.ConclusionCancelled)

	e.gh.SetWorkflowRunStatus(repoName, d.RunID, gh.RunStatusInProgress)
	e.bind(d)
	assert.Equal(t, []int64{d.RunID}, e.gh.CancelledWorkflowRuns(repoName), "a re-run after the dispatch completed is not cancelled again")
}

func TestWorkflowRunCancelledInGitHubClassifiesStacksByTheCancelledAttempt(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	jobs := matrixJobs(prod)
	for i := range jobs {
		jobs[i].Status, jobs[i].Conclusion, jobs[i].RunnerName = gh.RunStatusCompleted, gh.ConclusionCancelled, "runner-1"
	}
	rerun := slices.Clone(jobs)
	for i := range rerun {
		rerun[i].RunAttempt, rerun[i].Status, rerun[i].Conclusion, rerun[i].RunnerName = 2, gh.RunStatusQueued, "", ""
	}
	e.gh.SetJobs(repoName, prod.RunID, append(jobs, rerun...))
	e.cancelJobs(stage)

	e.endWorkflowRun(prod, gh.ConclusionCancelled)
	e.endWorkflowRun(stage, gh.ConclusionCancelled)
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunCancelled, r.Status)
	assert.Equal(t, v1.StackUnknown, stackStatuses(r)[vpc], "a queued job of a re-run attempt says nothing about the attempt that was cancelled")
	assert.Len(t, e.locks(), 4)
}

func TestCancelledRunCancelsStacksLeftUnsentWhenItsLastDispatchEnds(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	e.cancelJobs(prod)
	e.cancelJobs(stage)
	_, err := e.st.Pool().Exec(e.ctx, `UPDATE runs SET status = 'cancelled', finished_at = now() WHERE id = $1`, apply.ID)
	require.NoError(t, err, "the run moved to cancelled, and the server stopped before it cancelled the stacks never dispatched")

	e.endWorkflowRun(prod, gh.ConclusionCancelled)
	e.endWorkflowRun(stage, gh.ConclusionCancelled)

	r := e.run(apply.ID)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackCancelled, staging: v1.StackCancelled, eks: v1.StackCancelled, apps: v1.StackCancelled}, stackStatuses(r))
	assert.NotNil(t, e.storedRun(apply.ID).CancelSettledAt, "the run settles")
	assert.Contains(t, e.lastComment(7), "**Apply cancelled**")
}

func TestCancelledRunSettlementLeavesTheStacksOfADispatchGitHubAccepted(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	e.cancelJobs(prod, vpc)
	e.cancelJobs(stage)
	for _, stmt := range []string{
		`UPDATE runs SET status = 'cancelled', finished_at = now() WHERE id = '` + apply.ID + `'`,
		`UPDATE dispatches SET completed_at = now(), conclusion = 'cancelled' WHERE workflow_run_id = ` + strconv.FormatInt(prod.RunID, 10),
	} {
		_, err := e.st.Pool().Exec(e.ctx, stmt)
		require.NoError(t, err)
	}

	e.endWorkflowRun(stage, gh.ConclusionCancelled)

	statuses := stackStatuses(e.run(apply.ID))
	assert.Equal(t, v1.StackPlanned, statuses[vpc], "a stack of a dispatch GitHub accepted waits for its classification, though the dispatch completed")
	assert.Equal(t, v1.StackCancelled, statuses[eks], "a stack never dispatched is cancelled")
	assert.Nil(t, e.storedRun(apply.ID).CancelSettledAt)
}

func TestCancelLeavesTheStacksOfAWorkflowRunAlreadyReRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod := e.dispatchOf(vpc)
	e.setJob(prod, vpc, gh.RunStatusInProgress)
	jobs := matrixJobs(prod)
	rerun := slices.Clone(jobs)
	for i := range rerun {
		rerun[i].RunAttempt, rerun[i].Status = 2, gh.RunStatusQueued
	}
	e.gh.SetJobs(repoName, prod.RunID, append(jobs, rerun...))
	e.gh.AddWorkflowRun(repoName, gh.WorkflowRun{ID: prod.RunID, RunAttempt: 2, Status: gh.RunStatusQueued})

	_, err := e.svc.CancelRun(e.ctx, applier, apply.ID, v1.CancelRunRequest{})
	require.NoError(t, err)
	assert.Equal(t, v1.StackApplying, stackStatuses(e.run(apply.ID))[vpc], "an earlier attempt may have applied it, whatever the re-run's jobs show")
}

func TestCancelledResultOfAReRunAttemptIsRefused(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod := e.dispatchOf(vpc)
	e.setJob(prod, vpc, gh.RunStatusInProgress)
	_, err := e.svc.CancelRun(e.ctx, applier, apply.ID, v1.CancelRunRequest{})
	require.NoError(t, err)
	require.Equal(t, v1.StackApplying, stackStatuses(e.run(apply.ID))[vpc])

	rerun := e.dispatchJob(prod.RunID, "production")
	claims := *rerun.Claims
	claims.RunAttempt = "2"
	rerun.Claims = &claims
	_, err = e.svc.RecordResult(e.ctx, rerun, apply.ID, vpc, cancelledResult())
	require.ErrorIs(t, err, principal.ErrConflict, "a re-run's refusal says nothing about what an earlier attempt applied")
	assert.Equal(t, v1.StackApplying, stackStatuses(e.run(apply.ID))[vpc])

	_, err = e.svc.RecordResult(e.ctx, e.dispatchJob(prod.RunID, "production"), apply.ID, vpc, cancelledResult())
	require.NoError(t, err, "the first attempt's job still reports its refusal")
	assert.Equal(t, v1.StackCancelled, stackStatuses(e.run(apply.ID))[vpc])
}

func TestCancelLeavesTheStacksOfACompletedDispatchNotClassifiedYet(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod := e.dispatchOf(vpc)
	_, err := e.st.Pool().Exec(e.ctx, `UPDATE dispatches SET completed_at = now(), conclusion = 'cancelled' WHERE workflow_run_id = $1`, prod.RunID)
	require.NoError(t, err, "the dispatch completed and its stacks are not classified yet")

	_, err = e.svc.CancelRun(e.ctx, applier, apply.ID, v1.CancelRunRequest{})
	require.NoError(t, err)
	statuses := stackStatuses(e.run(apply.ID))
	assert.Equal(t, v1.StackPlanned, statuses[vpc], "a stack of a dispatch GitHub accepted waits for its completion to classify it")
	assert.Equal(t, v1.StackCancelled, statuses[eks])
}

func TestWorkflowRunCancelledInGitHubOnAReRunAttemptLeavesItsStacksUnknown(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	jobs := matrixJobs(prod)
	for i := range jobs {
		jobs[i].RunAttempt, jobs[i].Status, jobs[i].Conclusion = 2, gh.RunStatusCompleted, gh.ConclusionCancelled
	}
	e.gh.SetJobs(repoName, prod.RunID, jobs)
	e.gh.AddWorkflowRun(repoName, gh.WorkflowRun{ID: prod.RunID, Path: ".github/workflows/stackorder-run.yml", Event: "workflow_dispatch", RunAttempt: 2, Status: gh.RunStatusInProgress})
	e.cancelJobs(stage)

	e.endWorkflowRun(prod, gh.ConclusionCancelled)
	e.endWorkflowRun(stage, gh.ConclusionCancelled)

	r := e.run(apply.ID)
	assert.Equal(t, v1.RunCancelled, r.Status)
	assert.Equal(t, v1.StackUnknown, stackStatuses(r)[vpc], "an earlier attempt may have applied it, whatever the cancelled attempt's jobs show")
	assert.Equal(t, v1.StackCancelled, stackStatuses(r)[staging])
	assert.Len(t, e.locks(), 4)
}

func TestReconcileClassifiesTheStacksOfAWorkflowRunCancelledInGitHubAfterAFailedCompletion(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	e.cancelJobs(prod, vpc)
	e.cancelJobs(stage)
	for _, stmt := range []string{
		`CREATE FUNCTION refuse_rows() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'rows refused'; END $$`,
		`CREATE TRIGGER refuse_rows BEFORE UPDATE ON run_stacks FOR EACH ROW EXECUTE FUNCTION refuse_rows()`,
	} {
		_, err := e.st.Pool().Exec(e.ctx, stmt)
		require.NoError(t, err)
	}
	e.gh.CompleteWorkflowRun(repoName, prod.RunID, gh.ConclusionCancelled)
	require.Error(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("completed", repoName, gh.WorkflowRun{ID: prod.RunID})))
	_, err := e.st.Pool().Exec(e.ctx, `DROP TRIGGER refuse_rows ON run_stacks`)
	require.NoError(t, err)
	d, err := e.st.FindDispatchByWorkflowRun(e.ctx, prod.RunID)
	require.NoError(t, err)
	require.Nil(t, d.CompletedAt, "a dispatch whose stacks were not classified stays open")

	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, v1.StackUnknown, stackStatuses(e.run(apply.ID))[vpc], "reconcile classifies the stack whose job started")
	d, err = e.st.FindDispatchByWorkflowRun(e.ctx, prod.RunID)
	require.NoError(t, err)
	assert.NotNil(t, d.CompletedAt)
}

func TestWorkflowRunCancelledInGitHubReportedLateAfterAReRunStartedLeavesItsStacksUnknown(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod := e.dispatchOf(vpc)
	jobs := matrixJobs(prod)
	for i := range jobs {
		jobs[i].RunAttempt, jobs[i].Status, jobs[i].Conclusion = 1, gh.RunStatusCompleted, gh.ConclusionCancelled
	}
	e.gh.SetJobs(repoName, prod.RunID, jobs)
	path := ".github/workflows/stackorder-run.yml"
	e.gh.AddWorkflowRun(repoName, gh.WorkflowRun{ID: prod.RunID, Path: path, Event: "workflow_dispatch", RunAttempt: 2, Status: gh.RunStatusInProgress})

	late := gh.WorkflowRun{ID: prod.RunID, Path: path, Event: "workflow_dispatch", RunAttempt: 1, Status: gh.RunStatusCompleted, Conclusion: gh.ConclusionCancelled}
	require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("completed", repoName, late)))

	assert.Equal(t, v1.StackUnknown, stackStatuses(e.run(apply.ID))[vpc], "a re-run may have applied it since the cancelled attempt")
}

func TestReconcileSettlesACancelledRunWhoseSettlementDidNotRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	for _, stmt := range []string{
		`CREATE FUNCTION refuse_settle() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'settle refused'; END $$`,
		`CREATE TRIGGER refuse_settle BEFORE UPDATE OF cancel_settled_at ON runs FOR EACH ROW EXECUTE FUNCTION refuse_settle()`,
	} {
		_, err := e.st.Pool().Exec(e.ctx, stmt)
		require.NoError(t, err)
	}
	_, err := e.svc.CancelRun(e.ctx, applier, apply.ID, v1.CancelRunRequest{})
	require.Error(t, err, "the cancel commits and its settlement fails")
	require.Equal(t, v1.RunCancelled, e.run(apply.ID).Status)
	require.Len(t, e.locks(), 4)
	_, err = e.st.Pool().Exec(e.ctx, `DROP TRIGGER refuse_settle ON runs`)
	require.NoError(t, err)

	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.NotNil(t, e.storedRun(apply.ID).CancelSettledAt)
	assert.Empty(t, e.locks(), "the comment-triggered apply reached no stack, so its locks are released")
	assert.Contains(t, e.lastComment(7), "**Apply cancelled**")
}

func TestReconcileTimesOutAnUnsentDispatchOfACancelledRunWhileGitHubFailsToListWorkflowRuns(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.FailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusServiceUnavailable, 10)
	e.comment(7, applier, "stackorder plan "+vpc)
	e.gh.ClearFailures()
	plans, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModePlan, Limit: 1})
	require.NoError(t, err)
	runID := plans[0].ID
	_, err = e.svc.CancelRun(e.ctx, applier, runID.String(), v1.CancelRunRequest{})
	require.NoError(t, err)

	e.clock.Advance(runs.DefaultUnboundDispatchTimeout + time.Minute)
	e.gh.FailNext("GET /repos/{owner}/{repo}/actions/workflows/{workflow_id}/runs", http.StatusInternalServerError, 100)
	require.Error(t, e.svc.Reconcile(e.ctx))
	e.gh.ClearFailures()

	ds, err := e.st.ListDispatches(e.ctx, runID)
	require.NoError(t, err)
	require.Len(t, ds, 1)
	assert.NotNil(t, ds[0].CompletedAt, "the dispatch is closed though GitHub could not list workflow runs")
	assert.Equal(t, gh.ConclusionCancelled, ds[0].Conclusion)
	assert.Empty(t, e.gh.Dispatches(), "it is not resent")
}

func TestReconcileFinishesACancelInGitHubWhenAStackOfItIsUnknown(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply := e.startedApply()
	prod, stage := e.dispatchOf(vpc), e.dispatchOf(staging)
	for _, stmt := range []string{
		`UPDATE run_stacks SET status = 'unknown', finished_at = now() WHERE run_id = '` + apply.ID + `' AND wave = 0`,
		`UPDATE dispatches SET completed_at = now(), conclusion = 'cancelled' WHERE workflow_run_id IN (` + strconv.FormatInt(prod.RunID, 10) + `, ` + strconv.FormatInt(stage.RunID, 10) + `)`,
	} {
		_, err := e.st.Pool().Exec(e.ctx, stmt)
		require.NoError(t, err, "the workflow runs' cancel was recorded, and the server stopped before it moved the run")
	}

	e.clock.Advance(5 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))

	r := e.run(apply.ID)
	assert.Equal(t, v1.RunCancelled, r.Status, "an unknown stack does not keep the run applying")
	assert.Len(t, e.gh.Dispatches(), 2)
}
