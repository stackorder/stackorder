package report

import (
	"sort"
	"strings"

	v1 "github.com/stackorder/stackorder/api/v1"
)

// PolicyCheck renders the check run of a named check's verdict on the stack
// key. A waived failure concludes neutral, so a branch protection rule that
// requires the check accepts it, and names who waived it and why.
func PolicyCheck(key string, c v1.Check, details string) CheckOutput {
	conclusion := ConclusionSuccess
	switch c.Status {
	case v1.CheckFail:
		conclusion = ConclusionFailure
	case v1.CheckWarn:
		conclusion = ConclusionNeutral
	}
	title := string(c.Status)
	if c.Summary != "" {
		title += ": " + c.Summary
	}
	summary := "Verdict of the `" + Escape(c.Name) + "` check on `" + Escape(key) + "`: **" + string(c.Status) + "**."
	if c.DetailsURL != "" {
		summary += " [Details](" + c.DetailsURL + ")"
	}
	if w := c.Waiver; w != nil && c.Status == v1.CheckFail {
		conclusion = ConclusionNeutral
		title = "Waived by " + w.WaivedBy + ": " + title
		summary += "\n\n" + waiverNote(*w)
	}
	return CheckOutput{Title: title, Summary: summary, Text: details, Status: StatusCompleted, Conclusion: conclusion}
}

func waiverNote(w v1.CheckWaiver) string {
	note := "**Waived by " + mention(w.WaivedBy) + "** with `stackorder waive`, so the apply gate treats this verdict as passing for this plan; " +
		"a new plan of the stack has to be waived again if the check still fails."
	if w.Reason != "" {
		note += "\n\n> " + Escape(clip(oneLine(w.Reason), maxItemBytes))
	}
	return note
}

func checkStatusCell(c v1.Check) string {
	if c.Waiver == nil || c.Status != v1.CheckFail {
		return Escape(string(c.Status))
	}
	return Escape(string(c.Status)) + ", waived by " + mention(c.Waiver.WaivedBy)
}

func checkSummaryCell(c v1.Check) string {
	cell := Escape(clip(c.Summary, maxItemBytes))
	if c.Waiver == nil || c.Status != v1.CheckFail || c.Waiver.Reason == "" {
		return cell
	}
	reason := "Waiver: " + Escape(clip(oneLine(c.Waiver.Reason), maxItemBytes))
	if cell == "" {
		return reason
	}
	return cell + "<br>" + reason
}

func waivedSection(run v1.Run, stacks []v1.RunStack) string {
	if run.Status == v1.RunSuperseded || phaseOf(run) != phasePlan {
		return ""
	}
	var items []string
	for _, rs := range stacks {
		checks := append([]v1.Check(nil), rs.Checks...)
		sort.SliceStable(checks, func(i, j int) bool { return checks[i].Name < checks[j].Name })
		for _, c := range checks {
			if c.Waiver == nil || c.Status != v1.CheckFail {
				continue
			}
			item := code(c.Name) + " on " + code(rs.Key) + ", waived by " + mention(c.Waiver.WaivedBy)
			if c.Summary != "" {
				item += " (" + Escape(clip(oneLine(c.Summary), maxItemBytes)) + ")"
			}
			if c.Waiver.Reason != "" {
				item += ": " + Escape(clip(oneLine(c.Waiver.Reason), maxItemBytes))
			}
			items = append(items, item)
		}
	}
	if len(items) == 0 {
		return ""
	}
	return "**Waived checks**\n\nThe owners of these checks accepted their failed verdicts for this plan with " + code("stackorder waive") +
		", so the apply gate treats them as passing. A new plan of a stack, or a new verdict of its check, has to be waived again if it still fails.\n\n" +
		bulletList(items, maxListItems) + "\n"
}

// WaiveResult sorts the stacks a "stackorder waive" command named by what
// became of their verdicts.
type WaiveResult struct {
	// Waived lists the stacks whose verdict the command waived.
	Waived []string
	// Already lists the stacks whose verdict was waived before.
	Already []string
	// Changed lists the stacks whose verdict changed before it could be waived.
	Changed []string
	// Failed lists the stacks whose waiver could not be recorded.
	Failed []string
	// Unconfirmed lists the stacks whose verdict could not be read back after
	// it changed or another command waived it.
	Unconfirmed []string
	// Unshown lists the waived stacks whose check run GitHub did not update.
	Unshown []string
}

// WaiveReply renders the reply to "stackorder waive <check>" by login on the
// head commit sha.
func WaiveReply(check, sha, login string, r WaiveResult) string {
	var b strings.Builder
	name := code(check)
	para := func(text string) {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(text + "\n")
	}
	if len(r.Waived) > 0 {
		para("**" + name + " waived** by " + mention(login) + " on " + codeList(r.Waived, maxListItems) + " at " + code(sha) +
			". The apply gate treats these failed verdicts as passing until the stacks are planned again or the check reports a new verdict.")
	}
	if len(r.Already) > 0 {
		para("The failed " + name + " verdict of " + codeList(r.Already, maxListItems) + " at " + code(sha) + " was already waived.")
	}
	if len(r.Changed) > 0 {
		para("The " + name + " verdict of " + codeList(r.Changed, maxListItems) + " changed while it was being waived, so it is not waived; " +
			"review the new verdict and comment the command again.")
	}
	if len(r.Failed) > 0 {
		para("The " + name + " verdict of " + codeList(r.Failed, maxListItems) + " is not waived: Stackorder hit an error recording the waiver, " +
			"and the server log has the details. Comment the command again.")
	}
	if len(r.Unconfirmed) > 0 {
		para("Whether the " + name + " verdict of " + codeList(r.Unconfirmed, maxListItems) + " is waived could not be confirmed: " +
			"the verdict changed or another command waived it while this one was being recorded, and Stackorder hit an error reading it back. Comment the command again.")
	}
	if len(r.Unshown) > 0 {
		para("The " + name + " check run of " + codeList(r.Unshown, maxListItems) + " could not be updated on GitHub, so it may still show the failure; " +
			"comment the command again to show the waiver there.")
	}
	return b.String()
}
