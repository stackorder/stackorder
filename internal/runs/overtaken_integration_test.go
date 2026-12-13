//go:build integration

package runs_test

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/runs"
	"github.com/stackorder/stackorder/internal/store"
	"github.com/stackorder/stackorder/internal/testutil/ghfake"
)

const (
	replannedSHA = "6666666666666666666666666666666666666666"
	closedSHA    = "7777777777777777777777777777777777777777"
	secondMerge  = "8888888888888888888888888888888888888888"
)

func (e *env) drive(from int) []string {
	e.t.Helper()
	var kinds []string
	reported := map[int64]bool{}
	for progressed := true; progressed; {
		progressed = false
		for _, d := range e.dispatchesFrom(from) {
			if !reported[d.RunID] {
				reported[d.RunID] = true
				e.reportAll(d, nil)
				progressed = true
			}
		}
		for _, j := range e.queue.take() {
			kinds = append(kinds, j.Kind)
			require.NoError(e.t, e.svc.HandleJob(e.ctx, j.Kind, j.Payload))
			progressed = true
		}
	}
	return kinds
}

func (e *env) refreshes() []queuedJob {
	var out []queuedJob
	for _, j := range e.queue.take() {
		if j.Kind == runs.JobOvertakenPlans {
			out = append(out, j)
		}
	}
	return out
}

func (e *env) checkAt(name, sha string) ghfake.CheckRun {
	e.t.Helper()
	var found *ghfake.CheckRun
	for _, c := range e.gh.CheckRuns(repoName) {
		if c.Name == name && c.HeadSHA == sha {
			c := c
			found = &c
		}
	}
	require.NotNil(e.t, found, "check run %q on %s", name, sha)
	return *found
}

func (e *env) merge(pr int, mergeCommit, head string) {
	e.t.Helper()
	ev := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{
		Number: pr, State: gh.IssueClosed, Merged: true, MergeCommitSHA: mergeCommit, HeadSHA: head, BaseSHA: baseSHA, User: gh.User{Login: author},
	})
	ev.Sender = gh.User{Login: applier}
	require.NoError(e.t, e.svc.HandlePullRequest(e.ctx, ev))
}

func (e *env) applyFinished(pr int) time.Time {
	e.t.Helper()
	run := e.applyRun(pr)
	require.NotNil(e.t, run.FinishedAt, "apply run of #%d finished", pr)
	return *run.FinishedAt
}

func (e *env) applyRuns(pr int) []store.Run {
	e.t.Helper()
	out, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: pr, Mode: v1.ModeApply})
	require.NoError(e.t, err)
	return out
}

func TestApplyGateRefusesAPlanAnotherPullRequestApplied(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	e.planned(42, newHeadSHA)
	e.planned(43, closedSHA)
	e.gh.SetPull(repoName, gh.PullRequest{Number: 43, State: gh.IssueClosed, HeadSHA: closedSHA, BaseSHA: baseSHA, User: gh.User{Login: author}})
	closedChecks := len(e.checkAt(report.StackCheckName(report.CheckPlan, vpc), closedSHA).History)
	e.planned(41, headSHA)

	from := len(e.gh.Dispatches())
	e.comment(41, applier, "stackorder apply")
	kinds := e.drive(from)
	first := e.applyRun(41)
	require.Equal(t, v1.RunApplied, first.Status)
	assert.Contains(t, kinds, runs.JobOvertakenPlans, "recording the apply queues the refresh of the plans it overtook")

	stale := e.checkAt(report.StackCheckName(report.CheckPlan, vpc), newHeadSHA)
	assert.Equal(t, "Stale: applied by #41", stale.Output.Title)
	assert.Equal(t, gh.ConclusionActionRequired, stale.Conclusion)
	assert.Contains(t, stale.Output.Summary, "comment `stackorder plan stacks/prod/vpc`")
	rollup := e.checkAt(report.CheckPlan, newHeadSHA)
	assert.Equal(t, "Stale: 4 stacks applied since this plan", rollup.Output.Title)
	assert.Equal(t, gh.ConclusionActionRequired, rollup.Conclusion, "a required stackorder/plan check stops the merge")
	assert.Contains(t, e.sticky(42), "**Stale plans.**")
	assert.Contains(t, e.sticky(42), "| stale |")

	assert.Equal(t, gh.ConclusionSuccess, e.checkAt(report.CheckPlan, headSHA).Conclusion, "the applier's own plan is not stale")
	assert.NotContains(t, e.sticky(41), "Stale")
	assert.Len(t, e.checkAt(report.StackCheckName(report.CheckPlan, vpc), closedSHA).History, closedChecks, "a closed pull request is left alone")

	e.merge(41, mergeSHA, headSHA)
	require.Empty(t, e.locks())

	dispatched := len(e.gh.Dispatches())
	e.comment(42, applier, "stackorder apply")
	refusal := e.lastComment(42)
	assert.Contains(t, refusal, "**Layer 3, plans for the head commit** (`stacks/prod/vpc`, ")
	assert.Contains(t, refusal, "applied by #41 (run "+first.ID+") at ")
	assert.Contains(t, refusal, "comment `stackorder plan stacks/prod/vpc ")
	assert.Len(t, e.gh.Dispatches(), dispatched, "nothing is dispatched")
	assert.Empty(t, e.locks(), "no lock is taken")
	assert.Empty(t, e.applyRuns(42))

	e.clock.Advance(time.Hour)
	e.planned(42, replannedSHA)
	e.comment(42, applier, "stackorder apply")
	assert.NotEmpty(t, e.dispatchesFrom(dispatched), "a plan made after the other apply is applied")
	assert.Len(t, e.applyRuns(42), 1)
}

