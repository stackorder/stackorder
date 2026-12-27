package runs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/config"
	"github.com/stackorder/stackorder/internal/graph"
	"github.com/stackorder/stackorder/internal/oidc"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/store"
)

// UploadGraph stores the graph a plan run's resolve job scanned, resolves
// the affected stacks against it, records them on the run and creates the
// run's check runs and sticky comment. A dependency cycle fails the run and
// is reported in the response with a nil error. More affected stacks than
// v1.MaxMatrixJobs, which the plan workflow's matrix cannot hold, fail
// the run as a resolve failure that points to a `stackorder plan` comment;
// the run keeps its graph and affected stacks, which that comment plans.
//
// When the uploaded stackorder.yaml differs from the stored default-branch
// configuration, the graph is resolved under both and the affected sets
// are united, so a pull request cannot shrink its own affected set by
// editing its copy. Stacks of the default-branch graph (the latest graph
// before the first merge) that only the default-branch configuration
// discovers are added to the stored graph when that configuration finds
// them affected, unless the pull request deletes their directory, which is
// warned about instead. Every stack affected only under the default-branch
// configuration is planned too, with a warning naming the keys that
// differ.
func (s *Service) UploadGraph(ctx context.Context, p principal.Principal, runID string, req v1.GraphUploadRequest) (*v1.ResolveResponse, error) {
	run, repo, err := s.loadRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	c, err := claimsOf(p)
	if err != nil {
		return nil, err
	}
	if c.EventName != eventPullRequest {
		return nil, principal.Wrap(principal.ErrForbidden, "only the resolve job of a pull request uploads graphs; run %s was resolved by the server", run.ID)
	}
	if err := checkRepoClaims(c, repo); err != nil {
		return nil, err
	}
	if err := checkPullClaims(c, run); err != nil {
		return nil, err
	}
	if run.Mode != v1.ModePlan || run.Status != v1.RunPending && run.Status != v1.RunPlanning {
		return nil, principal.Wrap(principal.ErrConflict, "run %s is a %s run in status %s and takes no graph", run.ID, run.Mode, run.Status)
	}
	g := req.Graph
	switch {
	case g.SHA == "":
		g.SHA = run.SHA
	case g.SHA != run.SHA:
		return nil, &principal.InvalidError{Field: "graph.sha", Reason: fmt.Sprintf("is %s, the run is for %s", g.SHA, run.SHA)}
	}
	switch {
	case g.Repo == "":
		g.Repo = repo.FullName
	case !strings.EqualFold(g.Repo, repo.FullName):
		return nil, &principal.InvalidError{Field: "graph.repo", Reason: fmt.Sprintf("is %s, the run belongs to %s", g.Repo, repo.FullName)}
	}
	cfg, err := resolutionConfig(req.Config, repo)
	if err != nil {
		s.failResolution(ctx, run, repo, c, err)
		return nil, err
	}
	base := repoConfig(repo)
	var differs []string
	if req.Config != nil {
		differs = configDiff(base, cfg)
	}
	var baseline *v1.Graph
	if len(differs) > 0 {
		baseline = s.baselineGraph(ctx, repo)
	}
	stored, graphID, stackIDs, cached, err := s.storeGraph(ctx, repo, &g)
	if err != nil {
		return nil, err
	}
	locks, err := s.lockMap(ctx, repo.ID, run.PRNumber)
	if err != nil {
		return nil, err
	}
	applied, err := deployedStacks(ctx, s.st, repo.ID, run.PRNumber)
	if err != nil {
		return nil, err
	}
	in := graph.Input{ChangedPaths: req.ChangedPaths, Config: cfg, Requested: req.Stacks, Locks: locks, Applied: applied}
	resolved := s.withExternalDependents(ctx, repo, stored)
	resp, rerr := graph.Resolve(resolved, in)
	var removed []string
	if rerr == nil && len(differs) > 0 {
		extended := withDefaultBranchStacks(stored, baseline, in, cfg, base)
		extended, removed, err = s.withoutDeletedStacks(ctx, repo, run.SHA, stored, baseline, extended, req.ChangedPaths)
		if err != nil {
			return nil, s.failUnchecked(ctx, run, c, graphID, resp, err)
		}
		if extended != nil {
			extended.SHA = run.SHA
			id, ids, err := s.st.SaveGraph(ctx, repo.ID, extended)
			if err != nil {
				return nil, storeErr(err, "save graph of %s at %s", repo.FullName, shortSHA(run.SHA))
			}
			stored, graphID, stackIDs, cached = extended, id, ids, false
			resolved = s.withExternalDependents(ctx, repo, stored)
		}
		baseIn := in
		baseIn.Config = base
		baseResp, baseErr := graph.Resolve(resolved, baseIn)
		resp, rerr = unionResolution(resolved, resp, baseResp, baseErr, differs)
		if len(removed) > 0 && resp != nil {
			resp.Warnings = append(slices.Clone(resp.Warnings), fmt.Sprintf(
				"the stackorder.yaml of this pull request differs from the default branch's in %s; %s, which only the default branch's configuration discovers, no longer exists at %s and is recorded as removed",
				strings.Join(differs, ", "), strings.Join(removed, ", "), shortSHA(run.SHA)))
			slices.Sort(resp.Warnings)
		}
	}
	gone, def, err := s.removedStacks(ctx, repo, run.SHA, &g, req.ChangedPaths)
	if err != nil {
		return nil, s.failUnchecked(ctx, run, c, graphID, resp, err)
	}
	if resp != nil {
		resp.Removed = gone
	}
	refused := removalDependencies(&g, def, gone)
	switch {
	case errors.Is(rerr, graph.ErrCycle) && len(refused) == 0:
		resp.RunID, resp.Cached = run.ID.String(), cached
		if err := s.recordResolution(ctx, run, nil, graphID, 0, resp.Warnings, gone, v1.RunFailed); err != nil {
			return nil, err
		}
		s.renderQuiet(ctx, run.ID, renderOpts{resolve: resp})
		return resp, nil
	case rerr != nil && !errors.Is(rerr, graph.ErrCycle):
		if _, err := s.transition(ctx, run, v1.RunFailed, v1.RunPending, v1.RunPlanning); err != nil {
			return nil, err
		}
		s.renderQuiet(ctx, run.ID, renderOpts{resolveErr: rerr})
		return nil, &principal.InvalidError{Field: "graph", Reason: rerr.Error()}
	}
	if len(refused) > 0 {
		reason := removalRefusal(refused)
		if ownsRun(run, c) {
			if err := s.recordResolution(ctx, run, nil, graphID, 0, append(slices.Clone(resp.Warnings), resolveFailurePrefix+reason), gone, v1.RunFailed); err != nil {
				return nil, err
			}
			s.renderQuiet(ctx, run.ID, renderOpts{resolveErr: errors.New(reason)})
		}
		return nil, &principal.InvalidError{Field: "graph", Reason: reason}
	}
	if err := s.enforcePlanOutput(ctx, repo, resp.Affected); err != nil {
		return nil, err
	}
	rows := make([]store.RunStack, 0, len(resp.Affected))
	var ids []uuid.UUID
	for _, a := range resp.Affected {
		id, ok := stackIDs[a.Key]
		if !ok {
			continue
		}
		ids = append(ids, id)
		rows = append(rows, store.RunStack{
			StackID: id, Wave: a.Wave, Status: v1.StackPending, Reasons: a.Reasons, Via: a.Via,
			Environment: a.Environment, PlanOutput: a.PlanOutput,
		})
	}
	warnings := slices.Clone(resp.Warnings)
	for _, e := range resp.External {
		warnings = append(warnings, "external dependent "+e+" is not scheduled by this run")
	}
	if n := len(resp.Affected); n > v1.MaxMatrixJobs {
		reason := matrixLimitReason(n)
		if err := s.recordResolution(ctx, run, rows, graphID, len(resp.Waves), append(warnings, resolveFailurePrefix+reason), gone, v1.RunFailed); err != nil {
			return nil, err
		}
		s.renderQuiet(ctx, run.ID, renderOpts{resolveErr: errors.New(reason)})
		return nil, &principal.InvalidError{Field: "graph", Reason: reason}
	}
	target := v1.RunPlanning
	if len(rows) == 0 {
		target = v1.RunPlanned
	}
	if err := s.recordResolution(ctx, run, rows, graphID, len(resp.Waves), warnings, gone, target); err != nil {
		return nil, err
	}
	resp.RunID, resp.Cached = run.ID.String(), cached
	resp.Matrix = graph.BuildMatrix(resp.Affected, run.SHA)
	s.renderQuiet(ctx, run.ID, renderOpts{resolve: resp, stacks: ids})
	return resp, nil
}

