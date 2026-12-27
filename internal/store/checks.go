package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	v1 "github.com/stackorder/stackorder/api/v1"
)

// Check is a named policy or cost verdict on one stack of one run. The
// Waived fields are set when a check owner waived this very verdict.
type Check struct {
	RunID         uuid.UUID      `db:"run_id"`
	StackID       uuid.UUID      `db:"stack_id"`
	StackKey      string         `db:"stack_key"`
	Name          string         `db:"name"`
	Status        v1.CheckStatus `db:"status"`
	Summary       string         `db:"summary"`
	Details       string         `db:"details"`
	DetailsURL    string         `db:"details_url"`
	UpdatedAt     time.Time      `db:"updated_at"`
	WaivedBy      *string        `db:"waived_by"`
	WaiveReason   *string        `db:"waive_reason"`
	WaivedSummary *string        `db:"waived_summary"`
	WaivedAt      *time.Time     `db:"waived_at"`
}

// Waived reports whether a check owner waived the verdict.
func (c Check) Waived() bool { return c.WaivedBy != nil }

// ToV1 converts the row.
func (c Check) ToV1() v1.Check {
	out := v1.Check{
		Name:       c.Name,
		Status:     c.Status,
		Summary:    c.Summary,
		DetailsURL: c.DetailsURL,
		UpdatedAt:  c.UpdatedAt.UTC(),
	}
	if c.Waived() {
		out.Waiver = &v1.CheckWaiver{WaivedBy: *c.WaivedBy, Reason: derefString(c.WaiveReason), Summary: derefString(c.WaivedSummary)}
		if c.WaivedAt != nil {
			out.Waiver.WaivedAt = c.WaivedAt.UTC()
		}
	}
	return out
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

const checkCols = `c.run_id, c.stack_id, s.key AS stack_key, c.name, c.status, c.summary, c.details,
	c.details_url, c.updated_at, w.waived_by, w.reason AS waive_reason, w.summary AS waived_summary, w.created_at AS waived_at`

// A verdict reported again after its waiver, even an identical one, is no longer waived.
const checkWaiverJoin = ` LEFT JOIN check_waivers w ON w.run_id = c.run_id AND w.stack_id = c.stack_id AND w.name = c.name
	AND w.verdict_at = c.updated_at AND c.status = 'fail'`

// UpsertCheck records the latest verdict of a named check. The stack must
// be part of the run, or ErrNotFound is returned. Each verdict of a check
// gets a later updated_at than the one it replaces, even within one
// transaction, since a waiver names the verdict it accepts by it.
func (s *Store) UpsertCheck(ctx context.Context, c Check) (Check, error) {
	const op = "upsert check"
	if c.Name == "" {
		return Check{}, invalid(op, "name is required")
	}
	out, err := queryOne[Check](ctx, s.db, `
		WITH c AS (
			INSERT INTO checks (run_id, stack_id, name, status, summary, details, details_url)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (run_id, stack_id, name) DO UPDATE SET
				status = EXCLUDED.status,
				summary = EXCLUDED.summary,
				details = EXCLUDED.details,
				details_url = EXCLUDED.details_url,
				updated_at = GREATEST(now(), checks.updated_at + interval '1 microsecond')
			RETURNING *
		)
		SELECT `+checkCols+` FROM c JOIN stacks s ON s.id = c.stack_id`+checkWaiverJoin,
		c.RunID, c.StackID, c.Name, c.Status, c.Summary, c.Details, c.DetailsURL)
	return out, wrap(op, err)
}

// ListChecks returns every check of a run ordered by stack key and name.
func (s *Store) ListChecks(ctx context.Context, runID uuid.UUID) ([]Check, error) {
	out, err := queryAll[Check](ctx, s.db, `
		SELECT `+checkCols+` FROM checks c JOIN stacks s ON s.id = c.stack_id`+checkWaiverJoin+`
		WHERE c.run_id = $1 ORDER BY s.key, c.name`, runID)
	return out, wrap("list checks", err)
}

// GetCheck returns the latest verdict of the named check on a stack of a
// run, with its waiver if a check owner waived it.
func (s *Store) GetCheck(ctx context.Context, runID, stackID uuid.UUID, name string) (Check, error) {
	out, err := queryOne[Check](ctx, s.db, `
		SELECT `+checkCols+` FROM checks c JOIN stacks s ON s.id = c.stack_id`+checkWaiverJoin+`
		WHERE c.run_id = $1 AND c.stack_id = $2 AND c.name = $3`, runID, stackID, name)
	return out, wrap("get check", err)
}

// CheckWaiver asks WaiveCheck to waive one failed verdict.
type CheckWaiver struct {
	RunID    uuid.UUID
	StackID  uuid.UUID
	Name     string
	WaivedBy string
	Reason   string
	// VerdictAt is the UpdatedAt of the verdict being waived.
	VerdictAt time.Time
}

// WaiveCheck records that w.WaivedBy accepted the failed verdict of a named
// check reported at w.VerdictAt, keeping the verdict's summary beside the
// waiver, and returns the check with its waiver. It returns ErrConflict
// when the check's verdict is no longer that failed one, or is already
// waived. It locks the check's row, so a verdict reported, and waived, while
// it waits is not replaced by the earlier verdict's waiver.
func (s *Store) WaiveCheck(ctx context.Context, w CheckWaiver) (Check, error) {
	const op = "waive check"
	if w.Name == "" || w.WaivedBy == "" {
		return Check{}, invalid(op, "name and waived_by are required")
	}
	out, err := queryOne[Check](ctx, s.db, `
		WITH w AS (
			INSERT INTO check_waivers (run_id, stack_id, name, waived_by, reason, summary, verdict_at)
			SELECT c.run_id, c.stack_id, c.name, $4, $5, c.summary, c.updated_at FROM checks c
			WHERE c.run_id = $1 AND c.stack_id = $2 AND c.name = $3 AND c.status = 'fail' AND c.updated_at = $6
			FOR UPDATE OF c
			ON CONFLICT (run_id, stack_id, name) DO UPDATE SET
				waived_by = EXCLUDED.waived_by,
				reason = EXCLUDED.reason,
				summary = EXCLUDED.summary,
				verdict_at = EXCLUDED.verdict_at,
				created_at = now()
			WHERE check_waivers.verdict_at <> EXCLUDED.verdict_at
			RETURNING *
		)
		SELECT c.run_id, c.stack_id, s.key AS stack_key, c.name, c.status, c.summary, c.details, c.details_url, c.updated_at,
			w.waived_by, w.reason AS waive_reason, w.summary AS waived_summary, w.created_at AS waived_at
		FROM w JOIN checks c ON c.run_id = w.run_id AND c.stack_id = w.stack_id AND c.name = w.name
		JOIN stacks s ON s.id = c.stack_id`,
		w.RunID, w.StackID, w.Name, w.WaivedBy, w.Reason, w.VerdictAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Check{}, fmt.Errorf("store: %s: the verdict is no longer the failed one to waive, or is already waived: %w", op, ErrConflict)
	}
	return out, wrap(op, err)
}
