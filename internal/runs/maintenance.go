package runs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/config"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

// Reconcile catches up with workflow runs whose webhooks were lost. It
// resends dispatches whose workflow_dispatch call never succeeded and
// that no workflow run was bound to, except the locked or already skipped
// stacks of a drift dispatch and the dispatches of an apply a close
// stopped, which it abandons once no workflow run with their display title
// may be theirs and none that completed is left unattributed; it reads
// the pull request of a comment-triggered apply before it resends, and
// stops the apply when it was closed without merging. When the repository has since been archived
// it looks for such a dispatch's workflow run by title instead, as GitHub
// may have accepted the call, and marks its stacks unknown when none is
// found within UnboundDispatchTimeout and the repository is still archived. It binds dispatches older than a minute to
// their workflow run by display title and job names as HandleWorkflowRun
// does, marks the stacks of dispatches unbound for longer than
// UnboundDispatchTimeout unknown unless a workflow run with their title
// is still running undecided, and closes dispatches
// whose workflow run completed without every stack reporting. An apply run
// without any dispatch two minutes after it was created, still pending or
// applying with stacks of its current wave planned, which a failure
// between its creation and its first dispatch leaves behind, has that
// wave dispatched while its plans are still current, unless its pull
// request was closed without merging, which stops it, and is otherwise
// failed with a comment on its pull request and its locks released. An
// applying run with a dispatch whose due wave nothing dispatched, as when
// every try of its dispatch job failed, has that wave dispatched. An
// apply run a close stopped is advanced, so it ends even when settling it
// after its last dispatch was abandoned failed. A finished run whose
// render to GitHub has been due for over a minute, as after a failed
// render or a restart between its last transition and its render, is
// rendered again in full, a batch of the oldest per pass; one
// whose render fails, even for want of time, is moved behind the others.
// Last, a pull request plan run still pending or planning two minutes
// after it was created, whose workflow run GitHub reports completed or no
// longer has, is closed as closeUnreportedPlan describes, and a plan the
// server started for a pull request still pending or planning two minutes
// after it was created with no dispatch left open, which a failure between
// its creation and its dispatch, or between completing a dispatch and
// settling its stacks, leaves behind, has its unfinished stacks marked
// unknown and is finished, under the lock that dispatching the run takes;
// a pass reads 500 open plan runs of each status,
// newest first, from where the last pass stopped. Each pass first lifts, as
// the scheduler, every freeze whose expiry has passed, restarting the
// timeout of the unsent dispatches it held back and dispatching the apply
// waves it held back; a pass whose sweep fails times out no unsent
// dispatch, as the timeouts of those an expired freeze held were not
// restarted.
func (s *Service) Reconcile(ctx context.Context) error {
	now := s.now()
	freezeErr := s.reconcileFreezes(ctx, now)
	open, err := s.st.OpenDispatches(ctx)
	if err != nil {
		return errors.Join(freezeErr, storeErr(err, "open dispatches"))
	}
	byRepo := map[int64][]store.Dispatch{}
	var repoIDs []int64
	for _, d := range open {
		if _, ok := byRepo[d.RepoID]; !ok {
			repoIDs = append(repoIDs, d.RepoID)
		}
		byRepo[d.RepoID] = append(byRepo[d.RepoID], d)
	}
	errs := []error{freezeErr}
	for _, id := range repoIDs {
		if err := s.reconcileRepo(ctx, id, byRepo[id], now, freezeErr == nil); err != nil {
			errs = append(errs, err)
		}
	}
	errs = append(errs, s.recoverStalledApplies(ctx, now), s.settleCancelledRuns(ctx, now), s.recoverRenders(ctx, now), s.closeUnreportedPlans(ctx, now), s.refreshRemovedGauge(ctx))
	return errors.Join(errs...)
}

func (s *Service) recoverRenders(ctx context.Context, now time.Time) error {
	return errors.Join(s.retryRenders(ctx, now), s.countPendingRenders(ctx))
}

func (s *Service) retryRenders(ctx context.Context, now time.Time) error {
	due, err := s.st.RunsWithRenderDue(ctx, now.Add(-renderRetryAge), renderRetryBatch)
	if err != nil {
		return storeErr(err, "runs with a render due")
	}
	for _, run := range due {
		if err := s.render(ctx, run.ID, renderOpts{allStacks: true}); err != nil {
			s.log.WarnContext(ctx, "render finished run again", "run_id", run.ID, "status", run.Status, "error", err)
			s.requeueRender(ctx, run.ID)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		s.log.InfoContext(ctx, "rendered finished run again", "run_id", run.ID, "status", run.Status)
	}
	return nil
}

func (s *Service) countPendingRenders(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), renderSettleTimeout)
	defer cancel()
	n, err := s.st.CountRunsWithRenderDue(ctx)
	if err != nil {
		return storeErr(err, "count runs with a render due")
	}
	s.m.SetPendingRenders(int(n))
	return nil
}

func (s *Service) requeueRender(ctx context.Context, id uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), renderSettleTimeout)
	defer cancel()
	if err := s.st.MarkRunRenderDue(ctx, id); err != nil {
		s.log.WarnContext(ctx, "requeue render of finished run", "run_id", id, "error", err)
	}
}

func (s *Service) recoverStalledApplies(ctx context.Context, now time.Time) error {
	var errs []error
	for _, status := range []v1.RunStatus{v1.RunPending, v1.RunApplying} {
		f := store.RunFilter{Status: status, Mode: v1.ModeApply, Limit: 500}
		for {
			runs, next, err := s.st.ListRuns(ctx, f)
			if err != nil {
				errs = append(errs, storeErr(err, "%s apply runs", status))
				break
			}
			for _, run := range runs {
				errs = append(errs, s.recoverStalledApply(ctx, run, now))
			}
			if next == "" {
				break
			}
			f.Cursor = next
		}
	}
	return errors.Join(errs...)
}

