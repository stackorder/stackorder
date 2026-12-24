package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	v1 "github.com/stackorder/stackorder/api/v1"
)

// Dispatch is one workflow_dispatch of stackorder-run.yml for a (wave,
// environment, mode) of a run. A wave and environment with more stacks than
// one dispatch may carry is split into chunks numbered from 0.
type Dispatch struct {
	ID            uuid.UUID  `db:"id"`
	RunID         uuid.UUID  `db:"run_id"`
	RepoID        int64      `db:"repo_id"`
	Wave          int        `db:"wave"`
	Environment   string     `db:"environment"`
	Mode          v1.RunMode `db:"mode"`
	Chunk         int        `db:"chunk"`
	WorkflowRunID *int64     `db:"workflow_run_id"`
	DispatchedAt  time.Time  `db:"dispatched_at"`
	// SentAt is when GitHub accepted the workflow_dispatch call; nil while
	// the call has not been made or has not succeeded.
	SentAt      *time.Time `db:"sent_at"`
	CompletedAt *time.Time `db:"completed_at"`
	Conclusion  string     `db:"conclusion"`
	// HeldAt is when a freeze last held the dispatch back unsent; nil when none did.
	HeldAt *time.Time `db:"held_at"`
}

// TimeoutFrom is when the timeout of a dispatch never sent starts: its
// dispatch time, or the last time a freeze held it back when later.
func (d Dispatch) TimeoutFrom() time.Time {
	if d.HeldAt != nil && d.HeldAt.After(d.DispatchedAt) {
		return *d.HeldAt
	}
	return d.DispatchedAt
}

const dispatchCols = `d.id, d.run_id, r.repo_id, d.wave, d.environment, d.mode, d.chunk, d.workflow_run_id,
	d.dispatched_at, d.sent_at, d.completed_at, d.conclusion, d.held_at`

const dispatchSelect = `SELECT ` + dispatchCols + ` FROM dispatches d JOIN runs r ON r.id = d.run_id`

const dispatchFromCTE = ` SELECT ` + dispatchCols + ` FROM d JOIN runs r ON r.id = d.run_id`

// CreateDispatch records a dispatch for a (run, wave, environment, mode).
// If one already exists it is returned with created == false, which makes
// the dispatching handler idempotent. An empty environment is
// v1.DefaultEnvironment. It is CreateDispatchChunk for chunk 0.
func (s *Store) CreateDispatch(ctx context.Context, runID uuid.UUID, wave int, environment string, mode v1.RunMode) (Dispatch, bool, error) {
	return s.CreateDispatchChunk(ctx, runID, wave, environment, mode, 0)
}

// CreateDispatchChunk records one chunk of the dispatches for a (run, wave,
// environment, mode), or returns the existing one with created == false.
func (s *Store) CreateDispatchChunk(ctx context.Context, runID uuid.UUID, wave int, environment string, mode v1.RunMode, chunk int) (Dispatch, bool, error) {
	const op = "create dispatch"
	if chunk < 0 {
		return Dispatch{}, false, invalid(op, "chunk must not be negative")
	}
	environment = environmentOrDefault(environment)
	out, err := queryOne[Dispatch](ctx, s.db, `
		WITH d AS (
			INSERT INTO dispatches (run_id, wave, environment, mode, chunk)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (run_id, wave, environment, mode, chunk) DO NOTHING
			RETURNING *
		)`+dispatchFromCTE, runID, wave, environment, mode, chunk)
	if err == nil {
		return out, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Dispatch{}, false, wrap(op, err)
	}
	out, err = queryOne[Dispatch](ctx, s.db, dispatchSelect+`
		WHERE d.run_id = $1 AND d.wave = $2 AND d.environment = $3 AND d.mode = $4 AND d.chunk = $5`,
		runID, wave, environment, mode, chunk)
	return out, false, wrap(op, err)
}

