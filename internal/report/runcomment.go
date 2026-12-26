package report

import (
	"strings"

	v1 "github.com/stackorder/stackorder/api/v1"
)

// RunMarker returns the hidden first line that identifies the pull request
// comment of one apply run.
func RunMarker(runID string) string { return "<!-- stackorder:run:" + runID + " -->" }

// RunComment renders the pull request comment that tracks one apply run,
// posted when its first wave is dispatched and edited as it progresses.
// Its first line is RunMarker(run.ID). It shows the run's status, pending
// environment approvals, a row per stack, the state lock each failed
// stack found held, the warnings and, for a break-glass apply, its reason
// and overridden failures; plan output stays in the sticky comment. The
// comment stays under MaxComment bytes.
func RunComment(run v1.Run, o Options) string {
	stacks := sortedStacks(run.Stacks)
	head := RunMarker(run.ID) + "\n" + runHead(Escape(o.name())+" apply", run, stacks, o) + originLine(run) + breakGlassSection(run)
	approvals := approvalsSection(o)
	warnings := warningsSection(run.Warnings)
	room := MaxComment - len(head) - len(approvals) - len(warnings)
	var blocks []block
	for _, rs := range stacks {
		if stateLockHeld(rs) {
			if b, ok := stackDetail(rs, phaseApply, o); ok {
				blocks = append(blocks, b)
			}
		}
	}
	table := ""
	if len(stacks) > 0 {
		tableRoom := room
		if len(blocks) > 0 {
			tableRoom = room / 2
		}
		table = stackTable(run, stacks, o, tableRoom-1) + "\n"
	}
	out := head + approvals + table + renderDetails(blocks, room-len(table)) + warnings
	if len(out) > MaxComment {
		out, _ = TruncatePlan(out, MaxComment)
	}
	return out
}

func originLine(run v1.Run) string {
	var parts []string
	if by := origin(run); by != "" {
		parts = append(parts, capitalize(by)+".")
	}
	if !run.Status.Terminal() {
		parts = append(parts, "This comment is updated as the apply runs.")
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " ") + "\n\n"
}

func origin(run v1.Run) string {
	switch {
	case run.RequestedBy == "":
		return ""
	case run.Trigger == v1.TriggerPullRequest:
		return "started on merge by " + Escape(run.RequestedBy)
	}
	return "requested by " + Escape(run.RequestedBy)
}