func TestOnMergeApplyRefusesAPlanAnotherMergeApplied(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.Mode = v1.ApplyOnMerge
	e := newEnv(t, cfg, withQueue())
	e.planned(42, newHeadSHA)
	e.planned(41, headSHA)

	from := len(e.gh.Dispatches())
	e.merge(41, mergeSHA, headSHA)
	e.drive(from)
	first := e.applyRun(41)
	require.Equal(t, v1.RunApplied, first.Status)
	assert.Equal(t, gh.ConclusionActionRequired, e.checkAt(report.CheckPlan, newHeadSHA).Conclusion)

	dispatched := len(e.gh.Dispatches())
	e.merge(42, secondMerge, newHeadSHA)
	refusal := e.lastComment(42)
	assert.Contains(t, refusal, "`stackorder apply (on merge)` was refused.")
	assert.Contains(t, refusal, "applied by #41 (run "+first.ID+")")
	assert.Contains(t, refusal, "the pull request is merged and cannot be planned again, so the merge applied none of these stacks")
	assert.Contains(t, refusal, "with a manual run from an up-to-date checkout of the default branch, which plans afresh: `stackorder apply --local --stack <stack>`")
	assert.NotContains(t, refusal, "comment `stackorder plan", "a merged pull request cannot be planned again")
	assert.Len(t, e.gh.Dispatches(), dispatched, "nothing is dispatched")
	assert.Empty(t, e.applyRuns(42), "no apply starts to fail mid-wave")
	assert.Empty(t, e.locks())
}

func TestOnMergeRefusalListsEveryStackTheMergeLeftUnapplied(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.Mode = v1.ApplyOnMerge
	e := newEnv(t, cfg, withQueue())
	e.planned(42, newHeadSHA)
	e.openPull(41, headSHA)
	job, runID, resp := e.startPlan(41, headSHA, staging+"/main.tf")
	require.Len(t, resp.Affected, 1)
	_, err := e.svc.RecordResult(e.ctx, job.p, runID, staging, planResult(staging, headSHA, 1))
	require.NoError(t, err)

	from := len(e.gh.Dispatches())
	e.merge(41, mergeSHA, headSHA)
	e.drive(from)
	require.Equal(t, v1.RunApplied, e.applyRun(41).Status)

	dispatched := len(e.gh.Dispatches())
	e.merge(42, secondMerge, newHeadSHA)
	refusal := e.lastComment(42)
	assert.Contains(t, refusal, "**Layer 3, plans for the head commit** (4 stacks, listed in order below): the pull request is merged")
	assert.Contains(t, refusal, "**Layer 3, plans for the head commit, in order** (4 stacks):\n\n1. `"+vpc+"`\n2. `"+staging+"`\n3. `"+eks+"`\n4. `"+apps+"`\n",
		"every stack the refused apply leaves unapplied, by wave, not only the stale one")
	assert.Contains(t, refusal, "**Layer 3, plans for the head commit** (`"+staging+"`): applied by #41")
	assert.Len(t, e.gh.Dispatches(), dispatched, "nothing is dispatched")
	assert.Empty(t, e.applyRuns(42))
}

