//go:build integration

package runs_test

import (
	"encoding/json"
	"net/http"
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
	"github.com/stackorder/stackorder/internal/runs"
	"github.com/stackorder/stackorder/internal/store"
)

type freezeScope struct {
	name string
	repo func(e *env) *store.Repo
	line string
}

func freezeScopes() []freezeScope {
	return []freezeScope{
		{"repository", func(e *env) *store.Repo { return &e.repo }, "Applies are frozen for this repository"},
		{"server", func(*env) *store.Repo { return nil }, "Applies are frozen on every repository of this Stackorder server"},
	}
}

func (e *env) freeze(repo *store.Repo, req v1.CreateFreezeRequest) v1.Freeze {
	e.t.Helper()
	if req.Reason == "" {
		req.Reason = "incident 42"
	}
	f, err := e.svc.SetFreeze(e.ctx, "alice", repo, req)
	require.NoError(e.t, err)
	return f
}

func (e *env) lift(f v1.Freeze) {
	e.t.Helper()
	_, err := e.svc.LiftFreeze(e.ctx, "carol", uuid.MustParse(f.ID))
	require.NoError(e.t, err)
}

func TestFreezeRefusesACommentApplyUntilLifted(t *testing.T) {
	for _, scope := range freezeScopes() {
		t.Run(scope.name, func(t *testing.T) {
			e := newEnv(t, baseConfig())
			e.planned(7, headSHA)
			f := e.freeze(scope.repo(e), v1.CreateFreezeRequest{})
			assert.Equal(t, [2]int{boolInt(scope.name == "repository"), boolInt(scope.name == "server")}, e.m.freezesActive())
			dispatched := len(e.gh.Dispatches())

			cm := e.comment(7, applier, "stackorder apply")
			body := e.lastComment(7)
			assert.True(t, strings.HasPrefix(body, "**`stackorder apply` was refused.** Nothing was dispatched. "+scope.line), body)
			assert.Contains(t, body, "by alice: incident 42.")
			assert.Equal(t, []string{gh.ReactionEyes}, e.gh.Reactions(cm.ID), "a frozen apply gets no rocket")
			assert.Len(t, e.gh.Dispatches(), dispatched)
			runsOf, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, Mode: v1.ModeApply})
			require.NoError(t, err)
			assert.Empty(t, runsOf, "a frozen apply creates no run")
			assert.Empty(t, e.locks(), "a frozen apply takes no lock")
			commands := e.audit("command")
			require.NotEmpty(t, commands)
			assert.Equal(t, "frozen", commands[0].Details["reason"])
			assert.Equal(t, false, commands[0].Details["accepted"])

			set := e.audit("freeze_set")
			require.Len(t, set, 1)
			assert.Equal(t, "alice", set[0].Actor)
			assert.Equal(t, f.ID, set[0].Details["freeze_id"])

			e.comment(7, applier, "stackorder plan")
			assert.Greater(t, len(e.gh.Dispatches()), dispatched, "plans keep working while applies are frozen")

			e.lift(f)
			assert.Equal(t, [2]int{0, 0}, e.m.freezesActive())
			lifted := e.audit("freeze_lifted")
			require.Len(t, lifted, 1)
			assert.Equal(t, "carol", lifted[0].Actor)
			e.planned(7, headSHA)
			e.comment(7, applier, "stackorder apply")
			assert.Equal(t, v1.RunApplying, e.applyRun(7).Status, "an apply starts once the freeze is lifted")
		})
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestAFreezeCommittedWhileACommentApplyIsAdmittedRefusesIt(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	dispatched := len(e.gh.Dispatches())
	created, commit := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(commit) })
	t.Cleanup(release)
	setter := make(chan error, 1)
	go func() {
		setter <- e.st.InTx(e.ctx, func(tx *store.Store) error {
			if _, err := tx.CreateFreeze(e.ctx, store.NewFreeze{RepoID: &e.repo.ID, Reason: "incident 42", CreatedBy: "alice", At: time.Now().UTC()}); err != nil {
				return err
			}
			close(created)
			<-commit
			return nil
		})
	}()
	<-created
	applied := make(chan error, 1)
	go func() {
		applied <- e.svc.HandleIssueComment(e.ctx, e.gh.IssueCommentEvent(repoName, 7, "stackorder apply", applier))
	}()
	require.Eventually(t, func() bool {
		var waiting int
		require.NoError(t, e.st.Pool().QueryRow(e.ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`).Scan(&waiting))
		return waiting > 0
	}, 10*time.Second, 10*time.Millisecond, "the apply waits for the freeze being set")
	release()
	require.NoError(t, <-setter)
	require.NoError(t, <-applied)

	assert.True(t, strings.HasPrefix(e.lastComment(7), "**`stackorder apply` was refused.**"), e.lastComment(7))
	runsOf, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, Mode: v1.ModeApply})
	require.NoError(t, err)
	assert.Empty(t, runsOf, "the apply is refused, not held")
	assert.Empty(t, e.locks())
	assert.Len(t, e.gh.Dispatches(), dispatched)
}

func TestFreezeOfAnotherRepositoryLeavesApplyAlone(t *testing.T) {
	e := newEnv(t, baseConfig())
	other, err := e.st.UpsertRepo(e.ctx, store.RepoParams{ID: repoID + 1, InstallationID: instID, FullName: "acme/other", DefaultBranch: "main"})
	require.NoError(t, err)
	e.planned(7, headSHA)
	e.freeze(&other, v1.CreateFreezeRequest{})
	e.comment(7, applier, "stackorder apply")
	assert.Equal(t, v1.RunApplying, e.applyRun(7).Status)
}

func TestFreezeHoldsTheLaterWavesOfAnApplyUntilLifted(t *testing.T) {
	for _, scope := range freezeScopes() {
		t.Run(scope.name, func(t *testing.T) {
			e := newEnv(t, baseConfig())
			e.planned(7, headSHA)
			e.comment(7, applier, "stackorder apply")
			apply := e.applyRun(7)
			wave0 := e.gh.Dispatches()
			require.Len(t, wave0, 2)

			f := e.freeze(scope.repo(e), v1.CreateFreezeRequest{})
			assert.Contains(t, e.sticky(7), "**Frozen**\n\n"+scope.line, "setting a freeze renders the applies it holds back again")
			assert.Contains(t, e.check(report.CheckApply).Output.Summary, scope.line)

			for _, d := range wave0 {
				e.reportAll(d, nil)
			}
			assert.Len(t, e.gh.Dispatches(), 2, "a freeze holds back the next wave")
			held := e.run(apply.ID)
			assert.Equal(t, v1.RunApplying, held.Status, "a held apply stays applying")
			assert.Equal(t, 0, held.CurrentWave, "a held apply stays at its wave")
			assert.Equal(t, v1.StackPlanned, stackStatuses(held)[eks])

			e.clock.Advance(10 * time.Minute)
			require.NoError(t, e.svc.Reconcile(e.ctx))
			assert.Len(t, e.gh.Dispatches(), 2, "reconcile dispatches nothing a freeze holds back")
			require.NoError(t, e.svc.DispatchWave(e.ctx, apply.ID, 1))
			assert.Len(t, e.gh.Dispatches(), 2, "a wave job dispatches nothing while frozen")

			e.lift(f)
			wave1 := e.dispatchesFrom(2)
			require.Len(t, wave1, 1, "lifting the freeze dispatches the held wave")
			assert.Equal(t, "1", wave1[0].Inputs["wave"])
			assert.Equal(t, []string{eks}, entryKeys(entries(t, wave1[0])))
			assert.NotContains(t, e.sticky(7), "**Frozen**")
			e.reportAll(wave1[0], nil)
			wave2 := e.dispatchesFrom(3)
			require.Len(t, wave2, 1)
			e.reportAll(wave2[0], nil)
			assert.Equal(t, v1.RunApplied, e.run(apply.ID).Status)
		})
	}
}

const dispatchRoute = "POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches"

func TestFreezeHoldsTheRetryOfADispatchGitHubRefused(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.FailNext(dispatchRoute, http.StatusServiceUnavailable, 2)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	require.Empty(t, e.gh.Dispatches())

	f := e.freeze(&e.repo, v1.CreateFreezeRequest{})
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Empty(t, e.gh.Dispatches(), "reconcile does not resend a dispatch a freeze holds back")
	e.clock.Advance(runs.DefaultUnboundDispatchTimeout + time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Empty(t, e.gh.Dispatches())
	assert.Equal(t, v1.RunApplying, e.run(apply.ID).Status, "a held dispatch does not time out")

	e.lift(f)
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	sent := e.gh.Dispatches()
	require.Len(t, sent, 2, "the pass after the lift resends the held dispatches")
	for _, d := range sent {
		e.reportAll(d, nil)
	}
	assert.Len(t, e.dispatchesFrom(2), 1, "the apply goes on to its next wave")
}

func TestAHeldDispatchOutlivesAFreezeThatEndsWhileReconcileIsDown(t *testing.T) {
	for name, end := range map[string]func(e *env, f v1.Freeze){
		"expired": func(*env, v1.Freeze) {},
		"lifted":  func(e *env, f v1.Freeze) { e.lift(f) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, baseConfig())
			e.planned(7, headSHA)
			e.gh.FailNext(dispatchRoute, http.StatusServiceUnavailable, 2)
			e.comment(7, applier, "stackorder apply")
			apply := e.applyRun(7)
			expiry := e.clock.Now().Add(time.Hour)
			f := e.freeze(&e.repo, v1.CreateFreezeRequest{ExpiresAt: &expiry})
			e.clock.Advance(2 * time.Minute)
			require.NoError(t, e.svc.Reconcile(e.ctx))
			require.Empty(t, e.gh.Dispatches())

			e.clock.Advance(2 * time.Hour)
			end(e, f)
			require.NoError(t, e.svc.Reconcile(e.ctx))
			assert.Equal(t, v1.RunApplying, e.run(apply.ID).Status, "the time a freeze held a dispatch back does not time it out")
			e.clock.Advance(2 * time.Minute)
			require.NoError(t, e.svc.Reconcile(e.ctx))
			assert.Len(t, e.gh.Dispatches(), 2, "the held dispatches are sent once reconcile runs again")
		})
	}
}

func TestAHeldDispatchOutlivesAFreezeThatExpiresDuringAReconcilePass(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.FailNext(dispatchRoute, http.StatusServiceUnavailable, 2)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	expiry := e.clock.Now().Add(time.Hour)
	e.freeze(&e.repo, v1.CreateFreezeRequest{ExpiresAt: &expiry})
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	require.Empty(t, e.gh.Dispatches())

	e.clock.Set(expiry.Add(-time.Second))
	e.clock.AdvanceAfterNext(2 * time.Second)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, v1.RunApplying, e.run(apply.ID).Status, "a freeze that expires after the pass swept the expired ones still holds the pass's dispatches")
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, v1.RunApplying, e.run(apply.ID).Status, "the pass that lifts the freeze restarts the timeout of the held dispatches")
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Len(t, e.gh.Dispatches(), 2, "the held dispatches are sent after the freeze")
}

func TestAHeldDispatchOutlivesAFailedExpiryOfItsFreeze(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.FailNext(dispatchRoute, http.StatusServiceUnavailable, 2)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	expiry := e.clock.Now().Add(time.Hour)
	e.freeze(&e.repo, v1.CreateFreezeRequest{ExpiresAt: &expiry})
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	require.Empty(t, e.gh.Dispatches())

	for _, stmt := range []string{
		`CREATE FUNCTION refuse_restart() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'restart refused'; END $$`,
		`CREATE TRIGGER refuse_restart BEFORE UPDATE OF held_at ON dispatches FOR EACH ROW EXECUTE FUNCTION refuse_restart()`,
	} {
		_, err := e.st.Pool().Exec(e.ctx, stmt)
		require.NoError(t, err)
	}
	e.clock.Advance(2 * time.Hour)
	require.Error(t, e.svc.Reconcile(e.ctx), "the expiry sweep fails")
	assert.Equal(t, v1.RunApplying, e.run(apply.ID).Status, "a pass whose sweep failed times out none of the dispatches the freeze held")

	_, err := e.st.Pool().Exec(e.ctx, `DROP TRIGGER refuse_restart ON dispatches`)
	require.NoError(t, err)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, v1.RunApplying, e.run(apply.ID).Status, "the next sweep lifts the freeze and restarts the timeouts")
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Len(t, e.gh.Dispatches(), 2)
}

func TestAHeldDispatchStillLooksForItsWorkflowRunFromItsDispatch(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.FailNext(dispatchRoute, http.StatusServiceUnavailable, 2)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	e.freeze(&e.repo, v1.CreateFreezeRequest{})
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	require.Empty(t, e.gh.Dispatches())
	ds, err := e.st.ListDispatches(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	require.NotEmpty(t, ds)
	e.gh.AddWorkflowRun(repoName, gh.WorkflowRun{Path: ".github/workflows/stackorder-run.yml", Event: "workflow_dispatch",
		DisplayTitle: "stackorder apply " + apply.ID + " wave 0", Status: gh.RunStatusInProgress, CreatedAt: ds[0].DispatchedAt})

	e.closePull(7)
	e.clock.Advance(5 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks(), "a stopped apply keeps the locks of its held wave while GitHub lists a workflow run, created at its dispatch, that may be its own")
}

func TestAFreezeDuringARateLimitWaitStopsTheRetryOfTheSend(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	var f v1.Freeze
	e.gh.BeforeNext(dispatchRoute, func() {
		f = e.freeze(&e.repo, v1.CreateFreezeRequest{})
		e.gh.SecondaryRateLimitNext(time.Second)
	})
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	assert.Empty(t, e.gh.Dispatches(), "GitHub refused the first attempt, and the freeze came before its retry")

	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Empty(t, e.gh.Dispatches(), "reconcile does not resend a dispatch a freeze holds back")
	assert.Equal(t, v1.RunApplying, e.run(apply.ID).Status)

	e.lift(f)
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Len(t, e.gh.Dispatches(), 2, "the pass after the lift sends the held dispatches")
}

func TestFreezeWithDriftHoldsTheRetryOfADriftDispatch(t *testing.T) {
	cfg := baseConfig()
	cfg.Drift = v1.DriftConfig{Schedule: "0 6 * * *"}
	e := newEnv(t, cfg)
	g := testGraph(mainSHA)
	gid, _, err := e.st.SaveGraph(e.ctx, repoID, &g)
	require.NoError(t, err)
	_, err = e.st.SetDefaultGraph(e.ctx, repoID, gid)
	require.NoError(t, err)
	st := e.stack(vpc)
	e.gh.FailNext(dispatchRoute, http.StatusServiceUnavailable, 1)
	require.Error(t, e.svc.RunDriftStack(e.ctx, repoID, st.ID.String()))
	require.Empty(t, e.gh.Dispatches())

	f := e.freeze(nil, v1.CreateFreezeRequest{IncludeDrift: true})
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Empty(t, e.gh.Dispatches(), "reconcile does not resend a drift dispatch a freeze with include_drift holds back")

	e.lift(f)
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Len(t, e.gh.Dispatches(), 1)
}

func TestLiftingAFreezeQueuesTheHeldWave(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	f := e.freeze(&e.repo, v1.CreateFreezeRequest{})
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	for _, j := range e.queue.take() {
		require.NoError(t, e.svc.HandleJob(e.ctx, j.Kind, j.Payload))
	}
	assert.Len(t, e.gh.Dispatches(), 2, "the wave job a finished wave queues is held")

	e.lift(f)
	jobs := e.queue.take()
	require.Len(t, jobs, 1)
	assert.Equal(t, runs.JobDispatchWave, jobs[0].Kind)
	assert.Equal(t, "wave:"+apply.ID+":1:lifted:"+f.ID, jobs[0].Dedupe, "the key of the wave job that was held stays taken, so the lift queues its own")
	var j runs.DispatchWaveJob
	require.NoError(t, json.Unmarshal(jobs[0].Payload, &j))
	assert.Equal(t, runs.DispatchWaveJob{RunID: apply.ID, Wave: 1}, j)
	require.NoError(t, e.svc.HandleJob(e.ctx, jobs[0].Kind, jobs[0].Payload))
	assert.Len(t, e.gh.Dispatches(), 3)
}

func TestLiftingAFreezeLeavesAnApplyThatNeverStartedToTheChecksOfReconcile(t *testing.T) {
	e := newEnv(t, baseConfig())
	planRun := e.planned(7, headSHA)
	applyID := e.stalledApply(7, planRun)
	f := e.freeze(&e.repo, v1.CreateFreezeRequest{})
	e.openPull(7, newHeadSHA)

	e.lift(f)
	assert.Empty(t, e.gh.Dispatches(), "the lift does not dispatch an apply that never started")
	e.clock.Set(e.run(applyID).CreatedAt.Add(3 * time.Minute))
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, v1.RunFailed, e.run(applyID).Status)
	assert.Empty(t, e.gh.Dispatches(), "stale plans are never applied")
	assert.Contains(t, e.lastComment(7), "moved on to 4444444")
}

func TestLiftingOneFreezeKeepsTheOtherHolding(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	repoFreeze := e.freeze(&e.repo, v1.CreateFreezeRequest{})
	server := e.freeze(nil, v1.CreateFreezeRequest{Reason: "change freeze"})
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	e.lift(repoFreeze)
	assert.Len(t, e.gh.Dispatches(), 2, "the server-wide freeze still holds the wave")
	assert.Contains(t, e.sticky(7), "Applies are frozen on every repository of this Stackorder server")
	e.lift(server)
	assert.Len(t, e.gh.Dispatches(), 3)
}

func TestAnExpiredFreezeIsLiftedByReconcile(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	expiry := e.clock.Now().Add(time.Hour)
	f := e.freeze(nil, v1.CreateFreezeRequest{ExpiresAt: &expiry})
	assert.Contains(t, e.sticky(7), "The freeze lifts itself at "+expiry.UTC().Format("2006-01-02 15:04 UTC")+".")
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Len(t, e.gh.Dispatches(), 2)

	e.clock.Advance(time.Hour)
	assert.Equal(t, [2]int{0, 1}, e.m.freezesActive(), "the gauge waits for the next pass")
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Len(t, e.gh.Dispatches(), 3, "the pass that lifts an expired freeze dispatches the held wave")
	assert.Equal(t, [2]int{0, 0}, e.m.freezesActive())
	lifted := e.audit("freeze_lifted")
	require.Len(t, lifted, 1)
	assert.Equal(t, store.SystemActor, lifted[0].Actor)
	assert.Equal(t, true, lifted[0].Details["expired"])
	stored, err := e.st.GetFreeze(e.ctx, uuid.MustParse(f.ID))
	require.NoError(t, err)
	require.NotNil(t, stored.LiftedAt)
	_, err = e.svc.LiftFreeze(e.ctx, "carol", uuid.MustParse(f.ID))
	require.ErrorIs(t, err, principal.ErrNotFound, "an expired freeze is lifted once")
}

func TestAnExpiredFreezeNoLongerRefusesBeforeReconcile(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	expiry := e.clock.Now().Add(time.Minute)
	e.freeze(&e.repo, v1.CreateFreezeRequest{ExpiresAt: &expiry})
	e.clock.Advance(time.Minute)
	e.comment(7, applier, "stackorder apply")
	assert.Equal(t, v1.RunApplying, e.applyRun(7).Status)
	again := e.freeze(&e.repo, v1.CreateFreezeRequest{Reason: "next"})
	assert.Equal(t, "next", again.Reason, "an expired freeze leaves room for a new one before reconcile lifts it")
}

func TestFreezeRefusesAnOnMergeApply(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.Mode = v1.ApplyOnMerge
	e := newEnv(t, cfg)
	e.planned(7, headSHA)
	f := e.freeze(nil, v1.CreateFreezeRequest{Reason: "change freeze"})
	merged := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{
		Number: 7, State: gh.IssueClosed, Merged: true, MergeCommitSHA: mergeSHA, HeadSHA: headSHA, BaseSHA: baseSHA, User: gh.User{Login: author},
	})
	merged.Sender = gh.User{Login: applier}
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, merged))

	runsOf, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, Mode: v1.ModeApply})
	require.NoError(t, err)
	assert.Empty(t, runsOf, "a frozen merge starts no apply")
	assert.Empty(t, e.gh.Dispatches(), "nothing was dispatched")
	body := e.lastComment(7)
	assert.Contains(t, body, "**`stackorder apply (on merge)` was refused.**")
	assert.Contains(t, body, "change freeze")
	assert.Contains(t, body, "This merge is not applied when the freeze is lifted.")
	assert.Contains(t, body, "`stackorder apply --local --stack <stack>`")
	refused := e.audit("apply_frozen")
	require.Len(t, refused, 1)
	assert.Equal(t, applier, refused[0].Actor)
	assert.InDelta(t, 7, refused[0].Details["pr"], 0)

	e.lift(f)
	_, err = e.st.Pool().Exec(e.ctx, `UPDATE audit SET target = 'acme/old-name' WHERE action = 'apply_frozen'`)
	require.NoError(t, err, "the merge was refused under the repository's earlier name")
	comments := len(e.comments(7))
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, merged))
	runsOf, _, err = e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, Mode: v1.ModeApply})
	require.NoError(t, err)
	assert.Empty(t, runsOf, "a replay of the refused merge after the freeze does not apply it")
	assert.Len(t, e.comments(7), comments, "nor comments it again")
}

func TestFreezeRefusesAManualApply(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	f := e.freeze(&e.repo, v1.CreateFreezeRequest{})
	req := v1.CreateRunRequest{Repo: repoName, SHA: mainSHA, Mode: v1.ModeApply, Trigger: v1.TriggerManual, Stacks: []string{vpc}}
	_, err := e.svc.CreateRun(e.ctx, apiKey(), req)
	require.ErrorIs(t, err, principal.ErrLocked)
	var coded *principal.CodedError
	require.ErrorAs(t, err, &coded)
	assert.Equal(t, v1.ErrCodeFrozen, coded.Code)
	assert.Contains(t, coded.Message, "applies to acme/infra are frozen")
	assert.Contains(t, coded.Message, "by alice: incident 42")
	frozen, ok := coded.Details["freeze"].(v1.Freeze)
	require.True(t, ok)
	assert.Equal(t, f.ID, frozen.ID)
	manual, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, Mode: v1.ModeApply})
	require.NoError(t, err)
	assert.Empty(t, manual)
	assert.Empty(t, e.locks())

	e.lift(f)
	_, err = e.svc.CreateRun(e.ctx, apiKey(), req)
	require.NoError(t, err)
}

func TestFreezeRejectsAPendingDeployment(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	ds := e.gh.Dispatches()
	require.Len(t, ds, 2)
	for _, d := range ds {
		e.gh.SetJobs(repoName, d.RunID, nil)
	}
	e.freeze(nil, v1.CreateFreezeRequest{Reason: "change freeze"})
	env := entries(t, ds[0])[0].Environment
	require.NoError(t, e.svc.HandleDeploymentProtectionRule(e.ctx, e.gh.DeploymentProtectionRuleEvent(repoName, ds[0].RunID, env, mainSHA)))
	decisions := e.gh.ProtectionRuleDecisions()
	require.Len(t, decisions, 1)
	assert.Equal(t, gh.DeploymentRejected, decisions[0].State)
	assert.Contains(t, decisions[0].Comment, "applies to every repository of this server are frozen")
	assert.Contains(t, decisions[0].Comment, "change freeze")
}

const protectionRoute = "POST /repos/{owner}/{repo}/actions/runs/{run_id}/deployment_protection_rule"

func TestAFreezeSetWhileAPendingDeploymentIsVettedRejectsIt(t *testing.T) {
	for name, setup := range map[string]func(e *env, frozen *v1.Freeze){
		"during the gate": func(e *env, frozen *v1.Freeze) {
			e.gh.BeforeNext("GET /repos/{owner}/{repo}/pulls/{pull_number}/reviews", func() {
				*frozen = e.freeze(&e.repo, v1.CreateFreezeRequest{})
			})
		},
		"during a rate limit wait of the approval": func(e *env, frozen *v1.Freeze) {
			e.gh.BeforeNext(protectionRoute, func() {
				*frozen = e.freeze(&e.repo, v1.CreateFreezeRequest{})
				e.gh.SecondaryRateLimitNext(time.Second)
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, baseConfig())
			e.planned(7, headSHA)
			e.comment(7, applier, "stackorder apply")
			ds := e.gh.Dispatches()
			require.Len(t, ds, 2)
			for _, d := range ds {
				e.gh.SetJobs(repoName, d.RunID, nil)
			}
			var f v1.Freeze
			setup(e, &f)
			env := entries(t, ds[0])[0].Environment
			require.NoError(t, e.svc.HandleDeploymentProtectionRule(e.ctx, e.gh.DeploymentProtectionRuleEvent(repoName, ds[0].RunID, env, mainSHA)))
			require.NotEmpty(t, f.ID, "the freeze was set while the deployment was vetted")
			decisions := e.gh.ProtectionRuleDecisions()
			require.Len(t, decisions, 1)
			assert.Equal(t, gh.DeploymentRejected, decisions[0].State)
			assert.Contains(t, decisions[0].Comment, "applies to acme/infra are frozen")
		})
	}
}

func TestFreezeWithDriftStopsDriftChecks(t *testing.T) {
	cfg := baseConfig()
	cfg.Drift = v1.DriftConfig{Schedule: "0 6 * * *"}
	e := newEnv(t, cfg)
	g := testGraph(mainSHA)
	gid, _, err := e.st.SaveGraph(e.ctx, repoID, &g)
	require.NoError(t, err)
	_, err = e.st.SetDefaultGraph(e.ctx, repoID, gid)
	require.NoError(t, err)
	st := e.stack(vpc)
	q := &jobQueue{keys: map[string]bool{}}

	applies := e.freeze(&e.repo, v1.CreateFreezeRequest{})
	require.NoError(t, e.svc.ScheduleDrift(e.ctx, repoID, q.enqueue))
	assert.Len(t, q.take(), 5, "a freeze without include_drift leaves drift checks alone")
	e.startDriftCheck(st)
	e.lift(applies)

	both := e.freeze(nil, v1.CreateFreezeRequest{IncludeDrift: true})
	e.clock.Advance(time.Hour)
	require.NoError(t, e.svc.ScheduleDrift(e.ctx, repoID, q.enqueue))
	assert.Empty(t, q.take(), "a freeze with include_drift schedules no drift check")
	dispatched := len(e.gh.Dispatches())
	require.NoError(t, e.svc.RunDriftStack(e.ctx, repoID, st.ID.String()))
	assert.Len(t, e.gh.Dispatches(), dispatched, "a drift job queued before the freeze dispatches nothing")
	assert.Equal(t, 1, e.m.driftChecksSkipped()["frozen"])

	e.lift(both)
	require.NoError(t, e.svc.ScheduleDrift(e.ctx, repoID, q.enqueue))
	assert.Len(t, q.take(), 5, "drift checks resume once the freeze is lifted")
}

func TestAnyFreezeWithDriftStopsDriftChecks(t *testing.T) {
	for _, repoFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "repository freeze first", false: "server freeze first"}[repoFirst], func(t *testing.T) {
			cfg := baseConfig()
			cfg.Drift = v1.DriftConfig{Schedule: "0 6 * * *"}
			e := newEnv(t, cfg)
			g := testGraph(mainSHA)
			gid, _, err := e.st.SaveGraph(e.ctx, repoID, &g)
			require.NoError(t, err)
			_, err = e.st.SetDefaultGraph(e.ctx, repoID, gid)
			require.NoError(t, err)
			st := e.stack(vpc)
			q := &jobQueue{keys: map[string]bool{}}

			if repoFirst {
				e.freeze(&e.repo, v1.CreateFreezeRequest{})
				e.clock.Advance(time.Minute)
				e.freeze(nil, v1.CreateFreezeRequest{Reason: "change freeze", IncludeDrift: true})
			} else {
				e.freeze(nil, v1.CreateFreezeRequest{Reason: "change freeze"})
				e.clock.Advance(time.Minute)
				e.freeze(&e.repo, v1.CreateFreezeRequest{IncludeDrift: true})
			}
			require.NoError(t, e.svc.ScheduleDrift(e.ctx, repoID, q.enqueue))
			assert.Empty(t, q.take(), "a later freeze with include_drift stops drift checks behind an earlier one without it")
			dispatched := len(e.gh.Dispatches())
			require.NoError(t, e.svc.RunDriftStack(e.ctx, repoID, st.ID.String()))
			assert.Len(t, e.gh.Dispatches(), dispatched)
			assert.Equal(t, 1, e.m.driftChecksSkipped()["frozen"])
		})
	}
}

func TestFreezeKeepsUnlockWorking(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, map[string]bool{vpc: false})
	}
	e.freeze(&e.repo, v1.CreateFreezeRequest{})
	e.comment(7, applier, "stackorder unlock")
	assert.Empty(t, e.locks(), "a stuck lock can still be released while frozen")
}

func TestSetFreezeValidates(t *testing.T) {
	e := newEnv(t, baseConfig())
	past := e.clock.Now().Add(-time.Second)
	cases := []struct {
		name  string
		req   v1.CreateFreezeRequest
		field string
	}{
		{"no reason", v1.CreateFreezeRequest{Reason: "  "}, "reason"},
		{"a reason too long", v1.CreateFreezeRequest{Reason: strings.Repeat("é", v1.MaxFreezeReason+1)}, "reason"},
		{"an expiry in the past", v1.CreateFreezeRequest{Reason: "x", ExpiresAt: &past}, "expires_at"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.svc.SetFreeze(e.ctx, "alice", &e.repo, tc.req)
			var bad *principal.InvalidError
			require.ErrorAs(t, err, &bad)
			assert.Equal(t, tc.field, bad.Field)
		})
	}
	f, err := e.svc.SetFreeze(e.ctx, "alice", &e.repo, v1.CreateFreezeRequest{Reason: strings.Repeat("é", v1.MaxFreezeReason)})
	require.NoError(t, err, "a reason of exactly the limit is accepted")
	assert.Equal(t, repoName, f.Repo)
	_, err = e.svc.SetFreeze(e.ctx, "bob", &e.repo, v1.CreateFreezeRequest{Reason: "again"})
	require.ErrorIs(t, err, principal.ErrConflict)
	assert.Contains(t, err.Error(), "acme/infra is already frozen")
	_, err = e.svc.LiftFreeze(e.ctx, "carol", uuid.New())
	require.ErrorIs(t, err, principal.ErrNotFound)
}
