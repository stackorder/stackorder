package runs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/command"
	"github.com/stackorder/stackorder/internal/config"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

func (s *Service) eventRepo(ctx context.Context, ev *gh.EventCommon) (store.Repo, bool, error) {
	if ev.Repository == nil {
		return store.Repo{}, false, nil
	}
	repo, err := s.st.GetRepo(ctx, ev.Repository.ID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return store.Repo{}, false, nil
	case err != nil:
		return store.Repo{}, false, storeErr(err, "repository %s", ev.Repository.FullName)
	}
	if repo, err = s.followRename(ctx, repo, ev.Repository.FullName, ev.InstallationID()); err != nil {
		return store.Repo{}, false, err
	}
	return repo, !repo.Suspended, nil
}

// followRename records the full name and installation GitHub now gives a
// stored repository when a delivery or a runner token names it otherwise,
// or, when installationID is not 0, comes from another installation. They
// are read back from GitHub through that installation, or the stored one,
// under a per-repository lock rather than taken from the caller, which may
// predate a later rename or transfer; a repository that installation cannot
// read is left as stored, and the installation is changed only to one of
// the account that owns the repository now.
func (s *Service) followRename(ctx context.Context, repo store.Repo, fullName string, installationID int64) (store.Repo, error) {
	if installationID == 0 {
		installationID = repo.InstallationID
	}
	if fullName == "" || (fullName == repo.FullName && installationID == repo.InstallationID) {
		return repo, nil
	}
	if repo.Suspended && installationID == repo.InstallationID {
		return repo, nil
	}
	out, from := repo, repo.FullName
	var changed bool
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		if err := tx.LockKey(ctx, fmt.Sprintf("repo-identity:%d", repo.ID)); err != nil {
			return err
		}
		cur, err := tx.GetRepo(ctx, repo.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return storeErr(err, "repository %s", repo.FullName)
		}
		out, from = cur, cur.FullName
		c, err := s.gh.Client(ctx, installationID)
		if err != nil {
			return fmt.Errorf("runs: github client for installation %d: %w", installationID, err)
		}
		meta, err := c.GetRepositoryByID(ctx, repo.ID)
		if errors.Is(err, gh.ErrNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("runs: repository %d (%s): %w", repo.ID, fullName, err)
		}
		move, err := s.ownerInstallation(ctx, tx, cur, meta.FullName, installationID)
		if err != nil || meta.FullName == "" || (meta.FullName == cur.FullName && move == 0) {
			return err
		}
		if out, err = tx.RenameRepo(ctx, cur.ID, meta.FullName, move); err != nil {
			return storeErr(err, "record the new name %s of repository %s", meta.FullName, cur.FullName)
		}
		changed = true
		return nil
	})
	if err != nil {
		return repo, err
	}
	if changed {
		s.log.InfoContext(ctx, "repository renamed or transferred", "repo_id", repo.ID,
			"from", from, "to", out.FullName, "installation", out.InstallationID)
		if out.FullName != from {
			s.refreshDriftGauge(ctx)
		}
	}
	return out, nil
}

// ownerInstallation returns installationID when it is not the stored
// installation of repo and belongs to the account owning fullName, which a
// public repository readable by any installation does not prove; else 0.
func (s *Service) ownerInstallation(ctx context.Context, tx *store.Store, repo store.Repo, fullName string, installationID int64) (int64, error) {
	if installationID == repo.InstallationID {
		return 0, nil
	}
	inst, err := tx.GetInstallation(ctx, installationID)
	if errors.Is(err, store.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, storeErr(err, "installation %d", installationID)
	}
	owner, _, _ := strings.Cut(fullName, "/")
	if !strings.EqualFold(owner, inst.Account) {
		return 0, nil
	}
	return installationID, nil
}

// FollowRepoName records the name GitHub now gives a stored repository
// that a runner token names otherwise, as a delivery would, and returns the
// repository as stored afterwards.
func (s *Service) FollowRepoName(ctx context.Context, repo store.Repo, fullName string) (store.Repo, error) {
	return s.followRename(ctx, repo, fullName, 0)
}

// HandlePullRequest reacts to pull request activity: a fork gets a neutral
// plan check and nothing runs, a new head commit supersedes older plans, a
// merge into the default branch releases locks (before_merge) or starts the
// apply (on_merge, unless the repository is archived) and makes the pull request's graph the default-branch
// graph, and a close without such a merge stops the pull request's running
// apply, or warns about the locks it keeps when none runs.
func (s *Service) HandlePullRequest(ctx context.Context, ev *gh.PullRequestEvent) error {
	repo, ok, err := s.eventRepo(ctx, &ev.EventCommon)
	if err != nil || !ok {
		return err
	}
	pr := &ev.PullRequest
	switch ev.Action {
	case "opened", "synchronize", "reopened":
		if pr.IsFork() {
			return s.forkNotice(ctx, repo, pr.HeadSHA)
		}
		if ev.Action != "synchronize" {
			return nil
		}
		c, err := s.client(ctx, repo)
		if err != nil {
			return err
		}
		head, err := s.pullHead(ctx, c, repo, pr.Number)
		if err != nil {
			return err
		}
		s.supersede(ctx, repo, pr.Number, head)
		return nil
	case "closed":
		if repo, err = s.syncDefaultBranch(ctx, repo, ev.Repository.DefaultBranch); err != nil {
			return err
		}
		if pr.Merged && pr.BaseRef == repo.DefaultBranch {
			return s.onMerged(ctx, repo, ev)
		}
		return s.onClosedUnmerged(ctx, repo, pr.Number, pr.ClosedAt, ev.Sender.Login)
	}
	return nil
}

func (s *Service) forkNotice(ctx context.Context, repo store.Repo, sha string) error {
	c, err := s.client(ctx, repo)
	if err != nil {
		return err
	}
	existing, err := c.ListCheckRunsForRef(ctx, repo.FullName, sha, report.CheckPlan)
	if err != nil {
		return fmt.Errorf("runs: check runs of %s: %w", shortSHA(sha), err)
	}
	if len(existing) > 0 {
		return nil
	}
	title, summary := report.ForkNotice()
	_, err = c.CreateCheckRun(ctx, repo.FullName, gh.CheckRunParams{
		Name: report.CheckPlan, HeadSHA: sha, Status: gh.CheckRunCompleted, Conclusion: gh.ConclusionNeutral,
		CompletedAt: s.now(), Output: gh.CheckRunOutput{Title: title, Summary: summary},
	})
	if err != nil {
		return fmt.Errorf("runs: fork notice on %s: %w", shortSHA(sha), err)
	}
	return nil
}

func (s *Service) onMerged(ctx context.Context, repo store.Repo, ev *gh.PullRequestEvent) error {
	pr := &ev.PullRequest
	if repoConfig(repo).Apply.Mode == v1.ApplyOnMerge {
		preMerge, err := s.recordMergeGraph(ctx, repo, pr)
		if err != nil || repo.Archived {
			return err
		}
		return s.applyOnMerge(ctx, repo, ev, preMerge)
	}
	if err := s.releaseMergeLocks(ctx, repo, ev); err != nil {
		return err
	}
	return s.recordDefaultGraph(ctx, repo, pr, false)
}

