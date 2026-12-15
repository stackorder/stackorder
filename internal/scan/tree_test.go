package scan

import (
	"context"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func newIgnoringRepo(t *testing.T) string {
	t.Helper()
	isolateGit(t)
	root := t.TempDir()
	gitRun(t, root, "init", "-q", "-b", "main")
	writeFile(t, root, ".gitignore", ".cache/\n*_override.tf\nlocal.tfvars\nvendor/\nbroken/\n")
	writeFile(t, root, "stackorder.yaml", "version: 1\nstacks:\n  instances:\n    from_var_files: \"envs/*.tfvars\"\n")
	writeFile(t, root, "stacks/prod/vpc/main.tf", s3Block("acme-state", "prod/vpc.tfstate")+moduleBlock("net", "../../../modules/net"))
	writeFile(t, root, "stacks/prod/app/main.tf", s3Block("acme-state", "prod/app.tfstate")+remoteStateBlock("vpc", "acme-state", "prod/vpc.tfstate"))
	writeFile(t, root, "stacks/prod/db/main.tf", s3Block("acme-state", "prod/db.tfstate"))
	writeFile(t, root, "stacks/prod/db/envs/prod.tfvars", "size = 1\n")
	writeFile(t, root, "modules/net/main.tf", "# net\n")
	writeFile(t, root, "modules/extra/main.tf", "# extra\n")
	writeFile(t, root, "stacks/vendor/kept/main.tf", s3Block("acme-state", "vendor/kept.tfstate"))
	gitRun(t, root, "add", "-A")
	gitRun(t, root, "add", "-f", "stacks/vendor/kept/main.tf")
	gitRun(t, root, "commit", "-q", "--no-gpg-sign", "-m", "base")

	writeFile(t, root, "stacks/prod/new/main.tf", s3Block("acme-state", "prod/new.tfstate"))
	writeFile(t, root, "stacks/prod/vpc/.cache/main.tf", s3Block("acme-state", "prod/vpc.tfstate"))
	writeFile(t, root, "stacks/prod/app/backend_override.tf", s3Block("acme-scratch", "local/app.tfstate"))
	writeFile(t, root, "modules/net/extra_override.tf", moduleBlock("extra", "../extra"))
	writeFile(t, root, "stacks/prod/db/envs/local.tfvars", "size = 0\n")
	writeFile(t, root, "stacks/vendor/kept/.stackorder.yaml", "not: [valid\n")
	writeFile(t, root, "stacks/vendor/dropped/main.tf", s3Block("acme-state", "vendor/dropped.tfstate"))
	writeFile(t, root, "stacks/broken/main.tf", "terraform {\n")
	return root
}

func TestScanLeavesOutWhatGitIgnores(t *testing.T) {
	root := newIgnoringRepo(t)
	opts := Options{Repo: fixtureRepo, SHA: "sha"}
	got, err := Scan(context.Background(), root, opts)
	if err != nil {
		t.Fatal(err)
	}

	gitRun(t, root, "add", "-A")
	gitRun(t, root, "commit", "-q", "--no-gpg-sign", "-m", "working tree")
	clone := filepath.Join(t.TempDir(), "clone")
	gitRun(t, root, "clone", "-q", root, clone)
	want, err := Scan(context.Background(), clone, opts)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("working tree graph differs from the clean checkout's (-want +got):\n%s", diff)
	}

	keys := make([]string, 0, len(got.Stacks))
	for _, st := range got.Stacks {
		keys = append(keys, st.Key)
	}
	wantKeys := []string{"stacks/prod/app", "stacks/prod/db:prod", "stacks/prod/new", "stacks/prod/vpc", "stacks/vendor/kept"}
	if diff := cmp.Diff(wantKeys, keys); diff != "" {
		t.Errorf("stacks (-want +got):\n%s", diff)
	}
	if len(got.Warnings) != 0 {
		t.Errorf("warnings = %q, want none", got.Warnings)
	}
	for _, e := range got.Edges {
		if e.To == v1.ModuleRef(fixtureRepo+"//modules/extra") {
			t.Errorf("edge %v comes from a gitignored override file", e)
		}
	}
}

