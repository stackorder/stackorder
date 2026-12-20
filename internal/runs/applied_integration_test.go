//go:build integration

package runs_test

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

func (e *env) applyReported(pr int, results map[string]bool) v1.Run {
	e.t.Helper()
	from := len(e.gh.Dispatches())
	e.comment(pr, applier, "stackorder apply")
	apply := e.applyRun(pr)
	for i := from; i < len(e.gh.Dispatches()); i++ {
		e.reportAll(e.gh.Dispatches()[i], results)
	}
	return e.run(apply.ID)
}

func (e *env) planReported(pr int, g v1.Graph, changed ...string) *v1.ResolveResponse {
	e.t.Helper()
	return e.planReportedWith(pr, g, 1, changed...)
}

func (e *env) planReportedWith(pr int, g v1.Graph, adds int, changed ...string) *v1.ResolveResponse {
	e.t.Helper()
	e.openPull(pr, g.SHA)
	job, runID, resp := e.startPlanGraph(pr, g, changed...)
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, g.SHA, adds))
		require.NoError(e.t, err)
	}
	return resp
}

func withoutStack(g v1.Graph, key string) v1.Graph {
	g.Stacks = slices.DeleteFunc(slices.Clone(g.Stacks), func(s v1.Stack) bool { return s.Key == key })
	g.Edges = slices.DeleteFunc(slices.Clone(g.Edges), func(ed v1.Edge) bool { return ed.From.Key == key || ed.To.Key == key })
	return g
}

func affectedReasons(resp *v1.ResolveResponse) map[string][]v1.Reason {
	out := map[string][]v1.Reason{}
	for _, a := range resp.Affected {
		out[a.Key] = a.Reasons
	}
	return out
}

func TestRevertingAnAppliedStackKeepsItPlannedAndGated(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planReported(7, testGraph(headSHA), "stacks/prod/vpc/main.tf")
	applied := e.applyReported(7, nil)
	require.Equal(t, v1.RunApplied, applied.Status)
	require.Equal(t, map[string]int{vpc: 7, eks: 7, apps: 7}, e.locks())

	resp := e.planReported(7, testGraph(newHeadSHA), "README.md")
	assert.Equal(t, map[string][]v1.Reason{
		vpc:  {v1.ReasonApplied},
		eks:  {v1.ReasonDependent, v1.ReasonApplied},
		apps: {v1.ReasonReadsState, v1.ReasonApplied},
	}, affectedReasons(resp), "the reverted stacks stay affected")
	for _, c := range e.gh.CheckRuns(repoName) {
		assert.False(t, c.Name == report.CheckApply && c.HeadSHA == newHeadSHA, "no apply check before the revert is applied")
	}
	assert.NotContains(t, e.sticky(7), "No stacks are affected by this change.")

	reverted := e.applyReported(7, nil)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, eks: v1.StackApplied, apps: v1.StackApplied}, stackStatuses(reverted))
	assert.Equal(t, gh.ConclusionSuccess, e.checkAt(report.CheckApply, newHeadSHA).Conclusion)
}

func TestAnAppliedStackThatIsNoLongerPlannedFailsTheApplyCheck(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planReported(7, testGraph(headSHA), "stacks/staging/vpc/main.tf")
	e.applyReported(7, nil)
	require.Equal(t, map[string]int{staging: 7}, e.locks())

	resp := e.planReported(7, withoutStack(testGraph(newHeadSHA), staging), "stacks/staging/vpc/main.tf")
	assert.Empty(t, resp.Affected)
	assert.Contains(t, resp.Warnings, "stack stacks/staging/vpc was applied by this change and is not a stack of the graph, so it is not planned")
	assert.Equal(t, gh.ConclusionSuccess, e.checkAt(report.CheckPlan, newHeadSHA).Conclusion)
	check := e.checkAt(report.CheckApply, newHeadSHA)
	assert.Equal(t, gh.ConclusionFailure, check.Conclusion)
	assert.Equal(t, "Not planned: stacks/staging/vpc, which this pull request applied", check.Output.Title)
	assert.Contains(t, check.Output.Summary, "release its lock with `stackorder unlock stacks/staging/vpc`")
	assert.Contains(t, e.sticky(7), "**Applied but not planned:** this pull request applied `stacks/staging/vpc`")

	e.comment(7, applier, "stackorder unlock "+staging)
	assert.Empty(t, e.locks())
	check = e.checkAt(report.CheckApply, newHeadSHA)
	assert.Equal(t, gh.ConclusionSuccess, check.Conclusion, "the unlock renders the plan again")
	assert.Equal(t, "No stacks affected", check.Output.Title)
	assert.NotContains(t, e.sticky(7), "Applied but not planned")
}

