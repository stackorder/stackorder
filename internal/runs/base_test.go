package runs

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/store"
)

func baseGraph() *v1.Graph {
	stack := func(k string) v1.Stack { return v1.Stack{Key: k, Path: k} }
	return &v1.Graph{
		Repo:   "acme/infra",
		Stacks: []v1.Stack{stack("stacks/prod/vpc"), stack("stacks/prod/eks"), stack("stacks/prod/apps"), stack("stacks/staging/vpc")},
		Modules: []v1.Module{
			{Key: "acme/infra//modules/vpc", Kind: v1.ModuleLocal, Path: "modules/vpc"},
			{Key: "acme/infra//modules/net", Kind: v1.ModuleLocal, Path: "modules/net"},
		},
		Edges: []v1.Edge{
			{From: v1.StackRef("stacks/prod/vpc"), To: v1.ModuleRef("acme/infra//modules/vpc"), Type: v1.EdgeUsesModule},
			{From: v1.ModuleRef("acme/infra//modules/vpc"), To: v1.ModuleRef("acme/infra//modules/net"), Type: v1.EdgeUsesModule},
			{From: v1.StackRef("stacks/prod/eks"), To: v1.StackRef("stacks/prod/vpc"), Type: v1.EdgeDependsOn},
			{From: v1.StackRef("stacks/prod/apps"), To: v1.StackRef("stacks/prod/eks"), Type: v1.EdgeReadsState},
		},
	}
}

func TestDirectlyChanged(t *testing.T) {
	all := []string{"stacks/prod/vpc", "stacks/prod/eks", "stacks/prod/apps", "stacks/staging/vpc"}
	tests := []struct {
		name  string
		cfg   *v1.RepoConfig
		paths []string
		keys  []string
		want  []string
	}{
		{name: "a file of an applied stack", paths: []string{"stacks/prod/vpc/main.tf"}, keys: all, want: []string{"stacks/prod/vpc"}},
		{name: "dependents of a changed stack are left out", paths: []string{"stacks/prod/vpc/main.tf"}, keys: []string{"stacks/prod/eks", "stacks/prod/apps"}},
		{name: "a stack that is not applied", paths: []string{"stacks/staging/vpc/main.tf"}, keys: []string{"stacks/prod/vpc"}},
		{name: "a local module the stack uses", paths: []string{"modules/vpc/variables.tf"}, keys: all, want: []string{"stacks/prod/vpc"}},
		{name: "a module nested in a module the stack uses", paths: []string{"modules/net/main.tf"}, keys: all, want: []string{"stacks/prod/vpc"}},
		{name: "unrelated paths", paths: []string{"README.md", "docs/index.md"}, keys: all},
		{name: "ignored paths", cfg: &v1.RepoConfig{Stacks: v1.StacksConfig{Ignore: []string{"**/*.md"}}}, paths: []string{"stacks/prod/vpc/README.md"}, keys: all},
		{name: "no paths", keys: all},
		{name: "no keys", paths: []string{"stacks/prod/vpc/main.tf"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, directlyChanged(baseGraph(), tt.cfg, tt.paths, tt.keys))
		})
	}
}

func TestDirectlyChangedKeepsTheConfigurationUnchanged(t *testing.T) {
	on := true
	cfg := &v1.RepoConfig{Propagate: v1.PropagateConfig{Dependents: &on}}
	directlyChanged(baseGraph(), cfg, []string{"stacks/prod/vpc/main.tf"}, []string{"stacks/prod/vpc"})
	assert.True(t, *cfg.Propagate.Dependents)
}

func TestDirectlyChangedRefusesEveryKeyOfAnInvalidGraph(t *testing.T) {
	assert.Equal(t, []string{"a", "b"}, directlyChanged(nil, nil, []string{"x"}, []string{"a", "b"}))
}

func TestStackGraphsChangedUnitesEveryGraph(t *testing.T) {
	planned := baseGraph()
	planned.Edges = planned.Edges[1:]
	keys := []string{"stacks/prod/vpc", "stacks/staging/vpc"}
	paths := []string{"modules/vpc/main.tf"}
	assert.Empty(t, stackGraphs{planned}.changed(nil, paths, keys), "the planned graph no longer uses the module")
	assert.Equal(t, []string{"stacks/prod/vpc"}, stackGraphs{planned, baseGraph()}.changed(nil, paths, keys), "the default-branch graph still uses it")
	assert.Equal(t, []string{"stacks/prod/vpc"}, stackGraphs{baseGraph(), baseGraph()}.changed(nil, []string{"stacks/prod/vpc/main.tf"}, keys), "a stack both graphs change is named once")
}

