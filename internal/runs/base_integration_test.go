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

	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/runs"
)

const (
	movedSHA      = "6666666666666666666666666666666666666666"
	defaultConfig = "version: 1\nenvironments:\n  stacks/prod/: production\n  stacks/staging/: staging\n"
)

func (e *env) pushMovedDefault(config string, files ...gh.ComparisonFile) {
	e.t.Helper()
	e.gh.SetContents(repoName, movedSHA, "stackorder.yaml", []byte(config))
	e.gh.SetComparison(repoName, mainSHA, movedSHA, gh.Comparison{AheadBy: 1, Files: files})
	e.gh.SetComparison(repoName, headSHA, movedSHA, gh.Comparison{AheadBy: 1, Files: files})
	require.NoError(e.t, e.svc.HandlePush(e.ctx, e.gh.PushEvent(repoName, "refs/heads/main", movedSHA)))
}

func (e *env) planCheckOf(sha string) gh.CheckRun {
	e.t.Helper()
	var found *gh.CheckRun
	for _, c := range e.checksNamed(report.CheckPlan) {
		if c.HeadSHA == sha {
			found = &c.CheckRun
		}
	}
	require.NotNil(e.t, found, "plan check of %s", sha)
	return *found
}

func TestDefaultBranchPushMarksAPlanOfItsStacksOutOfDate(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	require.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)

	e.pushMovedDefault(defaultConfig, gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})
	c := e.planCheckOf(headSHA)
	assert.Equal(t, gh.ConclusionFailure, c.Conclusion)
	assert.Equal(t, "Out of date: main changed 1 planned stack", c.Output.Title)
	assert.Contains(t, c.Output.Summary, "**Out of date with `main`.** The default branch has 1 commit, up to [`6666666`]")
	assert.Contains(t, e.sticky(7), "that this plan's head commit does not contain, changing `stacks/prod/vpc`.")

	job, runID, resp := e.startPlan(7, headSHA)
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, 1))
		require.NoError(t, err)
	}
	assert.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion, "planning the same head again keeps it out of date")

	e.planned(7, newHeadSHA)
	assert.Equal(t, gh.ConclusionSuccess, e.planCheckOf(newHeadSHA).Conclusion, "a head that contains the commits is current")
	assert.NotContains(t, e.sticky(7), "Out of date")
}

func TestDefaultBranchPushOnOtherPathsKeepsThePlanCurrent(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.pushMovedDefault(defaultConfig,
		gh.ComparisonFile{Filename: "stacks/dev/other/main.tf", Status: "modified", SHA: "o1"},
		gh.ComparisonFile{Filename: "docs/index.md", Status: "modified", SHA: "d1"})
	assert.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)
	assert.NotContains(t, e.sticky(7), "Out of date")
}

func TestDefaultBranchPushWithoutRequireCurrentBaseKeepsThePlanCurrent(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.pushMovedDefault(defaultConfig+"apply:\n  require_current_base: false\n",
		gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})
	assert.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)
	assert.NotContains(t, e.sticky(7), "Out of date")
}

func TestAPlanFinishedAfterItsPullRequestMergedIsNotOutOfDate(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedGraphWith(7, testGraph(headSHA), func(planJob, string) {
		e.gh.SetPull(repoName, gh.PullRequest{Number: 7, State: gh.IssueClosed, Merged: true, MergeCommitSHA: movedSHA, HeadSHA: headSHA, BaseSHA: baseSHA, User: gh.User{Login: author}})
		e.pushMovedDefault(defaultConfig, gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})
	})
	assert.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)
	assert.NotContains(t, e.sticky(7), "Out of date")
}

func TestAPlanTheServerCouldNotCompareWithTheDefaultBranchFails(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.gh.FailNext("GET /repos/{owner}/{repo}/compare/{basehead}", http.StatusBadGateway, 100)
	e.planned(7, headSHA)
	c := e.planCheckOf(headSHA)
	assert.Equal(t, gh.ConclusionFailure, c.Conclusion)
	assert.Equal(t, "Not compared with main", c.Output.Title)
	assert.Contains(t, e.sticky(7), "**Not compared with `main`.** Stackorder could not compare this plan's head commit with the default branch")
}

const laterSHA = "7777777777777777777777777777777777777777"

