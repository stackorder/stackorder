//go:build integration

package runs_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
	"github.com/stackorder/stackorder/internal/testutil/ghfake"
)

func skipEmptyConfig(mode v1.ApplyMode) *v1.RepoConfig {
	cfg := baseConfig()
	cfg.Apply.Mode = mode
	cfg.Apply.SkipEmptyPlans = true
	return cfg
}

func (e *env) plannedWith(pr int, head string, adds map[string]int, failed ...string) []string {
	e.t.Helper()
	e.openPull(pr, head)
	job, runID, resp := e.startPlan(pr, head, vpc+"/main.tf")
	for _, key := range failed {
		_, err := e.svc.RecordCheck(e.ctx, job.p, runID, key, "policy", v1.CheckVerdict{Status: v1.CheckFail, Summary: "public bucket"})
		require.NoError(e.t, err)
	}
	keys := make([]string, 0, len(resp.Affected))
	for _, a := range resp.Affected {
		keys = append(keys, a.Key)
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, head, adds[a.Key]))
		require.NoError(e.t, err)
	}
	return keys
}

func (e *env) applyChecksAt(sha string) []ghfake.CheckRun {
	var out []ghfake.CheckRun
	for _, c := range e.checksNamed(report.CheckApply) {
		if c.HeadSHA == sha {
			out = append(out, c)
		}
	}
	return out
}

func TestEmptyPlansPassTheApplyCheckWithoutAnApply(t *testing.T) {
	cfg := skipEmptyConfig(v1.ApplyBeforeMerge)
	cfg.Apply.RequireApprovals = 1
	e := newEnv(t, cfg)
	keys := e.plannedWith(7, headSHA, nil)
	require.Contains(t, keys, vpc)
	planned := len(e.gh.Dispatches())

	apply := e.check(report.CheckApply)
	assert.Equal(t, headSHA, apply.HeadSHA)
	assert.Equal(t, gh.ConclusionSuccess, apply.Conclusion, "a changed stack whose plan is empty leaves nothing to apply")
	assert.Equal(t, "Nothing to apply: every plan is empty", apply.Output.Title)

	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "Every affected stack plans no changes at 3333333, so there is nothing to apply")
	assert.Empty(t, e.applyRuns(7), "an apply of empty plans is answered, not run")
	assert.Empty(t, e.dispatchesFrom(planned))
	assert.Empty(t, e.locks())
}

func TestEmptyPlansNeedAnApplyWithoutSkipEmptyPlans(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWith(7, headSHA, nil)
	assert.Empty(t, e.applyChecksAt(headSHA), "without apply.skip_empty_plans the apply check waits for an apply")

	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	statuses := stackStatuses(apply)
	assert.Equal(t, v1.StackPlanned, statuses[vpc], "a changed stack is applied even when its plan is empty")
	assert.Equal(t, v1.StackNoop, statuses[eks])
	assert.Equal(t, v1.StackNoop, statuses[apps])
	assert.Equal(t, map[string]int{vpc: 7}, e.locks(), "a no-op stack is not locked")
}

func TestAFailedCheckKeepsTheApplyCheckOfEmptyPlansPending(t *testing.T) {
	e := newEnv(t, skipEmptyConfig(v1.ApplyBeforeMerge))
	e.plannedWith(7, headSHA, nil, eks)
	assert.Contains(t, e.sticky(7), "| policy | fail | public bucket |")
	assert.Empty(t, e.applyChecksAt(headSHA), "a failed named check keeps stackorder/apply pending")

	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "check `policy` failed: public bucket")
	assert.Empty(t, e.applyRuns(7))
}