func TestScanLeavesOutAnIgnoredVarFileReachedThroughALink(t *testing.T) {
	for _, tc := range []struct {
		name      string
		gitignore string
		setup     func(t *testing.T, root string)
		cmpOpts   []cmp.Option
	}{
		{
			name:      "ignored directory",
			gitignore: "local-envs/\n",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "local-envs/dev.tfvars", "size = 0\n")
			},
		},
		{
			name:      "ignored link to the var file",
			gitignore: "local-envs/\n",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "local-envs/local.tfvars", "size = 0\n")
				symlink(t, root, "local.tfvars", "local-envs/dev.tfvars")
			},
		},
		{
			name:      "ignored link on the way",
			gitignore: "/local-envs\n",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "tracked-envs/dev.tfvars", "size = 0\n")
				symlink(t, root, "tracked-envs", "local-envs")
			},
			cmpOpts: []cmp.Option{cmpopts.IgnoreFields(v1.Graph{}, "TreeHash")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateGit(t)
			root := t.TempDir()
			gitRun(t, root, "init", "-q", "-b", "main")
			writeFile(t, root, ".gitignore", tc.gitignore)
			writeFile(t, root, "stackorder.yaml", "version: 1\nstacks:\n  instances:\n    from_var_files: \"envs/*.tfvars\"\n")
			writeFile(t, root, "stacks/app/main.tf", s3Block("acme-state", "app.tfstate"))
			symlink(t, root, filepath.Join("..", "..", "local-envs"), "stacks/app/envs")
			tc.setup(t, root)
			gitRun(t, root, "add", "-A")
			gitRun(t, root, "commit", "-q", "--no-gpg-sign", "-m", "base")
			opts := Options{Repo: fixtureRepo, SHA: "sha"}

			got, err := Scan(context.Background(), root, opts)
			if err != nil {
				t.Fatal(err)
			}
			clone := filepath.Join(t.TempDir(), "clone")
			gitRun(t, root, "clone", "-q", root, clone)
			want, err := Scan(context.Background(), clone, opts)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(want, got, tc.cmpOpts...); diff != "" {
				t.Errorf("working tree graph differs from the clean checkout's (-want +got):\n%s", diff)
			}
			if len(got.Stacks) != 1 || got.Stacks[0].Key != "stacks/app" {
				t.Errorf("stacks = %v, want stacks/app only", got.Stacks)
			}
		})
	}
}

func TestScanReadsEverythingOutsideAGitWorkTree(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, ".gitignore", ".cache/\n")
	writeFile(t, root, "stacks/vpc/main.tf", s3Block("acme-state", "vpc.tfstate"))
	writeFile(t, root, "stacks/vpc/.cache/main.tf", s3Block("acme-state", "vpc.tfstate"))
	g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, SHA: "sha"})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Stacks) != 2 {
		t.Errorf("stacks = %v, want stacks/vpc and stacks/vpc/.cache", g.Stacks)
	}
}

