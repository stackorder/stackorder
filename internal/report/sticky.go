package report

import (
	"fmt"
	"html"
	"strings"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/command"
)

const minDetailBody = 1024

// StickyComment renders the single pull request comment Stackorder keeps up
// to date for a run. Its first line is always Marker. Plan text is shared
// fairly across stacks and cut at line boundaries so the whole comment stays
// under MaxComment bytes.
func StickyComment(run v1.Run, o Options) string {
	stacks := sortedStacks(run.Stacks)
	head := stickyHead(run, stacks, o) + overtakenSection(run, o) + variantSection(run, stacks) + noRefreshSection(run, stacks) + waivedSection(run, stacks)
	if run.Status != v1.RunSuperseded {
		head += removedSection(o.Removed)
	}
	if run.Status != v1.RunSuperseded && phaseOf(run) == phasePlan {
		head += baseMovedSection(run, o) + appliedNotPlannedSection(o)
	}
	applies := freezeSection(o) + appliesSection(o)
	approvals := approvalsSection(o)
	locks := locksSection(run, o)
	warnings := warningsSection(run.Warnings)
	footer := stickyFooter(o)
	room := MaxComment - len(head) - len(applies) - len(approvals) - len(locks) - len(warnings) - len(footer)
	replanned := replannedSection(o, room/3)
	room -= len(replanned)

	var blocks []block
	if run.Status != v1.RunSuperseded {
		blocks = stickyDetails(stacks, phaseOf(run), o)
	}
	table := ""
	if len(stacks) > 0 {
		tableRoom := room
		if len(blocks) > 0 {
			tableRoom = room / 2
		}
		table = stackTable(run, stacks, o, tableRoom-1, true) + "\n"
	}
	details := renderDetails(blocks, room-len(table))

	out := head + applies + replanned + approvals + locks + table + details + warnings + footer
	if len(out) > MaxComment {
		out, _ = TruncatePlan(out, MaxComment)
	}
	return out
}

func stickyHead(run v1.Run, stacks []v1.RunStack, o Options) string {
	return Marker + "\n" + runHead(Escape(o.name()), run, stacks, o)
}

func runHead(title string, run v1.Run, stacks []v1.RunStack, o Options) string {
	var b strings.Builder
	b.WriteString("### " + title + ": " + runStatusWord(run.Status) + "\n\n")
	b.WriteString(runMetaLine(run, o) + "\n\n")
	p := phaseOf(run)
	t := tallyOf(stacks, p)
	switch run.Status {
	case v1.RunSuperseded:
		b.WriteString(supersededNote(run) + "\n\n")
	case v1.RunPending, v1.RunPlanning, v1.RunApplying, "":
		if len(stacks) == 0 {
			b.WriteString("Waiting for the resolve job to report the affected stacks.\n\n")
			break
		}
		b.WriteString(inProgress(run, t, p).Title + ".\n\n")
	case v1.RunFailed:
		switch {
		case len(stacks) == 0:
			b.WriteString("The run failed before any stack was planned; see the " + code(CheckResolve) + " check.\n\n")
		case t.broken() == 0:
			b.WriteString(aggregateLine(run, stacks, p) + "\n\nThe run failed although no stack reported a failure; see the run details.\n\n")
		default:
			b.WriteString(aggregateLine(run, stacks, p) + "\n\n" + brokenTitle(run, t) + ". " + failedNote(p) + "\n\n")
		}
	case v1.RunUnconfirmed:
		b.WriteString(UnconfirmedNote("") + "\n\n")
		b.WriteString(aggregateLine(run, stacks, p) + "\n\n")
	case v1.RunCancelled:
		b.WriteString(aggregateLine(run, stacks, p) + "\n\n" + cancelledNote(run, p) + "\n\n")
	default:
		b.WriteString(aggregateLine(run, stacks, p) + "\n\n")
	}
	return b.String()
}

func appliesSection(o Options) string {
	if len(o.Applies) == 0 {
		return ""
	}
	items := make([]string, 0, len(o.Applies))
	for _, a := range o.Applies {
		r := a.Run
		item := link(code(shortSHA(r.SHA)), o.commitURL(r.Repo, r.SHA)) + ": " + runStatusWord(r.Status)
		if by := origin(r); by != "" {
			item += ", " + by
		}
		item += "."
		if a.CommentURL != "" {
			item += " " + link("Apply comment", a.CommentURL)
		} else if u := o.runIDURL(r.ID); u != "" {
			item += " " + link("Run details", u)
		}
		items = append(items, item)
	}
	return "**Applies**\n\nThe plans below stay as they were planned. Each apply links its own comment, or its run details when it has no comment.\n\n" + bulletList(items, maxListItems) + "\n"
}

func replannedSection(o Options, room int) string {
	if len(o.Replanned) == 0 {
		return ""
	}
	next := "Comment " + code("stackorder plan") + " to review the new plans, then " + code("stackorder apply") + "."
	if o.ReplannedOnMerge {
		next = "The pull request is merged, and the apply stopped before its later waves, so review each new plan and apply every stack the apply did not finish, wave by wave, with a manual run from the default branch, " +
			code("stackorder apply --local --stack <stack>") + "."
	}
	intro := "**Planned again**\n\nThese stacks were planned again after earlier stacks of the apply changed outputs. " +
		"Their new plans differ from the reviewed ones, so they were not applied. " + next + "\n\n"
	blocks := make([]block, 0, len(o.Replanned))
	for _, rs := range sortedStacks(o.Replanned) {
		blocks = append(blocks, replannedDetail(rs))
	}
	return intro + renderDetails(blocks, room-len(intro))
}

