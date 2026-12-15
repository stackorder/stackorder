package runs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/store"
)

const (
	unreportedKeysListed = 10
	unreportedPlanPage   = 500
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

// closeUnreportedPlan closes the open plan run a pull request's workflow
// run registered once attempt, an attempt of that workflow run no older
// than the one the run records, ended with conclusion: every stack that
// has not reported becomes unknown, the run carries a warning naming the
// workflow run, and the run fails unless every stack reported a plan. A
// run that never received its stacks fails with the warning alone. When
// the pull request has moved on to another commit, the run is superseded
// instead.
func (s *Service) closeUnreportedPlan(ctx context.Context, repo store.Repo, run store.Run, attempt int, conclusion string) error {
	if !openPullPlan(run) || attempt < run.WorkflowRunAttempt {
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
		s.supersede(ctx, repo, run.PRNumber, head)
		return nil
	}
	rows, err := s.st.GetRunStacks(ctx, run.ID)
	if err != nil {
		return storeErr(err, "stacks of run %s", run.ID)
	}
	s.log.InfoContext(ctx, "closing a pull request plan run whose workflow run ended", "run_id", run.ID,
		"workflow_run_id", run.WorkflowRunID, "conclusion", conclusion)
	if len(rows) == 0 {
		return s.failUnresolvedPlan(ctx, run, conclusion)
	}
	marked, err := s.markUnknown(ctx, run, rows)
	if err != nil {
		return err
	}
	warning := ""
	if len(marked) > 0 {
		keys := make([]string, 0, len(marked))
		for _, rs := range marked {
			keys = append(keys, rs.Key)
		}
		warning = unreportedWarning(run.WorkflowRunID, conclusion, "the plan of "+listKeys(keys))
	}
	return s.settleUnknown(ctx, run, marked, warning)
}

func (s *Service) failUnresolvedPlan(ctx context.Context, run store.Run, conclusion string) error {
	moved, err := s.transition(ctx, run, v1.RunFailed, v1.RunPending, v1.RunPlanning)
	if err != nil || !moved {
		return err
	}
	if err := s.st.AddRunWarning(ctx, run.ID, unreportedWarning(run.WorkflowRunID, conclusion, "the affected stacks")); err != nil {
		return storeErr(err, "record warning on run %s", run.ID)
	}
	return s.render(ctx, run.ID, renderOpts{allStacks: true})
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
		s.planSweep.set(status, next)
		for _, run := range runs {
			if !openPullPlan(run) || run.WorkflowRunID <= 0 || now.Sub(run.CreatedAt) < unreportedPlanAge {
				continue
			}
			if ctx.Err() != nil {
				return errors.Join(append(errs, ctx.Err())...)
			}
			repo, ok := repos[run.RepoID]
			if !ok {
				if repo, err = s.st.GetRepo(ctx, run.RepoID); err != nil {
					errs = append(errs, storeErr(err, "repository of run %s", run.ID))
					continue
				}
				repos[run.RepoID] = repo
			}
			if repo.Suspended {
				continue
			}
			errs = append(errs, s.reconcilePullPlan(ctx, repo, run))
		}
	}
	return errors.Join(errs...)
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
