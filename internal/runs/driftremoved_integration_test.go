//go:build integration

package runs_test

import (
	"encoding/json"
	"fmt"
	"net/http"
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

const legacy = "stacks/prod/legacy"

func driftIssueConfig() *v1.RepoConfig {
	cfg := baseConfig()
	cfg.Drift = v1.DriftConfig{Schedule: "0 6 * * *", OpenIssue: true}
	return cfg
}

func (e *env) defaultGraphWithLegacy() store.Stack {
	e.t.Helper()
	g := testGraph(mainSHA)
	g.Stacks = append(g.Stacks, v1.Stack{Key: legacy, Path: legacy, Backend: &v1.Backend{Type: "s3", Bucket: "state", Key: legacy + ".tfstate"}})
	id, _, err := e.st.SaveGraph(e.ctx, repoID, &g)
	require.NoError(e.t, err)
	_, err = e.st.SetDefaultGraph(e.ctx, repoID, id)
	require.NoError(e.t, err)
	return e.stack(legacy)
}

func (e *env) startDriftCheck(st store.Stack) ghfake.Dispatch {
	e.t.Helper()
	e.clock.Advance(time.Hour)
	require.NoError(e.t, e.svc.RunDriftStack(e.ctx, repoID, st.ID.String()))
	ds := e.gh.Dispatches()
	require.NotEmpty(e.t, ds)
	return ds[len(ds)-1]
}

func (e *env) reportDrift(d ghfake.Dispatch, key string, drifted bool) {
	e.t.Helper()
	res := v1.StackResult{Mode: v1.ModeDrift, Status: v1.ResultSuccess, Summary: &v1.PlanSummary{}}
	if drifted {
		res = v1.StackResult{Mode: v1.ModeDrift, Status: v1.ResultSuccess, ExitCode: 2, HasChanges: true, Summary: &v1.PlanSummary{Changes: 1, Changed: []string{"aws_route53_record.old"}}}
	}
	_, err := e.svc.RecordResult(e.ctx, e.dispatchJob(d.RunID, v1.DefaultEnvironment), d.Inputs["run_id"], key, res)
	require.NoError(e.t, err)
}

func (e *env) openDriftIssue(st store.Stack) int {
	e.t.Helper()
	e.reportDrift(e.startDriftCheck(st), st.Key, true)
	issues := e.gh.Issues(repoName)
	require.Len(e.t, issues, 1)
	require.Equal(e.t, gh.IssueOpen, issues[0].State)
	return issues[0].Number
}

func (e *env) pushWithoutLegacy() {
	e.t.Helper()
	e.removeLegacyAt(newHeadSHA)
}

func (e *env) removeLegacyAt(sha string) {
	e.t.Helper()
	e.gh.SetRef(repoName, "heads/main", sha)
	resp, err := e.svc.RecordDefaultGraph(e.ctx, e.pushJob("main", sha), repoName, v1.RecordGraphRequest{Graph: testGraph(sha)})
	require.NoError(e.t, err)
	require.True(e.t, resp.Recorded)
}

func (e *env) restoreLegacy() {
	e.t.Helper()
	back := testGraph(mergeSHA)
	back.Stacks = append(back.Stacks, v1.Stack{Key: legacy, Path: legacy})
	e.gh.SetRef(repoName, "heads/main", mergeSHA)
	resp, err := e.svc.RecordDefaultGraph(e.ctx, e.pushJob("main", mergeSHA), repoName, v1.RecordGraphRequest{Graph: back})
	require.NoError(e.t, err)
	require.True(e.t, resp.Recorded)
	require.Nil(e.t, e.stack(legacy).RemovedAt)
}

func (e *env) closeDriftIssueJobs() []queuedJob {
	e.t.Helper()
	var out []queuedJob
	for _, j := range e.queue.take() {
		if j.Kind == runs.JobCloseDriftIssue {
			out = append(out, j)
		}
	}
	return out
}

func (e *env) issue(number int) gh.Issue {
	e.t.Helper()
	for _, is := range e.gh.Issues(repoName) {
		if is.Number == number {
			return is
		}
	}
	e.t.Fatalf("no issue #%d", number)
	return gh.Issue{}
}

func TestMergeRemovingADriftedStackClosesItsIssue(t *testing.T) {
	e := newEnv(t, driftIssueConfig())
	gone := e.defaultGraphWithLegacy()
	num := e.openDriftIssue(gone)
	_, drifted, _ := e.m.snapshot()
	require.Equal(t, 1, drifted)

	off := baseConfig()
	off.Drift = v1.DriftConfig{Schedule: "0 6 * * *"}
	e.setConfig(off)
	e.planned(7, headSHA)
	e.gh.SetRef(repoName, "heads/main", mergeSHA)
	merged := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{
		Number: 7, State: gh.IssueClosed, Merged: true, MergeCommitSHA: mergeSHA, HeadSHA: headSHA, BaseSHA: baseSHA, User: gh.User{Login: author},
	})
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, merged))

	require.NotNil(t, e.stack(legacy).RemovedAt)
	assert.Equal(t, gh.IssueClosed, e.issue(num).State, "the issue is closed although open_issue was turned off since")
	cs := e.gh.Comments(repoName, num)
	require.Len(t, cs, 1)
	assert.Contains(t, cs[0].Body, "`"+legacy+"` in `"+repoName+"` was removed from the default branch at [`5555555`](https://github.com/acme/infra/commit/"+mergeSHA+")")
	_, drifted, _ = e.m.snapshot()
	assert.Zero(t, drifted, "the gauge drops the removed stack without waiting for another drift result")
}

