package report

import (
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func TestAppliedNotPlannedCheck(t *testing.T) {
	one := Options{AppliedNotPlanned: []string{"stacks/prod/vpc"}}
	two := Options{AppliedNotPlanned: []string{"stacks/prod/eks", "stacks/prod/vpc"}}
	tests := []struct {
		name        string
		in          CheckOutput
		opts        Options
		wantTitle   string
		wantStatus  string
		wantConcl   string
		wantSummary string
	}{
		{
			name:      "nothing left out keeps the roll-up",
			in:        completed("No stacks affected", ConclusionSuccess),
			wantTitle: "No stacks affected", wantStatus: StatusCompleted, wantConcl: ConclusionSuccess,
		},
		{
			name:      "a passing roll-up fails",
			in:        completed("No stacks affected", ConclusionSuccess),
			opts:      one,
			wantTitle: "Not planned: stacks/prod/vpc, which this pull request applied", wantStatus: StatusCompleted, wantConcl: ConclusionFailure,
			wantSummary: "**Applied but not planned:** this pull request applied `stacks/prod/vpc`, and the plan of the head commit leaves it out, " +
				"as when the pull request deletes a stack's directory. What is deployed still carries that apply, and merging would leave it there. " +
				"Restore it so the next push plans it back, or destroy its resources and release its lock with `stackorder unlock stacks/prod/vpc`.",
		},
		{
			name:      "a roll-up needing action fails and names every stack",
			in:        completed("Applied 1 of 2 stacks; 1 not applied", ConclusionActionRequired),
			opts:      two,
			wantTitle: "Not planned: 2 stacks this pull request applied", wantStatus: StatusCompleted, wantConcl: ConclusionFailure,
			wantSummary: "**Applied but not planned:** this pull request applied `stacks/prod/eks`, `stacks/prod/vpc`, and the plan of the head commit leaves them out, " +
				"as when the pull request deletes a stack's directory. What is deployed still carries that apply, and merging would leave it there. " +
				"Restore them so the next push plans them back, or destroy their resources and release their locks with `stackorder unlock stacks/prod/eks stacks/prod/vpc`.",
		},
		{
			name:      "a failed roll-up keeps its title",
			in:        completed("1 failed", ConclusionFailure),
			opts:      one,
			wantTitle: "1 failed", wantStatus: StatusCompleted, wantConcl: ConclusionFailure,
		},
		{
			name:      "a running roll-up keeps running",
			in:        CheckOutput{Title: "Applying wave 1 of 2", Status: StatusInProgress},
			opts:      one,
			wantTitle: "Applying wave 1 of 2", wantStatus: StatusInProgress,
		},
		{
			name:      "a cancelled roll-up stays cancelled",
			in:        completed("Superseded by a newer commit", ConclusionCancelled),
			opts:      one,
			wantTitle: "Superseded by a newer commit", wantStatus: StatusCompleted, wantConcl: ConclusionCancelled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.in.Summary = "Roll-up summary.\n"
			out := AppliedNotPlannedCheck(tt.in, tt.opts)
			assert.Equal(t, tt.wantTitle, out.Title)
			assert.Equal(t, tt.wantStatus, out.Status)
			assert.Equal(t, tt.wantConcl, out.Conclusion)
			if len(tt.opts.AppliedNotPlanned) == 0 {
				assert.Equal(t, "Roll-up summary.\n", out.Summary)
				return
			}
			assert.Contains(t, out.Summary, "**Applied but not planned:**")
			assert.Contains(t, out.Summary, "\n\nRoll-up summary.\n", "the roll-up summary follows the note")
			if tt.wantSummary != "" {
				assert.Equal(t, tt.wantSummary+"\n\nRoll-up summary.\n", out.Summary)
			}
		})
	}
}

func TestAppliedNotPlannedUnlockFallsBackForKeysTheParserSplits(t *testing.T) {
	out := AppliedNotPlannedCheck(completed("No stacks affected", ConclusionSuccess), Options{AppliedNotPlanned: []string{"stacks/odd key"}})
	assert.Contains(t, out.Summary, "release its lock with `stackorder unlock` with each stack's key.")
}

func TestStickyCommentNamesAppliedStacksTheHeadDoesNotPlan(t *testing.T) {
	run := v1.Run{ID: "r1", Repo: "acme/infra", SHA: "4444444444444444444444444444444444444444", Mode: v1.ModePlan, Status: v1.RunPlanned}
	body := StickyComment(run, Options{AppliedNotPlanned: []string{"stacks/staging/vpc"}})
	assert.Contains(t, body, "No stacks are affected by this change.\n\n**Applied but not planned:** this pull request applied `stacks/staging/vpc`")
	assert.NotContains(t, StickyComment(run, Options{}), "Applied but not planned")
}
