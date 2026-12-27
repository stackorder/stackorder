package command

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		want   *Command
		wantOK bool
	}{
		{name: "empty body", body: ""},
		{name: "prose only", body: "Looks good to me, ship it."},
		{name: "bare plan", body: "stackorder plan", wantOK: true,
			want: &Command{Verb: Plan, Raw: "stackorder plan"}},
		{name: "bare apply", body: "stackorder apply", wantOK: true,
			want: &Command{Verb: Apply, Raw: "stackorder apply"}},
		{name: "bare unlock", body: "stackorder unlock", wantOK: true,
			want: &Command{Verb: Unlock, Raw: "stackorder unlock"}},
		{name: "cancel", body: "stackorder Cancel", wantOK: true,
			want: &Command{Verb: Cancel, Raw: "stackorder Cancel"}},
		{name: "cancel ignores trailing tokens", body: "stackorder cancel stacks/prod/vpc", wantOK: true,
			want: &Command{Verb: Cancel, Raw: "stackorder cancel stacks/prod/vpc"}},
		{name: "help", body: "stackorder help", wantOK: true,
			want: &Command{Verb: Help, Raw: "stackorder help"}},
		{name: "help ignores trailing tokens", body: "stackorder help me please", wantOK: true,
			want: &Command{Verb: Help, Raw: "stackorder help me please"}},
		{name: "apply with stacks", body: "stackorder apply stacks/prod/vpc stacks/prod/eks", wantOK: true,
			want: &Command{Verb: Apply, Stacks: []string{"stacks/prod/vpc", "stacks/prod/eks"}, Raw: "stackorder apply stacks/prod/vpc stacks/prod/eks"}},
		{name: "prefix and verb case insensitive", body: "StackOrder APPLY stacks/prod/vpc", wantOK: true,
			want: &Command{Verb: Apply, Stacks: []string{"stacks/prod/vpc"}, Raw: "StackOrder APPLY stacks/prod/vpc"}},
		{name: "surrounding whitespace trimmed", body: "   stackorder   plan\t stacks/a  \r\n", wantOK: true,
			want: &Command{Verb: Plan, Stacks: []string{"stacks/a"}, Raw: "stackorder   plan\t stacks/a"}},
		{name: "indented code block", body: "Try this:\n\n    stackorder apply stacks/prod/vpc\n"},
		{name: "tab indented code block", body: "\tstackorder apply"},
		{name: "spaces and tab reach the code indent", body: "  \tstackorder apply"},
		{name: "indented code then real command", body: "    stackorder apply\n\nstackorder plan", wantOK: true,
			want: &Command{Verb: Plan, Raw: "stackorder plan"}},
		{name: "keys normalised", body: "stackorder plan ./stacks/prod/vpc/ stacks\\staging\\vpc /stacks/dev//vpc", wantOK: true,
			want: &Command{Verb: Plan, Stacks: []string{"stacks/prod/vpc", "stacks/staging/vpc", "stacks/dev/vpc"}, Raw: "stackorder plan ./stacks/prod/vpc/ stacks\\staging\\vpc /stacks/dev//vpc"}},
		{name: "workspace suffix kept", body: "stackorder apply stacks/prod/vpc:blue stacks/prod/vpc:default", wantOK: true,
			want: &Command{Verb: Apply, Stacks: []string{"stacks/prod/vpc:blue", "stacks/prod/vpc"}, Raw: "stackorder apply stacks/prod/vpc:blue stacks/prod/vpc:default"}},
		{name: "duplicates removed", body: "stackorder plan stacks/a ./stacks/a stacks/a/", wantOK: true,
			want: &Command{Verb: Plan, Stacks: []string{"stacks/a"}, Raw: "stackorder plan stacks/a ./stacks/a stacks/a/"}},
		{name: "commas and backticks", body: "stackorder unlock `stacks/a`, stacks/b,stacks/c", wantOK: true,
			want: &Command{Verb: Unlock, Stacks: []string{"stacks/a", "stacks/b", "stacks/c"}, Raw: "stackorder unlock `stacks/a`, stacks/b,stacks/c"}},
		{name: "keys that normalise to nothing are kept as typed", body: "stackorder apply . , / ./", wantOK: true,
			want: &Command{Verb: Apply, Stacks: []string{".", "/", "./"}, Raw: "stackorder apply . , / ./"}},
		{name: "empty backticks are kept as typed", body: "stackorder apply ``", wantOK: true,
			want: &Command{Verb: Apply, Stacks: []string{"``"}, Raw: "stackorder apply ``"}},
		{name: "separators alone name no stack", body: "stackorder plan , ,,", wantOK: true,
			want: &Command{Verb: Plan, Raw: "stackorder plan , ,,"}},
		{name: "command after prose", body: "Thanks for the review.\n\nstackorder apply stacks/prod/vpc\n", wantOK: true,
			want: &Command{Verb: Apply, Stacks: []string{"stacks/prod/vpc"}, Raw: "stackorder apply stacks/prod/vpc"}},
		{name: "first matching line wins", body: "stackorder plan stacks/a\nstackorder apply stacks/b", wantOK: true,
			want: &Command{Verb: Plan, Stacks: []string{"stacks/a"}, Raw: "stackorder plan stacks/a"}},
		{name: "unknown verb skipped for a later line", body: "stackorder aplly\nstackorder apply", wantOK: true,
			want: &Command{Verb: Apply, Raw: "stackorder apply"}},
		{name: "prose starting with the name", body: "Stackorder is great at this."},
		{name: "prefix alone", body: "stackorder"},
		{name: "prefix not first token", body: "please stackorder apply"},
		{name: "prefix glued to punctuation", body: "stackorder: apply\n@stackorder apply\n/stackorder apply"},
		{name: "prefix inside inline code", body: "Run `stackorder apply` when ready."},
		{name: "list item", body: "- stackorder apply"},
		{name: "quoted reply", body: "> stackorder apply stacks/prod/vpc\n\nWhy did this fail?"},
		{name: "nested quote with leading space", body: "  >> stackorder apply"},
		{name: "quote then real command", body: "> stackorder apply\n\nstackorder plan", wantOK: true,
			want: &Command{Verb: Plan, Raw: "stackorder plan"}},
		{name: "backtick fence", body: "```\nstackorder apply\n```"},
		{name: "tilde fence with info string", body: "~~~ text\nstackorder apply\n~~~"},
		{name: "command after fence", body: "```sh\nstackorder apply stacks/a\n```\nstackorder plan stacks/b", wantOK: true,
			want: &Command{Verb: Plan, Stacks: []string{"stacks/b"}, Raw: "stackorder plan stacks/b"}},
		{name: "longer fence needs longer close", body: "````\n```\nstackorder apply\n````\nstackorder unlock", wantOK: true,
			want: &Command{Verb: Unlock, Raw: "stackorder unlock"}},
		{name: "mismatched fence char does not close", body: "```\n~~~\nstackorder apply\n"},
		{name: "closing fence with trailing text does not close", body: "```\n``` not closed\nstackorder apply\n"},
		{name: "unclosed fence swallows the rest", body: "```hcl\nresource {}\nstackorder apply"},
		{name: "indented fence in a list", body: "- step:\n  ```\n  stackorder apply\n  ```\n"},
		{name: "fence line indented as code does not close", body: "```\n    ```\nstackorder apply\n```\n"},
		{name: "closing fence indented up to three spaces", body: "```\nstackorder apply\n   ```\nstackorder plan", wantOK: true,
			want: &Command{Verb: Plan, Raw: "stackorder plan"}},
		{name: "fence nested in a list closes at its own indent", body: "1. a\n   - b\n\n     ```\n     stackorder apply\n     ```\n\nstackorder unlock", wantOK: true,
			want: &Command{Verb: Unlock, Raw: "stackorder unlock"}},
		{name: "backticks in info string are not a fence", body: "``` `x`\nstackorder plan", wantOK: true,
			want: &Command{Verb: Plan, Raw: "stackorder plan"}},
		{name: "two backticks are not a fence", body: "``\nstackorder help", wantOK: true,
			want: &Command{Verb: Help, Raw: "stackorder help"}},
		{name: "quoted fence does not open", body: "> ```\nstackorder help", wantOK: true,
			want: &Command{Verb: Help, Raw: "stackorder help"}},
		{name: "windows line endings", body: "hi\r\nstackorder apply stacks/a\r\n", wantOK: true,
			want: &Command{Verb: Apply, Stacks: []string{"stacks/a"}, Raw: "stackorder apply stacks/a"}},
		{name: "break-glass reads the reason from the lines below", body: "Incident 42.\n\nstackorder Break-Glass stacks/prod/vpc\n\nNAT gateway down in us-east-1;\n  on-call is the only reviewer.\r\n", wantOK: true,
			want: &Command{Verb: BreakGlass, Stacks: []string{"stacks/prod/vpc"}, Raw: "stackorder Break-Glass stacks/prod/vpc",
				Reason: "NAT gateway down in us-east-1;\n  on-call is the only reviewer."}},
		{name: "break-glass without a reason", body: "stackorder break-glass\n  \n", wantOK: true,
			want: &Command{Verb: BreakGlass, Raw: "stackorder break-glass"}},
		{name: "text before the command is not a reason", body: "the reason\nstackorder break-glass", wantOK: true,
			want: &Command{Verb: BreakGlass, Raw: "stackorder break-glass"}},
		{name: "waive names the check, then the stacks", body: "stackorder waive `policy` stacks/prod/vpc, stacks/prod/app:blue\nTemporary rule for the migration.\n", wantOK: true,
			want: &Command{Verb: Waive, Check: "policy", Stacks: []string{"stacks/prod/vpc", "stacks/prod/app:blue"},
				Raw: "stackorder waive `policy` stacks/prod/vpc, stacks/prod/app:blue", Reason: "Temporary rule for the migration."}},
		{name: "waive reads the reason after a lone --", body: "stackorder Waive cost -- accepted by finance\nticket FIN-12", wantOK: true,
			want: &Command{Verb: Waive, Check: "cost", Raw: "stackorder Waive cost -- accepted by finance", Reason: "accepted by finance\nticket FIN-12"}},
		{name: "waive with stacks and a reason on the line", body: "stackorder waive policy stacks/a -- ok", wantOK: true,
			want: &Command{Verb: Waive, Check: "policy", Stacks: []string{"stacks/a"}, Raw: "stackorder waive policy stacks/a -- ok", Reason: "ok"}},
		{name: "waive without a check", body: "stackorder waive", wantOK: true,
			want: &Command{Verb: Waive, Raw: "stackorder waive", Invalid: "Name the check to waive: `stackorder waive <check> [stack…]`."}},
		{name: "waive with only a reason", body: "stackorder waive -- because", wantOK: true,
			want: &Command{Verb: Waive, Raw: "stackorder waive -- because", Reason: "because", Invalid: "Name the check to waive: `stackorder waive <check> [stack…]`."}},
		{name: "waive a check named like an option", body: "stackorder waive --policy stacks/a -- accepted", wantOK: true,
			want: &Command{Verb: Waive, Check: "--policy", Stacks: []string{"stacks/a"}, Raw: "stackorder waive --policy stacks/a -- accepted", Reason: "accepted"}},
		{name: "waive with an invalid check name", body: "stackorder waive stacks/prod/vpc", wantOK: true,
			want: &Command{Verb: Waive, Raw: "stackorder waive stacks/prod/vpc",
				Invalid: "`stacks/prod/vpc` is not the name of a check, which is 1 to 64 letters, digits, '-', '_' or '.': `stackorder waive <check> [stack…]`."}},
		{name: "waive takes no plan option", body: "stackorder waive policy --refresh-only stacks/a", wantOK: true,
			want: &Command{Verb: Waive, Check: "policy", Stacks: []string{"stacks/a"}, Raw: "stackorder waive policy --refresh-only stacks/a",
				Invalid: "`--refresh-only` is an option of `stackorder plan` only."}},
		{name: "apply takes no reason", body: "stackorder apply\nbecause", wantOK: true,
			want: &Command{Verb: Apply, Raw: "stackorder apply"}},
		{name: "non-breaking space separates tokens", body: "stackorder plan stacks/a", wantOK: true,
			want: &Command{Verb: Plan, Stacks: []string{"stacks/a"}, Raw: "stackorder plan stacks/a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := Parse(tt.body)
			require.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestVerbs(t *testing.T) {
	tests := []struct {
		verb        Verb
		valid       bool
		takesStacks bool
		usage       string
	}{
		{Plan, true, true, "stackorder plan [stack…]"},
		{Apply, true, true, "stackorder apply [stack…]"},
		{BreakGlass, true, true, "stackorder break-glass [stack…]"},
		{Waive, true, true, "stackorder waive <check> [stack…]"},
		{Cancel, true, false, "stackorder cancel"},
		{Unlock, true, true, "stackorder unlock [stack…]"},
		{Help, true, false, "stackorder help"},
		{Verb("destroy"), false, false, "stackorder destroy"},
		{Verb(""), false, false, "stackorder "},
	}
	for _, tt := range tests {
		t.Run(string(tt.verb), func(t *testing.T) {
			assert.Equal(t, tt.valid, tt.verb.Valid())
			assert.Equal(t, tt.takesStacks, tt.verb.TakesStacks())
			assert.Equal(t, tt.usage, tt.verb.Usage())
			if tt.valid {
				assert.NotEmpty(t, tt.verb.Description())
			} else {
				assert.Empty(t, tt.verb.Description())
			}
		})
	}
	assert.Equal(t, []Verb{Plan, Apply, BreakGlass, Waive, Cancel, Unlock, Help}, Verbs())
	for _, v := range Verbs() {
		assert.Equal(t, v == BreakGlass || v == Waive, v.TakesReason(), v)
	}
}

func TestCommandString(t *testing.T) {
	tests := []struct {
		cmd  Command
		want string
	}{
		{Command{Verb: Plan}, "stackorder plan"},
		{Command{Verb: Apply, Stacks: []string{"stacks/a", "stacks/b:blue"}}, "stackorder apply stacks/a stacks/b:blue"},
		{Command{Verb: Help}, "stackorder help"},
		{Command{Verb: Cancel}, "stackorder cancel"},
		{Command{Verb: BreakGlass, Stacks: []string{"stacks/a"}}, "stackorder break-glass stacks/a"},
		{Command{Verb: Waive, Check: "policy"}, "stackorder waive policy"},
		{Command{Verb: Waive, Check: "cost", Stacks: []string{"stacks/a", "stacks/b:blue"}}, "stackorder waive cost stacks/a stacks/b:blue"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.cmd.String())
			parsed, ok := Parse(tt.cmd.String())
			require.True(t, ok)
			assert.Equal(t, tt.cmd.Verb, parsed.Verb)
			assert.Equal(t, tt.cmd.Check, parsed.Check)
			assert.Equal(t, tt.cmd.Stacks, parsed.Stacks)
			assert.True(t, tt.cmd.RoundTrips())
		})
	}
}

func TestCommandRoundTrips(t *testing.T) {
	assert.True(t, Command{Verb: Apply}.RoundTrips())
	assert.True(t, Command{Verb: Apply, Stacks: []string{"stacks/a", "stacks/b:blue"}}.RoundTrips())
	for _, key := range []string{"stacks/a,b", "stacks/a b", "stacks/`a`"} {
		assert.False(t, Command{Verb: Apply, Stacks: []string{key}}.RoundTrips(), key)
	}
}

func TestOffered(t *testing.T) {
	assert.Equal(t, Verbs(), Offered(Offer{BreakGlass: true, Waive: true}))
	assert.Equal(t, []Verb{Plan, Apply, Cancel, Unlock, Help}, Offered(Offer{}))
	assert.Equal(t, []Verb{Plan, Cancel, Unlock, Help}, Offered(Offer{OnMerge: true}))
	assert.Equal(t, []Verb{Plan, Cancel, Unlock, Help}, Offered(Offer{OnMerge: true, BreakGlass: true}), "an on_merge repository breaks no glass")
	assert.Equal(t, []Verb{Plan, Waive, Cancel, Unlock, Help}, Offered(Offer{OnMerge: true, Waive: true}), "an on_merge repository waives checks before the merge")
	assert.Equal(t, []Verb{Plan, Apply, BreakGlass, Waive, Cancel, Unlock, Help}, Verbs(), "Offered must not change the verbs")
}

func TestHelpText(t *testing.T) {
	help := HelpText(Offer{BreakGlass: true, Waive: true})
	for _, v := range Verbs() {
		assert.Contains(t, help, "`"+v.Usage()+"`")
		assert.Contains(t, help, v.Description())
	}
	assert.NotContains(t, help, "on_merge")
	assert.NotContains(t, HelpText(Offer{}), BreakGlass.Usage(), "a repository without apply.break_glass does not offer it")
	assert.NotContains(t, HelpText(Offer{BreakGlass: true}), Waive.Usage(), "a repository without apply.check_owners does not offer it")
	_, ok := Parse(help)
	assert.False(t, ok, "help text must not parse as a command")
	assert.True(t, strings.HasSuffix(help, "\n"))
}

func TestHelpTextOnMerge(t *testing.T) {
	help := HelpText(Offer{OnMerge: true, BreakGlass: true, Waive: true})
	for _, v := range []Verb{Plan, Waive, Unlock, Help} {
		assert.Contains(t, help, "| `"+v.Usage()+"` | "+v.Description()+" |")
	}
	assert.NotContains(t, help, "`"+Apply.Usage()+"`")
	assert.NotContains(t, help, Apply.Description())
	assert.NotContains(t, help, BreakGlass.Usage())
	assert.Contains(t, help, OnMergeNote)
	_, ok := Parse(help)
	assert.False(t, ok, "help text must not parse as a command")
	assert.True(t, strings.HasSuffix(help, "\n"))
}

func TestParsePlanVariants(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		stacks  []string
		replace []string
		refresh bool
		invalid string
	}{
		{name: "replace one address", body: "stackorder plan stacks/prod/app --replace aws_instance.web",
			stacks: []string{"stacks/prod/app"}, replace: []string{"aws_instance.web"}},
		{name: "replace before the stack, with = and backticks", body: "stackorder plan --replace=`aws_instance.web[0]` `stacks/prod/app`",
			stacks: []string{"stacks/prod/app"}, replace: []string{"aws_instance.web[0]"}},
		{name: "replace several, duplicates removed", body: `stackorder plan stacks/a --replace module.db["blue"].aws_db_instance.main --replace aws_acm_certificate.api --replace aws_acm_certificate.api`,
			stacks: []string{"stacks/a"}, replace: []string{`module.db["blue"].aws_db_instance.main`, "aws_acm_certificate.api"}},
		{name: "replace canonicalizes the address", body: `stackorder plan stacks/a --replace terraform_data.web["\u0061"] --replace terraform_data.web["a"]`,
			stacks: []string{"stacks/a"}, replace: []string{`terraform_data.web["a"]`}},
		{name: "replace refuses an invalid escape", body: `stackorder plan stacks/a --replace terraform_data.web["\q"]`, stacks: []string{"stacks/a"},
			invalid: "is not the address of a managed resource"},
		{name: "an address with a comma is not split", body: `stackorder plan stacks/a --replace aws_iam_user.u["a,b"]`,
			stacks: []string{"stacks/a"}, replace: []string{`aws_iam_user.u["a,b"]`}},
		{name: "refresh-only several stacks", body: "stackorder plan --refresh-only stacks/a, stacks/b",
			stacks: []string{"stacks/a", "stacks/b"}, refresh: true},
		{name: "refresh-only after the stack", body: "stackorder plan stacks/a --refresh-only", stacks: []string{"stacks/a"}, refresh: true},
		{name: "replace needs one stack", body: "stackorder plan --replace aws_instance.web", replace: []string{"aws_instance.web"},
			invalid: "`--replace` needs exactly one stack"},
		{name: "replace refuses two stacks", body: "stackorder plan stacks/a stacks/b --replace aws_instance.web",
			stacks: []string{"stacks/a", "stacks/b"}, replace: []string{"aws_instance.web"}, invalid: "`--replace` needs exactly one stack"},
		{name: "replace needs an address", body: "stackorder plan stacks/a --replace", stacks: []string{"stacks/a"},
			invalid: "`--replace` needs a resource address"},
		{name: "replace refuses a data source", body: "stackorder plan stacks/a --replace data.aws_ami.base", stacks: []string{"stacks/a"},
			invalid: "`data.aws_ami.base` is not the address of a managed resource"},
		{name: "replace refuses a reserved root", body: "stackorder plan stacks/a --replace var.region", stacks: []string{"stacks/a"},
			invalid: "`var.region` is not the address of a managed resource"},
		{name: "refresh-only needs a stack", body: "stackorder plan --refresh-only", refresh: true, invalid: "`--refresh-only` needs the stacks to plan"},
		{name: "replace and refresh-only are exclusive", body: "stackorder plan stacks/a --refresh-only --replace aws_instance.web",
			stacks: []string{"stacks/a"}, replace: []string{"aws_instance.web"}, refresh: true, invalid: "cannot be combined"},
		{name: "unknown option", body: "stackorder plan stacks/a --target aws_instance.web",
			stacks: []string{"stacks/a", "aws_instance.web"}, invalid: "`--target` is not an option of `stackorder plan`"},
		{name: "refresh-only takes no value", body: "stackorder plan stacks/a --refresh-only=true", stacks: []string{"stacks/a"},
			invalid: "`--refresh-only=true` is not an option"},
		{name: "options of plan only", body: "stackorder apply stacks/a --refresh-only", stacks: []string{"stacks/a"},
			invalid: "`--refresh-only` is an option of `stackorder plan` only"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := Parse(tt.body)
			require.True(t, ok)
			assert.Equal(t, tt.stacks, got.Stacks)
			assert.Equal(t, tt.replace, got.Replace)
			assert.Equal(t, tt.refresh, got.RefreshOnly)
			if tt.invalid == "" {
				assert.Empty(t, got.Invalid)
				assert.True(t, got.RoundTrips(), got.String())
			} else {
				assert.Contains(t, got.Invalid, tt.invalid)
			}
		})
	}
}

