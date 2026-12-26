package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	v1 "github.com/stackorder/stackorder/api/v1"
)

// PlanTextArtifactKey is the key, relative to the artifact store's prefix,
// under which the full plan text of a stack of a run is kept when the
// server has an artifact bucket.
func PlanTextArtifactKey(runID uuid.UUID, stackKey string) string {
	return runStackArtifactDir(runID, stackKey) + "plan.txt"
}

// PlanJSONArtifactKey is the artifact store key of the plan summary JSON
// kept next to PlanTextArtifactKey.
func PlanJSONArtifactKey(runID uuid.UUID, stackKey string) string {
	return runStackArtifactDir(runID, stackKey) + "plan.json"
}

// MaxArtifactPrefixLength is the longest artifact store key prefix, in
// bytes with its trailing slash, for which every key the server writes
// fits in the 1,024 bytes S3 allows in an object key.
const MaxArtifactPrefixLength = 256

const maxObjectKeyLength = 1024

func runStackArtifactDir(runID uuid.UUID, stackKey string) string {
	dir := "runs/" + runID.String() + "/"
	room := maxObjectKeyLength - MaxArtifactPrefixLength - len(dir) - len("/plan.json")
	return dir + v1.BoundedStackKeySlug(stackKey, room) + "/"
}

// LegacyPlanArtifactKeys returns the plan text and plan JSON keys under
// which a server that did not cut the slug stored the objects of stackKey,
// and false when they are PlanTextArtifactKey and PlanJSONArtifactKey, as
// for every key of up to 707 bytes.
func LegacyPlanArtifactKeys(runID uuid.UUID, stackKey string) (text, json string, ok bool) {
	dir := "runs/" + runID.String() + "/" + v1.StackKeySlug(stackKey) + "/"
	if dir == runStackArtifactDir(runID, stackKey) {
		return "", "", false
	}
	return dir + "plan.txt", dir + "plan.json", true
}

// MaxPlanTextBytes caps the plan text stored per stack; longer text is cut
// at a UTF-8 boundary and flagged as truncated.
const MaxPlanTextBytes = 256 << 10

var (
	runStatuses = []v1.RunStatus{
		v1.RunPending, v1.RunPlanning, v1.RunPlanned, v1.RunApplying,
		v1.RunApplied, v1.RunFailed, v1.RunUnconfirmed, v1.RunSuperseded, v1.RunCancelled,
	}
	stackStatuses = []v1.StackStatus{
		v1.StackPending, v1.StackPlanning, v1.StackPlanned, v1.StackApplying, v1.StackApplied,
		v1.StackFailed, v1.StackBlocked, v1.StackNoop, v1.StackUnconfirmed, v1.StackUnknown, v1.StackSkipped, v1.StackCancelled,
	}
	startedStatuses     = []string{string(v1.RunPlanning), string(v1.RunApplying)}
	terminalRunStatuses = statusesWhere(runStatuses, v1.RunStatus.Terminal)
	finishedRunStatuses = slices.Concat([]string{string(v1.RunPlanned)}, terminalRunStatuses)
	renderDueStatuses   = slices.DeleteFunc(slices.Clone(finishedRunStatuses), func(s string) bool { return s == string(v1.RunSuperseded) })
	finishedStackStates = slices.Concat([]string{string(v1.StackPlanned)}, statusesWhere(stackStatuses, v1.StackStatus.Terminal))
)

func statusesWhere[T ~string](all []T, keep func(T) bool) []string {
	var out []string
	for _, s := range all {
		if keep(s) {
			out = append(out, string(s))
		}
	}
	return out
}

// Run is one run of a repository at a commit.
type Run struct {
	ID                 uuid.UUID    `db:"id"`
	RepoID             int64        `db:"repo_id"`
	Repo               string       `db:"repo"`
	SHA                string       `db:"sha"`
	BaseSHA            string       `db:"base_sha"`
	PRNumber           int          `db:"pr_number"`
	Trigger            v1.Trigger   `db:"trigger"`
	Mode               v1.RunMode   `db:"mode"`
	Status             v1.RunStatus `db:"status"`
	RequestedBy        string       `db:"requested_by"`
	CancelledBy        string       `db:"cancelled_by"`
	CancelSettledAt    *time.Time   `db:"cancel_settled_at"`
	CancelInterrupt    bool         `db:"cancel_interrupt"`
	GraphID            *uuid.UUID   `db:"graph_id"`
	Waves              int          `db:"waves"`
	CurrentWave        int          `db:"current_wave"`
	Warnings           []string     `db:"warnings"`
	WorkflowRunID      int64        `db:"workflow_run_id"`
	WorkflowRunAttempt int          `db:"workflow_run_attempt"`
	// CheckRuns maps the names of the GitHub check runs created for the
	// run to their ids.
	CheckRuns map[string]int64 `db:"check_runs"`
	// CommentID is the id of the pull request comment that tracks an apply
	// run: nil until looked up and a positive id once posted. It is 0 only for
	// a terminal run that has no such comment and gets none; a run still in
	// progress whose comment is missing or no longer editable is given a new
	// one, so a stored 0 never suppresses a live run's comment.
	CommentID  *int64     `db:"comment_id"`
	CreatedAt  time.Time  `db:"created_at"`
	StartedAt  *time.Time `db:"started_at"`
	FinishedAt *time.Time `db:"finished_at"`
	// RenderDueAt is set when the run enters planned or a terminal status
	// other than superseded, to FinishedAt unless the run was finished
	// already, moved to the time of any later render of it in such a status
	// that fails, and cleared by the first render that succeeds after it;
	// while set, the run's check runs and comments on GitHub may lag its
	// status.
	RenderDueAt *time.Time `db:"render_due_at"`
	// Removed lists the stacks of the default-branch graph that a plan
	// run's head commit removes, as its resolution found them. It is nil
	// until a graph upload resolves the run, and empty but not nil when
	// that resolution found none.
	Removed    []v1.RemovedStack `db:"removed_stacks"`
	BreakGlass *v1.BreakGlass    `db:"break_glass"`
}

// ToV1 converts the row without its stacks; see RunDetail for the full
// view.
func (r Run) ToV1() v1.Run {
	out := v1.Run{
		ID:          r.ID.String(),
		Repo:        r.Repo,
		SHA:         r.SHA,
		BaseSHA:     r.BaseSHA,
		PRNumber:    r.PRNumber,
		Trigger:     r.Trigger,
		Mode:        r.Mode,
		Status:      r.Status,
		RequestedBy: r.RequestedBy,
		CancelledBy: r.CancelledBy,
		CreatedAt:   r.CreatedAt.UTC(),
		StartedAt:   utc(r.StartedAt),
		FinishedAt:  utc(r.FinishedAt),
		Waves:       r.Waves,
		CurrentWave: r.CurrentWave,
	}
	if len(r.Warnings) > 0 {
		out.Warnings = r.Warnings
	}
	if len(r.Removed) > 0 {
		out.Removed = r.Removed
	}
	out.BreakGlass = r.BreakGlass
	return out
}

