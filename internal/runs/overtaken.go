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
	"github.com/stackorder/stackorder/internal/command"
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
// it has none. A stack the apply would mark noop is left out, since its
// saved plan is never applied.
func overtakenPlans(ctx context.Context, db *store.Store, pr int, runs []store.Run, rows []store.RunStack) (map[string]store.StackApply, error) {
	created := make(map[uuid.UUID]time.Time, len(runs))
	for _, r := range runs {
		created[r.ID] = r.CreatedAt
	}
	var candidates []store.RunStack
	for _, rs := range rows {
		if rs.Status == v1.StackPlanned && !noopCandidate(rs.Reasons, rs.Summary, rs.HasChanges) {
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

// overtakenFailures refuses the stacks of keys that another apply
// overtook, one failure per overtaking run. While the pull request is open
// each failure says how to plan again. Once it is merged, merged is true,
// and a first failure lists unapplied, the stacks an on_merge apply leaves
// unapplied, in apply order, with the manual run that applies each.
func overtakenFailures(keys []string, overtaken map[string]store.StackApply, merged bool, unapplied []string) []report.GateFailure {
	byRun := map[uuid.UUID][]string{}
	var order []uuid.UUID
	for _, key := range keys {
		a, ok := overtaken[key]
		if !ok {
			continue
		}
		if _, seen := byRun[a.RunID]; !seen {
			order = append(order, a.RunID)
		}
		byRun[a.RunID] = append(byRun[a.RunID], key)
	}
	out := make([]report.GateFailure, 0, len(order)+1)
	if merged && len(order) > 0 && len(unapplied) > 0 {
		out = append(out, report.GateFailure{Layer: report.LayerPlans, Stacks: unapplied,
			Reason: "the pull request is merged and cannot be planned again, so the merge applied none of these stacks. " +
				"Apply each, in this order, with a manual run from an up-to-date checkout of the default branch, which plans afresh: " +
				"`stackorder apply --local --stack <stack>`. If this list is cut short, the `" + report.CheckPlan + "` check lists every stack by wave"})
	}
	for _, id := range order {
		stacks := byRun[id]
		a := overtaken[stacks[0]]
		by := "a manual run"
		if a.PRNumber > 0 {
			by = fmt.Sprintf("#%d", a.PRNumber)
		}
		reason := fmt.Sprintf("applied by %s (run %s) at %s, after this plan started, so the saved plan no longer matches the state",
			by, a.RunID, a.FinishedAt.UTC().Format("2006-01-02 15:04 UTC"))
		if !merged {
			reason += "; " + replanAdvice(stacks)
		}
		out = append(out, report.GateFailure{Layer: report.LayerPlans, Stacks: stacks, Reason: reason})
	}
	return out
}

const maxReplanCommand = 400

func replanAdvice(stacks []string) string {
	cmd := command.Command{Verb: command.Plan, Stacks: stacks}.String()
	if len(cmd) > maxReplanCommand || slices.ContainsFunc(stacks, func(k string) bool { return !plainKey(k) }) {
		return "comment `" + command.Command{Verb: command.Plan}.String() + "` to plan every stack again, after updating the branch from the default branch if it does not contain that change"
	}
	return "comment `" + cmd + "` to plan again, after updating the branch from the default branch if it does not contain that change"
}

func plainKey(key string) bool {
	if key == "" {
		return false
	}
	for _, r := range key {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("._/:-", r):
		default:
			return false
		}
	}
	return true
}

// applyOrder returns the stacks of keys that an apply of view would not
// mark noop, by wave and then in the view's order.
func applyOrder(view planView, keys []string, waves map[string]int) []string {
	var out []string
	for _, key := range view.keys() {
		rs, ok := view.stored[key]
		if !ok || !slices.Contains(keys, key) || noopCandidate(rs.Reasons, rs.Summary, rs.HasChanges) {
			continue
		}
		out = append(out, key)
	}
	slices.SortStableFunc(out, func(a, b string) int { return waves[a] - waves[b] })
	return out
}

func (s *Service) unappliedOrder(ctx context.Context, view planView, keys []string) ([]string, error) {
	var waves map[string]int
	if id, ok := view.graphID(); ok {
		g, err := s.st.GetGraphByID(ctx, id)
		if err != nil {
			return nil, storeErr(err, "graph %s", id)
		}
		waves = subsetWaves(g, view.keys(), keys)
	}
	return applyOrder(view, keys, waves), nil
}

func (s *Service) flagOvertakenPlans(ctx context.Context, run store.Run, rs store.RunStack) error {
	if run.Mode != v1.ModeApply || rs.Status != v1.StackApplied {
		return nil
	}
	plans, err := s.st.PlansOvertakenBy(ctx, run.ID, rs.StackID)
	if err != nil {
		return storeErr(err, "plans overtaken by run %s", run.ID)
	}
	if len(plans) == 0 {
		return nil
	}
	job := OvertakenPlansJob{RunID: run.ID.String(), StackID: rs.StackID.String()}
	return s.later(ctx, JobOvertakenPlans, job, "overtaken:"+job.RunID+":"+job.StackID,
		func(ctx context.Context) error { return s.RefreshOvertakenPlans(ctx, job) })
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
		current, err := s.currentPlanRow(ctx, repo, p, stackID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !current {
			continue
		}
		if err := s.render(ctx, p.RunID, renderOpts{stacks: []uuid.UUID{stackID}}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) currentPlanRow(ctx context.Context, repo store.Repo, p store.PlanRef, stackID uuid.UUID) (bool, error) {
	view, err := planViewAt(ctx, s.st, repo.ID, p.PRNumber, p.SHA)
	if err != nil {
		return false, err
	}
	for _, rs := range view.stored {
		if rs.StackID == stackID {
			return rs.RunID == p.RunID, nil
		}
	}
	return false, nil
}
