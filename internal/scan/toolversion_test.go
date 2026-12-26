package scan

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/config"
	"github.com/stackorder/stackorder/internal/graph"
)

func requiredVersionBlock(constraint string) string {
	return "terraform {\n  required_version = \"" + constraint + "\"\n}\n"
}

func TestScanToolVersion(t *testing.T) {
	type stackVersion struct {
		version, source string
		watch           []string
	}
	tests := []struct {
		name         string
		files        map[string]string
		want         map[string]stackVersion
		wantWarnings []string
	}{
		{
			name: "a version file in a parent directory",
			files: map[string]string{
				"stacks/.terraform-version":   "1.9.8\n",
				"stacks/app/main.tf":          s3Block("b", "app.tfstate"),
				"stacks/app/versions.tf":      requiredVersionBlock("~> 1.9.0"),
				"stacks/other/main.tf":        s3Block("b", "other.tfstate"),
				"stacks/other/.tool-versions": "nodejs 22.1.0\n",
			},
			want: map[string]stackVersion{
				"stacks/app":   {"1.9.8", "stacks/.terraform-version", []string{"stacks/.terraform-version"}},
				"stacks/other": {"1.9.8", "stacks/.terraform-version", []string{"stacks/.terraform-version"}},
			},
		},
		{
			name: "a version file in the stack directory is not a watch path",
			files: map[string]string{
				"stacks/app/main.tf":            s3Block("b", "app.tfstate"),
				"stacks/app/.terraform-version": "1.10.2\n",
			},
			want: map[string]stackVersion{"stacks/app": {"1.10.2", "stacks/app/.terraform-version", nil}},
		},
		{
			name: "an asdf .tool-versions",
			files: map[string]string{
				".tool-versions":     "nodejs 22.1.0\nterraform 1.11.4\n",
				"stacks/app/main.tf": s3Block("b", "app.tfstate"),
			},
			want: map[string]stackVersion{"stacks/app": {"1.11.4", ".tool-versions", []string{".tool-versions"}}},
		},
		{
			name: "required_version constraints are intersected",
			files: map[string]string{
				"stacks/app/main.tf":     s3Block("b", "app.tfstate"),
				"stacks/app/versions.tf": requiredVersionBlock(">= 1.9"),
				"stacks/app/limits.tf":   requiredVersionBlock("< 1.12"),
			},
			want: map[string]stackVersion{"stacks/app": {"<1.12.0 >=1.9.0", "stacks/app/limits.tf:2, stacks/app/versions.tf:2", nil}},
		},
		{
			name: "an override file replaces required_version",
			files: map[string]string{
				"stacks/app/main.tf":     s3Block("b", "app.tfstate"),
				"stacks/app/versions.tf": requiredVersionBlock(">= 1.9"),
				"stacks/app/override.tf": requiredVersionBlock("~> 1.10.0"),
			},
			want: map[string]stackVersion{"stacks/app": {">=1.10.0 <1.11.0", "stacks/app/override.tf:2", nil}},
		},
		{
			name: "a tofu stack reads .opentofu-version",
			files: map[string]string{
				"stacks/app/.stackorder.yaml": "tool: tofu\n",
				"stacks/app/main.tf":          s3Block("b", "app.tfstate"),
				"stacks/.terraform-version":   "1.9.8\n",
				".opentofu-version":           "1.8.3\n",
			},
			want: map[string]stackVersion{"stacks/app": {"1.8.3", ".opentofu-version", []string{".opentofu-version"}}},
		},
		{
			name: "a tofu stack reads required_version from a .tofu file",
			files: map[string]string{
				"stacks/app/.stackorder.yaml": "tool: tofu\n",
				"stacks/app/main.tf":          s3Block("b", "app.tfstate"),
				"stacks/app/versions.tf":      requiredVersionBlock(">= 1.11"),
				"stacks/app/versions.tofu":    requiredVersionBlock(">= 1.8"),
			},
			want: map[string]stackVersion{"stacks/app": {">=1.8.0", "stacks/app/versions.tofu:2", nil}},
		},
		{
			name: "a configured tool_version wins and is checked",
			files: map[string]string{
				"stackorder.yaml":                 "version: 1\ntool_version: \"1.14.0\"\n",
				"stacks/app/main.tf":              s3Block("b", "app.tfstate"),
				"stacks/app/versions.tf":          requiredVersionBlock("~> 1.9.0"),
				"stacks/other/main.tf":            s3Block("b", "other.tfstate"),
				"stacks/other/.stackorder.yaml":   "tool_version: \"1.9.0\"\n",
				"stacks/other/.terraform-version": "1.10.2\n",
			},
			want: map[string]stackVersion{
				"stacks/app":   {"1.14.0", "stackorder.yaml", nil},
				"stacks/other": {"1.9.0", "stacks/other/.stackorder.yaml", nil},
			},
			wantWarnings: []string{
				`stacks/app: tool_version "1.14.0" in stackorder.yaml does not satisfy required_version "~> 1.9.0" in stacks/app/versions.tf:2`,
				`stacks/other: tool_version "1.9.0" in stacks/other/.stackorder.yaml differs from "1.10.2" in stacks/other/.terraform-version; the stack runs with "1.9.0"`,
			},
		},
		{
			name: "problems with the declared version are warnings",
			files: map[string]string{
				"stacks/app/main.tf":            s3Block("b", "app.tfstate"),
				"stacks/app/.terraform-version": "latest:^1.9\n",
				"stacks/app/versions.tf":        "terraform {\n  required_version = var.version\n}\n",
				"stacks/other/main.tf":          s3Block("b", "other.tfstate"),
				"stacks/other/versions.tf":      requiredVersionBlock("~> 1.10.0-beta1"),
			},
			want: map[string]stackVersion{"stacks/app": {}, "stacks/other": {}},
			wantWarnings: []string{
				`stacks/app/.terraform-version: "latest:^1.9" is not a version Stackorder can install; the file is ignored`,
				"stacks/app/versions.tf:2: Unsuitable value type",
				"stacks/app/versions.tf:2: Variables not allowed",
				"stacks/app/versions.tf:2: required_version is not a literal string; it is not used to pick the tool version",
				`stacks/other: required_version "~> 1.10.0-beta1" in stacks/other/versions.tf:2 cannot be turned into a version range: ~> with a pre-release; the stack runs with the workflow's tool-version`,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for rel, content := range tt.files {
				writeFile(t, root, rel, content)
			}
			g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, SHA: "sha"})
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]stackVersion{}
			for _, st := range g.Stacks {
				got[st.Key] = stackVersion{st.ToolVersion, st.ToolVersionSource, st.WatchPaths}
			}
			if diff := cmp.Diff(tt.want, got, cmp.AllowUnexported(stackVersion{})); diff != "" {
				t.Errorf("tool versions mismatch (-want +got):\n%s", diff)
			}
			var warnings []string
			for _, w := range g.Warnings {
				if strings.Contains(w, "version") {
					warnings = append(warnings, w)
				}
			}
			slices.Sort(warnings)
			if diff := cmp.Diff(tt.wantWarnings, warnings); diff != "" {
				t.Errorf("warnings mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestScanLeavesOutAnIgnoredVersionFile(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	writeFile(t, root, ".gitignore", ".terraform-version\n")
	writeFile(t, root, ".terraform-version", "1.9.8\n")
	writeFile(t, root, "stacks/app/main.tf", s3Block("b", "app.tfstate"))
	gitRun(t, root, "init", "-q")
	g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo})
	if err != nil {
		t.Fatal(err)
	}
	if got := g.Stacks[0].ToolVersion; got != "" {
		t.Errorf("ToolVersion = %q from a file git ignores, want none", got)
	}
	d, err := DeclaredToolVersion(context.Background(), root, "stacks/app", v1.ToolTerraform)
	if err != nil {
		t.Fatal(err)
	}
	if d.File != "" {
		t.Errorf("DeclaredToolVersion File = %q from a file git ignores, want none", d.File)
	}
}

