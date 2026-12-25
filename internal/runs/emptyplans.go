package runs

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	v1 "github.com/stackorder/stackorder/api/v1"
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

func emptyPlansOnly(ctx context.Context, db *store.Store, view planView, pr int) (bool, error) {
	if !view.nothingToChange() {
		return false, nil
	}
	stale, err := staleNoopKeys(ctx, db, view, pr, view.keys())
	if err != nil || len(stale) > 0 {
		return false, err
	}
	head := view.runs[0]
	apply, ok, err := latestCommentApply(ctx, db, head.RepoID, pr, head.SHA)
	if err != nil || !ok {
		return err == nil, err
	}
	return view.plannedAfter(apply), nil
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
	for _, key := range v.keys() {
		rs := v.stored[key]
		started := created[rs.RunID]
		if rs.StartedAt != nil {
			started = *rs.StartedAt
		}
		if !started.After(*settled) {
			return false
		}
	}
	return true
}

func emptyPlansGate(res gateResult) bool {
	return res.view.nothingToChange() && !slices.ContainsFunc(res.failures, func(f report.GateFailure) bool {
		return f.Layer == report.LayerPlans
	})
}
