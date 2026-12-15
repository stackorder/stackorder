//go:build integration

package runs_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

const planWorkflowPath = ".github/workflows/stackorder-plan.yml"

func (e *env) planWorkflowRun(job planJob, status string) gh.WorkflowRun {
	e.t.Helper()
	id, err := job.p.Claims.RunIDInt()
	require.NoError(e.t, err)
	return e.gh.AddWorkflowRun(repoName, gh.WorkflowRun{
		ID: id, Name: "stackorder plan", Path: planWorkflowPath, Event: "pull_request", HeadSHA: headSHA, Status: status,
	})
}

func (e *env) completePlanWorkflow(wr gh.WorkflowRun, conclusion string) {
	e.t.Helper()
	done := e.gh.CompleteWorkflowRun(repoName, wr.ID, conclusion)
	require.NoError(e.t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("completed", repoName, done)))
}

func withAttempt(job planJob, attempt int) planJob {
	c := *job.p.Claims
	c.RunAttempt = fmt.Sprint(attempt)
	return planJob{p: principal.Principal{Kind: principal.OIDC, Login: c.Actor, Claims: &c}}
}

func TestPullRequestPlanWorkflowRunCompletedWithoutResult(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlan(7, headSHA)
	require.Greater(t, len(resp.Affected), 1)
	reported := resp.Affected[0].Key
	_, err := e.svc.RecordResult(e.ctx, job.p, runID, reported, planResult(reported, headSHA, 1))
	require.NoError(t, err)
	wr := e.planWorkflowRun(job, gh.RunStatusInProgress)

	require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("in_progress", repoName, wr)))
	assert.Equal(t, v1.RunPlanning, e.run(runID).Status, "a running workflow run closes nothing")

	e.completePlanWorkflow(wr, gh.ConclusionFailure)
	r := e.run(runID)
	assert.Equal(t, v1.RunFailed, r.Status)
	var unreported []string
	for key, st := range stackStatuses(r) {
		if key == reported {
			assert.Equal(t, v1.StackPlanned, st)
			continue
		}
		assert.Equal(t, v1.StackUnknown, st, key)
		unreported = append(unreported, key)
	}
	require.Len(t, r.Warnings, 1)
	assert.Contains(t, r.Warnings[0], fmt.Sprintf("workflow run %d ended (failure) without reporting the plan of `", wr.ID))
	for _, key := range unreported {
		assert.Contains(t, r.Warnings[0], "`"+key+"`")
		c := e.check(report.StackCheckName(report.CheckPlan, key))
		assert.Equal(t, gh.CheckRunCompleted, c.Status, key)
		assert.Equal(t, gh.ConclusionFailure, c.Conclusion, key)
		assert.Equal(t, "Result unknown: the job ended without reporting", c.Output.Title, key)
	}
	rollup := e.check(report.CheckPlan)
	assert.Equal(t, gh.CheckRunCompleted, rollup.Status)
	assert.Equal(t, gh.ConclusionFailure, rollup.Conclusion)

	require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("completed", repoName, wr)), "a redelivered completion changes nothing")
	assert.Len(t, e.run(runID).Warnings, 1)

	_, err = e.svc.RecordResult(e.ctx, withAttempt(job, 2).p, runID, unreported[0], planResult(unreported[0], headSHA, 1))
	require.ErrorIs(t, err, principal.ErrConflict, "a re-run of the failed jobs reports to a finished run")
}

func TestPullRequestPlanWorkflowRunCompletedAfterEveryResult(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlan(7, headSHA)
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, 1))
		require.NoError(t, err)
	}
	e.completePlanWorkflow(e.planWorkflowRun(job, gh.RunStatusInProgress), gh.ConclusionSuccess)
	r := e.run(runID)
	assert.Equal(t, v1.RunPlanned, r.Status)
	assert.Empty(t, r.Warnings)
}

func TestPullRequestPlanClosedOnlyByTheAttemptItRecords(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, _ := e.startPlan(7, headSHA)
	wr := e.planWorkflowRun(job, gh.RunStatusInProgress)
	rerun := withAttempt(job, 2)
	again, err := e.svc.CreateRun(e.ctx, rerun.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	require.Equal(t, runID, again.RunID, "re-running every job reuses the open run")

	late := wr
	late.Status, late.Conclusion, late.RunAttempt = gh.RunStatusCompleted, gh.ConclusionCancelled, 1
	require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("completed", repoName, late)))
	assert.Equal(t, v1.RunPlanning, e.run(runID).Status, "the completion of an earlier attempt does not close the re-run")

	wr.RunAttempt = 2
	e.gh.AddWorkflowRun(repoName, wr)
	e.completePlanWorkflow(wr, gh.ConclusionFailure)
	assert.Equal(t, v1.RunFailed, e.run(runID).Status)
}