func (e *env) pushDefaultFrom(before, after, config string, pushed, behind []gh.ComparisonFile) {
	e.t.Helper()
	e.gh.SetContents(repoName, after, "stackorder.yaml", []byte(config))
	e.gh.SetComparison(repoName, before, after, gh.Comparison{AheadBy: 1, Files: pushed})
	e.gh.SetComparison(repoName, headSHA, after, gh.Comparison{AheadBy: 2, Files: behind})
	require.NoError(e.t, e.svc.HandlePush(e.ctx, e.gh.PushEvent(repoName, "refs/heads/main", after)))
}

func TestTurningRequireCurrentBaseOffClearsAnOutOfDatePlan(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	nat := gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"}
	e.pushMovedDefault(defaultConfig, nat)
	require.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion)

	off := gh.ComparisonFile{Filename: "stackorder.yaml", Status: "modified", SHA: "c2"}
	e.pushDefaultFrom(movedSHA, laterSHA, defaultConfig+"apply:\n  require_current_base: false\n", []gh.ComparisonFile{off}, []gh.ComparisonFile{nat, off})
	assert.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)
	assert.NotContains(t, e.sticky(7), "Out of date")
}

func TestTurningRequireCurrentBaseOnFlagsAPlanTheDefaultBranchMovedPast(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.RequireCurrentBase = ptr(false)
	e := newEnv(t, cfg)
	e.planned(7, headSHA)
	nat := gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"}
	e.pushMovedDefault(defaultConfig+"apply:\n  require_current_base: false\n", nat)
	require.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)

	on := gh.ComparisonFile{Filename: "stackorder.yaml", Status: "modified", SHA: "c2"}
	e.pushDefaultFrom(movedSHA, laterSHA, defaultConfig, []gh.ComparisonFile{on}, []gh.ComparisonFile{nat, on})
	c := e.planCheckOf(headSHA)
	assert.Equal(t, gh.ConclusionFailure, c.Conclusion)
	assert.Equal(t, "Out of date: main changed 1 planned stack", c.Output.Title)
}

func TestAPushThatTakesTheDefaultBranchPastGitHubsFileListMarksAPlanOutOfDate(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	docs := gh.ComparisonFile{Filename: "docs/index.md", Status: "modified", SHA: "d1"}
	e.pushMovedDefault(defaultConfig, docs)
	require.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)

	many := make([]gh.ComparisonFile, gh.MaxComparisonFiles)
	for i := range many {
		many[i] = gh.ComparisonFile{Filename: fmt.Sprintf("docs/page-%d.md", i), Status: "modified", SHA: "d1"}
	}
	e.pushDefaultFrom(movedSHA, laterSHA, defaultConfig, []gh.ComparisonFile{docs}, many)
	c := e.planCheckOf(headSHA)
	assert.Equal(t, gh.ConclusionFailure, c.Conclusion)
	assert.Equal(t, "Out of date: main may have changed the planned stacks", c.Output.Title)
}

func TestAPushThatLeavesNoChangeToItsStacksClearsAnOutOfDatePlan(t *testing.T) {
	many := make([]gh.ComparisonFile, gh.MaxComparisonFiles)
	for i := range many {
		many[i] = gh.ComparisonFile{Filename: fmt.Sprintf("docs/page-%d.md", i), Status: "modified", SHA: "d1"}
	}
	docs := gh.ComparisonFile{Filename: "docs/index.md", Status: "modified", SHA: "d2"}
	for _, tc := range []struct {
		name           string
		moved          []gh.ComparisonFile
		pushed, behind []gh.ComparisonFile
	}{
		{name: "back below GitHub's file list", moved: many, pushed: []gh.ComparisonFile{docs}, behind: []gh.ComparisonFile{docs}},
		{name: "reset past the change", moved: []gh.ComparisonFile{{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, baseConfig())
			e.planned(7, headSHA)
			e.pushMovedDefault(defaultConfig, tc.moved...)
			require.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion)

			e.pushDefaultFrom(movedSHA, laterSHA, defaultConfig, tc.pushed, tc.behind)
			assert.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)
			assert.NotContains(t, e.sticky(7), "Out of date")
		})
	}
}

func TestAPushOnOtherPathsMarksAPlanAnEarlierPushLeftCurrentOutOfDate(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	nat := gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"}
	e.gh.SetRef(repoName, "heads/main", movedSHA)
	require.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion, "the push that changed the stack was not processed")

	docs := gh.ComparisonFile{Filename: "docs/index.md", Status: "modified", SHA: "d1"}
	e.pushDefaultFrom(movedSHA, laterSHA, defaultConfig, []gh.ComparisonFile{docs}, []gh.ComparisonFile{nat, docs})
	c := e.planCheckOf(headSHA)
	assert.Equal(t, gh.ConclusionFailure, c.Conclusion)
	assert.Equal(t, "Out of date: main changed 1 planned stack", c.Output.Title)
}