func (s *Service) recordMergeGraph(ctx context.Context, repo store.Repo, pr *gh.PullRequest) (*v1.Graph, error) {
	m, err := s.st.CaptureMergeGraph(ctx, repo.ID, pr.Number, firstNonEmpty(pr.MergeCommitSHA, pr.HeadSHA))
	if err != nil {
		return nil, storeErr(err, "default graph before the merge of #%d", pr.Number)
	}
	if m.Recorded {
		return m.Previous, nil
	}
	return m.Previous, s.recordDefaultGraph(ctx, repo, pr, true)
}

func (s *Service) releaseMergeLocks(ctx context.Context, repo store.Repo, ev *gh.PullRequestEvent) error {
	pr := &ev.PullRequest
	released, err := s.st.ReleaseLocksForPR(ctx, repo.ID, pr.Number)
	if err != nil {
		return storeErr(err, "release locks of #%d", pr.Number)
	}
	if len(released) == 0 {
		return nil
	}
	for _, l := range released {
		s.audit(ctx, ev.Sender.Login, "unlock", v1.QualifiedStackKey(repo.FullName, l.StackKey), map[string]any{
			"repo": repo.FullName, "stack": l.StackKey, "stack_id": l.StackID.String(), "pr": pr.Number,
			"run_id": l.RunID.String(), "via": "merge",
		})
	}
	s.refreshLocksGauge(ctx)
	s.comment(ctx, repo, pr.Number, report.UnlockedComment(lockInfos(released), ev.Sender.Login))
	return nil
}