func TestAPlanThatStartedBeforeAnotherApplyFinishedIsStale(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	e.planned(41, headSHA)
	e.openPull(42, newHeadSHA)
	job, runID, resp := e.startPlan(42, newHeadSHA)

	from := len(e.gh.Dispatches())
	e.comment(41, applier, "stackorder apply")
	kinds := e.drive(from)
	require.Equal(t, v1.RunApplied, e.applyRun(41).Status)
	assert.NotContains(t, kinds, runs.JobOvertakenPlans, "a plan still running has nothing to flag yet")
	wr, err := job.p.Claims.RunIDInt()
	require.NoError(t, err)
	afterApply := e.applyFinished(41).Add(time.Second)
	require.NoError(t, e.svc.HandleWorkflowJob(e.ctx, e.gh.WorkflowJobEvent("in_progress", repoName, gh.WorkflowJob{
		RunID: wr, Name: "plan / plan (" + apps + ")", Status: gh.RunStatusInProgress, StartedAt: afterApply,
	})))

	e.clock.Advance(time.Hour)
	for _, a := range resp.Affected {
		res := planResult(a.Key, newHeadSHA, 1)
		res.DurationMS = (2 * time.Hour).Milliseconds()
		if a.Key == apps {
			res.DurationMS = 1500
		}
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, res)
		require.NoError(t, err)
	}
	assert.Equal(t, "Stale: applied by #41", e.checkAt(report.StackCheckName(report.CheckPlan, vpc), newHeadSHA).Output.Title,
		"a plan that started before the apply finished counts, though it finished after")
	assert.Equal(t, gh.ConclusionSuccess, e.checkAt(report.StackCheckName(report.CheckPlan, apps), newHeadSHA).Conclusion,
		"a plan that started after the apply finished does not")

	e.merge(41, mergeSHA, headSHA)
	e.comment(42, applier, "stackorder apply")
	refusal := e.lastComment(42)
	assert.Contains(t, refusal, "**Layer 3, plans for the head commit** (`stacks/prod/vpc`, `stacks/staging/vpc`, `stacks/prod/eks`): applied by #41")
	assert.NotContains(t, refusal, "`stacks/prod/apps`")
}

func TestALateJobEventDoesNotMakeAPlanLookNewer(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	e.planned(41, headSHA)
	e.openPull(42, newHeadSHA)
	job, runID, resp := e.startPlan(42, newHeadSHA)
	wr, err := job.p.Claims.RunIDInt()
	require.NoError(t, err)
	jobsStarted := e.clock.Now().Add(-time.Minute)

	from := len(e.gh.Dispatches())
	e.comment(41, applier, "stackorder apply")
	e.drive(from)
	require.Equal(t, v1.RunApplied, e.applyRun(41).Status)
	afterApply := e.applyFinished(41).Add(time.Second)

	for i, key := range []string{vpc, eks, apps} {
		started := gh.WorkflowJob{RunID: wr, Name: "plan / plan (" + key + ")", Status: gh.RunStatusInProgress,
			HTMLURL: "https://github.com/acme/infra/actions/runs/5/job/" + itoa(i), StartedAt: afterApply}
		if key == vpc {
			started.StartedAt = jobsStarted
		}
		require.NoError(t, e.svc.HandleWorkflowJob(e.ctx, e.gh.WorkflowJobEvent("in_progress", repoName, started)),
			"the job events of the plan arrive after the other apply finished")
	}

	e.clock.Advance(time.Hour)
	for _, a := range resp.Affected {
		res := planResult(a.Key, newHeadSHA, 1)
		if a.Key == eks {
			res.DurationMS = (2 * time.Hour).Milliseconds()
		}
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, res)
		require.NoError(t, err)
	}
	title := func(key string) string {
		return e.checkAt(report.StackCheckName(report.CheckPlan, key), newHeadSHA).Output.Title
	}
	assert.Equal(t, "Stale: applied by #41", title(vpc), "the job's start as GitHub reports it counts, not when its event arrived")
	assert.Equal(t, "Stale: applied by #41", title(eks), "the duration the result reports moves the start back")
	assert.NotContains(t, title(apps), "Stale", "a job that started after the apply, by both measures, is current")
}

