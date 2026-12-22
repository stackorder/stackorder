//go:build integration

package runs_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

func (e *env) finishPlan(planRunID string, workflowRunID int64, key string) {
	e.t.Helper()
	require.NoError(e.t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("requested", repoName, gh.WorkflowRun{ID: workflowRunID})))
	_, err := e.svc.RecordResult(e.ctx, e.dispatchJob(workflowRunID, v1.DefaultEnvironment), planRunID, key, planResult(key, headSHA, 1))
	require.NoError(e.t, err)
}

func TestPlanCommandIsRefusedWhileTheSamePlanIsRunning(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder plan "+vpc)
	ds := e.gh.Dispatches()
	require.Len(t, ds, 1)
	first := ds[0].Inputs["run_id"]

	again := e.comment(7, applier, "stackorder plan "+vpc)
	assert.Len(t, e.gh.Dispatches(), 1, "no second plan of a stack still being planned")
	reason := "A plan of `" + vpc + "` for " + headSHA[:7] + " is already running (run `" + first + "`); wait for it to finish, or push a new commit."
	assert.Equal(t, "**`stackorder plan "+vpc+"` was refused.** "+reason+"\n", e.lastComment(7))
	assert.Equal(t, []string{gh.ReactionEyes}, e.gh.Reactions(again.ID), "a refused plan gets no rocket")
	audits := e.audit("command")
	require.NotEmpty(t, audits)
	assert.Equal(t, false, audits[0].Details["accepted"])
	assert.Equal(t, reason, audits[0].Details["reason"])
	_, _, commands := e.m.snapshot()
	assert.Equal(t, 1, commands["plan:false"])
	assert.Equal(t, v1.StackPending, stackStatuses(e.run(first))[vpc], "the running plan is left alone")

	e.finishPlan(first, ds[0].RunID, vpc)
	e.comment(7, applier, "stackorder plan "+vpc)
	assert.Len(t, e.gh.Dispatches(), 2, "a stack whose plan finished is planned again at once")
}

func TestPlanCommandIsRefusedWhileAPlanBehindAFullPageOfNewerPlansIsRunning(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder plan "+vpc)
	require.Len(t, e.gh.Dispatches(), 1)
	for range 500 {
		_, err := e.st.CreateRun(e.ctx, store.CreateRunParams{RepoID: e.repo.ID, SHA: headSHA, PRNumber: 7, Trigger: v1.TriggerComment, Mode: v1.ModePlan, Status: v1.RunFailed})
		require.NoError(t, err)
	}

	e.comment(7, applier, "stackorder plan "+vpc)
	assert.Len(t, e.gh.Dispatches(), 1, "a running plan is found however many plans of the pull request are newer")
	assert.Contains(t, e.lastComment(7), "is already running")
}

func TestPlanCommandPlansOnlyTheStacksNotRunning(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder plan "+vpc)
	first := e.gh.Dispatches()[0].Inputs["run_id"]

	cm := e.comment(7, applier, "stackorder plan "+vpc+" "+eks)
	assert.Equal(t, []string{gh.ReactionEyes, gh.ReactionRocket}, e.gh.Reactions(cm.ID))
	ds := e.gh.Dispatches()
	require.Len(t, ds, 2)
	assert.Equal(t, []string{eks}, entryKeys(entries(t, ds[1])))
	second := e.run(ds[1].Inputs["run_id"])
	assert.Equal(t, map[string]v1.StackStatus{eks: v1.StackPending}, stackStatuses(second))
	assert.Contains(t, second.Warnings, vpc+" was not planned again: its plan for "+headSHA[:7]+" is still running in run "+first)
	assert.Equal(t, v1.StackPending, stackStatuses(e.run(first))[vpc])
}

func TestPlanCommandWaitsForThePushPlan(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	_, runID, resp := e.startPlan(7, headSHA)
	require.NotEmpty(t, resp.Affected)

	e.comment(7, applier, "stackorder plan")
	assert.Empty(t, e.gh.Dispatches())
	assert.Contains(t, e.lastComment(7), "for "+headSHA[:7]+" are already running (run `"+runID+"`); wait for them to finish, or push a new commit.")
}

