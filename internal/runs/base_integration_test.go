//go:build integration

package runs_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
)

const (
	compareRoute  = "GET /repos/{owner}/{repo}/compare/{basehead}"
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

func TestDefaultBranchPushThatCouldNotFlagPlansFailsForARetry(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	nat := gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"}
	e.gh.SetContents(repoName, movedSHA, "stackorder.yaml", []byte(defaultConfig))
	e.gh.SetComparison(repoName, mainSHA, movedSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{nat}})
	e.gh.SetComparison(repoName, headSHA, movedSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{nat}})
	push := e.gh.PushEvent(repoName, "refs/heads/main", movedSHA)

	e.gh.FailNext("GET /repos/{owner}/{repo}/pulls", http.StatusForbidden, 1)
	require.Error(t, e.svc.HandlePush(e.ctx, push))
	require.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)

	require.NoError(t, e.svc.HandlePush(e.ctx, push))
	assert.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion)
}

func TestDefaultBranchPushThatCouldNotCompareAPlanFailsForARetry(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	nat := gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"}
	e.gh.SetContents(repoName, movedSHA, "stackorder.yaml", []byte(defaultConfig))
	e.gh.SetComparison(repoName, mainSHA, movedSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{nat}})
	e.gh.SetComparison(repoName, headSHA, movedSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{nat}})
	push := e.gh.PushEvent(repoName, "refs/heads/main", movedSHA)

	e.gh.BeforeNext("GET /repos/{owner}/{repo}/pulls", func() { e.gh.FailNext(compareRoute, http.StatusForbidden, 1) })
	require.Error(t, e.svc.HandlePush(e.ctx, push))
	require.Equal(t, "Out of date: could not compare with main", e.planCheckOf(headSHA).Output.Title)

	require.NoError(t, e.svc.HandlePush(e.ctx, push))
	c := e.planCheckOf(headSHA)
	assert.Equal(t, gh.ConclusionFailure, c.Conclusion)
	assert.Equal(t, "Out of date: main changed 1 planned stack", c.Output.Title)
}

func TestAPlanThatCouldNotBeComparedStaysOutOfDate(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.pushMovedDefault(defaultConfig, gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})
	require.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion)

	e.gh.FailNext(compareRoute, http.StatusForbidden, 50)
	job, runID, resp := e.startPlan(7, headSHA)
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, 1))
		require.NoError(t, err)
	}
	c := e.planCheckOf(headSHA)
	assert.Equal(t, gh.ConclusionFailure, c.Conclusion, "a failed comparison must not clear the out-of-date check")
	assert.Equal(t, "Out of date: could not compare with main", c.Output.Title)
	assert.Contains(t, e.sticky(7), "**Not compared with `main`.**")
}

func TestDefaultBranchPushMarksAPlanWithAnUnconfirmedStackOutOfDate(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlan(7, headSHA)
	for _, a := range resp.Affected {
		res := planResult(a.Key, headSHA, 1)
		res.Unconfirmed = a.Key == staging
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, res)
		require.NoError(t, err)
	}
	require.Equal(t, gh.ConclusionNeutral, e.planCheckOf(headSHA).Conclusion)

	e.pushMovedDefault(defaultConfig, gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})
	c := e.planCheckOf(headSHA)
	assert.Equal(t, gh.ConclusionFailure, c.Conclusion)
	assert.Equal(t, "Out of date: main changed 1 planned stack", c.Output.Title)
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

func TestDefaultBranchPushesThatAddUpPastTheComparisonLimitMarkThePlanOutOfDate(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	many := make([]gh.ComparisonFile, gh.MaxComparisonFiles)
	for i := range many {
		many[i] = gh.ComparisonFile{Filename: fmt.Sprintf("docs/page%d.md", i), Status: "added", SHA: "p"}
	}
	e.gh.SetContents(repoName, movedSHA, "stackorder.yaml", []byte(defaultConfig))
	e.gh.SetComparison(repoName, mainSHA, movedSHA, gh.Comparison{AheadBy: 1, Files: many[:1]})
	e.gh.SetComparison(repoName, headSHA, movedSHA, gh.Comparison{AheadBy: 30, Files: many})
	require.NoError(t, e.svc.HandlePush(e.ctx, e.gh.PushEvent(repoName, "refs/heads/main", movedSHA)))

	c := e.planCheckOf(headSHA)
	assert.Equal(t, gh.ConclusionFailure, c.Conclusion, "the gate refuses every stack once the comparison stops at GitHub's limit")
	assert.Equal(t, "Out of date: main may have changed the planned stacks", c.Output.Title)
}

func TestDefaultBranchPushWithoutRequireCurrentBaseKeepsThePlanCurrent(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.pushMovedDefault(defaultConfig+"apply:\n  require_current_base: false\n",
		gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})
	assert.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)
	assert.NotContains(t, e.sticky(7), "Out of date")
}

func TestTurningRequireCurrentBaseOffClearsAnOutOfDatePlan(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.pushMovedDefault(defaultConfig, gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})
	require.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion)

	const offSHA = "7777777777777777777777777777777777777777"
	e.gh.SetContents(repoName, offSHA, "stackorder.yaml", []byte(defaultConfig+"apply:\n  require_current_base: false\n"))
	push := e.gh.PushEvent(repoName, "refs/heads/main", offSHA, "stackorder.yaml")
	e.gh.FailNext("GET /repos/{owner}/{repo}/pulls", http.StatusForbidden, 1)
	require.Error(t, e.svc.HandlePush(e.ctx, push))
	require.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion)

	require.NoError(t, e.svc.HandlePush(e.ctx, push), "the retry finds the policy already off and still refreshes the plan")
	assert.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)
	assert.NotContains(t, e.sticky(7), "Out of date")
}

func TestAPushThatTurnsRequireCurrentBaseOffClearsAnOutOfDatePlan(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.pushMovedDefault(defaultConfig, gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})
	require.Equal(t, gh.ConclusionFailure, e.planCheckOf(headSHA).Conclusion)

	const offSHA = "7777777777777777777777777777777777777777"
	e.gh.SetContents(repoName, offSHA, "stackorder.yaml", []byte(defaultConfig+"apply:\n  require_current_base: false\n"))
	require.NoError(t, e.svc.HandlePush(e.ctx, e.gh.PushEvent(repoName, "refs/heads/main", offSHA)))
	assert.Equal(t, gh.ConclusionSuccess, e.planCheckOf(headSHA).Conclusion)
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

func TestAPlanOfAnOlderHeadIsNotOutOfDate(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.BeforeNext("GET /repos/{owner}/{repo}/pulls/{pull_number}", func() { e.openPull(7, newHeadSHA) })
	e.pushMovedDefault(defaultConfig, gh.ComparisonFile{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"})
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