func TestALateJobEventWithoutItsStartDatesAPlanFromItsRun(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.FromPlan = ptr(false)
	e := newEnv(t, cfg, withQueue())
	e.planned(41, headSHA)
	e.openPull(42, newHeadSHA)
	job, runID, resp := e.startPlan(42, newHeadSHA)
	wr, err := job.p.Claims.RunIDInt()
	require.NoError(t, err)

	from := len(e.gh.Dispatches())
	e.comment(41, applier, "stackorder apply")
	e.drive(from)
	require.Equal(t, v1.RunApplied, e.applyRun(41).Status)

	e.clock.Advance(time.Hour)
	for _, a := range resp.Affected {
		require.NoError(t, e.svc.HandleWorkflowJob(e.ctx, e.gh.WorkflowJobEvent("in_progress", repoName, gh.WorkflowJob{
			RunID: wr, Name: "plan / plan (" + a.Key + ")", Status: gh.RunStatusInProgress,
		})), "the job event, without the job's start, arrives an hour late")
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, newHeadSHA, 1))
		require.NoError(t, err, "and so does the result")
	}
	for _, a := range resp.Affected {
		assert.Equal(t, "Stale: applied by #41", e.checkAt(report.StackCheckName(report.CheckPlan, a.Key), newHeadSHA).Output.Title,
			"%s: a plan with no reported start dates from its run's creation, not from when its event arrived", a.Key)
	}

	e.merge(41, mergeSHA, headSHA)
	dispatched := len(e.gh.Dispatches())
	e.comment(42, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(42), "applied by #41", "with apply.from_plan false the gate refuses the stale stacks too")
	assert.Len(t, e.gh.Dispatches(), dispatched, "nothing is dispatched")
}

func TestAJobEventOfAnOlderAttemptLeavesThePlanAlone(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	e.planned(41, headSHA)
	e.openPull(42, newHeadSHA)
	firstAttemptStarted := e.clock.Now()

	from := len(e.gh.Dispatches())
	e.comment(41, applier, "stackorder apply")
	e.drive(from)
	require.Equal(t, v1.RunApplied, e.applyRun(41).Status)

	e.clock.Advance(time.Minute)
	job := e.planJob(42)
	job.p.Claims.RunAttempt = "2"
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: newHeadSHA, BaseSHA: baseSHA, PRNumber: 42, Mode: v1.ModePlan})
	require.NoError(t, err)
	resp, err := e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{Graph: testGraph(newHeadSHA), ChangedPaths: []string{"modules/vpc/main.tf"}})
	require.NoError(t, err)
	wr, err := job.p.Claims.RunIDInt()
	require.NoError(t, err)
	attempt := func(n int, key string, started time.Time) *gh.WorkflowJobEvent {
		return e.gh.WorkflowJobEvent("in_progress", repoName, gh.WorkflowJob{
			RunID: wr, RunAttempt: n, Name: "plan / plan (" + key + ")", Status: gh.RunStatusInProgress, StartedAt: started,
		})
	}
	for _, a := range resp.Affected {
		require.NoError(t, e.svc.HandleWorkflowJob(e.ctx, attempt(2, a.Key, e.clock.Now())))
		require.NoError(t, e.svc.HandleWorkflowJob(e.ctx, attempt(1, a.Key, firstAttemptStarted)),
			"the first attempt's event arrives late")
		_, err := e.svc.RecordResult(e.ctx, job.p, created.RunID, a.Key, planResult(a.Key, newHeadSHA, 1))
		require.NoError(t, err)
	}
	for _, rs := range e.run(created.RunID).Stacks {
		assert.NotContains(t, e.checkAt(report.StackCheckName(report.CheckPlan, rs.Key), newHeadSHA).Output.Title, "Stale",
			"%s: an older attempt's start does not date the newer attempt's plan", rs.Key)
	}
}

func TestAJobStartRecordedWhileTheResultWinsARaceIsKept(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	e.planned(41, headSHA)
	e.openPull(42, newHeadSHA)
	job, runID, resp := e.startPlan(42, newHeadSHA)
	wr, err := job.p.Claims.RunIDInt()
	require.NoError(t, err)

	from := len(e.gh.Dispatches())
	e.comment(41, applier, "stackorder apply")
	e.drive(from)
	require.Equal(t, v1.RunApplied, e.applyRun(41).Status)
	afterApply := e.applyFinished(41).Add(time.Second)

	e.clock.Advance(time.Hour)
	for _, a := range resp.Affected {
		ev := e.gh.WorkflowJobEvent("in_progress", repoName, gh.WorkflowJob{
			RunID: wr, Name: "plan / plan (" + a.Key + ")", Status: gh.RunStatusInProgress, StartedAt: afterApply,
		})
		require.NoError(t, e.svc.HandleWorkflowJobAfter(e.ctx, ev, func() {
			_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, newHeadSHA, 1))
			require.NoError(t, err, "the result is recorded between the read and the update of the job event")
		}))
	}
	for _, rs := range e.run(runID).Stacks {
		assert.Equal(t, v1.StackPlanned, rs.Status, "%s: the job event does not undo the result", rs.Key)
		require.NotNil(t, rs.StartedAt, "%s", rs.Key)
		assert.True(t, afterApply.Equal(*rs.StartedAt), "%s: the job's start is kept though the result won the race", rs.Key)
		assert.NotContains(t, e.checkAt(report.StackCheckName(report.CheckPlan, rs.Key), newHeadSHA).Output.Title, "Stale", "%s", rs.Key)
	}
}

