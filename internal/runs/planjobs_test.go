package runs

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/store"
	"github.com/stackorder/stackorder/internal/testutil/ghfake"
)

func TestGatePlanJobsKeepsAJobIdentityAfterAnotherInstanceIsPlannedAgain(t *testing.T) {
	const (
		repo         = "acme/infra"
		blue, green  = "stacks/prod/apps:blue", "stacks/prod/apps:green"
		old, newer   = int64(100), int64(200)
		blueJobName  = "plan (stacks/prod/apps, stacks/prod/apps:blue, blue, production, 0)"
		greenJobName = "plan (stacks/prod/apps, stacks/prod/apps:green, green, production, 0)"
	)
	fake := ghfake.New(t)
	fake.AddInstallation(1, "acme", repo)
	client, err := fake.NewApp().Client(context.Background(), 1)
	require.NoError(t, err)
	fake.SetJobs(repo, old, []gh.WorkflowJob{
		{Name: blueJobName, RunAttempt: 1, Status: gh.RunStatusCompleted, Conclusion: gh.ConclusionFailure},
		{Name: greenJobName, RunAttempt: 1, Status: gh.RunStatusCompleted, Conclusion: gh.ConclusionSuccess},
	})
	fake.SetJobs(repo, newer, []gh.WorkflowJob{
		{Name: blueJobName, RunAttempt: 1, Status: gh.RunStatusCompleted, Conclusion: gh.ConclusionSuccess},
	})
	view := planView{
		rows: []v1.RunStack{{Key: blue, Status: v1.StackPlanned}, {Key: green, Status: v1.StackPlanned}},
		stored: map[string]store.RunStack{
			blue:  {Key: blue, Path: "stacks/prod/apps", Workspace: "blue", PlanRunID: newer, PlanRunAttempt: 1},
			green: {Key: green, Path: "stacks/prod/apps", Workspace: "green", PlanRunID: old, PlanRunAttempt: 1},
		},
	}
	in := gateInput{repo: store.Repo{FullName: repo}, client: client}

	failures, err := gatePlanJobs(context.Background(), in, view, []string{blue, green})
	require.NoError(t, err)
	assert.Empty(t, failures, "the failed job of the replaced blue plan is not green's plan job")

	fake.SetJobs(repo, old, []gh.WorkflowJob{
		{Name: blueJobName, RunAttempt: 1, Status: gh.RunStatusCompleted, Conclusion: gh.ConclusionSuccess},
		{Name: greenJobName, RunAttempt: 1, Status: gh.RunStatusCompleted, Conclusion: gh.ConclusionFailure},
	})
	failures, err = gatePlanJobs(context.Background(), in, view, []string{blue, green})
	require.NoError(t, err)
	require.Len(t, failures, 1)
	assert.Equal(t, []string{green}, failures[0].Stacks)
}
