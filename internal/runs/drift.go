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
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

const hourSlot = "2006010215"

const (
	driftSkipLocked  = "locked"
	driftSkipApplied = "applied"
	driftSkipFrozen  = "frozen"
)

// ScheduleDrift fans a repository's drift check out into one JobDrift per
// stack of its current graph, spread evenly across the next hour. The
// dedupe key carries the hour, so scheduling twice in an hour enqueues
// nothing new. A suspended or archived repository, one without
// drift.schedule, or one a freeze with include_drift covers, is skipped.
func (s *Service) ScheduleDrift(ctx context.Context, repoID int64, enqueue func(ctx context.Context, kind string, payload any, runAfter time.Time, dedupeKey string) error) error {
	repo, err := s.st.GetRepo(ctx, repoID)
	if err != nil {
		return storeErr(err, "repository %d", repoID)
	}
	if repo.Suspended || repo.Archived || repoConfig(repo).Drift.Schedule == "" {
		return nil
	}
	if frozen, err := s.driftFrozen(ctx, repo.ID, s.now()); err != nil || frozen {
		return err
	}
	g, _, err := s.currentGraph(ctx, repoID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return storeErr(err, "graph of %s", repo.FullName)
	}
	live, err := s.st.ListStacks(ctx, repoID, false)
	if err != nil {
		return storeErr(err, "stacks of %s", repo.FullName)
	}
	inGraph := map[string]bool{}
	for _, st := range g.Stacks {
		if !st.External {
			inGraph[st.Key] = true
		}
	}
	var stacks []store.Stack
	for _, st := range live {
		if inGraph[st.Key] {
			stacks = append(stacks, st)
		}
	}
	now := s.now()
	slot := now.Format(hourSlot)
	for i, st := range stacks {
		at := now.Add(time.Duration(i) * time.Hour / time.Duration(len(stacks)))
		key := fmt.Sprintf("drift:%s:%s", st.ID, slot)
		if err := enqueue(ctx, JobDrift, DriftJob{RepoID: repoID, StackID: st.ID.String()}, at, key); err != nil {
			return fmt.Errorf("runs: schedule drift of %s: %w", st.Key, err)
		}
	}
	return nil
}

