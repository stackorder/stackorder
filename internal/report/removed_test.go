package report

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func removedFixture() []v1.RemovedStack {
	return []v1.RemovedStack{
		{Key: "stacks/prod/legacy", Path: "stacks/prod/legacy", Resources: intp(42),
			State: &v1.StateObject{Bucket: "acme-state", Key: "prod/legacy.tfstate", Region: "eu-west-1"}},
		{Key: "stacks/prod/old:blue", Path: "stacks/prod/old", Resources: intp(1),
			State: &v1.StateObject{Bucket: "acme-state", Key: "env:/blue/prod/old.tfstate", Endpoint: "https://r2.acme.example"}},
		{Key: "stacks/sandbox/scratch", Path: "stacks/sandbox/scratch"},
	}
}

func TestResolveCheckListsRemovedStacks(t *testing.T) {
	o := testOpts
	o.Removed = removedFixture()
	ok := &v1.ResolveResponse{
		RunID:    runID,
		Affected: []v1.AffectedStack{{Key: "stacks/prod/vpc", Path: "stacks/prod/vpc", Reasons: []v1.Reason{v1.ReasonChanged}, Environment: "production"}},
		Waves:    [][]string{{"stacks/prod/vpc"}},
	}
	refused := errors.New(removedRefusalText)
	golden(t, "check_resolve_removed", checkDump(ResolveCheck(ok, nil, o)))
	golden(t, "check_resolve_removed_refused", checkDump(ResolveCheck(nil, refused, o)))

	cycle := ResolveCheck(&v1.ResolveResponse{Cycles: [][]string{{"stacks/a", "stacks/b"}}}, nil, o)
	assert.Contains(t, cycle.Summary, "**Removed stacks**")
	assert.NotContains(t, ResolveCheck(ok, nil, testOpts).Summary, "Removed stacks", "nothing removed, no section")
}

func TestResolveCheckKeepsRemovedStacksUnderTheCap(t *testing.T) {
	o := testOpts
	o.Removed = removedFixture()
	long := strings.Repeat("x", 300)
	var resp v1.ResolveResponse
	cycle := make([]string, 0, 256)
	for i := range 256 {
		key := fmt.Sprintf("stacks/%s/%03d", long, i)
		resp.Waves = append(resp.Waves, []string{key})
		cycle = append(cycle, key)
	}
	for _, out := range []CheckOutput{ResolveCheck(&resp, nil, o), ResolveCheck(&v1.ResolveResponse{Cycles: [][]string{cycle, cycle, cycle}}, nil, o)} {
		assert.LessOrEqual(t, len(out.Summary), MaxCheckText)
		assert.Contains(t, out.Summary, TruncationNote)
		assert.Contains(t, out.Summary, "Deleting this directory does not destroy these resources.")
		assert.Contains(t, out.Summary, "`stacks/sandbox/scratch`: no resource list recorded.")
	}
}

const removedRefusalText = "this pull request removes a stack that a stack left in the graph still depends on: stack stacks/prod/apps depends_on stack stacks/prod/legacy"

func TestStickyListsRemovedStacks(t *testing.T) {
	o := testOpts
	o.Removed = removedFixture()
	golden(t, "sticky_removed", StickyComment(baseRun(v1.RunFailed), o))

	planned := StickyComment(baseRun(v1.RunPlanned, plannedStacks()...), o)
	assert.Contains(t, planned, "Deleting this directory does not destroy these resources.")
	assert.Contains(t, planned, "`stacks/prod/legacy`: 42 resources in its last recorded resource list, state in `s3://acme-state/prod/legacy.tfstate`.")
	assert.Less(t, strings.Index(planned, "**Removed stacks**"), strings.Index(planned, "| Wave |"), "the section comes before the stack table")

	superseded := baseRun(v1.RunSuperseded)
	assert.NotContains(t, StickyComment(superseded, o), "Removed stacks", "a superseded plan lists nothing")
	assert.NotContains(t, StickyComment(baseRun(v1.RunPlanned, plannedStacks()...), testOpts), "Removed stacks")
}