func ownsRun(run store.Run, c *oidc.Claims) bool {
	wr, _ := c.RunIDInt()
	attempt, _ := strconv.Atoi(c.RunAttempt)
	return run.WorkflowRunID == wr && run.WorkflowRunAttempt == attempt
}

func (s *Service) failUnchecked(ctx context.Context, run store.Run, c *oidc.Claims, graphID uuid.UUID, resp *v1.ResolveResponse, cause error) error {
	if !ownsRun(run, c) {
		return cause
	}
	var warnings []string
	if resp != nil {
		warnings = slices.Clone(resp.Warnings)
	}
	reason := removalUncheckedPrefix + cause.Error() + ". Re-run the resolve job"
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), renderSettleTimeout)
	defer cancel()
	if err := s.recordResolution(ctx, run, nil, graphID, 0, append(warnings, resolveFailurePrefix+reason), nil, v1.RunFailed); err != nil {
		return err
	}
	s.renderQuiet(ctx, run.ID, renderOpts{resolveErr: errors.New(reason)})
	return cause
}

func matrixLimitReason(n int) string {
	return fmt.Sprintf("this commit affects %d stacks, more than the %d jobs GitHub Actions runs from one matrix, so the plan workflow cannot plan them; "+
		"comment `stackorder plan` to have the server plan them through stackorder-run.yml in dispatches of at most %d stacks, or split the pull request",
		n, v1.MaxMatrixJobs, v1.MaxMatrixJobs)
}