func replannedDetail(rs v1.RunStack) block {
	headline := "planned again after "
	if rs.NoRefresh {
		headline = "planned again without refresh after "
	}
	headline += strings.Join(rs.ReplanAfter, ", ") + " applied"
	switch {
	case rs.Summary == nil:
	case rs.Summary.Empty():
		headline += ", with changes the counts leave out, such as an action invocation or a deferred change"
	default:
		headline += ", " + lowerFirst(SummaryLong(*rs.Summary))
	}
	open := "<details><summary><code>" + html.EscapeString(oneLine(rs.Key)) + "</code>: " + html.EscapeString(oneLine(headline)) + "</summary>\n\n"
	const closing = "\n</details>\n\n"
	switch {
	case summaryMode(rs):
		return block{open: open + summaryModeNote, body: addressLists(rs.Summary, false), close: closing}
	case rs.PlanText != "":
		return fencedBlock(open, rs.PlanText, "hcl", closing)
	}
	return block{open: open, body: addressLists(rs.Summary, false), close: closing}
}

func aggregateLine(run v1.Run, stacks []v1.RunStack, p phase) string {
	if len(stacks) == 0 {
		return "No stacks are affected by this change."
	}
	sum, _ := sumSummaries(stacks)
	scope := plural(len(stacks), "stack") + " in " + plural(waveCount(run), "wave")
	if p == phaseApply && run.Status == v1.RunApplied {
		done, skipped := appliedStacks(stacks)
		sum, _ = sumSummaries(done)
		scope = plural(len(done), "stack") + " in " + plural(waveCount(run), "wave")
		if skipped > 0 {
			scope += fmt.Sprintf(", skipped %d not in the requested subset", skipped)
		}
		return "Applied " + scope + ": " + lowerFirst(appliedLong(sum)) + "."
	}
	return capitalize(scope) + ": " + lowerFirst(SummaryLong(sum)) + "."
}

func stickyFooter(o Options) string {
	verbs := command.Offered(command.Offer{OnMerge: o.ApplyOnMerge})
	usages := make([]string, 0, len(verbs))
	for _, v := range verbs {
		usages = append(usages, code(v.Usage()))
	}
	note := ""
	if o.ApplyOnMerge {
		note = ". " + command.OnMergeNote
	}
	return "---\n<sub>Commands: " + strings.Join(usages, " · ") + note + "</sub>\n"
}

func stickyDetails(stacks []v1.RunStack, p phase, o Options) []block {
	var out []block
	for _, rs := range stacks {
		if b, ok := stackDetail(rs, p, o, true); ok {
			out = append(out, b)
		}
	}
	return out
}

func commentChecksTable(checks []v1.Check) string {
	table := checksTable(checks)
	if len(table) <= maxStackChecksBytes {
		return table
	}
	end := strings.LastIndexByte(table[:maxStackChecksBytes], '\n')
	return table[:end+1] + "\n… more checks in the stack check run.\n"
}

func stackDetail(rs v1.RunStack, p phase, o Options, showPlan bool) (block, bool) {
	if rs.Summary != nil && rs.Summary.Empty() && rs.Status != v1.StackFailed {
		showPlan = false
	}
	if !showPlan && len(rs.Checks) == 0 && !stateLockHeld(rs) {
		return block{}, false
	}
	open := "<details><summary><code>" + html.EscapeString(oneLine(rs.Key)) + "</code>: " + html.EscapeString(detailHeadline(rs, o)) + "</summary>\n\n"
	const closing = "\n</details>\n\n"
	if len(rs.Checks) > 0 {
		open += commentChecksTable(rs.Checks) + "\n"
	}
	switch {
	case stateLockHeld(rs):
		return block{open: open, body: stateLockNote(p, rs.Key, *rs.StateLock, o) + "\n", close: closing}, true
	case showPlan && !summaryMode(rs) && rs.PlanText != "":
		lang := "hcl"
		if rs.Status == v1.StackFailed {
			lang = "text"
		}
		return fencedBlock(open, rs.PlanText, lang, closing), true
	case showPlan && hasAddresses(rs.Summary):
		if summaryMode(rs) {
			open += summaryModeNote
		}
		return block{open: open, body: addressLists(rs.Summary, rs.Status == v1.StackApplied), close: closing}, true
	}
	return block{open: open, close: closing}, len(rs.Checks) > 0
}

func detailHeadline(rs v1.RunStack, o Options) string {
	word := stackStatusWord(rs, o)
	if rs.Summary == nil {
		return word
	}
	if rs.Status == v1.StackApplied {
		return word + ", " + lowerFirst(appliedLong(*rs.Summary))
	}
	return word + ", " + lowerFirst(SummaryLong(*rs.Summary))
}

func renderDetails(blocks []block, room int) string {
	over := make([]int, len(blocks)+1)
	minimum := make([]int, len(blocks)+1)
	for i, b := range blocks {
		over[i+1] = over[i] + b.overhead()
		minimum[i+1] = minimum[i] + min(len(b.body), minDetailBody)
	}
	for n := len(blocks); n > 0; n-- {
		note := omittedNote(len(blocks) - n)
		avail := room - over[n] - len(note)
		if avail < minimum[n] {
			continue
		}
		sizes := make([]int, n)
		for i, b := range blocks[:n] {
			sizes[i] = len(b.body)
		}
		alloc := shareBudget(sizes, avail)
		var sb strings.Builder
		for i, b := range blocks[:n] {
			sb.WriteString(b.render(alloc[i]))
		}
		sb.WriteString(note)
		return sb.String()
	}
	return omittedNote(len(blocks))
}

func omittedNote(n int) string {
	if n == 0 {
		return ""
	}
	return "Plan output for " + plural(n, "more stack") + " is not shown, to stay within GitHub's comment size limit; see the job logs.\n\n"
}
