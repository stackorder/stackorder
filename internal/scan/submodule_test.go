package scan

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/graph"
)

const (
	vpcCall   = "module \"vpc\" {\n  source = \"../../../modules/shared/vpc\"\n}\n"
	wholeCall = "module \"whole\" {\n  source = \"../../../modules/shared\"\n}\n"
)

func newSubmoduleRepo(t *testing.T, calls string) (string, string) {
	t.Helper()
	return newSubmoduleRepoIn(t, "", calls)
}

func newSubmoduleRepoIn(t *testing.T, dir, calls string) (string, string) {
	t.Helper()
	isolateGit(t)
	modules := t.TempDir()
	gitRun(t, modules, "init", "-q", "-b", "main")
	writeFile(t, modules, "main.tf", "# shared\n")
	writeFile(t, modules, "vpc/main.tf", "# vpc\n")
	commitAll(t, modules, "modules")

	origin := t.TempDir()
	gitRun(t, origin, "init", "-q", "-b", "main")
	writeFile(t, origin, filepath.Join(dir, "stacks/prod/network/main.tf"), s3Block("b", "network.tfstate")+calls)
	gitRun(t, origin, "-c", "protocol.file.allow=always", "submodule", "add", "-q", modules, path.Join(dir, "modules/shared"))
	commitAll(t, origin, "add the shared modules")

	clone := filepath.Join(t.TempDir(), "clone")
	gitRun(t, filepath.Dir(clone), "clone", "-q", origin, clone)
	return clone, modules
}

func TestScanModuleInsideSubmodule(t *testing.T) {
	root, _ := newSubmoduleRepo(t, vpcCall+wholeCall)
	scan := func() *v1.Graph {
		t.Helper()
		g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, SHA: "sha"})
		if err != nil {
			t.Fatal(err)
		}
		return g
	}

	g := scan()
	want := []string{
		`stacks/prod/network/main.tf:10: module "whole": source "../../../modules/shared" is inside submodule modules/shared, which is not checked out; set submodules on the reusable workflows`,
		`stacks/prod/network/main.tf:7: module "vpc": source "../../../modules/shared/vpc" is inside submodule modules/shared, which is not checked out; set submodules on the reusable workflows`,
	}
	if diff := cmp.Diff(want, g.Warnings); diff != "" {
		t.Errorf("warnings before checkout (-want +got):\n%s", diff)
	}
	if got := moduleKeys(g); !slices.Equal(got, []string{fixtureRepo + "//modules/shared"}) {
		t.Errorf("modules before checkout = %v, want the empty submodule directory only", got)
	}

	gitRun(t, root, "-c", "protocol.file.allow=always", "submodule", "update", "-q", "--init")
	g = scan()
	if len(g.Warnings) != 0 {
		t.Errorf("warnings after checkout = %v, want none", g.Warnings)
	}
	if got, want := moduleKeys(g), []string{fixtureRepo + "//modules/shared", fixtureRepo + "//modules/shared/vpc"}; !slices.Equal(got, want) {
		t.Errorf("modules after checkout = %v, want %v", got, want)
	}
}