func TestAPushTheServerCouldNotCompareComparesEveryOpenPlan(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	nat := gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"}
	e.gh.SetComparison(repoName, headSHA, movedSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{nat}})
	e.gh.SetContents(repoName, movedSHA, "stackorder.yaml", []byte(defaultConfig))
	e.gh.FailNext("GET /repos/"+repoName+"/compare/"+mainSHA+"..."+movedSHA, http.StatusUnprocessableEntity, 1)
	require.NoError(t, e.svc.HandlePush(e.ctx, e.gh.PushEvent(repoName, "refs/heads/main", movedSHA)))
	assert.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion)
}

func TestAPushWhoseOpenPullRequestsTheServerCouldNotListIsRetried(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	nat := gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"}
	e.gh.SetContents(repoName, movedSHA, "stackorder.yaml", []byte(defaultConfig))
	e.gh.SetComparison(repoName, mainSHA, movedSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{nat}})
	e.gh.SetComparison(repoName, headSHA, movedSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{nat}})
	push := e.gh.PushEvent(repoName, "refs/heads/main", movedSHA)
	e.gh.FailNext("GET /repos/{owner}/{repo}/pulls", http.StatusUnprocessableEntity, 1)
	require.Error(t, e.svc.HandlePush(e.ctx, push))
	require.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)

	require.NoError(t, e.svc.HandlePush(e.ctx, push))
	assert.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion)
}

func TestARedeliveredPushThatToggledRequireCurrentBaseReevaluatesThePlans(t *testing.T) {
	nat := gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"}
	cfgFile := gh.ComparisonFile{Filename: "stackorder.yaml", Status: "modified", SHA: "c2"}
	off := defaultConfig + "apply:\n  require_current_base: false\n"
	for _, tc := range []struct {
		name          string
		before, after string
		initial, want string
	}{
		{name: "off", before: defaultConfig, after: off, initial: gh.ConclusionFailure, want: gh.ConclusionSuccess},
		{name: "on", before: off, after: defaultConfig, initial: gh.ConclusionSuccess, want: gh.ConclusionFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseConfig()
			if tc.before == off {
				cfg.Apply.RequireCurrentBase = ptr(false)
			}
			e := newEnv(t, cfg)
			e.planned(7, headSHA)
			e.pushMovedDefault(tc.before, nat)
			require.Equal(t, tc.initial, e.planCheckOf(headSHA).Conclusion)

			e.gh.SetContents(repoName, laterSHA, "stackorder.yaml", []byte(tc.after))
			e.gh.SetComparison(repoName, movedSHA, laterSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{cfgFile}})
			e.gh.SetComparison(repoName, headSHA, laterSHA, gh.Comparison{AheadBy: 2, Files: []gh.ComparisonFile{nat, cfgFile}})
			push := e.gh.PushEvent(repoName, "refs/heads/main", laterSHA)
			e.gh.FailNext("GET /repos/{owner}/{repo}/pulls", http.StatusUnprocessableEntity, 1)
			require.Error(t, e.svc.HandlePush(e.ctx, push))
			require.Equal(t, tc.initial, e.planCheckOf(headSHA).Conclusion)

			require.NoError(t, e.svc.HandlePush(e.ctx, push))
			assert.Equal(t, tc.want, e.planCheckOf(headSHA).Conclusion, "the redelivery re-renders the plans the first delivery could not")
		})
	}
}

func TestApplyingAnotherStackKeepsTheOutOfDateNotice(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.pushMovedDefault(defaultConfig, gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})
	require.Contains(t, e.sticky(7), "**Out of date with `main`.**")

	e.comment(7, applier, "stackorder apply "+staging)
	require.NotEmpty(t, e.gh.Dispatches(), "the default branch did not change the staging stack")
	sticky := e.sticky(7)
	assert.Contains(t, sticky, "applying, requested by octocat")
	assert.Contains(t, sticky, "**Out of date with `main`.** The default branch has 1 commit, up to [`6666666`]")
	assert.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion)
}

func TestTheStickyOfAMergedPullRequestIsNotOutOfDate(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply "+staging)
	require.Len(t, e.gh.Dispatches(), 1)
	e.gh.SetPull(repoName, gh.PullRequest{Number: 7, State: gh.IssueClosed, Merged: true, MergeCommitSHA: movedSHA, HeadSHA: headSHA, BaseSHA: baseSHA, User: gh.User{Login: author}})
	e.pushMovedDefault(defaultConfig, gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})

	e.reportAll(e.gh.Dispatches()[0], nil)
	require.Contains(t, e.sticky(7), "applied")
	assert.NotContains(t, e.sticky(7), "Out of date")
}

