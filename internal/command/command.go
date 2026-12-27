// Package command parses the comment commands people post on pull requests,
// such as "stackorder apply stacks/prod/vpc", and describes them for help
// output.
package command

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/gocty"

	"github.com/stackorder/stackorder/internal/config"
)

// Prefix is the first token every comment command starts with, matched
// case-insensitively.
const Prefix = "stackorder"

// Verb is the action a comment command asks for.
type Verb string

const (
	// Plan re-plans the affected stacks, or the named subset.
	Plan Verb = "plan"
	// Apply applies the planned stacks wave by wave, or the named subset.
	Apply Verb = "apply"
	// BreakGlass applies like Apply past the review and check layers of the apply gate.
	BreakGlass Verb = "break-glass"
	// Waive records that a check owner accepts failed verdicts of one named
	// check on the head commit's plan.
	Waive Verb = "waive"
	// Cancel cancels the pull request's newest run still in progress.
	Cancel Verb = "cancel"
	// Unlock releases orchestration locks held by the pull request.
	Unlock Verb = "unlock"
	// Help prints the list of commands.
	Help Verb = "help"
)

// Verbs returns every verb in the order the help text lists them.
func Verbs() []Verb { return []Verb{Plan, Apply, BreakGlass, Waive, Cancel, Unlock, Help} }

// OnMergeNote tells the readers of a repository that applies on merge how
// its apply starts and that Apply is refused there.
const OnMergeNote = "This repository applies on merge (`apply.mode: on_merge`): merging the pull request starts the apply, and `stackorder apply` is refused."

// Offer describes what a repository's default-branch configuration enables.
type Offer struct {
	// OnMerge is set when the repository applies on merge.
	OnMerge bool
	// BreakGlass is set when apply.break_glass names teams.
	BreakGlass bool
	// Waive is set when apply.check_owners names the owners of a check.
	Waive bool
}

// Offered returns the verbs a repository accepts, in the order the help text
// lists them: every verb, less Apply and BreakGlass when the repository
// applies on merge, BreakGlass without apply.break_glass and Waive without
// apply.check_owners.
func Offered(o Offer) []Verb {
	return slices.DeleteFunc(Verbs(), func(v Verb) bool {
		return v == Apply && o.OnMerge || v == BreakGlass && (o.OnMerge || !o.BreakGlass) || v == Waive && !o.Waive
	})
}

// Valid reports whether v is one of the known verbs.
func (v Verb) Valid() bool {
	switch v {
	case Plan, Apply, BreakGlass, Waive, Cancel, Unlock, Help:
		return true
	}
	return false
}

// TakesStacks reports whether the verb accepts stack keys.
func (v Verb) TakesStacks() bool {
	return v == Plan || v == Apply || v == BreakGlass || v == Waive || v == Unlock
}

// TakesReason reports whether the lines after the command are its reason.
func (v Verb) TakesReason() bool { return v == BreakGlass || v == Waive }

// Usage returns the command synopsis, such as "stackorder apply [stack…]".
func (v Verb) Usage() string {
	switch {
	case v == Waive:
		return Prefix + " " + string(v) + " <check> [stack…]"
	case v.TakesStacks():
		return Prefix + " " + string(v) + " [stack…]"
	}
	return Prefix + " " + string(v)
}

// Description returns a one-line explanation of what the verb does.
func (v Verb) Description() string {
	switch v {
	case Plan:
		return "Re-plan every affected stack, or only the named ones; options `--replace` and `--refresh-only` request a plan variant, listed below"
	case Apply:
		return "Apply the planned stacks wave by wave; a named subset still honours dependency order"
	case BreakGlass:
		return "Apply like `stackorder apply` past missing approvals, four eyes, code owner review and failed checks, with the reason on the lines below the command (members of an `apply.break_glass` team only; audited)"
	case Waive:
		return "Accept the failed verdicts of the named check on the head commit's plan, of the named stacks or of every stack it failed on, " +
			"with the reason after `--` or on the lines below the command, so the apply gate treats them as passing until the next plan " +
			"(members of a team `apply.check_owners` names for the check other than the pull request's author; audited)"
	case Cancel:
		return "Cancel this pull request's newest plan or apply still in progress; stacks already applying finish (write permission required)"
	case Unlock:
		return "Release the orchestration locks this pull request holds, on the stacks you may apply (write permission required)"
	case Help:
		return "Show this list of commands"
	}
	return ""
}

// Options of the plan verb that request a plan variant.
const (
	// OptionReplace plans the one named stack with -replace=<address>.
	OptionReplace = "--replace"
	// OptionRefreshOnly plans each named stack with -refresh-only.
	OptionRefreshOnly = "--refresh-only"
)