func TestPullRequestPlanReRunRegisteredWhileClosingKeepsTheRunOpen(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, _ := e.startPlan(7, headSHA)
	wr := e.planWorkflowRun(job, gh.RunStatusInProgress)
	e.gh.BeforeNext("GET /repos/{owner}/{repo}/pulls/{pull_number}", func() {
		_, err := e.svc.CreateRun(e.ctx, withAttempt(job, 2).p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
		assert.NoError(t, err)
	})

	first := wr
	first.Status, first.Conclusion, first.RunAttempt = gh.RunStatusCompleted, gh.ConclusionFailure, 1
	require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("completed", repoName, first)))
	r := e.run(runID)
	assert.Equal(t, v1.RunPlanning, r.Status, "a re-run registered while the first attempt's completion is handled keeps the run open")
	assert.Empty(t, r.Warnings)
	for key, st := range stackStatuses(r) {
		assert.NotEqual(t, v1.StackUnknown, st, key)
	}
}

func TestPullRequestPlanOfAnOlderHeadIsSupersededWhenItsWorkflowRunEnds(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, _ := e.startPlan(7, headSHA)
	wr := e.planWorkflowRun(job, gh.RunStatusInProgress)
	e.openPull(7, newHeadSHA)

	e.completePlanWorkflow(wr, gh.ConclusionCancelled)
	r := e.run(runID)
	assert.Equal(t, v1.RunSuperseded, r.Status)
	assert.Empty(t, r.Warnings)
	for key, st := range stackStatuses(r) {
		assert.NotEqual(t, v1.StackUnknown, st, key)
	}
}

func TestPullRequestPlanBehindAFullPageOfNewerPlansIsSuperseded(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, _ := e.startPlan(7, headSHA)
	wr := e.planWorkflowRun(job, gh.RunStatusInProgress)
	for range 500 {
		_, err := e.st.CreateRun(e.ctx, store.CreateRunParams{RepoID: e.repo.ID, SHA: headSHA, PRNumber: 7, Trigger: v1.TriggerComment, Mode: v1.ModePlan, Status: v1.RunFailed})
		require.NoError(t, err)
	}
	e.openPull(7, newHeadSHA)

	e.completePlanWorkflow(wr, gh.ConclusionCancelled)
	assert.Equal(t, v1.RunSuperseded, e.run(runID).Status, "the run is superseded however many plans of the pull request are newer")
}

func TestPullRequestPlanWithoutStacksFailsWhenItsWorkflowRunEnds(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	wr := e.planWorkflowRun(job, gh.RunStatusInProgress)

	e.completePlanWorkflow(wr, gh.ConclusionFailure)
	r := e.run(created.RunID)
	assert.Equal(t, v1.RunFailed, r.Status, "a run that never received its stacks does not pass as planned")
	assert.Equal(t, []string{fmt.Sprintf("workflow run %d ended (failure) without reporting the affected stacks", wr.ID)}, r.Warnings)
	rollup := e.check(report.CheckPlan)
	assert.Equal(t, gh.CheckRunCompleted, rollup.Status)
	assert.Equal(t, gh.ConclusionFailure, rollup.Conclusion)
}

func TestPullRequestPlanClosedWhileItsGraphIsResolvedRefusesTheGraph(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	wr := e.planWorkflowRun(job, gh.RunStatusInProgress)
	closed := false
	e.gh.BeforeNext("GET /repos/{owner}/{repo}/contents/{path...}", func() {
		e.completePlanWorkflow(wr, gh.ConclusionCancelled)
		closed = true
	})

	_, err = e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{Graph: testGraph(headSHA), ChangedPaths: []string{"modules/vpc/main.tf"}})
	require.True(t, closed, "the workflow run ended while the graph was resolved")
	require.ErrorIs(t, err, principal.ErrConflict)
	r := e.run(created.RunID)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Empty(t, stackStatuses(r), "a closed run takes no stacks")
	assert.Equal(t, []string{fmt.Sprintf("workflow run %d ended (cancelled) without reporting the affected stacks", wr.ID)}, r.Warnings)
}