func (s *Service) recoverStalledApply(ctx context.Context, run store.Run, now time.Time) error {
	if stoppedByClose(run) {
		return s.advance(ctx, run.ID)
	}
	if run.Trigger == v1.TriggerManual || now.Sub(run.CreatedAt) < stalledApplyAge {
		return nil
	}
	stalled, err := s.neverDispatched(ctx, run)
	switch {
	case err != nil:
		return err
	case stalled:
		return s.recoverApply(ctx, run)
	case run.Status == v1.RunApplying:
		return s.dispatchReadyWave(ctx, run)
	}
	return nil
}

func (s *Service) dispatchReadyWave(ctx context.Context, run store.Run) error {
	rows, err := s.st.GetRunStacks(ctx, run.ID)
	if err != nil {
		return storeErr(err, "stacks of run %s", run.ID)
	}
	waiting := func(w int) bool {
		return slices.ContainsFunc(rows, func(rs store.RunStack) bool { return rs.Wave == w && undispatched(rs) })
	}
	repo, err := s.st.GetRepo(ctx, run.RepoID)
	if err != nil {
		return storeErr(err, "repository of run %s", run.ID)
	}
	if repo.Suspended {
		return nil
	}
	handCancelled, err := s.cancelledInGitHub(ctx, run, rows)
	if err != nil {
		return err
	}
	if handCancelled {
		return s.cancelledByHand(ctx, repo, run)
	}
	if f, err := s.activeFreeze(ctx, s.st, repo.ID); err != nil || f != nil {
		return err
	}
	wave := run.CurrentWave
	if !waiting(wave) {
		wave++
		if !waveDone(rows, run.CurrentWave) || applyBroken(rows) || !waiting(wave) {
			return nil
		}
	}
	return s.dispatchWave(ctx, run.ID, wave)
}

func (s *Service) neverDispatched(ctx context.Context, run store.Run) (bool, error) {
	dispatches, err := s.st.ListDispatches(ctx, run.ID)
	if err != nil {
		return false, storeErr(err, "dispatches of run %s", run.ID)
	}
	if len(dispatches) > 0 {
		return false, nil
	}
	if run.Status == v1.RunPending {
		return true, nil
	}
	rows, err := s.st.GetRunStacks(ctx, run.ID)
	if err != nil {
		return false, storeErr(err, "stacks of run %s", run.ID)
	}
	return slices.ContainsFunc(rows, func(rs store.RunStack) bool {
		return rs.Wave == run.CurrentWave && rs.Status == v1.StackPlanned
	}), nil
}

func (s *Service) recoverApply(ctx context.Context, run store.Run) error {
	repo, err := s.st.GetRepo(ctx, run.RepoID)
	if err != nil {
		return storeErr(err, "repository of run %s", run.ID)
	}
	if repo.Suspended {
		return nil
	}
	if stopped, err := s.stopIfClosed(ctx, repo, run, ""); err != nil || stopped {
		return err
	}
	reason, err := s.staleApply(ctx, repo, run)
	if err != nil {
		return err
	}
	if reason == "" {
		s.log.InfoContext(ctx, "dispatching an apply left without a dispatch", "run_id", run.ID, "wave", run.CurrentWave)
		return s.dispatchWave(ctx, run.ID, run.CurrentWave)
	}
	return s.abandonApply(ctx, repo, run, reason)
}

func (s *Service) staleApply(ctx context.Context, repo store.Repo, run store.Run) (string, error) {
	if run.PRNumber <= 0 {
		return "", nil
	}
	applies, _, err := s.st.ListRuns(ctx, store.RunFilter{RepoID: repo.ID, PRNumber: run.PRNumber, Mode: v1.ModeApply, Limit: 20})
	if err != nil {
		return "", storeErr(err, "apply runs of #%d", run.PRNumber)
	}
	for _, r := range applies {
		if r.ID != run.ID && r.CreatedAt.After(run.CreatedAt) {
			return fmt.Sprintf("apply run %s of this pull request started after it", r.ID), nil
		}
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return "", err
	}
	pull, err := c.GetPull(ctx, repo.FullName, run.PRNumber)
	if err != nil {
		return "", fmt.Errorf("runs: pull request %s#%d: %w", repo.FullName, run.PRNumber, err)
	}
	if run.Trigger == v1.TriggerComment {
		switch {
		case pull.Merged || pull.MergedAt != nil || pull.State != gh.IssueOpen:
			return "the pull request is no longer open", nil
		case pull.HeadSHA != run.SHA:
			return fmt.Sprintf("the pull request moved on to %s, so the plans of %s are no longer current", shortSHA(pull.HeadSHA), shortSHA(run.SHA)), nil
		}
	}
	view, err := planViewAt(ctx, s.st, repo.ID, run.PRNumber, pull.HeadSHA)
	if err != nil {
		return "", err
	}
	rows, err := s.st.GetRunStacks(ctx, run.ID)
	if err != nil {
		return "", storeErr(err, "stacks of run %s", run.ID)
	}
	var changed []string
	for _, rs := range rows {
		if rs.Status != v1.StackPlanned {
			continue
		}
		plan, ok := view.stored[rs.Key]
		if !ok || plan.Status != v1.StackPlanned || plan.PlanArtifact != rs.PlanArtifact || plan.PlanRunID != rs.PlanRunID {
			changed = append(changed, "`"+rs.Key+"`")
		}
	}
	if len(changed) > 0 {
		return "the plans of " + strings.Join(changed, ", ") + " changed since the apply was requested", nil
	}
	return "", nil
}