func TestPushRemovingADriftedStackQueuesItsIssueClose(t *testing.T) {
	e := newEnv(t, driftIssueConfig(), withQueue())
	gone := e.defaultGraphWithLegacy()
	num := e.openDriftIssue(gone)
	e.queue.take()

	e.pushWithoutLegacy()
	jobs := e.closeDriftIssueJobs()
	require.Len(t, jobs, 1, "one close job per newly removed stack")
	removedAt := e.stack(legacy).RemovedAt
	require.NotNil(t, removedAt)
	assert.Equal(t, fmt.Sprintf("drift-removed:%s:%s:%d", gone.ID, newHeadSHA, removedAt.UnixMicro()), jobs[0].Dedupe)
	var job runs.CloseDriftIssueJob
	require.NoError(t, json.Unmarshal(jobs[0].Payload, &job))
	assert.True(t, removedAt.Equal(job.RemovedAt), "the job names the removal it was queued for")
	job.RemovedAt = time.Time{}
	assert.Equal(t, runs.CloseDriftIssueJob{RepoID: repoID, StackID: gone.ID.String(), SHA: newHeadSHA}, job)
	_, drifted, _ := e.m.snapshot()
	assert.Zero(t, drifted, "the gauge is refreshed when the graph is recorded")
	assert.Equal(t, gh.IssueOpen, e.issue(num).State, "GitHub is called from the job, not the request")

	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, jobs[0].Payload))
	assert.Equal(t, gh.IssueClosed, e.issue(num).State)
	require.Len(t, e.gh.Comments(repoName, num), 1)

	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, jobs[0].Payload), "a repeated job is harmless")
	assert.Len(t, e.gh.Comments(repoName, num), 1, "a closed issue is not commented on again")

	e.pushWithoutLegacy()
	assert.Empty(t, e.closeDriftIssueJobs(), "a stack that stays removed is not queued again")
}

func TestRemovedStackCloseLeavesAnIssueAPersonClosed(t *testing.T) {
	e := newEnv(t, driftIssueConfig(), withQueue())
	gone := e.defaultGraphWithLegacy()
	num := e.openDriftIssue(gone)
	e.queue.take()

	c, err := e.app.Client(e.ctx, instID)
	require.NoError(t, err)
	_, err = c.UpdateIssue(e.ctx, repoName, num, gh.IssueParams{State: gh.IssueClosed})
	require.NoError(t, err)

	e.pushWithoutLegacy()
	jobs := e.closeDriftIssueJobs()
	require.Len(t, jobs, 1)
	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, jobs[0].Payload))
	assert.Empty(t, e.gh.Comments(repoName, num), "an issue already closed is not touched")
}

func TestRemovedStackCloseSkipsAStackBackOnTheDefaultBranch(t *testing.T) {
	e := newEnv(t, driftIssueConfig(), withQueue())
	gone := e.defaultGraphWithLegacy()
	num := e.openDriftIssue(gone)
	e.queue.take()

	e.pushWithoutLegacy()
	jobs := e.closeDriftIssueJobs()
	require.Len(t, jobs, 1)
	_, drifted, _ := e.m.snapshot()
	require.Zero(t, drifted)
	e.restoreLegacy()
	_, drifted, _ = e.m.snapshot()
	assert.Equal(t, 1, drifted, "the gauge counts a returning stack's retained drift again, as the overview does")

	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, jobs[0].Payload))
	assert.Equal(t, gh.IssueOpen, e.issue(num).State, "drift checks resume for a stack back on the default branch")
	assert.Empty(t, e.gh.Comments(repoName, num))
}

