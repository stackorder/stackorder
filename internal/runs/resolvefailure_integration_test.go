//go:build integration

package runs_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/report"
)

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

	assert.Equal(t, v1.RunFailed, e.run(created.RunID).Status)
	resolve := e.check(report.CheckResolve)
	assert.Equal(t, gh.ConclusionFailure, resolve.Conclusion)
	assert.Contains(t, resolve.Output.Summary, invalid.Reason)
	rollup := e.check(report.CheckPlan)
	assert.Equal(t, gh.ConclusionFailure, rollup.Conclusion)
	assert.Equal(t, "Run failed", rollup.Output.Title)
}