func (s *Service) abandonApply(ctx context.Context, repo store.Repo, run store.Run, reason string) error {
	moved, err := s.transition(ctx, run, v1.RunFailed, run.Status)
	if err != nil || !moved {
		return err
	}
	s.log.WarnContext(ctx, "abandoning an apply left without a dispatch", "run_id", run.ID, "reason", reason)
	if err := s.st.AddRunWarning(ctx, run.ID, "the apply was never dispatched and was abandoned: "+reason); err != nil {
		return storeErr(err, "record warning on run %s", run.ID)
	}
	deployed, err := s.earlierApplyDeployed(ctx, run)
	if err != nil {
		return err
	}
	var released []store.Lock
	if !deployed {
		released, err = s.st.ReleaseLocksForRun(ctx, run.ID)
		if err != nil {
			return storeErr(err, "release locks of run %s", run.ID)
		}
	}
	for _, l := range released {
		s.audit(ctx, "", "unlock", v1.QualifiedStackKey(repo.FullName, l.StackKey), map[string]any{
			"repo": repo.FullName, "stack": l.StackKey, "stack_id": l.StackID.String(), "pr": l.PRNumber,
			"run_id": run.ID.String(), "reason": "apply abandoned: " + reason,
		})
	}
	if len(released) > 0 {
		s.refreshLocksGauge(ctx)
	}
	if run.PRNumber > 0 {
		s.comment(ctx, repo, run.PRNumber, abandonedApplyComment(run, reason, len(released), deployed))
	}
	s.renderQuiet(ctx, run.ID, renderOpts{allStacks: true})
	return nil
}

func (s *Service) earlierApplyDeployed(ctx context.Context, run store.Run) (bool, error) {
	if run.PRNumber <= 0 {
		return false, nil
	}
	applies, _, err := s.st.ListRuns(ctx, store.RunFilter{RepoID: run.RepoID, PRNumber: run.PRNumber, Mode: v1.ModeApply, Limit: 20})
	if err != nil {
		return false, storeErr(err, "apply runs of #%d", run.PRNumber)
	}
	for _, r := range applies {
		if r.ID == run.ID || !r.CreatedAt.Before(run.CreatedAt) {
			continue
		}
		rows, err := s.st.GetRunStacks(ctx, r.ID)
		if err != nil {
			return false, storeErr(err, "stacks of run %s", r.ID)
		}
		if slices.ContainsFunc(rows, func(rs store.RunStack) bool { return deployedStatus(rs.Status) }) {
			return true, nil
		}
	}
	return false, nil
}

func abandonedApplyComment(run store.Run, reason string, released int, deployed bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**The apply of `%s` did not start.** Stackorder recorded apply run %s but never dispatched it, and %s, so it was abandoned.",
		shortSHA(run.SHA), run.ID, reason)
	switch {
	case deployed:
		b.WriteString(" The orchestration locks stay held, because an earlier apply of this pull request changed what is deployed.")
	case released > 0:
		fmt.Fprintf(&b, " Its %d orchestration lock(s) were released.", released)
	}
	if run.Trigger == v1.TriggerComment {
		b.WriteString(" Comment `stackorder apply` again to apply the current plans.")
	}
	b.WriteString("\n")
	return b.String()
}

func (s *Service) reconcileRepo(ctx context.Context, repoID int64, dispatches []store.Dispatch, now time.Time, freezesSwept bool) error {
	repo, err := s.st.GetRepo(ctx, repoID)
	if err != nil {
		return storeErr(err, "repository %d", repoID)
	}
	if repo.Suspended {
		return nil
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return err
	}
	var errs []error
	var unbound []store.Dispatch
	for _, d := range dispatches {
		age := now.Sub(d.TimeoutFrom())
		switch {
		case d.SentAt == nil && d.WorkflowRunID == nil:
			if age < unboundGrace {
				continue
			}
			cancelled, err := s.dispatchCancelled(ctx, d)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if cancelled {
				unbound = append(unbound, d)
				continue
			}
			stopped, err := s.dispatchStopped(ctx, d)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if stopped || repo.Archived {
				unbound = append(unbound, d)
				continue
			}
			if held, err := s.holdFrozenDispatch(ctx, d, now); err != nil || held {
				errs = append(errs, err)
				continue
			}
			if age >= s.cfg.UnboundDispatchTimeout {
				if !freezesSwept {
					continue
				}
				cur, overdue, err := s.stillOverdue(ctx, d, now)
				if err != nil || cur == nil {
					errs = append(errs, err)
					continue
				}
				if d = *cur; overdue {
					errs = append(errs, s.timeOut(ctx, d))
					continue
				}
			}
			errs = append(errs, s.resend(ctx, d))
		case d.WorkflowRunID == nil:
			if age >= unboundGrace {
				unbound = append(unbound, d)
			}
		default:
			errs = append(errs, s.reconcileBound(ctx, c, repo, d))
		}
	}
	if len(unbound) > 0 {
		errs = append(errs, s.bindByTitle(ctx, c, repo, unbound, now))
	}
	return errors.Join(errs...)
}

func (s *Service) reconcileBound(ctx context.Context, c *gh.Client, repo store.Repo, d store.Dispatch) error {
	wr, err := c.GetWorkflowRun(ctx, repo.FullName, *d.WorkflowRunID)
	if errors.Is(err, gh.ErrNotFound) {
		return s.completeDispatch(ctx, d, "not_found", 0)
	}
	if err != nil {
		return fmt.Errorf("runs: workflow run %d: %w", *d.WorkflowRunID, err)
	}
	if wr.Status != gh.RunStatusCompleted {
		return s.cancelLateWorkflowRun(ctx, repo, d, *wr)
	}
	return s.completeDispatch(ctx, d, firstNonEmpty(wr.Conclusion, "unknown"), wr.RunAttempt)
}