func TestTreeHashCoversVersionFiles(t *testing.T) {
	hash := func(t *testing.T, files map[string]string) string {
		t.Helper()
		root := t.TempDir()
		writeFile(t, root, "stacks/app/main.tf", s3Block("b", "app.tfstate"))
		for rel, content := range files {
			writeFile(t, root, rel, content)
		}
		g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo})
		if err != nil {
			t.Fatal(err)
		}
		return g.TreeHash
	}
	base := hash(t, map[string]string{".terraform-version": "1.9.8\n"})
	for name, files := range map[string]map[string]string{
		".terraform-version":     {".terraform-version": "1.10.2\n"},
		".opentofu-version":      {".terraform-version": "1.9.8\n", ".opentofu-version": "1.8.3\n"},
		".tool-versions":         {".terraform-version": "1.9.8\n", "stacks/.tool-versions": "terraform 1.7.0\n"},
		"a removed version file": {},
	} {
		if hash(t, files) == base {
			t.Errorf("%s: TreeHash did not change", name)
		}
	}
}

func TestDeclaredToolVersionReadsAsTheScanDoes(t *testing.T) {
	root := t.TempDir()
	for rel, content := range map[string]string{
		"stacks/.tool-versions":       "terraform 1.9.8\n",
		"stacks/app/main.tf":          s3Block("b", "app.tfstate"),
		"stacks/app/versions.tf":      requiredVersionBlock(">= 1.9"),
		"stacks/app/versions.tofu":    requiredVersionBlock(">= 1.8"),
		"stacks/app/override.tf":      requiredVersionBlock("~> 1.9.0"),
		"stacks/app/.terraform-hooks": "not read",
	} {
		writeFile(t, root, rel, content)
	}
	got, err := DeclaredToolVersion(context.Background(), filepath.Join(root, "."), "stacks/app", v1.ToolTerraform)
	if err != nil {
		t.Fatal(err)
	}
	want := config.DeclaredToolVersion{
		File: "1.9.8", FileSource: "stacks/.tool-versions", VersionFile: "stacks/.tool-versions",
		Required: []config.RequiredVersion{{Constraint: "~> 1.9.0", Source: "stacks/app/override.tf:2"}},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("DeclaredToolVersion mismatch (-want +got):\n%s", diff)
	}
	if _, err := DeclaredToolVersion(context.Background(), root, "stacks/missing", v1.ToolTerraform); err == nil {
		t.Error("DeclaredToolVersion of a missing directory did not fail")
	}
}