func TestUncheckedSubmoduleChangesTheTreeHash(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	writeFile(t, root, "stacks/prod/network/main.tf", s3Block("b", "network.tfstate")+vpcCall)
	scan := func() *v1.Graph {
		t.Helper()
		g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, SHA: "sha"})
		if err != nil {
			t.Fatal(err)
		}
		return g
	}

	missing := scan()
	writeFile(t, root, ".gitmodules", "[submodule \"shared\"]\n\tpath = modules/shared\n")
	if err := os.MkdirAll(filepath.Join(root, "modules/shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	unchecked := scan()
	if slices.Equal(missing.Warnings, unchecked.Warnings) {
		t.Fatalf("warnings = %v both times, want the submodule named once it is declared", unchecked.Warnings)
	}
	if missing.TreeHash == unchecked.TreeHash {
		t.Error("tree hash unchanged by an unchecked-out submodule, so the server would reuse the graph with the old warning")
	}
}

func TestScanModuleInsideSubmoduleThroughSymlink(t *testing.T) {
	root, _ := newSubmoduleRepo(t, "module \"vpc\" {\n  source = \"../../../alias/vpc\"\n}\n")
	if err := os.Symlink("modules/shared", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, SHA: "sha"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`stacks/prod/network/main.tf:7: module "vpc": source "../../../alias/vpc" is inside submodule modules/shared, which is not checked out; set submodules on the reusable workflows`}
	if diff := cmp.Diff(want, g.Warnings); diff != "" {
		t.Errorf("warnings (-want +got):\n%s", diff)
	}
}

func TestScanModuleInsideSubmoduleFromNestedRoot(t *testing.T) {
	root, _ := newSubmoduleRepoIn(t, "infra", vpcCall)
	writeFile(t, root, "infra/.gitmodules", "[submodule \"decoy\"]\n\tpath = decoy\n")
	g, err := Scan(context.Background(), filepath.Join(root, "infra"), Options{Repo: fixtureRepo, SHA: "sha"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`stacks/prod/network/main.tf:7: module "vpc": source "../../../modules/shared/vpc" is inside submodule modules/shared, which is not checked out; set submodules on the reusable workflows`}
	if diff := cmp.Diff(want, g.Warnings); diff != "" {
		t.Errorf("warnings (-want +got):\n%s", diff)
	}
}

func TestReadSubmodulesUnderRoot(t *testing.T) {
	isolateGit(t)
	top := t.TempDir()
	gitRun(t, top, "init", "-q")
	writeFile(t, top, ".gitmodules", `[submodule "a"]
	path = infra/modules/shared
[submodule "b"]
	path = infrastructure/vendor
[submodule "c"]
	path = infra
[submodule "d"]
	path = other/infra/x
`)
	writeFile(t, top, "infra/main.tf", "")
	if diff := cmp.Diff([]string{"modules/shared"}, readSubmodules(context.Background(), filepath.Join(top, "infra"))); diff != "" {
		t.Errorf("readSubmodules (-want +got):\n%s", diff)
	}
}

func TestScanMissingModuleInCheckedOutSubmodule(t *testing.T) {
	root, _ := newSubmoduleRepo(t, "")
	gitRun(t, root, "-c", "protocol.file.allow=always", "submodule", "update", "-q", "--init")
	writeFile(t, root, "stacks/prod/network/main.tf", s3Block("b", "network.tfstate")+`module "gone" {
  source = "../../../modules/shared/gone"
}
`)
	g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, SHA: "sha"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`stacks/prod/network/main.tf:7: module "gone": source "../../../modules/shared/gone" is not a directory; skipped`}
	if diff := cmp.Diff(want, g.Warnings); diff != "" {
		t.Errorf("warnings (-want +got):\n%s", diff)
	}
}

func TestReadSubmodules(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, ".gitmodules", `# modules shared by every stack
[submodule "modules/shared"]
	path = modules/shared
	url = https://github.com/acme/terraform-modules
[Submodule "quoted"]
	Path = "vendor/with space" ; a comment
[submodule "commented"]
	path = vendor/policy # the policy repository
[core]
	path = not/a/submodule
[submodule "escape"]
	path = ../outside
[submodule "absolute"]
	path = /etc
[submodule "dot"]
	path = ./vendor/dot/
`)
	want := []string{"modules/shared", "vendor/with space", "vendor/policy", "vendor/dot"}
	if diff := cmp.Diff(want, readSubmodules(context.Background(), root)); diff != "" {
		t.Errorf("readSubmodules (-want +got):\n%s", diff)
	}
}