func (s *Service) bindByTitle(ctx context.Context, c *gh.Client, repo store.Repo, unbound []store.Dispatch, now time.Time) error {
	oldest := unbound[0].DispatchedAt
	titles := map[string]bool{}
	for _, d := range unbound {
		if d.DispatchedAt.Before(oldest) {
			oldest = d.DispatchedAt
		}
		titles[formatDisplayTitle(d.Mode, d.RunID.String(), d.Wave)] = true
	}
	runs, err := c.ListWorkflowRuns(ctx, repo.FullName, gh.ListWorkflowRunsParams{
		Workflow: s.cfg.WorkflowFile, Event: "workflow_dispatch", CreatedAfter: oldest.Add(-unboundGrace),
	})
	if err != nil && !errors.Is(err, gh.ErrNotFound) {
		return errors.Join(fmt.Errorf("runs: workflow runs of %s: %w", repo.FullName, err), s.timeOutStoppedUnsent(ctx, unbound, now))
	}
	listed := err == nil
	slices.SortStableFunc(runs, func(a, b gh.WorkflowRun) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	var errs []error
	waiting := map[uuid.UUID]bool{}
	for _, d := range unbound {
		waiting[d.ID] = true
	}
	bound := map[uuid.UUID]bool{}
	undecided, unattributed := map[string]int{}, map[string]int{}
	for _, wr := range runs {
		if !titles[wr.DisplayTitle] {
			continue
		}
		prior, err := s.st.FindDispatchByWorkflowRun(ctx, wr.ID)
		switch {
		case err == nil:
			if waiting[prior.ID] {
				bound[prior.ID] = true
			}
			continue
		case !errors.Is(err, store.ErrNotFound):
			errs = append(errs, storeErr(err, "dispatch of workflow run %d", wr.ID))
			undecided[wr.DisplayTitle]++
			continue
		}
		d, found, err := s.dispatchForWorkflowRun(ctx, repo, wr, "")
		if err != nil {
			errs = append(errs, err)
			undecided[wr.DisplayTitle]++
			continue
		}
		if !found {
			if wr.Status != gh.RunStatusCompleted {
				undecided[wr.DisplayTitle]++
			} else {
				unattributed[wr.DisplayTitle]++
			}
			continue
		}
		bound[d.ID] = true
		if wr.Status == gh.RunStatusCompleted {
			errs = append(errs, s.completeDispatch(ctx, d, firstNonEmpty(wr.Conclusion, "unknown"), wr.RunAttempt))
		} else {
			errs = append(errs, s.cancelLateWorkflowRun(ctx, repo, d, wr))
		}
	}
	for _, d := range unbound {
		title := formatDisplayTitle(d.Mode, d.RunID.String(), d.Wave)
		if bound[d.ID] || undecided[title] > 0 {
			continue
		}
		if listed && d.SentAt == nil && unattributed[title] == 0 {
			if abandoned, err := s.abandonStopped(ctx, repo, d); err != nil || abandoned {
				errs = append(errs, err)
				continue
			}
			if now.Sub(d.TimeoutFrom()) >= s.cfg.UnboundDispatchTimeout {
				if handled, err := s.abandonCancelled(ctx, d); err != nil || handled {
					errs = append(errs, err)
					continue
				}
			}
		}
		if now.Sub(d.TimeoutFrom()) < s.cfg.UnboundDispatchTimeout {
			continue
		}
		if repo.Archived && d.SentAt == nil {
			errs = append(errs, s.dropArchivedDispatch(ctx, repo, d))
			continue
		}
		errs = append(errs, s.timeOut(ctx, d))
	}
	return errors.Join(errs...)
}

func (s *Service) timeOutStoppedUnsent(ctx context.Context, unbound []store.Dispatch, now time.Time) error {
	var errs []error
	for _, d := range unbound {
		if d.SentAt != nil || now.Sub(d.TimeoutFrom()) < s.cfg.UnboundDispatchTimeout {
			continue
		}
		cancelled, err := s.dispatchCancelled(ctx, d)
		if err != nil || cancelled {
			if err == nil {
				_, err = s.abandonCancelled(ctx, d)
			}
			errs = append(errs, err)
			continue
		}
		stopped, err := s.dispatchStopped(ctx, d)
		if err != nil || !stopped {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, s.timeOut(ctx, d))
	}
	return errors.Join(errs...)
}

// stillOverdue reads an unsent dispatch again before it is timed out, as a
// freeze lifted since the pass listed it restarted its timeout. It returns
// nil when the dispatch is no longer unsent.
func (s *Service) stillOverdue(ctx context.Context, d store.Dispatch, now time.Time) (*store.Dispatch, bool, error) {
	cur, err := s.st.GetDispatch(ctx, d.ID)
	if err != nil {
		return nil, false, storeErr(err, "dispatch %s", d.ID)
	}
	if cur.SentAt != nil || cur.WorkflowRunID != nil || cur.CompletedAt != nil {
		return nil, false, nil
	}
	return &cur, now.Sub(cur.TimeoutFrom()) >= s.cfg.UnboundDispatchTimeout, nil
}

func (s *Service) timeOut(ctx context.Context, d store.Dispatch) error {
	return s.markVanished(ctx, d, "timed_out", nil, "workflow run not found; check that .github/workflows/"+s.cfg.WorkflowFile+" exists on the default branch")
}

// SyncInstallations reconciles the stored installations and repositories
// with the App's installations on GitHub. Every installation is recorded
// with its suspension state, and the repositories of the active ones are
// recorded as HandleInstallation records them. stackorder.yaml is loaded
// only for repositories it has not seen, or whose default branch had no
// commit to read it at, so a sync makes no configuration reads for known
// repositories, with the file or without it; push events keep those
// current. It learns installations made while the server ran in setup mode
// and repairs installation webhooks lost during downtime, deletion ones
// included: when GitHub listed every installation and the repositories of
// every active one, a stored installation the listing omits is forgotten
// only after GET /app/installations/{id} confirms it with a 404, and a
// stored repository a listed installation's listing omits is forgotten
// when that listing is not degraded. Omission is measured against the
// installations and repositories stored before the sync, so repositories
// the same sync newly discovers do not dilute it. A listing that omits a
// majority of the stored installations is treated as degraded and keeps
// every one of them, reconciling their repositories from each listed
// installation's own listing; a listing that omits a majority of a listed
// installation's stored repositories keeps that installation's repositories,
// and because a repository has no per-repository confirmation, a listing
// that omits all of them keeps them as well, so a single short or empty 200
// cannot cascade-delete an installation's history. When any listing fails
// nothing is forgotten. An installation that fails does
// not stop the others, and every failure is returned.
func (s *Service) SyncInstallations(ctx context.Context) error {
	observed, err := s.st.Now(ctx)
	if err != nil {
		return fmt.Errorf("runs: database time: %w", err)
	}
	insts, err := s.gh.ListInstallations(ctx)
	if err != nil {
		return fmt.Errorf("runs: list installations: %w", err)
	}
	storedInsts, err := s.st.ListInstallations(ctx)
	if err != nil {
		return storeErr(err, "installations")
	}
	storedRepos, err := s.st.ListRepos(ctx)
	if err != nil {
		return storeErr(err, "repositories")
	}
	var errs []error
	listing := installationListing{installations: map[int64]bool{}, listed: map[int64]bool{}, repos: map[int64]bool{}}
	complete := true
	for _, inst := range insts {
		if inst.ID == 0 {
			continue
		}
		listing.installations[inst.ID] = true
		repos, listed, err := s.syncInstallation(ctx, inst, observed)
		if err != nil {
			errs = append(errs, err)
		}
		if !listed && inst.SuspendedAt == nil {
			complete = false
			continue
		}
		if listed {
			listing.listed[inst.ID] = true
		}
		for _, r := range repos {
			listing.repos[r.ID] = true
		}
	}
	forgotten := 0
	if complete {
		n, err := s.forgetUnlisted(ctx, listing, storedInsts, storedRepos)
		if err != nil {
			errs = append(errs, err)
		}
		forgotten = n
	}
	s.refreshDriftGauge(ctx)
	s.log.InfoContext(ctx, "installations synced", "installations", len(insts), "failed", len(errs),
		"forgotten", forgotten, "complete_listing", complete)
	return errors.Join(errs...)
}

type installationListing struct {
	installations map[int64]bool
	listed        map[int64]bool
	repos         map[int64]bool
}

func (s *Service) syncInstallation(ctx context.Context, inst gh.Installation, observed time.Time) ([]gh.Repository, bool, error) {
	if _, err := s.st.UpsertInstallation(ctx, store.Installation{ID: inst.ID, Account: inst.Account.Login, AccountType: inst.Account.Type}); err != nil {
		return nil, false, storeErr(err, "record installation %d", inst.ID)
	}
	suspended := inst.SuspendedAt != nil
	if _, err := s.st.SuspendInstallation(ctx, inst.ID, suspended, observed); err != nil {
		return nil, false, storeErr(err, "record suspension of installation %d", inst.ID)
	}
	if suspended {
		return nil, false, nil
	}
	repos, err := s.gh.InstallationRepos(ctx, inst.ID)
	if err != nil {
		return nil, false, fmt.Errorf("runs: repositories of installation %d: %w", inst.ID, err)
	}
	return repos, true, s.recordRepos(ctx, inst.ID, repos, func(r store.Repo) bool { return r.Config == nil && r.ConfigSHA == "" })
}

// degradedListing reports whether a listing that omits omitted of total
// stored records looks too incomplete to act on: a majority of a set of at
// least two. A single short or empty 200, in front of the GitHub API or
// from an incident, trips it and forgets nothing. An omitted installation
// gets a GET /app/installations/{id} confirmation before deletion, so the
// single-installation case is left to that confirmation rather than treated
// as degraded here; repositories, which get no such confirmation, use
// degradedRepoListing.
func degradedListing(omitted, total int) bool {
	return total >= 2 && 2*omitted > total
}

// degradedRepoListing reports whether a repository listing that omits
// omitted of an installation's total stored repositories looks too
// incomplete to act on. Repositories get no per-repository confirmation
// before deletion, so besides a majority it also treats a listing that
// drops to zero (omitted == total) as degraded: an empty or short 200 for a
// single-repository installation cannot cascade-delete its only repository
// and its history.
func degradedRepoListing(omitted, total int) bool {
	return total > 0 && (omitted == total || degradedListing(omitted, total))
}

func (s *Service) forgetUnlisted(ctx context.Context, l installationListing, storedInsts []store.Installation, storedRepos []store.Repo) (int, error) {
	var unlisted []store.Installation
	for _, inst := range storedInsts {
		if !l.installations[inst.ID] {
			unlisted = append(unlisted, inst)
		}
	}
	var errs []error
	forgotten := 0
	if degradedListing(len(unlisted), len(storedInsts)) {
		s.log.WarnContext(ctx, "keeping installations GitHub did not list; the listing omitted too many to trust",
			"omitted", len(unlisted), "stored", len(storedInsts))
	} else {
		for _, inst := range unlisted {
			gone, err := s.installationGone(ctx, inst.ID)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !gone {
				s.log.WarnContext(ctx, "keeping an installation GitHub did not list but still confirms",
					"installation", inst.ID, "account", inst.Account)
				continue
			}
			if err := s.st.DeleteInstallation(ctx, inst.ID); err != nil {
				errs = append(errs, storeErr(err, "forget installation %d", inst.ID))
				continue
			}
			forgotten++
			s.log.InfoContext(ctx, "forgot an installation GitHub deleted", "installation", inst.ID, "account", inst.Account)
		}
	}
	n, err := s.forgetUnlistedRepos(ctx, l, storedRepos)
	forgotten += n
	if err != nil {
		errs = append(errs, err)
	}
	return forgotten, errors.Join(errs...)
}

// installationGone confirms a stored installation the listing omitted. It
// reports true only for a 404 from GET /app/installations/{id}; a 200
// keeps the installation, and any other answer is returned so the sync
// retries at the next run.
func (s *Service) installationGone(ctx context.Context, id int64) (bool, error) {
	if _, err := s.gh.Installation(ctx, id); err != nil {
		if errors.Is(err, gh.ErrNotFound) {
			return true, nil
		}
		return false, fmt.Errorf("runs: confirm installation %d: %w", id, err)
	}
	return false, nil
}

func (s *Service) forgetUnlistedRepos(ctx context.Context, l installationListing, storedRepos []store.Repo) (int, error) {
	type tally struct{ total, omitted int }
	perInstallation := map[int64]*tally{}
	for _, r := range storedRepos {
		if !l.listed[r.InstallationID] {
			continue
		}
		t := perInstallation[r.InstallationID]
		if t == nil {
			t = &tally{}
			perInstallation[r.InstallationID] = t
		}
		t.total++
		if !l.repos[r.ID] {
			t.omitted++
		}
	}
	degraded := map[int64]bool{}
	for id, t := range perInstallation {
		if degradedRepoListing(t.omitted, t.total) {
			degraded[id] = true
			s.log.WarnContext(ctx, "keeping repositories an installation did not list; the listing omitted too many to trust",
				"installation", id, "omitted", t.omitted, "stored", t.total)
		}
	}
	forgotten := 0
	for _, r := range storedRepos {
		if !l.listed[r.InstallationID] || l.repos[r.ID] || degraded[r.InstallationID] {
			continue
		}
		deleted, err := s.st.DeleteRepo(ctx, r.InstallationID, r.ID)
		if err != nil {
			return forgotten, storeErr(err, "forget repository %s", r.FullName)
		}
		if !deleted {
			continue
		}
		forgotten++
		s.log.InfoContext(ctx, "forgot a repository its installation no longer lists", "repo", r.FullName, "installation", r.InstallationID)
	}
	return forgotten, nil
}

// RemindStaleLocks posts a reminder on closed pull requests that still
// hold orchestration locks taken more than a day ago, at most once a day
// per lock.
func (s *Service) RemindStaleLocks(ctx context.Context) error {
	locks, err := s.st.ListLocks(ctx, 0)
	if err != nil {
		return storeErr(err, "locks")
	}
	now := s.now()
	type prKey struct {
		repo int64
		pr   int
	}
	due := map[prKey][]store.Lock{}
	var order []prKey
	for _, l := range locks {
		if l.PRNumber == 0 || now.Sub(l.TakenAt) < staleLockAge {
			continue
		}
		n, err := s.st.CountAudit(ctx, "lock_reminder", reminderTarget(l, now), time.Time{})
		if err != nil {
			return storeErr(err, "reminders of lock %s", l.StackID)
		}
		if n > 0 {
			continue
		}
		k := prKey{l.RepoID, l.PRNumber}
		if _, ok := due[k]; !ok {
			order = append(order, k)
		}
		due[k] = append(due[k], l)
	}
	var errs []error
	for _, k := range order {
		errs = append(errs, s.remind(ctx, k.repo, k.pr, due[k]))
	}
	return errors.Join(errs...)
}

func (s *Service) remind(ctx context.Context, repoID int64, pr int, locks []store.Lock) error {
	repo, err := s.st.GetRepo(ctx, repoID)
	if err != nil {
		return storeErr(err, "repository %d", repoID)
	}
	if repo.Suspended {
		return nil
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return err
	}
	pull, err := c.GetPull(ctx, repo.FullName, pr)
	if err != nil {
		return fmt.Errorf("runs: pull request %s#%d: %w", repo.FullName, pr, err)
	}
	if pull.State != gh.IssueClosed {
		return nil
	}
	opts, err := s.reportOptions(ctx, s.st, repo, pr)
	if err != nil {
		return err
	}
	body, err := s.lockWarning(ctx, pr, locks, opts)
	if err != nil {
		return err
	}
	for _, l := range locks {
		s.audit(ctx, "", "lock_reminder", reminderTarget(l, s.now()), map[string]any{"repo": repo.FullName, "pr": pr, "stack": l.StackKey})
	}
	if _, err := c.CreateIssueComment(ctx, repo.FullName, pr, body); err != nil {
		return fmt.Errorf("runs: remind %s#%d of its locks: %w", repo.FullName, pr, err)
	}
	return nil
}

func reminderTarget(l store.Lock, now time.Time) string {
	return "lock:" + l.StackID.String() + ":" + now.Format("2006-01-02")
}

// Prune applies the retention policy: plan text older than planText,
// webhook events and finished jobs older than events, drift history older
// than drift, expired OIDC token ids and sessions. A zero duration keeps
// that kind forever.
func (s *Service) Prune(ctx context.Context, planText, events, drift time.Duration) error {
	res, err := s.st.Prune(ctx, store.Retention{PlanText: planText, Events: events, Drift: drift})
	if err != nil {
		return fmt.Errorf("runs: prune: %w", err)
	}
	s.log.InfoContext(ctx, "pruned", "plan_text", res.PlanText, "events", res.Events, "jobs", res.Jobs,
		"drift", res.Drift, "jtis", res.JTIs, "sessions", res.Sessions)
	s.sweepObjectDeletions(ctx)
	return nil
}

const (
	objectDeletionBatch    = 256
	objectDeletionMaxBatch = 64
)

// sweepObjectDeletions removes from the artifact store the plan objects that
// pruning and repository deletion no longer reference. A delete that fails,
// such as when the server's role lacks s3:DeleteObject, is logged and left
// to be retried on the next sweep rather than failing the prune; a failed
// object stays at the head of the oldest-first queue, so the sweep skips
// the rows it has already handled this pass and attempts each object once,
// keeping attempts and the warning log one per object per sweep. The
// pending count is published so the backlog stays visible. Without an
// artifact store there is nothing to delete, but the backlog is still
// reported.
func (s *Service) sweepObjectDeletions(ctx context.Context) {
	if s.artifacts != nil {
		type objectRef struct {
			runID uuid.UUID
			key   string
		}
		seen := map[objectRef]bool{}
		for batch := 0; batch < objectDeletionMaxBatch; batch++ {
			pending, err := s.st.ClaimObjectDeletions(ctx, objectDeletionBatch)
			if err != nil {
				s.log.WarnContext(ctx, "claim object deletions", "error", err)
				break
			}
			if len(pending) == 0 {
				break
			}
			attempted := false
			for _, d := range pending {
				ref := objectRef{d.RunID, d.StackKey}
				if seen[ref] {
					continue
				}
				seen[ref] = true
				attempted = true
				if err := s.deleteStackObjects(ctx, d.RunID, d.StackKey); err != nil {
					s.log.WarnContext(ctx, "delete plan objects", "run_id", d.RunID, "stack", d.StackKey, "error", err)
					if err := s.st.FailObjectDeletion(ctx, d.RunID, d.StackKey, err); err != nil {
						s.log.WarnContext(ctx, "record object deletion failure", "run_id", d.RunID, "stack", d.StackKey, "error", err)
					}
					continue
				}
				if err := s.st.CompleteObjectDeletion(ctx, d.RunID, d.StackKey); err != nil {
					s.log.WarnContext(ctx, "forget object deletion", "run_id", d.RunID, "stack", d.StackKey, "error", err)
				}
			}
			if !attempted || len(pending) < objectDeletionBatch {
				break
			}
		}
	}
	n, err := s.st.CountObjectDeletions(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "count object deletions", "error", err)
		return
	}
	s.m.SetPendingObjectDeletions(int(n))
}