func TestStackRemovedAgainByTheSameCommitQueuesAnotherClose(t *testing.T) {
	e := newEnv(t, driftIssueConfig(), withQueue())
	gone := e.defaultGraphWithLegacy()
	first := e.openDriftIssue(gone)
	e.queue.take()

	e.pushWithoutLegacy()
	jobs := e.closeDriftIssueJobs()
	require.Len(t, jobs, 1)
	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, jobs[0].Payload))
	require.Equal(t, gh.IssueClosed, e.issue(first).State)

	e.restoreLegacy()
	e.reportDrift(e.startDriftCheck(gone), legacy, true)
	issues := e.gh.Issues(repoName)
	require.Len(t, issues, 2)
	second := issues[len(issues)-1].Number
	require.NotEqual(t, first, second)
	require.Equal(t, gh.IssueOpen, e.issue(second).State)
	e.queue.take()

	e.pushWithoutLegacy()
	again := e.closeDriftIssueJobs()
	require.Len(t, again, 1, "a second removal by the same commit is not deduplicated against the first")
	assert.NotEqual(t, jobs[0].Dedupe, again[0].Dedupe)
	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, again[0].Payload))
	assert.Equal(t, gh.IssueClosed, e.issue(second).State)
}

func TestRemovedStackCloseSkipsAJobOfAnEarlierRemoval(t *testing.T) {
	e := newEnv(t, driftIssueConfig(), withQueue())
	gone := e.defaultGraphWithLegacy()
	num := e.openDriftIssue(gone)
	e.queue.take()

	e.pushWithoutLegacy()
	earlier := e.closeDriftIssueJobs()
	require.Len(t, earlier, 1)
	e.restoreLegacy()
	const laterSHA = "6666666666666666666666666666666666666666"
	e.removeLegacyAt(laterSHA)
	later := e.closeDriftIssueJobs()
	require.Len(t, later, 1)

	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, earlier[0].Payload))
	assert.Equal(t, gh.IssueOpen, e.issue(num).State, "a job queued for an earlier removal does not act on a later one")
	assert.Empty(t, e.gh.Comments(repoName, num))

	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, later[0].Payload))
	assert.Equal(t, gh.IssueClosed, e.issue(num).State)
	cs := e.gh.Comments(repoName, num)
	require.Len(t, cs, 1)
	assert.Contains(t, cs[0].Body, laterSHA, "the comment names the commit of the removal in force")
}

func TestLateDriftResultOfARemovedStackOpensNoIssue(t *testing.T) {
	e := newEnv(t, driftIssueConfig(), withQueue())
	gone := e.defaultGraphWithLegacy()
	num := e.openDriftIssue(gone)
	before := e.startDriftCheck(gone)
	after := e.startDriftCheck(gone)
	e.queue.take()

	e.pushWithoutLegacy()
	jobs := e.closeDriftIssueJobs()
	require.Len(t, jobs, 1)

	e.reportDrift(before, legacy, true)
	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, jobs[0].Payload))
	assert.Equal(t, gh.IssueClosed, e.issue(num).State, "a drift result recorded after the removal does not hide the issue to close")

	e.reportDrift(after, legacy, true)
	assert.Len(t, e.gh.Issues(repoName), 1, "a drift result for a removed stack opens no new issue")
	_, drifted, _ := e.m.snapshot()
	assert.Zero(t, drifted)
}

func TestDriftIssueOpenedWhileItsStackIsRemovedIsClosed(t *testing.T) {
	e := newEnv(t, driftIssueConfig(), withQueue())
	gone := e.defaultGraphWithLegacy()
	check := e.startDriftCheck(gone)
	e.queue.take()

	var early []queuedJob
	e.gh.BeforeNext("GET /repos/{owner}/{repo}/issues", func() {
		e.pushWithoutLegacy()
		early = e.closeDriftIssueJobs()
		for _, j := range early {
			assert.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, j.Payload))
		}
	})
	e.reportDrift(check, legacy, true)
	require.Len(t, early, 1, "the removal's own close job ran before the issue was opened")
	issues := e.gh.Issues(repoName)
	require.Len(t, issues, 1)
	require.Equal(t, gh.IssueOpen, issues[0].State)

	late := e.closeDriftIssueJobs()
	require.Len(t, late, 1, "the result that opened the issue queues its close")
	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, late[0].Payload))
	assert.Equal(t, gh.IssueClosed, e.issue(issues[0].Number).State)
	assert.Len(t, e.gh.Comments(repoName, issues[0].Number), 1)
}