func TestApplySkipsEmptyPlansAndLocksOnlyWhatItApplies(t *testing.T) {
	e := newEnv(t, skipEmptyConfig(v1.ApplyBeforeMerge))
	e.plannedWith(7, headSHA, map[string]int{eks: 1})
	assert.Empty(t, e.applyChecksAt(headSHA), "a plan with changes still needs an apply")
	planned := len(e.gh.Dispatches())

	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	statuses := stackStatuses(apply)
	assert.Equal(t, v1.StackNoop, statuses[vpc], "a changed stack whose plan is empty is a no-op")
	assert.Equal(t, v1.StackPlanned, statuses[eks])
	assert.Equal(t, v1.StackNoop, statuses[apps])
	assert.Equal(t, map[string]int{eks: 7}, e.locks())
	ds := e.dispatchesFrom(planned)
	require.Len(t, ds, 1)
	assert.Equal(t, []string{eks}, entryKeys(entries(t, ds[0])))
	e.reportAll(ds[0], nil)
	assert.Equal(t, v1.RunApplied, e.run(apply.ID).Status)
	assert.Equal(t, gh.ConclusionSuccess, e.check(report.CheckApply).Conclusion)
}

func TestMergeOfEmptyPlansAppliesNothingOnMerge(t *testing.T) {
	e := newEnv(t, skipEmptyConfig(v1.ApplyOnMerge))
	e.plannedWith(7, headSHA, nil)
	planned, posted := len(e.gh.Dispatches()), len(e.comments(7))
	e.gh.SetRef(repoName, "heads/main", mergeSHA)
	e.merge(7, mergeSHA, headSHA)
	assert.Empty(t, e.applyRuns(7), "a merge whose plans are all empty creates no apply")
	assert.Empty(t, e.dispatchesFrom(planned), "and asks for no environment approval")
	assert.Len(t, e.comments(7), posted)

	other := newEnv(t, func() *v1.RepoConfig { c := baseConfig(); c.Apply.Mode = v1.ApplyOnMerge; return c }())
	other.plannedWith(7, headSHA, nil)
	other.gh.SetRef(repoName, "heads/main", mergeSHA)
	other.merge(7, mergeSHA, headSHA)
	runs, _, err := other.st.ListRuns(other.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModeApply})
	require.NoError(t, err)
	require.Len(t, runs, 1, "without apply.skip_empty_plans the merge applies the changed stack")
}

func TestEmptyPlansTakenBeforeAnEarlierApplyFinishedKeepTheApplyCheckPending(t *testing.T) {
	e := newEnv(t, skipEmptyConfig(v1.ApplyBeforeMerge))
	e.planReported(7, testGraph(headSHA), vpc+"/main.tf")
	from := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder apply")
	inFlight := e.applyRun(7)
	require.Equal(t, v1.RunApplying, inFlight.Status)

	e.planReportedWith(7, testGraph(newHeadSHA), 0, "README.md")
	for i := from; i < len(e.gh.Dispatches()); i++ {
		e.reportAll(e.gh.Dispatches()[i], nil)
	}
	require.Equal(t, v1.RunApplied, e.run(inFlight.ID).Status)
	assert.Empty(t, e.applyChecksAt(newHeadSHA), "an empty plan taken while the apply ran may not show what it changed")
	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "planned before an earlier apply of this pull request finished")

	e.clock.Set(time.Now().Add(time.Minute))
	e.planReportedWith(7, testGraph(newHeadSHA), 0, "README.md")
	checks := e.applyChecksAt(newHeadSHA)
	require.NotEmpty(t, checks)
	assert.Equal(t, gh.ConclusionSuccess, checks[len(checks)-1].Conclusion)
	assert.Equal(t, "Nothing to apply: every plan is empty", checks[len(checks)-1].Output.Title)
}

func TestAnotherPullRequestsLockOnAnEmptyPlanDoesNotRefuseTheApply(t *testing.T) {
	e := newEnv(t, skipEmptyConfig(v1.ApplyBeforeMerge))
	e.plannedWith(8, newHeadSHA, map[string]int{vpc: 1})
	e.comment(8, applier, "stackorder apply")
	require.Equal(t, map[string]int{vpc: 8}, e.locks())

	e.plannedWith(7, headSHA, map[string]int{eks: 1})
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	statuses := stackStatuses(apply)
	assert.Equal(t, v1.StackNoop, statuses[vpc], "the apply skips the empty plan of the stack #8 holds")
	assert.Equal(t, v1.StackPlanned, statuses[eks])
	assert.Equal(t, map[string]int{vpc: 8, eks: 7}, e.locks())
}