// MarkDispatchSent records that GitHub accepted the dispatch. The first
// time is kept when it is marked twice.
func (s *Store) MarkDispatchSent(ctx context.Context, id uuid.UUID) (Dispatch, error) {
	out, err := queryOne[Dispatch](ctx, s.db, `
		WITH d AS (
			UPDATE dispatches SET sent_at = COALESCE(sent_at, now()) WHERE id = $1 RETURNING *
		)`+dispatchFromCTE, id)
	return out, wrap("mark dispatch sent", err)
}

// GetDispatch returns one dispatch.
func (s *Store) GetDispatch(ctx context.Context, id uuid.UUID) (Dispatch, error) {
	out, err := queryOne[Dispatch](ctx, s.db, dispatchSelect+` WHERE d.id = $1`, id)
	return out, wrap("get dispatch", err)
}

// SetDispatchWorkflowRun links a dispatch to the Actions workflow run it
// started. A dispatch starts one workflow run and a workflow run belongs to
// one dispatch, so linking it again to the same run is a no-op, while
// linking it to a different run, linking a completed dispatch to a first
// run, or linking a run already linked to another dispatch, is ErrConflict.
func (s *Store) SetDispatchWorkflowRun(ctx context.Context, id uuid.UUID, workflowRunID int64) error {
	const op = "set dispatch workflow run"
	tag, err := s.db.Exec(ctx, `
		UPDATE dispatches SET workflow_run_id = $2
		WHERE id = $1 AND ((workflow_run_id IS NULL AND completed_at IS NULL) OR workflow_run_id = $2)`, id, workflowRunID)
	if err != nil {
		return wrap(op, err)
	}
	if tag.RowsAffected() == 0 {
		return s.guardError(ctx, op, `SELECT 1 FROM dispatches WHERE id = $1`, id)
	}
	return nil
}

// CompleteDispatch records the conclusion of a dispatch. The first
// completion time is kept when it is reported twice.
func (s *Store) CompleteDispatch(ctx context.Context, id uuid.UUID, conclusion string) (Dispatch, error) {
	out, err := queryOne[Dispatch](ctx, s.db, `
		WITH d AS (
			UPDATE dispatches SET completed_at = COALESCE(completed_at, now()), conclusion = $2
			WHERE id = $1
			RETURNING *
		)`+dispatchFromCTE, id, conclusion)
	return out, wrap("complete dispatch", err)
}

// AbandonUnsentDispatch records the conclusion of a dispatch that was
// never sent, bound to a workflow run or completed. A dispatch that no
// longer is all three is ErrConflict.
func (s *Store) AbandonUnsentDispatch(ctx context.Context, id uuid.UUID, conclusion string) (Dispatch, error) {
	const op = "abandon unsent dispatch"
	out, err := queryOne[Dispatch](ctx, s.db, `
		WITH d AS (
			UPDATE dispatches SET completed_at = now(), conclusion = $2
			WHERE id = $1 AND sent_at IS NULL AND workflow_run_id IS NULL AND completed_at IS NULL
			RETURNING *
		)`+dispatchFromCTE, id, conclusion)
	if errors.Is(err, pgx.ErrNoRows) {
		return Dispatch{}, s.guardError(ctx, op, `SELECT 1 FROM dispatches WHERE id = $1`, id)
	}
	return out, wrap(op, err)
}

// RestartUnsentDispatch moves forward to at the held_at of a dispatch that
// was never sent, bound to a workflow run or completed, so the time a
// freeze held it back does not count towards its timeout, while its
// dispatched_at still bounds the search for its workflow run. It reports
// whether it moved it; a later time is kept.
func (s *Store) RestartUnsentDispatch(ctx context.Context, id uuid.UUID, at time.Time) (bool, error) {
	tag, err := s.db.Exec(ctx, `
		UPDATE dispatches SET held_at = $2
		WHERE id = $1 AND sent_at IS NULL AND workflow_run_id IS NULL AND completed_at IS NULL
			AND GREATEST(dispatched_at, held_at) < $2`, id, at)
	if err != nil {
		return false, wrap("restart unsent dispatch", err)
	}
	return tag.RowsAffected() == 1, nil
}