// CreateRunParams describes a new run. Status defaults to pending.
type CreateRunParams struct {
	RepoID             int64
	SHA                string
	BaseSHA            string
	PRNumber           int
	Trigger            v1.Trigger
	Mode               v1.RunMode
	Status             v1.RunStatus
	RequestedBy        string
	WorkflowRunID      int64
	WorkflowRunAttempt int
	BreakGlass         *v1.BreakGlass
}

// RunFilter narrows ListRuns. Zero fields match everything.
type RunFilter struct {
	RepoID   int64
	PRNumber int
	SHA      string
	Status   v1.RunStatus
	Mode     v1.RunMode
	// Limit defaults to 50 and is capped at 500.
	Limit int
	// Cursor is the value returned by the previous page.
	Cursor string
}

const runCols = `r.id, r.repo_id, p.full_name AS repo, r.sha, r.base_sha, r.pr_number, r.trigger,
	r.mode, r.status, r.requested_by, r.graph_id, r.waves, r.current_wave, r.warnings,
	r.workflow_run_id, r.workflow_run_attempt, r.check_runs, r.created_at, r.started_at, r.finished_at,
	r.comment_id, r.render_due_at, r.removed_stacks, r.cancelled_by, r.cancel_settled_at, r.cancel_interrupt, r.break_glass`

const runSelect = `SELECT ` + runCols + ` FROM runs r JOIN repos p ON p.id = r.repo_id`

const runFromCTE = ` SELECT ` + runCols + ` FROM r JOIN repos p ON p.id = r.repo_id`

// CreateRun inserts a run. started_at and finished_at are stamped when the
// initial status implies them.
func (s *Store) CreateRun(ctx context.Context, p CreateRunParams) (Run, error) {
	const op = "create run"
	if p.RepoID == 0 || p.SHA == "" || p.Trigger == "" || p.Mode == "" {
		return Run{}, invalid(op, "repo, sha, trigger and mode are required")
	}
	if p.Status == "" {
		p.Status = v1.RunPending
	}
	out, err := queryOne[Run](ctx, s.db, `
		WITH r AS (
			INSERT INTO runs (repo_id, sha, base_sha, pr_number, trigger, mode, status, requested_by,
			                  workflow_run_id, workflow_run_attempt, started_at, finished_at, break_glass)
			VALUES ($1, $2, $3, $4, $5, $6, $7::text, $8, $9, $10,
			        CASE WHEN $7::text = ANY($11::text[]) THEN now() END,
			        CASE WHEN $7::text = ANY($12::text[]) THEN now() END, $13)
			RETURNING *
		)`+runFromCTE,
		p.RepoID, p.SHA, p.BaseSHA, p.PRNumber, p.Trigger, p.Mode, p.Status, p.RequestedBy,
		p.WorkflowRunID, p.WorkflowRunAttempt, startedStatuses, finishedRunStatuses, p.BreakGlass)
	return out, wrap(op, err)
}

// FindOpenRun returns the newest non-terminal run for the repository,
// commit, pull request (0 for none) and mode.
func (s *Store) FindOpenRun(ctx context.Context, repoID int64, sha string, prNumber int, mode v1.RunMode) (Run, error) {
	out, err := queryOne[Run](ctx, s.db, runSelect+`
		WHERE r.repo_id = $1 AND r.sha = $2 AND r.pr_number = $3 AND r.mode = $4
		  AND NOT (r.status = ANY($5::text[]))
		ORDER BY r.created_at DESC, r.id DESC LIMIT 1`,
		repoID, sha, prNumber, mode, terminalRunStatuses)
	return out, wrap("find open run", err)
}

// FindOrCreateRun returns the open run matching the parameters' repository,
// commit, pull request and mode, or creates one. Concurrent callers with the
// same identity serialise on a transaction-level advisory lock, so exactly
// one run is created.
func (s *Store) FindOrCreateRun(ctx context.Context, p CreateRunParams) (Run, bool, error) {
	var (
		out     Run
		created bool
	)
	key := fmt.Sprintf("run:%d:%s:%d:%s", p.RepoID, p.SHA, p.PRNumber, p.Mode)
	err := s.InTx(ctx, func(tx *Store) error {
		if _, err := tx.db.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key); err != nil {
			return wrap("find or create run: lock", err)
		}
		run, err := tx.FindOpenRun(ctx, p.RepoID, p.SHA, p.PRNumber, p.Mode)
		switch {
		case err == nil:
			out = run
			return nil
		case !errors.Is(err, ErrNotFound):
			return err
		}
		out, err = tx.CreateRun(ctx, p)
		created = err == nil
		return err
	})
	return out, created, err
}

// GetRun returns one run without its stacks.
func (s *Store) GetRun(ctx context.Context, id uuid.UUID) (Run, error) {
	out, err := queryOne[Run](ctx, s.db, runSelect+` WHERE r.id = $1`, id)
	return out, wrap("get run", err)
}

// ListRuns returns runs newest first and the cursor of the next page, empty
// on the last page.
func (s *Store) ListRuns(ctx context.Context, f RunFilter) ([]Run, string, error) {
	const op = "list runs"
	c, err := decodeCursor(op, f.Cursor)
	if err != nil {
		return nil, "", err
	}
	at, id := c.args()
	limit := pageSize(f.Limit)
	out, err := queryAll[Run](ctx, s.db, runSelect+`
		WHERE ($1::bigint = 0 OR r.repo_id = $1::bigint)
		  AND ($2::integer = 0 OR r.pr_number = $2::integer)
		  AND ($3::text = '' OR r.sha = $3::text)
		  AND ($4::text = '' OR r.status = $4::text)
		  AND ($5::text = '' OR r.mode = $5::text)
		  AND ($6::timestamptz IS NULL OR (r.created_at, r.id) < ($6::timestamptz, $7::uuid))
		ORDER BY r.created_at DESC, r.id DESC
		LIMIT $8`,
		f.RepoID, f.PRNumber, f.SHA, string(f.Status), string(f.Mode), at, id, limit+1)
	if err != nil {
		return nil, "", wrap(op, err)
	}
	var next string
	if len(out) > limit {
		out = out[:limit]
		last := out[limit-1]
		next = encodeCursor(last.CreatedAt, last.ID)
	}
	return out, next, nil
}

// RunCursor returns the ListRuns cursor that continues after run.
func RunCursor(run Run) string {
	return encodeCursor(run.CreatedAt, run.ID)
}

