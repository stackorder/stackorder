package store

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// StackApply is a successful apply of a stack and the run that made it.
type StackApply struct {
	StackID    uuid.UUID `db:"stack_id"`
	RunID      uuid.UUID `db:"run_id"`
	PRNumber   int       `db:"pr_number"`
	FinishedAt time.Time `db:"finished_at"`
}

// LatestApplies returns the newest successful apply of each of stackIDs,
// keyed by stack id, by any apply run: pull request, merge and manual
// alike. When exceptPR is positive, the runs of that pull request are left
// out. A stack never applied has no entry.
func (s *Store) LatestApplies(ctx context.Context, stackIDs []uuid.UUID, exceptPR int) (map[uuid.UUID]StackApply, error) {
	out := map[uuid.UUID]StackApply{}
	if len(stackIDs) == 0 {
		return out, nil
	}
	rows, err := queryAll[StackApply](ctx, s.db, `
		SELECT DISTINCT ON (rs.stack_id) rs.stack_id, rs.run_id, r.pr_number, rs.finished_at
		FROM run_stacks rs
		JOIN runs r ON r.id = rs.run_id
		WHERE rs.stack_id = ANY($1::uuid[]) AND rs.mode = 'apply' AND rs.status = 'applied'
		  AND rs.finished_at IS NOT NULL
		  AND ($2::integer <= 0 OR r.pr_number <> $2::integer)
		ORDER BY rs.stack_id, rs.finished_at DESC, rs.run_id`, stackIDs, exceptPR)
	if err != nil {
		return nil, wrap("latest applies", err)
	}
	for _, a := range rows {
		a.FinishedAt = a.FinishedAt.UTC()
		out[a.StackID] = a
	}
	return out, nil
}

// PlanRef names a plan run of a pull request.
type PlanRef struct {
	RunID    uuid.UUID `db:"run_id"`
	PRNumber int       `db:"pr_number"`
	SHA      string    `db:"sha"`
}

// PlansOvertakenBy returns the plan runs, not superseded, of pull requests
// other than the apply run's whose planned row of stackID started before
// that run's successful apply of the stack finished, ordered by pull
// request. A row that an earlier apply of the stack, by a run outside the
// row's pull request, had already overtaken is left out, so each row is
// returned for the first apply that overtakes it. It returns nothing when
// the run has not applied the stack.
func (s *Store) PlansOvertakenBy(ctx context.Context, applyRunID, stackID uuid.UUID) ([]PlanRef, error) {
	out, err := queryAll[PlanRef](ctx, s.db, `
		WITH a AS (
			SELECT rs.finished_at, r.pr_number
			FROM run_stacks rs
			JOIN runs r ON r.id = rs.run_id
			WHERE rs.run_id = $1 AND rs.stack_id = $2 AND rs.mode = 'apply' AND rs.status = 'applied'
			  AND rs.finished_at IS NOT NULL
		)
		SELECT DISTINCT p.id AS run_id, p.pr_number, p.sha
		FROM a, run_stacks rs
		JOIN runs p ON p.id = rs.run_id
		WHERE rs.stack_id = $2 AND rs.mode = 'plan' AND rs.status = 'planned'
		  AND p.mode = 'plan' AND p.status <> 'superseded' AND p.pr_number > 0 AND p.pr_number <> a.pr_number
		  AND COALESCE(rs.started_at, p.created_at) < a.finished_at
		  AND NOT EXISTS (
			SELECT 1 FROM run_stacks o
			JOIN runs orun ON orun.id = o.run_id
			WHERE o.stack_id = $2 AND o.mode = 'apply' AND o.status = 'applied' AND o.run_id <> $1
			  AND orun.pr_number <> p.pr_number
			  AND o.finished_at > COALESCE(rs.started_at, p.created_at) AND o.finished_at < a.finished_at
		  )
		ORDER BY p.pr_number, p.id`, applyRunID, stackID)
	return out, wrap("plans overtaken by apply", err)
}

// AppliedSinceRun reports whether an apply of the stack, by any run,
// finished successfully after the run runID was created.
func (s *Store) AppliedSinceRun(ctx context.Context, stackID, runID uuid.UUID) (bool, error) {
	var found bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM run_stacks rs, runs r
			WHERE r.id = $2 AND rs.stack_id = $1 AND rs.mode = 'apply' AND rs.status = 'applied'
			  AND rs.finished_at > r.created_at
		)`, stackID, runID).Scan(&found)
	return found, wrap("applied since run", err)
}