func TestDeclaredToolVersionWarnsAboutAnUnreadableVersionFile(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, root string)
		warning string
	}{
		{
			name: "without read permission",
			prepare: func(t *testing.T, root string) {
				if os.Geteuid() == 0 {
					t.Skip("root reads files without read permission")
				}
				writeFile(t, root, "stacks/app/.terraform-version", "1.10.2\n")
				if err := os.Chmod(filepath.Join(root, "stacks", "app", ".terraform-version"), 0); err != nil {
					t.Fatal(err)
				}
			},
			warning: "stacks/app/.terraform-version: permission denied",
		},
		{
			name: "a link to itself",
			prepare: func(t *testing.T, root string) {
				symlink(t, root, ".terraform-version", "stacks/app/.terraform-version")
			},
			warning: "stacks/app/.terraform-version: ",
		},
		{
			name:    "a link whose target is missing",
			prepare: func(t *testing.T, root string) { symlink(t, root, "missing", "stacks/app/.terraform-version") },
		},
		{
			name: "a directory",
			prepare: func(t *testing.T, root string) {
				writeFile(t, root, "stacks/app/.terraform-version/README", "not a version file\n")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, root, ".terraform-version", "1.9.8\n")
			writeFile(t, root, "stacks/app/main.tf", s3Block("b", "app.tfstate"))
			tt.prepare(t, root)
			got, err := DeclaredToolVersion(context.Background(), root, "stacks/app", v1.ToolTerraform)
			if err != nil {
				t.Fatal(err)
			}
			want := config.DeclaredToolVersion{File: "1.9.8", FileSource: ".terraform-version", VersionFile: ".terraform-version"}
			if diff := cmp.Diff(want, got, cmpopts.IgnoreFields(config.DeclaredToolVersion{}, "Warnings")); diff != "" {
				t.Errorf("DeclaredToolVersion mismatch (-want +got):\n%s", diff)
			}
			switch {
			case tt.warning == "" && len(got.Warnings) != 0:
				t.Errorf("Warnings = %q, want none", got.Warnings)
			case tt.warning != "" && (len(got.Warnings) != 1 || !strings.HasPrefix(got.Warnings[0], tt.warning)):
				t.Errorf("Warnings = %q, want one starting %q", got.Warnings, tt.warning)
			}
		})
	}
}

