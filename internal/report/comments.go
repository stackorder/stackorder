package report

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/command"
)

// Apply gate layers, in the order the server checks them.
const (
	// LayerAuthorization checks allowed_teams membership or push permission.
	LayerAuthorization = 1
	// LayerApprovals checks that the pull request is open, not a draft and
	// mergeable, then review count, four eyes and code owner review.
	LayerApprovals = 2
	// LayerPlans checks for a planned row on the current head SHA that no
	// apply by another pull request or a manual run overtook, and that the
	// default branch has no commits the head lacks that change a stack
	// being applied.
	LayerPlans = 3
	// LayerChecks checks that every named policy check passed.
	LayerChecks = 4
	// LayerLocks checks that no other pull request holds a stack lock.
	LayerLocks = 5
)

// LayerName returns the display name of an apply gate layer, or "" for an
// unknown layer.
func LayerName(layer int) string {
	switch layer {
	case LayerAuthorization:
		return "authorization"
	case LayerApprovals:
		return "approvals"
	case LayerPlans:
		return "plans for the head commit"
	case LayerChecks:
		return "policy checks"
	case LayerLocks:
		return "locks"
	}
	return ""
}

// GateFailure is one reason the apply gate refused a command.
type GateFailure struct {
	// Layer is the gate layer that refused, one of the Layer constants.
	Layer int
	// Name overrides LayerName(Layer) in the comment when set.
	Name string
	// Reason is the exact reason, rendered as Markdown on one line.
	Reason string
	// Stacks lists the stack keys the failure applies to, if specific.
	Stacks []string
}

// RefusalComment renders the pull request comment explaining why a comment
// command was refused, one bullet per failure naming its layer and reason.
func RefusalComment(cmd string, failures []GateFailure, o Options) string {
	sorted := append([]GateFailure(nil), failures...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Layer < sorted[j].Layer })
	var b strings.Builder
	b.WriteString("**" + code(cmd) + " was refused.** Nothing was dispatched.\n\n")
	if len(sorted) == 0 {
		b.WriteString("- No reason was recorded; see the " + code(CheckApply) + " check.\n")
	}
	for i, f := range sorted {
		if i == maxListItems {
			fmt.Fprintf(&b, "- … and %d more\n", len(sorted)-i)
			break
		}
		b.WriteString("- " + gateBullet(f) + "\n")
	}
	b.WriteString("\nThe server checks these before anything runs; GitHub environment reviewers and the AWS trust policy still gate the apply job itself. ")
	b.WriteString("Fix the above and comment " + code(cmd) + " again, or " + code(command.Help.Usage()) + " for the list of commands.\n")
	return b.String()
}

func gateBullet(f GateFailure) string {
	name := f.Name
	if name == "" {
		name = LayerName(f.Layer)
	}
	label := fmt.Sprintf("**Layer %d", f.Layer)
	if name != "" {
		label += ", " + Escape(name)
	}
	label += "**"
	if len(f.Stacks) > 0 {
		label += " (" + codeList(f.Stacks, maxListItems) + ")"
	}
	return label + ": " + strings.TrimSpace(oneLine(clip(f.Reason, 2*maxItemBytes)))
}

// LockWarningComment renders the comment posted when a pull request is
// closed without merging while it holds orchestration locks: applied are
// the locks of stacks an apply of the pull request reached, unapplied the
// locks of stacks none did.
func LockWarningComment(applied, unapplied []v1.LockInfo, o Options) string {
	if len(applied)+len(unapplied) == 0 {
		return "This pull request was closed without merging. It holds no orchestration locks, so nothing needs releasing.\n"
	}
	var b strings.Builder
	if len(applied) > 0 {
		b.WriteString("**Orchestration locks kept.** This pull request was closed without merging after it applied changes, ")
		b.WriteString("so the default branch no longer matches what is deployed. ")
		fmt.Fprintf(&b, "%s %s locked so no other pull request applies over those changes:\n\n", plural(len(applied), "stack"), agree(len(applied), "stays", "stay"))
		b.WriteString(lockList(applied, o))
		b.WriteString("\nBring the default branch in line with what was applied, by merging an equivalent change or reverting the resources, ")
		b.WriteString("then release the locks by commenting " + code(command.Command{Verb: command.Unlock}.String()) + " here. Unlocking needs the same authorization as applying.\n")
	}
	if len(unapplied) > 0 {
		if len(applied) == 0 {
			b.WriteString("**Orchestration locks held.** This pull request was closed without merging. ")
		} else {
			b.WriteString("\n")
		}
		b.WriteString(unreachedLocks(unapplied, o))
	}
	return b.String()
}

