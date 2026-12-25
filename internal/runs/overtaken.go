package runs

import (
	"context"
	"errors"
	"fmt"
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

// OvertakenPlansJob is the payload of JobOvertakenPlans: refresh the plans
// of other pull requests that run RunID's apply of StackID made stale.
type OvertakenPlansJob struct {
	RunID   string `json:"run_id"`
	StackID string `json:"stack_id"`
}

// overtakenPlans returns, by stack key, the newest successful apply by a
// run outside pull request pr that finished after the plan of a planned
// stack of rows started: the row's started_at, or its run's creation when
// it has none. A propagated or applied-only stack with an empty plan is
// left out, since its saved plan is never applied; an empty plan that only
// apply.skip_empty_plans skips is kept, since it alone shows that the
// stack needs no apply.
func overtakenPlans(ctx context.Context, db *store.Store, pr int, runs []store.Run, rows []store.RunStack) (map[string]store.StackApply, error) {
	created := make(map[uuid.UUID]time.Time, len(runs))
	for _, r := range runs {
		created[r.ID] = r.CreatedAt
	}
	var candidates []store.RunStack
	for _, rs := range rows {
		if rs.Status == v1.StackPlanned && !noopCandidate(rs.Reasons, rs.Summary, rs.HasChanges, false) {
			candidates = append(candidates, rs)
		}
	}
	out := map[string]store.StackApply{}
	if len(candidates) == 0 {
		return out, nil
	}
	ids := make([]uuid.UUID, len(candidates))
	for i, rs := range candidates {
		ids[i] = rs.StackID
	}
	applies, err := db.LatestApplies(ctx, ids, pr)
	if err != nil {
		return nil, storeErr(err, "latest applies of the planned stacks")
	}
	for _, rs := range candidates {
		a, ok := applies[rs.StackID]
		if !ok {
			continue
		}
		started := created[rs.RunID]
		if rs.StartedAt != nil {
			started = *rs.StartedAt
		}
		if a.FinishedAt.After(started) {
			out[rs.Key] = a
		}
	}
	return out, nil
}

func (v planView) overtaken(ctx context.Context, db *store.Store, pr int) (map[string]store.StackApply, error) {
	rows := make([]store.RunStack, 0, len(v.stored))
	for _, rs := range v.stored {
		rows = append(rows, rs)
	}
	return overtakenPlans(ctx, db, pr, v.runs, rows)
}

func overtakenReport(m map[string]store.StackApply) []report.Overtaken {
	if len(m) == 0 {
		return nil
	}
	out := make([]report.Overtaken, 0, len(m))
	for key, a := range m {
		out = append(out, report.Overtaken{StackKey: key, RunID: a.RunID.String(), PRNumber: a.PRNumber, AppliedAt: a.FinishedAt})
	}
	slices.SortFunc(out, func(a, b report.Overtaken) int { return strings.Compare(a.StackKey, b.StackKey) })
	return out
}

func overtakenFailures(keys []string, overtaken map[string]store.StackApply, merged bool) []report.GateFailure {
	type applyAt struct {
		run uuid.UUID
		at  time.Time
	}
	byApply := map[applyAt][]string{}
	var order []applyAt
	for _, key := range keys {
		a, ok := overtaken[key]
		if !ok {
			continue
		}
		k := applyAt{a.RunID, a.FinishedAt.UTC().Truncate(time.Minute)}
		if _, seen := byApply[k]; !seen {
			order = append(order, k)
		}
		byApply[k] = append(byApply[k], key)
	}
	out := make([]report.GateFailure, 0, len(order))
	for _, k := range order {
		stacks := byApply[k]
		a := overtaken[stacks[0]]
		by := "a manual run"
		if a.PRNumber > 0 {
			by = fmt.Sprintf("#%d", a.PRNumber)
		}
		out = append(out, report.GateFailure{Layer: report.LayerPlans, Stacks: stacks,
			Reason: fmt.Sprintf("applied by %s (run %s) at %s, after this plan started, so the saved plan no longer matches the state; %s",
				by, a.RunID, a.FinishedAt.UTC().Format("2006-01-02 15:04 UTC"), overtakenRecovery(stacks, merged))})
	}
	return out
}

func overtakenRecovery(stacks []string, merged bool) string {
	if merged {
		return "the pull request is merged and cannot be planned again, so apply its change with a manual run from an up-to-date checkout of the default branch, which plans afresh: `stackorder apply --local --stack <stack>` for each stack it changed"
	}
	cmd, named := report.ReplanCommand(stacks)
	if !named {
		return "comment `" + cmd + "` to plan every stack again, after updating the branch from the default branch if it does not contain that change"
	}
	return "comment `" + cmd + "` to plan again, after updating the branch from the default branch if it does not contain that change"
}

func (s *Service) flagOvertakenPlans(ctx context.Context, run store.Run, stackID uuid.UUID) {
	plans, err := s.st.PlansOvertakenBy(ctx, run.ID, stackID)
	if err != nil {
		s.log.WarnContext(ctx, "find plans overtaken by an apply", "run_id", run.ID, "stack_id", stackID, "error", err)
		return
	}
	if len(plans) == 0 {
		return
	}
	job := OvertakenPlansJob{RunID: run.ID.String(), StackID: stackID.String()}
	err = s.later(ctx, JobOvertakenPlans, job, "overtaken:"+job.RunID+":"+job.StackID,
		func(ctx context.Context) error { return s.RefreshOvertakenPlans(ctx, job) })
	if err != nil {
		s.log.WarnContext(ctx, "flag plans overtaken by an apply", "run_id", run.ID, "stack_id", stackID, "error", err)
	}
}

// RefreshOvertakenPlans renders again the plan checks and sticky comment
// of each open pull request whose current plan of the stack job.StackID
// the apply of job.RunID made stale, so that they ask for a new plan
// before anyone requests an apply. Pull requests that are closed, or whose
// head moved past the plan, are left alone.
func (s *Service) RefreshOvertakenPlans(ctx context.Context, job OvertakenPlansJob) error {
	runID, err := uuid.Parse(job.RunID)
	if err != nil {
		return principal.Wrap(principal.ErrInvalid, "%s job: run_id %q is not a run id", JobOvertakenPlans, job.RunID)
	}
	stackID, err := uuid.Parse(job.StackID)
	if err != nil {
		return principal.Wrap(principal.ErrInvalid, "%s job: stack_id %q is not a stack id", JobOvertakenPlans, job.StackID)
	}
	run, err := s.st.GetRun(ctx, runID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return storeErr(err, "run %s", runID)
	}
	plans, err := s.st.PlansOvertakenBy(ctx, runID, stackID)
	if err != nil {
		return storeErr(err, "plans overtaken by run %s", runID)
	}
	if len(plans) == 0 {
		return nil
	}
	repo, err := s.st.GetRepo(ctx, run.RepoID)
	if err != nil {
		return storeErr(err, "repository of run %s", runID)
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range plans {
		pull, err := c.GetPull(ctx, repo.FullName, p.PRNumber)
		switch {
		case errors.Is(err, gh.ErrNotFound):
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("runs: pull request %s#%d: %w", repo.FullName, p.PRNumber, err))
			continue
		}
		if pull.State != gh.IssueOpen || pull.Merged || pull.HeadSHA != p.SHA {
			continue
		}
		if err := s.render(ctx, p.RunID, renderOpts{stacks: []uuid.UUID{stackID}, heldOnly: true}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func heldPlanStacks(ctx context.Context, db *store.Store, run store.Run, stacks []uuid.UUID) ([]uuid.UUID, error) {
	view, err := planViewAt(ctx, db, run.RepoID, run.PRNumber, run.SHA)
	if err != nil {
		return nil, err
	}
	var held []uuid.UUID
	for _, rs := range view.stored {
		if rs.RunID == run.ID && slices.Contains(stacks, rs.StackID) {
			held = append(held, rs.StackID)
		}
	}
	return held, nil
}
