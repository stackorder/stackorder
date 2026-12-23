package runs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

var (
	errRunFinished    = errors.New("runs: the run finished")
	errStoppedAlready = errors.New("runs: the run was stopped already")
	errNotAbandoned   = errors.New("runs: the dispatch was not abandoned")
	errNotSent        = errors.New("runs: the dispatch was not sent")
)

func closedWarning(pr int) string {
	return fmt.Sprintf("Pull request #%d was closed without merging during this apply: stacks already dispatched finish, and no further stack is dispatched.", pr)
}

func stoppedByClose(run store.Run) bool {
	return run.Mode == v1.ModeApply && run.PRNumber > 0 && slices.Contains(run.Warnings, closedWarning(run.PRNumber))
}

func undispatched(rs store.RunStack) bool {
	return rs.Status == v1.StackPlanned && rs.DispatchID == nil
}

func unreached(rs store.RunStack) bool {
	return rs.DispatchID == nil && (rs.Status == v1.StackPlanned || rs.Status == v1.StackBlocked || rs.Status == v1.StackNoop)
}

func inFlight(rs store.RunStack) bool {
	return !rs.Status.Terminal() && rs.DispatchID != nil
}

func dispatchKey(id uuid.UUID) string { return "dispatch:" + id.String() }

func sendKey(id uuid.UUID) string { return "send:" + id.String() }

func unfinishedApplies(ctx context.Context, db *store.Store, repoID int64, pr int) ([]store.Run, error) {
	var out []store.Run
	f := store.RunFilter{RepoID: repoID, PRNumber: pr, Mode: v1.ModeApply, Limit: 500}
	for {
		runs, next, err := db.ListRuns(ctx, f)
		if err != nil {
			return nil, err
		}
		for _, r := range runs {
			switch r.Status {
			case v1.RunPending, v1.RunPlanned, v1.RunApplying:
				out = append(out, r)
			}
		}
		if next == "" {
			return out, nil
		}
		f.Cursor = next
	}
}

func stoppable(run store.Run) bool {
	return run.Mode == v1.ModeApply && run.Trigger == v1.TriggerComment && run.PRNumber > 0
}

// runAfterRows rereads a run after its stacks: abandonStopped detaches a stack only once the stop marker is committed.
func (s *Service) runAfterRows(ctx context.Context, run store.Run) (store.Run, error) {
	if !stoppable(run) || stoppedByClose(run) {
		return run, nil
	}
	current, err := s.st.GetRun(ctx, run.ID)
	if err != nil {
		return run, storeErr(err, "run %s", run.ID)
	}
	return current, nil
}

// stopApply stops a comment-triggered apply run whose pull request was
// closed without merging: no stack without a dispatch is dispatched any
// more, the locks of those stacks no apply of the pull request reached are
// released, and the run ends once its dispatched stacks finish. It reports
// false when the run had already finished, and only advances a run it
// stopped before.
func (s *Service) stopApply(ctx context.Context, repo store.Repo, run store.Run, actor string) (bool, error) {
	var released []store.Lock
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		if err := tx.LockKey(ctx, dispatchKey(run.ID)); err != nil {
			return err
		}
		before, err := tx.GetRun(ctx, run.ID)
		if err != nil {
			return err
		}
		if stoppedByClose(before) {
			return errStoppedAlready
		}
		if err := tx.AddRunWarning(ctx, run.ID, closedWarning(run.PRNumber)); err != nil {
			return err
		}
		current, err := tx.GetRun(ctx, run.ID)
		if err != nil {
			return err
		}
		if current.Status.Terminal() {
			return errRunFinished
		}
		rows, err := tx.GetRunStacks(ctx, run.ID)
		if err != nil {
			return err
		}
		var ids []uuid.UUID
		for _, rs := range rows {
			if unreached(rs) {
				ids = append(ids, rs.StackID)
			}
		}
		released, err = tx.ReleaseUnreachedLocks(ctx, run.ID, ids)
		return err
	})
	switch {
	case errors.Is(err, errRunFinished):
		return false, nil
	case errors.Is(err, errStoppedAlready):
		return true, s.settleStopped(ctx, run.ID)
	}
	if err != nil {
		return false, storeErr(err, "stop apply run %s", run.ID)
	}
	target := fmt.Sprintf("pr:%s#%d", repo.FullName, run.PRNumber)
	s.audit(ctx, actor, "apply_stopped", target, map[string]any{"repo": repo.FullName, "pr": run.PRNumber, "run_id": run.ID.String()})
	s.audit(ctx, "", "lock_warning", target, map[string]any{"run_id": run.ID.String()})
	s.auditClosedUnlocks(ctx, repo, run, actor, released)
	return true, s.settleStopped(ctx, run.ID)
}

