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
	"github.com/stackorder/stackorder/internal/command"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

func (s *Service) CancelRun(ctx context.Context, actor, runID string, req v1.CancelRunRequest) (*v1.Run, error) {
	run, repo, err := s.loadRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if err := s.authorizeActor(ctx, actor, repo); err != nil {
		return nil, err
	}
	if err := s.cancel(ctx, repo, run, actor, req.Interrupt); err != nil {
		return nil, err
	}
	detail, err := s.st.RunDetail(ctx, run.ID)
	if err != nil {
		return nil, storeErr(err, "run %s", run.ID)
	}
	return &detail, nil
}

func (s *Service) commandCancel(ctx context.Context, repo store.Repo, pr int, cmd *command.Command, login string) (commandOutcome, error) {
	if len(strings.Fields(cmd.Raw)) > 2 {
		s.comment(ctx, repo, pr, "**`"+cmd.Raw+"` was refused.** `stackorder cancel` takes no stack keys: it cancels the newest plan or apply of this pull request that is still in progress, as a whole.\n")
		return commandOutcome{reason: "stack keys given"}, nil
	}
	run, found, err := s.newestCancellable(ctx, repo.ID, pr)
	if err != nil {
		return commandOutcome{}, err
	}
	if !found {
		s.comment(ctx, repo, pr, "**Nothing to cancel.** No plan or apply of this pull request is in progress.\n")
		return commandOutcome{reason: "no run in progress"}, nil
	}
	err = s.cancel(ctx, repo, run, login, false)
	switch {
	case errors.Is(err, errCancelCommitted):
		s.log.ErrorContext(ctx, "finish cancel", "repo", repo.FullName, "pr", pr, "run_id", run.ID, "error", err)
		s.comment(ctx, repo, pr, fmt.Sprintf("**The %s run %s was cancelled**, but Stackorder hit an error finishing the cancel, so its reply or the release of its locks may be missing; the server log has the details. "+
			"Do not comment `stackorder cancel` again: it would cancel an older run of this pull request.\n", run.Mode, run.ID))
		return commandOutcome{accepted: true, runID: run.ID, reason: "error after cancel: " + err.Error()}, nil
	case errors.Is(err, principal.ErrConflict):
		s.comment(ctx, repo, pr, fmt.Sprintf("**Nothing was cancelled.** The newest %s run of this pull request, %s, finished before the cancel reached it.\n", run.Mode, run.ID))
		return commandOutcome{reason: "run finished", runID: run.ID}, nil
	case err != nil:
		return commandOutcome{}, err
	}
	return commandOutcome{accepted: true, runID: run.ID}, nil
}

func (s *Service) newestCancellable(ctx context.Context, repoID int64, pr int) (store.Run, bool, error) {
	f := store.RunFilter{RepoID: repoID, PRNumber: pr, Limit: 500}
	for {
		runs, next, err := s.st.ListRuns(ctx, f)
		if err != nil {
			return store.Run{}, false, storeErr(err, "runs of #%d", pr)
		}
		for _, r := range runs {
			if cancellable(r) {
				return r, true, nil
			}
		}
		if next == "" {
			return store.Run{}, false, nil
		}
		f.Cursor = next
	}
}

func cancellable(run store.Run) bool {
	return !run.Status.Terminal() && (run.Mode == v1.ModeApply || run.Status != v1.RunPlanned)
}

func unstartedStatuses(mode v1.RunMode) []v1.StackStatus {
	if mode == v1.ModeApply {
		return []v1.StackStatus{v1.StackPending, v1.StackPlanned}
	}
	return []v1.StackStatus{v1.StackPending, v1.StackPlanning}
}

func finishedRunError(run store.Run) error {
	return principal.Wrap(principal.ErrConflict, "run %s is %s and has finished, so there is nothing to cancel", run.ID, run.Status)
}

