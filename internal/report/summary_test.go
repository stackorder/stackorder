package report

import (
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func TestSummaryLine(t *testing.T) {
	tests := []struct {
		name  string
		s     v1.PlanSummary
		short string
		long  string
	}{
		{"empty", v1.PlanSummary{}, "+0 ~0 -0", "No changes"},
		{"basic", v1.PlanSummary{Adds: 3, Changes: 1}, "+3 ~1 -0", "3 to add, 1 to change, 0 to destroy"},
		{"replace", v1.PlanSummary{Adds: 1, Destroys: 2, Replaces: 2}, "+1 ~0 -2 ±2", "1 to add, 0 to change, 2 to destroy, 2 to replace"},
		{"imports and moves", v1.PlanSummary{Imports: 2, Moves: 1}, "+0 ~0 -0", "0 to add, 0 to change, 0 to destroy, 2 to import, 1 to move"},
		{"forgets", v1.PlanSummary{Forgets: 3}, "+0 ~0 -0", "0 to add, 0 to change, 0 to destroy, 3 to forget"},
		{"outputs only", v1.PlanSummary{OutputChanges: 1}, "+0 ~0 -0", "No resource changes, 1 output to change"},
		{"outputs plural", v1.PlanSummary{OutputChanges: 3}, "+0 ~0 -0", "No resource changes, 3 outputs to change"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.short, SummaryLine(tt.s))
			assert.Equal(t, tt.long, SummaryLong(tt.s))
		})
	}
	assert.Equal(t, "No resource changes, 2 outputs changed", appliedLong(v1.PlanSummary{OutputChanges: 2}))
	assert.Equal(t, "1 added, 0 changed, 0 destroyed, 1 replaced", appliedLong(v1.PlanSummary{Adds: 1, Replaces: 1}))
	assert.Equal(t, "0 added, 0 changed, 0 destroyed, 3 forgotten", appliedLong(v1.PlanSummary{Forgets: 3}))
}

func TestCountsTableShowsForgets(t *testing.T) {
	assert.Equal(t, "| Add | Change | Destroy | Replace | Forget |\n| ---: | ---: | ---: | ---: | ---: |\n| 0 | 0 | 0 | 0 | 2 |\n", countsTable(v1.PlanSummary{Forgets: 2}))
	assert.NotContains(t, countsTable(v1.PlanSummary{Adds: 1}), "Forget")
}

func TestSumSummariesAddsForgets(t *testing.T) {
	sum, n := sumSummaries([]v1.RunStack{
		stack("stacks/a", "", 0, 0, withForgotten("aws_cloudwatch_log_group.old")),
		stack("stacks/b", "", 0, 0, withForgotten("aws_sqs_queue.jobs", "aws_sqs_queue.dlq")),
	})
	assert.Equal(t, 2, n)
	assert.Equal(t, 3, sum.Forgets)
}

func TestAddressListsShowForgotten(t *testing.T) {
	s := &v1.PlanSummary{Forgets: 1, Forgotten: []string{"aws_cloudwatch_log_group.old"}}
	assert.True(t, hasAddresses(s))
	assert.Equal(t, "**To forget (1)**\n\n- `aws_cloudwatch_log_group.old`\n", addressLists(s, false))
	assert.Equal(t, "**Forgotten (1)**\n\n- `aws_cloudwatch_log_group.old`\n", addressLists(s, true))
}
