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
