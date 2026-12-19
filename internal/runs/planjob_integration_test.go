//go:build integration

package runs_test

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

func (e *env) endPlanJob(workflowRunID int64, attempt int, name, conclusion string) {
	e.t.Helper()
	job := gh.WorkflowJob{
		ID: workflowRunID*10 + int64(attempt), RunID: workflowRunID, RunAttempt: attempt, Name: name,
		Status: gh.RunStatusCompleted, Conclusion: conclusion,
		HTMLURL: fmt.Sprintf("https://github.com/acme/infra/actions/runs/%d/job/%d", workflowRunID, attempt),
	}
	require.NoError(e.t, e.svc.HandleWorkflowJob(e.ctx, e.gh.WorkflowJobEvent("completed", repoName, job)))
}

func (e *env) stackRow(runID, key string) store.RunStack {
	e.t.Helper()
	st, err := e.st.GetStackByKey(e.ctx, repoID, key)
	require.NoError(e.t, err)
	rs, err := e.st.GetRunStack(e.ctx, uuid.MustParse(runID), st.ID)
	require.NoError(e.t, err)
	return rs
}

func planJobName(key string) string { return "plan " + key }

func TestPlanJobEndingAfterItsReportFailsThePlan(t *testing.T) {
	e := newEnv(t, baseConfig())
	var job planJob
	runID := e.plannedGraphWith(7, testGraph(headSHA), func(j planJob, _ string) { job = j })
	wr, err := job.p.Claims.RunIDInt()
	require.NoError(t, err)
	require.Equal(t, v1.RunPlanned, e.run(runID).Status)

	e.endPlanJob(wr, 1, planJobName(vpc), gh.ConclusionSuccess)
	e.endPlanJob(wr, 2, planJobName(vpc), gh.ConclusionFailure)
	e.endPlanJob(wr+1, 1, planJobName(vpc), gh.ConclusionFailure)
	assert.Equal(t, v1.StackPlanned, e.stackRow(runID, vpc).Status, "a successful job, another attempt or another workflow run leaves the plan")
	assert.Equal(t, v1.RunPlanned, e.run(runID).Status)

	e.endPlanJob(wr, 1, planJobName(vpc), gh.ConclusionFailure)
	row := e.stackRow(runID, vpc)
	assert.Equal(t, v1.StackFailed, row.Status)
	assert.Contains(t, row.ErrorText, "the plan job ended (failure) after it reported the plan")
	r := e.run(runID)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Equal(t, v1.StackPlanned, stackStatuses(r)[eks], "other stacks keep their plans")
	c := e.check(report.StackCheckName(report.CheckPlan, vpc))
	assert.Equal(t, gh.ConclusionFailure, c.Conclusion)
	assert.Equal(t, gh.ConclusionFailure, e.check(report.CheckPlan).Conclusion)

	e.endPlanJob(wr, 1, planJobName(vpc), gh.ConclusionFailure)
	assert.Equal(t, v1.StackFailed, e.stackRow(runID, vpc).Status, "a redelivery changes nothing")

	e.comment(7, applier, "stackorder apply")
	body := e.lastComment(7)
	assert.Contains(t, body, "**`stackorder apply` was refused.** Nothing was dispatched.")
	assert.Contains(t, body, "**Layer 3, plans for the head commit** (`stacks/prod/vpc`): the plan did not succeed")
	assert.Empty(t, e.gh.Dispatches())
}

func TestPlanJobFailureRedeliveryFinishesAnInterruptedFailure(t *testing.T) {
	e := newEnv(t, baseConfig())
	var job planJob
	runID := e.plannedGraphWith(7, testGraph(headSHA), func(j planJob, _ string) { job = j })
	wr, err := job.p.Claims.RunIDInt()
	require.NoError(t, err)
	row := e.stackRow(runID, vpc)
	failed, text := v1.StackFailed, "the plan job ended (failure) after it reported the plan"
	_, err = e.st.UpdateRunStack(e.ctx, row.RunID, row.StackID, store.RunStackPatch{Status: &failed, ErrorText: &text})
	require.NoError(t, err)
	require.Equal(t, v1.RunPlanned, e.run(runID).Status)

	e.endPlanJob(wr, 2, planJobName(vpc), gh.ConclusionFailure)
	assert.Equal(t, v1.RunPlanned, e.run(runID).Status, "another attempt does not finish the failure")

	e.endPlanJob(wr, 1, planJobName(vpc), gh.ConclusionFailure)
	assert.Equal(t, v1.RunFailed, e.run(runID).Status)
	assert.Equal(t, gh.ConclusionFailure, e.check(report.StackCheckName(report.CheckPlan, vpc)).Conclusion)
	assert.Equal(t, gh.ConclusionFailure, e.check(report.CheckPlan).Conclusion)
}

