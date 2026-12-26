package runs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/store"
)

const (
	unreportedKeysListed = 10
	unreportedPlanPage   = 500
	undispatchedWarning  = "the server stopped before dispatching this plan; ask for it again"
)

type sweepCursors struct {
	mu   sync.Mutex
	next map[v1.RunStatus]string
}

func (c *sweepCursors) get(status v1.RunStatus) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.next[status]
}

func (c *sweepCursors) set(status v1.RunStatus, cursor string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.next == nil {
		c.next = map[v1.RunStatus]string{}
	}
	c.next[status] = cursor
}

func (s *Service) pullPlanWorkflowRun(ctx context.Context, ev *gh.WorkflowRunEvent) error {
	wr := ev.WorkflowRun
	if wr.Status != gh.RunStatusCompleted && ev.Action != "completed" {
		return nil
	}
	repo, ok, err := s.eventRepo(ctx, &ev.EventCommon)
	if err != nil || !ok {
		return err
	}
	run, err := s.st.FindRunByWorkflowRun(ctx, repo.ID, wr.ID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil
	case err != nil:
		return storeErr(err, "run of workflow run %d", wr.ID)
	}
	return s.closeUnreportedPlan(ctx, repo, run, wr.RunAttempt, firstNonEmpty(wr.Conclusion, "unknown"))
}

func openPullPlan(run store.Run) bool {
	return run.Trigger == v1.TriggerPullRequest && run.Mode == v1.ModePlan &&
		(run.Status == v1.RunPending || run.Status == v1.RunPlanning)
}

func closableBy(run store.Run, workflowRunID int64, attempt int) bool {
	return openPullPlan(run) && run.WorkflowRunID == workflowRunID && attempt >= run.WorkflowRunAttempt
}

// planRunKey serializes registering, resolving and closing a pull request plan run.
func planRunKey(repoID int64, sha string, pr int, mode v1.RunMode) string {
	return fmt.Sprintf("run:%d:%s:%d:%s", repoID, sha, pr, mode)
}

type closedPlan struct {
	run    store.Run
	marked []store.RunStack
	status v1.RunStatus
}

// closeUnreportedPlan closes the open plan run a pull request's workflow
// run registered once attempt, an attempt of that workflow run no older
// than the one the run records, ended with conclusion: every stack that
// has not reported becomes unknown, the run carries a warning naming the
// workflow run, and the run fails unless every stack reported a plan. A
// run that never received its stacks fails with the warning alone. When
// the pull request has moved on to another commit, the run is superseded
// instead.
func (s *Service) closeUnreportedPlan(ctx context.Context, repo store.Repo, run store.Run, attempt int, conclusion string) error {
	if !closableBy(run, run.WorkflowRunID, attempt) {
		return nil
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return err
	}
	head, err := s.pullHead(ctx, c, repo, run.PRNumber)
	switch {
	case errors.Is(err, gh.ErrNotFound):
	case err != nil:
		return err
	case head != run.SHA:
		s.supersedeRun(ctx, run, head)
		return nil
	}
	var closed *closedPlan
	err = s.st.InTx(ctx, func(tx *store.Store) error {
		var err error
		closed, err = closePlan(ctx, tx, run, attempt, conclusion)
		return err
	})
	switch {
	case errors.Is(err, store.ErrConflict):
		return nil
	case err != nil:
		return storeErr(err, "close plan run %s", run.ID)
	case closed == nil:
		return nil
	}
	s.log.InfoContext(ctx, "closed a pull request plan run whose workflow run ended", "run_id", run.ID,
		"workflow_run_id", run.WorkflowRunID, "conclusion", conclusion, "status", closed.status)
	changed := make([]uuid.UUID, 0, len(closed.marked))
	for _, rs := range closed.marked {
		s.m.StackFinished(run.Repo, run.Mode, v1.StackUnknown, 0)
		changed = append(changed, rs.StackID)
	}
	if closed.status == v1.RunPlanning {
		if len(changed) == 0 {
			return nil
		}
		return s.render(ctx, run.ID, renderOpts{stacks: changed})
	}
	s.m.RunStatusChanged(closed.run.Repo, closed.status, closed.run.Trigger, closed.run.Mode)
	s.onFinished(ctx, repo, closed.run, closed.status)
	return s.render(ctx, run.ID, renderOpts{allStacks: true})
}

