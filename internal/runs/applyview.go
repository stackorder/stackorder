package runs

import (
	"context"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/store"
)

type applyView struct {
	runs    []store.Run
	rows    []store.RunStack
	history []store.RunStack
}

func applyViewAt(ctx context.Context, db *store.Store, plan planView, repoID int64, pr int, sha string) (applyView, error) {
	var v applyView
	f := store.RunFilter{RepoID: repoID, PRNumber: pr, SHA: sha, Mode: v1.ModeApply, Limit: 500}
	for {
		page, next, err := db.ListRuns(ctx, f)
		if err != nil {
			return applyView{}, storeErr(err, "apply runs of pull request %d", pr)
		}
		for _, r := range page {
			if r.Status != v1.RunSuperseded {
				v.runs = append(v.runs, r)
			}
		}
		if next == "" {
			break
		}
		f.Cursor = next
	}
	keys := plan.keys()
	meta := map[string]store.RunStack{}
	for _, key := range keys {
		meta[key] = plan.stored[key]
	}
	decided := map[string]bool{}
	covered := map[string]store.RunStack{}
	cancelled := map[string]store.RunStack{}
	for i, r := range v.runs {
		if i > 0 && len(decided) == len(keys) {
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
			if _, seen := cancelled[rs.Key]; !seen && rs.Status == v1.StackCancelled {
				rs.Wave = src.Wave
				cancelled[rs.Key] = rs
			}
			if decided[rs.Key] || !covers(r, rs) {
				continue
			}
			decided[rs.Key] = true
			if rs.Status != v1.StackNoop || len(plan.runs) == 0 || plan.plannedNoop(src) || replannedNoop(plan, rs) {
				rs.Wave = src.Wave
				covered[rs.Key] = rs
			}
		}
	}
	for _, key := range keys {
		rs, ok := covered[key]
		if !ok {
			rs, ok = cancelled[key]
		}
		if !ok {
			rs = notYetApplied(meta[key])
		}
		v.rows = append(v.rows, rs)
	}
	return v, nil
}

func (v *applyView) loadHistory(ctx context.Context, db *store.Store) error {
	v.history = nil
	for _, r := range v.runs {
		rows, err := db.GetRunStacks(ctx, r.ID)
		if err != nil {
			return storeErr(err, "stacks of run %s", r.ID)
		}
		for _, rs := range rows {
			if rs.Status == v1.StackApplied {
				v.history = append(v.history, rs)
			}
		}
	}
	return nil
}

func covers(r store.Run, rs store.RunStack) bool {
	return rs.Status != v1.StackSkipped && rs.Status != v1.StackCancelled && (rs.Status.Terminal() || !r.Status.Terminal() || r.Status == v1.RunCancelled)
}

func (v planView) plannedNoop(rs store.RunStack) bool {
	return rs.Status == v1.StackPlanned && noopCandidate(rs.Reasons, rs.Summary, rs.HasChanges, v.skipEmpty)
}

func replannedNoop(plan planView, rs store.RunStack) bool {
	src, ok := plan.stored[rs.Key]
	return len(rs.ReplanAfter) > 0 && ok && rs.SourceRunID != nil && *rs.SourceRunID == src.RunID &&
		src.PlanArtifact == rs.PlanArtifact && src.PlanRunID == rs.PlanRunID
}

func notYetApplied(src store.RunStack) store.RunStack {
	return store.RunStack{
		StackID: src.StackID, Key: src.Key, Path: src.Path, Workspace: src.Workspace, Wave: src.Wave,
		Mode: v1.ModeApply, Status: v1.StackSkipped, Reasons: src.Reasons, Environment: src.Environment,
		Adds: src.Adds, Changes: src.Changes, Destroys: src.Destroys, Replaces: src.Replaces,
		HasChanges: src.HasChanges, Summary: src.Summary, PlanOutput: src.PlanOutput, Via: src.Via,
	}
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
		if rs.Status != v1.StackApplied && rs.Status != v1.StackNoop {
			out = append(out, rs.Key)
		}
	}
	return out
}

func (v applyView) withStatus(status v1.StackStatus) []string {
	var out []string
	for _, rs := range v.rows {
		if rs.Status == status {
			out = append(out, rs.Key)
		}
	}
	return out
}