func TestRemovedStackCloseRetriesWithoutRepeatingTheComment(t *testing.T) {
	e := newEnv(t, driftIssueConfig(), withQueue())
	gone := e.defaultGraphWithLegacy()
	num := e.openDriftIssue(gone)
	e.queue.take()

	e.pushWithoutLegacy()
	jobs := e.closeDriftIssueJobs()
	require.Len(t, jobs, 1)

	e.gh.ApplyThenFailNext("POST /repos/{owner}/{repo}/issues/{issue_number}/comments", http.StatusBadGateway, 1)
	require.Error(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, jobs[0].Payload), "a transient failure is retried by the queue")
	assert.Equal(t, gh.IssueOpen, e.issue(num).State)

	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, jobs[0].Payload))
	assert.Equal(t, gh.IssueClosed, e.issue(num).State)
	assert.Len(t, e.gh.Comments(repoName, num), 1, "the retry finds the comment the failed attempt posted")
}

func TestRemovedStackCloseGivesUpOnAGitHubRefusal(t *testing.T) {
	e := newEnv(t, driftIssueConfig(), withQueue())
	gone := e.defaultGraphWithLegacy()
	num := e.openDriftIssue(gone)
	e.queue.take()

	e.pushWithoutLegacy()
	jobs := e.closeDriftIssueJobs()
	require.Len(t, jobs, 1)

	e.gh.FailNext("GET /repos/{owner}/{repo}/issues/{issue_number}", http.StatusForbidden, 1)
	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, jobs[0].Payload), "a refusal is logged, not retried")
	assert.Equal(t, gh.IssueOpen, e.issue(num).State)
}

func TestRemovedStackCloseLeavesAnIssueNoLongerADriftIssue(t *testing.T) {
	e := newEnv(t, driftIssueConfig(), withQueue())
	gone := e.defaultGraphWithLegacy()
	num := e.openDriftIssue(gone)
	e.queue.take()

	c, err := e.app.Client(e.ctx, instID)
	require.NoError(t, err)
	_, err = c.UpdateIssue(e.ctx, repoName, num, gh.IssueParams{Title: "Retire the legacy DNS zone", Labels: []string{"cleanup"}})
	require.NoError(t, err)

	e.pushWithoutLegacy()
	jobs := e.closeDriftIssueJobs()
	require.Len(t, jobs, 1)
	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, jobs[0].Payload))
	assert.Equal(t, gh.IssueOpen, e.issue(num).State, "an issue a person repurposed is not closed")
	assert.Empty(t, e.gh.Comments(repoName, num))
}

func TestRemovedStackCloseClosesALeftoverDuplicate(t *testing.T) {
	e := newEnv(t, driftIssueConfig(), withQueue())
	gone := e.defaultGraphWithLegacy()
	num := e.openDriftIssue(gone)
	e.gh.EditIssue(repoName, num, func(is *gh.Issue) { is.Title = "Retire the legacy DNS zone" })
	dup := e.gh.AddIssue(repoName, "stackorder-test[bot]", gh.IssueParams{
		Title: report.DriftIssueTitle(legacy), Labels: []string{"stackorder-drift"},
	})
	other := e.gh.AddIssue(repoName, "alice", gh.IssueParams{
		Title: report.DriftIssueTitle(eks), Labels: []string{"stackorder-drift"},
	})
	e.reportDrift(e.startDriftCheck(gone), legacy, true)
	d, err := e.st.LatestDrift(e.ctx, gone.ID)
	require.NoError(t, err)
	require.Equal(t, num, d.IssueNumber)
	e.queue.take()

	e.pushWithoutLegacy()
	jobs := e.closeDriftIssueJobs()
	require.Len(t, jobs, 1)
	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, jobs[0].Payload))
	assert.Equal(t, gh.IssueOpen, e.issue(num).State, "the repurposed issue the server followed is left alone")
	assert.Empty(t, e.gh.Comments(repoName, num))
	assert.Equal(t, gh.IssueClosed, e.issue(dup.Number).State, "a duplicate with the drift title is closed")
	assert.Len(t, e.gh.Comments(repoName, dup.Number), 1)
	assert.Equal(t, gh.IssueOpen, e.issue(other.Number).State, "another stack's issue is left alone")
}

