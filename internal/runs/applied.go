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
			if held[rs.Key] && deployedStatus(rs.Status) {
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

