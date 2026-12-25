package report

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEmptyPlansCheck(t *testing.T) {
	tests := []struct {
		name      string
		in        CheckOutput
		wantTitle string
		wantConcl string
		wantNote  bool
	}{
		{"a passing roll-up says every plan is empty", completed("No changes in 2 stacks", ConclusionSuccess), emptyPlansTitle, ConclusionSuccess, true},
		{"a failed roll-up keeps its state", completed("Out of date: main changed 1 planned stack", ConclusionFailure), "Out of date: main changed 1 planned stack", ConclusionFailure, false},
		{"a roll-up needing action keeps its state", completed("Plan out of date: 1 stack applied elsewhere", ConclusionActionRequired), "Plan out of date: 1 stack applied elsewhere", ConclusionActionRequired, false},
		{"a neutral roll-up keeps its state", completed("Unconfirmed: 2 stacks checked without the server", ConclusionNeutral), "Unconfirmed: 2 stacks checked without the server", ConclusionNeutral, false},
		{"a running roll-up keeps its state", CheckOutput{Title: "Planning", Status: StatusInProgress}, "Planning", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.in
			in.Summary = "2 stacks in 1 wave."
			out := EmptyPlansCheck(in)
			assert.Equal(t, tt.wantTitle, out.Title)
			assert.Equal(t, tt.wantConcl, out.Conclusion)
			assert.Equal(t, tt.wantNote, strings.HasPrefix(out.Summary, "**Nothing to apply:**"))
			assert.Contains(t, out.Summary, "2 stacks in 1 wave.")
		})
	}
}

func TestApplyAwaitedCheck(t *testing.T) {
	out := ApplyAwaitedCheck()
	assert.Equal(t, StatusCompleted, out.Status)
	assert.Equal(t, ConclusionActionRequired, out.Conclusion, "branch protection does not accept it")
	assert.Contains(t, out.Summary, "`stackorder apply`")
}