func TestReadSubmodulesAsGitReadsThem(t *testing.T) {
	isolateGit(t)
	written := []string{
		`vendor/"quoted" name`,
		`vendor/back\slash`,
		"vendor/semi;colon#hash",
		" vendor/leading space",
		"vendor/tab\there",
	}
	tests := []struct {
		name    string
		content string
		write   []string
	}{
		{name: "written by git config", write: written},
		{name: "legacy section name", content: "[submodule.vendor]\n\tpath = vendor/legacy\n"},
		{name: "variable on the section line", content: "[submodule \"inline\"] path = vendor/inline\n"},
		{name: "literal whitespace inside an unquoted value", content: "[submodule \"w\"]\n\tpath = vendor/tab\there  and\t spaces \t\n"},
		{name: "continued and partly quoted value", content: "[submodule \"x\"]\n\tpath = vendor/\\\n  \"part ly\"quoted  # comment\n"},
		{name: "escaped quote in the subsection", content: "[submodule \"a \\\"b\\\" c\"]\n\tpath = vendor/sub\n"},
		{name: "submodule section without a name", content: "[submodule]\n\tpath = vendor/none\n[submodule \"y\"]\n\tPATH=vendor/y\n"},
		{name: "crlf line endings and a byte order mark", content: "\ufeff[submodule \"z\"]\r\n\tpath = vendor/z\r\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, root, ".gitmodules", tt.content)
			for i, p := range tt.write {
				gitRun(t, root, "config", "-f", ".gitmodules", fmt.Sprintf("submodule.m%d.path", i), p)
			}
			var want []string
			out, err := exec.Command("git", "-C", root, "config", "-f", ".gitmodules", "-z", "--get-regexp", `^submodule\..+\.path$`).Output()
			if err != nil {
				t.Fatalf("git config: %v", err)
			}
			for entry := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
				_, value, _ := strings.Cut(entry, "\n")
				if p := submodulePath(value); p != "" {
					want = append(want, p)
				}
			}
			if len(want) == 0 {
				t.Fatal("git read no submodule path")
			}
			if diff := cmp.Diff(want, readSubmodules(context.Background(), root)); diff != "" {
				t.Errorf("readSubmodules (-git +got):\n%s", diff)
			}
		})
	}
}

func moduleKeys(g *v1.Graph) []string {
	out := make([]string, 0, len(g.Modules))
	for _, m := range g.Modules {
		out = append(out, m.Key)
	}
	return out
}

func TestSubmoduleBumpAffectsTheStacksUsingItsModules(t *testing.T) {
	for _, ignore := range []string{"", "all"} {
		t.Run("ignore="+ignore, func(t *testing.T) {
			root, modules := newSubmoduleRepo(t, vpcCall)
			gitRun(t, root, "-c", "protocol.file.allow=always", "submodule", "update", "-q", "--init")
			if ignore != "" {
				gitRun(t, root, "config", "-f", ".gitmodules", "submodule.modules/shared.ignore", ignore)
				commitAll(t, root, "ignore the shared modules")
			}
			writeFile(t, modules, "vpc/main.tf", "# vpc changed\n")
			commitAll(t, modules, "change the vpc module")
			gitRun(t, root, "checkout", "-q", "-b", "bump")
			gitRun(t, filepath.Join(root, "modules", "shared"), "-c", "protocol.file.allow=always", "pull", "-q", "--ff-only", "origin", "main")
			gitRun(t, root, "add", "-f", "modules/shared")
			gitRun(t, root, "commit", "-q", "--no-gpg-sign", "-m", "bump the shared modules")

			got, err := ChangedPaths(context.Background(), root, "main", "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff([]string{"modules/shared"}, got); diff != "" {
				t.Errorf("ChangedPaths (-want +got):\n%s", diff)
			}
			g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, SHA: "sha"})
			if err != nil {
				t.Fatal(err)
			}
			res, err := graph.Resolve(g, graph.Input{ChangedPaths: got})
			if err != nil {
				t.Fatal(err)
			}
			affected := map[string][]v1.Reason{}
			for _, a := range res.Affected {
				affected[a.Key] = a.Reasons
			}
			if diff := cmp.Diff(map[string][]v1.Reason{"stacks/prod/network": {v1.ReasonModule}}, affected); diff != "" {
				t.Errorf("affected (-want +got):\n%s", diff)
			}
		})
	}
}