// RunDriftStack dispatches a drift check of one stack on the head of the
// default branch, reusing the drift run it already created this hour. A
// locked stack is skipped, here and again right before the dispatch is
// sent: what is deployed may come from an apply the default branch does
// not have yet, and a drift job queued behind the stack's apply job in
// the same concurrency group would replace it. Nothing is dispatched to a
// suspended or archived repository, nor to one a freeze with include_drift
// covers.
func (s *Service) RunDriftStack(ctx context.Context, repoID int64, stackID string) error {
	id, err := uuid.Parse(stackID)
	if err != nil {
		return fmt.Errorf("runs: drift of stack %q: %w", stackID, err)
	}
	repo, err := s.st.GetRepo(ctx, repoID)
	if err != nil {
		return storeErr(err, "repository %d", repoID)
	}
	if repo.Suspended || repo.Archived {
		return nil
	}
	if frozen, err := s.driftFrozen(ctx, repo.ID, s.now()); err != nil || frozen {
		if frozen {
			s.m.DriftCheckSkipped(driftSkipFrozen)
		}
		return err
	}
	stack, err := s.st.GetStack(ctx, id)
	if err != nil {
		return storeErr(err, "stack %s", stackID)
	}
	if stack.RepoID != repoID || stack.RemovedAt != nil {
		return nil
	}
	lock, err := s.st.GetLock(ctx, stack.ID)
	if err == nil {
		s.driftSkipped(ctx, repo, stack.Key, driftSkipLocked, "lock_run_id", lock.RunID, "pr", lock.PRNumber)
		return nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return storeErr(err, "lock of %s", stack.Key)
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return err
	}
	head, err := c.GetRef(ctx, repo.FullName, "heads/"+repo.DefaultBranch)
	if err != nil {
		return fmt.Errorf("runs: head of %s: %w", repo.FullName, err)
	}
	graphID, err := s.currentGraphID(ctx, repoID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return storeErr(err, "graph of %s", repo.FullName)
	}
	now := s.now()
	hour := now.Truncate(time.Hour)
	var (
		run     store.Run
		created bool
	)
	err = s.st.InTx(ctx, func(tx *store.Store) error {
		created = false
		if err := tx.LockKey(ctx, "drift:"+stack.ID.String()+":"+now.Format(hourSlot)); err != nil {
			return err
		}
		existing, err := tx.FindRunForStack(ctx, repoID, stack.ID, v1.ModeDrift, hour)
		if err == nil {
			run = existing
			return nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		run, err = tx.CreateRun(ctx, store.CreateRunParams{
			RepoID: repoID, SHA: head, Trigger: v1.TriggerSchedule, Mode: v1.ModeDrift,
			Status: v1.RunPending, RequestedBy: schedulerActor,
		})
		if err != nil {
			return err
		}
		created = true
		if err := tx.UpsertRunStacks(ctx, run.ID, []store.RunStack{{
			StackID: stack.ID, Mode: v1.ModeDrift, Status: v1.StackPending, Environment: stack.Environment,
		}}); err != nil {
			return err
		}
		if graphID != uuid.Nil {
			return tx.SetRunGraph(ctx, run.ID, graphID, 1, nil)
		}
		return nil
	})
	if err != nil {
		return storeErr(err, "drift run of %s", stack.Key)
	}
	if created {
		s.m.RunCreated(run.Repo, run.Trigger, run.Mode)
	}
	return s.dispatchWave(ctx, run.ID, 0)
}

// recordDriftResult records a successful drift result as drift unless the
// stack is locked or an apply of it finished after the drift run was
// created, as the plan may then compare the default branch with what an
// apply deployed rather than with drift. A skipped result leaves the
// stack's drift observation and drift issue as they were.
func (s *Service) recordDriftResult(ctx context.Context, repo store.Repo, run store.Run, stack store.Stack, res v1.StackResult) error {
	lock, err := s.st.GetLock(ctx, stack.ID)
	if err == nil {
		s.driftSkipped(ctx, repo, stack.Key, driftSkipLocked, "run_id", run.ID, "lock_run_id", lock.RunID, "pr", lock.PRNumber)
		return nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return storeErr(err, "lock of %s", stack.Key)
	}
	applied, err := s.st.AppliedSinceRun(ctx, stack.ID, run.ID)
	if err != nil {
		return storeErr(err, "applies of %s", stack.Key)
	}
	if applied {
		s.driftSkipped(ctx, repo, stack.Key, driftSkipApplied, "run_id", run.ID)
		return nil
	}
	return s.recordDrift(ctx, repo, run, stack, res)
}

// skipLockedDrift marks skipped the pending stacks of an unsent drift
// dispatch that hold a lock, right before the dispatch is sent or resent,
// so a drift job never joins the concurrency group of a stack an apply may
// be waiting in, and returns the stacks still to send. A stack an earlier
// attempt skipped is never sent, and a dispatch left with no stack to send
// is completed once its run has advanced, so Reconcile retries a run that
// could not advance.
func (s *Service) skipLockedDrift(ctx context.Context, repo store.Repo, run store.Run, d store.Dispatch, carried []store.RunStack) ([]store.RunStack, error) {
	var send []store.RunStack
	skipped := v1.StackSkipped
	for _, rs := range carried {
		if rs.Status == v1.StackSkipped {
			continue
		}
		if rs.Status != v1.StackPending {
			send = append(send, rs)
			continue
		}
		lock, err := s.st.GetLock(ctx, rs.StackID)
		if errors.Is(err, store.ErrNotFound) {
			send = append(send, rs)
			continue
		}
		if err != nil {
			return nil, storeErr(err, "lock of %s", rs.Key)
		}
		_, err = s.st.UpdateRunStack(ctx, run.ID, rs.StackID, store.RunStackPatch{
			Status: &skipped, IfStatus: []v1.StackStatus{v1.StackPending},
		})
		switch {
		case errors.Is(err, store.ErrConflict):
			cur, err := s.st.GetRunStack(ctx, run.ID, rs.StackID)
			if err != nil {
				return nil, storeErr(err, "drift of %s", rs.Key)
			}
			if cur.Status != v1.StackSkipped {
				send = append(send, cur)
			}
			continue
		case err != nil:
			return nil, storeErr(err, "skip drift of %s", rs.Key)
		}
		s.m.StackFinished(run.Repo, run.Mode, v1.StackSkipped, 0)
		s.driftSkipped(ctx, repo, rs.Key, driftSkipLocked, "run_id", run.ID, "lock_run_id", lock.RunID, "pr", lock.PRNumber)
	}
	if len(send) > 0 {
		return send, nil
	}
	if err := s.advance(ctx, run.ID); err != nil {
		return nil, err
	}
	if _, err := s.st.CompleteDispatch(ctx, d.ID, driftSkipLocked); err != nil {
		return nil, storeErr(err, "complete dispatch %s", d.ID)
	}
	return nil, nil
}

func (s *Service) driftFrozen(ctx context.Context, repoID int64, at time.Time) (bool, error) {
	f, err := s.st.ActiveDriftFreeze(ctx, repoID, at)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, storeErr(err, "drift freeze of repository %d", repoID)
	}
	s.log.InfoContext(ctx, "skip drift while applies and drift are frozen", "repo_id", repoID, "freeze_id", f.ID)
	return true, nil
}