func TestTheRenderAfterAnUnlockIsRetried(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planReported(7, testGraph(headSHA), "stacks/staging/vpc/main.tf")
	e.applyReported(7, nil)
	e.planReported(7, withoutStack(testGraph(newHeadSHA), staging), "stacks/staging/vpc/main.tf")
	require.Equal(t, gh.ConclusionFailure, e.checkAt(report.CheckApply, newHeadSHA).Conclusion)
	plans, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModePlan, Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, plans)

	e.gh.FailNext("POST /repos/{owner}/{repo}/check-runs", http.StatusServiceUnavailable, 1000)
	e.gh.FailNext(patchCheckRun, http.StatusServiceUnavailable, 1000)
	released, err := e.svc.UnlockByKey(e.ctx, applier, v1.UnlockRequest{Repo: repoName, StackKey: staging})
	require.NoError(t, err)
	require.Len(t, released.Released, 1)
	assert.Equal(t, gh.ConclusionFailure, e.checkAt(report.CheckApply, newHeadSHA).Conclusion, "the render after the unlock failed")
	require.NotNil(t, e.storedRun(plans[0].ID.String()).RenderDueAt, "the unlock leaves the plan due for a render")

	e.gh.ClearFailures()
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	check := e.checkAt(report.CheckApply, newHeadSHA)
	assert.Equal(t, gh.ConclusionSuccess, check.Conclusion, "the retried render clears the check")
	assert.Equal(t, "No stacks affected", check.Output.Title)
	assert.Nil(t, e.storedRun(plans[0].ID.String()).RenderDueAt)
}

func TestAStackWhoseApplyChangedNothingIsNotKeptAffected(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planReported(7, testGraph(headSHA), "stacks/prod/vpc/main.tf")
	e.applyReported(7, map[string]bool{vpc: false})
	require.Equal(t, map[string]v1.StackStatus{vpc: v1.StackFailed, eks: v1.StackBlocked, apps: v1.StackBlocked}, stackStatuses(e.applyRun(7)))
	require.Equal(t, map[string]int{vpc: 7, eks: 7, apps: 7}, e.locks())

	resp := e.planReported(7, testGraph(newHeadSHA), "README.md")
	assert.Equal(t, map[string][]v1.Reason{
		vpc:  {v1.ReasonApplied},
		eks:  {v1.ReasonDependent},
		apps: {v1.ReasonReadsState},
	}, affectedReasons(resp), "a failed apply may have changed its stack, a blocked one did not")
}

func TestRevertingAStackWhoseApplyHasNotStartedKeepsItPlanned(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planReported(7, testGraph(headSHA), "stacks/prod/vpc/main.tf")
	from := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder apply")
	inFlight := e.applyRun(7)
	require.Equal(t, v1.RunApplying, inFlight.Status)
	require.Equal(t, map[string]v1.StackStatus{vpc: v1.StackPlanned, eks: v1.StackPlanned, apps: v1.StackPlanned}, stackStatuses(inFlight),
		"no job start has been reported")

	resp := e.planReported(7, testGraph(newHeadSHA), "README.md")
	assert.Equal(t, map[string][]v1.Reason{
		vpc:  {v1.ReasonApplied},
		eks:  {v1.ReasonDependent, v1.ReasonApplied},
		apps: {v1.ReasonReadsState, v1.ReasonApplied},
	}, affectedReasons(resp), "a dispatched apply may already have changed its stacks")

	for i := from; i < len(e.gh.Dispatches()); i++ {
		e.reportAll(e.gh.Dispatches()[i], nil)
	}
	require.Equal(t, v1.RunApplied, e.run(inFlight.ID).Status)
	for _, c := range e.gh.CheckRuns(repoName) {
		assert.False(t, c.Name == report.CheckApply && c.HeadSHA == newHeadSHA && c.Conclusion == gh.ConclusionSuccess,
			"the new head is not mergeable before the revert is applied")
	}
}

func TestAnEmptyPlanTakenBeforeAnEarlierApplyFinishedIsPlannedAgain(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planReported(7, testGraph(headSHA), "stacks/prod/vpc/main.tf")
	from := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder apply")
	inFlight := e.applyRun(7)
	require.Equal(t, v1.RunApplying, inFlight.Status)

	e.planReportedWith(7, testGraph(newHeadSHA), 0, "README.md")
	for i := from; i < len(e.gh.Dispatches()); i++ {
		e.reportAll(e.gh.Dispatches()[i], nil)
	}
	require.Equal(t, v1.RunApplied, e.run(inFlight.ID).Status)

	e.comment(7, applier, "stackorder apply")
	assert.Equal(t, inFlight.ID, e.applyRun(7).ID, "the empty plans taken before the apply finished are not marked noop")
	refusal := e.lastComment(7)
	assert.Contains(t, refusal, "planned before an earlier apply of this pull request finished, so the empty plan may not undo what that apply changed")
	for _, key := range []string{vpc, eks, apps} {
		assert.Contains(t, refusal, key)
	}

	e.clock.Set(time.Now().Add(time.Minute))
	e.planReportedWith(7, testGraph(newHeadSHA), 0, "README.md")
	reverted := e.applyReported(7, nil)
	assert.NotEqual(t, inFlight.ID, reverted.ID)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackNoop, eks: v1.StackNoop, apps: v1.StackNoop}, stackStatuses(reverted),
		"an empty plan taken after the apply finished is a noop")
}

