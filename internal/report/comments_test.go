package report

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/command"
)

func TestCommentsGolden(t *testing.T) {
	failures := []GateFailure{
		{Layer: LayerLocks, Reason: "`stacks/prod/eks` is locked by #17.", Stacks: []string{"stacks/prod/eks"}},
		{Layer: LayerAuthorization, Reason: "@bob is not an active member of `acme/platform-prod`, required by `apply.allowed_teams`.", Stacks: []string{"stacks/prod/vpc", "stacks/prod/eks"}},
		{Layer: LayerApprovals, Name: "four eyes", Reason: "The apply was requested by the pull request author; `apply.four_eyes` requires someone else."},
		{Layer: LayerPlans, Reason: "No plan for the head commit `3f9a2c1`; the last plan is for `0a1b2c3`.\nPush again or comment `stackorder plan`.", Stacks: []string{"stacks/prod/apps:blue"}},
	}
	locks := []v1.LockInfo{
		{StackKey: "stacks/prod/vpc", RunID: runID, PRNumber: 42, TakenAt: t0, Reason: "apply"},
		{StackKey: "stacks/prod/eks", RunID: runID, PRNumber: 42, TakenAt: t0},
	}
	applied := plannedStacks()
	for i := range applied {
		applied[i].Status = v1.StackApplied
	}
	applied[1].Status = v1.StackNoop
	appliedRun := applyRun(v1.RunApplied, applied...)
	quietRun := applyRun(v1.RunApplied,
		stack("stacks/prod/vpc", "production", 0, 201, withStatus(v1.StackNoop), withSummary(0, 0, 0, 0)),
		stack("stacks/prod/dns", "production", 1, 202, withStatus(v1.StackNoop), withSummary(0, 0, 0, 0)))
	quietRun.Waves = 2
	subsetRun := applyRun(v1.RunApplied,
		stack("stacks/prod/vpc", "production", 0, 201, withStatus(v1.StackApplied), withSummary(1, 0, 0, 0)),
		stack("stacks/prod/eks", "production", 1, 0, withStatus(v1.StackSkipped), withSummary(0, 2, 0, 0)))
	subsetRun.Waves = 2
	closedRun := applyRun(v1.RunFailed,
		stack("stacks/prod/vpc", "production", 0, 201, withStatus(v1.StackApplied), withSummary(1, 0, 0, 0)),
		stack("stacks/prod/dns", "production", 0, 202, withStatus(v1.StackFailed)),
		stack("stacks/prod/eks", "production", 1, 0, withSummary(0, 2, 0, 0)),
		stack("stacks/prod/apps", "production", 2, 0, withSummary(3, 0, 0, 0)),
		stack("stacks/prod/records", "production", 1, 0, withStatus(v1.StackBlocked)),
		stack("stacks/prod/jobs", "production", 0, 0, withStatus(v1.StackSkipped)),
		stack("stacks/prod/cdn", "production", 0, 0, withStatus(v1.StackNoop), withSummary(0, 0, 0, 0)))
	closedRun.Waves = 3
	unreachedRun := applyRun(v1.RunFailed, stack("stacks/prod/vpc", "production", 0, 0, withSummary(1, 0, 0, 0)))
	unlockRefusals := []GateFailure{
		{Layer: LayerAuthorization, Stacks: []string{"stacks/prod/eks"}, Reason: "alice is not an active member of `acme/platform-prod`, which apply.allowed_teams requires"},
		{Layer: LayerAuthorization, Stacks: []string{"stacks/prod/apps", "stacks/prod/dns"}, Reason: "alice is not an active member of `acme/platform`, which apply.allowed_teams requires"},
	}
	tests := map[string]string{
		"applied":                AppliedComment(ApplyRef{Run: appliedRun, CommentURL: "https://github.com/acme/infra/pull/42#issuecomment-9001"}, false, testOpts),
		"applied_no_changes":     AppliedComment(ApplyRef{Run: quietRun}, true, testOpts),
		"applied_subset":         AppliedComment(ApplyRef{Run: subsetRun}, false, Options{}),
		"refusal":                RefusalComment("stackorder apply", failures, testOpts),
		"refusal_no_reasons":     RefusalComment("stackorder apply stacks/prod/vpc", nil, testOpts),
		"lock_warning":           LockWarningComment(locks, nil, testOpts),
		"lock_warning_none":      LockWarningComment(nil, nil, testOpts),
		"lock_warning_unapplied": LockWarningComment(nil, locks, testOpts),
		"lock_warning_mixed":     LockWarningComment(locks[:1], locks[1:], testOpts),
		"lock_warning_unnamable": LockWarningComment(nil, []v1.LockInfo{{StackKey: "stacks/a,b", RunID: runID, PRNumber: 42, TakenAt: t0}}, testOpts),
		"closed_apply":           ClosedApplyComment(ClosedApply{Run: closedRun, Locks: locks[:1], Reached: []string{"stacks/prod/vpc"}, CommentURL: "https://github.com/acme/infra/pull/42#issuecomment-9001"}, testOpts),
		"closed_apply_unlocked":  ClosedApplyComment(ClosedApply{Run: unreachedRun}, Options{}),
		"closed_apply_reached":   ClosedApplyComment(ClosedApply{Run: closedRun, Reached: []string{"stacks/prod/vpc", "stacks/prod/eks"}}, Options{}),
		"closed_apply_unreached": ClosedApplyComment(ClosedApply{Run: closedRun, Locks: locks, Reached: []string{"stacks/prod/vpc"}}, testOpts),
		"unlocked":               UnlockedComment(locks, "alice"),
		"unlocked_none":          UnlockedComment(nil, "alice"),
		"unlock_reply":           UnlockReplyComment(locks[:1], unlockRefusals, "alice"),
		"unlock_reply_refused":   UnlockReplyComment(nil, unlockRefusals[:1], "alice"),
	}
	for name, got := range tests {
		t.Run(name, func(t *testing.T) {
			golden(t, name, got)
		})
	}
}

