package scan

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func TestScanFailsOnSyntaxErrors(t *testing.T) {
	tofu := "tool: tofu\n"
	tests := []struct {
		name   string
		files  map[string]string
		config *v1.RepoConfig
		want   []string
	}{
		{
			name: "an unclosed block that hides the backend",
			files: map[string]string{
				"stacks/prod/vpc/main.tf":    s3Block("b", "vpc.tfstate"),
				"stacks/prod/app/backend.tf": "locals {\n" + s3Block("b", "app.tfstate"),
				"stacks/prod/app/main.tf":    remoteStateBlock("vpc", "b", "vpc.tfstate"),
			},
			want: []string{"stacks/prod/app/backend.tf:1: Unclosed configuration block"},
		},
		{
			name: "an unterminated string that hides a terraform_remote_state block",
			files: map[string]string{
				"stacks/prod/vpc/main.tf": s3Block("b", "vpc.tfstate"),
				"stacks/prod/app/backend.tf": "terraform {\n  backend \"s3\" {\n    bucket = \"b\"\n    key    = \"app.tfstate\"\n    region = \"eu-west-1\n  }\n}\n" +
					remoteStateBlock("vpc", "b", "vpc.tfstate"),
			},
			want: []string{
				"stacks/prod/app/backend.tf:5: Invalid multi-line string",
				"stacks/prod/app/backend.tf:5: Unterminated template string",
				"stacks/prod/app/backend.tf:6: Invalid multi-line string",
				"stacks/prod/app/backend.tf:7: Invalid multi-line string",
				"stacks/prod/app/backend.tf:8: Invalid multi-line string",
				"stacks/prod/app/backend.tf:9: Invalid multi-line string",
				"stacks/prod/app/backend.tf:10: Invalid multi-line string",
				"stacks/prod/app/backend.tf:11: Invalid multi-line string",
				"stacks/prod/app/backend.tf:12: Invalid multi-line string",
				"stacks/prod/app/backend.tf:13: Invalid multi-line string",
				"stacks/prod/app/backend.tf:14: Invalid multi-line string",
			},
		},
		{
			name: "a syntax error that hides a module call",
			files: map[string]string{
				"stacks/a/backend.tf":  s3Block("b", "a.tfstate"),
				"stacks/a/main.tf":     "locals {\n  zones = \n}\n" + moduleBlock("net", "../../modules/net"),
				"modules/net/main.tf":  "",
				"modules/net/zones.tf": "locals {}\n",
			},
			want: []string{"stacks/a/main.tf:2: Invalid expression"},
		},
		{
			name: "a local module outside modules.paths",
			files: map[string]string{
				"stacks/a/main.tf": s3Block("b", "a.tfstate") + moduleBlock("net", "../../lib/net"),
				"lib/net/main.tf":  "module \"zone\" {\n  source = \"./zone\"\n",
			},
			want: []string{"lib/net/main.tf:1: Unclosed configuration block"},
		},
		{
			name:  "a modules.paths directory no stack calls",
			files: map[string]string{"modules/unused/main.tf": "variable \"x\" {\n  type = \n}\n"},
			want:  []string{"modules/unused/main.tf:2: Invalid expression"},
		},
		{
			name: "an OpenTofu file of a module a tofu stack calls",
			files: map[string]string{
				"stacks/a/main.tf":          s3Block("b", "a.tfstate") + moduleBlock("m", "../../modules/m"),
				"stacks/a/.stackorder.yaml": tofu,
				"modules/m/main.tf":         "",
				"modules/m/zones.tofu":      "module \"zone\" {\n",
			},
			want: []string{"modules/m/zones.tofu:1: Unclosed configuration block"},
		},
		{
			name:  "a discovered directory without a backend",
			files: map[string]string{"stacks/templates/main.tf": "resource \"x\" \"y\" {\n"},
			want:  []string{"stacks/templates/main.tf:1: Unclosed configuration block"},
		},
		{
			name: "a JSON configuration file",
			files: map[string]string{
				"stacks/a/main.tf":      s3Block("b", "a.tfstate"),
				"stacks/a/net.tf.json":  `{"module": `,
				"stacks/b/main.tf.json": `{"terraform": {"backend": {"s3": {}}}}`,
			},
			want: []string{
				"stacks/a/net.tf.json:1: Root value must be object",
				"stacks/a/net.tf.json:1: Unclosed object",
				"stacks/a/net.tf.json:1: Missing value",
			},
		},
		{
			name: "a JSON template string that hides a stackorder_outputs edge",
			files: map[string]string{
				"stacks/p/main.tf":       s3Block("b", "p.tfstate"),
				"stacks/a/main.tf":       s3Block("b", "a.tfstate"),
				"stacks/a/reads.tf.json": `{"data": {"stackorder_outputs": {"p": {"stack": "${var.producer"}}}}`,
			},
			want: []string{"stacks/a/reads.tf.json:1: Unclosed template interpolation sequence"},
		},
		{
			name: "a JSON template string in a terraform_remote_state config",
			files: map[string]string{
				"stacks/vpc/main.tf":     s3Block("b", "vpc.tfstate"),
				"stacks/app/main.tf":     s3Block("b", "app.tfstate"),
				"stacks/app/vpc.tf.json": "{\"data\": {\"terraform_remote_state\": {\"vpc\": {\n  \"backend\": \"s3\",\n  \"config\": {\"bucket\": \"b\", \"key\": \"${\\\"vpc.tfstate\\\"\"}\n}}}}",
			},
			want: []string{"stacks/app/vpc.tf.json:3: Unclosed template interpolation sequence"},
		},
		{
			name: "a JSON template string in a module argument that names a stack",
			files: map[string]string{
				"stacks/p/main.tf":       s3Block("b", "p.tfstate"),
				"stacks/a/main.tf":       s3Block("b", "a.tfstate"),
				"stacks/a/net.tf.json":   `{"module": {"net": {"source": "../../modules/net", "producer": "${\"stacks/p\""}}}`,
				"modules/net/main.tf":    "variable \"producer\" {}\n",
				"modules/net/outputs.tf": "data \"stackorder_outputs\" \"p\" {\n  stack = var.producer\n}\n",
			},
			want: []string{"stacks/a/net.tf.json:1: Unclosed template interpolation sequence"},
		},
		{
			name:  "a JSON template string in a modules.paths directory no stack calls",
			files: map[string]string{"modules/unused/main.tf.json": `{"data": {"stackorder_outputs": {"p": {"stack": "${var.producer"}}}}`},
			want:  []string{"modules/unused/main.tf.json:1: Unclosed template interpolation sequence"},
		},
		{
			name: "a JSON template string in a module argument no stackorder_outputs block reads",
			files: map[string]string{
				"stacks/a/main.tf":     s3Block("b", "a.tfstate"),
				"stacks/a/net.tf.json": `{"module": {"net": {"source": "../../modules/net", "zones": "${var.zones"}}}`,
				"modules/net/main.tf":  "variable \"zones\" {}\n",
			},
			want: []string{"stacks/a/net.tf.json:1: Unclosed template interpolation sequence"},
		},
		{
			name: "a JSON template string in a terraform_remote_state config of a module",
			files: map[string]string{
				"stacks/a/main.tf":        s3Block("b", "a.tfstate") + moduleBlock("net", "../../modules/net"),
				"modules/net/vpc.tf.json": `{"data": {"terraform_remote_state": {"vpc": {"backend": "s3", "config": {"key": "${var.key"}}}}}`,
			},
			want: []string{"modules/net/vpc.tf.json:1: Unclosed template interpolation sequence"},
		},
		{
			name: "a JSON template string that parses",
			files: map[string]string{
				"stacks/p/main.tf":       s3Block("b", "p.tfstate"),
				"stacks/a/main.tf":       s3Block("b", "a.tfstate"),
				"stacks/a/net.tf.json":   `{"module": {"net": {"source": "../../modules/net", "producer": "${\"stacks/p\"}"}}}`,
				"modules/net/main.tf":    "variable \"producer\" {}\n",
				"modules/net/outputs.tf": "data \"stackorder_outputs\" \"p\" {\n  stack = var.producer\n}\n",
			},
		},
		{
			name: "every file is reported once, sorted",
			files: map[string]string{
				"stacks/b/main.tf":    s3Block("b", "b.tfstate") + moduleBlock("m", "../../modules/m") + "locals {\n",
				"stacks/a/main.tf":    s3Block("b", "a.tfstate") + moduleBlock("m", "../../modules/m"),
				"stacks/a/extra.tf":   "output \"x\" {\n  value = \n}\n",
				"modules/m/main.tf":   "locals {\n  a = \n}\n",
				"modules/m/README.md": "not configuration\n",
			},
			want: []string{
				"modules/m/main.tf:2: Invalid expression",
				"stacks/a/extra.tf:2: Invalid expression",
				"stacks/b/main.tf:10: Unclosed configuration block",
			},
		},
		{
			name: "an excluded directory is not read",
			files: map[string]string{
				"stacks/a/main.tf":         s3Block("b", "a.tfstate"),
				"stacks/templates/main.tf": "resource \"x\" \"y\" {\n",
			},
			config: &v1.RepoConfig{Stacks: v1.StacksConfig{Exclude: []string{"stacks/templates"}}},
		},
		{
			name: "a directory outside stacks.discover is not read",
			files: map[string]string{
				"stacks/a/main.tf":     s3Block("b", "a.tfstate"),
				"docs/example/main.tf": "resource \"x\" \"y\" {\n",
			},
		},
		{
			name: "a .tf file that a .tofu file replaces in a module only tofu stacks call is not read",
			files: map[string]string{
				"stacks/a/main.tf":          s3Block("b", "a.tfstate") + moduleBlock("m", "../../modules/m"),
				"stacks/a/.stackorder.yaml": tofu,
				"modules/m/main.tf":         "module \"sub\" {\n",
				"modules/m/main.tofu":       moduleBlock("sub", "./sub"),
				"modules/m/sub/main.tf":     "locals {\n",
				"modules/m/sub/main.tofu":   "",
			},
		},
		{
			name: "a module that only a module's unused Terraform view calls is not read",
			files: map[string]string{
				"stacks/a/main.tf":          s3Block("b", "a.tfstate") + moduleBlock("m", "../../modules/m"),
				"stacks/a/.stackorder.yaml": tofu,
				"modules/m/main.tf":         moduleBlock("unused", "../../lib/unused"),
				"modules/m/main.tofu":       "",
				"lib/unused/main.tf":        "locals {\n",
			},
		},
		{
			name: "a module that a module's unused Terraform view calls is read when a stack calls it",
			files: map[string]string{
				"stacks/a/main.tf":          s3Block("b", "a.tfstate") + moduleBlock("m", "../../modules/m"),
				"stacks/a/.stackorder.yaml": tofu,
				"stacks/b/main.tf":          s3Block("b", "b.tfstate") + moduleBlock("lib", "../../lib/unused"),
				"modules/m/main.tf":         moduleBlock("unused", "../../lib/unused"),
				"modules/m/main.tofu":       "",
				"lib/unused/main.tf":        "locals {\n",
			},
			want: []string{"lib/unused/main.tf:1: Unclosed configuration block"},
		},
		{
			name: "a JSON template string in a module's unused Terraform view is not read",
			files: map[string]string{
				"stacks/a/main.tf":          s3Block("b", "a.tfstate") + moduleBlock("m", "../../modules/m"),
				"stacks/a/.stackorder.yaml": tofu,
				"modules/m/main.tf.json":    `{"module": {"sub": {"source": "./sub", "zones": "${var.zones"}}}`,
				"modules/m/main.tofu.json":  `{}`,
			},
		},
		{
			name: "a file a module's unused Terraform view parses first is reported for its OpenTofu view",
			files: map[string]string{
				"stacks/a/main.tf":          s3Block("b", "a.tfstate") + moduleBlock("m", "../../modules/m"),
				"stacks/a/.stackorder.yaml": tofu,
				"modules/m/main.tf":         "",
				"modules/m/zones.tf":        "locals {\n",
			},
			want: []string{"modules/m/zones.tf:1: Unclosed configuration block"},
		},
		{
			name: "an excluded modules.paths directory is read",
			files: map[string]string{
				"modules/template/main.tf": "resource \"x\" \"y\" {\n",
			},
			config: &v1.RepoConfig{Stacks: v1.StacksConfig{Exclude: []string{"modules/template"}}},
			want:   []string{"modules/template/main.tf:1: Unclosed configuration block"},
		},
		{
			name: "a .tf file that a .tofu file replaces is not read",
			files: map[string]string{
				"stacks/a/main.tf":          "terraform {\n",
				"stacks/a/main.tofu":        s3Block("b", "a.tfstate"),
				"stacks/a/.stackorder.yaml": tofu,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for rel, content := range tt.files {
				writeFile(t, root, rel, content)
			}
			g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, Config: tt.config})
			if tt.want == nil {
				if err != nil {
					t.Fatalf("Scan: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected a syntax error, got graph %+v", g)
			}
			if !errors.Is(err, ErrParse) {
				t.Errorf("errors.Is(%v, ErrParse) = false", err)
			}
			var got []string
			for _, pe := range ParseErrors(err) {
				got = append(got, pe.Error())
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("ParseErrors mismatch (-want +got):\n%s", diff)
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err, want)
				}
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	a := &ParseError{File: "a.tf", Line: 2, Column: 3, Summary: "Invalid expression"}
	b := &ParseError{File: "b.tf", Summary: "Unreadable"}
	tests := []struct {
		name string
		err  error
		want []*ParseError
	}{
		{name: "nil", err: nil},
		{name: "unrelated", err: errors.New("x")},
		{name: "single", err: a, want: []*ParseError{a}},
		{name: "wrapped and joined", err: fmt.Errorf("scan .: %w", fmt.Errorf("%w: %w", ErrParse, errors.Join(a, b))), want: []*ParseError{a, b}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if diff := cmp.Diff(tt.want, ParseErrors(tt.err)); diff != "" {
				t.Errorf("ParseErrors mismatch (-want +got):\n%s", diff)
			}
		})
	}
	if got, want := a.Error(), "a.tf:2: Invalid expression"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	if got, want := b.Error(), "b.tf: Unreadable"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}