func (s *Service) recordDefaultGraph(ctx context.Context, repo store.Repo, pr *gh.PullRequest, merge bool) error {
	runs, _, err := s.st.ListRuns(ctx, store.RunFilter{RepoID: repo.ID, PRNumber: pr.Number, Mode: v1.ModePlan, Limit: 50})
	if err != nil {
		return storeErr(err, "plan runs of #%d", pr.Number)
	}
	var graphID *uuid.UUID
	for _, r := range runs {
		if r.GraphID == nil {
			continue
		}
		if r.SHA == pr.HeadSHA {
			graphID = r.GraphID
			break
		}
		if graphID == nil {
			graphID = r.GraphID
		}
	}
	if graphID == nil {
		return nil
	}
	mergeCommit := firstNonEmpty(pr.MergeCommitSHA, pr.HeadSHA)
	var change store.DefaultGraphChange
	_, _, err = s.atDefaultHead(ctx, repo, mergeCommit, func(tx *store.Store) error {
		var err error
		if merge {
			change, err = tx.SetMergeDefaultGraph(ctx, repo.ID, pr.Number, mergeCommit, *graphID)
		} else {
			change, err = tx.SetDefaultGraph(ctx, repo.ID, *graphID)
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return storeErr(err, "record default graph of %s", repo.FullName)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.defaultGraphChanged(ctx, repo, mergeCommit, change)
	return nil
}

func (s *Service) applyOnMerge(ctx context.Context, repo store.Repo, ev *gh.PullRequestEvent, preMerge *v1.Graph) error {
	pr := &ev.PullRequest
	sha := firstNonEmpty(pr.MergeCommitSHA, pr.HeadSHA)
	merger := ev.Sender.Login
	var existing bool
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		if err := tx.LockKey(ctx, fmt.Sprintf("merge:%d:%d", repo.ID, pr.Number)); err != nil {
			return err
		}
		runs, _, err := tx.ListRuns(ctx, store.RunFilter{RepoID: repo.ID, PRNumber: pr.Number, SHA: sha, Mode: v1.ModeApply, Limit: 1})
		if err != nil || len(runs) > 0 {
			existing = len(runs) > 0
			return err
		}
		existing, err = tx.HasAudit(ctx, auditApplyFrozen, map[string]any{"repo_id": repo.ID, "sha": sha})
		return err
	})
	if err != nil {
		return storeErr(err, "apply runs of #%d", pr.Number)
	}
	if existing {
		return nil
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return err
	}
	res, err := s.gate(ctx, gateInput{repo: repo, client: c, pr: pr.Number, requester: merger, pull: pr, mergeSHA: sha, preMerge: preMerge,
		layers: layerAuthorization | layerPlans | layerChecks | layerLocks})
	if err != nil {
		return err
	}
	opts, err := s.reportOptions(ctx, s.st, repo, pr.Number)
	if err != nil {
		return err
	}
	if nothingToApply(res) || emptyPlansGate(res) {
		return nil
	}
	cmd := "stackorder apply (on merge)"
	frozen, err := s.activeFreeze(ctx, s.st, repo.ID)
	if err != nil {
		return err
	}
	if frozen != nil && (len(res.failures) > 0 || len(res.keys) > 0) {
		return s.refuseFrozenMerge(ctx, repo, pr, sha, merger, cmd, *frozen)
	}
	if len(res.failures) > 0 {
		s.comment(ctx, repo, pr.Number, report.RefusalComment(cmd, res.failures, opts))
		return nil
	}
	if len(res.keys) == 0 {
		return nil
	}
	_, failures, err := s.startApply(ctx, applyRequest{
		repo: repo, pr: pr.Number, sha: sha, baseSHA: pr.BaseSHA, view: res.view,
		keys: res.keys, trigger: v1.TriggerPullRequest, requester: merger,
	})
	var held *frozenError
	if errors.As(err, &held) {
		return s.refuseFrozenMerge(ctx, repo, pr, sha, merger, cmd, held.freeze)
	}
	if err != nil {
		return err
	}
	if len(failures) > 0 {
		s.comment(ctx, repo, pr.Number, report.RefusalComment(cmd, failures, opts))
	}
	return nil
}

// refuseFrozenMerge records the refusal of a merge a freeze stopped before
// commenting it, so a replay of the merge after the freeze does not apply
// it.
func (s *Service) refuseFrozenMerge(ctx context.Context, repo store.Repo, pr *gh.PullRequest, sha, merger, cmd string, f store.Freeze) error {
	if err := s.recordAudit(ctx, merger, auditApplyFrozen, repo.FullName, withDetail(withDetail(withDetail(withDetail(freezeDetails(f), "repo", repo.FullName), "repo_id", repo.ID), "pr", pr.Number), "sha", sha)); err != nil {
		return storeErr(err, "record the frozen merge of #%d", pr.Number)
	}
	s.comment(ctx, repo, pr.Number, report.FrozenRefusal(cmd, *reportFreeze(&f), true))
	return nil
}

func (s *Service) onClosedUnmerged(ctx context.Context, repo store.Repo, pr int, closedAt *time.Time, actor string) error {
	runs, err := unfinishedApplies(ctx, s.st, repo.ID, pr)
	if err != nil {
		return storeErr(err, "apply runs of #%d", pr)
	}
	var stoppedAny bool
	var errs []error
	for _, run := range runs {
		if !stoppable(run) {
			continue
		}
		var stopped bool
		switch {
		case closedAt == nil || !run.CreatedAt.After(*closedAt):
			stopped, err = s.stopApply(ctx, repo, run, actor)
		case !run.CreatedAt.Truncate(time.Second).After(*closedAt):
			// closed_at has whole seconds, so only the pull request tells a close in the apply's second apart.
			stopped, err = s.stopIfClosed(ctx, repo, run, actor)
		}
		errs = append(errs, err)
		stoppedAny = stoppedAny || stopped
	}
	if err := errors.Join(errs...); err != nil || stoppedAny {
		return err
	}
	locks, err := s.st.ListLocks(ctx, repo.ID)
	if err != nil {
		return storeErr(err, "locks of %s", repo.FullName)
	}
	var held []store.Lock
	for _, l := range locks {
		if l.PRNumber == pr {
			held = append(held, l)
		}
	}
	if len(held) == 0 {
		return nil
	}
	target := fmt.Sprintf("pr:%s#%d", repo.FullName, pr)
	n, err := s.st.CountAudit(ctx, "lock_warning", target, s.now().Add(-staleLockAge))
	if err != nil || n > 0 {
		return err
	}
	opts, err := s.reportOptions(ctx, s.st, repo, pr)
	if err != nil {
		return err
	}
	body, err := s.lockWarning(ctx, pr, held, opts)
	if err != nil {
		return err
	}
	s.audit(ctx, "", "lock_warning", target, map[string]any{"locks": len(held)})
	s.comment(ctx, repo, pr, body)
	return nil
}

// HandlePullRequestReview is subscribed so that approvals reach the server
// promptly, but it changes no state: the apply gate reads reviews from
// GitHub when a command asks for an apply, so there is nothing to refresh
// and it returns nil.
func (s *Service) HandlePullRequestReview(context.Context, *gh.PullRequestReviewEvent) error {
	return nil
}

// HandleCheckSuite is subscribed for completeness; check suites carry
// nothing the server acts on, so it returns nil.
func (s *Service) HandleCheckSuite(context.Context, *gh.CheckSuiteEvent) error {
	return nil
}

// HandleCheckRun re-plans on a "Re-run" click: one stack for a
// "stackorder/plan: <key>" check, every affected stack for the
// "stackorder/plan" roll-up. An archived repository plans nothing.
func (s *Service) HandleCheckRun(ctx context.Context, ev *gh.CheckRunEvent) error {
	if ev.Action != "rerequested" || isBot(ev.Sender) {
		return nil
	}
	name := ev.CheckRun.Name
	var keys []string
	switch {
	case name == report.CheckPlan:
	case strings.HasPrefix(name, report.CheckPlan+": "):
		keys = []string{strings.TrimPrefix(name, report.CheckPlan+": ")}
	default:
		return nil
	}
	repo, ok, err := s.eventRepo(ctx, &ev.EventCommon)
	if err != nil || !ok || repo.Archived {
		return err
	}
	pr, err := s.checkRunPR(ctx, repo, ev.CheckRun)
	if err != nil || pr == 0 {
		return err
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return err
	}
	perm, err := s.permission(ctx, c, repo, ev.Sender.Login)
	if err != nil || !gh.HasPushPermission(perm) {
		return err
	}
	cmd := &command.Command{Verb: command.Plan, Stacks: keys}
	out, err := s.commandPlan(ctx, repo, c, pr, cmd, ev.Sender.Login, v1.TriggerRerequest)
	if err != nil {
		return err
	}
	s.audit(ctx, ev.Sender.Login, "rerun", repo.FullName, map[string]any{
		"repo": repo.FullName, "pr": pr, "check": name, "accepted": out.accepted, "reason": out.reason,
	})
	return nil
}

func (s *Service) checkRunPR(ctx context.Context, repo store.Repo, cr gh.CheckRun) (int, error) {
	if len(cr.PullRequests) > 0 {
		return cr.PullRequests[0].Number, nil
	}
	runs, _, err := s.st.ListRuns(ctx, store.RunFilter{RepoID: repo.ID, SHA: cr.HeadSHA, Mode: v1.ModePlan, Limit: 20})
	if err != nil {
		return 0, storeErr(err, "plan runs of %s", shortSHA(cr.HeadSHA))
	}
	for _, r := range runs {
		if r.PRNumber > 0 {
			return r.PRNumber, nil
		}
	}
	return 0, nil
}

func (s *Service) workflowPath() string { return ".github/workflows/" + s.cfg.WorkflowFile }

// HandleWorkflowRun binds a workflow run of stackorder-run.yml to its
// dispatch, by an earlier binding or by its display title; when several
// dispatches of a wave share the title, the stacks named by the run's jobs
// decide, and a run whose dispatch is already bound elsewhere binds
// nothing. On completion it closes the dispatch: stacks it carried that
// never reported are marked unknown, which fails the run. The completion
// of any other workflow run closes the pull request plan run it
// registered, as closeUnreportedPlan describes.
func (s *Service) HandleWorkflowRun(ctx context.Context, ev *gh.WorkflowRunEvent) error {
	wr := ev.WorkflowRun
	path := wr.Path
	if path == "" && ev.Workflow != nil {
		path = ev.Workflow.Path
	}
	if path != s.workflowPath() {
		return s.pullPlanWorkflowRun(ctx, ev)
	}
	repo, ok, err := s.eventRepo(ctx, &ev.EventCommon)
	if err != nil || !ok {
		return err
	}
	d, found, err := s.dispatchForWorkflowRun(ctx, repo, wr, "")
	if err != nil || !found {
		return err
	}
	if wr.Status != gh.RunStatusCompleted && ev.Action != "completed" {
		return s.cancelLateWorkflowRun(ctx, repo, d, wr)
	}
	return s.completeDispatch(ctx, d, firstNonEmpty(wr.Conclusion, "unknown"), wr.RunAttempt)
}

func (s *Service) dispatchForWorkflowRun(ctx context.Context, repo store.Repo, wr gh.WorkflowRun, environment string) (store.Dispatch, bool, error) {
	d, err := s.st.FindDispatchByWorkflowRun(ctx, wr.ID)
	if err == nil {
		return d, d.RepoID == repo.ID, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return store.Dispatch{}, false, storeErr(err, "dispatch of workflow run %d", wr.ID)
	}
	t, ok := parseDisplayTitle(wr.DisplayTitle)
	if !ok {
		return store.Dispatch{}, false, nil
	}
	run, err := s.st.GetRun(ctx, t.RunID)
	if errors.Is(err, store.ErrNotFound) {
		return store.Dispatch{}, false, nil
	}
	if err != nil {
		return store.Dispatch{}, false, storeErr(err, "run %s", t.RunID)
	}
	if run.RepoID != repo.ID || run.Mode != t.Mode {
		return store.Dispatch{}, false, nil
	}
	dispatches, err := s.st.ListDispatches(ctx, run.ID)
	if err != nil {
		return store.Dispatch{}, false, storeErr(err, "dispatches of run %s", run.ID)
	}
	var titled []store.Dispatch
	for _, cand := range dispatches {
		if cand.Wave == t.Wave && cand.Mode == t.Mode && (environment == "" || strings.EqualFold(cand.Environment, environment)) {
			titled = append(titled, cand)
		}
	}
	switch len(titled) {
	case 0:
		return store.Dispatch{}, false, nil
	case 1:
		d = titled[0]
	default:
		picked, ok, err := s.dispatchByJobs(ctx, repo, run, wr.ID, titled)
		if err != nil || !ok {
			return store.Dispatch{}, false, err
		}
		d = picked
	}
	if d.WorkflowRunID != nil || d.CompletedAt != nil {
		return store.Dispatch{}, false, nil
	}
	if err := s.st.SetDispatchWorkflowRun(ctx, d.ID, wr.ID); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return store.Dispatch{}, false, nil
		}
		return store.Dispatch{}, false, storeErr(err, "bind dispatch %s", d.ID)
	}
	d.WorkflowRunID = &wr.ID
	return d, true, nil
}