func (s *Service) cancel(ctx context.Context, repo store.Repo, run store.Run, actor string, interrupt bool) error {
	var cancelled []uuid.UUID
	var current store.Run
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		if err := tx.LockKey(ctx, dispatchKey(run.ID)); err != nil {
			return err
		}
		var err error
		if current, err = tx.GetRun(ctx, run.ID); err != nil {
			return err
		}
		if !cancellable(current) {
			return errRunFinished
		}
		moved, err := tx.CancelRun(ctx, run.ID, actor, interrupt)
		if err != nil {
			return err
		}
		current = moved
		cancelled, err = cancelUnsent(ctx, tx, current)
		return err
	})
	if errors.Is(err, errRunFinished) || errors.Is(err, store.ErrConflict) {
		return finishedRunError(current)
	}
	if err != nil {
		return storeErr(err, "cancel run %s", run.ID)
	}
	s.m.RunStatusChanged(v1.RunCancelled, current.Trigger, current.Mode)
	if current.Mode == v1.ModeApply {
		cancelled = append(cancelled, s.cancelWaitingJobs(ctx, repo, current)...)
	}
	for range cancelled {
		s.m.StackFinished(current.Mode, v1.StackCancelled, 0)
	}
	if current.Mode != v1.ModeApply || interrupt {
		s.cancelWorkflowRuns(ctx, repo, current)
	}
	rows, err := s.st.GetRunStacks(ctx, run.ID)
	if err != nil {
		return fmt.Errorf("%w: %w", errCancelCommitted, storeErr(err, "stacks of run %s", run.ID))
	}
	keys := make([]string, 0, len(cancelled))
	for _, rs := range rows {
		if slices.Contains(cancelled, rs.StackID) {
			keys = append(keys, rs.Key)
		}
	}
	running := runningKeys(current, rows)
	s.audit(ctx, actor, "run_cancelled", repo.FullName, map[string]any{
		"repo": repo.FullName, "pr": run.PRNumber, "run_id": run.ID.String(), "mode": string(run.Mode),
		"wave": current.CurrentWave, "interrupt": interrupt, "cancelled": keys, "running": running,
	})
	if len(running) > 0 && run.PRNumber > 0 {
		s.comment(ctx, repo, run.PRNumber, report.CancellingComment(current.ToV1(), running, interrupt))
	}
	if err := s.settleCancelled(ctx, repo, current, rows); err != nil {
		return fmt.Errorf("%w: %w", errCancelCommitted, err)
	}
	s.renderQuiet(ctx, run.ID, renderOpts{allStacks: true})
	return nil
}

func runningKeys(run store.Run, rows []store.RunStack) []string {
	var out []string
	for _, rs := range rows {
		if !finishedFor(run.Mode, rs.Status) {
			out = append(out, rs.Key)
		}
	}
	return out
}

func jobNotStarted(status string) bool {
	switch status {
	case gh.RunStatusQueued, gh.RunStatusWaiting, gh.RunStatusRequested, gh.RunStatusPending:
		return true
	}
	return false
}

