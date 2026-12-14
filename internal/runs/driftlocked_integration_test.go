//go:build integration

package runs_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/store"
)

func (e *env) applyBeforeMerge(pr int) {
	e.t.Helper()
	e.comment(pr, applier, "stackorder apply")
	require.Equal(e.t, v1.RunApplying, e.applyRun(pr).Status)
	for _, d := range e.gh.Dispatches() {
		if d.Inputs["mode"] == string(v1.ModeApply) {
			e.reportAll(d, nil)
		}
	}
	require.Equal(e.t, v1.StackApplied, stackStatuses(e.applyRun(pr))[vpc])
	require.Equal(e.t, pr, e.locks()[vpc])
}

func (e *env) mergeReleasingLocks(pr int) {
	e.t.Helper()
	e.gh.SetRef(repoName, "heads/main", mergeSHA)
	e.merge(pr, mergeSHA, headSHA)
	require.Empty(e.t, e.locks())
}

func (e *env) latestDrift(st store.Stack) store.Drift {
	e.t.Helper()
	d, err := e.st.LatestDrift(e.ctx, st.ID)
	require.NoError(e.t, err)
	return d
}

func TestDriftCheckSkipsAStackAnApplyWaitingToMergeLocks(t *testing.T) {
	e := newEnv(t, driftIssueConfig())
	e.planned(7, headSHA)
	e.applyBeforeMerge(7)
	st := e.stack(vpc)
	dispatched, created := len(e.gh.Dispatches()), e.m.createdRuns()

	e.clock.Advance(time.Hour)
	require.NoError(t, e.svc.RunDriftStack(e.ctx, repoID, st.ID.String()))
	assert.Len(t, e.gh.Dispatches(), dispatched, "no drift job joins the concurrency group of a locked stack")
	assert.Equal(t, created, e.m.createdRuns(), "no drift run is created for a locked stack")
	assert.Equal(t, map[string]int{"locked": 1}, e.m.driftChecksSkipped())
	_, err := e.st.LatestDrift(e.ctx, st.ID)
	require.ErrorIs(t, err, store.ErrNotFound, "nothing is recorded as drift")
	assert.Empty(t, e.gh.Issues(repoName))

	e.mergeReleasingLocks(7)
	d := e.startDriftCheck(st)
	require.Len(t, e.gh.Dispatches(), dispatched+1, "checks resume once the merge releases the lock")
	assert.Equal(t, string(v1.ModeDrift), d.Inputs["mode"])
	assert.Equal(t, mergeSHA, d.Inputs["sha"])
	e.reportDrift(d, vpc, true)
	assert.True(t, e.latestDrift(st).Drifted, "a check after the merge is recorded")
	issues := e.gh.Issues(repoName)
	require.Len(t, issues, 1)
	assert.Equal(t, gh.IssueOpen, issues[0].State)
	_, drifted, _ := e.m.snapshot()
	assert.Equal(t, 1, drifted)
	assert.Equal(t, map[string]int{"locked": 1}, e.m.driftChecksSkipped())
}

func TestDriftResultOfARunCreatedBeforeAnApplyIsNotRecorded(t *testing.T) {
	e := newEnv(t, driftIssueConfig())
	e.planned(7, headSHA)
	st := e.stack(vpc)
	num := e.openDriftIssue(st)
	observed := e.latestDrift(st)
	whileLocked := e.startDriftCheck(st)
	afterMerge := e.startDriftCheck(st)

	e.applyBeforeMerge(7)
	e.reportDrift(whileLocked, vpc, false)
	assert.Equal(t, map[string]int{"locked": 1}, e.m.driftChecksSkipped())
	assert.Equal(t, v1.RunPlanned, e.run(whileLocked.Inputs["run_id"]).Status, "a skipped result still finishes its run")

	e.mergeReleasingLocks(7)
	e.reportDrift(afterMerge, vpc, false)
	assert.Equal(t, map[string]int{"locked": 1, "applied": 1}, e.m.driftChecksSkipped())
	assert.Equal(t, v1.RunPlanned, e.run(afterMerge.Inputs["run_id"]).Status)

	assert.Equal(t, observed.ID, e.latestDrift(st).ID, "the observation before the apply stays the latest")
	assert.Equal(t, gh.IssueOpen, e.issue(num).State, "a stale clean result does not close the issue")
	assert.Empty(t, e.gh.Comments(repoName, num))
	_, drifted, _ := e.m.snapshot()
	assert.Equal(t, 1, drifted)

	e.reportDrift(e.startDriftCheck(st), vpc, false)
	assert.False(t, e.latestDrift(st).Drifted, "a check created after the apply is recorded")
	assert.Equal(t, gh.IssueClosed, e.issue(num).State)
	_, drifted, _ = e.m.snapshot()
	assert.Zero(t, drifted)
}

