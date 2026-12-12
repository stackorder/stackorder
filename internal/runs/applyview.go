package runs

import (
	"context"
	"slices"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/store"
)

type applyView struct {
	runs    []store.Run
	rows    []store.RunStack
	covered map[string]bool
}

func applyViewAt(ctx context.Context, db *store.Store, plan planView, repoID int64, pr int, sha string) (applyView, error) {
	v := applyView{covered: map[string]bool{}}
	runs, err := allRuns(ctx, db, store.RunFilter{RepoID: repoID, PRNumber: pr, SHA: sha, Mode: v1.ModeApply})
	if err != nil {
		return applyView{}, storeErr(err, "apply runs of pull request %d", pr)
	}
	for _, r := range runs {
		if r.Status != v1.RunSuperseded {
			v.runs = append(v.runs, r)
		}
	}
	keys := plan.keys()
	meta := map[string]store.RunStack{}
	for _, key := range keys {
		meta[key] = plan.stored[key]
	}
	covered := map[string]store.RunStack{}
	seen := map[string]bool{}
	for i, r := range v.runs {
		if i > 0 && len(seen) == len(keys) {
			break
		}
		rows, err := db.GetRunStacks(ctx, r.ID)
		if err != nil {
			return applyView{}, storeErr(err, "stacks of run %s", r.ID)
		}
		for _, rs := range rows {
			if i == 0 && len(plan.runs) == 0 {
				keys = append(keys, rs.Key)
				meta[rs.Key] = rs
			}
			src, ok := meta[rs.Key]
			if !ok {
				continue
			}
			if seen[rs.Key] || !covers(r, rs) {
				continue
			}
			seen[rs.Key] = true
			if outdated(plan, src, r, rs) {
				continue
			}
			rs.Wave = src.Wave
			covered[rs.Key] = rs
		}
	}
	for _, key := range keys {
		rs, ok := covered[key]
		v.covered[key] = ok
		if !ok {
			rs = notYetApplied(meta[key])
		}
		v.rows = append(v.rows, rs)
	}
	return v, nil
}

func covers(r store.Run, rs store.RunStack) bool {
	return rs.Status != v1.StackSkipped && (rs.Status.Terminal() || !r.Status.Terminal())
}

func outdated(plan planView, src store.RunStack, r store.Run, rs store.RunStack) bool {
	if len(plan.runs) == 0 {
		return false
	}
	switch rs.Status {
	case v1.StackNoop:
		return !plannedNoop(src)
	case v1.StackApplied:
		if plannedEmpty(src) {
			return false
		}
		if rs.PlanRunID != src.PlanRunID {
			return true
		}
		i := slices.IndexFunc(plan.runs, func(p store.Run) bool { return p.ID == src.RunID })
		return i >= 0 && plan.runs[i].CreatedAt.After(r.CreatedAt)
	}
	return false
}

func plannedNoop(rs store.RunStack) bool {
	return rs.Status == v1.StackPlanned && noopCandidate(rs.Reasons, rs.Summary, rs.HasChanges)
}

func plannedEmpty(rs store.RunStack) bool {
	return rs.Status == v1.StackPlanned && !rs.HasChanges && (rs.Summary == nil || rs.Summary.Empty())
}

func notYetApplied(src store.RunStack) store.RunStack {
	row := store.RunStack{
		StackID: src.StackID, Key: src.Key, Path: src.Path, Workspace: src.Workspace, Wave: src.Wave,
		Mode: v1.ModeApply, Status: v1.StackSkipped, Reasons: src.Reasons, Environment: src.Environment,
		Adds: src.Adds, Changes: src.Changes, Destroys: src.Destroys, Replaces: src.Replaces,
		HasChanges: src.HasChanges, Summary: src.Summary, PlanOutput: src.PlanOutput, Via: src.Via,
	}
	if plannedNoop(src) {
		row.Status = v1.StackNoop
	}
	return row
}

func (v applyView) v1Rows() []v1.RunStack {
	out := make([]v1.RunStack, len(v.rows))
	for i, rs := range v.rows {
		out[i] = rs.ToV1()
	}
	return out
}

func (v applyView) waves() (count, current int) {
	current = -1
	for _, rs := range v.rows {
		count = max(count, rs.Wave+1)
		if !rs.Status.Terminal() && (current < 0 || rs.Wave < current) {
			current = rs.Wave
		}
	}
	return count, max(current, 0)
}

func (v applyView) unapplied() []string {
	var out []string
	for _, rs := range v.rows {
		if !v.covered[rs.Key] || rs.Status != v1.StackApplied && rs.Status != v1.StackNoop {
			out = append(out, rs.Key)
		}
	}
	return out
}