func (s *Service) failResolution(ctx context.Context, run store.Run, repo store.Repo, c *oidc.Claims, cause error) {
	if err := s.failResolve(ctx, run, repo, c, cause.Error()); err != nil && !errors.Is(err, principal.ErrConflict) {
		s.log.WarnContext(ctx, "fail a run whose graph was refused", "run_id", run.ID, "error", err)
	}
}

// ReportResolveFailure fails the pending plan run of a pull request whose
// resolve job failed before it could upload a graph, such as on an invalid
// stackorder.yaml or a git error. Only the workflow run attempt the run is
// bound to may report it. The reason, cut to maxResolveFailure
// bytes, becomes a run warning and the text of the failed
// stackorder/resolve check, and stackorder/plan fails with it.
func (s *Service) ReportResolveFailure(ctx context.Context, p principal.Principal, runID string, req v1.ResolveFailureRequest) (*v1.Run, error) {
	run, repo, err := s.loadRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	c, err := claimsOf(p)
	if err != nil {
		return nil, err
	}
	if c.EventName != eventPullRequest {
		return nil, principal.Wrap(principal.ErrForbidden, "only the resolve job of a pull request reports a resolve failure; run %s was resolved by the server", run.ID)
	}
	if err := checkRepoClaims(c, repo); err != nil {
		return nil, err
	}
	if err := checkPullClaims(c, run); err != nil {
		return nil, err
	}
	if err := s.failResolve(ctx, run, repo, c, req.Error); err != nil {
		return nil, err
	}
	detail, err := s.st.RunDetail(ctx, run.ID)
	if err != nil {
		return nil, storeErr(err, "run %s", run.ID)
	}
	return &detail, nil
}

func (s *Service) failResolve(ctx context.Context, run store.Run, repo store.Repo, c *oidc.Claims, text string) error {
	wr, _ := c.RunIDInt()
	attempt, _ := strconv.Atoi(c.RunAttempt)
	reason := resolveFailureText(text)
	var after store.Run
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		if err := tx.LockKey(ctx, planRunKey(run.RepoID, run.SHA, run.PRNumber, run.Mode)); err != nil {
			return err
		}
		cur, err := tx.GetRun(ctx, run.ID)
		if err != nil {
			return err
		}
		if cur.Status != v1.RunPending {
			return principal.Wrap(principal.ErrConflict, "run %s is in status %s; only a pending run takes a resolve failure", run.ID, cur.Status)
		}
		if cur.WorkflowRunID != wr || cur.WorkflowRunAttempt != attempt {
			return principal.Wrap(principal.ErrConflict, "run %s belongs to attempt %d of workflow run %d; only its resolve job reports a resolve failure", run.ID, cur.WorkflowRunAttempt, cur.WorkflowRunID)
		}
		if err := tx.AddRunWarning(ctx, run.ID, resolveFailurePrefix+reason); err != nil {
			return err
		}
		after, err = tx.UpdateRunStatus(ctx, run.ID, v1.RunFailed, v1.RunPending)
		return err
	})
	switch {
	case errors.Is(err, principal.ErrConflict):
		return err
	case err != nil:
		return storeErr(err, "fail run %s on its resolve failure", run.ID)
	}
	s.m.RunStatusChanged(after.Repo, after.Status, after.Trigger, after.Mode)
	s.log.InfoContext(ctx, "failed a plan run whose resolve job failed", "run_id", run.ID, "repo", repo.FullName, "pr", run.PRNumber)
	s.renderQuiet(ctx, run.ID, renderOpts{resolveErr: errors.New(reason)})
	return nil
}