// MaxListedStackKeys caps the stack keys RunsToV1 lists per run.
const MaxListedStackKeys = 5

type runRollup struct {
	RunID         uuid.UUID `db:"run_id"`
	Stacks        int       `db:"stacks"`
	Keys          []string  `db:"keys"`
	Summarized    int       `db:"summarized"`
	Adds          int       `db:"adds"`
	Changes       int       `db:"changes"`
	Destroys      int       `db:"destroys"`
	Replaces      int       `db:"replaces"`
	Imports       int       `db:"imports"`
	Moves         int       `db:"moves"`
	Forgets       int       `db:"forgets"`
	OutputChanges int       `db:"output_changes"`
	Drifts        int       `db:"drifts"`
}

// RunsToV1 converts runs for a run list, with the stack count, the first
// stack keys and the summed plan summary of each. The stacks an apply run
// skips are left out.
func (s *Store) RunsToV1(ctx context.Context, runs []Run) ([]v1.Run, error) {
	if len(runs) == 0 {
		return []v1.Run{}, nil
	}
	ids := make([]uuid.UUID, len(runs))
	for i, r := range runs {
		ids[i] = r.ID
	}
	rollups, err := queryAll[runRollup](ctx, s.db, `
		SELECT rs.run_id, count(*) AS stacks,
		       (array_agg(s.key ORDER BY rs.wave, s.key))[1:$3] AS keys,
		       count(rs.summary) AS summarized,
		       COALESCE(sum(rs.adds), 0) AS adds,
		       COALESCE(sum(rs.changes), 0) AS changes,
		       COALESCE(sum(rs.destroys), 0) AS destroys,
		       COALESCE(sum(rs.replaces), 0) AS replaces,
		       COALESCE(sum((rs.summary->>'imports')::integer), 0) AS imports,
		       COALESCE(sum((rs.summary->>'moves')::integer), 0) AS moves,
		       COALESCE(sum((rs.summary->>'forgets')::integer), 0) AS forgets,
		       COALESCE(sum((rs.summary->>'output_changes')::integer), 0) AS output_changes,
		       COALESCE(sum((rs.summary->>'drifts')::integer), 0) AS drifts
		FROM run_stacks rs JOIN stacks s ON s.id = rs.stack_id
		WHERE rs.run_id = ANY($1::uuid[]) AND rs.status <> $2
		GROUP BY rs.run_id`, ids, v1.StackSkipped, MaxListedStackKeys)
	if err != nil {
		return nil, wrap("sum up runs", err)
	}
	byRun := make(map[uuid.UUID]runRollup, len(rollups))
	for _, r := range rollups {
		byRun[r.RunID] = r
	}
	out := make([]v1.Run, len(runs))
	for i, r := range runs {
		out[i] = r.ToV1()
		ru, ok := byRun[r.ID]
		if !ok {
			continue
		}
		out[i].StackCount, out[i].StackKeys = ru.Stacks, ru.Keys
		if ru.Summarized > 0 {
			out[i].Summary = &v1.PlanSummary{
				Adds: ru.Adds, Changes: ru.Changes, Destroys: ru.Destroys, Replaces: ru.Replaces,
				Imports: ru.Imports, Moves: ru.Moves, Forgets: ru.Forgets, OutputChanges: ru.OutputChanges,
				Drifts: ru.Drifts,
			}
		}
	}
	return out, nil
}

// UpdateRunStatus moves a run to status. started_at is stamped the first
// time the run enters planning or applying; finished_at is stamped when it
// enters planned or a terminal status and cleared when it starts again.
// render_due_at is stamped when it enters planned or a terminal status other
// than superseded, and cleared otherwise. When from is given the update only
// happens if the current status is one of them, and ErrConflict is returned
// otherwise.
func (s *Store) UpdateRunStatus(ctx context.Context, id uuid.UUID, status v1.RunStatus, from ...v1.RunStatus) (Run, error) {
	const op = "update run status"
	out, err := queryOne[Run](ctx, s.db, `
		WITH r AS (
			UPDATE runs SET
				status = $2::text,
				started_at = CASE WHEN $2::text = ANY($3::text[]) THEN COALESCE(started_at, now()) ELSE started_at END,
				finished_at = CASE WHEN $2::text = ANY($4::text[]) THEN COALESCE(finished_at, now()) ELSE NULL END,
				render_due_at = CASE WHEN $2::text = ANY($6::text[]) THEN now() END
			WHERE id = $1 AND (cardinality($5::text[]) = 0 OR status = ANY($5::text[]))
			RETURNING *
		)`+runFromCTE,
		id, status, startedStatuses, finishedRunStatuses, strs(from), renderDueStatuses)
	if errors.Is(err, pgx.ErrNoRows) && len(from) > 0 {
		return out, s.guardError(ctx, op, `SELECT 1 FROM runs WHERE id = $1`, id)
	}
	return out, wrap(op, err)
}

func (s *Store) CancelRun(ctx context.Context, id uuid.UUID, actor string, interrupt bool) (Run, error) {
	const op = "cancel run"
	out, err := queryOne[Run](ctx, s.db, `
		WITH r AS (
			UPDATE runs SET
				status = $2::text,
				cancelled_by = $3,
				cancel_interrupt = $5,
				finished_at = COALESCE(finished_at, now()),
				render_due_at = now()
			WHERE id = $1 AND NOT (status = ANY($4::text[]))
			RETURNING *
		)`+runFromCTE,
		id, v1.RunCancelled, actor, terminalRunStatuses, interrupt)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, s.guardError(ctx, op, `SELECT 1 FROM runs WHERE id = $1`, id)
	}
	return out, wrap(op, err)
}