func TestChangedVersionFileAffectsTheStacksReadingIt(t *testing.T) {
	root := t.TempDir()
	for rel, content := range map[string]string{
		"stacks/.terraform-version":              "1.9.8\n",
		"stacks/app/main.tf":                     s3Block("b", "app.tfstate"),
		"stacks/pinned/main.tf":                  s3Block("b", "pinned.tfstate"),
		"stacks/pinned/.stackorder.yaml":         "tool_version: \"1.10.0\"\n",
		"stacks/tofu/main.tf":                    s3Block("b", "tofu.tfstate"),
		"stacks/tofu/.stackorder.yaml":           "tool: tofu\n",
		"stacks/nearer/main.tf":                  s3Block("b", "nearer.tfstate"),
		"stacks/nearer/.terraform-version":       "1.11.0\n",
		"stacks/latest/main.tf":                  s3Block("b", "latest.tfstate"),
		"stacks/latest/versions.tf":              requiredVersionBlock(">= 1.9"),
		"stacks/latest/.terraform-version":       "latest\n",
		"stacks/nested/outer/main.tf":            s3Block("b", "outer.tfstate"),
		"stacks/nested/outer/inner/main.tf":      s3Block("b", "inner.tfstate"),
		"stacks/nested/outer/.terraform-version": "1.10.1\n",
	} {
		writeFile(t, root, rel, content)
	}
	g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, SHA: "sha"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		changed string
		want    map[string][]v1.Reason
	}{
		{"stacks/.terraform-version", map[string][]v1.Reason{"stacks/app": {v1.ReasonWatchPath}}},
		{".tool-versions", map[string][]v1.Reason{"stacks/tofu": {v1.ReasonWatchPath}}},
		{".opentofu-version", map[string][]v1.Reason{"stacks/tofu": {v1.ReasonWatchPath}}},
		{"stacks/nearer/.terraform-version", map[string][]v1.Reason{"stacks/nearer": {v1.ReasonChanged}}},
		{"stacks/nested/outer/.terraform-version", map[string][]v1.Reason{
			"stacks/nested/outer":       {v1.ReasonChanged},
			"stacks/nested/outer/inner": {v1.ReasonWatchPath},
		}},
	} {
		t.Run(tt.changed, func(t *testing.T) {
			res, err := graph.Resolve(g, graph.Input{ChangedPaths: []string{tt.changed}})
			if err != nil {
				t.Fatal(err)
			}
			got := map[string][]v1.Reason{}
			for _, a := range res.Affected {
				got[a.Key] = a.Reasons
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("affected mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestChangedVersionFileTargetAffectsTheStack(t *testing.T) {
	for name, pin := range map[string]string{"1.9.8": "1.9.8\n", "latest": "latest\n", "removed": ""} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, root, "stacks/app/main.tf", s3Block("b", "app.tfstate"))
			if pin != "" {
				writeFile(t, root, "pins/terraform.txt", pin)
			}
			symlink(t, root, "../../pins/terraform.txt", "stacks/app/.terraform-version")
			g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, SHA: "sha"})
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff([]string{"pins/terraform.txt"}, g.Stacks[0].WatchPaths); diff != "" {
				t.Errorf("WatchPaths mismatch (-want +got):\n%s", diff)
			}
			res, err := graph.Resolve(g, graph.Input{ChangedPaths: []string{"pins/terraform.txt"}})
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Affected) != 1 || res.Affected[0].Key != "stacks/app" {
				t.Errorf("Affected = %+v, want stacks/app", res.Affected)
			}
		})
	}
}
