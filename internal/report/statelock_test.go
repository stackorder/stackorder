package report

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	v1 "github.com/stackorder/stackorder/api/v1"
)

const holderRunID = "0d1e2f3a-4b5c-4d6e-8f7a-9b0c1d2e3f4a"

func heldLock(tool v1.Tool) *v1.StateLockInfo {
	created := time.Date(2026, 12, 1, 10, 15, 2, 0, time.UTC)
	return &v1.StateLockInfo{
		ID: "5f1c0d2e-8a4b", Path: "acme-state/prod/vpc.tfstate", Operation: "OperationTypePlan", Who: "runner@fv-az1234-567",
		Version: "1.10.5", Created: &created, Tool: tool,
		Holder: &v1.StateLockHolder{RunID: holderRunID, Mode: v1.ModePlan, Status: v1.StackUnknown, JobURL: jobBase + "99"},
	}
}

func withStateLock(l *v1.StateLockInfo) stackOpt {
	return func(rs *v1.RunStack) { rs.StateLock = l }
}

func TestStackCheckOfAHeldStateLock(t *testing.T) {
	failed := stack("stacks/prod/vpc", "production", 0, 1, withStatus(v1.StackFailed), withStateLock(heldLock(v1.ToolTofu)))
	failed.ExitCode = intp(1)

	plan := StackCheck(baseRun(v1.RunFailed, failed), failed, testOpts)
	assert.Equal(t, "Plan failed: state lock held", plan.Title)
	assert.Equal(t, ConclusionFailure, plan.Conclusion)
	for _, want := range []string{
		"**State lock held:** the plan of `stacks/prod/vpc` could not take the stack's state lock",
		"- **ID:** `5f1c0d2e-8a4b`\n- **Path:** `acme-state/prod/vpc.tfstate`\n- **Operation:** `OperationTypePlan`\n- **Who:** `runner@fv-az1234-567`\n- **Version:** `1.10.5`\n- **Created:** 2026-12-01 10:15 UTC\n",
		"It was probably taken by the plan job of [run `" + holderRunID + "`](https://stackorder.example.com/runs/" + holderRunID + ") ([job log](" + jobBase + "99)), whose stack is `unknown`",
		"`tofu force-unlock 5f1c0d2e-8a4b` from the stack's directory, initialized with the stack's backend configuration and with its workspace, if it sets one, selected",
		"comment `stackorder plan` to plan again",
		"(" + StateLockHeldURL + ")",
	} {
		assert.Contains(t, plan.Summary, want)
	}
	assert.NotContains(t, plan.Summary, "push a fix", "retrying alone cannot clear a stale lock")

	drift := baseRun(v1.RunFailed, failed)
	drift.Mode = v1.ModeDrift
	out := StackCheck(drift, failed, testOpts)
	assert.Equal(t, "Drift check failed: state lock held", out.Title)
	assert.Contains(t, out.Summary, "nothing was checked")
	assert.NotContains(t, out.Summary, "the output shows why")

	applying := failed
	applying.StateLock = heldLock(v1.ToolTerraform)
	applying.StateLock.Holder = nil
	out = StackCheck(applyRun(v1.RunFailed, applying), applying, testOpts)
	assert.Equal(t, "Apply failed: state lock held", out.Title)
	assert.Contains(t, out.Summary, "`terraform force-unlock 5f1c0d2e-8a4b`")
	assert.Contains(t, out.Summary, "its locks stay held", "an apply still says what happens to the run")
	assert.NotContains(t, out.Summary, "probably taken")

	unknownTool := failed
	unknownTool.StateLock = heldLock("")
	assert.Contains(t, StackCheck(baseRun(v1.RunFailed, unknownTool), unknownTool, testOpts).Summary,
		"`terraform force-unlock 5f1c0d2e-8a4b` or `tofu force-unlock 5f1c0d2e-8a4b`")

	plain := stack("stacks/prod/vpc", "production", 0, 1, withStatus(v1.StackFailed))
	plain.ExitCode = intp(1)
	out = StackCheck(baseRun(v1.RunFailed, plain), plain, testOpts)
	assert.Equal(t, "Plan failed (exit code 1)", out.Title, "a failure without a lock renders as before")
	assert.NotContains(t, out.Summary, "State lock held")
}