// RestartHeldDispatches moves to at the held_at of every dispatch
// never sent, bound to a workflow run or completed that a freeze of repoID,
// or of every repository when it is nil, held back: of an apply that is not
// manual, and of a drift check when includeDrift. It returns how many it
// moved.
func (s *Store) RestartHeldDispatches(ctx context.Context, repoID *int64, includeDrift bool, at time.Time) (int64, error) {
	tag, err := s.db.Exec(ctx, `
		UPDATE dispatches d SET held_at = $1
		FROM runs r
		WHERE r.id = d.run_id AND d.sent_at IS NULL AND d.workflow_run_id IS NULL AND d.completed_at IS NULL
			AND GREATEST(d.dispatched_at, d.held_at) < $1 AND ($2::bigint IS NULL OR r.repo_id = $2)
			AND ((r.mode = $3 AND r.trigger <> $4) OR (r.mode = $5 AND $6))`,
		at, repoID, v1.ModeApply, v1.TriggerManual, v1.ModeDrift, includeDrift)
	if err != nil {
		return 0, wrap("restart held dispatches", err)
	}
	return tag.RowsAffected(), nil
}

// ListDispatches returns the dispatches of a run ordered by wave,
// environment, chunk and dispatch time.
func (s *Store) ListDispatches(ctx context.Context, runID uuid.UUID) ([]Dispatch, error) {
	out, err := queryAll[Dispatch](ctx, s.db, dispatchSelect+`
		WHERE d.run_id = $1 ORDER BY d.wave, d.environment, d.chunk, d.dispatched_at, d.id`, runID)
	return out, wrap("list dispatches", err)
}

// FindDispatchByWorkflowRun returns the dispatch linked to an Actions
// workflow run.
func (s *Store) FindDispatchByWorkflowRun(ctx context.Context, workflowRunID int64) (Dispatch, error) {
	out, err := queryOne[Dispatch](ctx, s.db, dispatchSelect+` WHERE d.workflow_run_id = $1`, workflowRunID)
	return out, wrap("find dispatch by workflow run", err)
}

// OpenDispatches returns every dispatch without a conclusion, oldest
// first, for workflow_run reconciliation.
func (s *Store) OpenDispatches(ctx context.Context) ([]Dispatch, error) {
	out, err := queryAll[Dispatch](ctx, s.db, dispatchSelect+`
		WHERE d.completed_at IS NULL ORDER BY d.dispatched_at, d.id`)
	return out, wrap("open dispatches", err)
}

// AbandonDispatch completes with the given conclusion a dispatch GitHub
// never accepted, whose stacks all wait in planned, and detaches those
// stacks from it so they count as never dispatched. It returns their stack
// ids, or none when the dispatch was sent, bound to a workflow run,
// completed, or carries a stack past planned.
func (s *Store) AbandonDispatch(ctx context.Context, id uuid.UUID, conclusion string) ([]uuid.UUID, error) {
	rows, err := s.db.Query(ctx, `
		WITH d AS (
			UPDATE dispatches SET completed_at = now(), conclusion = $2
			WHERE id = $1 AND sent_at IS NULL AND workflow_run_id IS NULL AND completed_at IS NULL
			  AND NOT EXISTS (SELECT 1 FROM run_stacks WHERE dispatch_id = $1 AND status <> $3)
			RETURNING id
		)
		UPDATE run_stacks SET dispatch_id = NULL, updated_at = now()
		WHERE dispatch_id IN (SELECT id FROM d)
		RETURNING stack_id`, id, conclusion, string(v1.StackPlanned))
	if err != nil {
		return nil, wrap("abandon dispatch", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	return out, wrap("abandon dispatch", err)
}