func TestPlanJobFailureReachesItsPlanAfterAnotherWorkflowRunTakesOverTheRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	first, runID, _ := e.startPlan(7, headSHA)
	_, err := e.svc.RecordResult(e.ctx, first.p, runID, vpc, planResult(vpc, headSHA, 1))
	require.NoError(t, err)
	second := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, second.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	require.Equal(t, runID, created.RunID, "the second workflow run takes over the planning run")
	wr, err := first.p.Claims.RunIDInt()
	require.NoError(t, err)

	e.endPlanJob(wr, 1, planJobName(vpc), gh.ConclusionFailure)
	row := e.stackRow(runID, vpc)
	assert.Equal(t, v1.StackFailed, row.Status)
	assert.Contains(t, row.ErrorText, "the plan job ended (failure) after it reported the plan")
}

func TestPlanJobEndingAfterItsReportFailsThePlanOfAFinishedRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlan(7, headSHA)
	for _, a := range resp.Affected {
		res := planResult(a.Key, headSHA, 1)
		if a.Key == apps {
			res = v1.StackResult{Mode: v1.ModePlan, Status: v1.ResultFailure, ExitCode: 1}
		}
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, res)
		require.NoError(t, err)
	}
	require.Equal(t, v1.RunFailed, e.run(runID).Status)
	wr, err := job.p.Claims.RunIDInt()
	require.NoError(t, err)

	e.endPlanJob(wr, 1, planJobName(vpc), gh.ConclusionCancelled)
	row := e.stackRow(runID, vpc)
	assert.Equal(t, v1.StackFailed, row.Status)
	assert.Contains(t, row.ErrorText, "the plan job ended (cancelled)")

	e.comment(7, applier, "stackorder apply "+vpc)
	assert.Contains(t, e.lastComment(7), "**Layer 3, plans for the head commit** (`stacks/prod/vpc`): the plan did not succeed")
	assert.Empty(t, e.gh.Dispatches())
}

func TestDispatchedPlanJobEndingAfterItsReportFailsThePlan(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder plan "+eks)
	ds := e.gh.Dispatches()
	require.Len(t, ds, 1)
	d := ds[0]
	require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("requested", repoName, gh.WorkflowRun{ID: d.RunID})))
	runID := d.Inputs["run_id"]
	_, err := e.svc.RecordResult(e.ctx, e.dispatchJob(d.RunID, v1.DefaultEnvironment), runID, eks, planResult(eks, headSHA, 1))
	require.NoError(t, err)
	require.Equal(t, v1.RunPlanned, e.run(runID).Status)

	e.endPlanJob(d.RunID, 1, "plan wave 0 "+eks, gh.ConclusionFailure)
	assert.Equal(t, v1.StackFailed, e.stackRow(runID, eks).Status)
	assert.Equal(t, v1.RunFailed, e.run(runID).Status)
}

