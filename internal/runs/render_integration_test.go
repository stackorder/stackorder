//go:build integration

package runs_test

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
	"github.com/stackorder/stackorder/internal/testutil/ghfake"
)

const patchCheckRun = "PATCH /repos/{owner}/{repo}/check-runs/{check_run_id}"

func (e *env) beginApply(mode v1.ApplyMode) (v1.Run, string) {
	e.t.Helper()
	e.planned(7, headSHA)
	if mode == v1.ApplyBeforeMerge {
		e.comment(7, applier, "stackorder apply")
		return e.applyRun(7), headSHA
	}
	merged := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{
		Number: 7, State: gh.IssueClosed, Merged: true, MergeCommitSHA: mergeSHA, HeadSHA: headSHA, BaseSHA: baseSHA, User: gh.User{Login: author},
	})
	merged.Sender = gh.User{Login: applier}
	require.NoError(e.t, e.svc.HandlePullRequest(e.ctx, merged))
	return e.applyRun(7), mergeSHA
}

func (e *env) applyCheckOn(sha string) ghfake.CheckRun {
	e.t.Helper()
	var found []ghfake.CheckRun
	for _, c := range e.checksNamed(report.CheckApply) {
		if c.HeadSHA == sha {
			found = append(found, c)
		}
	}
	require.Len(e.t, found, 1, "one %s check on %s", report.CheckApply, sha)
	return found[0]
}

func (e *env) runJobs() {
	e.t.Helper()
	for _, j := range e.queue.take() {
		require.NoError(e.t, e.svc.HandleJob(e.ctx, j.Kind, j.Payload), j.Kind)
	}
}

func (e *env) applyFailingLastRender(mode v1.ApplyMode) (v1.Run, string) {
	e.t.Helper()
	apply, sha := e.beginApply(mode)
	e.runJobs()
	seen := 0
	for wave := 0; wave < 3; wave++ {
		ds := e.dispatchesFrom(seen)
		require.NotEmpty(e.t, ds, "wave %d", wave)
		seen += len(ds)
		if wave == 2 {
			e.gh.FailNext(patchCheckRun, http.StatusServiceUnavailable, 1000)
		}
		for _, d := range ds {
			e.reportAll(d, nil)
		}
		e.runJobs()
	}
	require.Equal(e.t, v1.RunApplied, e.run(apply.ID).Status)
	require.Equal(e.t, gh.CheckRunInProgress, e.applyCheckOn(sha).Status, "the render after the last result failed")
	require.NotNil(e.t, e.storedRun(apply.ID).RenderDueAt)
	return apply, sha
}

func TestFinishedApplyIsRenderedAgainAfterItsLastRenderFailed(t *testing.T) {
	for _, mode := range []v1.ApplyMode{v1.ApplyBeforeMerge, v1.ApplyOnMerge} {
		t.Run(string(mode), func(t *testing.T) {
			cfg := baseConfig()
			cfg.Apply.Mode = mode
			e := newEnv(t, cfg, withQueue())
			apply, sha := e.applyFailingLastRender(mode)

			e.gh.ClearFailures()
			require.NoError(t, e.svc.Reconcile(e.ctx))
			assert.Equal(t, gh.CheckRunInProgress, e.applyCheckOn(sha).Status, "a render due for under a minute waits")
			assert.Equal(t, 1, e.m.pendingRenders())

			e.clock.Advance(2 * time.Minute)
			require.NoError(t, e.svc.Reconcile(e.ctx))
			check := e.applyCheckOn(sha)
			assert.Equal(t, gh.CheckRunCompleted, check.Status)
			assert.Equal(t, gh.ConclusionSuccess, check.Conclusion)
			last := e.checksNamed(report.StackCheckName(report.CheckApply, apps))
			require.Len(t, last, 1)
			assert.Equal(t, gh.ConclusionSuccess, last[0].Conclusion, "every stack check is rendered again")
			assert.Contains(t, e.runComment(7, apply.ID).Body, "### Stackorder apply: applied")
			assert.Nil(t, e.storedRun(apply.ID).RenderDueAt)
			assert.Zero(t, e.m.pendingRenders())

			before := len(e.gh.Requests())
			require.NoError(t, e.svc.Reconcile(e.ctx))
			for _, r := range e.gh.Requests()[before:] {
				assert.NotEqual(t, http.MethodPatch, r.Method, "a rendered run is not rendered again: %s", r.Path)
			}
		})
	}
}

