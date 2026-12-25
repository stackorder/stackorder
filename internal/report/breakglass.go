package report

import (
	"sort"
	"strings"

	v1 "github.com/stackorder/stackorder/api/v1"
)

// BreakGlassApply describes an apply started with "stackorder break-glass".
type BreakGlassApply struct {
	Command    string
	Requester  string
	Reason     string
	Overridden []GateFailure
	Run        v1.Run
}

// BreakGlassComment renders the pull request comment that announces a break-glass apply.
func BreakGlassComment(a BreakGlassApply, o Options) string {
	sorted := append([]GateFailure(nil), a.Overridden...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Layer < sorted[j].Layer })
	var b strings.Builder
	b.WriteString("**Break-glass apply.** " + mention(a.Requester) + " started " + link("this apply", o.runIDURL(a.Run.ID)) + " with " + code(a.Command) +
		" past the apply gate failures below, and the audit log records it as " + code("break_glass_apply") + ".\n\n")
	b.WriteString("> " + Escape(clip(strings.TrimSpace(a.Reason), 2*maxItemBytes)) + "\n\n")
	b.WriteString("Overridden:\n\n")
	for i, f := range sorted {
		if i == maxListItems {
			b.WriteString("- … and " + plural(len(sorted)-i, "more failure") + "\n")
			break
		}
		b.WriteString("- " + gateBullet(f) + "\n")
	}
	b.WriteString("\nThe requester's authorization, the pull request's state, its plans for the head commit and the locks were still checked. GitHub environment reviewers and the cloud trust policy still gate the apply job itself.\n")
	return b.String()
}
