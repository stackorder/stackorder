package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func required(constraints ...string) []RequiredVersion {
	out := make([]RequiredVersion, 0, len(constraints))
	for i, c := range constraints {
		out = append(out, RequiredVersion{Constraint: c, Source: "stacks/app/versions.tf:" + string(rune('1'+i))})
	}
	return out
}

func TestToolVersionRange(t *testing.T) {
	tests := []struct {
		name     string
		required []RequiredVersion
		want     string
		used     []string
		skipped  []string
		wantErr  string
	}{
		{name: "at least", required: required(">= 1.11"), want: ">=1.11.0"},
		{name: "pessimistic patch", required: required("~> 1.9.0"), want: ">=1.9.0 <1.10.0"},
		{name: "pessimistic patch above zero", required: required("~> 1.9.2"), want: ">=1.9.2 <1.10.0"},
		{name: "pessimistic minor", required: required("~> 1.9"), want: ">=1.9.0 <2.0.0"},
		{name: "pessimistic major", required: required("~> 1"), want: ">=1.0.0"},
		{name: "equal", required: required("= 1.9.2"), want: "1.9.2"},
		{name: "bare version", required: required("1.9.2"), want: "1.9.2"},
		{name: "partial bare version", required: required("1.9"), want: "1.9.0"},
		{name: "greater than a partial version", required: required("> 1.9"), want: ">1.9.0"},
		{name: "at most a partial version", required: required("<= 1.9"), want: "<=1.9.0"},
		{name: "pre-release", required: required(">= 1.10.0-beta1"), want: ">=1.10.0-beta1"},
		{name: "v prefix", required: required(">= v1.10.0"), want: ">=1.10.0"},
		{name: "not equal", required: required("!= 1.9.3"), want: "<1.9.3 || >1.9.3"},
		{name: "commas", required: required(">= 1.5, < 2.0"), want: ">=1.5.0 <2.0.0"},
		{name: "several attributes are intersected", required: required(">= 1.9", "< 1.12"), want: ">=1.9.0 <1.12.0"},
		{name: "not equal distributes over the others", required: required(">= 1.9, != 1.9.3", "< 1.12"), want: ">=1.9.0 <1.9.3 <1.12.0 || >=1.9.0 >1.9.3 <1.12.0"},
		{name: "malformed", required: required(">= banana"), skipped: []string{`required_version ">= banana" in stacks/app/versions.tf:1: malformed constraint`}},
		{name: "four segments", required: required(">= 1.9.0.1"), skipped: []string{`required_version ">= 1.9.0.1" in stacks/app/versions.tf:1 cannot be turned into a version range`}},
		{name: "build metadata", required: required("1.9.0+acme"), skipped: []string{`required_version "1.9.0+acme" in stacks/app/versions.tf:1 cannot be turned into a version range`}},
		{name: "pessimistic pre-release", required: required("~> 1.10.0-beta1"), skipped: []string{`required_version "~> 1.10.0-beta1" in stacks/app/versions.tf:1 cannot be turned into a version range: ~> with a pre-release`}},
		{
			name: "an untranslatable attribute leaves the others", required: required(">= 1.9.0+acme", "< 1.10"),
			want: "<1.10.0", used: []string{"< 1.10"},
			skipped: []string{`required_version ">= 1.9.0+acme" in stacks/app/versions.tf:1 cannot be turned into a version range`},
		},
		{
			name: "an untranslatable constraint leaves the rest of its attribute", required: required(">= 1.9.0+acme, < 1.10"),
			want: "<1.10.0", used: []string{">= 1.9.0+acme, < 1.10"},
			skipped: []string{`required_version ">= 1.9.0+acme, < 1.10" in stacks/app/versions.tf:1: ">= 1.9.0+acme" cannot be turned into a version range`},
		},
		{
			name: "a malformed attribute leaves the others", required: required(">= banana", ">= 1.11"),
			want: ">=1.11.0", used: []string{">= 1.11"},
			skipped: []string{`required_version ">= banana" in stacks/app/versions.tf:1: malformed constraint`},
		},
		{name: "too many alternatives", required: required("!= 1.0.0, != 1.1.0, != 1.2.0, != 1.3.0, != 1.4.0"), wantErr: "of at most 16 alternatives"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ToolVersionRange(tt.required)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Range)
			used := tt.used
			if used == nil && tt.want != "" {
				for _, r := range tt.required {
					used = append(used, r.Constraint)
				}
			}
			var gotUsed []string
			for _, r := range got.Used {
				gotUsed = append(gotUsed, r.Constraint)
			}
			assert.Equal(t, used, gotUsed)
			require.Len(t, got.Skipped, len(tt.skipped))
			for i, want := range tt.skipped {
				assert.Contains(t, got.Skipped[i], want)
			}
		})
	}
}