func cancelUnsent(ctx context.Context, db *store.Store, run store.Run) ([]uuid.UUID, error) {
	if run.Mode != v1.ModeApply {
		return db.CancelRunStacks(ctx, run.ID, unstartedStatuses(run.Mode))
	}
	rows, err := db.GetRunStacks(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	return cancelUndispatched(ctx, db, run, rows)
}

func cancelUndispatched(ctx context.Context, db *store.Store, run store.Run, rows []store.RunStack) ([]uuid.UUID, error) {
	if run.Mode == v1.ModeApply && run.Trigger == v1.TriggerManual {
		return nil, nil
	}
	dispatches, err := db.ListDispatches(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	unstarted := unstartedStatuses(run.Mode)
	var ids []uuid.UUID
	for _, rs := range rows {
		if slices.Contains(unstarted, rs.Status) && !sentToGitHub(rs, dispatches) {
			ids = append(ids, rs.StackID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return db.CancelRunStacks(ctx, run.ID, unstarted, ids...)
}

func sentToGitHub(rs store.RunStack, dispatches []store.Dispatch) bool {
	if rs.DispatchID == nil {
		return false
	}
	i := slices.IndexFunc(dispatches, func(d store.Dispatch) bool { return d.ID == *rs.DispatchID })
	return i >= 0 && (dispatches[i].SentAt != nil || dispatches[i].WorkflowRunID != nil)
}

// Job statuses only move forward, so a job not started yet reaches its apply after the cancel, which the CLI refuses.
func (s *Service) cancelWaitingJobs(ctx context.Context, repo store.Repo, run store.Run) []uuid.UUID {
	rows, err := s.st.GetRunStacks(ctx, run.ID)
	if err != nil {
		s.log.WarnContext(ctx, "read stacks of cancelled run", "run_id", run.ID, "error", err)
		return nil
	}
	dispatches, err := s.st.ListDispatches(ctx, run.ID)
	if err != nil {
		s.log.WarnContext(ctx, "read dispatches of cancelled run", "run_id", run.ID, "error", err)
		return nil
	}
	var c *gh.Client
	var out []uuid.UUID
	open := []v1.StackStatus{v1.StackPending, v1.StackPlanned, v1.StackApplying}
	for _, d := range dispatches {
		var carried []store.RunStack
		for _, rs := range rows {
			if rs.DispatchID != nil && *rs.DispatchID == d.ID {
				carried = append(carried, rs)
			}
		}
		if !slices.ContainsFunc(carried, func(rs store.RunStack) bool { return slices.Contains(open, rs.Status) }) ||
			d.WorkflowRunID == nil || d.CompletedAt != nil {
			continue
		}
		if c == nil {
			if c, err = s.client(ctx, repo); err != nil {
				s.log.WarnContext(ctx, "github client for cancelled run", "run_id", run.ID, "error", err)
				return out
			}
		}
		wr, err := c.GetWorkflowRun(ctx, repo.FullName, *d.WorkflowRunID)
		if err != nil {
			s.log.WarnContext(ctx, "read workflow run of cancelled run", "run_id", run.ID, "workflow_run_id", *d.WorkflowRunID, "error", err)
			continue
		}
		if wr.RunAttempt > 1 {
			continue
		}
		jobs, err := c.ListWorkflowRunAttemptJobs(ctx, repo.FullName, *d.WorkflowRunID, 1)
		if err != nil {
			s.log.WarnContext(ctx, "list jobs of cancelled run", "run_id", run.ID, "workflow_run_id", *d.WorkflowRunID, "error", err)
			continue
		}
		status := map[uuid.UUID]string{}
		for _, j := range jobs {
			if rs, ok := matchJobStack(j.Name, carried); ok {
				status[rs.StackID] = j.Status
			}
		}
		var ids []uuid.UUID
		for _, rs := range carried {
			st, listed := status[rs.StackID]
			if slices.Contains(open, rs.Status) && (listed && jobNotStarted(st) || !listed && rs.Status != v1.StackApplying) {
				ids = append(ids, rs.StackID)
			}
		}
		if len(ids) == 0 {
			continue
		}
		moved, err := s.st.CancelRunStacks(ctx, run.ID, open, ids...)
		if err != nil {
			s.log.WarnContext(ctx, "cancel waiting stacks", "run_id", run.ID, "error", err)
			continue
		}
		out = append(out, moved...)
	}
	return out
}

func (s *Service) cancelWorkflowRuns(ctx context.Context, repo store.Repo, run store.Run) {
	if run.Mode == v1.ModePlan && run.WorkflowRunID > 0 {
		s.cancelPlanWorkflowRun(ctx, repo, run)
	}
	dispatches, err := s.st.ListDispatches(ctx, run.ID)
	if err != nil {
		s.log.WarnContext(ctx, "read dispatches of cancelled run", "run_id", run.ID, "error", err)
		return
	}
	for _, d := range dispatches {
		if d.WorkflowRunID != nil && d.CompletedAt == nil {
			s.cancelWorkflowRun(ctx, repo, run, *d.WorkflowRunID)
		}
	}
}

func (s *Service) cancelWorkflowRun(ctx context.Context, repo store.Repo, run store.Run, workflowRunID int64) {
	c, err := s.client(ctx, repo)
	if err == nil {
		err = c.CancelWorkflowRun(ctx, repo.FullName, workflowRunID)
	}
	if err != nil {
		s.log.WarnContext(ctx, "cancel workflow run", "run_id", run.ID, "workflow_run_id", workflowRunID, "error", err)
		return
	}
	s.audit(ctx, run.CancelledBy, "workflow_run_cancelled", fmt.Sprintf("workflow_run:%s:%d", repo.FullName, workflowRunID),
		map[string]any{"repo": repo.FullName, "run_id": run.ID.String()})
}

func (s *Service) cancelPlanWorkflowRun(ctx context.Context, repo store.Repo, run store.Run) {
	c, err := s.client(ctx, repo)
	if err != nil {
		s.log.WarnContext(ctx, "github client for cancelled plan", "run_id", run.ID, "error", err)
		return
	}
	wr, err := c.GetWorkflowRun(ctx, repo.FullName, run.WorkflowRunID)
	if err != nil {
		s.log.WarnContext(ctx, "read workflow run of cancelled plan", "run_id", run.ID, "workflow_run_id", run.WorkflowRunID, "error", err)
		return
	}
	if wr.Status == gh.RunStatusCompleted || (run.WorkflowRunAttempt > 0 && wr.RunAttempt != run.WorkflowRunAttempt) {
		return
	}
	s.cancelWorkflowRun(ctx, repo, run, run.WorkflowRunID)
}

func (s *Service) cancelLateWorkflowRun(ctx context.Context, repo store.Repo, d store.Dispatch, wr gh.WorkflowRun) error {
	if wr.Status == gh.RunStatusCompleted || d.CompletedAt != nil {
		return nil
	}
	run, err := s.st.GetRun(ctx, d.RunID)
	if err != nil {
		return storeErr(err, "run %s", d.RunID)
	}
	if run.Status == v1.RunCancelled && (d.Mode != v1.ModeApply || run.CancelInterrupt) {
		s.cancelWorkflowRun(ctx, repo, run, wr.ID)
	}
	return nil
}

func (s *Service) dispatchCancelled(ctx context.Context, d store.Dispatch) (bool, error) {
	run, err := s.st.GetRun(ctx, d.RunID)
	if err != nil {
		return false, storeErr(err, "run %s", d.RunID)
	}
	return run.Status == v1.RunCancelled, nil
}

func (s *Service) abandonCancelled(ctx context.Context, d store.Dispatch) (bool, error) {
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		run, err := tx.GetRun(ctx, d.RunID)
		if err != nil {
			return err
		}
		if run.Status != v1.RunCancelled {
			return errNotAbandoned
		}
		if idle, err := tx.TryLockKey(ctx, sendKey(d.ID)); err != nil || !idle {
			return cmp.Or(err, errSendBusy)
		}
		_, err = tx.AbandonUnsentDispatch(ctx, d.ID, gh.ConclusionCancelled)
		if errors.Is(err, store.ErrConflict) {
			return errNotAbandoned
		}
		return err
	})
	switch {
	case errors.Is(err, errNotAbandoned):
		return false, nil
	case errors.Is(err, errSendBusy):
		return true, nil
	case err != nil:
		return false, storeErr(err, "abandon dispatch %s", d.ID)
	}
	return true, nil
}

func (s *Service) cancelledInGitHub(ctx context.Context, run store.Run, rows []store.RunStack) (bool, error) {
	if slices.ContainsFunc(rows, stackCancelled) {
		return true, nil
	}
	dispatches, err := s.st.ListDispatches(ctx, run.ID)
	if err != nil {
		return false, storeErr(err, "dispatches of run %s", run.ID)
	}
	return slices.ContainsFunc(dispatches, func(d store.Dispatch) bool {
		return d.WorkflowRunID != nil && d.Conclusion == gh.ConclusionCancelled
	}), nil
}

func (s *Service) cancelledByHand(ctx context.Context, repo store.Repo, run store.Run) error {
	finished, moved, err := s.transitionRun(ctx, run, v1.RunCancelled, v1.RunPending, v1.RunPlanning, v1.RunPlanned, v1.RunApplying)
	if err != nil || !moved {
		return err
	}
	ids, err := cancelUnsent(ctx, s.st, finished)
	if err != nil {
		return storeErr(err, "cancel stacks of run %s", run.ID)
	}
	if run.Mode == v1.ModeApply {
		ids = append(ids, s.cancelWaitingJobs(ctx, repo, finished)...)
	}
	for range ids {
		s.m.StackFinished(run.Mode, v1.StackCancelled, 0)
	}
	s.audit(ctx, "", "run_cancelled", repo.FullName, map[string]any{
		"repo": repo.FullName, "pr": run.PRNumber, "run_id": run.ID.String(), "mode": string(run.Mode),
		"wave": finished.CurrentWave, "via": "workflow_run",
	})
	rows, err := s.st.GetRunStacks(ctx, run.ID)
	if err != nil {
		return storeErr(err, "stacks of run %s", run.ID)
	}
	return s.settleCancelled(ctx, repo, finished, rows)
}

func (s *Service) settleCancelled(ctx context.Context, repo store.Repo, run store.Run, rows []store.RunStack) error {
	if len(runningKeys(run, rows)) > 0 {
		ids, err := cancelUndispatched(ctx, s.st, run, rows)
		if err != nil {
			return storeErr(err, "cancel stacks of run %s", run.ID)
		}
		if len(ids) == 0 {
			return nil
		}
		for range ids {
			s.m.StackFinished(run.Mode, v1.StackCancelled, 0)
		}
		s.requeueRender(ctx, run.ID)
		if rows, err = s.st.GetRunStacks(ctx, run.ID); err != nil {
			return storeErr(err, "stacks of run %s", run.ID)
		}
		if len(runningKeys(run, rows)) > 0 {
			return nil
		}
	}
	claimed, err := s.st.ClaimCancelSettle(ctx, run.ID)
	if err != nil {
		return storeErr(err, "settle cancelled run %s", run.ID)
	}
	if !claimed {
		return nil
	}
	released := s.releaseCancelled(ctx, repo, run, rows)
	if run.PRNumber > 0 {
		view := run.ToV1()
		for _, rs := range rows {
			view.Stacks = append(view.Stacks, rs.ToV1())
		}
		s.comment(ctx, repo, run.PRNumber, report.CancelledComment(report.CancelledRun{
			Run: view, Released: released, CommentURL: commentURL(repo, run.PRNumber, run.CommentID),
		}, report.Options{BaseURL: s.cfg.BaseURL, RepoURL: repoWebURL(repo)}))
	}
	if run.Mode != v1.ModeApply {
		return nil
	}
	return s.propagateCrossRepo(ctx, repo, run, rows)
}

func (s *Service) settleCancelledRuns(ctx context.Context, now time.Time) error {
	var errs []error
	var after *store.Run
	for {
		runs, err := s.st.UnsettledCancelledRuns(ctx, now.Add(-unboundGrace), after, unsettledBatch)
		if err != nil {
			return errors.Join(append(errs, storeErr(err, "unsettled cancelled runs"))...)
		}
		for _, run := range runs {
			errs = append(errs, s.settleCancelledRun(ctx, run))
		}
		if len(runs) < unsettledBatch || ctx.Err() != nil {
			return errors.Join(errs...)
		}
		after = &runs[len(runs)-1]
	}
}

func (s *Service) settleCancelledRun(ctx context.Context, run store.Run) error {
	repo, err := s.st.GetRepo(ctx, run.RepoID)
	if err != nil {
		return storeErr(err, "repository of run %s", run.ID)
	}
	rows, err := s.st.GetRunStacks(ctx, run.ID)
	if err != nil {
		return storeErr(err, "stacks of run %s", run.ID)
	}
	return s.settleCancelled(ctx, repo, run, rows)
}

func (s *Service) releaseCancelled(ctx context.Context, repo store.Repo, run store.Run, rows []store.RunStack) bool {
	if run.Mode != v1.ModeApply {
		return false
	}
	if releasesOnCompletion(run) {
		return s.onFinished(ctx, repo, run, v1.RunCancelled)
	}
	if run.PRNumber <= 0 {
		return false
	}
	ids := make([]uuid.UUID, 0, len(rows))
	for _, rs := range rows {
		ids = append(ids, rs.StackID)
	}
	var released []store.Lock
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		reached, err := tx.ReachedStacks(ctx, run.PRNumber, ids)
		if err != nil || len(reached) > 0 {
			return cmp.Or(err, errNotReleased)
		}
		released, err = tx.ReleaseUnreachedLocks(ctx, run.ID, ids)
		return err
	})
	if errors.Is(err, errNotReleased) {
		return false
	}
	if err != nil {
		s.log.WarnContext(ctx, "release locks of cancelled run", "run_id", run.ID, "error", err)
		return false
	}
	for _, l := range released {
		s.audit(ctx, run.CancelledBy, "unlock", v1.QualifiedStackKey(repo.FullName, l.StackKey), map[string]any{
			"repo": repo.FullName, "stack": l.StackKey, "stack_id": l.StackID.String(), "pr": run.PRNumber,
			"run_id": run.ID.String(), "reason": "run cancelled",
		})
	}
	if len(released) > 0 {
		s.refreshLocksGauge(ctx)
	}
	return true
}

const unsettledBatch = 100

var (
	errNotReleased     = errors.New("runs: the locks stay held")
	errCancelCommitted = errors.New("runs: the run was cancelled")
	errSendBusy        = errors.New("runs: a send of the dispatch is under way")
)