func unreachedLocks(unapplied []v1.LockInfo, o Options) string {
	return fmt.Sprintf("No apply of this pull request reached %s it holds, so this pull request changed nothing in %s:\n\n",
		plural(len(unapplied), "locked stack"), agree(len(unapplied), "it", "them")) +
		lockList(unapplied, o) + "\n" + unappliedUnlockAdvice(unapplied)
}

func agree(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func lockList(locks []v1.LockInfo, o Options) string {
	sorted := append([]v1.LockInfo(nil), locks...)
	sortLocks(sorted)
	items := make([]string, 0, len(sorted))
	for _, l := range sorted {
		items = append(items, lockLine(l, "", o))
	}
	return bulletList(items, maxListItems)
}

func unappliedUnlockAdvice(unapplied []v1.LockInfo) string {
	keys := make([]string, 0, len(unapplied))
	for _, l := range unapplied {
		keys = append(keys, lockKey(l))
	}
	slices.Sort(keys)
	named := command.Command{Verb: command.Unlock, Stacks: keys}
	switch {
	case !named.RoundTrips():
		return "A comment cannot name " + agree(len(keys), "this stack", "these stacks") + ". The Stackorder UI and the CLI's " + code("stackorder unlock") +
			" release a stack's lock whoever holds it, so first check on the stack's page in the UI that this pull request still holds " + agree(len(keys), "it", "each one") +
			", then release " + agree(len(keys), "it", "them") + " there, or with " + code("stackorder unlock") + " and " + agree(len(keys), "its exact stack key", "their exact stack keys") + ".\n"
	case len(keys) > maxListItems:
		return "Release " + agree(len(keys), "it", "them") + " by commenting " + code(command.Command{Verb: command.Unlock}.String()) + " followed by the stack keys. Unlocking needs the same authorization as applying.\n"
	}
	return "Release " + agree(len(keys), "it", "them") + " by commenting " + code(named.String()) + " here. Unlocking needs the same authorization as applying.\n"
}

// ClosedApply describes an apply run that a pull request closed without
// merging stopped: Run carries its stacks, Locks the orchestration locks
// the pull request holds once the run ended, Reached the keys of the
// stacks among those of the run and of Locks that an apply of the pull
// request dispatched or ran, and CommentURL the run's apply comment.
type ClosedApply struct {
	Run        v1.Run
	Locks      []v1.LockInfo
	Reached    []string
	CommentURL string
}

// ClosedApplyComment renders the comment posted when an apply run that its
// pull request's close stopped ends: the stacks it applied, those whose
// plans had no changes, those it never dispatched, those that failed, and
// the locks kept.
func ClosedApplyComment(a ClosedApply, o Options) string {
	var applied, unchanged, notApplied, failed, undispatched []string
	for _, rs := range sortedStacks(a.Run.Stacks) {
		switch {
		case rs.Status == v1.StackApplied:
			applied = append(applied, rs.Key)
		case rs.Status == v1.StackNoop:
			unchanged = append(unchanged, rs.Key)
			if len(rs.ReplanAfter) == 0 {
				undispatched = append(undispatched, rs.Key)
			}
		case rs.Status == v1.StackPlanned || rs.Status == v1.StackPending:
			notApplied = append(notApplied, rs.Key)
			undispatched = append(undispatched, rs.Key)
		case rs.Status != v1.StackSkipped:
			failed = append(failed, code(rs.Key)+" ("+string(rs.Status)+")")
			if rs.Status == v1.StackBlocked {
				undispatched = append(undispatched, rs.Key)
			}
		}
	}
	var b strings.Builder
	b.WriteString("**Apply stopped.** This pull request was closed without merging while the apply of " + code(shortSHA(a.Run.SHA)) + " ran. ")
	b.WriteString("Stacks already dispatched finished, and no further stack was dispatched.\n\n")
	if len(applied) > 0 {
		b.WriteString("- Applied: " + codeList(applied, maxListItems) + "\n")
	}
	if len(unchanged) > 0 {
		b.WriteString("- No changes: " + codeList(unchanged, maxListItems) + "\n")
	}
	if len(notApplied) > 0 {
		b.WriteString("- Not applied: " + codeList(notApplied, maxListItems) + "\n")
	}
	if len(failed) > 0 {
		b.WriteString("- Failed, blocked or unconfirmed: " + strings.Join(capList(failed, maxListItems), ", ") + "\n")
	}
	if details := o.runURL(a.Run); a.CommentURL != "" || details != "" {
		where := link("run details", details)
		if a.CommentURL != "" {
			where = link("apply comment", a.CommentURL)
		}
		b.WriteString("\nPer-stack results are in the " + where + ".\n")
	}
	b.WriteString("\n")
	held := map[string]bool{}
	var kept, unreached []v1.LockInfo
	for _, l := range a.Locks {
		held[lockKey(l)] = true
		if slices.Contains(a.Reached, lockKey(l)) {
			kept = append(kept, l)
		} else {
			unreached = append(unreached, l)
		}
	}
	var released, unlocked []string
	for _, rs := range sortedStacks(a.Run.Stacks) {
		switch {
		case held[rs.Key] || rs.Status == v1.StackSkipped:
		case slices.Contains(a.Reached, rs.Key):
			unlocked = append(unlocked, rs.Key)
		case slices.Contains(undispatched, rs.Key):
			released = append(released, rs.Key)
		}
	}
	var notes []string
	if len(released) > 0 {
		notes = append(notes, "No apply of this pull request reached "+codeList(released, maxListItems)+", which "+agree(len(released), "is", "are")+" no longer locked by this pull request.")
	}
	if len(unlocked) > 0 {
		notes = append(notes, "An apply of this pull request reached "+codeList(unlocked, maxListItems)+", which "+agree(len(unlocked), "is", "are")+
			" no longer locked by this pull request: bring the default branch in line with what was applied to "+agree(len(unlocked), "it", "them")+".")
	}
	if len(a.Locks) == 0 {
		notes = append(notes, "This pull request holds no orchestration locks any more, so nothing needs releasing.")
		b.WriteString(strings.Join(notes, " ") + "\n")
		return b.String()
	}
	if len(notes) > 0 {
		b.WriteString(strings.Join(notes, " ") + "\n\n")
	}
	if len(kept) > 0 {
		fmt.Fprintf(&b, "**Orchestration locks kept** on %s, because the default branch no longer matches what is deployed:\n\n", plural(len(kept), "stack"))
		b.WriteString(lockList(kept, o))
		b.WriteString("\nBring the default branch in line with what was applied, by merging an equivalent change or reverting the resources, ")
		b.WriteString("then release the locks by commenting " + code(command.Command{Verb: command.Unlock}.String()) + " here. Unlocking needs the same authorization as applying.\n")
	}
	if len(unreached) > 0 {
		if len(kept) > 0 {
			b.WriteString("\n")
		}
		b.WriteString(unreachedLocks(unreached, o))
	}
	return b.String()
}

func capList(items []string, limit int) []string {
	if len(items) <= limit {
		return items
	}
	return append(slices.Clone(items[:limit]), fmt.Sprintf("and %d more", len(items)-limit))
}

// UnlockedComment renders the reply to "stackorder unlock" listing the
// locks that were released and who asked for it.
func UnlockedComment(released []v1.LockInfo, actor string) string {
	if len(released) == 0 {
		return "No orchestration locks matched, so nothing was released.\n"
	}
	sorted := append([]v1.LockInfo(nil), released...)
	sortLocks(sorted)
	var b strings.Builder
	b.WriteString("Released " + plural(len(sorted), "orchestration lock"))
	if actor != "" {
		b.WriteString(" at the request of " + mention(actor))
	}
	b.WriteString(":\n\n")
	items := make([]string, 0, len(sorted))
	for _, l := range sorted {
		item := code(lockKey(l))
		if l.PRNumber != 0 {
			item += fmt.Sprintf(", held by #%d", l.PRNumber)
		}
		if ts := formatTime(l.TakenAt); ts != "" {
			item += " since " + ts
		}
		items = append(items, item)
	}
	b.WriteString(bulletList(items, maxListItems))
	b.WriteString("\nThe S3 state locks are untouched; release them separately if a runner died mid-apply.\n")
	return b.String()
}

// UnlockReplyComment renders the reply to "stackorder unlock": the locks
// released, then the locks kept because actor may not apply their stacks,
// one bullet per refusal.
func UnlockReplyComment(released []v1.LockInfo, refused []GateFailure, actor string) string {
	if len(refused) == 0 {
		return UnlockedComment(released, actor)
	}
	var b strings.Builder
	if len(released) > 0 {
		b.WriteString(UnlockedComment(released, actor) + "\n")
	}
	kept := 0
	for _, f := range refused {
		kept += len(f.Stacks)
	}
	b.WriteString("**Kept " + plural(kept, "orchestration lock") + ".** Unlocking a stack needs the same authorization as applying it")
	if actor != "" {
		b.WriteString(", which " + mention(actor) + " does not have")
	}
	b.WriteString(":\n\n")
	for i, f := range refused {
		if i == maxListItems {
			fmt.Fprintf(&b, "- … and %d more\n", len(refused)-i)
			break
		}
		b.WriteString("- " + gateBullet(f) + "\n")
	}
	b.WriteString("\nAsk someone who may apply " + agree(kept, "this stack", "these stacks") + " to comment " + code(command.Command{Verb: command.Unlock}.String()) +
		", or release " + agree(kept, "its lock", "their locks") + " with an API key and the CLI's " + code("stackorder unlock") + ".\n")
	return b.String()
}

// AppliedComment renders the comment posted when an apply run succeeds.
// released tells whether the run's orchestration locks were released on
// completion.
// It points at the run's apply comment and run details, or at the apply
// check when the run has neither.
func AppliedComment(a ApplyRef, released bool, o Options) string {
	run := a.Run
	var b strings.Builder
	b.WriteString("**Apply of " + code(shortSHA(run.SHA)) + " succeeded.** ")
	b.WriteString(aggregateLine(run, run.Stacks, phaseApply) + "\n\n")
	if released {
		b.WriteString("The run's orchestration locks were released. ")
	} else {
		b.WriteString("The orchestration locks stay held until this pull request merges. ")
	}
	details := o.runURL(run)
	var where string
	switch {
	case a.CommentURL != "":
		where = "the " + link("apply comment", a.CommentURL)
		if details != "" {
			where += " and the " + link("run details", details)
		}
	case details != "":
		where = "the " + link("run details", details)
	default:
		where = "the " + code(CheckApply) + " check"
	}
	b.WriteString("Per-stack results are in " + where + ".\n")
	return b.String()
}

func mention(login string) string {
	name := strings.TrimSuffix(login, "[bot]")
	if name == "" || len(login) > 64 {
		return Escape(login)
	}
	if strings.IndexFunc(name, notLoginRune) >= 0 {
		return Escape(login)
	}
	return "@" + login
}

func notLoginRune(r rune) bool {
	return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-'
}

type CancelledRun struct {
	Run        v1.Run
	Released   bool
	CommentURL string
}

func cancelledBy(run v1.Run) string {
	if run.CancelledBy == "" {
		return "in GitHub"
	}
	if key, ok := strings.CutPrefix(run.CancelledBy, "apikey:"); ok {
		return "by API key " + code(key)
	}
	return "by " + mention(run.CancelledBy)
}

func CancellingComment(run v1.Run, running []string, interrupt bool) string {
	p := modePhase(run.Mode)
	var b strings.Builder
	fmt.Fprintf(&b, "**Cancelling the %s** of %s %s. No further stack starts. ", p.noun(), code(shortSHA(run.SHA)), cancelledBy(run))
	verb := map[bool]string{false: "finish", true: "are interrupted"}[interrupt]
	if len(running) == 1 {
		verb = map[bool]string{false: "finishes", true: "is interrupted"}[interrupt]
	}
	fmt.Fprintf(&b, "%s already %s %s first: %s. Stackorder comments again once they have.\n",
		capitalize(plural(len(running), "stack")), p.progressive(), verb, codeList(running, maxListItems))
	return b.String()
}

func CancelledComment(c CancelledRun, o Options) string {
	run := c.Run
	p := modePhase(run.Mode)
	byStatus := map[v1.StackStatus][]string{}
	for _, rs := range sortedStacks(run.Stacks) {
		byStatus[rs.Status] = append(byStatus[rs.Status], rs.Key)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**%s cancelled** %s", capitalize(p.noun()), cancelledBy(run))
	if p == phaseApply {
		fmt.Fprintf(&b, " in wave %d", run.CurrentWave)
	}
	b.WriteString(" of " + code(shortSHA(run.SHA)) + ".\n\n")
	for _, l := range []struct {
		status v1.StackStatus
		label  string
	}{
		{v1.StackApplied, "Applied"},
		{v1.StackNoop, "No changes"},
		{v1.StackPlanned, capitalize(p.pastTense())},
		{v1.StackCancelled, "Cancelled"},
		{v1.StackFailed, "Failed"},
		{v1.StackBlocked, "Blocked"},
		{v1.StackUnconfirmed, "Unconfirmed"},
		{v1.StackUnknown, "Result unknown"},
	} {
		if p == phaseApply && l.status == v1.StackPlanned {
			continue
		}
		if keys := byStatus[l.status]; len(keys) > 0 {
			b.WriteString("- " + l.label + ": " + codeList(keys, maxListItems) + "\n")
		}
	}
	if unknown := byStatus[v1.StackUnknown]; len(unknown) > 0 && p == phaseApply {
		b.WriteString("\nThe stacks whose result is unknown may be partially applied and their S3 state lock may still be held: check their state, then release the locks with " +
			code("stackorder unlock --force-state "+unknown[0]) + ".\n")
	}
	if details := o.runURL(run); c.CommentURL != "" || details != "" {
		where := link("run details", details)
		if c.CommentURL != "" {
			where = link("apply comment", c.CommentURL)
		}
		b.WriteString("\nPer-stack results are in the " + where + ".\n")
	}
	if p != phaseApply {
		return b.String()
	}
	b.WriteString("\n")
	switch {
	case c.Released && run.Trigger == v1.TriggerComment:
		b.WriteString("No apply of this pull request reached its stacks, so the run's orchestration locks were released.\n")
	case c.Released:
		b.WriteString("The run's orchestration locks were released.\n")
	case run.Trigger == v1.TriggerComment:
		b.WriteString("The orchestration locks stay held, because the default branch no longer matches what is deployed. " +
			"Comment " + code(command.Command{Verb: command.Apply}.String()) + " to apply the rest, or release them with " +
			code(command.Command{Verb: command.Unlock}.String()) + ".\n")
	default:
		b.WriteString("Stackorder could not release the run's orchestration locks; the server log has the details. Release them with " +
			code("stackorder unlock <stack>") + " from the CLI.\n")
	}
	return b.String()
}