func files(m map[string]string) func(string) ([]byte, bool) {
	return func(rel string) ([]byte, bool) {
		s, ok := m[rel]
		return []byte(s), ok
	}
}

func TestFindVersionFile(t *testing.T) {
	tests := []struct {
		name  string
		tool  v1.Tool
		files map[string]string
		want  VersionFileLookup
	}{
		{name: "none", files: map[string]string{"stacks/app/main.tf": ""}},
		{
			name:  "in the stack directory",
			files: map[string]string{"stacks/app/.terraform-version": "1.9.8\n"},
			want:  VersionFileLookup{Version: "1.9.8", Source: "stacks/app/.terraform-version"},
		},
		{
			name:  "the nearest parent wins",
			files: map[string]string{"stacks/.terraform-version": "1.10.2\n", ".terraform-version": "1.8.0\n"},
			want:  VersionFileLookup{Version: "1.10.2", Source: "stacks/.terraform-version"},
		},
		{
			name:  "the repository root",
			files: map[string]string{".terraform-version": "v1.8.0\n"},
			want:  VersionFileLookup{Version: "1.8.0", Source: ".terraform-version"},
		},
		{
			name:  ".terraform-version comes before .tool-versions in one directory",
			files: map[string]string{"stacks/.tool-versions": "terraform 1.7.0\n", "stacks/.terraform-version": "1.9.0\n"},
			want:  VersionFileLookup{Version: "1.9.0", Source: "stacks/.terraform-version"},
		},
		{
			name:  "a nearer .tool-versions beats a farther .terraform-version",
			files: map[string]string{"stacks/app/.tool-versions": "# pins\nnodejs 22.1.0\nterraform 1.7.0 1.6.0 # first wins\n", ".terraform-version": "1.9.0\n"},
			want:  VersionFileLookup{Version: "1.7.0", Source: "stacks/app/.tool-versions"},
		},
		{
			name:  "a .tool-versions without the tool is passed over",
			files: map[string]string{"stacks/app/.tool-versions": "nodejs 22.1.0\n", ".tool-versions": "terraform 1.9.1\n"},
			want:  VersionFileLookup{Version: "1.9.1", Source: ".tool-versions"},
		},
		{
			name:  "tofu reads .opentofu-version",
			tool:  v1.ToolTofu,
			files: map[string]string{"stacks/app/.terraform-version": "1.9.8\n", "stacks/.opentofu-version": "1.8.3\n"},
			want:  VersionFileLookup{Version: "1.8.3", Source: "stacks/.opentofu-version"},
		},
		{
			name:  "tofu reads the opentofu line",
			tool:  v1.ToolTofu,
			files: map[string]string{"stacks/app/.tool-versions": "terraform 1.9.8\nopentofu 1.8.3\n"},
			want:  VersionFileLookup{Version: "1.8.3", Source: "stacks/app/.tool-versions"},
		},
		{
			name:  "a partial version",
			files: map[string]string{"stacks/app/.terraform-version": "1.9\n"},
			want:  VersionFileLookup{Version: "1.9", Source: "stacks/app/.terraform-version"},
		},
		{
			name:  "latest names no version and hides the parents",
			files: map[string]string{"stacks/app/.terraform-version": "latest\n", ".terraform-version": "1.9.0\n"},
			want:  VersionFileLookup{Source: "stacks/app/.terraform-version"},
		},
		{
			name:  "something else is ignored with a warning",
			files: map[string]string{"stacks/app/.terraform-version": "latest:^1.9\n", ".terraform-version": "1.9.0\n"},
			want:  VersionFileLookup{Source: "stacks/app/.terraform-version", Warning: `stacks/app/.terraform-version: "latest:^1.9" is not a version Stackorder can install; the file is ignored`},
		},
		{
			name:  "an empty file is passed over",
			files: map[string]string{"stacks/app/.terraform-version": "\n\n", ".terraform-version": "1.9.0\n"},
			want:  VersionFileLookup{Version: "1.9.0", Source: ".terraform-version"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool := tt.tool
			if tool == "" {
				tool = v1.ToolTerraform
			}
			assert.Equal(t, tt.want, FindVersionFile("stacks/app", tool, files(tt.files)))
		})
	}
}