func TestAPlanWhoseResultArrivesBeforeItsJobEventIsDatedFromItsRun(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	e.planned(41, headSHA)
	e.openPull(42, newHeadSHA)
	job, runID, resp := e.startPlan(42, newHeadSHA)
	wr, err := job.p.Claims.RunIDInt()
	require.NoError(t, err)
	jobsStarted := e.clock.Now()

	from := len(e.gh.Dispatches())
	e.comment(41, applier, "stackorder apply")
	e.drive(from)
	require.Equal(t, v1.RunApplied, e.applyRun(41).Status)

	e.clock.Advance(time.Hour)
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, newHeadSHA, 1))
		require.NoError(t, err, "the result arrives an hour late, after retries its duration does not count")
	}
	title := func(key string) string {
		return e.checkAt(report.StackCheckName(report.CheckPlan, key), newHeadSHA).Output.Title
	}
	for _, key := range []string{vpc, eks, apps} {
		assert.Equal(t, "Stale: applied by #41", title(key), "%s: without its job's start, a plan dates from its run's creation", key)
	}

	jobEvent := func(key string, started time.Time) {
		require.NoError(t, e.svc.HandleWorkflowJob(e.ctx, e.gh.WorkflowJobEvent("completed", repoName, gh.WorkflowJob{
			RunID: wr, Name: "plan / plan (" + key + ")", Status: gh.RunStatusCompleted, StartedAt: started,
		})))
	}
	jobEvent(vpc, jobsStarted)
	jobEvent(apps, e.applyFinished(41).Add(time.Second))
	assert.Equal(t, "Stale: applied by #41", title(vpc), "a job that started before the apply stays stale")
	assert.NotContains(t, title(apps), "Stale", "the job start a late event reports dates the plan")
	assert.Equal(t, "Stale: applied by #41", title(eks))
}

func TestARefreshThatCannotBeQueuedIsQueuedWhenTheResultIsPostedAgain(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	e.planned(42, newHeadSHA)
	e.planned(41, headSHA)

	from := len(e.gh.Dispatches())
	e.comment(41, applier, "stackorder apply")
	ds := e.dispatchesFrom(from)
	require.NotEmpty(t, ds)
	d := ds[0]
	en := entries(t, d)[0]
	p := e.dispatchJob(d.RunID, en.Environment)
	applyID := d.Inputs["run_id"]
	_, err := e.svc.GetRunForPrincipal(e.ctx, p, applyID)
	require.NoError(t, err)
	e.queue.take()

	e.queue.failNext(runs.JobOvertakenPlans, errors.New("queue unavailable"))
	_, err = e.svc.RecordResult(e.ctx, p, applyID, en.Key, applyResult(true))
	require.Error(t, err, "a refresh that cannot be queued fails the result, so the runner posts it again")
	assert.Equal(t, v1.StackApplied, stackStatuses(e.run(applyID))[en.Key], "the apply itself is recorded")
	assert.Empty(t, e.refreshes())

	_, err = e.svc.RecordResult(e.ctx, p, applyID, en.Key, applyResult(true))
	require.NoError(t, err)
	refresh := e.refreshes()
	require.Len(t, refresh, 1, "the repeated result queues the refresh")
	require.NoError(t, e.svc.HandleJob(e.ctx, refresh[0].Kind, refresh[0].Payload))
	assert.Equal(t, "Stale: applied by #41", e.checkAt(report.StackCheckName(report.CheckPlan, en.Key), newHeadSHA).Output.Title)
	assert.Equal(t, gh.ConclusionActionRequired, e.checkAt(report.CheckPlan, newHeadSHA).Conclusion)
}

