package report

import (
	"cmp"
	"regexp"
	"strings"

	v1 "github.com/stackorder/stackorder/api/v1"
)

// StateLockHeldURL is the troubleshooting section for a job that failed on a held state lock.
const StateLockHeldURL = "https://docs.stackorder.io/operations/troubleshooting#state-lock-held"

const cancelledJobURL = "https://docs.stackorder.io/operations/troubleshooting#cancelled-job"

const stateLockHeldTitle = " failed: state lock held"

func stateLockHeld(rs v1.RunStack) bool {
	return rs.Status == v1.StackFailed && rs.StateLock != nil
}

func stateLockNote(p phase, key string, lock v1.StateLockInfo, o Options) string {
	var b strings.Builder
	b.WriteString("**State lock held:** the " + p.noun() + " of " + code(key) + " could not take the stack's state lock within its lock timeout, because another operation holds it, so nothing was " + p.pastTense() + ".\n\n")
	b.WriteString(stateLockFields(lock) + "\n")
	if h := lock.Holder; h != nil {
		b.WriteString(holderLine(*h, o) + "\n\n")
	}
	b.WriteString("If the operation that holds the lock is still running, wait for it to finish and " + retryHint(p) + ". ")
	b.WriteString("If nothing holds it any more, for example because its job was cancelled by a newer push, release it with " + forceUnlock(lock) +
		" from the stack's directory, initialized with the stack's backend configuration and with its workspace, if it sets one, selected, then " + retryHint(p) + ". ")
	b.WriteString(Escape(o.name()) + " never releases a state lock itself; see " + link("State lock held", StateLockHeldURL) + ".")
	return b.String()
}

func stateLockFields(lock v1.StateLockInfo) string {
	var b strings.Builder
	field := func(name, value string) {
		if value != "" {
			b.WriteString("- **" + name + ":** " + code(clip(value, maxItemBytes)) + "\n")
		}
	}
	field("ID", lock.ID)
	field("Path", lock.Path)
	field("Operation", lock.Operation)
	field("Who", lock.Who)
	field("Version", lock.Version)
	if lock.Created != nil {
		if ts := formatTime(*lock.Created); ts != "" {
			b.WriteString("- **Created:** " + ts + "\n")
		}
	}
	return b.String()
}

func holderLine(h v1.StateLockHolder, o Options) string {
	run := "run " + code(h.RunID)
	if u := o.runIDURL(h.RunID); u != "" {
		run = link("run "+code(h.RunID), u)
	}
	out := "It was probably taken by the " + modePhase(cmp.Or(h.Mode, v1.ModePlan)).noun() + " job of " + run
	if h.JobURL != "" {
		out += " (" + link("job log", h.JobURL) + ")"
	}
	if h.Status != "" {
		out += ", whose stack is " + code(string(h.Status))
	}
	return out + "; this is a match by time, not a certainty."
}

func forceUnlock(lock v1.StateLockInfo) string {
	id := shellArg(oneLine(lock.ID))
	switch lock.Tool {
	case v1.ToolTerraform, v1.ToolTofu:
		return code(string(lock.Tool) + " force-unlock " + id)
	}
	return code("terraform force-unlock "+id) + " or " + code("tofu force-unlock "+id)
}

var plainShellArg = regexp.MustCompile(`^[A-Za-z0-9._:/@%+=,-]+$`)

func shellArg(s string) string {
	if plainShellArg.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func retryHint(p phase) string {
	switch p {
	case phaseApply:
		return "apply again"
	case phaseDrift:
		return "let the next drift check run"
	}
	return "comment `stackorder plan` to plan again"
}