func TestResolveDeclaredToolVersion(t *testing.T) {
	file := DeclaredToolVersion{File: "1.10.2", FileSource: "stacks/app/.terraform-version"}
	req := DeclaredToolVersion{Required: []RequiredVersion{{Constraint: "~> 1.9.0", Source: "stacks/app/versions.tf:2"}}}
	both := DeclaredToolVersion{File: "1.10.2", FileSource: "stacks/.terraform-version", Required: req.Required}
	tests := []struct {
		name         string
		root         string
		stack        string
		declared     DeclaredToolVersion
		want, source string
		warnings     []string
	}{
		{name: "nothing declared or configured"},
		{name: "the stack's tool_version", root: "1.8.0", stack: "1.9.0", want: "1.9.0", source: "stacks/app/.stackorder.yaml"},
		{name: "the root's tool_version", root: "1.8.0", want: "1.8.0", source: "stackorder.yaml"},
		{name: "a version file", declared: both, want: "1.10.2", source: "stacks/.terraform-version", warnings: []string{
			`stacks/app: version "1.10.2" in stacks/.terraform-version does not satisfy required_version "~> 1.9.0" in stacks/app/versions.tf:2`,
		}},
		{name: "required_version", declared: req, want: ">=1.9.0 <1.10.0", source: "stacks/app/versions.tf:2"},
		{
			name:     "every required_version is a source",
			declared: DeclaredToolVersion{Required: []RequiredVersion{{">= 1.9", "stacks/app/versions.tf:2"}, {"< 1.12", "stacks/app/override.tf:3"}}},
			want:     ">=1.9.0 <1.12.0", source: "stacks/app/versions.tf:2, stacks/app/override.tf:3",
		},
		{
			name:     "an untranslatable required_version is left out of the range",
			declared: DeclaredToolVersion{Required: []RequiredVersion{{">= 1.9.0+acme", "stacks/app/versions.tf:2"}, {"< 1.10", "stacks/app/versions.tf:5"}}},
			want:     "<1.10.0", source: "stacks/app/versions.tf:5",
			warnings: []string{`stacks/app: required_version ">= 1.9.0+acme" in stacks/app/versions.tf:2 cannot be turned into a version range; it is not used to pick the tool version`},
		},
		{
			name:     "an untranslatable required_version falls back to the workflow",
			declared: DeclaredToolVersion{Required: []RequiredVersion{{"~> 1.10.0-beta1", "stacks/app/versions.tf:2"}}},
			warnings: []string{`stacks/app: required_version "~> 1.10.0-beta1" in stacks/app/versions.tf:2 cannot be turned into a version range: ~> with a pre-release; the stack runs with the workflow's tool-version`},
		},
		{name: "a stack tool_version that differs from the version file", stack: "1.9.0", declared: file, want: "1.9.0", source: "stacks/app/.stackorder.yaml", warnings: []string{
			`stacks/app: tool_version "1.9.0" in stacks/app/.stackorder.yaml differs from "1.10.2" in stacks/app/.terraform-version; the stack runs with "1.9.0"`,
		}},
		{name: "a partial tool_version that matches the version file", root: "1.10", declared: file, want: "1.10", source: "stackorder.yaml"},
		{name: "a tool_version that differs from a pre-release version file", root: "1.9.0", declared: DeclaredToolVersion{File: "1.10.0-beta1", FileSource: "stacks/app/.terraform-version"}, want: "1.9.0", source: "stackorder.yaml", warnings: []string{
			`stacks/app: tool_version "1.9.0" in stackorder.yaml differs from "1.10.0-beta1" in stacks/app/.terraform-version; the stack runs with "1.9.0"`,
		}},
		{name: "a pre-release tool_version that differs from the version file", stack: "1.10.0-beta1", declared: file, want: "1.10.0-beta1", source: "stacks/app/.stackorder.yaml", warnings: []string{
			`stacks/app: tool_version "1.10.0-beta1" in stacks/app/.stackorder.yaml differs from "1.10.2" in stacks/app/.terraform-version; the stack runs with "1.10.0-beta1"`,
		}},
		{name: "a pre-release tool_version that matches the version file", root: "1.10.0-beta1", declared: DeclaredToolVersion{File: "1.10.0-beta1", FileSource: "stacks/app/.terraform-version"}, want: "1.10.0-beta1", source: "stackorder.yaml"},
		{name: "latest does not contradict a version file", root: "latest", declared: file, want: "latest", source: "stackorder.yaml"},
		{name: "a root tool_version that does not satisfy required_version", root: "1.14.0", declared: req, want: "1.14.0", source: "stackorder.yaml", warnings: []string{
			`stacks/app: tool_version "1.14.0" in stackorder.yaml does not satisfy required_version "~> 1.9.0" in stacks/app/versions.tf:2`,
		}},
		{name: "a root tool_version that satisfies required_version", root: "1.9.8", declared: req, want: "1.9.8", source: "stackorder.yaml"},
		{name: "a floating tool_version is not checked against required_version", root: "1.14", declared: req, want: "1.14", source: "stackorder.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := Default()
			root.ToolVersion = tt.root
			e, err := ResolveDeclared(root, "stacks/app", &v1.StackConfig{ToolVersion: tt.stack}, "", nil, tt.declared)
			require.NoError(t, err)
			assert.Equal(t, tt.want, e.ToolVersion)
			assert.Equal(t, tt.source, e.ToolVersionSource)
			assert.Equal(t, tt.warnings, e.ToolVersionWarnings)
			assert.Equal(t, tt.declared.Required, e.RequiredVersions)
		})
	}
}