func (s *Service) dispatchByJobs(ctx context.Context, repo store.Repo, run store.Run, workflowRunID int64, candidates []store.Dispatch) (store.Dispatch, bool, error) {
	c, err := s.client(ctx, repo)
	if err != nil {
		return store.Dispatch{}, false, err
	}
	jobs, err := c.ListWorkflowJobs(ctx, repo.FullName, workflowRunID)
	if err != nil {
		return store.Dispatch{}, false, fmt.Errorf("runs: jobs of workflow run %d: %w", workflowRunID, err)
	}
	rows, err := s.st.GetRunStacks(ctx, run.ID)
	if err != nil {
		return store.Dispatch{}, false, storeErr(err, "stacks of run %s", run.ID)
	}
	if run, err = s.runAfterRows(ctx, run); err != nil {
		return store.Dispatch{}, false, err
	}
	d, ok := pickDispatch(run, jobs, rows, candidates)
	return d, ok, nil
}

func pickDispatch(run store.Run, jobs []gh.WorkflowJob, rows []store.RunStack, candidates []store.Dispatch) (store.Dispatch, bool) {
	carried := make([][]store.RunStack, len(candidates))
	for i, d := range candidates {
		for _, rs := range rows {
			if carriedBy(run, rs, d) {
				carried[i] = append(carried[i], rs)
			}
		}
	}
	picked := -1
	for _, j := range jobs {
		for i := range candidates {
			if _, ok := matchJobStack(j.Name, carried[i]); !ok {
				continue
			}
			if picked >= 0 && picked != i {
				return store.Dispatch{}, false
			}
			picked = i
		}
	}
	if picked < 0 {
		return store.Dispatch{}, false
	}
	return candidates[picked], true
}

func (s *Service) completeDispatch(ctx context.Context, d store.Dispatch, conclusion string, attempt int) error {
	var jobs []gh.WorkflowJob
	warning := ""
	if conclusion == gh.ConclusionCancelled {
		warning = fmt.Sprintf("the workflow run of the wave %d dispatch was cancelled in GitHub", d.Wave)
		if d.WorkflowRunID != nil {
			warning = fmt.Sprintf("workflow run %d of the wave %d dispatch was cancelled in GitHub", *d.WorkflowRunID, d.Wave)
		}
		switch {
		case d.Mode != v1.ModeApply || d.WorkflowRunID == nil:
			d.Conclusion = conclusion
		case attempt <= 1:
			var (
				rerun bool
				err   error
			)
			if jobs, rerun, err = s.dispatchJobs(ctx, d, attempt); err != nil {
				return err
			}
			if !rerun {
				d.Conclusion = conclusion
			}
		}
	}
	return s.markVanished(ctx, d, conclusion, jobs, warning)
}

func (s *Service) dispatchJobs(ctx context.Context, d store.Dispatch, attempt int) ([]gh.WorkflowJob, bool, error) {
	repo, err := s.st.GetRepo(ctx, d.RepoID)
	if err != nil {
		return nil, false, storeErr(err, "repository of dispatch %s", d.ID)
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return nil, false, err
	}
	wr, err := c.GetWorkflowRun(ctx, repo.FullName, *d.WorkflowRunID)
	if err != nil && !errors.Is(err, gh.ErrNotFound) {
		return nil, false, fmt.Errorf("runs: workflow run %d: %w", *d.WorkflowRunID, err)
	}
	if err == nil && wr.RunAttempt > max(attempt, 1) {
		return nil, true, nil
	}
	var jobs []gh.WorkflowJob
	if attempt > 0 {
		jobs, err = c.ListWorkflowRunAttemptJobs(ctx, repo.FullName, *d.WorkflowRunID, attempt)
	} else {
		jobs, err = c.ListWorkflowJobs(ctx, repo.FullName, *d.WorkflowRunID)
	}
	if err != nil {
		return nil, false, fmt.Errorf("runs: jobs of workflow run %d: %w", *d.WorkflowRunID, err)
	}
	return jobs, false, nil
}

