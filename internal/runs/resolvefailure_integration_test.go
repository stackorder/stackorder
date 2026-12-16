//go:build integration

package runs_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/report"
)

func TestResolveFailureFailsThePendingPlanRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)

	run, err := e.svc.ReportResolveFailure(e.ctx, job.p, created.RunID, v1.ResolveFailureRequest{
		Error: "  loading stackorder.yaml: unknown key \"tol\"\x00\n",
	})
	require.NoError(t, err)
	assert.Equal(t, v1.RunFailed, run.Status)
	const reason = "loading stackorder.yaml: unknown key \"tol\"�"

	stored := e.run(created.RunID)
	assert.Equal(t, v1.RunFailed, stored.Status)
	assert.Equal(t, []string{"the resolve job failed: " + reason}, stored.Warnings)
	resolve := e.check(report.CheckResolve)
	assert.Equal(t, gh.ConclusionFailure, resolve.Conclusion)
	assert.Equal(t, "Resolve failed", resolve.Output.Title)
	assert.Contains(t, resolve.Output.Summary, reason)
	assert.Equal(t, headSHA, resolve.HeadSHA)
	rollup := e.check(report.CheckPlan)
	assert.Equal(t, gh.CheckRunCompleted, rollup.Status)
	assert.Equal(t, gh.ConclusionFailure, rollup.Conclusion)
	assert.Equal(t, "Run failed", rollup.Output.Title)
	assert.Contains(t, rollup.Output.Text, reason)
	assert.Contains(t, e.sticky(7), reason)
	assert.Empty(t, e.checksNamed(report.CheckApply), "an apply check would stay red after a re-run that resolves")

	_, err = e.svc.ReportResolveFailure(e.ctx, job.p, created.RunID, v1.ResolveFailureRequest{Error: "again"})
	require.ErrorIs(t, err, principal.ErrConflict, "a failed run takes no second failure")
	_, err = e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{Graph: testGraph(headSHA)})
	require.ErrorIs(t, err, principal.ErrConflict, "a failed run takes no graph")

	rerun := withAttempt(job, 2)
	again, err := e.svc.CreateRun(e.ctx, rerun.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	assert.False(t, again.Existing, "a re-run of the resolve job starts a new plan run")
	_, err = e.svc.UploadGraph(e.ctx, rerun.p, again.RunID, v1.GraphUploadRequest{Graph: testGraph(headSHA), ChangedPaths: []string{"modules/vpc/main.tf"}})
	require.NoError(t, err)
	assert.Equal(t, gh.ConclusionSuccess, e.check(report.CheckResolve).Conclusion)
	assert.Equal(t, gh.CheckRunInProgress, e.check(report.CheckPlan).Status, "the re-run replaces the failure")
}

func TestResolveFailureRefusals(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, planning, _ := e.startPlan(7, headSHA)

	_, err := e.svc.ReportResolveFailure(e.ctx, job.p, planning, v1.ResolveFailureRequest{Error: "late"})
	require.ErrorIs(t, err, principal.ErrConflict, "a run with its graph is not failed by a resolve failure")
	assert.Equal(t, v1.RunPlanning, e.run(planning).Status)

	e.openPull(8, newHeadSHA)
	other := e.planJob(8)
	created, err := e.svc.CreateRun(e.ctx, other.p, v1.CreateRunRequest{Repo: repoName, SHA: newHeadSHA, PRNumber: 8, Mode: v1.ModePlan})
	require.NoError(t, err)
	_, err = e.svc.ReportResolveFailure(e.ctx, job.p, created.RunID, v1.ResolveFailureRequest{Error: "not yours"})
	require.ErrorIs(t, err, principal.ErrForbidden, "a job of another pull request is refused")
	_, err = e.svc.ReportResolveFailure(e.ctx, principal.Principal{Kind: principal.APIKey, Login: "apikey:ci"}, created.RunID, v1.ResolveFailureRequest{Error: "key"})
	require.ErrorIs(t, err, principal.ErrForbidden, "only a runner token reports a resolve failure")
	assert.Equal(t, v1.RunPending, e.run(created.RunID).Status)

	_, err = e.svc.ReportResolveFailure(e.ctx, other.p, created.RunID, v1.ResolveFailureRequest{Error: strings.Repeat("é", 4000)})
	require.NoError(t, err)
	stored := e.run(created.RunID)
	require.Len(t, stored.Warnings, 1)
	assert.Equal(t, "the resolve job failed: "+strings.Repeat("é", 2048), stored.Warnings[0], "the reason is cut on a rune boundary")
}

func TestResolveFailureOfAnotherAttemptIsRefused(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	first := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, first.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	second := withAttempt(first, 2)
	again, err := e.svc.CreateRun(e.ctx, second.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	require.Equal(t, created.RunID, again.RunID, "the second attempt takes over the pending run")

	_, err = e.svc.ReportResolveFailure(e.ctx, first.p, created.RunID, v1.ResolveFailureRequest{Error: "stale"})
	require.ErrorIs(t, err, principal.ErrConflict, "an attempt the run no longer belongs to cannot fail it")
	stored := e.run(created.RunID)
	assert.Equal(t, v1.RunPending, stored.Status)
	assert.Empty(t, stored.Warnings)
	assert.Empty(t, e.checksNamed(report.CheckResolve))

	_, err = e.svc.UploadGraph(e.ctx, second.p, created.RunID, v1.GraphUploadRequest{Graph: testGraph(headSHA), ChangedPaths: []string{"modules/vpc/main.tf"}})
	require.NoError(t, err)
	assert.Equal(t, gh.ConclusionSuccess, e.check(report.CheckResolve).Conclusion)
}

func TestResolveFailureWithoutReason(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)

	_, err = e.svc.ReportResolveFailure(e.ctx, job.p, created.RunID, v1.ResolveFailureRequest{Error: " \n"})
	require.NoError(t, err)
	assert.Equal(t, []string{"the resolve job failed: the resolve job gave no reason"}, e.run(created.RunID).Warnings)
}

func TestInvalidUploadedConfigFailsTheRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)

	_, err = e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{
		Graph: testGraph(headSHA), ChangedPaths: []string{"modules/vpc/main.tf"}, Config: &v1.RepoConfig{Version: 99},
	})
	var invalid *principal.InvalidError
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, "config", invalid.Field)

	stored := e.run(created.RunID)
	assert.Equal(t, v1.RunFailed, stored.Status)
	assert.Equal(t, []string{"the resolve job failed: " + invalid.Error()}, stored.Warnings)
	resolve := e.check(report.CheckResolve)
	assert.Equal(t, gh.ConclusionFailure, resolve.Conclusion)
	assert.Contains(t, resolve.Output.Summary, invalid.Reason)
	rollup := e.check(report.CheckPlan)
	assert.Equal(t, gh.ConclusionFailure, rollup.Conclusion)
	assert.Equal(t, "Run failed", rollup.Output.Title)
	assert.Contains(t, rollup.Output.Text, invalid.Reason)
}

func TestInvalidUploadedConfigOfAnotherAttemptLeavesTheRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	first := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, first.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	second := withAttempt(first, 2)
	_, err = e.svc.CreateRun(e.ctx, second.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	invalid := v1.GraphUploadRequest{Graph: testGraph(headSHA), ChangedPaths: []string{"modules/vpc/main.tf"}, Config: &v1.RepoConfig{Version: 99}}

	_, err = e.svc.UploadGraph(e.ctx, first.p, created.RunID, invalid)
	require.ErrorIs(t, err, principal.ErrInvalid)
	stored := e.run(created.RunID)
	assert.Equal(t, v1.RunPending, stored.Status, "an attempt the run no longer belongs to cannot fail it")
	assert.Empty(t, stored.Warnings)
	assert.Empty(t, e.checksNamed(report.CheckResolve))

	_, err = e.svc.UploadGraph(e.ctx, second.p, created.RunID, v1.GraphUploadRequest{Graph: testGraph(headSHA), ChangedPaths: []string{"modules/vpc/main.tf"}})
	require.NoError(t, err)
	_, err = e.svc.UploadGraph(e.ctx, second.p, created.RunID, invalid)
	require.ErrorIs(t, err, principal.ErrInvalid)
	assert.Equal(t, v1.RunPlanning, e.run(created.RunID).Status, "a run with its graph is not failed by a late upload")
	assert.Equal(t, gh.ConclusionSuccess, e.check(report.CheckResolve).Conclusion)
}

func TestResolveFailureCheckIsRenderedAgainAfterGitHubFails(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)

	e.gh.FailNext("POST /repos/{owner}/{repo}/check-runs", http.StatusServiceUnavailable, 1000)
	_, err = e.svc.ReportResolveFailure(e.ctx, job.p, created.RunID, v1.ResolveFailureRequest{Error: "loading stackorder.yaml: unknown key \"tol\""})
	require.NoError(t, err)
	assert.Empty(t, e.checksNamed(report.CheckResolve))
	require.NotNil(t, e.storedRun(created.RunID).RenderDueAt)

	e.gh.ClearFailures()
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	resolve := e.check(report.CheckResolve)
	assert.Equal(t, gh.ConclusionFailure, resolve.Conclusion)
	assert.Equal(t, "Resolve failed", resolve.Output.Title)
	assert.Contains(t, resolve.Output.Summary, `loading stackorder.yaml: unknown key "tol"`)
	assert.Equal(t, gh.ConclusionFailure, e.check(report.CheckPlan).Conclusion)
	assert.Nil(t, e.storedRun(created.RunID).RenderDueAt)
}

func TestResolveFailureRetryLeavesANewerResolution(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)

	e.gh.FailNext("POST /repos/{owner}/{repo}/check-runs", http.StatusServiceUnavailable, 1000)
	_, err = e.svc.ReportResolveFailure(e.ctx, job.p, created.RunID, v1.ResolveFailureRequest{Error: "loading stackorder.yaml: unknown key \"tol\""})
	require.NoError(t, err)
	require.NotNil(t, e.storedRun(created.RunID).RenderDueAt)
	e.gh.ClearFailures()

	rerun := withAttempt(job, 2)
	again, err := e.svc.CreateRun(e.ctx, rerun.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	require.NotEqual(t, created.RunID, again.RunID)
	_, err = e.svc.UploadGraph(e.ctx, rerun.p, again.RunID, v1.GraphUploadRequest{Graph: testGraph(headSHA), ChangedPaths: []string{"modules/vpc/main.tf"}})
	require.NoError(t, err)
	require.Equal(t, gh.ConclusionSuccess, e.check(report.CheckResolve).Conclusion)

	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Len(t, e.checksNamed(report.CheckResolve), 1, "the retry of the old run adds no resolve check")
	assert.Equal(t, gh.ConclusionSuccess, e.check(report.CheckResolve).Conclusion)
	assert.Nil(t, e.storedRun(created.RunID).RenderDueAt)
}