func closePlan(ctx context.Context, tx *store.Store, run store.Run, attempt int, conclusion string) (*closedPlan, error) {
	if err := tx.LockKey(ctx, planRunKey(run.RepoID, run.SHA, run.PRNumber, run.Mode)); err != nil {
		return nil, err
	}
	cur, err := tx.GetRun(ctx, run.ID)
	if err != nil || !closableBy(cur, run.WorkflowRunID, attempt) {
		return nil, err
	}
	rows, err := tx.GetRunStacks(ctx, cur.ID)
	if err != nil {
		return nil, err
	}
	out := &closedPlan{run: cur, status: v1.RunFailed}
	what := "the affected stacks"
	if len(rows) > 0 {
		if out.marked, err = markRowsUnknown(ctx, tx, cur, rows); err != nil {
			return nil, err
		}
		if rows, err = tx.GetRunStacks(ctx, cur.ID); err != nil {
			return nil, err
		}
		out.status = planTarget(rows)
		keys := make([]string, 0, len(out.marked))
		for _, rs := range out.marked {
			keys = append(keys, rs.Key)
		}
		what = "the plan of " + listKeys(keys)
	}
	if len(rows) == 0 || len(out.marked) > 0 {
		if err := tx.AddRunWarning(ctx, cur.ID, unreportedWarning(cur.WorkflowRunID, conclusion, what)); err != nil {
			return nil, err
		}
	}
	if out.status != v1.RunPlanning {
		if _, err := tx.UpdateRunStatus(ctx, cur.ID, out.status, v1.RunPending, v1.RunPlanning); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func unreportedWarning(id int64, conclusion, what string) string {
	if conclusion == "not_found" {
		return fmt.Sprintf("workflow run %d no longer exists and never reported %s", id, what)
	}
	return fmt.Sprintf("workflow run %d ended (%s) without reporting %s", id, conclusion, what)
}

func listKeys(keys []string) string {
	shown := keys[:min(len(keys), unreportedKeysListed)]
	quoted := make([]string, len(shown))
	for i, k := range shown {
		quoted[i] = "`" + k + "`"
	}
	out := strings.Join(quoted, ", ")
	if rest := len(keys) - len(shown); rest > 0 {
		out += fmt.Sprintf(" and %d more", rest)
	}
	return out
}

func (s *Service) closeUnreportedPlans(ctx context.Context, now time.Time) error {
	var errs []error
	repos := map[int64]store.Repo{}
	for _, status := range []v1.RunStatus{v1.RunPending, v1.RunPlanning} {
		runs, next, err := s.st.ListRuns(ctx, store.RunFilter{
			Status: status, Mode: v1.ModePlan, Limit: unreportedPlanPage, Cursor: s.planSweep.get(status),
		})
		if err != nil {
			errs = append(errs, storeErr(err, "%s plan runs", status))
			continue
		}
		for _, run := range runs {
			errs = append(errs, s.sweepPullPlan(ctx, repos, run, now), s.sweepServerPlan(ctx, repos, run, now))
			if ctx.Err() != nil {
				return errors.Join(append(errs, ctx.Err())...)
			}
			s.planSweep.set(status, store.RunCursor(run))
		}
		s.planSweep.set(status, next)
	}
	return errors.Join(errs...)
}

func (s *Service) sweepPullPlan(ctx context.Context, repos map[int64]store.Repo, run store.Run, now time.Time) error {
	if !openPullPlan(run) || run.WorkflowRunID <= 0 || now.Sub(run.CreatedAt) < unreportedPlanAge {
		return nil
	}
	repo, err := s.sweepRepo(ctx, repos, run)
	if err != nil || repo.Suspended {
		return err
	}
	return s.reconcilePullPlan(ctx, repo, run)
}

func (s *Service) sweepRepo(ctx context.Context, repos map[int64]store.Repo, run store.Run) (store.Repo, error) {
	if repo, ok := repos[run.RepoID]; ok {
		return repo, nil
	}
	repo, err := s.st.GetRepo(ctx, run.RepoID)
	if err != nil {
		return store.Repo{}, storeErr(err, "repository of run %s", run.ID)
	}
	repos[run.RepoID] = repo
	return repo, nil
}

func (s *Service) sweepServerPlan(ctx context.Context, repos map[int64]store.Repo, run store.Run, now time.Time) error {
	if run.Trigger == v1.TriggerPullRequest || run.PRNumber <= 0 || now.Sub(run.CreatedAt) < stalledPlanAge {
		return nil
	}
	repo, err := s.sweepRepo(ctx, repos, run)
	if err != nil || repo.Suspended {
		return err
	}
	var dispatches []store.Dispatch
	var marked []store.RunStack
	open := false
	err = s.st.InTx(ctx, func(tx *store.Store) error {
		if err := tx.LockKey(ctx, dispatchKey(run.ID)); err != nil {
			return err
		}
		var err error
		if dispatches, err = tx.ListDispatches(ctx, run.ID); err != nil {
			return storeErr(err, "dispatches of run %s", run.ID)
		}
		if open = slices.ContainsFunc(dispatches, func(d store.Dispatch) bool { return d.CompletedAt == nil }); open {
			return nil
		}
		rows, err := tx.GetRunStacks(ctx, run.ID)
		if err != nil {
			return storeErr(err, "stacks of run %s", run.ID)
		}
		marked, err = markRowsUnknown(ctx, tx, run, rows)
		return err
	})
	if err != nil || open {
		return err
	}
	for range marked {
		s.m.StackFinished(run.Repo, run.Mode, v1.StackUnknown, 0)
	}
	warning := ""
	if len(dispatches) == 0 && len(marked) > 0 {
		warning = undispatchedWarning
	}
	s.log.InfoContext(ctx, "closed a server plan run left without an open dispatch", "run_id", run.ID, "dispatches", len(dispatches), "marked", len(marked))
	return s.settleUnknown(ctx, run, marked, warning)
}

func (s *Service) reconcilePullPlan(ctx context.Context, repo store.Repo, run store.Run) error {
	c, err := s.client(ctx, repo)
	if err != nil {
		return err
	}
	wr, err := c.GetWorkflowRun(ctx, repo.FullName, run.WorkflowRunID)
	if errors.Is(err, gh.ErrNotFound) {
		return s.closeUnreportedPlan(ctx, repo, run, run.WorkflowRunAttempt, "not_found")
	}
	if err != nil {
		return fmt.Errorf("runs: workflow run %d: %w", run.WorkflowRunID, err)
	}
	if wr.Status != gh.RunStatusCompleted {
		return nil
	}
	return s.closeUnreportedPlan(ctx, repo, run, wr.RunAttempt, firstNonEmpty(wr.Conclusion, "unknown"))
}