func TestFinishedApplyStaysDueWhileGitHubFails(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	apply, sha := e.applyFailingLastRender(v1.ApplyBeforeMerge)

	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx), "a failed render waits for the next pass")
	assert.Equal(t, gh.CheckRunInProgress, e.applyCheckOn(sha).Status)
	assert.NotNil(t, e.storedRun(apply.ID).RenderDueAt)
	assert.Equal(t, 1, e.m.pendingRenders())

	e.gh.ClearFailures()
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, gh.ConclusionSuccess, e.applyCheckOn(sha).Conclusion)
	assert.Nil(t, e.storedRun(apply.ID).RenderDueAt)
}

func TestPartialRenderAfterAFailedRenderCoversEveryStack(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	apply, sha := e.applyFailingLastRender(v1.ApplyBeforeMerge)
	e.gh.ClearFailures()

	var first ghfake.Dispatch
	for _, d := range e.gh.Dispatches() {
		if slices.Contains(entryKeys(entries(t, d)), vpc) {
			first = d
		}
	}
	require.NotZero(t, first.RunID)
	_, err := e.svc.RecordResult(e.ctx, e.dispatchJob(first.RunID, "production"), apply.ID, vpc, applyResult(true))
	require.NoError(t, err, "a replayed result of an earlier stack renders only that stack")

	assert.Equal(t, gh.ConclusionSuccess, e.applyCheckOn(sha).Conclusion)
	last := e.checksNamed(report.StackCheckName(report.CheckApply, apps))
	require.Len(t, last, 1)
	assert.Equal(t, gh.ConclusionSuccess, last[0].Conclusion, "the stack whose render failed is rendered too")
	assert.Nil(t, e.storedRun(apply.ID).RenderDueAt)
}

func TestReplayAfterARestartBeforeTheFinishingRenderCoversEveryStack(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply, _ := e.beginApply(v1.ApplyBeforeMerge)
	wave0 := e.gh.Dispatches()
	for _, d := range wave0 {
		e.reportAll(d, nil)
	}
	wave1 := e.dispatchesFrom(len(wave0))
	require.Len(t, wave1, 1)
	e.reportAll(wave1[0], nil)
	require.Len(t, e.dispatchesFrom(len(wave0)+1), 1)

	stacks, err := e.st.GetRunStacks(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	applied := v1.StackApplied
	for _, rs := range stacks {
		if rs.Key == apps {
			_, err := e.st.UpdateRunStack(e.ctx, rs.RunID, rs.StackID, store.RunStackPatch{Status: &applied})
			require.NoError(t, err)
		}
	}
	_, err = e.st.UpdateRunStatus(e.ctx, uuid.MustParse(apply.ID), v1.RunApplied)
	require.NoError(t, err, "the server finishes the run and stops before it renders it")
	stored := e.storedRun(apply.ID)
	require.NotNil(t, stored.RenderDueAt)
	require.Equal(t, *stored.FinishedAt, *stored.RenderDueAt)
	require.NotEqual(t, gh.CheckRunCompleted, e.check(report.StackCheckName(report.CheckApply, apps)).Status)

	var first ghfake.Dispatch
	for _, d := range wave0 {
		if slices.Contains(entryKeys(entries(t, d)), vpc) {
			first = d
		}
	}
	require.NotZero(t, first.RunID)
	_, err = e.svc.RecordResult(e.ctx, e.dispatchJob(first.RunID, "production"), apply.ID, vpc, applyResult(true))
	require.NoError(t, err, "a replayed result of an earlier stack renders only that stack")

	last := e.check(report.StackCheckName(report.CheckApply, apps))
	assert.Equal(t, gh.CheckRunCompleted, last.Status, "the stack the unrendered transition finished is rendered too")
	assert.Equal(t, gh.ConclusionSuccess, last.Conclusion)
	assert.Equal(t, gh.ConclusionSuccess, e.check(report.CheckApply).Conclusion)
	assert.Nil(t, e.storedRun(apply.ID).RenderDueAt)
}

func TestFinishedApplyOfASuspendedInstallationIsNotRenderedAgain(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	apply, sha := e.applyFailingLastRender(v1.ApplyBeforeMerge)
	e.gh.ClearFailures()
	_, err := e.st.SuspendInstallation(e.ctx, instID, true, time.Time{})
	require.NoError(t, err)

	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, gh.CheckRunInProgress, e.applyCheckOn(sha).Status)
	assert.NotNil(t, e.storedRun(apply.ID).RenderDueAt, "the run is rendered once the installation is back")
	assert.Zero(t, e.m.pendingRenders())
}