// Command is one parsed comment command.
type Command struct {
	// Verb is the requested action.
	Verb Verb
	// Stacks lists the normalised stack keys named after the verb, in the
	// order given and without duplicates; nil means every affected stack.
	// A token that normalises to nothing, such as ".", is kept as typed so
	// the server refuses it rather than widening the command to every stack.
	Stacks []string
	// Replace lists the resource addresses given with --replace, in the
	// order given and without duplicates.
	Replace []string
	// RefreshOnly is set by --refresh-only.
	RefreshOnly bool
	// Check is the name of the check a waive command names.
	Check string
	// Invalid explains, when not empty, why the command's options cannot
	// be run; the command must be refused with it.
	Invalid string
	// Raw is the matching comment line with surrounding whitespace removed.
	Raw string
	// Reason is, for a verb that takes one, the text after a lone "--" on
	// the command line followed by the lines below it.
	Reason string
}

// Variant reports whether the command requests a plan variant.
func (c Command) Variant() bool { return len(c.Replace) > 0 || c.RefreshOnly }

// String renders the command in its canonical form, such as
// "stackorder apply stacks/prod/vpc" or
// "stackorder plan stacks/prod/app --replace aws_instance.web".
func (c Command) String() string {
	parts := make([]string, 0, 4+len(c.Stacks)+2*len(c.Replace))
	parts = append(parts, Prefix, string(c.Verb))
	if c.Check != "" {
		parts = append(parts, c.Check)
	}
	if c.RefreshOnly {
		parts = append(parts, OptionRefreshOnly)
	}
	parts = append(parts, c.Stacks...)
	for _, a := range c.Replace {
		parts = append(parts, OptionReplace, a)
	}
	return strings.Join(parts, " ")
}

// RoundTrips reports whether String parses back to the same verb, stacks
// and options.
func (c Command) RoundTrips() bool {
	parsed, ok := Parse(c.String())
	return ok && parsed.Verb == c.Verb && parsed.Check == c.Check && slices.Equal(parsed.Stacks, c.Stacks) &&
		slices.Equal(parsed.Replace, c.Replace) && parsed.RefreshOnly == c.RefreshOnly && parsed.Invalid == ""
}

// Parse finds the first comment command in a pull request comment body. A
// line is a command when its first whitespace separated token is
// "stackorder" and its second is a known verb, both compared
// case-insensitively. Lines inside fenced code blocks, lines indented by
// four or more columns (indented code blocks) and quoted lines starting
// with ">" are ignored. The remaining tokens are stack keys,
// normalised with config.NormalizePath; commas also separate keys and
// enclosing backticks are dropped. A token starting with "--" is an option:
// plan takes "--refresh-only" and "--replace <address>" (or
// "--replace=<address>"), and any other option, or a combination plan cannot
// run, sets Invalid. Waive takes the check's name before the stack keys and
// ends them at a lone "--", whose remaining tokens start its reason. ok is
// false when no line matches.
func Parse(body string) (cmd *Command, ok bool) {
	var fence fenceState
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if fence.open {
			if fence.closes(line) {
				fence = fenceState{}
			}
			continue
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, ">") {
			continue
		}
		if f, opened := openFence(trimmed); opened {
			f.indent = indentation(line)
			fence = f
			continue
		}
		if indentation(line) >= 4 {
			continue
		}
		if c, matched := parseLine(trimmed); matched {
			if c.Verb.TakesReason() {
				c.Reason = strings.TrimSpace(strings.TrimSpace(c.Reason) + "\n" + strings.Join(lines[i+1:], "\n"))
			}
			return c, true
		}
	}
	return nil, false
}

func parseLine(line string) (*Command, bool) {
	tokens := strings.Fields(line)
	if len(tokens) < 2 || !strings.EqualFold(tokens[0], Prefix) {
		return nil, false
	}
	verb := Verb(strings.ToLower(tokens[1]))
	if !verb.Valid() {
		return nil, false
	}
	c := &Command{Verb: verb, Raw: line}
	if verb.TakesStacks() {
		rest := tokens[2:]
		if verb == Waive {
			rest, c.Reason = cutReason(rest)
			if c.Check, rest, c.Invalid = checkName(rest); c.Invalid != "" {
				return c, true
			}
		}
		var keys []string
		keys, c.Replace, c.RefreshOnly, c.Invalid = options(verb, rest)
		c.Stacks = stackKeys(keys)
		if c.Invalid == "" {
			c.Invalid = c.checkVariant()
		}
	}
	return c, true
}