func TestApplyGateWaitsForThePlanJobThatReportedThePlanToSucceed(t *testing.T) {
	for _, fromPlan := range []bool{true, false} {
		t.Run(fmt.Sprintf("from_plan=%t", fromPlan), func(t *testing.T) {
			cfg := baseConfig()
			cfg.Apply.FromPlan = ptr(fromPlan)
			e := newEnv(t, cfg)
			var job planJob
			e.plannedGraphWith(7, testGraph(headSHA), func(j planJob, _ string) { job = j })
			wr := e.planWorkflowRun(job, gh.RunStatusInProgress)
			setJob := func(status, conclusion string) {
				e.gh.SetJobs(repoName, wr.ID, []gh.WorkflowJob{
					{Name: planJobName(vpc), RunAttempt: 1, Status: status, Conclusion: conclusion},
					{Name: planJobName(eks), RunAttempt: 1, Status: gh.RunStatusCompleted, Conclusion: gh.ConclusionSuccess},
					{Name: planJobName(vpc), RunAttempt: 2, Status: gh.RunStatusInProgress},
				})
			}

			setJob(gh.RunStatusInProgress, "")
			e.comment(7, applier, "stackorder apply")
			body := e.lastComment(7)
			assert.Contains(t, body, "**`stackorder apply` was refused.** Nothing was dispatched.")
			assert.Contains(t, body, fmt.Sprintf("(`stacks/prod/vpc`): the plan job in workflow run %d has not finished; wait for it to succeed and try again", wr.ID))
			assert.NotContains(t, body, "the plan artifact is missing")
			assert.NotContains(t, body, "`"+eks+"`")
			assert.Empty(t, e.gh.Dispatches())

			setJob(gh.RunStatusCompleted, gh.ConclusionFailure)
			e.comment(7, applier, "stackorder apply")
			assert.Contains(t, e.lastComment(7), fmt.Sprintf("(`stacks/prod/vpc`): the plan job in workflow run %d ended (failure) after it reported the plan; comment `stackorder plan` to plan again", wr.ID),
				"a plan job whose failure webhook was lost")
			assert.Empty(t, e.gh.Dispatches())

			setJob(gh.RunStatusCompleted, gh.ConclusionSuccess)
			e.comment(7, applier, "stackorder apply")
			assert.NotEmpty(t, e.gh.Dispatches())
		})
	}
}

func TestSkippedJobNamedAfterAStackLeavesItsPlan(t *testing.T) {
	e := newEnv(t, baseConfig())
	var job planJob
	runID := e.plannedGraphWith(7, testGraph(headSHA), func(j planJob, _ string) { job = j })
	wr := e.planWorkflowRun(job, gh.RunStatusCompleted)
	lint := "lint (" + vpc + ")"
	e.gh.SetJobs(repoName, wr.ID, []gh.WorkflowJob{
		{Name: planJobName(vpc), RunAttempt: 1, Status: gh.RunStatusCompleted, Conclusion: gh.ConclusionSuccess},
		{Name: lint, RunAttempt: 1, Status: gh.RunStatusCompleted, Conclusion: gh.ConclusionSkipped},
	})

	e.endPlanJob(wr.ID, 1, planJobName(vpc), gh.ConclusionSuccess)
	e.endPlanJob(wr.ID, 1, lint, gh.ConclusionSkipped)
	assert.Equal(t, v1.StackPlanned, e.stackRow(runID, vpc).Status)
	assert.Equal(t, v1.RunPlanned, e.run(runID).Status)

	e.comment(7, applier, "stackorder apply")
	assert.NotEmpty(t, e.gh.Dispatches(), e.lastComment(7))
}

func TestApplyGateWaitsForAPlanJobNamedAfterNoStack(t *testing.T) {
	e := newEnv(t, baseConfig())
	var job planJob
	runID := e.plannedGraphWith(7, testGraph(headSHA), func(j planJob, _ string) { job = j })
	wr := e.planWorkflowRun(job, gh.RunStatusInProgress)
	setJobs := func(status, conclusion string) {
		e.gh.SetJobs(repoName, wr.ID, []gh.WorkflowJob{
			{Name: "resolve", RunAttempt: 1, Status: gh.RunStatusCompleted, Conclusion: gh.ConclusionSuccess},
			{Name: "fork-notice", RunAttempt: 1, Status: gh.RunStatusCompleted, Conclusion: gh.ConclusionSkipped},
			{Name: planJobName(eks), RunAttempt: 1, Status: gh.RunStatusCompleted, Conclusion: gh.ConclusionSuccess},
			{Name: "lint (" + vpc + ")", RunAttempt: 1, Status: gh.RunStatusCompleted, Conclusion: gh.ConclusionSuccess},
			{Name: "Terraform validation", RunAttempt: 1, Status: status, Conclusion: conclusion},
		})
	}
	keys := make([]string, 0, 4)
	for _, rs := range e.run(runID).Stacks {
		keys = append(keys, rs.Key)
	}
	require.Len(t, keys, 4)

	setJobs(gh.RunStatusCompleted, gh.ConclusionFailure)
	e.endPlanJob(wr.ID, 1, "Terraform validation", gh.ConclusionFailure)
	assert.Equal(t, v1.StackPlanned, e.stackRow(runID, vpc).Status, "a job named after no stack fails no plan")
	e.comment(7, applier, "stackorder apply")
	body := e.lastComment(7)
	assert.Contains(t, body, "**`stackorder apply` was refused.** Nothing was dispatched.")
	assert.Contains(t, body, fmt.Sprintf("job `Terraform validation` of workflow run %d is named after no stack, so it may be the plan job, and it ended (failure); comment `stackorder plan` to plan again", wr.ID))
	for _, key := range keys {
		assert.Contains(t, body, "`"+key+"`", "a successful job named after the stack need not be its plan job")
	}
	assert.Empty(t, e.gh.Dispatches())

	setJobs(gh.RunStatusInProgress, "")
	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), fmt.Sprintf("job `Terraform validation` of workflow run %d is named after no stack, so it may be the plan job, and it has not finished; wait for it to succeed and try again", wr.ID))
	assert.Empty(t, e.gh.Dispatches())

	setJobs(gh.RunStatusCompleted, gh.ConclusionSuccess)
	e.comment(7, applier, "stackorder apply")
	assert.NotEmpty(t, e.gh.Dispatches())
}