func TestCanonicalAddress(t *testing.T) {
	for addr, want := range map[string]string{
		"aws_instance.web":                                     "aws_instance.web",
		"aws_instance.web[0]":                                  "aws_instance.web[0]",
		`aws_iam_user.u["bob \"the\" builder"]`:                `aws_iam_user.u["bob \"the\" builder"]`,
		"module.app.aws_instance.web":                          "module.app.aws_instance.web",
		`module.app["blue"].module.db[2].aws_db_instance.main`: `module.app["blue"].module.db[2].aws_db_instance.main`,
		"_x.y-z":                                "_x.y-z",
		"null_resource.a-1":                     "null_resource.a-1",
		"terraform_data.café":                   "terraform_data.café",
		`terraform_data.web["\u0061"]`:          `terraform_data.web["a"]`,
		`terraform_data.web["\u00e9"]`:          `terraform_data.web["é"]`,
		`terraform_data.web["\u00a0nb"]`:        `terraform_data.web["\u00a0nb"]`,
		`terraform_data.web["tab\tz"]`:          `terraform_data.web["tab\tz"]`,
		`terraform_data.web["b\\s"]`:            `terraform_data.web["b\\s"]`,
		`terraform_data.web["d$${x}"]`:          `terraform_data.web["d$${x}"]`,
		`terraform_data.web["p%%{y}"]`:          `terraform_data.web["p%%{y}"]`,
		`terraform_data.web["$"]`:               `terraform_data.web["$"]`,
		`module.m["k\u00221"].terraform_data.r`: `module.m["k\"1"].terraform_data.r`,
		"terraform_data.n[01]":                  "terraform_data.n[1]",
		"terraform_data.n[1e0]":                 "terraform_data.n[1]",
		"resource.terraform_data.x[0]":          "terraform_data.x[0]",
		`module.m["a"].resource.aws_instance.w`: `module.m["a"].aws_instance.w`,
		"module.resource.aws_instance.w":        "module.resource.aws_instance.w",
	} {
		got, ok := CanonicalAddress(addr)
		assert.True(t, ok, addr)
		assert.Equal(t, want, got, addr)
	}
	for _, addr := range []string{
		"", "aws_instance", "aws_instance.", ".web", "aws_instance..web", "aws_instance.web.extra", "data.aws_ami.base", "data.foo",
		"module.app", "module.app.aws_instance", "aws_instance.web[*]", "aws_instance.web[]", "aws_instance.web[a]", `aws_instance.web["a"`,
		"aws_instance.web[0]x", "aws_instance[0].web", "module[0].app.aws_instance.web", "1aws.web", "aws_instance.9web", "aws_instance.web;rm",
		`terraform_data.web["\q"]`, `terraform_data.web["${foo}"]`, `terraform_data.web["%{y}"]`, "terraform_data.n[1.5]",
		"terraform_data.n[-1]", "terraform_data.n[0x1]", `terraform_data.web["a"].foo`, "terraform_data.n[0][1]",
		"resource.x", "resource.data.x", "resource.module.x", "resource.resource.x", "resource[0].aws_instance.w", "resource.aws_instance[0].w",
		"resource.aws_instance.w.x", "module.m.resource", "module.m.resource.x", "module.m.resource.data.x",
		"var.foo", "local.foo", "path.module", "terraform.workspace", "count.index", "each.key", "self.id", "template.x", "arg.x",
		"lazy.x", "ephemeral.x", "list.x", "var.foo[0]", "module.m.var.foo", "resource.var.foo",
	} {
		_, ok := CanonicalAddress(addr)
		assert.False(t, ok, addr)
	}
}

