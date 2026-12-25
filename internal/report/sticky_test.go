package report

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func TestStickyCommentGolden(t *testing.T) {
	for name, tc := range stickyCases() {
		t.Run(name, func(t *testing.T) {
			golden(t, name, StickyComment(tc.run, tc.opts))
		})
	}
}

func TestStickyCommentBudget(t *testing.T) {
	tests := []struct {
		name        string
		stacks      int
		textBytes   int
		wantDetails int
		wantOmitted bool
	}{
		{name: "20 stacks with 300 KB plans each", stacks: 20, textBytes: 300 << 10, wantDetails: 20},
		{name: "3 stacks share the budget", stacks: 3, textBytes: 256 << 10, wantDetails: 3},
		{name: "200 stacks drop late plans", stacks: 200, textBytes: 50 << 10, wantOmitted: true},
		{name: "2000 stacks trim the table", stacks: 2000, textBytes: 1 << 10, wantOmitted: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := hugeRun(tt.stacks, tt.textBytes)
			out := StickyComment(run, testOpts)
			require.LessOrEqual(t, len(out), MaxComment)
			require.LessOrEqual(t, utf8.RuneCountInString(out), MaxComment)
			assert.True(t, strings.HasPrefix(out, Marker+"\n"))
			assert.True(t, strings.HasSuffix(out, "</sub>\n"), "footer must survive the budget")
			details := strings.Count(out, "<details>")
			assert.Equal(t, details, strings.Count(out, "</details>"))
			if tt.wantDetails > 0 {
				assert.Equal(t, tt.wantDetails, details)
				assert.Equal(t, tt.wantDetails, strings.Count(out, TruncationNote))
			}
			if tt.wantOmitted {
				assert.Contains(t, out, "is not shown, to stay within GitHub's comment size limit")
			}
			assert.Greater(t, len(out), MaxComment*9/10, "the budget should be used, not wasted")
		})
	}
}

func TestStickyCommentPathologicalInputs(t *testing.T) {
	run := hugeRun(50, 10<<10)
	run.Stacks[0].Key = strings.Repeat("stacks/very-long-directory-name/", 2000)
	for range 500 {
		run.Warnings = append(run.Warnings, strings.Repeat("warning text ", 200))
	}
	o := testOpts
	for i := range 500 {
		o.Locks = append(o.Locks, v1.LockInfo{StackKey: fmt.Sprintf("stacks/prod/service-%02d", i), RunID: "r", PRNumber: 7})
		o.PendingApprovals = append(o.PendingApprovals, Approval{Environment: fmt.Sprintf("env-%03d", i), URL: "https://github.com/acme/infra/actions/runs/1"})
		o.Applies = append(o.Applies, ApplyRef{Run: applyRun(v1.RunApplied), CommentURL: fmt.Sprintf("https://github.com/acme/infra/pull/42#issuecomment-%d", i)})
	}
	out := StickyComment(run, o)
	assert.LessOrEqual(t, len(out), MaxComment)
	assert.True(t, strings.HasPrefix(out, Marker+"\n"))
	assert.Contains(t, out, "#issuecomment-19)\n- … and 480 more\n")
}

func TestMarkerIsAlwaysTheFirstLine(t *testing.T) {
	for name, tc := range stickyCases() {
		t.Run(name, func(t *testing.T) {
			first, _, _ := strings.Cut(StickyComment(tc.run, tc.opts), "\n")
			assert.Equal(t, Marker, first)
		})
	}
	first, _, _ := strings.Cut(StickyComment(v1.Run{}, Options{}), "\n")
	assert.Equal(t, Marker, first)
}

func TestStickyCommentIsOrderIndependent(t *testing.T) {
	run := baseRun(v1.RunPlanned, plannedStacks()...)
	reversed := run
	reversed.Stacks = nil
	for i := len(run.Stacks) - 1; i >= 0; i-- {
		reversed.Stacks = append(reversed.Stacks, run.Stacks[i])
	}
	assert.Equal(t, StickyComment(run, testOpts), StickyComment(reversed, testOpts))
}