func TestEmptyPlansAfterAFailedApplyPassTheApplyCheck(t *testing.T) {
	e := newEnv(t, skipEmptyConfig(v1.ApplyBeforeMerge))
	e.plannedWith(7, headSHA, map[string]int{eks: 1})
	planned := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder apply")
	failed := e.applyRun(7)
	ds := e.dispatchesFrom(planned)
	require.Len(t, ds, 1)
	e.reportAll(ds[0], map[string]bool{eks: false})
	require.Equal(t, v1.RunFailed, e.run(failed.ID).Status)
	checks := e.applyChecksAt(headSHA)
	require.NotEmpty(t, checks)
	require.Equal(t, gh.ConclusionFailure, checks[len(checks)-1].Conclusion)

	e.clock.Set(time.Now().Add(time.Minute))
	e.plannedWith(7, headSHA, nil)
	checks = e.applyChecksAt(headSHA)
	assert.Equal(t, gh.ConclusionSuccess, checks[len(checks)-1].Conclusion, "fresh empty plans after the failed apply settled leave nothing to apply")
	assert.Equal(t, "Nothing to apply: every plan is empty", checks[len(checks)-1].Output.Title)
}

func TestAPlanWithChangesWithdrawsTheApplyCheckOfEmptyPlans(t *testing.T) {
	e := newEnv(t, skipEmptyConfig(v1.ApplyBeforeMerge))
	e.plannedWith(7, headSHA, nil)
	checks := e.applyChecksAt(headSHA)
	require.Len(t, checks, 1)
	require.Equal(t, gh.ConclusionSuccess, checks[0].Conclusion)

	e.plannedWith(7, headSHA, map[string]int{eks: 1})
	checks = e.applyChecksAt(headSHA)
	require.Len(t, checks, 1)
	assert.Equal(t, gh.ConclusionActionRequired, checks[0].Conclusion, "a plan of the same head with changes needs an apply again")
	assert.Equal(t, "Not applied: the plans of the head commit are no longer all empty", checks[0].Output.Title)

	planned := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder apply")
	ds := e.dispatchesFrom(planned)
	require.Len(t, ds, 1)
	e.reportAll(ds[0], nil)
	checks = e.applyChecksAt(headSHA)
	assert.Equal(t, gh.ConclusionSuccess, checks[len(checks)-1].Conclusion)
	assert.Equal(t, gh.ConclusionActionRequired, checks[0].Conclusion, "the apply's own check, created later, carries the result")
}

func TestAnEmptyPlanOfAStackAnApplyStillDeploysKeepsTheApplyCheckPending(t *testing.T) {
	e := newEnv(t, skipEmptyConfig(v1.ApplyBeforeMerge))
	e.plannedWith(7, headSHA, map[string]int{vpc: 1})
	e.comment(7, applier, "stackorder apply")
	inFlight := e.applyRun(7)
	require.Equal(t, v1.StackPlanned, stackStatuses(inFlight)[vpc])
	e.comment(7, applier, "stackorder unlock "+vpc)
	require.Empty(t, e.locks())

	e.plannedWith(7, newHeadSHA, nil)
	plans, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModePlan, Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, plans)
	rows, err := e.st.GetRunStacks(e.ctx, plans[0].ID)
	require.NoError(t, err)
	for _, rs := range rows {
		require.NotContains(t, rs.Reasons, v1.ReasonApplied, "with its lock released %s carries no applied reason", rs.Key)
	}
	assert.Empty(t, e.applyChecksAt(newHeadSHA), "the earlier apply may still deploy vpc, so its empty plan is out of date")
}