func TestTreeWalk(t *testing.T) {
	root := newIgnoringRepo(t)
	tests := []struct {
		name string
		root string
		want []string
	}{
		{
			name: "work tree root",
			root: root,
			want: []string{
				".gitignore", "modules/extra/main.tf", "modules/net/main.tf", "stackorder.yaml", "stacks/prod/app/main.tf", "stacks/prod/db/envs/prod.tfvars", "stacks/prod/db/main.tf",
				"stacks/prod/new/main.tf", "stacks/prod/vpc/main.tf", "stacks/vendor/kept/main.tf",
			},
		},
		{name: "subdirectory", root: filepath.Join(root, "stacks", "prod", "vpc"), want: []string{"main.tf"}},
		{name: "ignored directory as root", root: filepath.Join(root, "stacks", "prod", "vpc", ".cache"), want: []string{"main.tf"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tree, err := OpenTree(context.Background(), tt.root)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			err = tree.Walk(context.Background(), func(rel string, d fs.DirEntry) error {
				if !d.IsDir() {
					got = append(got, rel)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("walked files (-want +got):\n%s", diff)
			}
		})
	}
}

func TestOpenTreeLeavesSkippedDirectoriesToTheWalk(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	gitRun(t, root, "init", "-q", "-b", "main")
	writeFile(t, root, ".gitignore", "*.log\n")
	writeFile(t, root, "build.log", "x\n")
	writeFile(t, root, "node_modules/pkg/lib/debug.log", "x\n")
	writeFile(t, root, "web/node_modules/pkg/debug.log", "x\n")
	writeFile(t, root, "stacks/vpc/.terraform/modules/net/crash.log", "x\n")

	tree, err := OpenTree(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	got := slices.Sorted(maps.Keys(tree.files))
	for dir := range tree.dirs {
		got = append(got, dir+"/")
	}
	if diff := cmp.Diff([]string{"build.log"}, got); diff != "" {
		t.Errorf("ignored paths (-want +got):\n%s", diff)
	}
}

func scanWithoutGit(t *testing.T, root string, opts Options) *v1.Graph {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
		t.Fatal(err)
	}
	g, err := Scan(context.Background(), root, opts)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestScanReadsAModuleInAnIgnoredDirectoryLikeAWalkedOne(t *testing.T) {
	t.Run("directory git lists as ignored", func(t *testing.T) {
		testScanReadsAModuleInAnIgnoredDirectory(t, false)
	})
	t.Run("directory with a tracked file", func(t *testing.T) {
		testScanReadsAModuleInAnIgnoredDirectory(t, true)
	})
}

func testScanReadsAModuleInAnIgnoredDirectory(t *testing.T, trackedReadme bool) {
	isolateGit(t)
	root := t.TempDir()
	gitRun(t, root, "init", "-q", "-b", "main")
	writeFile(t, root, ".gitignore", "generated/\n")
	writeFile(t, root, "stacks/vpc/main.tf", s3Block("acme-state", "vpc.tfstate"))
	writeFile(t, root, "stacks/app/main.tf", s3Block("acme-state", "app.tfstate")+moduleBlock("wrap", "../../generated/wrap"))
	writeFile(t, root, "generated/wrap/main.tf", moduleBlock("one", "../../modules/one")+outputsBlock("data", "vpc", `"stacks/vpc"`))
	writeFile(t, root, "modules/one/main.tf", "# one\n")
	if trackedReadme {
		writeFile(t, root, "generated/wrap/README.md", "# wrap\n")
		gitRun(t, root, "add", "-f", "generated/wrap/README.md")
	}
	opts := Options{Repo: fixtureRepo, SHA: "sha"}

	got, err := Scan(context.Background(), root, opts)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "generated/wrap/main.tf", moduleBlock("one", "../../modules/two")+outputsBlock("data", "vpc", `"stacks/vpc"`))
	writeFile(t, root, "modules/two/main.tf", "# one\n")
	repointed, err := Scan(context.Background(), root, opts)
	if err != nil {
		t.Fatal(err)
	}
	if repointed.TreeHash == got.TreeHash {
		t.Error("tree hash unchanged after a module in an ignored directory changed its source")
	}
	if err := os.RemoveAll(filepath.Join(root, "modules", "two")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "generated/wrap/main.tf", moduleBlock("one", "../../modules/one")+outputsBlock("data", "vpc", `"stacks/vpc"`))

	if !slices.ContainsFunc(got.Edges, func(e v1.Edge) bool {
		return e.From == v1.StackRef("stacks/app") && e.To == v1.StackRef("stacks/vpc") && e.Type == v1.EdgeReadsState
	}) {
		t.Errorf("edges = %v, want stacks/app reading stacks/vpc through the ignored module's stackorder_outputs block", got.Edges)
	}
	if !slices.ContainsFunc(got.Edges, func(e v1.Edge) bool {
		return e.From == v1.ModuleRef(fixtureRepo+"//generated/wrap") && e.To == v1.ModuleRef(fixtureRepo+"//modules/one")
	}) {
		t.Errorf("edges = %v, want the ignored module using modules/one", got.Edges)
	}
	if diff := cmp.Diff(scanWithoutGit(t, root, opts), got); diff != "" {
		t.Errorf("graph differs from the scan of the same files outside git (-want +got):\n%s", diff)
	}
}

func TestScanTracksTheLinksOfAModuleWhoseConfigurationGitIgnores(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	gitRun(t, root, "init", "-q", "-b", "main")
	writeFile(t, root, ".gitignore", "generated/wrap/main.tf\n")
	writeFile(t, root, "stacks/app/main.tf", s3Block("acme-state", "app.tfstate")+moduleBlock("wrap", "../../generated/wrap"))
	writeFile(t, root, "generated/wrap/README.md", "# wrap\n")
	writeFile(t, root, "shared/a.hcl", "# wrap\n")
	writeFile(t, root, "shared/b.hcl", "# wrap\n")
	symlink(t, root, filepath.Join("..", "..", "shared", "a.hcl"), "generated/wrap/main.tf")
	opts := Options{Repo: fixtureRepo, SHA: "sha"}

	got, err := Scan(context.Background(), root, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Stacks) != 1 || !slices.Contains(got.Stacks[0].WatchPaths, "shared/a.hcl") {
		t.Errorf("stacks = %v, want stacks/app watching shared/a.hcl", got.Stacks)
	}
	if err := os.Remove(filepath.Join(root, "generated", "wrap", "main.tf")); err != nil {
		t.Fatal(err)
	}
	symlink(t, root, filepath.Join("..", "..", "shared", "b.hcl"), "generated/wrap/main.tf")
	repointed, err := Scan(context.Background(), root, opts)
	if err != nil {
		t.Fatal(err)
	}
	if repointed.TreeHash == got.TreeHash {
		t.Error("tree hash unchanged after the module's ignored link moved to an identical file")
	}
	if diff := cmp.Diff(scanWithoutGit(t, root, opts), repointed); diff != "" {
		t.Errorf("graph differs from the scan of the same files outside git (-want +got):\n%s", diff)
	}
}

func TestScanReadsAnIgnoredRootConfig(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	gitRun(t, root, "init", "-q", "-b", "main")
	writeFile(t, root, ".git/info/exclude", "stackorder.yaml\n")
	writeFile(t, root, "stackorder.yaml", "version: 1\nstacks:\n  discover: [\"infra/**\"]\n")
	writeFile(t, root, "infra/vpc/main.tf", s3Block("acme-state", "vpc.tfstate"))
	opts := Options{Repo: fixtureRepo, SHA: "sha"}

	got, err := Scan(context.Background(), root, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Stacks) != 1 || got.Stacks[0].Key != "infra/vpc" {
		t.Errorf("stacks = %v, want infra/vpc", got.Stacks)
	}
	if diff := cmp.Diff(scanWithoutGit(t, root, opts), got); diff != "" {
		t.Errorf("graph differs from the scan of the same files outside git (-want +got):\n%s", diff)
	}
}

func TestScanHashesAModuleInASkippedDirectory(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "stacks/vpc/main.tf", s3Block("acme-state", "vpc.tfstate"))
	writeFile(t, root, "stacks/db/main.tf", s3Block("acme-state", "db.tfstate"))
	writeFile(t, root, "stacks/app/main.tf", s3Block("acme-state", "app.tfstate")+moduleBlock("wrap", "../../node_modules/wrap"))
	writeFile(t, root, "node_modules/wrap/main.tf", outputsBlock("data", "net", `"stacks/vpc"`))
	opts := Options{Repo: fixtureRepo, SHA: "sha"}
	readsFrom := func(g *v1.Graph, stack string) bool {
		return slices.ContainsFunc(g.Edges, func(e v1.Edge) bool {
			return e.From == v1.StackRef("stacks/app") && e.To == v1.StackRef(stack) && e.Type == v1.EdgeReadsState
		})
	}

	got, err := Scan(context.Background(), root, opts)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "node_modules/wrap/main.tf", outputsBlock("data", "net", `"stacks/db"`))
	repointed, err := Scan(context.Background(), root, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !readsFrom(got, "stacks/vpc") || !readsFrom(repointed, "stacks/db") {
		t.Errorf("edges = %v then %v, want stacks/app reading stacks/vpc then stacks/db", got.Edges, repointed.Edges)
	}
	if repointed.TreeHash == got.TreeHash {
		t.Error("tree hash unchanged after a module in node_modules changed the stack it reads")
	}
}

func TestScanLeavesOutTheIgnoredFilesOfAnIncludedStack(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	gitRun(t, root, "init", "-q", "-b", "main")
	writeFile(t, root, ".gitignore", "scratch.tf\n")
	writeFile(t, root, "stackorder.yaml", "version: 1\nstacks:\n  include: [stacks/app]\n")
	writeFile(t, root, "stacks/app/README.md", "# app\n")
	gitRun(t, root, "add", "-A")
	gitRun(t, root, "commit", "-q", "--no-gpg-sign", "-m", "base")
	writeFile(t, root, "stacks/app/scratch.tf", "terraform {\n"+moduleBlock("one", "../../modules/one"))
	opts := Options{Repo: fixtureRepo, SHA: "sha"}

	got, err := Scan(context.Background(), root, opts)
	if err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(t.TempDir(), "clone")
	gitRun(t, root, "clone", "-q", root, clone)
	want, err := Scan(context.Background(), clone, opts)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("working tree graph differs from the clean checkout's (-want +got):\n%s", diff)
	}
}

func symlink(t *testing.T, root, dest, rel string) {
	t.Helper()
	if err := os.Symlink(dest, filepath.Join(root, filepath.FromSlash(rel))); err != nil {
		t.Fatal(err)
	}
}