func (s *Service) driftSkipped(ctx context.Context, repo store.Repo, key, reason string, attrs ...any) {
	s.m.DriftCheckSkipped(reason)
	s.log.InfoContext(ctx, "skip drift of a stack Stackorder applied",
		append([]any{"repo", repo.FullName, "stack", key, "reason", reason}, attrs...)...)
}

func (s *Service) recordDrift(ctx context.Context, repo store.Repo, run store.Run, stack store.Stack, res v1.StackResult) error {
	d, err := s.st.RecordDrift(ctx, store.Drift{StackID: stack.ID, RunID: &run.ID, Drifted: res.HasChanges, Summary: res.Summary})
	if err != nil {
		return storeErr(err, "record drift of %s", stack.Key)
	}
	s.refreshDriftGauge(ctx)
	if !repoConfig(repo).Drift.OpenIssue || stack.RemovedAt != nil {
		return nil
	}
	if err := s.syncDriftIssue(ctx, repo, stack, d); err != nil {
		s.log.WarnContext(ctx, "update drift issue", "repo", repo.FullName, "stack", stack.Key, "error", err)
	}
	s.closeIfRemovedDuringSync(ctx, repo, stack, d)
	return nil
}

func (s *Service) closeIfRemovedDuringSync(ctx context.Context, repo store.Repo, stack store.Stack, d store.Drift) {
	cur, err := s.st.GetStack(ctx, stack.ID)
	if err != nil {
		s.log.WarnContext(ctx, "recheck removal of drifted stack", "repo", repo.FullName, "stack", stack.Key, "error", err)
		return
	}
	if cur.RemovedAt == nil {
		return
	}
	job := CloseDriftIssueJob{RepoID: repo.ID, StackID: stack.ID.String(), RemovedAt: *cur.RemovedAt}
	err = s.later(ctx, JobCloseDriftIssue, job, "drift-removed:"+stack.ID.String()+":drift:"+d.ID.String(),
		func(ctx context.Context) error { return s.CloseRemovedDriftIssue(ctx, job) })
	if err != nil {
		s.log.WarnContext(ctx, "close drift issue of removed stack", "repo", repo.FullName, "stack", stack.Key, "error", err)
	}
}

func (s *Service) syncDriftIssue(ctx context.Context, repo store.Repo, stack store.Stack, d store.Drift) error {
	c, err := s.client(ctx, repo)
	if err != nil {
		return err
	}
	detail := stack.Detail()
	if last, err := s.st.LatestRunStackForStack(ctx, stack.ID, v1.ModeApply, v1.StackApplied); err == nil {
		ref := last.ToV1()
		detail.LastApply = &ref
	}
	opts := report.Options{
		BaseURL: s.cfg.BaseURL, RepoURL: repoWebURL(repo),
		ApplyOnMerge: repoConfig(repo).Apply.Mode == v1.ApplyOnMerge,
	}
	title, body := report.DriftIssue(detail, d.ToV1(), opts)
	tracked, err := s.trackedDriftIssue(ctx, c, repo, stack, d)
	if err != nil {
		return err
	}
	if d.Drifted && tracked != nil {
		return s.updateDriftIssue(ctx, c, repo, d, tracked, body)
	}
	issues, err := c.ListIssues(ctx, repo.FullName, []string{driftLabel}, gh.IssueOpen)
	if err != nil {
		return fmt.Errorf("runs: drift issues of %s: %w", repo.FullName, err)
	}
	var titled []gh.Issue
	for _, is := range issues {
		if is.Title == title && (tracked == nil || is.Number != tracked.Number) {
			titled = append(titled, is)
		}
	}
	if tracked == nil && len(titled) > 0 {
		tracked, titled = &titled[0], titled[1:]
	}
	switch {
	case d.Drifted && tracked != nil:
		return s.updateDriftIssue(ctx, c, repo, d, tracked, body)
	case d.Drifted:
		is, err := c.CreateIssue(ctx, repo.FullName, gh.IssueParams{Title: title, Body: body, Labels: []string{driftLabel}})
		if err != nil {
			return fmt.Errorf("runs: open drift issue for %s: %w", stack.Key, err)
		}
		return s.st.SetDriftIssue(ctx, d.ID, is.Number)
	case tracked != nil:
		var errs []error
		for i, is := range append([]gh.Issue{*tracked}, titled...) {
			errs = append(errs, s.resolveDriftIssue(ctx, c, repo, d, is.Number, body, i == 0))
		}
		return errors.Join(errs...)
	}
	return nil
}

