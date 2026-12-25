package report

import (
	"sort"
	"strings"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func breakGlassSection(run v1.Run) string {
	bg := run.BreakGlass
	if bg == nil {
		return ""
	}
	sorted := make([]GateFailure, len(bg.Overridden))
	for i, f := range bg.Overridden {
		sorted[i] = GateFailure{Layer: f.Layer, Name: f.Name, Reason: f.Reason, Stacks: f.Stacks}
	}
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Layer < sorted[j].Layer })
	var b strings.Builder
	b.WriteString("**Break-glass apply.** " + mention(run.RequestedBy) + " started this apply with " + code("stackorder break-glass") +
		" past the apply gate failures below, and the audit log records it as " + code("break_glass_apply") + ".\n\n")
	b.WriteString("> " + Escape(clip(strings.TrimSpace(bg.Reason), 2*maxItemBytes)) + "\n\n")
	b.WriteString("Overridden:\n\n")
	for i, f := range sorted {
		if i == maxListItems {
			b.WriteString("- … and " + plural(len(sorted)-i, "more failure") + "\n")
			break
		}
		b.WriteString("- " + gateBullet(f) + "\n")
	}
	b.WriteString("\nThe requester's authorization, the pull request's state, its plans for the head commit and the locks were still checked. GitHub environment reviewers and the cloud trust policy still gate the apply job itself.\n\n")
	return b.String()
}