func TestDifferingPaths(t *testing.T) {
	tests := []struct {
		name     string
		toMerge  []gh.ComparisonFile
		toHead   []gh.ComparisonFile
		expected []string
	}{
		{
			name:     "a merge commit carries only the base's changes",
			toMerge:  []gh.ComparisonFile{{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"}},
			expected: []string{"stacks/prod/vpc/nat.tf"},
		},
		{
			name: "a squash or rebase repeats the head's own changes",
			toMerge: []gh.ComparisonFile{
				{Filename: "stacks/prod/vpc/tags.tf", Status: "modified", SHA: "t2"},
				{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"},
			},
			toHead:   []gh.ComparisonFile{{Filename: "stacks/prod/vpc/tags.tf", Status: "modified", SHA: "t2"}},
			expected: []string{"stacks/prod/vpc/nat.tf"},
		},
		{
			name:    "the same squash without base changes",
			toMerge: []gh.ComparisonFile{{Filename: "stacks/prod/vpc/tags.tf", Status: "modified", SHA: "t2"}},
			toHead:  []gh.ComparisonFile{{Filename: "stacks/prod/vpc/tags.tf", Status: "modified", SHA: "t2"}},
		},
		{
			name:     "a file both changed, merged into a third version",
			toMerge:  []gh.ComparisonFile{{Filename: "stacks/prod/vpc/main.tf", Status: "modified", SHA: "m3"}},
			toHead:   []gh.ComparisonFile{{Filename: "stacks/prod/vpc/main.tf", Status: "modified", SHA: "m2"}},
			expected: []string{"stacks/prod/vpc/main.tf"},
		},
		{
			name:     "a head change the merge dropped",
			toHead:   []gh.ComparisonFile{{Filename: "stacks/prod/vpc/main.tf", Status: "modified", SHA: "m2"}},
			expected: []string{"stacks/prod/vpc/main.tf"},
		},
		{
			name:    "a removal on both sides",
			toMerge: []gh.ComparisonFile{{Filename: "stacks/prod/vpc/old.tf", Status: "removed", SHA: "o1"}},
			toHead:  []gh.ComparisonFile{{Filename: "stacks/prod/vpc/old.tf", Status: "removed"}},
		},
		{
			name:     "a rename on the base side",
			toMerge:  []gh.ComparisonFile{{Filename: "stacks/prod/vpc/b.tf", PreviousFilename: "stacks/prod/vpc/a.tf", Status: "renamed", SHA: "a1"}},
			expected: []string{"stacks/prod/vpc/a.tf", "stacks/prod/vpc/b.tf"},
		},
		{
			name:     "a file without a blob is never taken as unchanged",
			toMerge:  []gh.ComparisonFile{{Filename: "stacks/prod/vpc/main.tf", Status: "modified"}},
			toHead:   []gh.ComparisonFile{{Filename: "stacks/prod/vpc/main.tf", Status: "modified"}},
			expected: []string{"stacks/prod/vpc/main.tf"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, differingPaths(tt.toMerge, tt.toHead))
		})
	}
}

func TestBaseChangeReasons(t *testing.T) {
	repo := store.Repo{FullName: "acme/infra", DefaultBranch: "main"}
	head := "3333333333333333333333333333333333333333"
	tip := "1111111111111111111111111111111111111111"
	assert.Equal(t, "the default branch `main` (at 1111111) has 2 commits that the head commit 3333333 does not contain, and they change these stacks, so this plan would undo them; update the branch and plan again",
		behindReason(repo, baseChange{tip: tip, commits: 2, complete: true}, head))
	assert.Contains(t, behindReason(repo, baseChange{tip: tip, commits: 1, complete: true}, head), "has 1 commit that")
	assert.Contains(t, behindReason(repo, baseChange{tip: tip, commits: 2, shas: []string{"a1b2c3d4e5", "e4f5a6b7c8"}, complete: true}, head),
		"has 2 commits (a1b2c3d, e4f5a6b) that the head commit 3333333 does not contain")
	many := baseChange{tip: tip, commits: 300, complete: true}
	for i := range 250 {
		many.shas = append(many.shas, fmt.Sprintf("%07d", i))
	}
	assert.Contains(t, behindReason(repo, many, head),
		"has 300 commits (0000000, 0000001, 0000002, 0000003, 0000004 and 295 more, listed at https://github.com/acme/infra/compare/"+head+"..."+tip+") that the head commit")
	assert.Contains(t, behindReason(repo, baseChange{tip: tip, commits: 40}, head), "they change more than 299 files, so they may change these stacks")
	assert.Equal(t, "the merge commit 5555555 differs from the planned head commit 3333333 in these stacks, because the default branch changed them after the plan (the commits it brings in are listed at https://github.com/acme/infra/compare/"+head+"...5555555555555555555555555555555555555555); the merge commit was not applied, so apply it with a manual run",
		mergeDiffersReason(repo, baseChange{tip: "5555555555555555555555555555555555555555", complete: true}, head))
	assert.Contains(t, mergeDiffersReason(repo, baseChange{tip: "5555555555555555555555555555555555555555"}, head), "differ in more than 299 files, so they may differ in these stacks (compared at https://github.com/acme/infra/compare/"+head+"...5555555555555555555555555555555555555555)")
	merge := "5555555555555555555555555555555555555555"
	assert.Equal(t, "the default branch `main` (at 1111111) has 1 commit that the merge commit 5555555 does not contain, and they change these stacks, so applying the merge commit would undo them; the merge commit was not applied, so apply the default branch with a manual run",
		mergeBehindReason(repo, baseChange{tip: tip, commits: 1, complete: true}, merge))
	assert.Equal(t, "the default branch `main` (at 1111111) has 2 commits that the merge commit 5555555 does not contain, and they change more than 299 files, so they may change these stacks; the merge commit was not applied, so apply the default branch with a manual run",
		mergeBehindReason(repo, baseChange{tip: tip, commits: 2}, merge))
	assert.Equal(t, "the merge commit 5555555 is no longer on the default branch `main` (at 1111111), which was rewritten after the merge; the merge commit was not applied, so apply the default branch with a manual run",
		mergeOffBranchReason(repo, baseChange{tip: tip, missing: 1, complete: true}, merge))
}