func TestPlanCommandWaitsForAPushPlanStillResolving(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	rerun := withAttempt(e.planJob(7), 2)
	created, err := e.svc.CreateRun(e.ctx, rerun.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	require.False(t, created.Existing)

	e.comment(7, applier, "stackorder plan "+vpc)
	assert.Empty(t, e.gh.Dispatches(), "no plan while the pull request's plan has not resolved its stacks")
	assert.Contains(t, e.lastComment(7), "A plan of "+headSHA[:7]+" is already running (run `"+created.RunID+"`) and has not resolved its stacks yet; wait for it to finish, or push a new commit.")

	resp, err := e.svc.UploadGraph(e.ctx, rerun.p, created.RunID, v1.GraphUploadRequest{Graph: testGraph(headSHA), ChangedPaths: []string{"modules/vpc/main.tf"}})
	require.NoError(t, err)
	require.NotEmpty(t, resp.Affected)
	e.comment(7, applier, "stackorder plan "+vpc)
	assert.Empty(t, e.gh.Dispatches())
	assert.Contains(t, e.lastComment(7), "is already running (run `"+created.RunID+"`)")
}

func TestPlanCommandPlansAgainAfterALostPlan(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder plan "+vpc)
	d := e.gh.Dispatches()[0]
	require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("requested", repoName, gh.WorkflowRun{ID: d.RunID})))
	e.gh.CompleteWorkflowRun(repoName, d.RunID, gh.ConclusionCancelled)
	require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("completed", repoName, gh.WorkflowRun{ID: d.RunID})))
	require.Equal(t, v1.StackUnknown, stackStatuses(e.run(d.Inputs["run_id"]))[vpc])

	e.comment(7, applier, "stackorder plan "+vpc)
	assert.Len(t, e.gh.Dispatches(), 2, "a lost plan is planned again at once")
}

func TestRerunIsRefusedWhileThePlanIsRunning(t *testing.T) {
	e := newEnv(t, baseConfig())
	runID := e.planned(7, headSHA)
	rerun, err := e.svc.Rerun(e.ctx, applier, runID)
	require.NoError(t, err)
	require.Len(t, e.gh.Dispatches(), 1)

	_, err = e.svc.Rerun(e.ctx, applier, runID)
	require.ErrorIs(t, err, principal.ErrConflict)
	assert.Contains(t, err.Error(), "are already running (run `"+rerun.ID+"`)")
	assert.Len(t, e.gh.Dispatches(), 1)
	assert.Len(t, e.audit("rerun"), 1)

	rerequest := e.gh.CheckRunEvent("rerequested", repoName, gh.CheckRun{
		Name: report.StackCheckName(report.CheckPlan, vpc), HeadSHA: headSHA,
		PullRequests: []gh.PullRequestRef{{Number: 7}},
	}, "")
	rerequest.Sender = gh.User{Login: applier}
	require.NoError(t, e.svc.HandleCheckRun(e.ctx, rerequest))
	assert.Len(t, e.gh.Dispatches(), 1)
	audits := e.audit("rerun")
	require.Len(t, audits, 2)
	assert.Equal(t, false, audits[0].Details["accepted"])
	assert.Contains(t, audits[0].Details["reason"], "A plan of `"+vpc+"` for "+headSHA[:7]+" is already running (run `"+rerun.ID+"`)")
}

func TestConcurrentPlanCommandsStartOnePlan(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	var wg sync.WaitGroup
	for range 8 {
		ev := e.gh.IssueCommentEvent(repoName, 7, "stackorder plan "+vpc, applier)
		wg.Go(func() {
			assert.NoError(t, e.svc.HandleIssueComment(e.ctx, ev))
		})
	}
	wg.Wait()
	assert.Len(t, e.gh.Dispatches(), 1)
	refused := 0
	for _, c := range e.comments(7) {
		if strings.Contains(c, "is already running") {
			refused++
		}
	}
	assert.Equal(t, 7, refused)
}

func (e *env) undispatchedPlan(pr int, planRunID string, status v1.RunStatus) string {
	e.t.Helper()
	planRun, err := e.st.GetRun(e.ctx, uuid.MustParse(planRunID))
	require.NoError(e.t, err)
	require.NotNil(e.t, planRun.GraphID)
	plans, err := e.st.GetRunStacks(e.ctx, planRun.ID)
	require.NoError(e.t, err)
	var id uuid.UUID
	require.NoError(e.t, e.st.InTx(e.ctx, func(tx *store.Store) error {
		run, err := tx.CreateRun(e.ctx, store.CreateRunParams{
			RepoID: repoID, SHA: planRun.SHA, BaseSHA: planRun.BaseSHA, PRNumber: pr,
			Trigger: v1.TriggerComment, Mode: v1.ModePlan, Status: status, RequestedBy: applier,
		})
		if err != nil {
			return err
		}
		id = run.ID
		rows := make([]store.RunStack, len(plans))
		for i, p := range plans {
			rows[i] = store.RunStack{StackID: p.StackID, Mode: v1.ModePlan, Status: v1.StackPending, Wave: p.Wave, Reasons: p.Reasons, Environment: p.Environment}
		}
		if err := tx.UpsertRunStacks(e.ctx, run.ID, rows); err != nil {
			return err
		}
		return tx.SetRunGraph(e.ctx, run.ID, *planRun.GraphID, 1, nil)
	}))
	return id.String()
}