func (s *Service) deleteStackObjects(ctx context.Context, runID uuid.UUID, key string) error {
	keys := []string{store.PlanTextArtifactKey(runID, key), store.PlanJSONArtifactKey(runID, key)}
	if text, json, ok := store.LegacyPlanArtifactKeys(runID, key); ok {
		keys = append(keys, text, json)
	}
	for _, k := range keys {
		if err := s.artifacts.Delete(ctx, k); err != nil {
			return err
		}
	}
	return nil
}

// CanActOnRepo reports whether login has push permission on the
// repository, cached for TeamCacheTTL.
func (s *Service) CanActOnRepo(ctx context.Context, login string, repoID int64) (bool, error) {
	perm, err := s.repoPermission(ctx, login, repoID)
	return gh.HasPushPermission(perm), err
}

// CanAdministerRepo reports whether login has admin permission on the
// repository, cached for TeamCacheTTL.
func (s *Service) CanAdministerRepo(ctx context.Context, login string, repoID int64) (bool, error) {
	perm, err := s.repoPermission(ctx, login, repoID)
	return perm == gh.PermissionAdmin, err
}

func (s *Service) repoPermission(ctx context.Context, login string, repoID int64) (string, error) {
	repo, err := s.st.GetRepo(ctx, repoID)
	if err != nil {
		return "", storeErr(err, "repository %d", repoID)
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return "", err
	}
	return s.permission(ctx, c, repo, login)
}

