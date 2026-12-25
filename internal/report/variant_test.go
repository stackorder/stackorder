package report

import (
	"fmt"
	"strings"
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

func TestVariantSectionListsAtMostTheListLimit(t *testing.T) {
	stacks := make([]v1.RunStack, 0, maxListItems+5)
	for i := range maxListItems + 5 {
		stacks = append(stacks, v1.RunStack{Key: fmt.Sprintf("stacks/prod/service-%04d", i), Variant: &v1.PlanVariant{RefreshOnly: true}})
	}
	section := variantSection(v1.Run{Mode: v1.ModePlan, Status: v1.RunPlanned}, stacks)

	assert.Equal(t, maxListItems, strings.Count(section, ": refresh-only"))
	assert.Contains(t, section, "and 5 more.")
}

func TestApplyTitlesNameTheVariant(t *testing.T) {
	refresh := &v1.PlanVariant{RefreshOnly: true}
	for name, rs := range map[string]v1.RunStack{
		"Applied (refresh-only)":                               {Key: "stacks/app", Status: v1.StackApplied, Variant: refresh},
		"No changes, nothing to apply (refresh-only)":          {Key: "stacks/app", Status: v1.StackNoop, Variant: refresh},
		"No changes, nothing to apply (replacement requested)": {Key: "stacks/app", Status: v1.StackNoop, Variant: &v1.PlanVariant{Replace: []string{"aws_instance.web"}}},
	} {
		run := v1.Run{Mode: v1.ModeApply, Status: v1.RunApplied, Stacks: []v1.RunStack{rs}}
		assert.Equal(t, name, stackCheckState(run, rs, Options{}, phaseOf(run)).Title)
	}
}