func TestUnsatisfiedRequirement(t *testing.T) {
	req := []RequiredVersion{{">= 1.5", "a.tf:1"}, {"~> 1.9.0", "b.tf:1"}, {"nonsense", "c.tf:1"}}
	_, bad := UnsatisfiedRequirement("1.9.8", req)
	assert.False(t, bad)
	r, bad := UnsatisfiedRequirement("1.10.0", req)
	assert.True(t, bad)
	assert.Equal(t, "b.tf:1", r.Source)
	_, bad = UnsatisfiedRequirement("1.10", req)
	assert.False(t, bad, "a partial version is not an exact release")
	_, bad = UnsatisfiedRequirement(">=1.9.0 <1.10.0", req)
	assert.False(t, bad)
	_, bad = UnsatisfiedRequirement("1.9.0-beta1", req)
	assert.False(t, bad, "a pre-release is checked as its version core")
	r, bad = UnsatisfiedRequirement("1.10.0-beta1", req)
	assert.True(t, bad)
	assert.Equal(t, "b.tf:1", r.Source)
	_, bad = UnsatisfiedRequirement("1.9.8", []RequiredVersion{{"= 1.10.0-beta1", "d.tf:1"}})
	assert.False(t, bad, "Terraform rejects a pre-release constraint")
}

func TestVersionMatches(t *testing.T) {
	for _, tt := range []struct {
		want, got string
		ok        bool
	}{
		{"1.9", "1.9.8", true},
		{"v1.9.8", "1.9.8", true},
		{"1.9", "1.10.0", false},
		{"1.9.8", "1.9.80", false},
		{"latest", "1.14.0", true},
		{">=1.9.0 <1.10.0", "1.14.0", true},
		{"1.10.0-beta1", "1.10.0-beta1", true},
		{"v1.10.0-beta1", "1.10.0-beta1", true},
		{"1.10.0-beta1", "1.9.0", false},
		{"1.10.0-beta1", "1.10.0", false},
	} {
		assert.Equal(t, tt.ok, VersionMatches(tt.want, tt.got), "%s %s", tt.want, tt.got)
	}
}

func TestVersionFileAffects(t *testing.T) {
	for _, tt := range []struct {
		name    string
		tool    v1.Tool
		nearest string
		changed string
		want    bool
	}{
		{name: "a root file", changed: ".terraform-version", want: true},
		{name: "a parent file", changed: "stacks/.tool-versions", want: true},
		{name: "the nearest file", nearest: "stacks/.terraform-version", changed: "stacks/.terraform-version", want: true},
		{name: "a farther file is hidden", nearest: "stacks/.terraform-version", changed: ".terraform-version"},
		{name: "a .tool-versions beside the file is hidden", nearest: "stacks/.terraform-version", changed: "stacks/.tool-versions"},
		{name: "a .terraform-version beside the .tool-versions is not", nearest: "stacks/.tool-versions", changed: "stacks/.terraform-version", want: true},
		{name: "a new file nearer the stack", nearest: ".tool-versions", changed: "stacks/.terraform-version", want: true},
		{name: "a file in the stack directory hides the parents", nearest: "stacks/app/.terraform-version", changed: ".terraform-version"},
		{name: "another directory", changed: "other/.terraform-version"},
		{name: "a sibling with a common prefix", changed: "stacks/ap/.terraform-version"},
		{name: "the other tool's file", changed: ".opentofu-version"},
		{name: "tofu reads .opentofu-version", tool: v1.ToolTofu, changed: ".opentofu-version", want: true},
		{name: "tofu does not read .terraform-version", tool: v1.ToolTofu, changed: ".terraform-version"},
		{name: "not a version file", changed: "stacks/versions.tf"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tool := tt.tool
			if tool == "" {
				tool = v1.ToolTerraform
			}
			assert.Equal(t, tt.want, VersionFileAffects("stacks/app", tool, tt.nearest, tt.changed))
		})
	}
}
