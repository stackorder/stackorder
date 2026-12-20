package runs

import (
	"context"
	"slices"

	v1 "github.com/stackorder/stackorder/api/v1"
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

func (s *Service) renderLatestPlan(ctx context.Context, repoID int64, pr int) {
	plan, ok, err := latestPlanRun(ctx, s.st, repoID, pr)
	if err != nil {
		s.log.WarnContext(ctx, "find the plan to render after an unlock", "repo_id", repoID, "pr", pr, "error", err)
		return
	}
	if ok {
		s.renderQuiet(ctx, plan.ID, renderOpts{})
	}
}
