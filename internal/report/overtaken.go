package report

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/command"
)

func (o Options) overtakenFor(rs v1.RunStack) (Overtaken, bool) {
	if rs.Status != v1.StackPlanned {
		return Overtaken{}, false
	}
	for _, x := range o.Overtaken {
		if x.StackKey == rs.Key {
			return x, true
		}
	}
	return Overtaken{}, false
}

func overtakenStacks(run v1.Run, o Options) []Overtaken {
	if run.Status == v1.RunSuperseded || phaseOf(run) != phasePlan {
		return nil
	}
	var out []Overtaken
	for _, rs := range run.Stacks {
		if x, ok := o.overtakenFor(rs); ok {
			out = append(out, x)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StackKey < out[j].StackKey })
	return out
}

func overtakenTitle(x Overtaken) string {
	if x.PRNumber > 0 {
		return fmt.Sprintf("Stale: applied by #%d", x.PRNumber)
	}
	return "Stale: applied by a manual run"
}

func overtakenRollupTitle(n int) string {
	return "Stale: " + plural(n, "stack") + " applied since this plan"
}

func overtakenLine(x Overtaken, repo string, o Options) string {
	by := "a manual run"
	if x.PRNumber > 0 {
		by = link(fmt.Sprintf("#%d", x.PRNumber), o.pullURL(repo, x.PRNumber))
	}
	line := code(x.StackKey) + " was applied by " + by
	if ts := formatTime(x.AppliedAt); ts != "" {
		line += " at " + ts
	}
	if u := o.runIDURL(x.RunID); u != "" {
		line += " (" + link("run", u) + ")"
	}
	return line
}

const maxReplanCommand = 400

// ReplanCommand returns the comment command that plans the stacks of keys
// again, and whether it names them. A key outside letters, digits and
// `._/:-`, or a command longer than 400 bytes, gives the bare command,
// which plans every stack again.
func ReplanCommand(keys []string) (string, bool) {
	cmd := command.Command{Verb: command.Plan, Stacks: keys}.String()
	if len(cmd) > maxReplanCommand || slices.ContainsFunc(keys, func(k string) bool { return !plainKey(k) }) {
		return command.Command{Verb: command.Plan}.String(), false
	}
	return cmd, true
}

func plainKey(key string) bool {
	if key == "" {
		return false
	}
	for _, r := range key {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("._/:-", r):
		default:
			return false
		}
	}
	return true
}

func replanCommand(keys []string) string {
	cmd, named := ReplanCommand(keys)
	if !named {
		return code(cmd) + ", which plans every stack again"
	}
	return code(cmd)
}

func overtakenFix(n int) string {
	if n == 1 {
		return ", after updating the branch from the default branch if it does not contain that change."
	}
	return ", after updating the branch from the default branch if it does not contain those changes."
}

func overtakenNote(x Overtaken, repo string, o Options) string {
	return "**Stale:** " + overtakenLine(x, repo, o) + ", after this plan started, so the saved plan no longer matches the stack's state. " +
		"Apply is refused until the stack is planned again: comment " + replanCommand([]string{x.StackKey}) + overtakenFix(1)
}

func overtakenSection(run v1.Run, o Options) string {
	xs := overtakenStacks(run, o)
	if len(xs) == 0 {
		return ""
	}
	items := make([]string, len(xs))
	keys := make([]string, len(xs))
	for i, x := range xs {
		items[i] = overtakenLine(x, run.Repo, o)
		keys[i] = x.StackKey
	}
	var b strings.Builder
	b.WriteString("**Stale plans.** Another pull request or a manual run applied these stacks after this plan started, so their saved plans no longer match the state and the apply gate refuses them:\n\n")
	b.WriteString(bulletList(items, maxListItems))
	b.WriteString("\nPlan them again with " + replanCommand(keys) + overtakenFix(len(keys)) + "\n\n")
	return b.String()
}
