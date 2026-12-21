//go:build integration

package runs_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/testutil/ghfake"
)

func moduleFanOutGraph(sha string, n int) v1.Graph {
	g := v1.Graph{
		Repo: repoName, SHA: sha, TreeHash: "tree-" + sha,
		Modules: []v1.Module{{Key: "acme/infra//modules/vpc", Kind: v1.ModuleLocal, Path: "modules/vpc", Source: "../../modules/vpc"}},
	}
	for i := range n {
		key := fmt.Sprintf("stacks/prod/eu-west-1/network-%03d", i)
		g.Stacks = append(g.Stacks, v1.Stack{Key: key, Path: key})
		g.Edges = append(g.Edges, v1.Edge{From: v1.StackRef(key), To: v1.ModuleRef("acme/infra//modules/vpc"), Type: v1.EdgeUsesModule,
			Meta: map[string]string{"ref": "", "source": "../../modules/vpc"}})
	}
	return g
}

func TestAPullRequestPlanAboveTheMatrixLimitFailsWithItsCause(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)

	earlier := moduleFanOutGraph(strings.Repeat("6", 40), 300)
	_, _, err = e.st.SaveGraph(e.ctx, repoID, &earlier)
	require.NoError(t, err)
	g := moduleFanOutGraph(headSHA, 300)
	g.TreeHash = earlier.TreeHash
	_, err = e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{
		Graph: g, ChangedPaths: []string{"modules/vpc/main.tf"},
	})
	var invalid *principal.InvalidError
	require.ErrorAs(t, err, &invalid)
	assert.Contains(t, invalid.Reason, "affects 300 stacks, more than the 256 jobs")

	refused := e.run(created.RunID)
	assert.Equal(t, v1.RunFailed, refused.Status, "the run does not wait for plans that never start")
	stored, err := e.st.GetRun(e.ctx, uuid.MustParse(created.RunID))
	require.NoError(t, err)
	assert.NotNil(t, stored.GraphID, "the run keeps the graph it reused from another commit")
	assert.Len(t, refused.Stacks, 300, "the run keeps the stacks the comment plans")
	resolve := e.check(report.CheckResolve)
	assert.Equal(t, gh.ConclusionFailure, resolve.Conclusion)
	assert.Contains(t, resolve.Output.Summary, "comment `stackorder plan`")
	assert.Equal(t, gh.ConclusionFailure, e.check(report.CheckPlan).Conclusion)
	assert.Contains(t, e.sticky(7), "affects 300 stacks")
	assert.Empty(t, e.gh.Dispatches())

	paths := make([]string, 0, ghfake.MaxPullFiles+1)
	for i := range ghfake.MaxPullFiles {
		paths = append(paths, fmt.Sprintf("docs/page%04d.md", i))
	}
	e.gh.SetFiles(repoName, 7, append(paths, "modules/vpc/main.tf"))
	e.comment(7, applier, "stackorder plan")
	dispatches := e.gh.Dispatches()
	require.Len(t, dispatches, 2, "the server plans the 300 stacks in two dispatches")
	seen := map[string]bool{}
	for _, d := range dispatches {
		assert.Equal(t, "plan", d.Inputs["mode"])
		assert.Equal(t, "0", d.Inputs["wave"])
		es := entries(t, d)
		assert.LessOrEqual(t, len(es), 256)
		for _, en := range es {
			assert.False(t, seen[en.Key], "%s is dispatched once", en.Key)
			seen[en.Key] = true
			assert.Equal(t, v1.DefaultEnvironment, en.Environment)
		}
	}
	assert.Len(t, seen, 300)

	planRun := dispatches[0].Inputs["run_id"]
	for _, d := range dispatches {
		require.Equal(t, planRun, d.Inputs["run_id"])
		require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("requested", repoName, gh.WorkflowRun{ID: d.RunID})))
	}
	bound := map[string]bool{}
	for _, d := range dispatches {
		dispatch, err := e.st.FindDispatchByWorkflowRun(e.ctx, d.RunID)
		require.NoError(t, err, "workflow run %d is bound", d.RunID)
		assert.False(t, bound[dispatch.ID.String()], "each workflow run binds its own dispatch")
		bound[dispatch.ID.String()] = true
		rows, err := e.st.GetRunStacks(e.ctx, dispatch.RunID)
		require.NoError(t, err)
		var carried []string
		for _, rs := range rows {
			if rs.DispatchID != nil && *rs.DispatchID == dispatch.ID {
				carried = append(carried, rs.Key)
			}
		}
		assert.ElementsMatch(t, entryKeys(entries(t, d)), carried)
	}
}

