//go:build integration

package runs_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/report"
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
	e.gh.SetFiles(repoName, 7, []string{"modules/vpc/main.tf"})
	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)

	_, err = e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{
		Graph: moduleFanOutGraph(headSHA, 300), ChangedPaths: []string{"modules/vpc/main.tf"},
	})
	var invalid *principal.InvalidError
	require.ErrorAs(t, err, &invalid)
	assert.Contains(t, invalid.Reason, "affects 300 stacks, more than the 256 jobs")

	assert.Equal(t, v1.RunFailed, e.run(created.RunID).Status, "the run does not wait for plans that never start")
	resolve := e.check(report.CheckResolve)
	assert.Equal(t, gh.ConclusionFailure, resolve.Conclusion)
	assert.Contains(t, resolve.Output.Summary, "comment `stackorder plan`")
	assert.Equal(t, gh.ConclusionFailure, e.check(report.CheckPlan).Conclusion)
	assert.Contains(t, e.sticky(7), "affects 300 stacks")
	assert.Empty(t, e.gh.Dispatches())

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
