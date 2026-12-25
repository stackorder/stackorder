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

func deployedStatus(st v1.StackStatus) bool {
	switch st {
	case v1.StackApplying, v1.StackApplied, v1.StackFailed, v1.StackUnknown:
		return true
	}
	return false
}

func mayDeploy(run store.Run, st v1.StackStatus) bool {
	if deployedStatus(st) {
		return true
	}
	return !run.Status.Terminal() && (st == v1.StackPlanned || st == v1.StackPending)
}

func deployedStacks(ctx context.Context, db *store.Store, repoID int64, pr int) ([]string, error) {
	if pr <= 0 {
		return nil, nil
	}
	locks, err := db.ListLocks(ctx, repoID)
	if err != nil {
		return nil, storeErr(err, "locks")
	}
	held := map[string]bool{}
	for _, l := range locks {
		if l.PRNumber == pr {
			held[l.StackKey] = true
		}
	}
	if len(held) == 0 {
		return nil, nil
	}
	applies, err := pullApplies(ctx, db, repoID, pr)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, a := range applies {
		rows, err := db.GetRunStacks(ctx, a.ID)
		if err != nil {
			return nil, storeErr(err, "stacks of run %s", a.ID)
		}
		for _, rs := range rows {
			if held[rs.Key] && mayDeploy(a, rs.Status) {
				delete(held, rs.Key)
				out = append(out, rs.Key)
			}
		}
		if len(held) == 0 {
			break
		}
	}
	slices.Sort(out)
	return out, nil
}

func unplannedDeployed(ctx context.Context, db *store.Store, view planView) ([]string, error) {
	if len(view.runs) == 0 || view.runs[0].GraphID == nil || view.newestEmpty && view.runs[0].Status != v1.RunPlanned {
		return nil, nil
	}
	run := view.runs[0]
	deployed, err := deployedStacks(ctx, db, run.RepoID, run.PRNumber)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, key := range deployed {
		if _, ok := view.row(key); !ok {
			out = append(out, key)
		}
	}
	return out, nil
}

func markPlanRenderDue(ctx context.Context, tx *store.Store, repoID int64, pr int) (uuid.UUID, error) {
	plan, ok, err := latestPlanRun(ctx, tx, repoID, pr)
	if err != nil || !ok {
		return uuid.Nil, err
	}
	if err := tx.MarkRunRenderDue(ctx, plan.ID); err != nil {
		return uuid.Nil, storeErr(err, "render due of run %s", plan.ID)
	}
	return plan.ID, nil
}

func staleAppliedNoops(ctx context.Context, db *store.Store, view planView, pr int, keys []string, merged bool) ([]report.GateFailure, error) {
	stale, err := staleNoopKeys(ctx, db, view, pr, keys)
	if err != nil || len(stale) == 0 {
		return nil, err
	}
	recovery := overtakenRecovery(stale, true)
	if !merged {
		cmd, _ := report.ReplanCommand(stale)
		recovery = "comment `" + cmd + "` to plan again"
	}
	return []report.GateFailure{{Layer: report.LayerPlans, Stacks: stale,
		Reason: "planned before an earlier apply of this pull request finished, so the empty plan may not undo what that apply changed; " + recovery}}, nil
}

func staleNoopKeys(ctx context.Context, db *store.Store, view planView, pr int, keys []string) ([]string, error) {
	if len(view.runs) == 0 || pr <= 0 {
		return nil, nil
	}
	created := make(map[uuid.UUID]time.Time, len(view.runs))
	for _, r := range view.runs {
		created[r.ID] = r.CreatedAt
	}
	var candidates []store.RunStack
	for _, key := range keys {
		rs, ok := view.stored[key]
		if ok && view.plannedNoop(rs) && (view.skipEmpty || slices.Contains(rs.Reasons, v1.ReasonApplied)) {
			candidates = append(candidates, rs)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	applies, err := pullApplies(ctx, db, view.runs[0].RepoID, pr)
	if err != nil {
		return nil, err
	}
	rowsOf := map[uuid.UUID][]store.RunStack{}
	var stale []string
	for _, rs := range candidates {
		started := created[rs.RunID]
		if rs.StartedAt != nil && !view.skipEmpty {
			started = *rs.StartedAt
		}
		overtaken, err := appliedSince(ctx, db, applies, rowsOf, rs, started)
		if err != nil {
			return nil, err
		}
		if overtaken {
			stale = append(stale, rs.Key)
		}
	}
	return stale, nil
}

func appliedSince(ctx context.Context, db *store.Store, applies []store.Run, rowsOf map[uuid.UUID][]store.RunStack, plan store.RunStack, since time.Time) (bool, error) {
	for _, a := range applies {
		rows, ok := rowsOf[a.ID]
		if !ok {
			var err error
			if rows, err = db.GetRunStacks(ctx, a.ID); err != nil {
				return false, storeErr(err, "stacks of run %s", a.ID)
			}
			rowsOf[a.ID] = rows
		}
		if slices.ContainsFunc(rows, func(rs store.RunStack) bool {
			return rs.Key == plan.Key && (rs.SourceRunID == nil || *rs.SourceRunID != plan.RunID) &&
				mayDeploy(a, rs.Status) && (rs.FinishedAt == nil || rs.FinishedAt.After(since))
		}) {
			return true, nil
		}
	}
	return false, nil
}