const resolveFailurePrefix = "the resolve job failed: "

func resolveFailureOf(run store.Run) error {
	if run.Mode != v1.ModePlan || run.Status != v1.RunFailed {
		return nil
	}
	for _, w := range run.Warnings {
		if reason, ok := strings.CutPrefix(w, resolveFailurePrefix); ok {
			return errors.New(reason)
		}
	}
	return nil
}

func retriedResolveFailure(ctx context.Context, db *store.Store, run store.Run) (error, error) {
	cause := resolveFailureOf(run)
	if cause == nil {
		return nil, nil
	}
	newest, _, err := db.ListRuns(ctx, store.RunFilter{RepoID: run.RepoID, PRNumber: run.PRNumber, SHA: run.SHA, Mode: v1.ModePlan, Limit: 1})
	if err != nil {
		return nil, storeErr(err, "plan runs of pull request %d", run.PRNumber)
	}
	if len(newest) > 0 && newest[0].ID != run.ID {
		return nil, nil
	}
	return cause, nil
}

const maxResolveFailure = 4096

func resolveFailureText(text string) string {
	text = strings.TrimSpace(strings.ToValidUTF8(visibleNUL(text), "�"))
	if text == "" {
		return "the resolve job gave no reason"
	}
	return cutUTF8(text, maxResolveFailure)
}

func (s *Service) recordResolution(ctx context.Context, run store.Run, rows []store.RunStack, graphID uuid.UUID, waves int, warnings []string, removed []v1.RemovedStack, target v1.RunStatus) error {
	var before, after store.Run
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		if err := tx.LockKey(ctx, planRunKey(run.RepoID, run.SHA, run.PRNumber, run.Mode)); err != nil {
			return err
		}
		var err error
		if before, err = tx.GetRun(ctx, run.ID); err != nil {
			return err
		}
		if before.Status != v1.RunPending && before.Status != v1.RunPlanning ||
			before.WorkflowRunID != run.WorkflowRunID || before.WorkflowRunAttempt != run.WorkflowRunAttempt {
			return nil
		}
		if err := tx.UpsertRunStacks(ctx, run.ID, rows); err != nil {
			return err
		}
		if err := tx.SetRunGraph(ctx, run.ID, graphID, waves, warnings); err != nil {
			return err
		}
		if err := tx.SetRunRemoved(ctx, run.ID, removed); err != nil {
			return err
		}
		after, err = tx.UpdateRunStatus(ctx, run.ID, target, v1.RunPending, v1.RunPlanning)
		return err
	})
	switch {
	case errors.Is(err, store.ErrConflict):
		return principal.Wrap(principal.ErrConflict, "run %s left pending and planning while its graph was resolved", run.ID)
	case err != nil:
		return storeErr(err, "record resolution of run %s", run.ID)
	case after.ID == uuid.Nil:
		return principal.Wrap(principal.ErrConflict, "run %s is a %s run in status %s and takes no graph", run.ID, before.Mode, before.Status)
	}
	if after.Status != before.Status {
		s.m.RunStatusChanged(after.Repo, after.Status, after.Trigger, after.Mode)
	}
	return nil
}

func (s *Service) enforcePlanOutput(ctx context.Context, repo store.Repo, affected []v1.AffectedStack) error {
	cfg := repoConfig(repo)
	keys := make([]string, len(affected))
	for i, a := range affected {
		keys[i] = a.Key
	}
	defaults, err := s.defaultStackConfigs(ctx, repo, keys)
	if err != nil {
		return err
	}
	for i, a := range affected {
		summary, err := summaryOnDefaultBranch(cfg, defaults, a)
		if err != nil {
			s.log.WarnContext(ctx, "default-branch configuration does not render; plan output falls back to summary",
				"repo", repo.FullName, "stack", a.Key, "error", err)
		}
		if summary {
			affected[i].PlanOutput = string(v1.PlanOutputSummary)
		}
	}
	return nil
}

func summaryOnDefaultBranch(cfg *v1.RepoConfig, defaults map[string]*v1.StackConfig, a v1.AffectedStack) (bool, error) {
	eff, err := defaultEffective(cfg, defaults, a.Key, a.Path)
	if err != nil {
		return true, err
	}
	return eff.PlanOutput == v1.PlanOutputSummary, nil
}

func resolutionConfig(uploaded *v1.RepoConfig, repo store.Repo) (*v1.RepoConfig, error) {
	if uploaded == nil {
		return repoConfig(repo), nil
	}
	c := *uploaded
	config.ApplyDefaults(&c)
	if err := config.Validate(&c); err != nil {
		return nil, &principal.InvalidError{Field: "config", Reason: err.Error()}
	}
	return &c, nil
}

