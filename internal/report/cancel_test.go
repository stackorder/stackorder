package report

import (
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func cancelledApply(by string, stacks ...v1.RunStack) v1.Run {
	return v1.Run{ID: "run-1", Repo: "acme/infra", SHA: "3f9a2c1d", Mode: v1.ModeApply, Trigger: v1.TriggerComment,
		Status: v1.RunCancelled, CancelledBy: by, CurrentWave: 1, Stacks: stacks}
}

func TestCancelledBy(t *testing.T) {
	assert.Equal(t, "by @octocat", cancelledBy(v1.Run{CancelledBy: "octocat"}))
	assert.Equal(t, "by API key `ci`", cancelledBy(v1.Run{CancelledBy: "apikey:ci"}))
	assert.Equal(t, "in GitHub", cancelledBy(v1.Run{}))
}

func TestCancelledComment(t *testing.T) {
	run := cancelledApply("octocat",
		v1.RunStack{Key: "stacks/prod/vpc", Wave: 0, Status: v1.StackApplied},
		v1.RunStack{Key: "stacks/prod/eks", Wave: 1, Status: v1.StackUnknown},
		v1.RunStack{Key: "stacks/prod/apps", Wave: 2, Status: v1.StackCancelled})

	body := CancelledComment(CancelledRun{Run: run, CommentURL: "https://github.com/acme/infra/pull/7#issuecomment-1"}, Options{})
	assert.Contains(t, body, "**Apply cancelled** by @octocat in wave 1 of `3f9a2c1`.")
	assert.Contains(t, body, "- Applied: `stacks/prod/vpc`\n- Cancelled before their job started: `stacks/prod/apps`\n- Result unknown: `stacks/prod/eks`\n")
	assert.Contains(t, body, "`stackorder unlock --force-state stacks/prod/eks`")
	assert.Contains(t, body, "[apply comment](https://github.com/acme/infra/pull/7#issuecomment-1)")
	assert.Contains(t, body, "The orchestration locks stay held")

	released := CancelledComment(CancelledRun{Run: cancelledApply("octocat", v1.RunStack{Key: "stacks/prod/vpc", Status: v1.StackCancelled}), Released: true}, Options{})
	assert.Contains(t, released, "No apply of this pull request reached its stacks, so the run's orchestration locks were released.")
	assert.NotContains(t, released, "force-state")

	onMerge := cancelledApply("octocat", v1.RunStack{Key: "stacks/prod/vpc", Status: v1.StackApplied})
	onMerge.Trigger = v1.TriggerPush
	assert.Contains(t, CancelledComment(CancelledRun{Run: onMerge, Released: true}, Options{}), "The run's orchestration locks were released.")
	held := CancelledComment(CancelledRun{Run: onMerge}, Options{})
	assert.Contains(t, held, "Stackorder could not release the run's orchestration locks")
	assert.NotContains(t, held, "were released")

	plan := CancelledComment(CancelledRun{Run: v1.Run{SHA: "3f9a2c1d", Mode: v1.ModePlan, Status: v1.RunCancelled,
		Stacks: []v1.RunStack{{Key: "stacks/prod/vpc", Status: v1.StackPlanned}, {Key: "stacks/prod/eks", Status: v1.StackCancelled}}}}, Options{})
	assert.Equal(t, "**Plan cancelled** in GitHub of `3f9a2c1`.\n\n- Planned: `stacks/prod/vpc`\n- Cancelled before their job started: `stacks/prod/eks`\n", plan)
}

func TestCancellingComment(t *testing.T) {
	run := cancelledApply("octocat")
	assert.Equal(t, "**Cancelling the apply** of `3f9a2c1` by @octocat. No further stack starts. 1 stack already applying finishes first: `stacks/prod/vpc`. Stackorder comments again once they have.\n",
		CancellingComment(run, []string{"stacks/prod/vpc"}, false))
	assert.Contains(t, CancellingComment(run, []string{"stacks/prod/vpc", "stacks/prod/eks"}, true), "2 stacks already applying are interrupted first")
}

func TestCancelledChecks(t *testing.T) {
	run := cancelledApply("octocat",
		v1.RunStack{Key: "stacks/prod/vpc", Wave: 0, Status: v1.StackApplied},
		v1.RunStack{Key: "stacks/prod/eks", Wave: 1, Status: v1.StackApplying},
		v1.RunStack{Key: "stacks/prod/apps", Wave: 2, Status: v1.StackCancelled})

	running := RollupCheck(run, Options{})
	assert.Equal(t, StatusInProgress, running.Status)
	assert.Equal(t, "Cancelled by @octocat: 1 stack still applying", running.Title)

	run.Stacks[1].Status = v1.StackUnknown
	done := RollupCheck(run, Options{})
	assert.Equal(t, ConclusionCancelled, done.Conclusion)
	assert.Equal(t, "Cancelled by @octocat: 1 applied, 1 cancelled, 1 unknown", done.Title)
	assert.Contains(t, done.Summary, "**Cancelled** by @octocat. Stacks whose job had not started were not applied. Stacks already applying finished and reported as usual.")

	stack := StackCheck(run, run.Stacks[2], Options{})
	assert.Equal(t, ConclusionCancelled, stack.Conclusion)
	assert.Equal(t, "Cancelled before its job started", stack.Title)
	assert.Contains(t, stack.Summary, "The run was cancelled by @octocat before this stack's job started, so nothing was applied for it.")
}
