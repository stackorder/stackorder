package store

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	v1 "github.com/stackorder/stackorder/api/v1"
)

// Freeze stops new applies of one repository, or of every repository when
// RepoID is nil, while it is active: not lifted, and not past ExpiresAt.
type Freeze struct {
	ID           uuid.UUID  `db:"id"`
	RepoID       *int64     `db:"repo_id"`
	Repo         string     `db:"repo"`
	Account      string     `db:"account"`
	Reason       string     `db:"reason"`
	IncludeDrift bool       `db:"include_drift"`
	CreatedBy    string     `db:"created_by"`
	CreatedAt    time.Time  `db:"created_at"`
	ExpiresAt    *time.Time `db:"expires_at"`
	LiftedBy     string     `db:"lifted_by"`
	LiftedAt     *time.Time `db:"lifted_at"`
}

// ServerWide reports whether the freeze covers every repository.
func (f Freeze) ServerWide() bool { return f.RepoID == nil }

// ToV1 converts the row.
func (f Freeze) ToV1() v1.Freeze {
	return v1.Freeze{
		ID:           f.ID.String(),
		Repo:         f.Repo,
		Reason:       f.Reason,
		IncludeDrift: f.IncludeDrift,
		CreatedBy:    f.CreatedBy,
		CreatedAt:    f.CreatedAt.UTC(),
		ExpiresAt:    utc(f.ExpiresAt),
		LiftedBy:     f.LiftedBy,
		LiftedAt:     utc(f.LiftedAt),
	}
}

// NewFreeze is a freeze to set. A nil RepoID freezes every repository.
type NewFreeze struct {
	RepoID       *int64
	Reason       string
	IncludeDrift bool
	CreatedBy    string
	At           time.Time
	ExpiresAt    *time.Time
}

const freezeCols = `f.id, f.repo_id, COALESCE(r.full_name, '') AS repo, COALESCE(i.account, '') AS account,
	f.reason, f.include_drift, f.created_by, f.created_at, f.expires_at, f.lifted_by, f.lifted_at`

const freezeJoins = ` LEFT JOIN repos r ON r.id = f.repo_id LEFT JOIN installations i ON i.id = r.installation_id`

const freezeSelect = `SELECT ` + freezeCols + ` FROM freezes f` + freezeJoins

const freezeActive = `f.lifted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > $1::timestamptz)`

const freezesLockKey = "freezes"

// CreateFreeze sets a freeze. A scope holds at most one freeze that is not
// lifted, so a second one is ErrConflict, even when the first one has
// expired but ExpireFreezes has not lifted it yet. It waits for the
// transactions that called HoldFreezes to end, so none of them commits
// after it without having seen the freeze.
func (s *Store) CreateFreeze(ctx context.Context, n NewFreeze) (Freeze, error) {
	const op = "create freeze"
	if n.Reason == "" || n.CreatedBy == "" || n.At.IsZero() {
		return Freeze{}, invalid(op, "reason, creator and time are required")
	}
	var out Freeze
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, freezesLockKey); err != nil {
			return err
		}
		var err error
		out, err = queryOne[Freeze](ctx, tx, `
			WITH f AS (
				INSERT INTO freezes (repo_id, reason, include_drift, created_by, created_at, expires_at)
				VALUES ($1, $2, $3, $4, $5, $6)
				RETURNING *
			)
			SELECT `+freezeCols+` FROM f`+freezeJoins,
			n.RepoID, n.Reason, n.IncludeDrift, n.CreatedBy, n.At, n.ExpiresAt)
		return err
	})
	return out, wrap(op, err)
}

// HoldFreezes keeps CreateFreeze waiting until the transaction ends, so a
// freeze the transaction does not see once it holds them is set only after
// it commits. Holders do not wait for each other. It is only meaningful on a
// Store handed to an InTx callback.
func (s *Store) HoldFreezes(ctx context.Context) error {
	_, err := s.db.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))`, freezesLockKey)
	return wrap("hold freezes", err)
}

// GetFreeze returns a freeze, active or not.
func (s *Store) GetFreeze(ctx context.Context, id uuid.UUID) (Freeze, error) {
	out, err := queryOne[Freeze](ctx, s.db, freezeSelect+` WHERE f.id = $1`, id)
	return out, wrap("get freeze", err)
}

// ListActiveFreezes returns the freezes active at now, server-wide ones
// first, then by repository name.
func (s *Store) ListActiveFreezes(ctx context.Context, now time.Time) ([]Freeze, error) {
	out, err := queryAll[Freeze](ctx, s.db, freezeSelect+` WHERE `+freezeActive+`
		ORDER BY f.repo_id IS NOT NULL, lower(COALESCE(r.full_name, '')), f.created_at, f.id`, now)
	return nonNil(out), wrap("list active freezes", err)
}

// ActiveFreeze returns the freeze covering a repository at now: its own or
// the server-wide one, whichever was set first. It is ErrNotFound when
// neither is active.
func (s *Store) ActiveFreeze(ctx context.Context, repoID int64, now time.Time) (Freeze, error) {
	out, err := queryOne[Freeze](ctx, s.db, freezeSelect+` WHERE `+freezeActive+`
		AND (f.repo_id IS NULL OR f.repo_id = $2)
		ORDER BY f.created_at, f.id LIMIT 1`, now, repoID)
	return out, wrap("active freeze", err)
}

// ActiveDriftFreeze returns the freeze with IncludeDrift covering a
// repository at now, whichever was set first, even when a freeze without
// it was set before. It is ErrNotFound when none is active.
func (s *Store) ActiveDriftFreeze(ctx context.Context, repoID int64, now time.Time) (Freeze, error) {
	out, err := queryOne[Freeze](ctx, s.db, freezeSelect+` WHERE `+freezeActive+`
		AND f.include_drift AND (f.repo_id IS NULL OR f.repo_id = $2)
		ORDER BY f.created_at, f.id LIMIT 1`, now, repoID)
	return out, wrap("active drift freeze", err)
}

// LiftFreeze lifts a freeze that is not lifted yet, expired or not, and
// returns it as lifted. It is ErrNotFound when no such freeze is left to
// lift.
func (s *Store) LiftFreeze(ctx context.Context, id uuid.UUID, by string, at time.Time) (Freeze, error) {
	const op = "lift freeze"
	if by == "" {
		return Freeze{}, invalid(op, "an actor is required")
	}
	out, err := queryOne[Freeze](ctx, s.db, `
		WITH f AS (
			UPDATE freezes SET lifted_by = $2, lifted_at = $3
			WHERE id = $1 AND lifted_at IS NULL
			RETURNING *
		)
		SELECT `+freezeCols+` FROM f`+freezeJoins, id, by, at)
	return out, wrap(op, err)
}

// ExpireFreezes lifts, as SystemActor at their expiry, the freezes not
// lifted yet whose expiry is at or before now, and returns them.
func (s *Store) ExpireFreezes(ctx context.Context, now time.Time) ([]Freeze, error) {
	out, err := queryAll[Freeze](ctx, s.db, `
		WITH f AS (
			UPDATE freezes SET lifted_by = $2, lifted_at = expires_at
			WHERE lifted_at IS NULL AND expires_at <= $1
			RETURNING *
		)
		SELECT `+freezeCols+` FROM f`+freezeJoins+` ORDER BY f.created_at, f.id`, now, SystemActor)
	return nonNil(out), wrap("expire freezes", err)
}