func TestReconcileClosesPullRequestPlansWhoseWorkflowRunEnded(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, _ := e.startPlan(7, headSHA)
	wr := e.planWorkflowRun(job, gh.RunStatusInProgress)
	e.openPull(8, headSHA)
	gone, goneID, _ := e.startPlan(8, headSHA)
	goneRun, err := gone.p.Claims.RunIDInt()
	require.NoError(t, err)

	e.gh.CompleteWorkflowRun(repoName, wr.ID, gh.ConclusionFailure)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, v1.RunPlanning, e.run(runID).Status, "a run younger than the grace period is left to its webhook")
	assert.Equal(t, v1.RunPlanning, e.run(goneID).Status)

	e.gh.AddWorkflowRun(repoName, gh.WorkflowRun{ID: wr.ID, Name: wr.Name, Path: planWorkflowPath, Event: "pull_request", HeadSHA: headSHA, Status: gh.RunStatusInProgress})
	e.clock.Advance(3 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, v1.RunPlanning, e.run(runID).Status, "a workflow run still running closes nothing")
	gr := e.run(goneID)
	assert.Equal(t, v1.RunFailed, gr.Status, "a workflow run GitHub no longer has closes its run")
	require.Len(t, gr.Warnings, 1)
	assert.Contains(t, gr.Warnings[0], fmt.Sprintf("workflow run %d no longer exists and never reported the plan of", goneRun))

	e.gh.CompleteWorkflowRun(repoName, wr.ID, gh.ConclusionFailure)
	e.gh.FailNext("GET /repos/{owner}/{repo}/actions/runs/{run_id}", http.StatusForbidden, 1)
	require.Error(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, v1.RunPlanning, e.run(runID).Status, "a failed lookup closes nothing")

	require.NoError(t, e.svc.Reconcile(e.ctx))
	r := e.run(runID)
	assert.Equal(t, v1.RunFailed, r.Status)
	for key, st := range stackStatuses(r) {
		assert.Equal(t, v1.StackUnknown, st, key)
	}
	require.Len(t, r.Warnings, 1)
	assert.Contains(t, r.Warnings[0], fmt.Sprintf("workflow run %d ended (failure) without reporting the plan of", wr.ID))
}

func TestReconcileReachesPullRequestPlansBehindAFullPage(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, _ := e.startPlan(7, headSHA)
	wr := e.planWorkflowRun(job, gh.RunStatusInProgress)
	for range 500 {
		_, err := e.st.CreateRun(e.ctx, store.CreateRunParams{RepoID: e.repo.ID, SHA: headSHA, Trigger: v1.TriggerManual, Mode: v1.ModePlan, Status: v1.RunPlanning})
		require.NoError(t, err)
	}
	e.gh.CompleteWorkflowRun(repoName, wr.ID, gh.ConclusionFailure)
	e.clock.Advance(3 * time.Minute)

	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, v1.RunPlanning, e.run(runID).Status, "a pass reads one page of open plan runs, newest first")
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, v1.RunFailed, e.run(runID).Status, "the next pass picks up where the last one stopped")
}

func TestReconcileResumesAnInterruptedPassAfterTheLastPlanItHandled(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	older, olderID, _ := e.startPlan(7, headSHA)
	olderRun := e.planWorkflowRun(older, gh.RunStatusInProgress)
	e.openPull(8, headSHA)
	newer, newerID, _ := e.startPlan(8, headSHA)
	newerRun := e.planWorkflowRun(newer, gh.RunStatusInProgress)
	e.gh.CompleteWorkflowRun(repoName, olderRun.ID, gh.ConclusionFailure)
	e.clock.Advance(3 * time.Minute)

	const lookup = "GET /repos/{owner}/{repo}/actions/runs/{run_id}"
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	e.gh.BeforeNext(lookup, func() { e.gh.BeforeNext(lookup, cancel) })
	require.Error(t, e.svc.Reconcile(ctx))
	assert.Equal(t, v1.RunPlanning, e.run(olderID).Status, "the pass ended while it looked up the older run")

	e.gh.CompleteWorkflowRun(repoName, newerRun.ID, gh.ConclusionFailure)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, v1.RunFailed, e.run(olderID).Status, "the next pass resumes at the run the last one did not finish")
	assert.Equal(t, v1.RunPlanning, e.run(newerID).Status, "the next pass does not go back to runs the last one handled")

	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, v1.RunFailed, e.run(newerID).Status, "a pass after the last page starts again from the newest run")
}