func TestStickyCommentOfAHeldStateLock(t *testing.T) {
	failed := stack("stacks/prod/vpc", "production", 0, 1, withStatus(v1.StackFailed), withStateLock(heldLock(v1.ToolTofu)))
	body := StickyComment(baseRun(v1.RunFailed, failed), testOpts)
	assert.Contains(t, body, "<details><summary><code>stacks/prod/vpc</code>: failed (state lock held)</summary>")
	assert.Contains(t, body, "`tofu force-unlock 5f1c0d2e-8a4b`")
	assert.Contains(t, body, "It was probably taken by the plan job of")
}

func TestUnknownNoteDependsOnThePhase(t *testing.T) {
	unknown := stack("stacks/prod/vpc", "production", 0, 1, withStatus(v1.StackUnknown))

	apply := StackCheck(applyRun(v1.RunFailed, unknown), unknown, testOpts).Summary
	assert.Contains(t, apply, "may be partially applied")
	assert.Contains(t, apply, "`stackorder unlock --force-state stacks/prod/vpc`")

	plan := StackCheck(baseRun(v1.RunFailed, unknown), unknown, testOpts).Summary
	assert.NotContains(t, plan, "partially applied")
	assert.NotContains(t, plan, "force-state")
	assert.Contains(t, plan, "A plan applies nothing and holds no orchestration lock")
	assert.Contains(t, plan, "cancelled by a newer push, the stack's state lock may still be held")
	assert.Contains(t, plan, "(https://docs.stackorder.io/operations/troubleshooting#cancelled-job)")

	drift := baseRun(v1.RunFailed, unknown)
	drift.Mode = v1.ModeDrift
	assert.Contains(t, StackCheck(drift, unknown, testOpts).Summary, "A drift check applies nothing")
}

func TestRunCommentOfAHeldStateLock(t *testing.T) {
	lock := heldLock(v1.ToolTerraform)
	lock.Holder.Mode = v1.ModeApply
	failed := stack("stacks/prod/vpc", "production", 0, 1, withStatus(v1.StackFailed), withStateLock(lock))
	other := stack("stacks/prod/eks", "production", 0, 1, withStatus(v1.StackFailed))
	other.ExitCode = intp(1)
	body := RunComment(applyRun(v1.RunFailed, failed, other), testOpts)
	assert.Contains(t, body, "<details><summary><code>stacks/prod/vpc</code>: failed (state lock held)</summary>")
	assert.Contains(t, body, "**State lock held:** the apply of `stacks/prod/vpc` could not take the stack's state lock")
	assert.Contains(t, body, "- **ID:** `5f1c0d2e-8a4b`")
	assert.Contains(t, body, "- **Created:** 2026-12-01 10:15 UTC")
	assert.Contains(t, body, "It was probably taken by the apply job of")
	assert.Contains(t, body, "`terraform force-unlock 5f1c0d2e-8a4b`")
	assert.Contains(t, body, "("+StateLockHeldURL+")")
	assert.NotContains(t, body, "<code>stacks/prod/eks</code>", "a failure without a lock still has no detail")
}

func TestForceUnlockQuotesALockIDTheShellWouldInterpret(t *testing.T) {
	for id, want := range map[string]string{
		"5f1c0d2e-8a4b":             "`tofu force-unlock 5f1c0d2e-8a4b`",
		"$(id)":                     "`tofu force-unlock '$(id)'`",
		"a b;rm -rf ~":              "`tofu force-unlock 'a b;rm -rf ~'`",
		"it's":                      "`tofu force-unlock 'it'\\''s'`",
		"projects/acme/locks/1@v=2": "`tofu force-unlock projects/acme/locks/1@v=2`",
	} {
		assert.Equal(t, want, forceUnlock(v1.StateLockInfo{ID: id, Tool: v1.ToolTofu}), id)
	}
	assert.Equal(t, "``terraform force-unlock '`id`'`` or ``tofu force-unlock '`id`'``",
		forceUnlock(v1.StateLockInfo{ID: "`id`"}))
}