func (e *env) removeLegacyWithDuplicate(clean bool) (num, dup int, job queuedJob) {
	e.t.Helper()
	gone := e.defaultGraphWithLegacy()
	num = e.openDriftIssue(gone)
	if clean {
		e.reportDrift(e.startDriftCheck(gone), legacy, false)
		require.Equal(e.t, gh.IssueClosed, e.issue(num).State)
	}
	dup = e.gh.AddIssue(repoName, "stackorder-test[bot]", gh.IssueParams{
		Title: report.DriftIssueTitle(legacy), Labels: []string{"stackorder-drift"},
	}).Number
	e.queue.take()
	e.pushWithoutLegacy()
	jobs := e.closeDriftIssueJobs()
	require.Len(e.t, jobs, 1)
	return num, dup, jobs[0]
}

func TestRemovedStackCloseRetriesWhenAnyIssueFailsTransiently(t *testing.T) {
	e := newEnv(t, driftIssueConfig(), withQueue())
	num, dup, job := e.removeLegacyWithDuplicate(false)

	e.gh.FailNext("GET /repos/{owner}/{repo}/issues/{issue_number}", http.StatusForbidden, 1)
	e.gh.FailNext("POST /repos/{owner}/{repo}/issues/{issue_number}/comments", http.StatusBadGateway, 1)
	require.Error(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, job.Payload), "a refusal on one issue does not hide a transient failure on another")
	assert.Equal(t, gh.IssueOpen, e.issue(dup).State)

	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, job.Payload))
	assert.Equal(t, gh.IssueClosed, e.issue(num).State)
	assert.Equal(t, gh.IssueClosed, e.issue(dup).State)
}

func TestRemovedStackCloseClosesItsIssueWhenTheListFails(t *testing.T) {
	e := newEnv(t, driftIssueConfig(), withQueue())
	num, dup, job := e.removeLegacyWithDuplicate(false)

	e.gh.FailNext("GET /repos/{owner}/{repo}/issues", http.StatusForbidden, 1)
	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, job.Payload))
	assert.Equal(t, gh.IssueClosed, e.issue(num).State, "the recorded issue does not wait for the duplicate scan")
	assert.Equal(t, gh.IssueOpen, e.issue(dup).State)
}

func TestRemovedStackCloseClosesADuplicateAfterACleanCheck(t *testing.T) {
	e := newEnv(t, driftIssueConfig(), withQueue())
	num, dup, job := e.removeLegacyWithDuplicate(true)

	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, job.Payload))
	assert.Equal(t, gh.IssueClosed, e.issue(dup).State, "a duplicate a clean check failed to close is closed on removal")
	assert.Len(t, e.gh.Comments(repoName, dup), 1)
	assert.Len(t, e.gh.Comments(repoName, num), 1, "the issue the clean check closed gets no removal comment")
}

func TestRemovedStackCloseStopsOnceTheStackIsRestored(t *testing.T) {
	e := newEnv(t, driftIssueConfig(), withQueue())
	num, dup, job := e.removeLegacyWithDuplicate(false)

	e.gh.BeforeNext("GET /repos/{owner}/{repo}/issues", e.restoreLegacy)
	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, job.Payload))
	assert.Equal(t, gh.IssueClosed, e.issue(num).State)
	assert.Equal(t, gh.IssueOpen, e.issue(dup).State, "an issue is not closed once the stack is back on the default branch")
	assert.Empty(t, e.gh.Comments(repoName, dup))
}

func TestRemovedStackCloseLeavesADuplicateRepurposedAfterTheList(t *testing.T) {
	e := newEnv(t, driftIssueConfig(), withQueue())
	_, dup, job := e.removeLegacyWithDuplicate(true)

	e.gh.BeforeNext("GET /repos/{owner}/{repo}/issues/{issue_number}", func() {
		e.gh.EditIssue(repoName, dup, func(is *gh.Issue) { is.Title = "Retire the legacy DNS zone" })
	})
	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobCloseDriftIssue, job.Payload))
	assert.Equal(t, gh.IssueOpen, e.issue(dup).State, "each issue is read again before it is closed")
	assert.Empty(t, e.gh.Comments(repoName, dup))
}