func TestAnEmptyPlanCreatedBeforeAnOverlappingApplyIsPlannedAgain(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planReported(7, testGraph(headSHA), "stacks/prod/vpc/main.tf")
	from := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder apply")
	inFlight := e.applyRun(7)
	require.Equal(t, v1.RunApplying, inFlight.Status)

	e.openPull(7, newHeadSHA)
	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: newHeadSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	_, err = e.st.Pool().Exec(e.ctx, `UPDATE runs SET created_at = $2 WHERE id = $1`, created.RunID, inFlight.CreatedAt.Add(-time.Second))
	require.NoError(t, err, "the plan run was created while the apply command passed its gate")
	resp, err := e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{Graph: testGraph(newHeadSHA), ChangedPaths: []string{"README.md"}})
	require.NoError(t, err)
	require.Equal(t, map[string][]v1.Reason{
		vpc:  {v1.ReasonApplied},
		eks:  {v1.ReasonDependent, v1.ReasonApplied},
		apps: {v1.ReasonReadsState, v1.ReasonApplied},
	}, affectedReasons(resp))
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, created.RunID, a.Key, planResult(a.Key, newHeadSHA, 0))
		require.NoError(t, err)
	}
	for i := from; i < len(e.gh.Dispatches()); i++ {
		e.reportAll(e.gh.Dispatches()[i], nil)
	}
	require.Equal(t, v1.RunApplied, e.run(inFlight.ID).Status)

	e.comment(7, applier, "stackorder apply")
	assert.Equal(t, inFlight.ID, e.applyRun(7).ID, "an apply created after the plan run but active while it planned still makes its empty plans stale")
	refusal := e.lastComment(7)
	assert.Contains(t, refusal, "planned before an earlier apply of this pull request finished")
	for _, key := range []string{vpc, eks, apps} {
		assert.Contains(t, refusal, key)
	}
}

func TestPlanningTheSameHeadAgainKeepsTheAppliedReason(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planReported(7, testGraph(headSHA), "stacks/prod/vpc/main.tf")
	e.applyReported(7, nil)

	e.comment(7, applier, "stackorder plan")
	runs, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModePlan, Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, runs)
	reasons := map[string][]v1.Reason{}
	for _, rs := range e.run(runs[0].ID.String()).Stacks {
		reasons[rs.Key] = rs.Reasons
	}
	assert.Equal(t, map[string][]v1.Reason{
		vpc:  {v1.ReasonChanged, v1.ReasonApplied},
		eks:  {v1.ReasonDependent, v1.ReasonApplied},
		apps: {v1.ReasonReadsState, v1.ReasonApplied},
	}, reasons, "the earlier reasons stay and the applied reason is added")
}

func TestAStaleEmptyPlanOfAnAppliedPredecessorHoldsBackASubsetApply(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planReported(7, testGraph(headSHA), "stacks/prod/vpc/main.tf")
	from := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder apply")
	inFlight := e.applyRun(7)
	require.Equal(t, v1.RunApplying, inFlight.Status)

	e.openPull(7, newHeadSHA)
	job, runID, resp := e.startPlanGraph(7, testGraph(newHeadSHA), "stacks/prod/eks/main.tf")
	require.Equal(t, []v1.Reason{v1.ReasonApplied}, affectedReasons(resp)[vpc])
	for _, a := range resp.Affected {
		adds := 0
		if a.Key == eks {
			adds = 1
		}
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, newHeadSHA, adds))
		require.NoError(t, err)
	}
	for i := from; i < len(e.gh.Dispatches()); i++ {
		e.reportAll(e.gh.Dispatches()[i], nil)
	}
	require.Equal(t, v1.RunApplied, e.run(inFlight.ID).Status)

	e.comment(7, applier, "stackorder apply "+eks)
	assert.Equal(t, inFlight.ID, e.applyRun(7).ID, "the stale empty plan of the predecessor does not count as applied")
	assert.Contains(t, e.lastComment(7), "depends on `"+vpc+"`")

	e.clock.Set(time.Now().Add(time.Minute))
	e.planReportedWith(7, testGraph(newHeadSHA), 0, "README.md")
	e.comment(7, applier, "stackorder apply "+eks)
	assert.NotEqual(t, inFlight.ID, e.applyRun(7).ID, "an empty plan taken after the apply finished counts as applied")
}