func TestReconcileClosesAPlanLeftWithoutDispatch(t *testing.T) {
	for _, status := range []v1.RunStatus{v1.RunPending, v1.RunPlanning} {
		t.Run(string(status), func(t *testing.T) {
			e := newEnv(t, baseConfig())
			stuck := e.undispatchedPlan(7, e.planned(7, headSHA), status)
			created := e.run(stuck).CreatedAt

			e.comment(7, applier, "stackorder plan "+vpc)
			assert.Contains(t, e.lastComment(7), "is already running (run `"+stuck+"`)")

			e.clock.Set(created.Add(time.Minute))
			require.NoError(t, e.svc.Reconcile(e.ctx))
			assert.Equal(t, status, e.run(stuck).Status, "a young plan is left to its own first dispatch")

			e.clock.Set(created.Add(2*time.Minute + time.Second))
			require.NoError(t, e.svc.Reconcile(e.ctx))
			r := e.run(stuck)
			assert.Equal(t, v1.RunFailed, r.Status)
			assert.Contains(t, r.Warnings, "the server stopped before dispatching this plan; ask for it again")
			for key, st := range stackStatuses(r) {
				assert.Equal(t, v1.StackUnknown, st, key)
			}
			assert.Empty(t, e.gh.Dispatches(), "a plan left without a dispatch is never sent late")

			e.comment(7, applier, "stackorder plan "+vpc)
			ds := e.gh.Dispatches()
			require.Len(t, ds, 1, "the stacks are planned again once the stuck plan is closed")
			assert.NotEqual(t, stuck, ds[0].Inputs["run_id"])
		})
	}
}

func TestReconcileClosesAPlanWhoseDispatchesAllCompleted(t *testing.T) {
	e := newEnv(t, baseConfig())
	stuck := e.undispatchedPlan(7, e.planned(7, headSHA), v1.RunPlanning)
	d, created, err := e.st.CreateDispatchChunk(e.ctx, uuid.MustParse(stuck), 0, v1.DefaultEnvironment, v1.ModePlan, 0)
	require.NoError(t, err)
	require.True(t, created)

	e.clock.Set(e.run(stuck).CreatedAt.Add(3 * time.Minute))
	_, err = e.st.CompleteDispatch(e.ctx, d.ID, "timed_out")
	require.NoError(t, err)
	require.Equal(t, v1.StackPending, stackStatuses(e.run(stuck))[vpc], "completed without its stacks settled")

	require.NoError(t, e.svc.Reconcile(e.ctx))
	r := e.run(stuck)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Equal(t, v1.StackUnknown, stackStatuses(r)[vpc])
	assert.NotContains(t, r.Warnings, "the server stopped before dispatching this plan; ask for it again")
	e.comment(7, applier, "stackorder plan "+vpc)
	assert.Len(t, e.gh.Dispatches(), 1)
}

func (e *env) waitForLockWaiters(n int) {
	e.t.Helper()
	require.Eventually(e.t, func() bool {
		var waiting int
		err := e.st.Pool().QueryRow(e.ctx, `SELECT count(*) FROM pg_locks l JOIN pg_database d ON d.oid = l.database
			WHERE l.locktype = 'advisory' AND NOT l.granted AND d.datname = current_database()`).Scan(&waiting)
		return err == nil && waiting == n
	}, 10*time.Second, 10*time.Millisecond)
}

func (e *env) raceSweepWithDispatch(stuck string, sweepFirst bool) {
	e.t.Helper()
	held := make(chan struct{})
	release := make(chan struct{})
	var wg sync.WaitGroup
	defer wg.Wait()
	unlock := sync.OnceFunc(func() { close(release) })
	defer unlock()
	wg.Go(func() {
		assert.NoError(e.t, e.st.InTx(e.ctx, func(tx *store.Store) error {
			if err := tx.LockKey(e.ctx, "dispatch:"+stuck); err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		}))
	})
	<-held
	e.clock.Set(e.run(stuck).CreatedAt.Add(3 * time.Minute))
	sweep := func() { assert.NoError(e.t, e.svc.Reconcile(e.ctx)) }
	dispatch := func() { assert.NoError(e.t, e.svc.DispatchWave(e.ctx, stuck, 0)) }
	first, second := dispatch, sweep
	if sweepFirst {
		first, second = sweep, dispatch
	}
	wg.Go(first)
	e.waitForLockWaiters(1)
	wg.Go(second)
	e.waitForLockWaiters(2)
	unlock()
}

func TestReconcileLeavesAPlanItsDispatcherDispatchesMeanwhile(t *testing.T) {
	e := newEnv(t, baseConfig())
	stuck := e.undispatchedPlan(7, e.planned(7, headSHA), v1.RunPending)

	e.raceSweepWithDispatch(stuck, false)

	r := e.run(stuck)
	assert.Equal(t, v1.RunPlanning, r.Status)
	assert.Equal(t, v1.StackPending, stackStatuses(r)[vpc])
	ds := e.gh.Dispatches()
	require.Len(t, ds, 1)
	assert.Equal(t, stuck, ds[0].Inputs["run_id"])
}

func TestDispatcherSendsNothingOfAPlanReconcileClosedMeanwhile(t *testing.T) {
	e := newEnv(t, baseConfig())
	stuck := e.undispatchedPlan(7, e.planned(7, headSHA), v1.RunPending)

	e.raceSweepWithDispatch(stuck, true)

	r := e.run(stuck)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Equal(t, v1.StackUnknown, stackStatuses(r)[vpc])
	assert.Empty(t, e.gh.Dispatches())
}
