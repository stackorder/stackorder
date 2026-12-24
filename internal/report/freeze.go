package report

import (
	"strings"
	"time"
)

// Freeze is the freeze in force on a repository when a comment or check
// was rendered.
type Freeze struct {
	// ServerWide is true for a freeze of every repository of the server.
	ServerWide bool
	// Reason is why the freeze was set.
	Reason string
	// By is who set it.
	By string
	// At is when it was set.
	At time.Time
	// ExpiresAt is when it lifts itself, nil when it lasts until lifted.
	ExpiresAt *time.Time
}

func (f Freeze) sentence() string {
	scope := "for this repository"
	if f.ServerWide {
		scope = "on every repository of this Stackorder server"
	}
	var b strings.Builder
	b.WriteString("Applies are frozen " + scope)
	if at := formatTime(f.At); at != "" {
		b.WriteString(" since " + at)
	}
	if f.By != "" {
		b.WriteString(" by " + Escape(oneLine(f.By)))
	}
	b.WriteString(": " + strings.TrimSpace(Escape(oneLine(clip(f.Reason, maxItemBytes)))))
	if !strings.HasSuffix(b.String(), ".") {
		b.WriteString(".")
	}
	if f.ExpiresAt != nil {
		b.WriteString(" The freeze lifts itself at " + formatTime(*f.ExpiresAt) + ".")
	}
	return b.String()
}

// FrozenRefusal renders the comment answering an apply refused because
// applies are frozen. onMerge is true for the apply an on_merge merge
// would have started, which is not retried once the freeze is lifted.
func FrozenRefusal(cmd string, f Freeze, onMerge bool) string {
	var b strings.Builder
	b.WriteString("**" + code(cmd) + " was refused.** Nothing was dispatched. " + f.sentence() + "\n\n")
	if onMerge {
		b.WriteString("This merge is not applied when the freeze is lifted. Once it is, apply the stacks it changes with a manual run from an up-to-date checkout of the default branch, " +
			code("stackorder apply --local --stack <stack>") + ", one wave at a time.\n")
		return b.String()
	}
	b.WriteString("Comment " + code(cmd) + " again once the freeze is lifted. Plans, " + code("stackorder unlock") + " and " + code("stackorder cancel") + " keep working.\n")
	return b.String()
}

func freezeSection(o Options) string {
	if o.Freeze == nil {
		return ""
	}
	return "**Frozen**\n\n" + o.Freeze.sentence() +
		" New applies are refused, and an apply already running dispatches no further wave until the freeze is lifted.\n\n"
}