func (s *Service) storeGraph(ctx context.Context, repo store.Repo, g *v1.Graph) (*v1.Graph, uuid.UUID, map[string]uuid.UUID, bool, error) {
	if g.TreeHash != "" {
		found, id, err := s.st.FindGraphByTreeHash(ctx, repo.ID, g.TreeHash)
		switch {
		case err == nil && sameWatchGlobs(found, g):
			ids, err := s.st.GraphStackIDs(ctx, id)
			if err != nil {
				return nil, uuid.Nil, nil, false, storeErr(err, "stacks of graph %s", id)
			}
			return found, id, ids, true, nil
		case err != nil && !errors.Is(err, store.ErrNotFound):
			return nil, uuid.Nil, nil, false, storeErr(err, "graph by tree hash")
		}
	}
	id, ids, err := s.st.SaveGraph(ctx, repo.ID, g)
	if err != nil {
		return nil, uuid.Nil, nil, false, storeErr(err, "save graph of %s at %s", repo.FullName, shortSHA(g.SHA))
	}
	return g, id, ids, false, nil
}

// A server older than watch_globs stored graphs without them under the same tree hash.
func sameWatchGlobs(stored, uploaded *v1.Graph) bool {
	globs := make(map[string][]string, len(stored.Stacks))
	for _, st := range stored.Stacks {
		globs[st.Key] = st.WatchGlobs
	}
	for _, st := range uploaded.Stacks {
		if !slices.Equal(globs[st.Key], st.WatchGlobs) {
			return false
		}
	}
	return true
}

func (s *Service) lockMap(ctx context.Context, repoID int64, pr int) (map[string]v1.LockInfo, error) {
	locks, err := s.st.ListLocks(ctx, repoID)
	if err != nil {
		return nil, storeErr(err, "locks")
	}
	out := map[string]v1.LockInfo{}
	for _, l := range locks {
		if pr == 0 || l.PRNumber != pr {
			out[l.StackKey] = l.ToV1()
		}
	}
	return out, nil
}

func (s *Service) withExternalDependents(ctx context.Context, repo store.Repo, g *v1.Graph) *v1.Graph {
	deps, err := s.st.ExternalDependents(ctx, repo.ID)
	if err != nil {
		s.log.WarnContext(ctx, "list external dependents", "repo", repo.FullName, "error", err)
		return g
	}
	return augmentExternal(g, deps)
}

func augmentExternal(g *v1.Graph, deps []store.ExternalDependent) *v1.Graph {
	if len(deps) == 0 {
		return g
	}
	local := map[string]bool{}
	known := map[string]bool{}
	for _, st := range g.Stacks {
		known[st.Key] = true
		if !st.External && (st.Repo == "" || strings.EqualFold(st.Repo, g.Repo)) {
			local[st.Key] = true
		}
	}
	out := *g
	out.Stacks = slices.Clone(g.Stacks)
	out.Edges = slices.Clone(g.Edges)
	for _, d := range deps {
		if !local[d.ToKey] {
			continue
		}
		key := v1.QualifiedStackKey(d.Repo, d.FromKey)
		if !known[key] {
			known[key] = true
			path, instance := v1.SplitStackKey(d.FromKey)
			out.Stacks = append(out.Stacks, v1.Stack{Key: key, Path: path, Instance: instance, Repo: d.Repo, External: true})
		}
		out.Edges = append(out.Edges, v1.Edge{From: v1.StackRef(key), To: v1.StackRef(d.ToKey), Type: d.Type})
	}
	return &out
}

func (s *Service) transition(ctx context.Context, run store.Run, to v1.RunStatus, from ...v1.RunStatus) (bool, error) {
	_, moved, err := s.transitionRun(ctx, run, to, from...)
	return moved, err
}

func (s *Service) transitionRun(ctx context.Context, run store.Run, to v1.RunStatus, from ...v1.RunStatus) (store.Run, bool, error) {
	moved, err := s.st.UpdateRunStatus(ctx, run.ID, to, from...)
	switch {
	case errors.Is(err, store.ErrConflict):
		return store.Run{}, false, nil
	case err != nil:
		return store.Run{}, false, storeErr(err, "move run %s to %s", run.ID, to)
	}
	if moved.Status != run.Status {
		s.m.RunStatusChanged(moved.Repo, moved.Status, moved.Trigger, moved.Mode)
	}
	return moved, true, nil
}