func TestSummaryModeNeverLeaksPlanText(t *testing.T) {
	rs := stack("stacks/prod/secrets", "production", 0, 1, withSummary(1, 0, 0, 0),
		withAddrs([]string{"aws_secretsmanager_secret.db"}, nil, nil, nil),
		withText("password = \"hunter2\"\n"),
		func(rs *v1.RunStack) { rs.PlanOutput = string(v1.PlanOutputSummary) })
	run := baseRun(v1.RunPlanned, rs)
	for name, out := range map[string]string{
		"sticky":  StickyComment(run, testOpts),
		"check":   checkDump(StackCheck(run, rs, testOpts)),
		"rollup":  checkDump(RollupCheck(run, testOpts)),
		"applied": checkDump(StackCheck(run, func() v1.RunStack { r := rs; r.Status = v1.StackApplied; return r }(), testOpts)),
	} {
		assert.NotContains(t, out, "hunter2", name)
	}
	assert.Contains(t, StickyComment(run, testOpts), "`aws_secretsmanager_secret.db`")
}

func TestStickyShowsAddressesWithoutPlanText(t *testing.T) {
	rs := stack("stacks/a", "default", 0, 1, withSummary(1, 0, 0, 0), withAddrs([]string{"aws_s3_bucket.logs"}, nil, nil, nil))
	out := StickyComment(baseRun(v1.RunPlanned, rs), Options{})
	assert.Contains(t, out, "<details><summary><code>stacks/a</code>: planned, 1 to add, 0 to change, 0 to destroy</summary>\n\n**To add (1)**\n\n- `aws_s3_bucket.logs`\n\n</details>\n")
	assert.NotContains(t, out, "Plan output is set to `summary`")
}

func TestStickyShowsAForgetOnlyStack(t *testing.T) {
	text := "  # aws_cloudwatch_log_group.old will no longer be managed by Terraform, but will not be destroyed\n"
	rs := stack("stacks/a", "default", 0, 1, withForgotten("aws_cloudwatch_log_group.old"), withText(text))
	out := StickyComment(baseRun(v1.RunPlanned, rs), Options{})
	assert.Contains(t, out, "<code>stacks/a</code>: planned, 0 to add, 0 to change, 0 to destroy, 1 to forget</summary>")
	assert.Contains(t, out, text)
	assert.Contains(t, out, "0 to add, 0 to change, 0 to destroy, 1 to forget.")

	rs.PlanText, rs.PlanOutput = "", string(v1.PlanOutputSummary)
	out = StickyComment(baseRun(v1.RunPlanned, rs), Options{})
	assert.Contains(t, out, "**To forget (1)**\n\n- `aws_cloudwatch_log_group.old`\n")

	applied := stack("stacks/a", "default", 0, 1, withForgotten("aws_cloudwatch_log_group.old"), withStatus(v1.StackApplied))
	out = StickyComment(applyRun(v1.RunApplied, applied), Options{})
	assert.Contains(t, out, "**Forgotten (1)**\n\n- `aws_cloudwatch_log_group.old`\n")
	assert.Contains(t, out, "0 added, 0 changed, 0 destroyed, 1 forgotten")
}

func TestStickyDetailsSkipEmptySummaryMode(t *testing.T) {
	rs := stack("stacks/a", "default", 0, 1, withSummary(1, 0, 0, 0), func(rs *v1.RunStack) { rs.PlanOutput = string(v1.PlanOutputSummary) })
	out := StickyComment(baseRun(v1.RunPlanned, rs), Options{})
	assert.NotContains(t, out, "<details>")
}

func TestStickySafetyNetKeepsTheLimit(t *testing.T) {
	o := Options{}
	for i := range maxListItems {
		o.PendingApprovals = append(o.PendingApprovals, Approval{Environment: string(rune('a' + i)), URL: "https://example.com/" + strings.Repeat("x", 5000)})
	}
	out := StickyComment(hugeRun(5, 1<<10), o)
	assert.LessOrEqual(t, len(out), MaxComment)
	assert.True(t, strings.HasPrefix(out, Marker+"\n"))
	assert.True(t, strings.HasSuffix(out, TruncationNote+"\n"))
}

func TestStickyFailedRunWithoutFailedStack(t *testing.T) {
	out := StickyComment(baseRun(v1.RunFailed, stack("stacks/a", "", 0, 0, withSummary(0, 0, 0, 0))), Options{})
	assert.Contains(t, out, "1 stack in 3 waves: no changes.\n\nThe run failed although no stack reported a failure; see the run details.\n")
}