func TestVariantString(t *testing.T) {
	replace := Command{Verb: Plan, Stacks: []string{"stacks/a"}, Replace: []string{"aws_instance.web", "aws_acm_certificate.api"}}
	assert.Equal(t, "stackorder plan stacks/a --replace aws_instance.web --replace aws_acm_certificate.api", replace.String())
	assert.True(t, replace.RoundTrips())
	assert.True(t, replace.Variant())
	refresh := Command{Verb: Plan, Stacks: []string{"stacks/a", "stacks/b"}, RefreshOnly: true}
	assert.Equal(t, "stackorder plan --refresh-only stacks/a stacks/b", refresh.String())
	assert.True(t, refresh.RoundTrips())
	assert.False(t, Command{Verb: Plan, Replace: []string{"aws_instance.web"}}.RoundTrips(), "a replacement without its stack is invalid")
	assert.False(t, Command{Verb: Plan}.Variant())
}

func TestHelpTextListsPlanVariants(t *testing.T) {
	for _, onMerge := range []bool{false, true} {
		help := HelpText(Offer{OnMerge: onMerge})
		assert.Contains(t, help, "| `stackorder plan <stack> --replace <address>…` |")
		assert.Contains(t, help, "| `stackorder plan --refresh-only <stack…>` |")
	}
}