// trackedDriftIssue returns the issue a previous observation of the stack
// recorded while it is still open, whatever its title and labels now, or
// nil when there is none or it was closed, deleted or transferred.
func (s *Service) trackedDriftIssue(ctx context.Context, c *gh.Client, repo store.Repo, stack store.Stack, d store.Drift) (*gh.Issue, error) {
	prev, err := s.st.PreviousDriftIssue(ctx, d)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, storeErr(err, "drift issue of %s", stack.Key)
	}
	is, err := c.GetIssue(ctx, repo.FullName, prev.IssueNumber)
	if issueGone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("runs: drift issue #%d of %s: %w", prev.IssueNumber, repo.FullName, err)
	}
	if is.State != gh.IssueOpen || is.PullRequest != nil || is.Number != prev.IssueNumber || !is.InRepo(repo.FullName) {
		return nil, nil
	}
	return is, nil
}

func (s *Service) updateDriftIssue(ctx context.Context, c *gh.Client, repo store.Repo, d store.Drift, is *gh.Issue, body string) error {
	if is.Body != body {
		if _, err := c.UpdateIssue(ctx, repo.FullName, is.Number, gh.IssueParams{Body: body}); err != nil {
			return fmt.Errorf("runs: update drift issue #%d: %w", is.Number, err)
		}
	}
	return s.st.SetDriftIssue(ctx, d.ID, is.Number)
}

func (s *Service) resolveDriftIssue(ctx context.Context, c *gh.Client, repo store.Repo, d store.Drift, n int, body string, record bool) error {
	if _, err := c.UpdateIssue(ctx, repo.FullName, n, gh.IssueParams{State: gh.IssueClosed}); err != nil {
		return fmt.Errorf("runs: close drift issue #%d: %w", n, err)
	}
	if record {
		if err := s.st.SetDriftIssue(ctx, d.ID, n); err != nil {
			return err
		}
	}
	if _, err := c.CreateIssueComment(ctx, repo.FullName, n, body); err != nil {
		return fmt.Errorf("runs: comment on drift issue #%d: %w", n, err)
	}
	return nil
}

func (s *Service) defaultGraphChanged(ctx context.Context, repo store.Repo, sha string, change store.DefaultGraphChange) {
	if len(change.Removed) == 0 && len(change.Restored) == 0 {
		return
	}
	s.refreshDriftGauge(ctx)
	if err := s.refreshRemovedGauge(ctx); err != nil {
		s.log.WarnContext(ctx, "count removed stacks with resources", "error", err)
	}
	for _, id := range change.Removed {
		job := CloseDriftIssueJob{RepoID: repo.ID, StackID: id.String(), SHA: sha, RemovedAt: change.RemovedAt}
		key := fmt.Sprintf("drift-removed:%s:%s:%d", id, sha, change.RemovedAt.UnixMicro())
		err := s.later(ctx, JobCloseDriftIssue, job, key,
			func(ctx context.Context) error { return s.CloseRemovedDriftIssue(ctx, job) })
		if err != nil {
			s.log.WarnContext(ctx, "close drift issue of removed stack", "repo", repo.FullName, "stack_id", id.String(), "error", err)
		}
	}
}

