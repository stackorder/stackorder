package report

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func testFreeze() *Freeze {
	return &Freeze{Reason: "incident 42: database failover", By: "alice", At: t0}
}

func TestFrozenRefusal(t *testing.T) {
	expiry := t0.Add(2 * time.Hour)
	f := Freeze{ServerWide: true, Reason: "change freeze", By: "apikey:ops", At: t0, ExpiresAt: &expiry}
	got := FrozenRefusal("stackorder apply", f, false)
	assert.True(t, strings.HasPrefix(got, "**`stackorder apply` was refused.** Nothing was dispatched. "), got)
	assert.Contains(t, got, "Applies are frozen on every repository of this Stackorder server since 2026-09-28 06:00 UTC by apikey:ops: change freeze.")
	assert.Contains(t, got, "The freeze lifts itself at 2026-09-28 08:00 UTC.")
	assert.Contains(t, got, "Comment `stackorder apply` again once the freeze is lifted.")

	merged := FrozenRefusal("stackorder apply (on merge)", *testFreeze(), true)
	assert.Contains(t, merged, "Applies are frozen for this repository since 2026-09-28 06:00 UTC by alice: incident 42: database failover.")
	assert.Contains(t, merged, "This merge is not applied when the freeze is lifted.")
	assert.Contains(t, merged, "`stackorder apply --local --stack <stack>`")
	assert.NotContains(t, merged, "again once the freeze is lifted")
}

func TestFrozenReasonIsOneEscapedLine(t *testing.T) {
	f := Freeze{Reason: "first line\n<script>@everyone</script> " + strings.Repeat("x", 2000), By: "alice", At: t0}
	got := FrozenRefusal("stackorder apply", f, false)
	assert.NotContains(t, got, "<script>")
	assert.NotContains(t, got, "first line\n")
	assert.Less(t, len(got), 1500, "a long reason is clipped")
}

func TestStickyAndApplyRollupShowTheFreeze(t *testing.T) {
	o := testOpts
	o.Freeze = testFreeze()
	line := "Applies are frozen for this repository since 2026-09-28 06:00 UTC by alice: incident 42: database failover."

	sticky := StickyComment(baseRun(v1.RunPlanned, plannedStacks()...), o)
	assert.Contains(t, sticky, "**Frozen**\n\n"+line)
	assert.Contains(t, sticky, "an apply already running dispatches no further wave until the freeze is lifted")
	assert.NotContains(t, StickyComment(baseRun(v1.RunPlanned, plannedStacks()...), testOpts), "**Frozen**")

	apply := RollupCheck(applyRun(v1.RunApplying, plannedStacks()...), o)
	assert.Contains(t, apply.Summary, line)
	assert.NotContains(t, RollupCheck(applyRun(v1.RunApplying, plannedStacks()...), testOpts).Summary, "Frozen")
	assert.NotContains(t, RollupCheck(baseRun(v1.RunPlanned, plannedStacks()...), o).Summary, "Frozen", "the plan roll-up leaves the freeze out")
}