func (s *Service) markVanished(ctx context.Context, d store.Dispatch, conclusion string, jobs []gh.WorkflowJob, warning string) error {
	var (
		run     store.Run
		changed []store.RunStack
	)
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		var err error
		if run, changed, err = markCarriedUnknown(ctx, tx, d, jobs); err != nil {
			return err
		}
		if _, err := tx.CompleteDispatch(ctx, d.ID, conclusion); err != nil {
			return storeErr(err, "complete dispatch %s", d.ID)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, rs := range changed {
		s.m.StackFinished(run.Repo, run.Mode, rs.Status, 0)
	}
	if run.Status == v1.RunCancelled && run.CancelledBy != "" {
		warning = ""
	}
	return s.settleUnknown(ctx, run, changed, warning)
}

func markCarriedUnknown(ctx context.Context, st *store.Store, d store.Dispatch, jobs []gh.WorkflowJob) (store.Run, []store.RunStack, error) {
	// Rows first: a stack is detached only after its run is marked stopped, so the later run read sees the marker.
	rows, err := st.GetRunStacks(ctx, d.RunID)
	if err != nil {
		return store.Run{}, nil, storeErr(err, "stacks of run %s", d.RunID)
	}
	run, err := st.GetRun(ctx, d.RunID)
	if err != nil {
		return run, nil, storeErr(err, "run %s", d.RunID)
	}
	var carried []store.RunStack
	for _, rs := range rows {
		if carriedBy(run, rs, d) {
			carried = append(carried, rs)
		}
	}
	var cancelled func(store.RunStack) bool
	if d.Conclusion == gh.ConclusionCancelled {
		cancelled = neverStarted(run.Mode, carried, jobs)
	}
	changed, err := markRowsGone(ctx, st, run, carried, cancelled)
	return run, changed, err
}

func neverStarted(mode v1.RunMode, rows []store.RunStack, jobs []gh.WorkflowJob) func(store.RunStack) bool {
	jobOf := map[uuid.UUID]gh.WorkflowJob{}
	for _, j := range jobs {
		if rs, ok := matchJobStack(j.Name, rows); ok {
			jobOf[rs.StackID] = j
		}
	}
	return func(rs store.RunStack) bool {
		if j, ok := jobOf[rs.StackID]; ok {
			return !jobStarted(j)
		}
		return slices.Contains(unstartedStatuses(mode), rs.Status)
	}
}

func jobStarted(j gh.WorkflowJob) bool {
	if j.Status != gh.RunStatusCompleted {
		return !jobNotStarted(j.Status)
	}
	return j.RunnerName != "" || len(j.Steps) > 0
}

func markRowsUnknown(ctx context.Context, st *store.Store, run store.Run, rows []store.RunStack) ([]store.RunStack, error) {
	return markRowsGone(ctx, st, run, rows, nil)
}

func markRowsGone(ctx context.Context, st *store.Store, run store.Run, rows []store.RunStack, cancelled func(store.RunStack) bool) ([]store.RunStack, error) {
	var changed []store.RunStack
	for _, rs := range rows {
		if finishedFor(run.Mode, rs.Status) {
			continue
		}
		to := v1.StackUnknown
		if cancelled != nil && cancelled(rs) {
			to = v1.StackCancelled
		}
		_, err := st.UpdateRunStack(ctx, run.ID, rs.StackID, store.RunStackPatch{
			Status: &to, IfStatus: []v1.StackStatus{rs.Status},
		})
		switch {
		case errors.Is(err, store.ErrConflict):
			continue
		case err != nil:
			return changed, storeErr(err, "mark %s %s", rs.Key, to)
		}
		rs.Status = to
		changed = append(changed, rs)
	}
	return changed, nil
}

func (s *Service) settleUnknown(ctx context.Context, run store.Run, marked []store.RunStack, warning string) error {
	if len(marked) == 0 && warning == "" {
		if err := s.advance(ctx, run.ID); err != nil {
			return err
		}
		return s.renderIfFinished(ctx, run)
	}
	if warning != "" {
		if err := s.st.AddRunWarning(ctx, run.ID, warning); err != nil {
			return storeErr(err, "record warning on run %s", run.ID)
		}
	}
	changed := make([]uuid.UUID, 0, len(marked))
	for _, rs := range marked {
		changed = append(changed, rs.StackID)
	}
	if run.Mode == v1.ModeApply {
		for _, rs := range marked {
			if rs.Status == v1.StackCancelled {
				continue
			}
			row, err := s.st.GetRunStack(ctx, run.ID, rs.StackID)
			if err != nil {
				return storeErr(err, "stack row %s", rs.StackID)
			}
			blocked, err := s.blockDependents(ctx, run, row)
			if err != nil {
				return err
			}
			changed = append(changed, blocked...)
		}
	}
	if err := s.advance(ctx, run.ID); err != nil {
		return err
	}
	return s.render(ctx, run.ID, renderOpts{stacks: changed})
}

func (s *Service) renderIfFinished(ctx context.Context, before store.Run) error {
	after, err := s.st.GetRun(ctx, before.ID)
	if err != nil {
		return storeErr(err, "run %s", before.ID)
	}
	if after.Status == before.Status || !after.Status.Terminal() {
		return nil
	}
	return s.render(ctx, before.ID, renderOpts{allStacks: true})
}

func carriedBy(run store.Run, rs store.RunStack, d store.Dispatch) bool {
	if rs.DispatchID != nil {
		return *rs.DispatchID == d.ID
	}
	if d.Mode != v1.ModeApply {
		return true
	}
	return !stoppedByClose(run) && rs.Status != v1.StackSkipped && rs.Wave == d.Wave && strings.EqualFold(rs.Environment, d.Environment)
}

func finishedFor(mode v1.RunMode, st v1.StackStatus) bool {
	if mode == v1.ModeApply {
		return st.Terminal()
	}
	return planDone(st)
}

// HandleWorkflowJob records the job URL of a stack and moves it to
// planning or applying when its matrix job starts, for jobs of a bound
// dispatch of stackorder-run.yml and for the plan jobs of the pull request
// workflow run that registered a plan run. A plan job that completes
// without success fails the plan its stack reported from the same attempt
// of the workflow run, since a step after the report, such as the plan
// artifact upload, did not succeed; a skipped job ran no step, so it is
// another job named after the stack. Jobs it cannot match to a stack are
// ignored.
func (s *Service) HandleWorkflowJob(ctx context.Context, ev *gh.WorkflowJobEvent) error {
	job := ev.WorkflowJob
	repo, ok, err := s.eventRepo(ctx, &ev.EventCommon)
	if err != nil || !ok {
		return err
	}
	ended := job.Status == gh.RunStatusCompleted || ev.Action == "completed"
	if ended && job.Conclusion != "" && job.Conclusion != gh.ConclusionSuccess && job.Conclusion != gh.ConclusionSkipped {
		if err := s.failReportedPlan(ctx, repo, job); err != nil {
			return err
		}
	} else if ended && repoConfig(repo).Apply.SkipEmptyPlans {
		if err := s.renderPlansOfJob(ctx, repo, job); err != nil {
			return err
		}
	}
	run, carried, found, err := s.jobStacks(ctx, repo, job.RunID)
	if err != nil || !found {
		return err
	}
	rs, ok := matchJobStack(job.Name, carried)
	if !ok {
		return nil
	}
	patch := store.RunStackPatch{}
	if job.HTMLURL != "" && job.HTMLURL != rs.JobURL {
		patch.JobURL = &job.HTMLURL
	}
	if job.Status == gh.RunStatusInProgress || job.Status == gh.RunStatusWaiting {
		started := v1.StackApplying
		from := []v1.StackStatus{v1.StackPlanned, v1.StackPending}
		if run.Mode != v1.ModeApply {
			started, from = v1.StackPlanning, []v1.StackStatus{v1.StackPending}
		}
		if slices.Contains(from, rs.Status) {
			patch.Status, patch.IfStatus = &started, from
		}
	}
	if patch.Status == nil && patch.JobURL == nil {
		return nil
	}
	if _, err := s.st.UpdateRunStack(ctx, run.ID, rs.StackID, patch); err != nil && !errors.Is(err, store.ErrConflict) {
		return storeErr(err, "record job of %s", rs.Key)
	}
	return s.render(ctx, run.ID, renderOpts{stacks: []uuid.UUID{rs.StackID}})
}

const planJobEndedText = "the plan job ended ("

func (s *Service) failReportedPlan(ctx context.Context, repo store.Repo, job gh.WorkflowJob) error {
	runs, err := s.st.ListRunsByPlanRun(ctx, repo.ID, job.RunID, job.RunAttempt)
	if err != nil {
		return storeErr(err, "plan runs of workflow run %d", job.RunID)
	}
	for _, run := range runs {
		if run.Status == v1.RunSuperseded {
			continue
		}
		rows, err := s.st.GetRunStacks(ctx, run.ID)
		if err != nil {
			return storeErr(err, "stacks of run %s", run.ID)
		}
		rs, ok := matchJobStack(job.Name, rows)
		if !ok || rs.PlanRunID != job.RunID || rs.PlanRunAttempt != job.RunAttempt {
			continue
		}
		if err := s.failPlanOf(ctx, run, rs, job); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) failPlanOf(ctx context.Context, run store.Run, rs store.RunStack, job gh.WorkflowJob) error {
	switch {
	case rs.Status == v1.StackFailed && strings.HasPrefix(rs.ErrorText, planJobEndedText):
	case rs.Status != v1.StackPlanned:
		return nil
	default:
		failed := v1.StackFailed
		text := fmt.Sprintf(planJobEndedText+"%s) after it reported the plan, so the plan artifact may not have been uploaded; "+
			"comment `stackorder plan` to plan again", job.Conclusion)
		_, err := s.st.UpdateRunStack(ctx, run.ID, rs.StackID, store.RunStackPatch{
			Status: &failed, IfStatus: []v1.StackStatus{v1.StackPlanned}, ErrorText: &text,
			IfPlanRunID: &job.RunID, IfPlanRunAttempt: &job.RunAttempt,
		})
		switch {
		case errors.Is(err, store.ErrConflict):
			return nil
		case err != nil:
			return storeErr(err, "fail the plan of %s", rs.Key)
		}
		s.log.InfoContext(ctx, "failed a plan whose job ended without success after reporting it", "run_id", run.ID,
			"stack", rs.Key, "workflow_run_id", job.RunID, "attempt", job.RunAttempt, "conclusion", job.Conclusion)
	}
	if err := s.advance(ctx, run.ID); err != nil {
		return err
	}
	return s.render(ctx, run.ID, renderOpts{stacks: []uuid.UUID{rs.StackID}})
}

func (s *Service) jobStacks(ctx context.Context, repo store.Repo, workflowRunID int64) (store.Run, []store.RunStack, bool, error) {
	var (
		run      store.Run
		dispatch *store.Dispatch
	)
	d, err := s.st.FindDispatchByWorkflowRun(ctx, workflowRunID)
	switch {
	case err == nil:
		if d.RepoID != repo.ID {
			return store.Run{}, nil, false, nil
		}
		dispatch = &d
		if run, err = s.st.GetRun(ctx, d.RunID); err != nil {
			return store.Run{}, nil, false, storeErr(err, "run %s", d.RunID)
		}
	case errors.Is(err, store.ErrNotFound):
		run, err = s.st.FindRunByWorkflowRun(ctx, repo.ID, workflowRunID)
		if errors.Is(err, store.ErrNotFound) {
			return store.Run{}, nil, false, nil
		}
		if err != nil {
			return store.Run{}, nil, false, storeErr(err, "run of workflow run %d", workflowRunID)
		}
		if run.Trigger != v1.TriggerPullRequest || run.Mode != v1.ModePlan {
			return store.Run{}, nil, false, nil
		}
	default:
		return store.Run{}, nil, false, storeErr(err, "dispatch of workflow run %d", workflowRunID)
	}
	if run.Status == v1.RunSuperseded || run.Status.Terminal() {
		return store.Run{}, nil, false, nil
	}
	rows, err := s.st.GetRunStacks(ctx, run.ID)
	if err != nil {
		return store.Run{}, nil, false, storeErr(err, "stacks of run %s", run.ID)
	}
	if dispatch == nil {
		return run, rows, true, nil
	}
	if run, err = s.runAfterRows(ctx, run); err != nil {
		return store.Run{}, nil, false, err
	}
	var carried []store.RunStack
	for _, rs := range rows {
		if carriedBy(run, rs, *dispatch) {
			carried = append(carried, rs)
		}
	}
	return run, carried, true, nil
}

func (s *Service) syncDefaultBranch(ctx context.Context, repo store.Repo, branch string) (store.Repo, error) {
	if branch == "" || branch == repo.DefaultBranch {
		return repo, nil
	}
	updated, err := s.st.SetRepoDefaultBranch(ctx, repo.ID, branch)
	if err != nil {
		return repo, storeErr(err, "update default branch of %s", repo.FullName)
	}
	return updated, nil
}

// HandlePush keeps the stored default-branch configuration and default
// branch name current, marks the plans of open pull requests out of date
// when a push to the default branch changes their stacks, and records
// module versions when a semver tag is pushed to a repository whose git
// modules stacks consume.
func (s *Service) HandlePush(ctx context.Context, ev *gh.PushEvent) error {
	repo, ok, err := s.eventRepo(ctx, &ev.EventCommon)
	if err != nil || !ok {
		return err
	}
	if repo, err = s.syncDefaultBranch(ctx, repo, ev.Repository.DefaultBranch); err != nil {
		return err
	}
	if ev.Deleted {
		return nil
	}
	switch {
	case ev.Branch() != "" && ev.Branch() == repo.DefaultBranch:
		c, err := s.client(ctx, repo)
		if err != nil {
			return err
		}
		head, err := c.GetRef(ctx, repo.FullName, "heads/"+repo.DefaultBranch)
		switch {
		case errors.Is(err, gh.ErrNotFound):
			head = ev.After
		case err != nil:
			return fmt.Errorf("runs: head of %s: %w", repo.FullName, err)
		}
		if err := s.loadConfig(ctx, c, repo, head, ev.Sender.Login); err != nil {
			return err
		}
		return s.flagOpenPlans(ctx, c, repo, ev)
	case ev.IsTag():
		return s.recordTag(ctx, repo, ev)
	}
	return nil
}

func (s *Service) loadConfig(ctx context.Context, c *gh.Client, repo store.Repo, sha, actor string) error {
	ref := firstNonEmpty(sha, repo.DefaultBranch)
	data, err := c.GetContents(ctx, repo.FullName, config.RootFile, ref)
	if errors.Is(err, gh.ErrNotFound) {
		if err := s.st.UpdateRepoConfig(ctx, repo.ID, nil, sha); err != nil {
			return storeErr(err, "clear configuration of %s", repo.FullName)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("runs: %s of %s at %s: %w", config.RootFile, repo.FullName, shortSHA(ref), err)
	}
	cfg, err := config.Parse(data)
	if err != nil {
		s.audit(ctx, actor, "config_invalid", "repo:"+repo.FullName, map[string]any{"sha": sha, "error": err.Error()})
		s.log.WarnContext(ctx, "invalid stackorder.yaml on the default branch; keeping the previous configuration", "repo", repo.FullName, "sha", sha, "error", err)
		return nil
	}
	if err := s.st.UpdateRepoConfig(ctx, repo.ID, cfg, sha); err != nil {
		return storeErr(err, "store configuration of %s", repo.FullName)
	}
	return nil
}

func (s *Service) recordTag(ctx context.Context, repo store.Repo, ev *gh.PushEvent) error {
	tag := ev.TagName()
	if _, ok := parseSemver(tag); !ok {
		return nil
	}
	modules, err := s.st.ListModules(ctx, store.ModuleFilter{Kind: v1.ModuleGit})
	if err != nil {
		return storeErr(err, "git modules")
	}
	name := strings.ToLower(repo.FullName)
	families := map[string]store.Module{}
	for _, m := range modules {
		k := strings.ToLower(m.Key)
		if k == name || strings.HasPrefix(k, name+"//") || strings.HasPrefix(k, name+"@") {
			if _, ok := families[m.BaseKey]; !ok {
				families[m.BaseKey] = m
			}
		}
	}
	var at = s.now()
	if ev.HeadCommit != nil && !ev.HeadCommit.Timestamp.IsZero() {
		at = ev.HeadCommit.Timestamp.UTC()
	}
	bases := make([]string, 0, len(families))
	for b := range families {
		bases = append(bases, b)
	}
	slices.Sort(bases)
	for _, b := range bases {
		m := families[b]
		if err := s.st.RecordModuleVersion(ctx, m.ID, tag, ev.After, at); err != nil {
			return storeErr(err, "record %s of %s", tag, b)
		}
		s.logBehind(ctx, m, b)
	}
	return nil
}

func (s *Service) logBehind(ctx context.Context, m store.Module, family string) {
	versions, err := s.st.ListModuleVersions(ctx, m.ID)
	if err != nil {
		return
	}
	released := make([]string, len(versions))
	for i, v := range versions {
		released[i] = v.Version
	}
	consumers, err := s.st.ModuleConsumers(ctx, m.ID)
	if err != nil {
		return
	}
	for _, c := range consumers {
		if n, ok := versionsBehind(released, c.Ref); ok && n > 0 {
			s.log.InfoContext(ctx, "module consumer behind", "module", family, "repo", c.Repo, "stack", c.StackKey, "ref", c.Ref, "behind", n)
		}
	}
}

// HandleInstallation keeps installations and their repositories in step
// with GitHub and loads stackorder.yaml for repositories it has not seen.
func (s *Service) HandleInstallation(ctx context.Context, ev *gh.InstallationEvent) error {
	inst := ev.Installation
	if inst == nil || inst.ID == 0 {
		return nil
	}
	observed := receivedAt(ctx)
	switch ev.Action {
	case "deleted":
		if err := s.st.DeleteInstallation(ctx, inst.ID); err != nil {
			return storeErr(err, "delete installation %d", inst.ID)
		}
		s.refreshDriftGauge(ctx)
		return nil
	case "suspend":
		if _, err := s.st.UpsertInstallation(ctx, store.Installation{ID: inst.ID, Account: inst.Account.Login, AccountType: inst.Account.Type}); err != nil {
			return storeErr(err, "record installation %d", inst.ID)
		}
		if _, err := s.setSuspended(ctx, inst.ID, true, observed); err != nil {
			return err
		}
		return nil
	case "created", "unsuspend", "new_permissions_accepted":
	default:
		return nil
	}
	if _, err := s.st.UpsertInstallation(ctx, store.Installation{ID: inst.ID, Account: inst.Account.Login, AccountType: inst.Account.Type}); err != nil {
		return storeErr(err, "record installation %d", inst.ID)
	}
	applied, err := s.setSuspended(ctx, inst.ID, false, observed)
	if err != nil {
		return err
	}
	if !applied {
		cur, err := s.st.GetInstallation(ctx, inst.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return storeErr(err, "get installation %d", inst.ID)
		}
		if cur.SuspendedAt != nil {
			return nil
		}
	}
	return s.addRepos(ctx, inst.ID, ev.Repositories)
}

func (s *Service) setSuspended(ctx context.Context, id int64, suspended bool, observedAt time.Time) (bool, error) {
	applied, err := s.st.SuspendInstallation(ctx, id, suspended, observedAt)
	if err != nil {
		return false, storeErr(err, "suspend installation %d", id)
	}
	if !applied {
		s.log.InfoContext(ctx, "a later installation delivery already applied; ignoring this one",
			"installation", id, "suspended", suspended)
	}
	return applied, nil
}

// HandleInstallationRepositories records repositories added to an
// installation, loading their configuration, and forgets removed ones.
func (s *Service) HandleInstallationRepositories(ctx context.Context, ev *gh.InstallationRepositoriesEvent) error {
	inst := ev.Installation
	if inst == nil || inst.ID == 0 {
		return nil
	}
	if err := s.forgetRepos(ctx, inst.ID, ev.RepositoriesRemoved); err != nil {
		return err
	}
	if len(ev.RepositoriesAdded) == 0 {
		return nil
	}
	if _, err := s.st.GetInstallation(ctx, inst.ID); errors.Is(err, store.ErrNotFound) {
		if _, err := s.st.UpsertInstallation(ctx, store.Installation{ID: inst.ID, Account: inst.Account.Login, AccountType: inst.Account.Type}); err != nil {
			return storeErr(err, "record installation %d", inst.ID)
		}
	} else if err != nil {
		return storeErr(err, "installation %d", inst.ID)
	}
	return s.addRepos(ctx, inst.ID, ev.RepositoriesAdded)
}

// forgetRepos deletes the repositories an installation lost, unless one is
// stored under another installation, which a transfer recorded first, and
// reads the drifted gauge again once if it deleted any, even when a later
// deletion fails.
func (s *Service) forgetRepos(ctx context.Context, installationID int64, repos []gh.Repository) error {
	var err error
	forgot := false
	for _, r := range repos {
		var deleted bool
		if deleted, err = s.st.DeleteRepo(ctx, installationID, r.ID); err != nil {
			err = storeErr(err, "delete repository %s", r.FullName)
			break
		}
		if !deleted {
			s.log.InfoContext(ctx, "kept a removed repository that is not stored under the installation it was removed from",
				"repo", r.FullName, "repo_id", r.ID, "installation", installationID)
			continue
		}
		forgot = true
	}
	if forgot {
		s.refreshDriftGauge(ctx)
	}
	return err
}

// HandleRepository forgets a deleted repository as a removal does, records
// the new name and installation of a renamed or transferred one, and
// records whether a stored repository is archived when it is archived or
// unarchived. The flag is read back from GitHub rather than taken from the
// payload, under a per-repository lock, so deliveries that arrive out of
// order or are handled concurrently still leave the current state; a
// repository GitHub no longer has is left to the deleted event and
// the daily sync, and one of a suspended installation to the unsuspension,
// which records its repositories again.
func (s *Service) HandleRepository(ctx context.Context, ev *gh.RepositoryEvent) error {
	if ev.Repository == nil || ev.Repository.ID == 0 {
		return nil
	}
	switch ev.Action {
	case "deleted":
		return s.forgetRepos(ctx, ev.InstallationID(), []gh.Repository{*ev.Repository})
	case "renamed", "transferred":
		repo, err := s.st.GetRepo(ctx, ev.Repository.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return storeErr(err, "repository %s", ev.Repository.FullName)
		}
		_, err = s.followRename(ctx, repo, ev.Repository.FullName, ev.InstallationID())
		return err
	case "archived", "unarchived":
	default:
		return nil
	}
	return s.refreshArchival(ctx, ev.Repository.ID, ev.Repository.FullName)
}

// refreshArchival reads whether GitHub has a stored repository archived and
// records it, under the per-repository lock every archival write takes.
func (s *Service) refreshArchival(ctx context.Context, id int64, fullName string) error {
	var repo store.Repo
	var archived, recorded bool
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		if err := tx.LockKey(ctx, fmt.Sprintf("repo-archival:%d", id)); err != nil {
			return err
		}
		var err error
		repo, err = tx.GetRepo(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return storeErr(err, "repository %s", fullName)
		}
		if repo.Suspended {
			return nil
		}
		c, err := s.client(ctx, repo)
		if err != nil {
			return err
		}
		meta, err := c.GetRepository(ctx, fullName)
		if errors.Is(err, gh.ErrNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("runs: repository %s: %w", fullName, err)
		}
		if meta.ID != repo.ID || meta.Archived == repo.Archived {
			return nil
		}
		if err := tx.SetRepoArchived(ctx, repo.ID, meta.Archived); err != nil && !errors.Is(err, store.ErrNotFound) {
			return storeErr(err, "record archival of %s", repo.FullName)
		}
		archived, recorded = meta.Archived, true
		return nil
	})
	if err != nil || !recorded {
		return err
	}
	s.log.InfoContext(ctx, "repository archival recorded", "repo", repo.FullName, "archived", archived)
	s.refreshDriftGauge(ctx)
	return nil
}

func (s *Service) addRepos(ctx context.Context, installationID int64, repos []gh.Repository) error {
	return s.recordRepos(ctx, installationID, repos, func(r store.Repo) bool { return r.Config == nil })
}

func (s *Service) recordRepos(ctx context.Context, installationID int64, repos []gh.Repository, reloadKnown func(store.Repo) bool) error {
	if len(repos) == 0 {
		return nil
	}
	c, err := s.gh.Client(ctx, installationID)
	if err != nil {
		return fmt.Errorf("runs: github client for installation %d: %w", installationID, err)
	}
	for _, r := range repos {
		_, getErr := s.st.GetRepo(ctx, r.ID)
		known := getErr == nil
		if getErr != nil && !errors.Is(getErr, store.ErrNotFound) {
			return storeErr(getErr, "repository %s", r.FullName)
		}
		meta := r
		if meta.DefaultBranch == "" {
			full, err := c.GetRepository(ctx, r.FullName)
			if err != nil {
				return fmt.Errorf("runs: repository %s: %w", r.FullName, err)
			}
			meta = *full
		}
		params := store.RepoParams{
			ID: meta.ID, InstallationID: installationID, FullName: meta.FullName, DefaultBranch: meta.DefaultBranch, Private: meta.Private,
		}
		if !known {
			params.Archived = &meta.Archived
		}
		repo, err := s.st.UpsertRepo(ctx, params)
		if err != nil {
			return storeErr(err, "record repository %s", meta.FullName)
		}
		if !known || meta.Archived != repo.Archived {
			if err := s.refreshArchival(ctx, repo.ID, repo.FullName); err != nil {
				return err
			}
		}
		if known && !reloadKnown(repo) {
			continue
		}
		sha, err := c.GetRef(ctx, repo.FullName, "heads/"+repo.DefaultBranch)
		if err != nil && !errors.Is(err, gh.ErrNotFound) {
			return fmt.Errorf("runs: head of %s: %w", repo.FullName, err)
		}
		if err := s.loadConfig(ctx, c, repo, sha, schedulerActor); err != nil {
			return err
		}
	}
	return nil
}

// HandleDeploymentProtectionRule answers GitHub for the App's custom
// deployment protection rule: a job of an apply the server dispatched may
// start in its environment when no freeze covers its repository and its
// requester still passes apply gate layers 1 and 2 for the stacks it
// deploys there.
func (s *Service) HandleDeploymentProtectionRule(ctx context.Context, ev *gh.DeploymentProtectionRuleEvent) error {
	repo, ok, err := s.eventRepo(ctx, &ev.EventCommon)
	if err != nil || !ok {
		return err
	}
	runID, err := ev.RunID()
	if err != nil {
		s.log.WarnContext(ctx, "deployment protection rule without a run id", "error", err)
		return nil
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return err
	}
	answer := func(ctx context.Context, state, comment string) error {
		err := c.ReviewDeploymentProtectionRule(ctx, repo.FullName, runID, ev.Environment, state, comment)
		var apiErr *gh.APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusUnprocessableEntity {
			s.log.InfoContext(ctx, "deployment protection rule already answered", "run", runID, "error", err)
			return nil
		}
		if err != nil {
			return fmt.Errorf("runs: answer deployment protection rule of run %d: %w", runID, err)
		}
		s.audit(ctx, "", "deployment_"+state, fmt.Sprintf("workflow_run:%s:%d", repo.FullName, runID), map[string]any{
			"environment": ev.Environment, "comment": comment,
		})
		return nil
	}
	decide := func(state, comment string) error { return answer(ctx, state, comment) }
	d, found, err := s.dispatchForProtection(ctx, c, repo, runID, ev.Environment)
	if err != nil {
		return err
	}
	if !found {
		return decide(gh.DeploymentRejected, "Stackorder did not dispatch workflow run "+fmt.Sprint(runID)+", so it cannot vouch for this deployment.")
	}
	run, err := s.st.GetRun(ctx, d.RunID)
	if err != nil {
		return storeErr(err, "run %s", d.RunID)
	}
	if !strings.EqualFold(d.Environment, ev.Environment) {
		return decide(gh.DeploymentRejected, fmt.Sprintf("Stackorder dispatched this workflow run for environment %s, not %s.", d.Environment, ev.Environment))
	}
	switch {
	case d.CompletedAt != nil:
		return decide(gh.DeploymentRejected, fmt.Sprintf("Workflow run %d already completed its Stackorder dispatch, so a re-run of it is not vouched for; start a new apply instead.", runID))
	case run.Status.Terminal():
		return decide(gh.DeploymentRejected, fmt.Sprintf("Stackorder run %s is already %s, so it deploys nothing more; start a new apply instead.", run.ID, run.Status))
	}
	if run.Mode != v1.ModeApply {
		return decide(gh.DeploymentApproved, "Stackorder "+string(run.Mode)+" dispatch of run "+run.ID.String()+": read-only, nothing is applied.")
	}
	var frozen *store.Freeze
	notFrozen := func(ctx context.Context) error {
		f, err := s.activeFreeze(ctx, s.st, repo.ID)
		if err == nil && f != nil {
			frozen = f
			return errFrozen
		}
		return err
	}
	refuseFrozen := func(err error) error {
		if errors.Is(err, errFrozen) {
			return decide(gh.DeploymentRejected, fmt.Sprintf("Stackorder run %s was not approved: %s. Start a new apply once the freeze is lifted.", run.ID, frozenMessage(*frozen)))
		}
		return err
	}
	if err := notFrozen(ctx); err != nil {
		return refuseFrozen(err)
	}
	rows, err := s.st.GetRunStacks(ctx, run.ID)
	if err != nil {
		return storeErr(err, "stacks of run %s", run.ID)
	}
	if run, err = s.runAfterRows(ctx, run); err != nil {
		return err
	}
	var stacks []store.RunStack
	for _, rs := range rows {
		if carriedBy(run, rs, d) {
			stacks = append(stacks, rs)
		}
	}
	layers := layerAuthorization
	if run.Trigger == v1.TriggerComment {
		layers |= layerApprovals
	}
	res, err := s.gate(ctx, gateInput{repo: repo, client: c, pr: run.PRNumber, requester: run.RequestedBy,
		layers: layers, reviewSHA: run.SHA, stacks: stacks, breakGlass: run.BreakGlass != nil, recorded: true})
	if err != nil {
		return err
	}
	if len(res.failures) > 0 {
		opts, err := s.reportOptions(ctx, s.st, repo, run.PRNumber)
		if err != nil {
			return err
		}
		cmd := command.Command{Verb: command.Apply}
		if run.BreakGlass != nil {
			cmd.Verb = command.BreakGlass
		}
		return decide(gh.DeploymentRejected, report.RefusalComment(cmd.String(), res.failures, opts))
	}
	if err := notFrozen(ctx); err != nil {
		return refuseFrozen(err)
	}
	return refuseFrozen(answer(gh.WithRetryCheck(ctx, notFrozen), gh.DeploymentApproved, protectionApproval(run, ev.Environment, stacks, layers)))
}

func (s *Service) dispatchForProtection(ctx context.Context, c *gh.Client, repo store.Repo, runID int64, environment string) (store.Dispatch, bool, error) {
	d, err := s.st.FindDispatchByWorkflowRun(ctx, runID)
	if err == nil {
		return d, d.RepoID == repo.ID, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return store.Dispatch{}, false, storeErr(err, "dispatch of workflow run %d", runID)
	}
	wr, err := c.GetWorkflowRun(ctx, repo.FullName, runID)
	if errors.Is(err, gh.ErrNotFound) {
		return store.Dispatch{}, false, nil
	}
	if err != nil {
		return store.Dispatch{}, false, fmt.Errorf("runs: workflow run %d: %w", runID, err)
	}
	if wr.Path != s.workflowPath() {
		return store.Dispatch{}, false, nil
	}
	return s.dispatchForWorkflowRun(ctx, repo, *wr, environment)
}

func protectionApproval(run store.Run, env string, stacks []store.RunStack, layers gateLayers) string {
	keys := make([]string, len(stacks))
	for i, rs := range stacks {
		keys[i] = rs.Key
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Stackorder approved the %s deployment of %s for run %s, requested by %s. Checked:", env, strings.Join(keys, ", "), run.ID, run.RequestedBy)
	if run.BreakGlass != nil {
		b.WriteString(" layer 1, the requester has write access and is an active member of an apply.break_glass team")
	} else {
		b.WriteString(" layer 1, the requester may apply every stack (apply.allowed_teams or write access)")
	}
	switch {
	case run.BreakGlass != nil && layers&layerApprovals != 0:
		fmt.Fprintf(&b, "; layer 2, draft state and mergeability on %s. "+
			"This is a break-glass apply, so approvals, four eyes and code owner review were not checked", shortSHA(run.SHA))
	case layers&layerApprovals != 0:
		fmt.Fprintf(&b, "; layer 2, draft state, approvals, mergeability, four eyes and code owner review on %s", shortSHA(run.SHA))
	}
	b.WriteString(".")
	return b.String()
}