func (s *Service) authorizeActor(ctx context.Context, actor string, repo store.Repo) error {
	if actor == "" {
		return principal.Wrap(principal.ErrForbidden, "an actor is required")
	}
	if strings.HasPrefix(actor, "apikey:") {
		return nil
	}
	ok, err := s.CanActOnRepo(ctx, actor, repo.ID)
	if err != nil {
		return err
	}
	if !ok {
		return principal.Wrap(principal.ErrForbidden, "%s needs write access to %s", actor, repo.FullName)
	}
	return nil
}

func (s *Service) authorizeUnlock(ctx context.Context, repo store.Repo, login string, keys []string) ([]report.GateFailure, error) {
	defaults, err := s.defaultStackConfigs(ctx, repo, keys)
	if err != nil {
		return nil, err
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return nil, err
	}
	return s.authorizeStacks(ctx, c, repo, repoConfig(repo), defaults, login, keys)
}

func refusalReasons(failures []report.GateFailure) string {
	reasons := make([]string, len(failures))
	for i, f := range failures {
		reasons[i] = f.Reason
	}
	return strings.Join(reasons, "; ")
}

// Unlock releases the orchestration lock on a stack for a human who may
// apply it, as the default branch's apply.allowed_teams decides, or for an
// API key, audits it and tells the pull request that held it. ForceState
// only annotates the record: the server never touches Terraform state.
// Unlocking a stack that holds no lock releases nothing.
func (s *Service) Unlock(ctx context.Context, actor string, stackID string, req v1.UnlockRequest) (*v1.UnlockResponse, error) {
	id, err := uuid.Parse(strings.TrimSpace(stackID))
	if err != nil {
		return nil, &principal.InvalidError{Field: "stack_id", Reason: fmt.Sprintf("%q is not a stack id", stackID)}
	}
	stack, err := s.st.GetStack(ctx, id)
	if err != nil {
		return nil, storeErr(err, "stack %s", stackID)
	}
	repo, err := s.st.GetRepo(ctx, stack.RepoID)
	if err != nil {
		return nil, storeErr(err, "repository of stack %s", stackID)
	}
	if err := s.authorizeActor(ctx, actor, repo); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(actor, "apikey:") {
		refused, err := s.authorizeUnlock(ctx, repo, actor, []string{stack.Key})
		if err != nil {
			return nil, err
		}
		if len(refused) > 0 {
			return nil, principal.Wrap(principal.ErrForbidden, "unlocking %s needs the same authorization as applying it: %s", stack.Key, refusalReasons(refused))
		}
	}
	resp := &v1.UnlockResponse{Released: []v1.LockInfo{}}
	var (
		lock store.Lock
		plan uuid.UUID
	)
	err = s.st.InTx(ctx, func(tx *store.Store) error {
		var err error
		if lock, err = tx.ReleaseLock(ctx, stack.ID); err != nil {
			return storeErr(err, "release lock of %s", stack.Key)
		}
		if lock.PRNumber > 0 {
			plan, err = markPlanRenderDue(ctx, tx, repo.ID, lock.PRNumber)
		}
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return resp, nil
	}
	if err != nil {
		return nil, err
	}
	resp.Released = append(resp.Released, lock.ToV1())
	s.audit(ctx, actor, "unlock", v1.QualifiedStackKey(repo.FullName, stack.Key), map[string]any{
		"repo": repo.FullName, "stack": stack.Key, "stack_id": stack.ID.String(), "pr": lock.PRNumber,
		"run_id": lock.RunID.String(), "reason": req.Reason, "force_state": req.ForceState,
	})
	s.refreshLocksGauge(ctx)
	if lock.PRNumber > 0 {
		body := report.UnlockedComment(resp.Released, actor)
		if req.Reason != "" {
			body += "\nReason given: " + report.Escape(req.Reason) + "\n"
		}
		if req.ForceState {
			body += "\nThe unlock was marked `--force-state`: a runner may have died mid-apply, so check the S3 state lock of `" +
				stack.Key + "` before the next apply. Stackorder never touches Terraform state itself.\n"
		}
		s.comment(ctx, repo, lock.PRNumber, body)
	}
	if plan != uuid.Nil {
		s.renderQuiet(ctx, plan, renderOpts{})
	}
	return resp, nil
}

// UnlockByKey is Unlock for a stack addressed by repository and key.
func (s *Service) UnlockByKey(ctx context.Context, actor string, req v1.UnlockRequest) (*v1.UnlockResponse, error) {
	if req.Repo == "" || req.StackKey == "" {
		return nil, &principal.InvalidError{Field: "stack_key", Reason: "repo and stack_key are required"}
	}
	repo, err := s.st.GetRepoByName(ctx, req.Repo)
	if err != nil {
		return nil, storeErr(err, "repository %s", req.Repo)
	}
	stack, err := s.st.GetStackByKey(ctx, repo.ID, config.NormalizePath(req.StackKey))
	if err != nil {
		return nil, storeErr(err, "stack %s of %s", req.StackKey, repo.FullName)
	}
	return s.Unlock(ctx, actor, stack.ID.String(), req)
}

// Rerun plans every stack of a plan run again, in a new run dispatched
// with mode plan, and returns that run.
func (s *Service) Rerun(ctx context.Context, actor string, runID string) (*v1.Run, error) {
	run, repo, err := s.loadRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if run.Mode != v1.ModePlan {
		return nil, &principal.InvalidError{Field: "run_id", Reason: fmt.Sprintf("run %s is a %s run; only plans are re-run", run.ID, run.Mode)}
	}
	if run.Status == v1.RunSuperseded {
		return nil, principal.Wrap(principal.ErrSuperseded, "run %s was superseded by a newer commit", run.ID)
	}
	if err := s.authorizeActor(ctx, actor, repo); err != nil {
		return nil, err
	}
	rows, err := s.st.GetRunStacks(ctx, run.ID)
	if err != nil {
		return nil, storeErr(err, "stacks of run %s", run.ID)
	}
	if run.GraphID == nil || len(rows) == 0 {
		return nil, principal.Wrap(principal.ErrConflict, "run %s has no resolved stacks to plan again", run.ID)
	}
	g, err := s.st.GetGraphByID(ctx, *run.GraphID)
	if err != nil {
		return nil, storeErr(err, "graph of run %s", run.ID)
	}
	prior := map[string]store.RunStack{}
	keys := make([]string, len(rows))
	for i, rs := range rows {
		prior[rs.Key] = rs
		keys[i] = rs.Key
	}
	next, refusal, err := s.startServerPlan(ctx, serverPlan{
		repo: repo, pr: run.PRNumber, sha: run.SHA, baseSHA: run.BaseSHA, graph: g, graphID: *run.GraphID,
		keys: keys, prior: prior, trigger: v1.TriggerRerequest, requester: actor,
	})
	if err != nil {
		return nil, err
	}
	if refusal != "" {
		return nil, principal.Wrap(principal.ErrConflict, "%s", refusal)
	}
	s.audit(ctx, actor, "rerun", repo.FullName, map[string]any{
		"repo": repo.FullName, "pr": run.PRNumber, "run_id": run.ID.String(), "new_run_id": next.ID.String(),
	})
	detail, err := s.st.RunDetail(ctx, next.ID)
	if err != nil {
		return nil, storeErr(err, "run %s", next.ID)
	}
	return &detail, nil
}