func TestAPlanRequestedBeforeAFailedApplyFinishedKeepsTheApplyCheckPending(t *testing.T) {
	e := newEnv(t, skipEmptyConfig(v1.ApplyBeforeMerge))
	e.plannedWith(7, headSHA, map[string]int{eks: 1})
	planned := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder apply")
	failed := e.applyRun(7)
	ds := e.dispatchesFrom(planned)
	require.Len(t, ds, 1)

	job, runID, resp := e.startPlan(7, headSHA, vpc+"/main.tf")
	e.reportAll(ds[0], map[string]bool{eks: false})
	require.Equal(t, v1.RunFailed, e.run(failed.ID).Status)
	e.clock.Set(time.Now().Add(time.Minute))
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, 0))
		require.NoError(t, err)
	}
	checks := e.applyChecksAt(headSHA)
	require.NotEmpty(t, checks)
	assert.NotEqual(t, gh.ConclusionSuccess, checks[len(checks)-1].Conclusion,
		"a plan run created while the apply ran may have read the state before it failed")
}

func TestTheGateNamesAnotherPullRequestsLockOnAnEmptyPlanThatIsPlannedAgain(t *testing.T) {
	e := newEnv(t, skipEmptyConfig(v1.ApplyBeforeMerge))
	e.plannedWith(8, newHeadSHA, map[string]int{eks: 1})
	e.comment(8, applier, "stackorder apply")
	require.Equal(t, map[string]int{eks: 8}, e.locks())

	e.plannedWithVPCOutputs(7, 1, map[string]int{eks: 0, apps: 0})
	runs, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModePlan, Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, runs)
	failures, err := e.svc.EvaluateApplyGate(e.ctx, &runs[0], applier, nil)
	require.NoError(t, err)
	var locked []string
	for _, f := range failures {
		if f.Layer == report.LayerLocks {
			locked = append(locked, f.Stacks...)
		}
	}
	assert.Equal(t, []string{eks}, locked, "eks plans empty but is planned again after vpc's outputs change, so it takes its lock")
}

func TestAnEmptyPlanReportedAfterAnEarlierApplyFinishedIsStaleWhenItsRunStartedDuringIt(t *testing.T) {
	e := newEnv(t, skipEmptyConfig(v1.ApplyBeforeMerge))
	e.plannedWith(7, headSHA, map[string]int{vpc: 1})
	planned := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder apply")
	inFlight := e.applyRun(7)
	ds := e.dispatchesFrom(planned)
	require.Len(t, ds, 1)

	e.openPull(7, newHeadSHA)
	job, runID, resp := e.startPlan(7, newHeadSHA, vpc+"/main.tf")
	e.reportAll(ds[0], nil)
	require.Equal(t, v1.RunApplied, e.run(inFlight.ID).Status)
	e.clock.Set(time.Now().Add(time.Minute))
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, newHeadSHA, 0))
		require.NoError(t, err)
	}
	assert.Empty(t, e.applyChecksAt(newHeadSHA), "the plan run was created before the apply finished, whenever its job was heard of")
}

func TestAnotherPullRequestsApplyMakesAnEmptyPlanStale(t *testing.T) {
	e := newEnv(t, skipEmptyConfig(v1.ApplyBeforeMerge))
	e.plannedWith(7, headSHA, nil)
	checks := e.applyChecksAt(headSHA)
	require.Len(t, checks, 1)
	require.Equal(t, gh.ConclusionSuccess, checks[0].Conclusion)

	e.plannedWith(8, newHeadSHA, map[string]int{vpc: 1})
	planned := len(e.gh.Dispatches())
	e.comment(8, applier, "stackorder apply")
	for _, d := range e.dispatchesFrom(planned) {
		e.reportAll(d, nil)
	}
	require.Equal(t, v1.RunApplied, e.applyRun(8).Status)

	checks = e.applyChecksAt(headSHA)
	assert.Equal(t, gh.ConclusionActionRequired, checks[len(checks)-1].Conclusion, "#8 changed vpc after the empty plan of #7 started")
	assert.Contains(t, checks[len(checks)-1].Output.Title, "Stale")
	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "applied by #8")
	assert.Empty(t, e.applyRuns(7))
}