func (s *Service) auditClosedUnlocks(ctx context.Context, repo store.Repo, run store.Run, actor string, released []store.Lock) {
	for _, l := range released {
		s.audit(ctx, actor, "unlock", v1.QualifiedStackKey(repo.FullName, l.StackKey), map[string]any{
			"repo": repo.FullName, "stack": l.StackKey, "stack_id": l.StackID.String(), "pr": run.PRNumber,
			"run_id": run.ID.String(), "via": "closed",
		})
	}
	if len(released) > 0 {
		s.refreshLocksGauge(ctx)
	}
}

func (s *Service) dispatchStopped(ctx context.Context, d store.Dispatch) (bool, error) {
	if d.Mode != v1.ModeApply {
		return false, nil
	}
	run, err := s.st.GetRun(ctx, d.RunID)
	if err != nil {
		return false, storeErr(err, "run %s", d.RunID)
	}
	return stoppedByClose(run), nil
}

// abandonStopped abandons an unsent dispatch of an apply run a close
// stopped instead of sending it, once GitHub lists no workflow run that
// may be its own: its stacks count as never dispatched, and the locks of
// those no apply of the pull request reached are released. It reports
// false when the run was not stopped, a send of the dispatch is under way,
// or the dispatch may have reached GitHub.
func (s *Service) abandonStopped(ctx context.Context, repo store.Repo, d store.Dispatch) (bool, error) {
	if d.Mode != v1.ModeApply {
		return false, nil
	}
	var run store.Run
	var released []store.Lock
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		if err := tx.LockKey(ctx, dispatchKey(d.RunID)); err != nil {
			return err
		}
		var err error
		if run, err = tx.GetRun(ctx, d.RunID); err != nil {
			return err
		}
		if !stoppedByClose(run) {
			return errNotAbandoned
		}
		if idle, err := tx.TryLockKey(ctx, sendKey(d.ID)); err != nil || !idle {
			return cmp.Or(err, errNotAbandoned)
		}
		ids, err := tx.AbandonDispatch(ctx, d.ID, "cancelled")
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return errNotAbandoned
		}
		released, err = tx.ReleaseUnreachedLocks(ctx, run.ID, ids)
		return err
	})
	if errors.Is(err, errNotAbandoned) {
		return false, nil
	}
	if err != nil {
		return false, storeErr(err, "abandon dispatch %s", d.ID)
	}
	s.auditClosedUnlocks(ctx, repo, run, "", released)
	return true, s.settleStopped(ctx, run.ID)
}

// holdSend keeps abandonStopped off a dispatch while it is sent. It
// returns errNotSent, holding nothing, when a close stopped the run or
// another send of the dispatch is under way.
func (s *Service) holdSend(ctx context.Context, runID, dispatchID uuid.UUID) (*store.AdvisoryLock, error) {
	hold, held, err := s.st.TryHoldKey(ctx, sendKey(dispatchID))
	if err != nil {
		return nil, storeErr(err, "hold send of dispatch %s", dispatchID)
	}
	if !held {
		return nil, errNotSent
	}
	if err := s.stillSendable(ctx, runID); err != nil {
		hold.Release()
		return nil, err
	}
	return hold, nil
}

func (s *Service) stillSendable(ctx context.Context, runID uuid.UUID) error {
	run, err := s.st.GetRun(ctx, runID)
	if err != nil {
		return storeErr(err, "run %s", runID)
	}
	if stoppedByClose(run) || run.Status == v1.RunCancelled {
		return errNotSent
	}
	return nil
}