func TestARequestThatLosesARaceWithTheSameApplyResultQueuesTheRefresh(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue(), withArtifacts())
	e.planned(42, newHeadSHA)
	e.planned(41, headSHA)

	from := len(e.gh.Dispatches())
	e.comment(41, applier, "stackorder apply")
	ds := e.dispatchesFrom(from)
	require.NotEmpty(t, ds)
	d := ds[0]
	en := entries(t, d)[0]
	p := e.dispatchJob(d.RunID, en.Environment)
	applyID := d.Inputs["run_id"]
	_, err := e.svc.GetRunForPrincipal(e.ctx, p, applyID)
	require.NoError(t, err)
	e.queue.take()

	res := applyResult(true)
	res.PlanText = "# apply of " + en.Key
	var winner error
	e.artifacts.beforePut = func() {
		e.queue.failNext(runs.JobOvertakenPlans, errors.New("queue unavailable"))
		_, winner = e.svc.RecordResult(e.ctx, p, applyID, en.Key, res)
	}
	_, err = e.svc.RecordResult(e.ctx, p, applyID, en.Key, res)
	require.Error(t, winner, "the request that records the apply first cannot queue the refresh")
	require.NoError(t, err, "the request that lost the race sees its own result recorded")
	assert.Equal(t, v1.StackApplied, stackStatuses(e.run(applyID))[en.Key])
	assert.Len(t, e.refreshes(), 1, "the request that lost the race queues the refresh")
}

func TestOnlyThePlanRunHoldingTheCurrentPlanIsRenderedAgain(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	first := e.planned(42, newHeadSHA)
	e.comment(42, applier, "stackorder plan "+vpc)
	ds := e.gh.Dispatches()
	require.Len(t, ds, 1)
	replan := ds[0].Inputs["run_id"]
	p := e.dispatchJob(ds[0].RunID, v1.DefaultEnvironment)
	_, err := e.svc.GetRunForPrincipal(e.ctx, p, replan)
	require.NoError(t, err)
	_, err = e.svc.RecordResult(e.ctx, p, replan, vpc, planResult(vpc, newHeadSHA, 1))
	require.NoError(t, err)
	e.planned(41, headSHA)

	name := report.StackCheckName(report.CheckPlan, vpc)
	updates := func(runID string) int {
		for _, c := range e.gh.CheckRuns(repoName) {
			if c.Name == name && c.HeadSHA == newHeadSHA && c.ExternalID == runID {
				return len(c.History)
			}
		}
		t.Fatalf("no %q check of run %s", name, runID)
		return 0
	}
	before := updates(first)

	from := len(e.gh.Dispatches())
	e.comment(41, applier, "stackorder apply")
	e.drive(from)
	require.Equal(t, v1.RunApplied, e.applyRun(41).Status)

	assert.Equal(t, before, updates(first), "the plan run whose row a newer plan replaced is left alone")
	for _, c := range e.gh.CheckRuns(repoName) {
		if c.Name == name && c.ExternalID == replan {
			assert.Equal(t, "Stale: applied by #41", c.Output.Title)
		}
	}
}

func TestAnApplyThatFinishesAfterTheGateStillRefusesTheOvertakenPlan(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	e.planned(42, newHeadSHA)
	e.planned(41, headSHA)

	dispatched := len(e.gh.Dispatches())
	_, failures, err := e.svc.StartApplyAfter(e.ctx, e.repo, 42, newHeadSHA, applier, func() {
		from := len(e.gh.Dispatches())
		e.comment(41, applier, "stackorder apply")
		e.drive(from)
		require.Equal(t, v1.RunApplied, e.applyRun(41).Status)
		e.merge(41, mergeSHA, headSHA)
		require.Empty(t, e.locks(), "the other apply released its locks before this apply takes them")
		dispatched = len(e.gh.Dispatches())
	})
	require.NoError(t, err)
	first := e.applyRun(41)

	require.NotEmpty(t, failures)
	for _, f := range failures {
		assert.Equal(t, report.LayerPlans, f.Layer)
		assert.Contains(t, f.Reason, "applied by #41 (run "+first.ID+")")
	}
	assert.Contains(t, failures[0].Stacks, vpc)
	assert.Len(t, e.gh.Dispatches(), dispatched, "nothing is dispatched")
	assert.Empty(t, e.applyRuns(42), "the apply run is rolled back")
	assert.Empty(t, e.locks(), "no lock is kept")
}