func (s *Store) CancelRunStacks(ctx context.Context, runID uuid.UUID, from []v1.StackStatus, stackIDs ...uuid.UUID) ([]uuid.UUID, error) {
	rows, err := s.db.Query(ctx, `
		UPDATE run_stacks SET status = $2, finished_at = now(), updated_at = now()
		WHERE run_id = $1 AND status = ANY($3::text[])
		  AND (COALESCE(cardinality($4::uuid[]), 0) = 0 OR stack_id = ANY($4::uuid[]))
		RETURNING stack_id`, runID, v1.StackCancelled, strs(from), stackIDs)
	if err != nil {
		return nil, wrap("cancel run stacks", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	return out, wrap("cancel run stacks", err)
}

// UnsettledCancelledRuns returns a page of the cancelled runs that
// finished before the given time and have not settled, oldest first, after
// the run after (none for the first page), leaving out the repositories of
// suspended installations.
func (s *Store) UnsettledCancelledRuns(ctx context.Context, before time.Time, after *Run, limit int) ([]Run, error) {
	afterAt, afterID := time.Time{}, uuid.Nil
	if after != nil && after.FinishedAt != nil {
		afterAt, afterID = *after.FinishedAt, after.ID
	}
	out, err := queryAll[Run](ctx, s.db, runSelect+`
		JOIN installations i ON i.id = p.installation_id
		WHERE r.status = $1 AND r.cancel_settled_at IS NULL AND r.finished_at < $2 AND i.suspended_at IS NULL
		  AND (r.finished_at, r.id) > ($3, $4)
		ORDER BY r.finished_at, r.id
		LIMIT $5`, v1.RunCancelled, before, afterAt, afterID, limit)
	return out, wrap("list unsettled cancelled runs", err)
}

func (s *Store) ClaimCancelSettle(ctx context.Context, id uuid.UUID) (bool, error) {
	tag, err := s.db.Exec(ctx, `
		UPDATE runs SET cancel_settled_at = now()
		WHERE id = $1 AND status = $2 AND cancel_settled_at IS NULL`, id, v1.RunCancelled)
	if err != nil {
		return false, wrap("claim cancel settle", err)
	}
	return tag.RowsAffected() == 1, nil
}

func (s *Store) guardError(ctx context.Context, op, existsQuery string, args ...any) error {
	var one int
	err := s.db.QueryRow(ctx, existsQuery, args...).Scan(&one)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return notFound(op)
	case err != nil:
		return wrap(op, err)
	}
	return fmt.Errorf("store: %s: status guard failed: %w", op, ErrConflict)
}

// MarkRunRenderDue records that a render of the run failed while it was
// planned or in a terminal status other than superseded, moving its mark to
// now so the run waits behind runs marked since. A run in any other status
// is left alone.
func (s *Store) MarkRunRenderDue(ctx context.Context, id uuid.UUID) error {
	_, err := s.db.Exec(ctx, `
		UPDATE runs SET render_due_at = now()
		WHERE id = $1 AND status = ANY($2::text[])`, id, renderDueStatuses)
	return wrap("mark run render due", err)
}

// ClearRunRenderDue clears the run's render_due_at if it still holds at,
// the value the caller read before rendering, so a mark set since is kept.
func (s *Store) ClearRunRenderDue(ctx context.Context, id uuid.UUID, at time.Time) error {
	_, err := s.db.Exec(ctx, `UPDATE runs SET render_due_at = NULL WHERE id = $1 AND render_due_at = $2`, id, at)
	return wrap("clear run render due", err)
}

// RunsWithRenderDue returns up to limit runs whose render_due_at is before
// the given time, oldest mark first, leaving out the repositories of
// suspended installations.
func (s *Store) RunsWithRenderDue(ctx context.Context, before time.Time, limit int) ([]Run, error) {
	out, err := queryAll[Run](ctx, s.db, runSelect+`
		JOIN installations i ON i.id = p.installation_id
		WHERE r.render_due_at < $1 AND i.suspended_at IS NULL
		ORDER BY r.render_due_at, r.id
		LIMIT $2`, before, limit)
	return out, wrap("list runs with render due", err)
}

// CountRunsWithRenderDue counts the runs with a render_due_at, leaving out
// the repositories of suspended installations.
func (s *Store) CountRunsWithRenderDue(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRow(ctx, `
		SELECT count(*) FROM runs r
		JOIN repos p ON p.id = r.repo_id
		JOIN installations i ON i.id = p.installation_id
		WHERE r.render_due_at IS NOT NULL AND i.suspended_at IS NULL`).Scan(&n)
	return n, wrap("count runs with render due", err)
}

// SetRunGraph records the graph a run was resolved against, its number of
// waves and the resolution warnings.
func (s *Store) SetRunGraph(ctx context.Context, id, graphID uuid.UUID, waves int, warnings []string) error {
	return s.execOne(ctx, "set run graph", `
		UPDATE runs SET graph_id = $2, waves = $3, warnings = $4 WHERE id = $1`,
		id, graphID, waves, nonNil(warnings))
}

// SetRunRemoved records the stacks of the default-branch graph that the
// run's head commit removes; nil records that it removes none.
func (s *Store) SetRunRemoved(ctx context.Context, id uuid.UUID, removed []v1.RemovedStack) error {
	return s.execOne(ctx, "set run removed stacks", `
		UPDATE runs SET removed_stacks = $2 WHERE id = $1`,
		id, nonNil(removed))
}

// SetRunWave records the wave currently being applied.
func (s *Store) SetRunWave(ctx context.Context, id uuid.UUID, wave int) error {
	return s.execOne(ctx, "set run wave", `UPDATE runs SET current_wave = $2 WHERE id = $1`, id, wave)
}

// AdvanceRunWave moves the run's current wave forward to wave and reports
// whether it moved; a wave at or behind the current one is left alone, so
// concurrent callers can never move a run back.
func (s *Store) AdvanceRunWave(ctx context.Context, id uuid.UUID, wave int) (bool, error) {
	const op = "advance run wave"
	tag, err := s.db.Exec(ctx, `UPDATE runs SET current_wave = $2 WHERE id = $1 AND current_wave < $2`, id, wave)
	if err != nil {
		return false, wrap(op, err)
	}
	if tag.RowsAffected() == 1 {
		return true, nil
	}
	var one int
	if err := s.db.QueryRow(ctx, `SELECT 1 FROM runs WHERE id = $1`, id).Scan(&one); err != nil {
		return false, wrap(op, err)
	}
	return false, nil
}

// AddRunWarning appends a warning to a run unless it already carries it.
func (s *Store) AddRunWarning(ctx context.Context, id uuid.UUID, warning string) error {
	const op = "add run warning"
	if warning == "" {
		return invalid(op, "warning is required")
	}
	return s.execOne(ctx, op, `
		UPDATE runs SET warnings = CASE WHEN warnings @> jsonb_build_array($2::text) THEN warnings
		                                ELSE warnings || jsonb_build_array($2::text) END
		WHERE id = $1`, id, warning)
}

// SetRunWorkflowRun records the Actions workflow run and attempt that
// reported for a run.
func (s *Store) SetRunWorkflowRun(ctx context.Context, id uuid.UUID, workflowRunID int64, attempt int) error {
	return s.execOne(ctx, "set run workflow run", `
		UPDATE runs SET workflow_run_id = $2, workflow_run_attempt = $3 WHERE id = $1`,
		id, workflowRunID, attempt)
}

// SetRunCheckRun records the id of a GitHub check run created for a run
// under its check run name, replacing an id recorded before under the same
// name.
func (s *Store) SetRunCheckRun(ctx context.Context, id uuid.UUID, name string, checkRunID int64) error {
	const op = "set run check run"
	if name == "" || checkRunID <= 0 {
		return invalid(op, "name and a positive check run id are required")
	}
	return s.execOne(ctx, op, `
		UPDATE runs SET check_runs = check_runs || jsonb_build_object($2::text, $3::bigint) WHERE id = $1`,
		id, name, checkRunID)
}

// SetRunComment records the id of the pull request comment that tracks
// the run; 0 records that the run has no such comment and gets none.
func (s *Store) SetRunComment(ctx context.Context, id uuid.UUID, commentID int64) error {
	const op = "set run comment"
	if commentID < 0 {
		return invalid(op, "a non-negative comment id is required")
	}
	return s.execOne(ctx, op, `UPDATE runs SET comment_id = $2 WHERE id = $1`, id, commentID)
}

// FindRunByWorkflowRun returns the newest run of the repository that
// recorded workflowRunID as its Actions workflow run, or ErrNotFound.
func (s *Store) FindRunByWorkflowRun(ctx context.Context, repoID, workflowRunID int64) (Run, error) {
	const op = "find run by workflow run"
	if workflowRunID <= 0 {
		return Run{}, notFound(op)
	}
	out, err := queryOne[Run](ctx, s.db, runSelect+`
		WHERE r.repo_id = $1 AND r.workflow_run_id = $2
		ORDER BY r.created_at DESC, r.id DESC LIMIT 1`, repoID, workflowRunID)
	return out, wrap(op, err)
}

// ListRunsByPlanRun returns the plan runs of the repository, newest first,
// with a row whose plan was reported from the given attempt of an Actions
// workflow run.
func (s *Store) ListRunsByPlanRun(ctx context.Context, repoID, workflowRunID int64, attempt int) ([]Run, error) {
	if workflowRunID <= 0 || attempt <= 0 {
		return nil, nil
	}
	out, err := queryAll[Run](ctx, s.db, runSelect+`
		WHERE r.repo_id = $1 AND r.mode = 'plan'
		  AND r.id IN (SELECT rs.run_id FROM run_stacks rs WHERE rs.plan_run_id = $2 AND rs.plan_run_attempt = $3)
		ORDER BY r.created_at DESC, r.id DESC`, repoID, workflowRunID, attempt)
	return out, wrap("list runs by plan run", err)
}

// FindRunForStack returns the newest run of the repository in the given
// mode that was created at or after since and has a row for the stack.
func (s *Store) FindRunForStack(ctx context.Context, repoID int64, stackID uuid.UUID, mode v1.RunMode, since time.Time) (Run, error) {
	out, err := queryOne[Run](ctx, s.db, runSelect+`
		WHERE r.repo_id = $1 AND r.mode = $3 AND r.created_at >= $4
		  AND EXISTS (SELECT 1 FROM run_stacks rs WHERE rs.run_id = r.id AND rs.stack_id = $2)
		ORDER BY r.created_at DESC, r.id DESC LIMIT 1`, repoID, stackID, mode, since)
	return out, wrap("find run for stack", err)
}

// SupersedeRuns moves every non-terminal run of a pull request whose SHA
// differs from exceptSHA to superseded and returns how many moved. A zero
// prNumber matches nothing.
func (s *Store) SupersedeRuns(ctx context.Context, repoID int64, prNumber int, exceptSHA string) (int, error) {
	if prNumber <= 0 {
		return 0, nil
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE runs SET status = 'superseded', finished_at = COALESCE(finished_at, now()), render_due_at = NULL
		WHERE repo_id = $1 AND pr_number = $2 AND sha <> $3 AND NOT (status = ANY($4::text[]))`,
		repoID, prNumber, exceptSHA, terminalRunStatuses)
	if err != nil {
		return 0, wrap("supersede runs", err)
	}
	return int(tag.RowsAffected()), nil
}

func (s *Store) execOne(ctx context.Context, op, query string, args ...any) error {
	tag, err := s.db.Exec(ctx, query, args...)
	if err != nil {
		return wrap(op, err)
	}
	if tag.RowsAffected() == 0 {
		return notFound(op)
	}
	return nil
}

// RunStack is one stack's row inside a run, joined with the stack's
// identity.
type RunStack struct {
	RunID          uuid.UUID      `db:"run_id"`
	StackID        uuid.UUID      `db:"stack_id"`
	Key            string         `db:"key"`
	Path           string         `db:"path"`
	Workspace      string         `db:"workspace"`
	Wave           int            `db:"wave"`
	Mode           v1.RunMode     `db:"mode"`
	Status         v1.StackStatus `db:"status"`
	Reasons        []v1.Reason    `db:"reasons"`
	Environment    string         `db:"environment"`
	Adds           int            `db:"adds"`
	Changes        int            `db:"changes"`
	Destroys       int            `db:"destroys"`
	Replaces       int            `db:"replaces"`
	HasChanges     bool           `db:"has_changes"`
	ExitCode       *int           `db:"exit_code"`
	JobURL         string         `db:"job_url"`
	PlanArtifact   string         `db:"plan_artifact"`
	PlanRunID      int64          `db:"plan_run_id"`
	PlanRunAttempt int            `db:"plan_run_attempt"`
	// Tool and ToolVersion are what wrote the plan; an apply row copies them from its plan.
	Tool              v1.Tool         `db:"tool"`
	ToolVersion       string          `db:"tool_version"`
	Summary           *v1.PlanSummary `db:"summary"`
	PlanText          string          `db:"plan_text"`
	PlanTextTruncated bool            `db:"plan_text_truncated"`
	ErrorText         string          `db:"error_text"`
	// PlanURL points at the full plan text in the optional artifact store.
	PlanURL string `db:"plan_url"`
	// PlanOutput is the stack's effective plan_output setting.
	PlanOutput string `db:"plan_output"`
	// BlockedBy lists the failed predecessors of a blocked stack.
	BlockedBy []string `db:"blocked_by"`
	// Via lists the node keys through which the change reached the stack.
	Via []string `db:"via"`
	// ReplanAfter lists the earlier stacks of an apply run whose plans change outputs.
	ReplanAfter []string `db:"replan_after"`
	// ReplanRefused says the CLI refused to apply the new plan it made after
	// the ReplanAfter stacks applied; Summary and the plan text are that plan's.
	ReplanRefused bool `db:"replan_refused"`
	// NoRefresh says the plan skipped refreshing state; an apply row copies it from its plan.
	NoRefresh bool `db:"no_refresh"`
	// Variant is the plan variant a person requested; nil for an ordinary
	// plan. An apply row copies it from its plan.
	Variant *v1.PlanVariant `db:"variant"`
	// StateLock is the state lock the row's job failed to take.
	StateLock *v1.StateLockInfo `db:"state_lock"`
	// SourceRunID is the plan run an apply row's plan was taken from.
	SourceRunID *uuid.UUID `db:"source_run_id"`
	// DispatchID is the workflow dispatch the stack was sent in, if any.
	DispatchID *uuid.UUID `db:"dispatch_id"`
	StartedAt  *time.Time `db:"started_at"`
	FinishedAt *time.Time `db:"finished_at"`
	UpdatedAt  time.Time  `db:"updated_at"`
}

// Instance returns the instance the row's stack key names.
func (rs RunStack) Instance() string { return KeyInstance(rs.Key, rs.Path) }

// ToV1 converts the row; checks are attached by RunDetail.
func (rs RunStack) ToV1() v1.RunStack {
	out := v1.RunStack{
		StackID:      rs.StackID.String(),
		Key:          rs.Key,
		Path:         rs.Path,
		Instance:     rs.Instance(),
		Workspace:    rs.Workspace,
		Environment:  rs.Environment,
		Wave:         rs.Wave,
		Status:       rs.Status,
		Summary:      rs.Summary,
		ExitCode:     rs.ExitCode,
		JobURL:       rs.JobURL,
		PlanArtifact: rs.PlanArtifact,
		Tool:         rs.Tool,
		ToolVersion:  rs.ToolVersion,
		NoRefresh:    rs.NoRefresh,
		Variant:      rs.Variant,
		PlanText:     rs.PlanText,
		Truncated:    rs.PlanTextTruncated,
		StartedAt:    utc(rs.StartedAt),
		FinishedAt:   utc(rs.FinishedAt),
		PlanOutput:   rs.PlanOutput,
		PlanURL:      rs.PlanURL,
		StateLock:    rs.StateLock,
	}
	out.ErrorText, _ = truncateUTF8(rs.ErrorText, v1.MaxRunStackErrorText)
	if len(rs.Reasons) > 0 {
		out.Reasons = rs.Reasons
	}
	if len(rs.BlockedBy) > 0 {
		out.BlockedBy = rs.BlockedBy
	}
	if len(rs.ReplanAfter) > 0 {
		out.ReplanAfter = rs.ReplanAfter
	}
	return out
}

// RunStackPatch lists the fields UpdateRunStack changes; nil fields are
// kept.
type RunStackPatch struct {
	Status *v1.StackStatus
	// IfStatus, when non-empty, applies the patch only if the current status
	// is one of these; otherwise UpdateRunStack returns ErrConflict.
	IfStatus []v1.StackStatus
	// IfPlanRunID and IfPlanRunAttempt also require the row's recorded plan run and attempt.
	IfPlanRunID      *int64
	IfPlanRunAttempt *int
	Mode             *v1.RunMode
	Wave             *int
	// Environment set to "" stores v1.DefaultEnvironment.
	Environment    *string
	Summary        *v1.PlanSummary
	HasChanges     *bool
	ExitCode       *int
	ReplanRefused  *bool
	JobURL         *string
	PlanArtifact   *string
	PlanRunID      *int64
	PlanRunAttempt *int
	Tool           *v1.Tool
	ToolVersion    *string
	NoRefresh      *bool
	// Variant records the plan variant an apply job without one on its row
	// planned with.
	Variant *v1.PlanVariant
	// SetStateLock replaces the recorded state lock with StateLock, and
	// clears it when StateLock is nil.
	SetStateLock bool
	StateLock    *v1.StateLockInfo
	// PlanText replaces the stored text, cut to MaxPlanTextBytes.
	PlanText *string
	// PlanTextTruncated says the sender already truncated PlanText.
	PlanTextTruncated *bool
	ErrorText         *string
	// PlanURL replaces the link to the full plan text.
	PlanURL *string
	// BlockedBy replaces the list of failed predecessors.
	BlockedBy *[]string
	// DispatchID records the dispatch the stack was sent in.
	DispatchID *uuid.UUID
	// StartedAt sets started_at when the row has none and the patch does
	// not start the stack itself.
	StartedAt *time.Time
}

const runStackColsHead = `rs.run_id, rs.stack_id, s.key, s.path, s.workspace, rs.wave, rs.mode, rs.status,
	rs.reasons, rs.environment, rs.adds, rs.changes, rs.destroys, rs.replaces, rs.has_changes,
	rs.exit_code, rs.job_url, rs.plan_artifact, rs.plan_run_id, rs.plan_run_attempt, rs.tool, rs.tool_version, rs.no_refresh, rs.variant, rs.state_lock, rs.summary, `

const runStackColsTail = `, rs.plan_text_truncated, rs.error_text, rs.plan_url, rs.plan_output, rs.blocked_by,
	rs.via, rs.replan_after, rs.replan_refused, rs.source_run_id, rs.dispatch_id, rs.started_at, rs.finished_at, rs.updated_at`

const runStackCols = runStackColsHead + `COALESCE(rs.plan_text, '') AS plan_text` + runStackColsTail

const runStackColsNoText = runStackColsHead + `'' AS plan_text` + runStackColsTail

// UpsertRunStacks records the affected stacks of a run. New rows take the
// given status (pending by default) and mode (the run's by default), and
// the given summary, change flag, plan artifact, plan run, source run, plan tool, refresh and variant, which is how
// an apply run inherits its plans; existing rows only have their wave,
// reasons, via, replan_after, environment and plan output refreshed, so results already
// reported are kept. An empty environment is v1.DefaultEnvironment.
func (s *Store) UpsertRunStacks(ctx context.Context, runID uuid.UUID, stacks []RunStack) error {
	if len(stacks) == 0 {
		return nil
	}
	sorted := slices.Clone(stacks)
	slices.SortFunc(sorted, func(a, b RunStack) int { return cmp.Compare(a.StackID.String(), b.StackID.String()) })
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		b := &pgx.Batch{}
		for _, rs := range sorted {
			b.Queue(`
				INSERT INTO run_stacks (run_id, stack_id, wave, mode, status, reasons, environment, plan_output,
				                        summary, adds, changes, destroys, replaces, has_changes, plan_artifact, plan_run_id, via, replan_after, source_run_id,
				                        tool, tool_version, no_refresh, variant)
				VALUES ($1, $2, $3,
				        COALESCE(NULLIF($4::text, ''), (SELECT mode FROM runs WHERE id = $1), 'plan'),
				        COALESCE(NULLIF($5::text, ''), 'pending'), $6::text[], $7, $8,
				        $9::jsonb, $10, $11, $12, $13, $14, $15, $16, $17::text[], $18::text[], $19::uuid, $20, $21, $22, $23::jsonb)
				ON CONFLICT (run_id, stack_id) DO UPDATE SET
					wave = EXCLUDED.wave,
					reasons = EXCLUDED.reasons,
					via = EXCLUDED.via,
					replan_after = EXCLUDED.replan_after,
					environment = EXCLUDED.environment,
					plan_output = EXCLUDED.plan_output,
					updated_at = now()`,
				runID, rs.StackID, rs.Wave, string(rs.Mode), string(rs.Status), strs(nonNil(rs.Reasons)),
				environmentOrDefault(rs.Environment), rs.PlanOutput,
				rs.Summary, rs.Adds, rs.Changes, rs.Destroys, rs.Replaces, rs.HasChanges, rs.PlanArtifact, rs.PlanRunID,
				nonNil(rs.Via), nonNil(rs.ReplanAfter), rs.SourceRunID, string(rs.Tool), rs.ToolVersion, rs.NoRefresh, rs.Variant)
		}
		return tx.SendBatch(ctx, b).Close()
	})
	return wrap("upsert run stacks", err)
}

// UpdateRunStack applies a patch to one stack row and returns it with its
// plan text. Entering planning or applying stamps started_at and clears
// finished_at; entering planned or a terminal status stamps finished_at.
func (s *Store) UpdateRunStack(ctx context.Context, runID, stackID uuid.UUID, p RunStackPatch) (RunStack, error) {
	const op = "update run stack"
	var adds, changes, destroys, replaces *int
	if p.Summary != nil {
		adds, changes, destroys, replaces = &p.Summary.Adds, &p.Summary.Changes, &p.Summary.Destroys, &p.Summary.Replaces
	}
	if p.Environment != nil {
		env := environmentOrDefault(*p.Environment)
		p.Environment = &env
	}
	truncated := p.PlanTextTruncated
	var text *string
	if p.PlanText != nil {
		t, cut := truncateUTF8(*p.PlanText, MaxPlanTextBytes)
		flag := cut || (p.PlanTextTruncated != nil && *p.PlanTextTruncated)
		text, truncated = &t, &flag
	}
	out, err := queryOne[RunStack](ctx, s.db, `
		WITH rs AS (
			UPDATE run_stacks SET
				status = COALESCE($3::text, status),
				mode = COALESCE($4::text, mode),
				wave = COALESCE($5::integer, wave),
				environment = COALESCE($6::text, environment),
				summary = COALESCE($7::jsonb, summary),
				adds = COALESCE($8::integer, adds),
				changes = COALESCE($9::integer, changes),
				destroys = COALESCE($10::integer, destroys),
				replaces = COALESCE($11::integer, replaces),
				has_changes = COALESCE($12::boolean, has_changes),
				exit_code = COALESCE($13::integer, exit_code),
				replan_refused = COALESCE($27::boolean, replan_refused),
				job_url = COALESCE($14::text, job_url),
				plan_artifact = COALESCE($15::text, plan_artifact),
				plan_run_id = COALESCE($16::bigint, plan_run_id),
				plan_run_attempt = COALESCE($28::integer, plan_run_attempt),
				tool = COALESCE($31::text, tool),
				tool_version = COALESCE($32::text, tool_version),
				no_refresh = COALESCE($33::boolean, no_refresh),
				variant = COALESCE($34::jsonb, variant),
				state_lock = CASE WHEN $35::boolean THEN $36::jsonb ELSE state_lock END,
				plan_text = COALESCE($17::text, plan_text),
				plan_text_truncated = COALESCE($18::boolean, plan_text_truncated),
				error_text = COALESCE($19::text, error_text),
				plan_url = COALESCE($23::text, plan_url),
				blocked_by = COALESCE($24::text[], blocked_by),
				dispatch_id = COALESCE($25::uuid, dispatch_id),
				started_at = CASE
					WHEN $3::text IS NOT NULL AND $3::text <> status AND $3::text = ANY($20::text[]) THEN now()
					WHEN $26::timestamptz IS NOT NULL THEN COALESCE(started_at, $26::timestamptz)
					ELSE started_at END,
				finished_at = CASE
					WHEN $3::text IS NULL OR $3::text = status THEN finished_at
					WHEN $3::text = ANY($21::text[]) THEN now()
					ELSE NULL END,
				updated_at = now()
			WHERE run_id = $1 AND stack_id = $2
			  AND (cardinality($22::text[]) = 0 OR status = ANY($22::text[]))
			  AND ($29::bigint IS NULL OR plan_run_id = $29::bigint)
			  AND ($30::integer IS NULL OR plan_run_attempt = $30::integer)
			RETURNING *
		)
		SELECT `+runStackCols+` FROM rs JOIN stacks s ON s.id = rs.stack_id`,
		runID, stackID, p.Status, p.Mode, p.Wave, p.Environment, p.Summary,
		adds, changes, destroys, replaces, p.HasChanges, p.ExitCode, p.JobURL, p.PlanArtifact,
		p.PlanRunID, text, truncated, p.ErrorText, startedStatuses, finishedStackStates, strs(p.IfStatus),
		p.PlanURL, p.BlockedBy, p.DispatchID, p.StartedAt, p.ReplanRefused, p.PlanRunAttempt,
		p.IfPlanRunID, p.IfPlanRunAttempt, p.Tool, p.ToolVersion, p.NoRefresh, p.Variant, p.SetStateLock, p.StateLock)
	if errors.Is(err, pgx.ErrNoRows) && (len(p.IfStatus) > 0 || p.IfPlanRunID != nil || p.IfPlanRunAttempt != nil) {
		return out, s.guardError(ctx, op, `SELECT 1 FROM run_stacks WHERE run_id = $1 AND stack_id = $2`, runID, stackID)
	}
	return out, wrap(op, err)
}

func environmentOrDefault(env string) string {
	if env == "" {
		return v1.DefaultEnvironment
	}
	return env
}

func truncateUTF8(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// GetRunStack returns one stack row of a run including its plan text.
func (s *Store) GetRunStack(ctx context.Context, runID, stackID uuid.UUID) (RunStack, error) {
	out, err := queryOne[RunStack](ctx, s.db, `
		SELECT `+runStackCols+` FROM run_stacks rs JOIN stacks s ON s.id = rs.stack_id
		WHERE rs.run_id = $1 AND rs.stack_id = $2`, runID, stackID)
	return out, wrap("get run stack", err)
}

// GetRunStacks returns every stack row of a run ordered by wave and key.
// PlanText is left empty to keep the result small; use GetRunStack for it.
func (s *Store) GetRunStacks(ctx context.Context, runID uuid.UUID) ([]RunStack, error) {
	out, err := queryAll[RunStack](ctx, s.db, `
		SELECT `+runStackColsNoText+` FROM run_stacks rs JOIN stacks s ON s.id = rs.stack_id
		WHERE rs.run_id = $1 ORDER BY rs.wave, s.key`, runID)
	return out, wrap("get run stacks", err)
}

// GetRunStacksWithText returns every stack row of a run ordered by wave
// and key, plan text included, for rendering the sticky comment.
func (s *Store) GetRunStacksWithText(ctx context.Context, runID uuid.UUID) ([]RunStack, error) {
	out, err := queryAll[RunStack](ctx, s.db, `
		SELECT `+runStackCols+` FROM run_stacks rs JOIN stacks s ON s.id = rs.stack_id
		WHERE rs.run_id = $1 ORDER BY rs.wave, s.key`, runID)
	return out, wrap("get run stacks with text", err)
}

// RunDetail assembles the API view of a run: the run, its stack rows
// without plan text, each stack's named checks and the lock on it now.
func (s *Store) RunDetail(ctx context.Context, id uuid.UUID) (v1.Run, error) {
	run, err := s.GetRun(ctx, id)
	if err != nil {
		return v1.Run{}, err
	}
	stacks, err := s.GetRunStacks(ctx, id)
	if err != nil {
		return v1.Run{}, err
	}
	checks, err := s.ListChecks(ctx, id)
	if err != nil {
		return v1.Run{}, err
	}
	locks, err := s.ListLocks(ctx, run.RepoID)
	if err != nil {
		return v1.Run{}, err
	}
	byStack := map[uuid.UUID][]v1.Check{}
	for _, c := range checks {
		byStack[c.StackID] = append(byStack[c.StackID], c.ToV1())
	}
	lockOf := make(map[uuid.UUID]v1.LockInfo, len(locks))
	for _, l := range locks {
		lockOf[l.StackID] = l.ToV1()
	}
	out := run.ToV1()
	out.Stacks = make([]v1.RunStack, len(stacks))
	for i, rs := range stacks {
		out.Stacks[i] = rs.ToV1()
		out.Stacks[i].Checks = byStack[rs.StackID]
		if l, ok := lockOf[rs.StackID]; ok {
			out.Stacks[i].Lock = &l
		}
	}
	return out, nil
}

// StackRun is a stack row together with the run it belongs to, as listed
// in a stack's history.
type StackRun struct {
	RunStack
	SHA          string       `db:"sha"`
	PRNumber     int          `db:"pr_number"`
	Trigger      v1.Trigger   `db:"trigger"`
	RunMode      v1.RunMode   `db:"run_mode"`
	RunStatus    v1.RunStatus `db:"run_status"`
	RunCreatedAt time.Time    `db:"run_created_at"`
}

// ToV1 converts the row to a reference for the stack page.
func (sr StackRun) ToV1() v1.RunStackRef {
	return v1.RunStackRef{
		RunID:      sr.RunID.String(),
		SHA:        sr.SHA,
		PRNumber:   sr.PRNumber,
		Status:     sr.Status,
		Summary:    sr.Summary,
		FinishedAt: utc(sr.FinishedAt),
		JobURL:     sr.JobURL,
		StateLock:  sr.StateLock,
	}
}

const stackRunSelect = `
	SELECT ` + runStackColsNoText + `, r.sha, r.pr_number, r.trigger, r.mode AS run_mode,
	       r.status AS run_status, r.created_at AS run_created_at
	FROM run_stacks rs
	JOIN stacks s ON s.id = rs.stack_id
	JOIN runs r ON r.id = rs.run_id`

// LatestRunStackForStack returns the stack's row in its newest run whose
// last operation on the stack had the given mode, optionally restricted to
// some statuses.
func (s *Store) LatestRunStackForStack(ctx context.Context, stackID uuid.UUID, mode v1.RunMode, statuses ...v1.StackStatus) (StackRun, error) {
	out, err := queryOne[StackRun](ctx, s.db, stackRunSelect+`
		WHERE rs.stack_id = $1 AND rs.mode = $2
		  AND (cardinality($3::text[]) = 0 OR rs.status = ANY($3::text[]))
		ORDER BY r.created_at DESC, r.id DESC LIMIT 1`, stackID, mode, strs(statuses))
	return out, wrap("latest run stack for stack", err)
}

// StateLockSkew is how far apart the clock of the job that created a state
// lock and the server's may be when ProbableStateLockHolder matches them.
const StateLockSkew = time.Minute

// ProbableStateLockHolder returns the row of the stack, outside run
// exclude, whose job most probably created a state lock at created: of the
// rows that had started by then and had not finished before it, and that
// are unknown, planning, applying or cancelled or belong to a superseded or
// cancelled run, the one that started last. Both bounds allow
// StateLockSkew. It is a match by time, not a proof.
func (s *Store) ProbableStateLockHolder(ctx context.Context, stackID, exclude uuid.UUID, created time.Time) (StackRun, error) {
	out, err := queryOne[StackRun](ctx, s.db, stackRunSelect+`
		WHERE rs.stack_id = $1 AND rs.run_id <> $2
		  AND rs.started_at <= $3
		  AND (rs.finished_at IS NULL OR rs.finished_at >= $4)
		  AND (rs.status = ANY($5::text[]) OR r.status = ANY($6::text[]))
		ORDER BY rs.started_at DESC, r.id DESC LIMIT 1`,
		stackID, exclude, created.Add(StateLockSkew), created.Add(-StateLockSkew), strs(stateLockHolderStatuses), strs(stateLockHolderRunStatuses))
	return out, wrap("probable state lock holder", err)
}

var (
	stateLockHolderStatuses    = []v1.StackStatus{v1.StackUnknown, v1.StackPlanning, v1.StackApplying, v1.StackCancelled}
	stateLockHolderRunStatuses = []v1.RunStatus{v1.RunSuperseded, v1.RunCancelled}
)

// StackHistory returns the stack's rows across runs, newest run first, and
// the cursor of the next page.
func (s *Store) StackHistory(ctx context.Context, stackID uuid.UUID, limit int, cursor string) ([]StackRun, string, error) {
	const op = "stack history"
	c, err := decodeCursor(op, cursor)
	if err != nil {
		return nil, "", err
	}
	at, id := c.args()
	size := pageSize(limit)
	out, err := queryAll[StackRun](ctx, s.db, stackRunSelect+`
		WHERE rs.stack_id = $1
		  AND ($2::timestamptz IS NULL OR (r.created_at, r.id) < ($2::timestamptz, $3::uuid))
		ORDER BY r.created_at DESC, r.id DESC LIMIT $4`, stackID, at, id, size+1)
	if err != nil {
		return nil, "", wrap(op, err)
	}
	var next string
	if len(out) > size {
		out = out[:size]
		last := out[size-1]
		next = encodeCursor(last.RunCreatedAt, last.RunID)
	}
	return out, next, nil
}
