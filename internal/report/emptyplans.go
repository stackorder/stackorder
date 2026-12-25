package report

import "strings"

const emptyPlansTitle = "Nothing to apply: every plan is empty"

func EmptyPlansCheck(out CheckOutput) CheckOutput {
	if out.Status != StatusCompleted || out.Conclusion != ConclusionSuccess {
		return out
	}
	out.Title = emptyPlansTitle
	out.Summary = emptyPlansNote + "\n\n" + strings.TrimLeft(out.Summary, "\n")
	return out.capped()
}

const emptyPlansNote = "**Nothing to apply:** every affected stack plans no changes, and `apply.skip_empty_plans` treats an empty plan as nothing to apply, " +
	"so this check passes without an apply. Applying an empty plan could still write refreshed attributes to state; that waits for the next apply that changes the stack."

func ApplyAwaitedCheck() CheckOutput {
	out := completed("Not applied: the plans of the head commit are no longer all empty", ConclusionActionRequired)
	out.Summary = "The newest plans of the head commit change infrastructure, or a named check on them failed, so `apply.skip_empty_plans` no longer passes this check without an apply. " +
		"Comment `stackorder apply` once the gate allows it."
	return out
}