func TestRenderedCommentsNeverParseAsCommands(t *testing.T) {
	cases := stickyCases()
	runCases := runCommentCases()
	bodies := make([]string, 0, len(cases)+len(runCases)+6)
	for _, tc := range cases {
		bodies = append(bodies, StickyComment(tc.run, tc.opts))
	}
	for _, tc := range runCases {
		bodies = append(bodies, RunComment(tc.run, tc.opts))
	}
	locks := []v1.LockInfo{{StackKey: "stacks/a", RunID: runID, PRNumber: 1}}
	bodies = append(bodies,
		RefusalComment("stackorder apply", []GateFailure{{Layer: 9, Reason: "custom"}}, testOpts),
		LockWarningComment(locks, locks, testOpts),
		ClosedApplyComment(ClosedApply{Run: applyRun(v1.RunFailed, plannedStacks()...), Locks: locks}, testOpts),
		UnlockedComment(locks, "someone[bot]"),
		UnlockReplyComment(nil, []GateFailure{{Layer: LayerAuthorization, Stacks: []string{"stacks/prod/vpc"}, Reason: "nope"}}, "someone[bot]"),
		UnconfirmedNote(""),
		AppliedComment(ApplyRef{Run: applyRun(v1.RunApplied, plannedStacks()...), CommentURL: "https://github.com/acme/infra/pull/42#issuecomment-9001"}, false, testOpts),
	)
	for i, body := range bodies {
		_, ok := command.Parse(body)
		assert.False(t, ok, "body %d parses as a command:\n%s", i, body)
	}
}

func TestMention(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"alice", "@alice"},
		{"dependabot[bot]", "@dependabot[bot]"},
		{"api-key:ci", "api-key:ci"},
		{"[bot]", `\[bot\]`},
		{"a b", "a b"},
		{strings.Repeat("x", 65), strings.Repeat("x", 65)},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			assert.Equal(t, tt.want, mention(tt.in))
		})
	}
	assert.Equal(t, "Released 1 orchestration lock:\n\n- `stack-id`\n\nThe S3 state locks are untouched; release them separately if a runner died mid-apply.\n",
		UnlockedComment([]v1.LockInfo{{StackID: "stack-id"}}, ""))
}

func TestLayerName(t *testing.T) {
	for layer := LayerAuthorization; layer <= LayerLocks; layer++ {
		assert.NotEmpty(t, LayerName(layer))
	}
	assert.Empty(t, LayerName(0))
}

func TestBreakGlassSectionLimitsItsFailures(t *testing.T) {
	run := breakGlassRun()
	run.BreakGlass.Overridden = make([]v1.GateFailure, 23)
	for i := range run.BreakGlass.Overridden {
		run.BreakGlass.Overridden[i] = v1.GateFailure{Layer: LayerChecks, Reason: fmt.Sprintf("check `c%d` failed", i)}
	}
	out := RunComment(run, Options{})
	assert.Contains(t, out, "- … and 3 more failures\n")
	assert.Contains(t, out, "@alice started this apply with `stackorder break-glass`")
	assert.NotContains(t, out, "@acme", "the reason mentions nobody")
}

func TestOnlyABreakGlassRunCommentAnnouncesIt(t *testing.T) {
	for name, tc := range runCommentCases() {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.run.BreakGlass != nil, strings.Contains(RunComment(tc.run, tc.opts), "**Break-glass apply.**"))
		})
	}
}

func TestGateFailureLimits(t *testing.T) {
	failures := make([]GateFailure, 0, 25)
	keys := make([]string, 30)
	for i := range keys {
		keys[i] = fmt.Sprintf("stacks/s%02d", i)
	}
	for i := range 25 {
		failures = append(failures, GateFailure{Layer: i%5 + 1, Reason: "reason\nwith a newline", Stacks: keys})
	}
	out := RefusalComment("stackorder apply", failures, Options{})
	assert.Contains(t, out, "- … and 5 more\n")
	assert.Contains(t, out, "and 10 more)")
	assert.Contains(t, out, ": reason with a newline")
	assert.Contains(t, out, "- **Layer 1, authorization** (")
}