func TestDriftResultOfARunCreatedBeforeAStaleApplyIsRecorded(t *testing.T) {
	e := newEnv(t, driftIssueConfig())
	e.planned(7, headSHA)
	st := e.stack(vpc)
	e.applyBeforeMerge(7)
	e.mergeReleasingLocks(7)

	e.reportDrift(e.startDriftCheck(st), vpc, true)
	assert.True(t, e.latestDrift(st).Drifted, "an apply finished before the drift run does not make its result stale")
	assert.Empty(t, e.m.driftChecksSkipped())
	assert.Len(t, e.gh.Issues(repoName), 1)
}

func TestFailedDriftDispatchIsNotRetriedWhileAnApplyLocksTheStack(t *testing.T) {
	e := newEnv(t, driftIssueConfig())
	e.planned(7, headSHA)
	st := e.stack(vpc)
	e.gh.FailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusServiceUnavailable, 1)
	require.Error(t, e.svc.RunDriftStack(e.ctx, repoID, st.ID.String()))
	require.Empty(t, e.gh.Dispatches())
	runs, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, Mode: v1.ModeDrift})
	require.NoError(t, err)
	require.Len(t, runs, 1)
	drift := runs[0]

	e.applyBeforeMerge(7)
	dispatched := len(e.gh.Dispatches())
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	for _, d := range e.gh.Dispatches()[dispatched:] {
		assert.NotEqual(t, string(v1.ModeDrift), d.Inputs["mode"], "a retried drift dispatch never joins the concurrency group of a locked stack")
	}
	assert.Equal(t, map[string]int{"locked": 1}, e.m.driftChecksSkipped())
	r := e.run(drift.ID.String())
	assert.Equal(t, v1.RunPlanned, r.Status, "the skipped drift run completes")
	assert.Equal(t, v1.StackSkipped, stackStatuses(r)[vpc])
	ds, err := e.st.ListDispatches(e.ctx, drift.ID)
	require.NoError(t, err)
	require.Len(t, ds, 1)
	assert.NotNil(t, ds[0].CompletedAt, "the skipped dispatch is not retried again")
	_, err = e.st.LatestDrift(e.ctx, st.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
	assert.Empty(t, e.gh.Issues(repoName))
}

func TestDriftCheckIsNotSentWhenAnApplyLocksTheStackBeforeItsDispatch(t *testing.T) {
	e := newEnv(t, driftIssueConfig())
	e.planned(7, headSHA)
	st := e.stack(vpc)
	e.gh.BeforeNext("GET /repos/{owner}/{repo}/git/ref/{ref...}", func() { e.applyBeforeMerge(7) })

	require.NoError(t, e.svc.RunDriftStack(e.ctx, repoID, st.ID.String()))
	for _, d := range e.gh.Dispatches() {
		assert.NotEqual(t, string(v1.ModeDrift), d.Inputs["mode"], "a drift job never joins the concurrency group of a stack locked before its dispatch")
	}
	assert.Equal(t, map[string]int{"locked": 1}, e.m.driftChecksSkipped())
	runs, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, Mode: v1.ModeDrift})
	require.NoError(t, err)
	require.Len(t, runs, 1)
	r := e.run(runs[0].ID.String())
	assert.Equal(t, v1.RunPlanned, r.Status, "the skipped drift run completes")
	assert.Equal(t, v1.StackSkipped, stackStatuses(r)[vpc])
	ds, err := e.st.ListDispatches(e.ctx, runs[0].ID)
	require.NoError(t, err)
	require.Len(t, ds, 1)
	assert.NotNil(t, ds[0].CompletedAt)
	assert.Empty(t, e.gh.Issues(repoName))
}

func TestRetriedDriftDispatchNeverSendsAStackAnEarlierAttemptSkipped(t *testing.T) {
	e := newEnv(t, driftIssueConfig())
	e.planned(7, headSHA)
	st := e.stack(vpc)
	e.gh.FailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusServiceUnavailable, 1)
	require.Error(t, e.svc.RunDriftStack(e.ctx, repoID, st.ID.String()))
	runs, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, Mode: v1.ModeDrift})
	require.NoError(t, err)
	require.Len(t, runs, 1)
	drift := runs[0]
	skipped := v1.StackSkipped
	_, err = e.st.UpdateRunStack(e.ctx, drift.ID, st.ID, store.RunStackPatch{Status: &skipped})
	require.NoError(t, err)

	e.applyBeforeMerge(7)
	dispatched := len(e.gh.Dispatches())
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	for _, d := range e.gh.Dispatches()[dispatched:] {
		assert.NotEqual(t, string(v1.ModeDrift), d.Inputs["mode"], "a stack an interrupted attempt skipped is not sent")
	}
	r := e.run(drift.ID.String())
	assert.Equal(t, v1.RunPlanned, r.Status)
	assert.Equal(t, v1.StackSkipped, stackStatuses(r)[vpc])
	ds, err := e.st.ListDispatches(e.ctx, drift.ID)
	require.NoError(t, err)
	require.Len(t, ds, 1)
	assert.NotNil(t, ds[0].CompletedAt, "the empty dispatch is completed")
}
