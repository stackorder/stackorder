package runs

import (
	"context"
	"slices"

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
	applies, _, err := db.ListRuns(ctx, store.RunFilter{RepoID: head.RepoID, PRNumber: pr, SHA: head.SHA, Mode: v1.ModeApply, Limit: 1})
	if err != nil {
		return false, storeErr(err, "apply runs of pull request %d", pr)
	}
	return len(applies) == 0 || applies[0].Trigger != v1.TriggerComment || applies[0].Status == v1.RunSuperseded, nil
}

func emptyPlansGate(res gateResult) bool {
	return res.view.nothingToChange() && !slices.ContainsFunc(res.failures, func(f report.GateFailure) bool {
		return f.Layer == report.LayerPlans
	})
}
