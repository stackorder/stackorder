package report

import (
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func waivedCheck() v1.Check {
	return v1.Check{Name: "policy", Status: v1.CheckFail, Summary: "1 violation", DetailsURL: "https://github.com/acme/infra/actions/runs/1/job/9", UpdatedAt: t0,
		Waiver: &v1.CheckWaiver{WaivedBy: "alice", Reason: "Temporary rule for the migration,\nremoved in SEC-7.", Summary: "1 violation", WaivedAt: t0}}
}

func TestPolicyCheck(t *testing.T) {
	failed := waivedCheck()
	failed.Waiver = nil
	out := PolicyCheck("stacks/prod/vpc", failed, "details")
	assert.Equal(t, CheckOutput{
		Title:      "fail: 1 violation",
		Summary:    "Verdict of the `policy` check on `stacks/prod/vpc`: **fail**. [Details](https://github.com/acme/infra/actions/runs/1/job/9)",
		Text:       "details",
		Status:     StatusCompleted,
		Conclusion: ConclusionFailure,
	}, out)

	out = PolicyCheck("stacks/prod/vpc", waivedCheck(), "details")
	assert.Equal(t, ConclusionNeutral, out.Conclusion, "a branch protection rule that requires the check accepts a waived failure")
	assert.Equal(t, "Waived by alice: fail: 1 violation", out.Title)
	assert.Equal(t, "Verdict of the `policy` check on `stacks/prod/vpc`: **fail**. [Details](https://github.com/acme/infra/actions/runs/1/job/9)\n\n"+
		"**Waived by @alice** with `stackorder waive`, so the apply gate treats this verdict as passing for this plan; "+
		"a new plan of the stack has to be waived again if the check still fails.\n\n> Temporary rule for the migration, removed in SEC-7.", out.Summary)
	assert.Equal(t, "details", out.Text, "the verdict's details stay as the hook reported them")

	for status, want := range map[v1.CheckStatus]string{v1.CheckPass: ConclusionSuccess, v1.CheckWarn: ConclusionNeutral} {
		c := waivedCheck()
		c.Status = status
		out := PolicyCheck("stacks/prod/vpc", c, "")
		assert.Equal(t, want, out.Conclusion, status)
		assert.NotContains(t, out.Title, "Waived", "only a failed verdict is waived")
	}
}

func TestStickyListsWaivedChecks(t *testing.T) {
	stacks := plannedStacks()
	stacks[0].Checks = []v1.Check{waivedCheck(), {Name: "cost", Status: v1.CheckFail, Summary: "over budget", UpdatedAt: t0}}
	noReason := waivedCheck()
	noReason.Name, noReason.Summary, noReason.Waiver.Reason = "conftest", "", ""
	stacks[1].Checks = []v1.Check{noReason}

	out := StickyComment(baseRun(v1.RunPlanned, stacks...), testOpts)
	assert.Contains(t, out, "**Waived checks**\n\nThe owners of these checks accepted their failed verdicts for this plan with `stackorder waive`, "+
		"so the apply gate treats them as passing. A new plan of a stack, or a new verdict of its check, has to be waived again if it still fails.\n\n"+
		"- `policy` on `"+stacks[0].Key+"`, waived by @alice (1 violation): Temporary rule for the migration, removed in SEC-7.\n"+
		"- `conftest` on `"+stacks[1].Key+"`, waived by @alice\n\n")
	assert.NotContains(t, out, "`cost` on", "a failed verdict nobody waived is not listed")

	assert.NotContains(t, StickyComment(baseRun(v1.RunSuperseded, stacks...), testOpts), "Waived checks")
	assert.NotContains(t, StickyComment(baseRun(v1.RunPlanned, plannedStacks()...), testOpts), "Waived checks")
}

func TestWaiveReply(t *testing.T) {
	assert.Equal(t, "**`policy` waived** by @alice on `stacks/a`, `stacks/b` at `3333333`. The apply gate treats these failed verdicts as passing until the stacks are planned again or the check reports a new verdict.\n\n"+
		"The failed `policy` verdict of `stacks/c` at `3333333` was already waived.\n\n"+
		"The `policy` verdict of `stacks/d` changed while it was being waived, so it is not waived; review the new verdict and comment the command again.\n\n"+
		"The `policy` verdict of `stacks/e` is not waived: Stackorder hit an error recording the waiver, and the server log has the details. Comment the command again.\n\n"+
		"Whether the `policy` verdict of `stacks/f` is waived could not be confirmed: the verdict changed or another command waived it while this one was being recorded, and Stackorder hit an error reading it back. Comment the command again.\n\n"+
		"The `policy` check run of `stacks/b` could not be updated on GitHub, so it may still show the failure; comment the command again to show the waiver there.\n",
		WaiveReply("policy", "3333333", "alice", WaiveResult{Waived: []string{"stacks/a", "stacks/b"}, Already: []string{"stacks/c"},
			Changed: []string{"stacks/d"}, Failed: []string{"stacks/e"}, Unconfirmed: []string{"stacks/f"}, Unshown: []string{"stacks/b"}}))
	assert.Equal(t, "The `policy` verdict of `stacks/d` changed while it was being waived, so it is not waived; review the new verdict and comment the command again.\n",
		WaiveReply("policy", "3333333", "alice", WaiveResult{Changed: []string{"stacks/d"}}))
}