// CloseRemovedDriftIssue closes the drift issue Stackorder opened for a
// stack that commit job.SHA removed from the default branch at
// job.RemovedAt, commenting why. It acts only while the stack is still
// removed by that same removal and has a drift observation that names an
// issue. It closes that issue if the newest such observation found drift
// and the issue is still open with the drift label and title, then every
// other open issue with them, so an issue a person closed or repurposed,
// or one a clean drift check already closed, is left alone.
// drift.open_issue is not consulted, because the issue was opened by
// Stackorder. A GitHub refusal, such as a missing Issues permission, is
// logged rather than retried, issue by issue.
func (s *Service) CloseRemovedDriftIssue(ctx context.Context, job CloseDriftIssueJob) error {
	id, err := uuid.Parse(job.StackID)
	if err != nil {
		return principal.Wrap(principal.ErrInvalid, "close drift issue of stack %q: %v", job.StackID, err)
	}
	repo, err := s.st.GetRepo(ctx, job.RepoID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return storeErr(err, "repository %d", job.RepoID)
	}
	if repo.Suspended {
		return nil
	}
	stack, err := s.st.GetStack(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return storeErr(err, "stack %s", job.StackID)
	}
	if stack.RepoID != repo.ID || stack.RemovedAt == nil || !stack.RemovedAt.Equal(job.RemovedAt) {
		return nil
	}
	d, err := s.st.LatestDriftIssue(ctx, stack.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return storeErr(err, "drift issue of %s", stack.Key)
	}
	return s.closeDriftIssues(ctx, repo, stack, d, job)
}

var errStackRestored = errors.New("runs: stack restored to the default branch")

func (s *Service) closeDriftIssues(ctx context.Context, repo store.Repo, stack store.Stack, d store.Drift, job CloseDriftIssueJob) error {
	var errs []error
	keep := func(number int, err error) bool {
		switch {
		case errors.Is(err, errStackRestored):
			return false
		case permanentGitHubError(err):
			s.log.WarnContext(ctx, "close drift issue of removed stack", "repo", repo.FullName, "stack", stack.Key, "issue", number, "error", err)
		case err != nil:
			errs = append(errs, err)
		}
		return true
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		keep(d.IssueNumber, err)
		return errors.Join(errs...)
	}
	body := report.DriftRemovedComment(repo.FullName, stack.Key, job.SHA, report.Options{BaseURL: s.cfg.BaseURL, RepoURL: repoWebURL(repo)})
	if d.Drifted && !keep(d.IssueNumber, s.closeOpenDriftIssue(ctx, c, repo, stack, job, d.IssueNumber, body)) {
		return errors.Join(errs...)
	}
	issues, err := c.ListIssues(ctx, repo.FullName, []string{driftLabel}, gh.IssueOpen)
	if err != nil {
		keep(0, fmt.Errorf("runs: drift issues of %s: %w", repo.FullName, err))
		return errors.Join(errs...)
	}
	for _, is := range issues {
		if is.Number == d.IssueNumber || !isDriftIssue(&is, stack) {
			continue
		}
		if !keep(is.Number, s.closeOpenDriftIssue(ctx, c, repo, stack, job, is.Number, body)) {
			break
		}
	}
	return errors.Join(errs...)
}

func (s *Service) closeOpenDriftIssue(ctx context.Context, c *gh.Client, repo store.Repo, stack store.Stack, job CloseDriftIssueJob, number int, body string) error {
	is, err := c.GetIssue(ctx, repo.FullName, number)
	if issueGone(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("runs: drift issue #%d of %s: %w", number, repo.FullName, err)
	}
	if is.State != gh.IssueOpen || is.PullRequest != nil || is.Number != number || !is.InRepo(repo.FullName) || !isDriftIssue(is, stack) {
		return nil
	}
	cur, err := s.st.GetStack(ctx, stack.ID)
	if err != nil {
		return storeErr(err, "stack %s", stack.Key)
	}
	if cur.RemovedAt == nil || !cur.RemovedAt.Equal(job.RemovedAt) {
		return errStackRestored
	}
	return closeRemovedDriftIssue(ctx, c, repo, number, body)
}

func closeRemovedDriftIssue(ctx context.Context, c *gh.Client, repo store.Repo, number int, body string) error {
	if _, err := c.UpsertStickyComment(ctx, repo.FullName, number, report.DriftRemovedMarker, body); err != nil {
		return fmt.Errorf("runs: comment on drift issue #%d: %w", number, err)
	}
	if _, err := c.UpdateIssue(ctx, repo.FullName, number, gh.IssueParams{State: gh.IssueClosed}); err != nil {
		return fmt.Errorf("runs: close drift issue #%d: %w", number, err)
	}
	return nil
}

func issueGone(err error) bool {
	var apiErr *gh.APIError
	return errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound || apiErr.Status == http.StatusGone)
}

func isDriftIssue(is *gh.Issue, stack store.Stack) bool {
	labelled := slices.ContainsFunc(is.Labels, func(l string) bool { return strings.EqualFold(l, driftLabel) })
	return labelled && is.Title == report.DriftIssueTitle(stack.Key)
}