func cutReason(tokens []string) ([]string, string) {
	i := slices.Index(tokens, "--")
	if i < 0 {
		return tokens, ""
	}
	return tokens[:i], strings.Join(tokens[i+1:], " ")
}

func checkName(tokens []string) (string, []string, string) {
	usage := "`" + Waive.Usage() + "`"
	if len(tokens) == 0 || strings.HasPrefix(tokens[0], "--") {
		return "", tokens, "Name the check to waive: " + usage + "."
	}
	name := strings.Trim(tokens[0], "`")
	if !config.ValidCheckName(name) {
		return "", tokens, "`" + strings.ReplaceAll(name, "`", "") + "` is not the name of a check, which is 1 to " +
			strconv.Itoa(config.MaxCheckNameLength) + " letters, digits, '-', '_' or '.': " + usage + "."
	}
	return name, tokens[1:], ""
}

func options(verb Verb, tokens []string) (keys, replace []string, refreshOnly bool, invalid string) {
	fail := func(reason string) {
		if invalid == "" {
			invalid = reason
		}
	}
	for i := 0; i < len(tokens); i++ {
		tok := strings.Trim(tokens[i], "`")
		if !strings.HasPrefix(tok, "--") {
			keys = append(keys, tokens[i])
			continue
		}
		name, value, hasValue := strings.Cut(tok, "=")
		switch {
		case verb != Plan && (name == OptionReplace || name == OptionRefreshOnly):
			fail("`" + name + "` is an option of `" + Prefix + " " + string(Plan) + "` only.")
		case name == OptionRefreshOnly && !hasValue:
			refreshOnly = true
		case name == OptionReplace:
			if !hasValue {
				if i+1 == len(tokens) {
					fail("`" + OptionReplace + "` needs a resource address, such as `" + OptionReplace + " aws_instance.web`.")
					continue
				}
				i++
				value = tokens[i]
			}
			typed := strings.Trim(value, "`")
			addr, ok := CanonicalAddress(typed)
			if !ok {
				fail("`" + typed + "` is not the address of a managed resource, such as `aws_instance.web` or `module.app.aws_instance.web[0]`.")
				continue
			}
			if !slices.Contains(replace, addr) {
				replace = append(replace, addr)
			}
		default:
			fail("`" + tok + "` is not an option of `" + Prefix + " " + string(verb) + "`.")
		}
	}
	return keys, replace, refreshOnly, invalid
}

func (c *Command) checkVariant() string {
	switch {
	case len(c.Replace) > 0 && c.RefreshOnly:
		return "`" + OptionReplace + "` and `" + OptionRefreshOnly + "` cannot be combined; request each plan in a comment of its own."
	case len(c.Replace) > 0 && len(c.Stacks) != 1:
		return "`" + OptionReplace + "` needs exactly one stack, since resource addresses are relative to a stack: `" + Prefix + " plan <stack> " + OptionReplace + " <address>`."
	case c.RefreshOnly && len(c.Stacks) == 0:
		return "`" + OptionRefreshOnly + "` needs the stacks to plan: `" + Prefix + " plan " + OptionRefreshOnly + " <stack>…`."
	}
	return ""
}

// CanonicalAddress parses addr as Terraform and OpenTofu parse a -replace
// address, such as aws_instance.web[0] or
// module.app["blue"].aws_instance.web["a"], and returns it in the form their
// plans write it, so aws_instance.web["\u0061"] becomes aws_instance.web["a"]
// and Terraform's optional resource. prefix is dropped.
// ok is false unless addr is the address of a managed resource or resource
// instance.
func CanonicalAddress(addr string) (canonical string, ok bool) {
	traversal, diags := hclsyntax.ParseTraversalAbs([]byte(addr), "", hcl.InitialPos)
	if diags.HasErrors() {
		return "", false
	}
	var parts []string
	keyed := map[int]bool{}
	for _, step := range traversal {
		switch step := step.(type) {
		case hcl.TraverseRoot:
			parts = append(parts, step.Name)
		case hcl.TraverseAttr:
			parts = append(parts, step.Name)
		case hcl.TraverseIndex:
			key, ok := instanceKey(step.Key)
			if !ok || keyed[len(parts)-1] {
				return "", false
			}
			keyed[len(parts)-1] = true
			parts[len(parts)-1] += key
		default:
			return "", false
		}
	}
	i := 0
	for len(parts)-i > 2 && parts[i] == "module" {
		i += 2
	}
	if len(parts)-i == 3 && parts[i] == "resource" && !keyed[i] {
		parts = slices.Delete(parts, i, i+1)
		keyed[i], keyed[i+1] = keyed[i+1], keyed[i+2]
	}
	if len(parts)-i != 2 || keyed[i] || slices.Contains(reservedRoots, parts[i]) {
		return "", false
	}
	return strings.Join(parts, "."), true
}

