package report

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"unicode/utf8"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/config"
)

// MaxIssueTitle is the longest issue title GitHub accepts, in characters.
const MaxIssueTitle = 256

// DriftIssueTitle returns the stable title of the drift issue for a stack,
// which the server searches for to update an existing issue, with key
// folded onto one line. A title longer than MaxIssueTitle keeps the start
// of the key, then "… " and the first 16 hex characters of the key's
// SHA-256, so it still depends on the key alone.
func DriftIssueTitle(key string) string {
	title := "Drift detected in " + oneLine(key)
	if utf8.RuneCountInString(title) <= MaxIssueTitle {
		return title
	}
	sum := sha256.Sum256([]byte(key))
	suffix := "… " + hex.EncodeToString(sum[:8])
	return string([]rune(title)[:MaxIssueTitle-utf8.RuneCountInString(suffix)]) + suffix
}

// DriftRemovedMarker is the hidden first line of the comment that closes
// the drift issue of a stack removed from the default branch.
const DriftRemovedMarker = "<!-- stackorder:drift-removed -->"

// DriftRemovedComment renders the comment left on a stack's drift issue
// when the stack is removed from the default branch at sha and the issue
// is closed. Its first line is DriftRemovedMarker.
func DriftRemovedComment(repo, key, sha string, o Options) string {
	where := code(key)
	if repo != "" {
		where += " in " + code(repo)
	}
	at := ""
	if sha != "" {
		at = " at " + link(code(shortSHA(sha)), o.commitURL(repo, sha))
	}
	name := Escape(o.name())
	return tidy(DriftRemovedMarker + "\n" +
		where + " was removed from the default branch" + at + ", so " + name + " no longer checks it for drift and closes this issue.\n\n" +
		"If the stack returns to the default branch, drift checks resume and a new issue is opened when drift is found.\n")
}

// DriftIssue renders the GitHub issue opened or updated when a scheduled
// drift check finds that a stack no longer matches its configuration. The
// title depends only on the stack key; when drift.Drifted is false the body
// says the stack is back in line and the issue can be closed.
func DriftIssue(stack v1.StackDetail, drift v1.DriftStatus, o Options) (title, body string) {
	key := stack.Key
	if key == "" {
		key = v1.StackKey(stack.Path, config.InstanceOf(stack.Instance, stack.Workspace))
	}
	title = DriftIssueTitle(key)

	var b strings.Builder
	where := code(key)
	if stack.Repo != "" {
		where += " in " + code(stack.Repo)
	}
	if !drift.Drifted {
		b.WriteString("The drift check found no drift: " + where + " matches its configuration again. This issue can be closed.\n\n")
	} else {
		b.WriteString("The scheduled drift check on the default branch found that " + where + " no longer matches its configuration.\n\n")
	}
	if meta := driftMeta(stack, drift, o); meta != "" {
		b.WriteString(meta + "\n\n")
	}
	head := b.String()

	var tail strings.Builder
	if drift.Drifted {
		plan, named := ReplanCommand([]string{key})
		apply := "stackorder apply"
		tail.WriteString("**Restore the infrastructure to match the configuration.** ")
		if named {
			tail.WriteString("Open a pull request. With refresh enabled, an empty commit is enough. " +
				"Wait for the plan workflow to finish, then comment " + code(plan) + " to plan this stack even if no files changed.\n\n")
			apply += " " + key
		} else {
			tail.WriteString("A comment cannot name this stack. Open a separate pull request that changes only a comment in a `.tf` file, a `.tofu` file or `.stackorder.yaml` in the stack directory. " +
				"Choose an existing file that `stacks.ignore` does not match. " +
				"Check that the plan includes this stack and review every stack the pull request will apply.\n\n")
		}
		tail.WriteString("**Keep what is deployed.** Change the configuration in a pull request to match what is running. " +
			"Check for an empty plan.\n\n")
		tail.WriteString("If the plan says **Planned without refresh**, it can miss drift. Enable refresh and plan again.\n\n")
		if o.ApplyOnMerge {
			tail.WriteString("After reviewing the plan, merge the pull request to apply it.\n\n")
		} else {
			tail.WriteString("After reviewing the plan, comment " + code(apply) + " before merging. " +
				"If the repository skips empty plans and there is nothing to apply, merge after the checks pass.\n\n")
		}
		if drift.Summary != nil {
			tail.WriteString(SummaryLong(*drift.Summary) + ".\n\n")
			tail.WriteString(countsTable(*drift.Summary) + "\n")
		}
		if lists := addressLists(drift.Summary, false); lists != "" {
			tail.WriteString(lists + "\n")
		}
	}
	if la := stack.LastApply; la != nil {
		tail.WriteString(lastApplyLine(la, stack.Repo, o) + "\n\n")
	}
	if drift.Drifted {
		tail.WriteString(Escape(o.name()) + " updates this issue after every drift check.\n")
	}
	rest, _ := TruncatePlan(tail.String(), MaxComment-len(head))
	return title, tidy(head + rest)
}

func driftMeta(stack v1.StackDetail, drift v1.DriftStatus, o Options) string {
	var parts []string
	if ts := formatTime(drift.CheckedAt); ts != "" {
		parts = append(parts, "**Checked:** "+ts)
	}
	if stack.Environment != "" {
		parts = append(parts, "**Environment:** "+code(stack.Environment))
	}
	if be := stack.Backend; be != nil && be.Bucket != "" {
		parts = append(parts, "**State:** "+code("s3://"+be.Bucket+"/"+config.StateObjectKey(be.WorkspaceKeyPrefix, stack.Workspace, be.Key)))
	}
	if u := o.stackURL(stack.ID); u != "" {
		parts = append(parts, link("Stack details", u))
	}
	return strings.Join(parts, " · ")
}

func lastApplyLine(la *v1.RunStackRef, repo string, o Options) string {
	out := "Last " + link("apply", o.runIDURL(la.RunID))
	if la.SHA != "" {
		out += " at " + link(code(shortSHA(la.SHA)), o.commitURL(repo, la.SHA))
	}
	if la.PRNumber != 0 {
		out += " from " + link("#"+strconv.Itoa(la.PRNumber), o.pullURL(repo, la.PRNumber))
	}
	if la.FinishedAt != nil {
		if ts := formatTime(*la.FinishedAt); ts != "" {
			out += " on " + ts
		}
	}
	return out + "."
}