func TestARetriedResolveAboveTheMatrixLimitFailsAPlanningRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	_, err = e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{
		Graph: moduleFanOutGraph(headSHA, 300), ChangedPaths: []string{"stacks/prod/eu-west-1/network-000/main.tf"},
	})
	require.NoError(t, err)
	require.Equal(t, v1.RunPlanning, e.run(created.RunID).Status)

	_, err = e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{
		Graph: moduleFanOutGraph(headSHA, 300), ChangedPaths: []string{"modules/vpc/main.tf"},
	})
	var invalid *principal.InvalidError
	require.ErrorAs(t, err, &invalid)
	run := e.run(created.RunID)
	assert.Equal(t, v1.RunFailed, run.Status, "a planning run is refused like a pending one")
	assert.Contains(t, run.Warnings, "the resolve job failed: "+invalid.Reason)
	assert.Equal(t, gh.ConclusionFailure, e.check(report.CheckResolve).Conclusion)
}

func TestABarePlanCommentAfterARefusalPlansMoreThanASubsetPlannedSince(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	_, err = e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{
		Graph: moduleFanOutGraph(headSHA, 300), ChangedPaths: []string{"modules/vpc/main.tf"},
	})
	var invalid *principal.InvalidError
	require.ErrorAs(t, err, &invalid)

	e.planAgain(7, "stacks/prod/eu-west-1/network-000", 1)
	assert.Equal(t, gh.ConclusionFailure, e.check(report.CheckPlan).Conclusion, "the refused stacks still have no plan")
	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "failed before it planned these stacks; comment `stackorder plan` to plan them", "an apply does not leave the refused stacks behind")

	from := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder plan")
	seen := map[string]bool{}
	for _, d := range e.dispatchesFrom(from) {
		for _, en := range entries(t, d) {
			seen[en.Key] = true
		}
	}
	assert.Len(t, seen, 300, "the comment plans the refused set, not only the subset planned since")
}

func TestDispatchingAWaveAgainLeavesStacksADispatchCarries(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	_, err = e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{
		Graph: moduleFanOutGraph(headSHA, 300), ChangedPaths: []string{"modules/vpc/main.tf"},
	})
	require.Error(t, err)
	e.comment(7, applier, "stackorder plan")
	require.Len(t, e.gh.Dispatches(), 2)
	planRun := uuid.MustParse(e.gh.Dispatches()[0].Inputs["run_id"])

	ds, err := e.st.ListDispatches(e.ctx, planRun)
	require.NoError(t, err)
	require.Len(t, ds, 2)
	_, err = e.st.Pool().Exec(e.ctx, `UPDATE run_stacks SET dispatch_id = $2 WHERE run_id = $1`, planRun, ds[0].ID)
	require.NoError(t, err)
	_, err = e.st.Pool().Exec(e.ctx, `DELETE FROM dispatches WHERE id = $1`, ds[1].ID)
	require.NoError(t, err)

	require.NoError(t, e.svc.DispatchWave(e.ctx, planRun.String(), 0))
	assert.Len(t, e.gh.Dispatches(), 2, "a chunk sent before the packing changed keeps its stacks")
	ds, err = e.st.ListDispatches(e.ctx, planRun)
	require.NoError(t, err)
	assert.Len(t, ds, 1)
}

func TestAPlanWhoseLaterChunkGitHubRefusesLeavesItsStacksOutstanding(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	g := moduleFanOutGraph(headSHA, 300)
	_, _, err := e.st.SaveGraph(e.ctx, repoID, &g)
	require.NoError(t, err)
	e.gh.SetFiles(repoName, 7, []string{"modules/vpc/main.tf"})
	route := "POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches"
	e.gh.OnDispatch(func(ghfake.Dispatch) { e.gh.FailNext(route, http.StatusUnprocessableEntity, 1) })

	e.comment(7, applier, "stackorder plan")
	e.gh.OnDispatch(nil)
	ds := e.gh.Dispatches()
	require.Len(t, ds, 1, "GitHub refuses the second chunk")
	require.Equal(t, v1.RunFailed, e.run(ds[0].Inputs["run_id"]).Status)
	require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("requested", repoName, gh.WorkflowRun{ID: ds[0].RunID})))
	for _, en := range entries(t, ds[0]) {
		p := e.dispatchJob(ds[0].RunID, en.Environment)
		_, err := e.svc.RecordResult(e.ctx, p, ds[0].Inputs["run_id"], en.Key, planResult(en.Key, headSHA, 1))
		require.NoError(t, err, "result of %s", en.Key)
	}
	assert.Equal(t, gh.ConclusionFailure, e.check(report.CheckPlan).Conclusion, "the stacks of the refused chunk still have no plan")
	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "failed before it planned these stacks", "an apply does not leave the refused chunk behind")

	e.comment(7, applier, "stackorder plan")
	seen := map[string]bool{}
	for _, d := range e.dispatchesFrom(len(ds)) {
		for _, en := range entries(t, d) {
			seen[en.Key] = true
		}
	}
	assert.Len(t, seen, 300, "a bare plan covers the planned chunk and the refused one")
}