// reservedRoots are the names Terraform refuses as the type of a managed resource.
var reservedRoots = []string{"arg", "count", "data", "each", "ephemeral", "lazy", "list", "local", "module", "path", "resource", "self", "template", "terraform", "var"}

func instanceKey(key cty.Value) (string, bool) {
	switch key.Type() {
	case cty.String:
		return "[" + quotedString(key.AsString()) + "]", true
	case cty.Number:
		var n int
		if err := gocty.FromCtyValue(key, &n); err != nil {
			return "", false
		}
		return "[" + strconv.Itoa(n) + "]", true
	}
	return "", false
}

// quotedString quotes s the way Terraform and OpenTofu quote an instance key.
func quotedString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i, r := range s {
		switch r {
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '$', '%':
			b.WriteRune(r)
			if strings.HasPrefix(s[i+1:], "{") {
				b.WriteRune(r)
			}
		default:
			switch {
			case unicode.IsPrint(r):
				b.WriteRune(r)
			case r < 0x10000:
				fmt.Fprintf(&b, `\u%04x`, r)
			default:
				fmt.Fprintf(&b, `\U%08x`, r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func stackKeys(tokens []string) []string {
	var keys []string
	seen := map[string]bool{}
	for _, tok := range tokens {
		for _, part := range strings.FieldsFunc(tok, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
			key := config.NormalizePath(strings.Trim(part, "`"))
			if key == "" {
				key = part
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			keys = append(keys, key)
		}
	}
	return keys
}

type fenceState struct {
	open   bool
	char   byte
	width  int
	indent int
}

func openFence(trimmed string) (fenceState, bool) {
	if trimmed == "" || (trimmed[0] != '`' && trimmed[0] != '~') {
		return fenceState{}, false
	}
	c := trimmed[0]
	n := runLength(trimmed, c)
	if n < 3 {
		return fenceState{}, false
	}
	if c == '`' && strings.IndexByte(trimmed[n:], '`') >= 0 {
		return fenceState{}, false
	}
	return fenceState{open: true, char: c, width: n}, true
}

func (f fenceState) closes(line string) bool {
	if in := indentation(line); in >= 4 && in > f.indent {
		return false
	}
	t := strings.TrimSpace(line)
	n := runLength(t, f.char)
	return n >= f.width && n == len(t)
}

func indentation(line string) int {
	col := 0
	for _, r := range line {
		switch r {
		case ' ':
			col++
		case '\t':
			col += 4 - col%4
		default:
			return col
		}
	}
	return col
}

func runLength(s string, c byte) int {
	n := 0
	for n < len(s) && s[n] == c {
		n++
	}
	return n
}

var variantHelp = [][2]string{
	{Prefix + " plan <stack> " + OptionReplace + " <address>…", "Plan one stack with `-replace` for each resource address, to force their replacement through the apply gate; the next plan of the stack is an ordinary one again"},
	{Prefix + " plan " + OptionRefreshOnly + " <stack…>", "Plan the named stacks with `-refresh-only`: applying it writes the changes made outside Terraform or OpenTofu into state and changes no infrastructure; refused for a stack whose current plan has changes"},
}

// HelpText returns the Markdown reply to "stackorder help" in a repository
// whose default-branch configuration enables o.
func HelpText(o Offer) string {
	var b strings.Builder
	b.WriteString("**Stackorder commands**\n\n")
	b.WriteString("Post a command on a line of its own in a pull request comment. ")
	b.WriteString("Stack keys are repository relative paths such as `stacks/prod/vpc`, ")
	b.WriteString("with `:instance` appended to name one instance of the directory; ")
	b.WriteString("without keys a command covers every affected stack.\n\n")
	b.WriteString("| Command | What it does |\n| --- | --- |\n")
	for _, v := range Offered(o) {
		b.WriteString("| `" + v.Usage() + "` | " + v.Description() + " |\n")
		if v == Plan {
			for _, row := range variantHelp {
				b.WriteString("| `" + row[0] + "` | " + row[1] + " |\n")
			}
		}
	}
	if o.OnMerge {
		b.WriteString("\n" + OnMergeNote + "\n")
	}
	b.WriteString("\nLines inside code blocks and quoted replies are ignored.\n")
	return b.String()
}
