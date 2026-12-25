package report

import (
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func TestVariantNoteNamesARequestedReplacementThePlanDestroys(t *testing.T) {
	v := &v1.PlanVariant{Replace: []string{"aws_instance.web[0]"}, RequestedBy: "alice"}
	note := VariantNote(v, &v1.PlanSummary{Destroys: 1})

	assert.Contains(t, note, "The plan does not replace `aws_instance.web[0]`")
	assert.Contains(t, note, "the configuration destroys")
	assert.NotContains(t, note, "holds no such")
}

func TestVariantNoteNamesNothingWhenThePlanReplacesEveryAddress(t *testing.T) {
	v := &v1.PlanVariant{Replace: []string{"aws_instance.web"}}
	note := VariantNote(v, &v1.PlanSummary{Replaces: 1, Replaced: []string{"aws_instance.web"}})

	assert.NotContains(t, note, "does not replace")
}