func TestCompletedWorkflowRunRendersTheApplyItFinishes(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply, _ := e.beginApply(v1.ApplyBeforeMerge)
	wave0 := e.gh.Dispatches()
	for _, d := range wave0 {
		e.reportAll(d, nil)
	}
	wave1 := e.dispatchesFrom(len(wave0))
	require.Len(t, wave1, 1)
	e.reportAll(wave1[0], nil)
	wave2 := e.dispatchesFrom(len(wave0) + 1)
	require.Len(t, wave2, 1)

	stacks, err := e.st.GetRunStacks(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	applied := v1.StackApplied
	for _, rs := range stacks {
		if rs.Key != apps {
			continue
		}
		_, err := e.st.UpdateRunStack(e.ctx, rs.RunID, rs.StackID, store.RunStackPatch{Status: &applied})
		require.NoError(t, err, "the last result is stored, and the server stops before it advances the run")
	}
	assert.Equal(t, v1.RunApplying, e.run(apply.ID).Status)
	assert.Equal(t, gh.CheckRunInProgress, e.check(report.CheckApply).Status)

	e.gh.CompleteWorkflowRun(repoName, wave2[0].RunID, gh.ConclusionSuccess)
	require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("completed", repoName, gh.WorkflowRun{ID: wave2[0].RunID})))
	assert.Equal(t, v1.RunApplied, e.run(apply.ID).Status)
	check := e.check(report.CheckApply)
	assert.Equal(t, gh.CheckRunCompleted, check.Status, "the completed workflow run renders the apply it finished")
	assert.Equal(t, gh.ConclusionSuccess, check.Conclusion)
	assert.Contains(t, e.runComment(7, apply.ID).Body, "### Stackorder apply: applied")
	assert.Nil(t, e.storedRun(apply.ID).RenderDueAt)
}

func TestFailedRenderOfAFinishedApplyMarksItDue(t *testing.T) {
	e := newEnv(t, baseConfig())
	apply, _ := e.beginApply(v1.ApplyBeforeMerge)
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	e.reportAll(e.dispatchesFrom(2)[0], nil)
	last := e.dispatchesFrom(3)[0]
	e.reportAll(last, nil)
	require.Equal(t, v1.RunApplied, e.run(apply.ID).Status)
	require.Nil(t, e.storedRun(apply.ID).RenderDueAt, "the render after the last result succeeded")

	e.gh.FailNext(patchCheckRun, http.StatusServiceUnavailable, 1000)
	_, err := e.svc.RecordResult(e.ctx, e.dispatchJob(last.RunID, "production"), apply.ID, apps, applyResult(true))
	require.NoError(t, err)
	assert.NotNil(t, e.storedRun(apply.ID).RenderDueAt, "a failed render of a finished run marks it due again")

	e.gh.ClearFailures()
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Nil(t, e.storedRun(apply.ID).RenderDueAt)
}

func TestRenderThatRunsOutOfTimeMovesTheRunBehindTheOthers(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	apply, sha := e.applyFailingLastRender(v1.ApplyBeforeMerge)
	e.gh.ClearFailures()
	marked := *e.storedRun(apply.ID).RenderDueAt

	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	e.gh.BeforeNext(patchCheckRun, cancel)
	e.clock.Advance(2 * time.Minute)
	require.ErrorIs(t, e.svc.Reconcile(ctx), context.Canceled)
	assert.NotEqual(t, gh.CheckRunCompleted, e.applyCheckOn(sha).Status)
	assert.Equal(t, 1, e.m.pendingRenders(), "a pass that runs out of time still counts the backlog")
	due := e.storedRun(apply.ID).RenderDueAt
	require.NotNil(t, due)
	assert.True(t, due.After(marked), "the mark moves to the time of the failed render")

	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, gh.ConclusionSuccess, e.applyCheckOn(sha).Conclusion)
	assert.Nil(t, e.storedRun(apply.ID).RenderDueAt)
}