func (s *Service) settleStopped(ctx context.Context, id uuid.UUID) error {
	if err := s.advance(ctx, id); err != nil {
		return err
	}
	s.renderQuiet(ctx, id, renderOpts{allStacks: true})
	return nil
}

// closedBeforeWave reads the pull request of a comment-triggered apply run
// before a wave dispatches stacks, the first included, and stops the run
// when the pull request was closed without merging into the default
// branch.
func (s *Service) closedBeforeWave(ctx context.Context, run store.Run, rows []store.RunStack, wave int) (bool, error) {
	if !stoppable(run) {
		return false, nil
	}
	if !slices.ContainsFunc(rows, func(rs store.RunStack) bool { return rs.Wave == wave && undispatched(rs) }) {
		return false, nil
	}
	repo, err := s.st.GetRepo(ctx, run.RepoID)
	if err != nil {
		return false, storeErr(err, "repository of run %s", run.ID)
	}
	return s.stopIfClosed(ctx, repo, run, "")
}

// stopIfClosed reads the pull request of a comment-triggered apply run and
// stops the run when it was closed without merging into the default
// branch.
func (s *Service) stopIfClosed(ctx context.Context, repo store.Repo, run store.Run, actor string) (bool, error) {
	if !stoppable(run) {
		return false, nil
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return false, err
	}
	pr, err := c.GetPull(ctx, repo.FullName, run.PRNumber)
	if err != nil {
		return false, fmt.Errorf("runs: pull request %s#%d: %w", repo.FullName, run.PRNumber, err)
	}
	if pr.State != gh.IssueClosed || (pr.Merged && pr.BaseRef == repo.DefaultBranch) {
		return false, nil
	}
	return s.stopApply(ctx, repo, run, actor)
}

func (s *Service) closedApplyComment(ctx context.Context, repo store.Repo, run store.Run) (string, error) {
	rows, err := s.st.GetRunStacks(ctx, run.ID)
	if err != nil {
		return "", storeErr(err, "stacks of run %s", run.ID)
	}
	locks, err := s.st.ListLocks(ctx, repo.ID)
	if err != nil {
		return "", storeErr(err, "locks of %s", repo.FullName)
	}
	view := run.ToV1()
	keys := map[uuid.UUID]string{}
	for _, rs := range rows {
		view.Stacks = append(view.Stacks, rs.ToV1())
		keys[rs.StackID] = rs.Key
	}
	var held []v1.LockInfo
	for _, l := range locks {
		if l.PRNumber == run.PRNumber {
			held = append(held, l.ToV1())
			keys[l.StackID] = l.StackKey
		}
	}
	reachedIDs, err := s.st.ReachedStacks(ctx, run.PRNumber, slices.Collect(maps.Keys(keys)))
	if err != nil {
		return "", storeErr(err, "stacks #%d reached", run.PRNumber)
	}
	reached := make([]string, 0, len(reachedIDs))
	for _, id := range reachedIDs {
		reached = append(reached, keys[id])
	}
	return report.ClosedApplyComment(report.ClosedApply{Run: view, Locks: held, Reached: reached, CommentURL: commentURL(repo, run.PRNumber, run.CommentID)},
		report.Options{BaseURL: s.cfg.BaseURL, RepoURL: repoWebURL(repo)}), nil
}

func (s *Service) lockWarning(ctx context.Context, pr int, locks []store.Lock, opts report.Options) (string, error) {
	ids := make([]uuid.UUID, 0, len(locks))
	for _, l := range locks {
		ids = append(ids, l.StackID)
	}
	reached, err := s.st.ReachedStacks(ctx, pr, ids)
	if err != nil {
		return "", storeErr(err, "locks of #%d", pr)
	}
	var applied, unapplied []v1.LockInfo
	for _, l := range locks {
		if slices.Contains(reached, l.StackID) {
			applied = append(applied, l.ToV1())
		} else {
			unapplied = append(unapplied, l.ToV1())
		}
	}
	return report.LockWarningComment(applied, unapplied, opts), nil
}
