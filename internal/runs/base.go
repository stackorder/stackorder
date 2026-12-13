package runs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/config"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/graph"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

const currentBaseName = "current base"

const listedCommits = 5

type baseChange struct {
	tip      string
	commits  int
	shas     []string
	missing  int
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

type stackGraphs []*v1.Graph

func baseGraphs(ctx context.Context, db *store.Store, repoID int64, id uuid.UUID) (stackGraphs, error) {
	g, err := db.GetGraphByID(ctx, id)
	if err != nil {
		return nil, storeErr(err, "graph %s", id)
	}
	return withDefaultGraph(ctx, db, repoID, g, id)
}

func withDefaultGraph(ctx context.Context, db *store.Store, repoID int64, g *v1.Graph, id uuid.UUID) (stackGraphs, error) {
	def, defID, err := db.GetDefaultGraph(ctx, repoID)
	switch {
	case errors.Is(err, store.ErrNotFound) || err == nil && defID == id:
		return stackGraphs{g}, nil
	case err != nil:
		return nil, storeErr(err, "default graph of repository %d", repoID)
	}
	return stackGraphs{g, def}, nil
}

func (gs stackGraphs) changed(cfg *v1.RepoConfig, paths, keys []string) []string {
	var out []string
	for _, g := range gs {
		for _, k := range directlyChanged(g, cfg, paths, keys) {
			if !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
	}
	slices.Sort(out)
	return out
}

func (s *Service) behindBase(ctx context.Context, c *gh.Client, repo store.Repo, g stackGraphs, head string, keys []string) (baseChange, error) {
	tip, err := s.defaultTip(ctx, c, repo)
	if err != nil || tip == head {
		return baseChange{tip: tip, complete: true}, err
	}
	cmp, err := compare(ctx, c, repo, head, tip)
	if err != nil {
		return baseChange{}, err
	}
	out := baseChange{tip: tip, commits: cmp.AheadBy, shas: commitSHAs(cmp), missing: cmp.BehindBy, complete: cmp.Complete()}
	switch {
	case cmp.AheadBy == 0:
	case !out.complete:
		out.stacks = slices.Clone(keys)
	default:
		out.stacks = g.changed(repoConfig(repo), cmp.Paths(), keys)
	}
	return out, nil
}

func commitSHAs(cmp *gh.Comparison) []string {
	out := make([]string, 0, len(cmp.Commits))
	for _, c := range cmp.Commits {
		if c.SHA != "" {
			out = append(out, c.SHA)
		}
	}
	return out
}

func (s *Service) mergeDiffers(ctx context.Context, c *gh.Client, repo store.Repo, g stackGraphs, head, merge string, keys []string) (baseChange, error) {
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
	out.stacks = g.changed(repoConfig(repo), differingPaths(toMerge.Files, toHead.Files), keys)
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
	if !ok || len(keys) == 0 || !in.merged && !pullOpen(pull) {
		return nil, nil
	}
	if in.merged && in.mergeSHA == "" {
		return []report.GateFailure{{Layer: report.LayerPlans, Name: currentBaseName, Stacks: keys, Reason: mergeUnknownReason(pull.HeadSHA)}}, nil
	}
	g, err := s.gateGraphs(ctx, in, id)
	if err != nil {
		return nil, err
	}
	if in.merged {
		d, err := s.mergeDiffers(ctx, in.client, in.repo, g, pull.HeadSHA, in.mergeSHA, keys)
		if err != nil || !d.moved() {
			return nil, err
		}
		return []report.GateFailure{{Layer: report.LayerPlans, Name: currentBaseName, Stacks: d.stacks, Reason: mergeDiffersReason(in.repo, d, pull.HeadSHA)}}, nil
	}
	return s.behindFailures(ctx, in.client, in.repo, g, pull.HeadSHA, keys, false)
}

func (s *Service) behindFailures(ctx context.Context, c *gh.Client, repo store.Repo, g stackGraphs, commit string, keys []string, merged bool) ([]report.GateFailure, error) {
	d, err := s.behindBase(ctx, c, repo, g, commit, keys)
	if err != nil {
		return nil, err
	}
	if merged && d.missing > 0 {
		return []report.GateFailure{{Layer: report.LayerPlans, Name: currentBaseName, Stacks: slices.Clone(keys), Reason: mergeOffBranchReason(repo, d, commit)}}, nil
	}
	if !d.moved() {
		return nil, nil
	}
	reason := behindReason(repo, d, commit)
	if merged {
		reason = mergeBehindReason(repo, d, commit)
	}
	return []report.GateFailure{{Layer: report.LayerPlans, Name: currentBaseName, Stacks: d.stacks, Reason: reason}}, nil
}

func (s *Service) gateGraphs(ctx context.Context, in gateInput, id uuid.UUID) (stackGraphs, error) {
	if in.preMerge == nil {
		return baseGraphs(ctx, s.st, in.repo.ID, id)
	}
	g, err := s.st.GetGraphByID(ctx, id)
	if err != nil {
		return nil, storeErr(err, "graph %s", id)
	}
	return stackGraphs{g, in.preMerge}, nil
}

func (s *Service) recoveredBehind(ctx context.Context, c *gh.Client, repo store.Repo, run store.Run, rows []store.RunStack) (string, error) {
	if !repoConfig(repo).Apply.RequireCurrentBaseEnabled() || run.GraphID == nil {
		return "", nil
	}
	var keys []string
	for _, rs := range rows {
		if rs.Status == v1.StackPlanned || rs.Status == v1.StackNoop {
			keys = append(keys, rs.Key)
		}
	}
	if len(keys) == 0 {
		return "", nil
	}
	g, err := baseGraphs(ctx, s.st, repo.ID, *run.GraphID)
	if err != nil {
		return "", err
	}
	failures, err := s.behindFailures(ctx, c, repo, g, run.SHA, keys, run.Trigger == v1.TriggerPullRequest)
	if err != nil || len(failures) == 0 {
		return "", err
	}
	stacks := make([]string, len(failures[0].Stacks))
	for i, k := range failures[0].Stacks {
		stacks[i] = "`" + k + "`"
	}
	return fmt.Sprintf("the apply gate now refuses %s as `%s`: %s", strings.Join(stacks, ", "), currentBaseName, failures[0].Reason), nil
}

func pullOpen(pull *gh.PullRequest) bool {
	return pull.State == gh.IssueOpen && !pull.Merged && pull.MergedAt == nil
}

func (s *Service) planBaseMoved(ctx context.Context, w *checkWriter, run store.Run) *report.BaseMoved {
	if run.Mode != v1.ModePlan || run.PRNumber == 0 || run.Status == v1.RunSuperseded || !repoConfig(w.repo).Apply.RequireCurrentBaseEnabled() {
		return nil
	}
	view, err := planViewAt(ctx, w.tx, run.RepoID, run.PRNumber, run.SHA)
	if err != nil || view.status() != v1.RunPlanned || len(view.rows) == 0 {
		return nil
	}
	id, ok := view.graphID()
	if !ok {
		return nil
	}
	g, err := baseGraphs(ctx, w.tx, run.RepoID, id)
	if err == nil {
		var d baseChange
		if d, err = s.behindBase(ctx, w.c, w.repo, g, run.SHA, view.keys()); err == nil && d.moved() && s.planPullOpen(ctx, w, run) {
			return &report.BaseMoved{Branch: w.repo.DefaultBranch, Tip: d.tip, Commits: d.commits, Stacks: d.stacks, Partial: !d.complete}
		}
	}
	if err != nil {
		s.log.WarnContext(ctx, "compare a plan with the default branch", "run_id", run.ID, "error", err)
		if s.planPullOpen(ctx, w, run) {
			return &report.BaseMoved{Branch: w.repo.DefaultBranch, Stacks: view.keys(), Unverified: true}
		}
	}
	return nil
}

func (s *Service) planPullOpen(ctx context.Context, w *checkWriter, run store.Run) bool {
	pull, err := w.c.GetPull(ctx, w.repo.FullName, run.PRNumber)
	if err != nil {
		s.log.WarnContext(ctx, "pull request of a plan", "run_id", run.ID, "error", err)
		return true
	}
	return pullOpen(pull)
}

func (s *Service) stickyBaseMoved(ctx context.Context, w *checkWriter, run, plan store.Run, moved *report.BaseMoved) *report.BaseMoved {
	if run.Mode == v1.ModePlan && run.SHA == plan.SHA {
		return moved
	}
	cfg := repoConfig(w.repo)
	if !cfg.Apply.RequireCurrentBaseEnabled() || cfg.Apply.Mode == v1.ApplyOnMerge {
		return nil
	}
	pull, err := w.c.GetPull(ctx, w.repo.FullName, plan.PRNumber)
	switch {
	case err != nil:
		s.log.WarnContext(ctx, "pull request of a plan", "run_id", plan.ID, "error", err)
	case !pullOpen(pull) || pull.HeadSHA != plan.SHA:
		return nil
	}
	return s.planBaseMoved(ctx, w, plan)
}

func (s *Service) flagOpenPlans(ctx context.Context, c *gh.Client, prev store.Repo, ev *gh.PushEvent, head string) error {
	repo, err := s.st.GetRepo(ctx, prev.ID)
	if err != nil {
		return storeErr(err, "repository %s", ev.RepoFullName())
	}
	was, on := repoConfig(prev).Apply.RequireCurrentBaseEnabled(), repoConfig(repo).Apply.RequireCurrentBaseEnabled()
	reloaded := head != "" && prev.ConfigSHA == head
	push := pushKey(ctx, firstNonEmpty(ev.After, head))
	switch {
	case was != on || reloaded:
		return s.flagPlansBehind(ctx, c, repo, nil, "", "", push)
	case on && !ev.Created && ev.After != "" && strings.Trim(ev.Before, "0") != "":
		pushed, err := compare(ctx, c, repo, ev.Before, ev.After)
		if err != nil {
			s.log.WarnContext(ctx, "compare a push to the default branch; comparing every open plan", "repo", repo.FullName, "error", err)
			return s.flagPlansBehind(ctx, c, repo, nil, "", "", push)
		}
		return s.flagPlansBehind(ctx, c, repo, pushed, ev.Before, ev.After, push)
	}
	return nil
}

func pushKey(ctx context.Context, after string) string {
	at := receivedAt(ctx)
	if at.IsZero() {
		return ""
	}
	return fmt.Sprintf("%s:%d", after, at.UnixNano())
}

func (s *Service) flagPlansBehind(ctx context.Context, c *gh.Client, repo store.Repo, pushed *gh.Comparison, before, after, push string) error {
	pulls, err := c.ListOpenPulls(ctx, repo.FullName, repo.DefaultBranch)
	if err != nil {
		return fmt.Errorf("runs: open pull requests of %s: %w", repo.FullName, err)
	}
	var errs []error
	for _, pull := range pulls {
		if pull.IsFork() {
			continue
		}
		view, ok, err := completedPlan(ctx, s.st, repo, pull.Number, pull.HeadSHA)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		job := RefreshPlanJob{RepoID: repo.ID, PR: pull.Number, Head: pull.HeadSHA}
		if pushed != nil && pushed.Complete() {
			id, _ := view.graphID()
			g, err := baseGraphs(ctx, s.st, repo.ID, id)
			if err != nil {
				return err
			}
			if len(g.changed(repoConfig(repo), pushed.Paths(), view.keys())) == 0 {
				job.Verify, job.Before, job.After = true, before, after
			}
		}
		var key string
		if push != "" {
			key = fmt.Sprintf("%s:%d:%d:%s:%s", JobRefreshPlan, repo.ID, pull.Number, pull.HeadSHA, push)
		}
		if err := s.later(ctx, JobRefreshPlan, job, key, func(ctx context.Context) error { return s.refreshPlan(ctx, job) }); err != nil {
			errs = append(errs, fmt.Errorf("runs: plan of #%d: %w", pull.Number, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) refreshPlan(ctx context.Context, j RefreshPlanJob) error {
	repo, err := s.st.GetRepo(ctx, j.RepoID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil
	case err != nil:
		return storeErr(err, "repository %d", j.RepoID)
	case repo.Suspended:
		return nil
	}
	view, ok, err := completedPlan(ctx, s.st, repo, j.PR, j.Head)
	if err != nil || !ok {
		return err
	}
	if j.Verify {
		c, err := s.client(ctx, repo)
		if err != nil {
			return err
		}
		unchanged, err := s.unchangedSince(ctx, c, repo, view, j.Head, j.Before, j.After)
		if err != nil || unchanged {
			return err
		}
	}
	return s.render(ctx, view.runs[0].ID, renderOpts{})
}

func (s *Service) reevaluatePlan(ctx context.Context, repo store.Repo, pr *gh.PullRequest) error {
	if pr.BaseRef != repo.DefaultBranch {
		return nil
	}
	view, ok, err := completedPlan(ctx, s.st, repo, pr.Number, pr.HeadSHA)
	if err != nil || !ok {
		return err
	}
	if err := s.render(ctx, view.runs[0].ID, renderOpts{}); err != nil {
		return fmt.Errorf("runs: plan of #%d: %w", pr.Number, err)
	}
	return nil
}

func completedPlan(ctx context.Context, db *store.Store, repo store.Repo, pr int, head string) (planView, bool, error) {
	view, err := planViewAt(ctx, db, repo.ID, pr, head)
	if err != nil {
		return view, false, err
	}
	_, ok := view.graphID()
	return view, ok && view.status() == v1.RunPlanned && len(view.rows) > 0, nil
}

func (s *Service) unchangedSince(ctx context.Context, c *gh.Client, repo store.Repo, view planView, head, before, after string) (bool, error) {
	id, _ := view.graphID()
	g, err := baseGraphs(ctx, s.st, repo.ID, id)
	if err != nil {
		return false, err
	}
	cfg := repoConfig(repo)
	for _, tip := range []string{after, before} {
		if tip == head {
			continue
		}
		cmp, err := compare(ctx, c, repo, head, tip)
		if err != nil {
			s.log.WarnContext(ctx, "compare a plan with the default branch", "run_id", view.runs[0].ID, "error", err)
			return false, nil
		}
		if !cmp.Complete() || len(g.changed(cfg, cmp.Paths(), view.keys())) > 0 {
			return false, nil
		}
	}
	return true, nil
}

func behindLead(repo store.Repo, d baseChange, what, commit string) string {
	commits := "1 commit"
	if d.commits != 1 {
		commits = fmt.Sprintf("%d commits", d.commits)
	}
	lead := fmt.Sprintf("the default branch `%s` (at %s) has %s%s that the %s %s does not contain", repo.DefaultBranch, shortSHA(d.tip), commits, commitList(repo, d, commit), what, shortSHA(commit))
	if !d.complete {
		return fmt.Sprintf("%s, and they change more than %d files, so they may change these stacks", lead, gh.MaxComparisonFiles-1)
	}
	return lead + ", and they change these stacks"
}

func behindReason(repo store.Repo, d baseChange, head string) string {
	if !d.complete {
		return behindLead(repo, d, "head commit", head) + "; update the branch and plan again"
	}
	return behindLead(repo, d, "head commit", head) + ", so this plan would undo them; update the branch and plan again"
}

func mergeBehindReason(repo store.Repo, d baseChange, merge string) string {
	lead := behindLead(repo, d, "merge commit", merge)
	if d.complete {
		lead += ", so applying the merge commit would undo them"
	}
	return lead + "; the merge commit was not applied, so apply the default branch with a manual run"
}

func mergeOffBranchReason(repo store.Repo, d baseChange, merge string) string {
	return fmt.Sprintf("the merge commit %s is no longer on the default branch `%s` (at %s), which was rewritten after the merge; the merge commit was not applied, so apply the default branch with a manual run",
		shortSHA(merge), repo.DefaultBranch, shortSHA(d.tip))
}

func commitList(repo store.Repo, d baseChange, from string) string {
	if len(d.shas) == 0 {
		return ""
	}
	short := make([]string, 0, listedCommits)
	for _, sha := range d.shas[:min(len(d.shas), listedCommits)] {
		short = append(short, shortSHA(sha))
	}
	list := strings.Join(short, ", ")
	if more := d.commits - len(short); more > 0 {
		list += fmt.Sprintf(" and %d more, listed at %s/compare/%s...%s", more, repoWebURL(repo), from, d.tip)
	}
	return " (" + list + ")"
}

func mergeDiffersReason(repo store.Repo, d baseChange, head string) string {
	compared := fmt.Sprintf("%s/compare/%s...%s", repoWebURL(repo), head, d.tip)
	if !d.complete {
		return fmt.Sprintf("the merge commit %s and the planned head commit %s differ in more than %d files, so they may differ in these stacks (compared at %s); the merge commit was not applied, so apply it with a manual run",
			shortSHA(d.tip), shortSHA(head), gh.MaxComparisonFiles-1, compared)
	}
	return fmt.Sprintf("the merge commit %s differs from the planned head commit %s in these stacks, because the default branch changed them after the plan (the commits it brings in are listed at %s); the merge commit was not applied, so apply it with a manual run",
		shortSHA(d.tip), shortSHA(head), compared)
}

func mergeUnknownReason(head string) string {
	return fmt.Sprintf("GitHub did not report the merge commit, so it cannot be compared with the planned head commit %s; the merge commit was not applied, so apply it with a manual run", shortSHA(head))
}