func TestEmptyPlansPassTheApplyCheckOnlyOnceTheirPlanJobsSucceed(t *testing.T) {
	e := newEnv(t, skipEmptyConfig(v1.ApplyBeforeMerge))
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlan(7, headSHA, vpc+"/main.tf")
	wr := e.planWorkflowRun(job, gh.RunStatusInProgress)
	jobs := make([]gh.WorkflowJob, 0, len(resp.Affected))
	for _, a := range resp.Affected {
		jobs = append(jobs, gh.WorkflowJob{Name: planJobName(a.Key), RunAttempt: 1, Status: gh.RunStatusInProgress})
	}
	e.gh.SetJobs(repoName, wr.ID, jobs)
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, 0))
		require.NoError(t, err)
	}
	assert.Empty(t, e.applyChecksAt(headSHA), "a plan job still running may fail after it reported")

	for i := range jobs {
		jobs[i].Status, jobs[i].Conclusion = gh.RunStatusCompleted, gh.ConclusionSuccess
	}
	e.gh.SetJobs(repoName, wr.ID, jobs)
	e.endPlanJob(wr.ID, 1, planJobName(vpc), gh.ConclusionSuccess)
	checks := e.applyChecksAt(headSHA)
	require.NotEmpty(t, checks)
	assert.Equal(t, gh.ConclusionSuccess, checks[len(checks)-1].Conclusion)
	assert.Equal(t, "Nothing to apply: every plan is empty", checks[len(checks)-1].Output.Title)
}

func TestAPlanJobEndingRendersTheEmptyPlansOfAFailedRunThatStillCounts(t *testing.T) {
	e := newEnv(t, skipEmptyConfig(v1.ApplyBeforeMerge))
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlan(7, headSHA, vpc+"/main.tf")
	wr := e.planWorkflowRun(job, gh.RunStatusInProgress)
	jobs := make([]gh.WorkflowJob, 0, len(resp.Affected))
	for _, a := range resp.Affected {
		res, j := planResult(a.Key, headSHA, 0), gh.WorkflowJob{Name: planJobName(a.Key), RunAttempt: 1, Status: gh.RunStatusInProgress}
		if a.Key == vpc {
			res = v1.StackResult{Mode: v1.ModePlan, Status: v1.ResultFailure, ExitCode: 1}
			j.Status, j.Conclusion = gh.RunStatusCompleted, gh.ConclusionFailure
		}
		jobs = append(jobs, j)
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, res)
		require.NoError(t, err)
	}
	e.gh.SetJobs(repoName, wr.ID, jobs)
	require.Equal(t, v1.RunFailed, e.run(runID).Status)

	from := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder plan "+vpc)
	ds := e.dispatchesFrom(from)
	require.Len(t, ds, 1)
	require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("requested", repoName, gh.WorkflowRun{ID: ds[0].RunID})))
	e.succeedJobs(ds[0])
	_, err := e.svc.RecordResult(e.ctx, e.dispatchJob(ds[0].RunID, v1.DefaultEnvironment), ds[0].Inputs["run_id"], vpc, planResult(vpc, headSHA, 0))
	require.NoError(t, err)
	for _, c := range e.applyChecksAt(headSHA) {
		require.NotEqual(t, gh.ConclusionSuccess, c.Conclusion, "the failed run's plan jobs of eks and apps are still running")
	}

	for i := range jobs {
		if jobs[i].Status != gh.RunStatusCompleted {
			jobs[i].Status, jobs[i].Conclusion = gh.RunStatusCompleted, gh.ConclusionSuccess
		}
	}
	e.gh.SetJobs(repoName, wr.ID, jobs)
	e.endPlanJob(wr.ID, 1, planJobName(eks), gh.ConclusionSuccess)
	checks := e.applyChecksAt(headSHA)
	require.NotEmpty(t, checks)
	assert.Equal(t, gh.ConclusionSuccess, checks[len(checks)-1].Conclusion, "the job's end renders the failed run whose plans still count")
}