func TestApplyGateRefusesAPlanWhoseArtifactIsMissing(t *testing.T) {
	e := newEnv(t, baseConfig())
	var job planJob
	runID := e.plannedGraphWith(7, testGraph(headSHA), func(j planJob, _ string) { job = j })
	wr := e.planWorkflowRun(job, gh.RunStatusCompleted)
	keys := make([]string, 0, 4)
	for _, rs := range e.run(runID).Stacks {
		keys = append(keys, rs.Key)
	}
	require.Len(t, keys, 4)
	upload := func(keys ...string) []gh.Artifact {
		out := make([]gh.Artifact, 0, len(keys))
		for _, key := range keys {
			out = append(out, gh.Artifact{Name: v1.PlanArtifactName(key, headSHA), SizeInBytes: 1024})
		}
		return out
	}
	e.gh.SetArtifacts(repoName, wr.ID, upload(keys[0], keys[1]))

	e.comment(7, applier, "stackorder apply")
	body := e.lastComment(7)
	assert.Contains(t, body, "**`stackorder apply` was refused.** Nothing was dispatched.")
	assert.Contains(t, body, fmt.Sprintf("the plan artifact is missing from workflow run %d: the plan job has not uploaded it, or it was deleted; comment `stackorder plan` to plan again", wr.ID))
	assert.Contains(t, body, "`"+keys[2]+"`")
	assert.Contains(t, body, "`"+keys[3]+"`")
	assert.NotContains(t, body, "`"+keys[0]+"`")
	assert.NotContains(t, body, "`"+keys[1]+"`")
	assert.Empty(t, e.gh.Dispatches())

	arts := upload(keys...)
	arts[3].Expired = true
	e.gh.SetArtifacts(repoName, wr.ID, arts)
	e.comment(7, applier, "stackorder apply")
	assert.NotEmpty(t, e.gh.Dispatches(), "an expired artifact keeps the re-plan at apply time")
}

func TestApplyGateRefusesAPlanWhoseWorkflowRunIsDeleted(t *testing.T) {
	e := newEnv(t, baseConfig())
	var job planJob
	e.plannedGraphWith(7, testGraph(headSHA), func(j planJob, _ string) { job = j })
	wr := e.planWorkflowRun(job, gh.RunStatusCompleted)
	e.gh.DeleteWorkflowRun(repoName, wr.ID)

	e.comment(7, applier, "stackorder apply")
	body := e.lastComment(7)
	assert.Contains(t, body, "**`stackorder apply` was refused.** Nothing was dispatched.")
	assert.Contains(t, body, fmt.Sprintf("workflow run %d that made the plan no longer exists, and its plan artifact went with it; comment `stackorder plan` to plan again", wr.ID))
	assert.Empty(t, e.gh.Dispatches())
}

func TestApplyGateChecksNoArtifactWithoutFromPlan(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.FromPlan = ptr(false)
	e := newEnv(t, cfg)
	var job planJob
	e.plannedGraphWith(7, testGraph(headSHA), func(j planJob, _ string) { job = j })
	e.planWorkflowRun(job, gh.RunStatusCompleted)

	e.comment(7, applier, "stackorder apply")
	assert.NotEmpty(t, e.gh.Dispatches())
}
