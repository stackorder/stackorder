package runs

import (
	"context"
	"fmt"
	"slices"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/config"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/graph"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

const currentBaseName = "current base"

type baseChange struct {
	tip      string
	commits  int
	stacks   []string
	complete bool
}

func (b baseChange) moved() bool { return len(b.stacks) > 0 }

func (s *Service) defaultTip(ctx context.Context, c *gh.Client, repo store.Repo) (string, error) {
	sha, err := c.GetRef(ctx, repo.FullName, "heads/"+repo.DefaultBranch)
	if err != nil {
		return "", fmt.Errorf("runs: head of %s: %w", repo.FullName, err)
	}
	return sha, nil
}

func compare(ctx context.Context, c *gh.Client, repo store.Repo, base, head string) (*gh.Comparison, error) {
	cmp, err := c.CompareCommits(ctx, repo.FullName, base, head)
	if err != nil {
		return nil, fmt.Errorf("runs: compare %s with %s in %s: %w", shortSHA(base), shortSHA(head), repo.FullName, err)
	}
	return cmp, nil
}

func (s *Service) behindBase(ctx context.Context, c *gh.Client, repo store.Repo, g *v1.Graph, head string, keys []string) (baseChange, error) {
	tip, err := s.defaultTip(ctx, c, repo)
	if err != nil || tip == head {
		return baseChange{tip: tip, complete: true}, err
	}
	cmp, err := compare(ctx, c, repo, head, tip)
	if err != nil {
		return baseChange{}, err
	}
	out := baseChange{tip: tip, commits: cmp.AheadBy, complete: cmp.Complete()}
	switch {
	case cmp.AheadBy == 0:
	case !out.complete:
		out.stacks = slices.Clone(keys)
	default:
		out.stacks = directlyChanged(g, repoConfig(repo), cmp.Paths(), keys)
	}
	return out, nil
}

func (s *Service) mergeDiffers(ctx context.Context, c *gh.Client, repo store.Repo, g *v1.Graph, head, merge string, keys []string) (baseChange, error) {
	if merge == "" || merge == head {
		return baseChange{tip: merge, complete: true}, nil
	}
	toMerge, err := compare(ctx, c, repo, head, merge)
	if err != nil {
		return baseChange{}, err
	}
	toHead, err := compare(ctx, c, repo, merge, head)
	if err != nil {
		return baseChange{}, err
	}
	out := baseChange{tip: merge, commits: toMerge.AheadBy, complete: toMerge.Complete() && toHead.Complete()}
	if !out.complete {
		out.stacks = slices.Clone(keys)
		return out, nil
	}
	out.stacks = directlyChanged(g, repoConfig(repo), differingPaths(toMerge.Files, toHead.Files), keys)
	return out, nil
}

func differingPaths(toMerge, toHead []gh.ComparisonFile) []string {
	blobs := func(files []gh.ComparisonFile, side string) map[string]string {
		m := make(map[string]string, len(files))
		for _, f := range files {
			if f.PreviousFilename != "" && f.PreviousFilename != f.Filename {
				m[f.PreviousFilename] = "removed"
			}
			switch {
			case f.Status == "removed":
				m[f.Filename] = "removed"
			case f.SHA == "":
				m[f.Filename] = "unknown " + side
			default:
				m[f.Filename] = f.SHA
			}
		}
		return m
	}
	merged, planned := blobs(toMerge, "merge"), blobs(toHead, "head")
	var out []string
	for p, blob := range merged {
		if planned[p] != blob {
			out = append(out, p)
		}
	}
	for p := range planned {
		if _, ok := merged[p]; !ok {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func directlyChanged(g *v1.Graph, cfg *v1.RepoConfig, paths, keys []string) []string {
	if len(paths) == 0 || len(keys) == 0 {
		return nil
	}
	c := config.Default()
	if cfg != nil {
		cp := *cfg
		c = &cp
	}
	off := false
	c.Propagate.Dependents = &off
	resp, _ := graph.Resolve(g, graph.Input{ChangedPaths: paths, Config: c})
	if resp == nil {
		return slices.Clone(keys)
	}
	var out []string
	for _, a := range resp.Affected {
		if slices.Contains(keys, a.Key) && slices.ContainsFunc(a.Reasons, directReason) {
			out = append(out, a.Key)
		}
	}
	slices.Sort(out)
	return out
}

func directReason(r v1.Reason) bool {
	return r == v1.ReasonChanged || r == v1.ReasonWatchPath || r == v1.ReasonModule
}

func (s *Service) gateBase(ctx context.Context, in gateInput, pull *gh.PullRequest, view planView, keys []string) ([]report.GateFailure, error) {
	id, ok := view.graphID()
	open := pull.State == gh.IssueOpen && !pull.Merged && pull.MergedAt == nil
	if !ok || len(keys) == 0 || in.mergeSHA == "" && !open {
		return nil, nil
	}
	g, err := s.st.GetGraphByID(ctx, id)
	if err != nil {
		return nil, storeErr(err, "graph %s", id)
	}
	if in.mergeSHA != "" {
		d, err := s.mergeDiffers(ctx, in.client, in.repo, g, pull.HeadSHA, in.mergeSHA, keys)
		if err != nil || !d.moved() {
			return nil, err
		}
		return []report.GateFailure{{Layer: report.LayerPlans, Name: currentBaseName, Stacks: d.stacks, Reason: mergeDiffersReason(d, pull.HeadSHA)}}, nil
	}
	d, err := s.behindBase(ctx, in.client, in.repo, g, pull.HeadSHA, keys)
	if err != nil || !d.moved() {
		return nil, err
	}
	return []report.GateFailure{{Layer: report.LayerPlans, Name: currentBaseName, Stacks: d.stacks, Reason: behindReason(in.repo, d, pull.HeadSHA)}}, nil
}

func behindReason(repo store.Repo, d baseChange, head string) string {
	commits := "1 commit"
	if d.commits != 1 {
		commits = fmt.Sprintf("%d commits", d.commits)
	}
	lead := fmt.Sprintf("the default branch `%s` (at %s) has %s that the head commit %s does not contain", repo.DefaultBranch, shortSHA(d.tip), commits, shortSHA(head))
	if !d.complete {
		return fmt.Sprintf("%s, and they change more than %d files, so they may change these stacks; update the branch and plan again", lead, gh.MaxComparisonFiles-1)
	}
	return lead + ", and they change these stacks, so this plan would undo them; update the branch and plan again"
}

func mergeDiffersReason(d baseChange, head string) string {
	if !d.complete {
		return fmt.Sprintf("the merge commit %s and the planned head commit %s differ in more than %d files, so they may differ in these stacks; the merge commit was not applied, so apply it with a manual run",
			shortSHA(d.tip), shortSHA(head), gh.MaxComparisonFiles-1)
	}
	return fmt.Sprintf("the merge commit %s differs from the planned head commit %s in these stacks, because the default branch changed them after the plan; the merge commit was not applied, so apply it with a manual run",
		shortSHA(d.tip), shortSHA(head))
}
