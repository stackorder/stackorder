package runs

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

func (v planView) nothingToChange() bool {
	if !v.skipEmpty || len(v.rows) == 0 || v.status() != v1.RunPlanned || len(gateChecks(v, v.keys())) > 0 {
		return false
	}
	for _, key := range v.keys() {
		if rs, ok := v.stored[key]; !ok || !v.plannedNoop(rs) {
			return false
		}
	}
	return true
}

func emptyPlansOnly(ctx context.Context, w *checkWriter, view planView, pr int) (bool, error) {
	if !view.nothingToChange() || w.c == nil {
		return false, nil
	}
	stale, err := staleNoopKeys(ctx, w.tx, view, pr, view.keys())
	if err != nil || len(stale) > 0 {
		return false, err
	}
	head := view.runs[0]
	apply, ok, err := latestCommentApply(ctx, w.tx, head.RepoID, pr, head.SHA)
	if err != nil || ok && !view.plannedAfter(apply) {
		return false, err
	}
	unfinished, err := gatePlanJobs(ctx, gateInput{repo: w.repo, client: w.c}, view, view.keys())
	if err != nil {
		w.errs = append(w.errs, err)
		return false, nil
	}
	return len(unfinished) == 0, nil
}

func (s *Service) renderPlansOfJob(ctx context.Context, repo store.Repo, job gh.WorkflowJob) error {
	runs, err := s.st.ListRunsByPlanRun(ctx, repo.ID, job.RunID, job.RunAttempt)
	if err != nil {
		return storeErr(err, "plan runs of workflow run %d", job.RunID)
	}
	for _, run := range runs {
		if run.Mode != v1.ModePlan || run.Status == v1.RunSuperseded {
			continue
		}
		if err := s.render(ctx, run.ID, renderOpts{}); err != nil {
			return err
		}
	}
	return nil
}

func latestCommentApply(ctx context.Context, db *store.Store, repoID int64, pr int, sha string) (store.Run, bool, error) {
	applies, _, err := db.ListRuns(ctx, store.RunFilter{RepoID: repoID, PRNumber: pr, SHA: sha, Mode: v1.ModeApply, Limit: 1})
	if err != nil {
		return store.Run{}, false, storeErr(err, "apply runs of pull request %d", pr)
	}
	if len(applies) == 0 || applies[0].Trigger != v1.TriggerComment || applies[0].Status == v1.RunSuperseded {
		return store.Run{}, false, nil
	}
	return applies[0], true, nil
}

func (v planView) plannedAfter(apply store.Run) bool {
	settled := apply.FinishedAt
	if apply.Status == v1.RunCancelled {
		settled = apply.CancelSettledAt
	}
	if !apply.Status.Terminal() || apply.Status == v1.RunUnconfirmed || settled == nil {
		return false
	}
	created := make(map[uuid.UUID]time.Time, len(v.runs))
	for _, r := range v.runs {
		created[r.ID] = r.CreatedAt
	}
	// A row's started_at is when the server heard of its job, so only the run's creation bounds when planning began.
	for _, key := range v.keys() {
		if !created[v.stored[key].RunID].After(*settled) {
			return false
		}
	}
	return true
}

func withdrawPassedApplyChecks(ctx context.Context, w *checkWriter, view planView, opts report.Options) error {
	if len(view.runs) == 0 {
		return nil
	}
	head := view.runs[0]
	apply, applied, err := latestCommentApply(ctx, w.tx, head.RepoID, head.PRNumber, head.SHA)
	if err != nil {
		return err
	}
	var passed []*store.Run
	for i := range view.runs {
		r := &view.runs[i]
		if _, ok := r.CheckRuns[report.CheckApply]; ok && (!applied || !apply.CreatedAt.After(r.CreatedAt)) {
			passed = append(passed, r)
		}
	}
	if len(passed) == 0 {
		return nil
	}
	if opts.AppliedNotPlanned, err = unplannedDeployed(ctx, w.tx, view); err != nil {
		return err
	}
	for _, r := range passed {
		w.write(ctx, r, report.CheckApply, report.AppliedNotPlannedCheck(report.ApplyAwaitedCheck(), opts))
	}
	return nil
}

func emptyPlansGate(res gateResult) bool {
	return res.view.nothingToChange() && !slices.ContainsFunc(res.failures, func(f report.GateFailure) bool {
		return f.Layer == report.LayerPlans
	})
}
