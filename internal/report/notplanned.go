package report

import (
	"strings"

	"github.com/stackorder/stackorder/internal/command"
)

// AppliedNotPlannedCheck fails out, a "stackorder/apply" roll-up of a pull
// request, when o.AppliedNotPlanned names stacks: merging would leave what
// the pull request applied to them deployed with nothing planning it back.
// A roll-up still running or cancelled keeps its state and gets the note.
func AppliedNotPlannedCheck(out CheckOutput, o Options) CheckOutput {
	keys := o.AppliedNotPlanned
	if len(keys) == 0 {
		return out
	}
	if out.Status == StatusCompleted && out.Conclusion != ConclusionFailure && out.Conclusion != ConclusionCancelled {
		out.Title, out.Conclusion = appliedNotPlannedTitle(keys), ConclusionFailure
	}
	out.Summary = appliedNotPlannedNote(keys) + "\n\n" + strings.TrimLeft(out.Summary, "\n")
	return out.capped()
}

func appliedNotPlannedTitle(keys []string) string {
	if len(keys) == 1 {
		return "Not planned: " + keys[0] + ", which this pull request applied"
	}
	return "Not planned: " + plural(len(keys), "stack") + " this pull request applied"
}

func appliedNotPlannedNote(keys []string) string {
	unlock := code(command.Command{Verb: command.Unlock}.String()) + " with each stack's key"
	if named := (command.Command{Verb: command.Unlock, Stacks: keys}); len(keys) <= maxListItems && named.RoundTrips() {
		unlock = code(named.String())
	}
	them, its, locks := "it", "its", "lock"
	if len(keys) > 1 {
		them, its, locks = "them", "their", "locks"
	}
	return "**Applied but not planned:** this pull request applied " + codeList(keys, maxListItems) +
		", and the plan of the head commit leaves " + them + " out, as when the pull request deletes a stack's directory. " +
		"What is deployed still carries that apply, and merging would leave it there. Restore " + them +
		" so the next push plans " + them + " back, or destroy " + its + " resources and release " + its + " " + locks + " with " + unlock + "."
}

func appliedNotPlannedSection(o Options) string {
	if len(o.AppliedNotPlanned) == 0 {
		return ""
	}
	return appliedNotPlannedNote(o.AppliedNotPlanned) + "\n\n"
}