func BenchmarkStickyComment(b *testing.B) {
	for _, n := range []int{300, 3000, 10000} {
		run := hugeRun(n, 2<<10)
		b.Run(fmt.Sprintf("%d stacks", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = StickyComment(run, testOpts)
			}
		})
	}
}

func TestStickyShowsStacksPlannedAgain(t *testing.T) {
	reviewed := stack("stacks/prod/eks", "default", 1, 0, withSummary(0, 0, 0, 0))
	replanned := stack("stacks/prod/eks", "default", 1, 0, withSummary(0, 1, 0, 0), func(rs *v1.RunStack) {
		rs.Status = v1.StackFailed
		rs.ReplanAfter = []string{"stacks/prod/vpc"}
		rs.PlanText = "  # aws_eks_node_group.main will be updated in-place"
	})
	out := StickyComment(baseRun(v1.RunPlanned, reviewed), Options{Replanned: []v1.RunStack{replanned}})
	assert.Contains(t, out, "**Planned again**\n\nThese stacks were planned again after earlier stacks of the apply changed outputs.")
	assert.Contains(t, out, "<details><summary><code>stacks/prod/eks</code>: planned again after stacks/prod/vpc applied, 0 to add, 1 to change, 0 to destroy</summary>")
	assert.Contains(t, out, "aws_eks_node_group.main will be updated in-place")

	assert.Contains(t, out, "Comment `stackorder plan` to review the new plans, then `stackorder apply`.")

	merged := StickyComment(baseRun(v1.RunPlanned, reviewed), Options{Replanned: []v1.RunStack{replanned}, ReplannedOnMerge: true})
	assert.NotContains(t, merged, "Comment `stackorder plan`", "a merged pull request can no longer plan or apply")
	assert.Contains(t, merged, "apply every stack the apply did not finish, wave by wave, with a manual run from the default branch, `stackorder apply --local --stack <stack>`.",
		"a refusal stops every later wave, not only the refused stack's dependents")

	assert.NotContains(t, StickyComment(baseRun(v1.RunPlanned, reviewed), Options{}), "Planned again")

	unrefreshed := replanned
	unrefreshed.NoRefresh = true
	out = StickyComment(baseRun(v1.RunPlanned, reviewed), Options{Replanned: []v1.RunStack{unrefreshed}})
	assert.Contains(t, out, "<code>stacks/prod/eks</code>: planned again without refresh after stacks/prod/vpc applied, 0 to add, 1 to change, 0 to destroy</summary>")
	assert.NotContains(t, out, "**Planned without refresh:**", "the reviewed plan refreshed, so only the new plan is marked")

	replanned.PlanOutput = string(v1.PlanOutputSummary)
	replanned.Summary.Changed = []string{"aws_eks_node_group.main"}
	out = StickyComment(baseRun(v1.RunPlanned, reviewed), Options{Replanned: []v1.RunStack{replanned}})
	assert.NotContains(t, out, "will be updated in-place", "plan text is never shown for plan_output: summary")
	assert.Contains(t, out, "- `aws_eks_node_group.main`")
}

func TestStickyShowsANewPlanTheSummaryDoesNotCount(t *testing.T) {
	reviewed := stack("stacks/prod/eks", "default", 1, 0, withSummary(0, 0, 0, 0))
	forget := stack("stacks/prod/eks", "default", 1, 0, withSummary(0, 0, 0, 0), func(rs *v1.RunStack) {
		rs.Status = v1.StackFailed
		rs.ReplanAfter = []string{"stacks/prod/vpc"}
		rs.PlanOutput = string(v1.PlanOutputSummary)
	})
	out := StickyComment(baseRun(v1.RunPlanned, reviewed), Options{Replanned: []v1.RunStack{forget}})
	assert.Contains(t, out, "<code>stacks/prod/eks</code>: planned again after stacks/prod/vpc applied, with changes the counts leave out, such as an action invocation or a deferred change</summary>")
	assert.NotContains(t, out, "applied, no changes", "a refused new plan is never shown as empty")
	assert.Contains(t, out, "only resource addresses are shown")
}