func TestReopeningAPullRequestComparesItsPlanAgain(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	pull := gh.PullRequest{Number: 7, State: gh.IssueClosed, HeadSHA: headSHA, HeadRef: "feature", BaseSHA: baseSHA, User: gh.User{Login: author}}
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, e.gh.PullRequestEvent("closed", repoName, pull)))
	e.pushMovedDefault(defaultConfig, gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})
	require.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion, "a closed pull request is not listed")

	pull.State = gh.IssueOpen
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, e.gh.PullRequestEvent("reopened", repoName, pull)))
	c := e.planCheckOf(headSHA)
	assert.Equal(t, gh.ConclusionFailure, c.Conclusion)
	assert.Equal(t, "Out of date: main changed 1 planned stack", c.Output.Title)
	assert.Contains(t, e.sticky(7), "**Out of date with `main`.**")
}

func TestReopeningAPullRequestWhosePlanCheckCouldNotBeUpdatedIsRetried(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	pull := gh.PullRequest{Number: 7, State: gh.IssueClosed, HeadSHA: headSHA, HeadRef: "feature", BaseSHA: baseSHA, User: gh.User{Login: author}}
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, e.gh.PullRequestEvent("closed", repoName, pull)))
	e.pushMovedDefault(defaultConfig, gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})

	pull.State = gh.IssueOpen
	reopened := e.gh.PullRequestEvent("reopened", repoName, pull)
	e.gh.FailNext("PATCH /repos/{owner}/{repo}/check-runs/{check_run_id}", http.StatusUnprocessableEntity, 1)
	require.Error(t, e.svc.HandlePullRequest(e.ctx, reopened))
	require.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)

	require.NoError(t, e.svc.HandlePullRequest(e.ctx, reopened))
	assert.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion)
}

func TestReopeningAPullRequestWithoutRequireCurrentBaseClearsAnOutOfDatePlan(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	nat := gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"}
	e.pushMovedDefault(defaultConfig, nat)
	require.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion)
	pull := gh.PullRequest{Number: 7, State: gh.IssueClosed, HeadSHA: headSHA, HeadRef: "feature", BaseSHA: baseSHA, User: gh.User{Login: author}}
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, e.gh.PullRequestEvent("closed", repoName, pull)))

	off := gh.ComparisonFile{Filename: "stackorder.yaml", Status: "modified", SHA: "c2"}
	e.pushDefaultFrom(movedSHA, laterSHA, defaultConfig+"apply:\n  require_current_base: false\n", []gh.ComparisonFile{off}, []gh.ComparisonFile{nat, off})
	require.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion, "a closed pull request is not listed")

	pull.State = gh.IssueOpen
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, e.gh.PullRequestEvent("reopened", repoName, pull)))
	assert.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)
	assert.NotContains(t, e.sticky(7), "Out of date")
}

func TestRetargetingAPullRequestToTheDefaultBranchComparesItsPlanAgain(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	pull := gh.PullRequest{Number: 7, State: gh.IssueOpen, HeadSHA: headSHA, HeadRef: "feature", BaseRef: "release", BaseSHA: baseSHA, User: gh.User{Login: author}}
	away := e.gh.PullRequestEvent("edited", repoName, pull)
	away.Changes = &gh.PullChanges{Base: &gh.BaseChange{}}
	away.Changes.Base.Ref.From = "main"
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, away))
	e.pushMovedDefault(defaultConfig, gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})
	require.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion, "a pull request against another base is not listed")

	pull.BaseRef = "main"
	titled := e.gh.PullRequestEvent("edited", repoName, pull)
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, titled))
	require.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion, "an edit that keeps the base compares nothing")

	back := e.gh.PullRequestEvent("edited", repoName, pull)
	back.Changes = &gh.PullChanges{Base: &gh.BaseChange{}}
	back.Changes.Base.Ref.From = "release"
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, back))
	c := e.planCheckOf(headSHA)
	assert.Equal(t, gh.ConclusionFailure, c.Conclusion)
	assert.Equal(t, "Out of date: main changed 1 planned stack", c.Output.Title)
	assert.Contains(t, e.sticky(7), "**Out of date with `main`.**")
}

func TestADefaultBranchPushRefreshesEachOpenPlanInItsOwnJob(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	e.planned(7, headSHA)
	e.planned(8, newHeadSHA)
	e.queue.take()
	nat := gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"}
	e.gh.SetContents(repoName, movedSHA, "stackorder.yaml", []byte(defaultConfig))
	e.gh.SetComparison(repoName, mainSHA, movedSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{nat}})
	e.gh.SetComparison(repoName, headSHA, movedSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{nat}})
	e.gh.SetComparison(repoName, newHeadSHA, movedSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{nat}})
	ctx := runs.WithReceivedAt(e.ctx, time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	push := e.gh.PushEvent(repoName, "refs/heads/main", movedSHA)
	require.NoError(t, e.svc.HandlePush(ctx, push))

	jobs := map[int]queuedJob{}
	for _, j := range e.queue.take() {
		require.Equal(t, runs.JobRefreshPlan, j.Kind)
		var p runs.RefreshPlanJob
		require.NoError(t, json.Unmarshal(j.Payload, &p))
		assert.Equal(t, repoID, p.RepoID)
		assert.False(t, p.Verify, "the push changes the planned stacks")
		jobs[p.PR] = j
	}
	require.Len(t, jobs, 2, "one job for each open plan")
	assert.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion, "the push itself renders nothing")

	require.NoError(t, e.svc.HandlePush(ctx, push))
	assert.Empty(t, e.queue.take(), "a retry of the same delivery queues no plan twice")

	e.gh.FailNext("PATCH /repos/{owner}/{repo}/check-runs/{check_run_id}", http.StatusUnprocessableEntity, 1)
	require.Error(t, e.svc.HandleJob(e.ctx, jobs[7].Kind, jobs[7].Payload))
	require.NoError(t, e.svc.HandleJob(e.ctx, jobs[8].Kind, jobs[8].Payload))
	assert.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)
	assert.Equal(t, gh.ConclusionFailure, e.planCheckOf(newHeadSHA).Conclusion, "a failed plan does not hold back the others")

	require.NoError(t, e.svc.HandleJob(e.ctx, jobs[7].Kind, jobs[7].Payload))
	assert.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion, "the failed job is retried on its own")
}

func TestARefreshJobOfAPlanThatIsNoLongerCompletedDoesNothing(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	payload, err := json.Marshal(runs.RefreshPlanJob{RepoID: repoID, PR: 7, Head: headSHA})
	require.NoError(t, err)
	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobRefreshPlan, payload))
	assert.Empty(t, e.checksNamed(report.CheckPlan))
}

func TestTurningRequireCurrentBaseOffClearsTheOutOfDateNotice(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.pushMovedDefault(defaultConfig, gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})
	require.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion)

	const offSHA = "7777777777777777777777777777777777777777"
	e.gh.SetContents(repoName, offSHA, "stackorder.yaml", []byte(defaultConfig+"apply:\n  require_current_base: false\n"))
	e.gh.SetComparison(repoName, movedSHA, offSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{{Filename: "stackorder.yaml", Status: "modified", SHA: "c2"}}})
	require.NoError(t, e.svc.HandlePush(e.ctx, e.gh.PushEvent(repoName, "refs/heads/main", offSHA)))
	assert.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)
	assert.NotContains(t, e.sticky(7), "Out of date")
}

func TestAPlanThatCannotBeComparedWithTheDefaultBranchStaysFailing(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.pushMovedDefault(defaultConfig, gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})
	require.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion)

	e.gh.FailNext("GET /repos/{owner}/{repo}/compare/{basehead}", http.StatusInternalServerError, 1000)
	job, runID, resp := e.startPlan(7, headSHA)
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, 1))
		require.NoError(t, err)
	}
	c := e.planCheckOf(headSHA)
	assert.Equal(t, gh.ConclusionFailure, c.Conclusion)
	assert.Equal(t, "Not compared with main", c.Output.Title)
	assert.Contains(t, e.sticky(7), "**Not compared with `main`.** Stackorder could not compare this plan's head commit with the default branch")
}

func TestDefaultBranchPushThatCannotBeComparedChecksEveryOpenPlan(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	require.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)

	e.gh.FailNext("GET /repos/"+repoName+"/compare/"+mainSHA+"..."+movedSHA, http.StatusInternalServerError, 1000)
	e.pushMovedDefault(defaultConfig, gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})
	c := e.planCheckOf(headSHA)
	assert.Equal(t, gh.ConclusionFailure, c.Conclusion)
	assert.Equal(t, "Out of date: main changed 1 planned stack", c.Output.Title)
}
