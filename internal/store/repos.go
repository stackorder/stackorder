package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	v1 "github.com/stackorder/stackorder/api/v1"
)

// Repo is a repository the App is installed on.
type Repo struct {
	ID             int64          `db:"id"`
	InstallationID int64          `db:"installation_id"`
	Account        string         `db:"account"`
	FullName       string         `db:"full_name"`
	DefaultBranch  string         `db:"default_branch"`
	Config         *v1.RepoConfig `db:"config"`
	ConfigSHA      string         `db:"config_sha"`
	Private        bool           `db:"private"`
	Suspended      bool           `db:"suspended"`
	Archived       bool           `db:"archived"`
	// DefaultGraphID is the graph of the pull request merged last, which
	// stands for the default branch; nil until a merge is seen.
	DefaultGraphID *uuid.UUID `db:"default_graph_id"`
	CreatedAt      time.Time  `db:"created_at"`
	UpdatedAt      time.Time  `db:"updated_at"`
}

// RepoParams are the GitHub-owned fields of a repository.
type RepoParams struct {
	ID             int64
	InstallationID int64
	FullName       string
	// DefaultBranch keeps the stored value when empty; new rows default to
	// "main".
	DefaultBranch string
	Private       bool
	// Archived keeps the stored value when nil; new rows default to false.
	Archived *bool
}

const repoSelect = `
	SELECT r.id, r.installation_id, i.account, r.full_name, r.default_branch, r.config,
	       r.config_sha, r.private, i.suspended_at IS NOT NULL AS suspended, r.archived,
	       r.default_graph_id, r.created_at, r.updated_at
	FROM repos r JOIN installations i ON i.id = r.installation_id`

// UpsertRepo creates the repository or refreshes its GitHub fields, keeping
// the stored configuration. GitHub ids are stable across renames, so a
// different stale row holding the same full name is renamed out of the way.
// Concurrent upserts of one full name run one after the other.
func (s *Store) UpsertRepo(ctx context.Context, p RepoParams) (Repo, error) {
	const op = "upsert repo"
	if p.ID == 0 || p.FullName == "" {
		return Repo{}, invalid(op, "id and full name are required")
	}
	var out Repo
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if err := claimRepoName(ctx, tx, p.ID, p.FullName); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO repos (id, installation_id, full_name, default_branch, private, archived)
			VALUES ($1, $2, $3, COALESCE(NULLIF($4, ''), 'main'), $5, COALESCE($6::boolean, false))
			ON CONFLICT (id) DO UPDATE SET
				installation_id = EXCLUDED.installation_id,
				full_name = EXCLUDED.full_name,
				default_branch = CASE WHEN $4 = '' THEN repos.default_branch ELSE EXCLUDED.default_branch END,
				private = EXCLUDED.private,
				archived = COALESCE($6::boolean, repos.archived),
				updated_at = now()`,
			p.ID, p.InstallationID, p.FullName, p.DefaultBranch, p.Private, p.Archived); err != nil {
			return err
		}
		var err error
		out, err = queryOne[Repo](ctx, tx, repoSelect+` WHERE r.id = $1`, p.ID)
		return err
	})
	return out, wrap(op, err)
}

// claimRepoName takes the lock UpsertRepo and RenameRepo hold on a full
// name and moves aside a stale row of a different repository holding it.
func claimRepoName(ctx context.Context, tx pgx.Tx, id int64, fullName string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('repo:' || lower($1), 0))`, fullName); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
		UPDATE repos SET full_name = full_name || '~' || id::text, updated_at = now()
		WHERE lower(full_name) = lower($2) AND id <> $1`, id, fullName)
	return err
}

// RenameRepo records the full name GitHub now gives a stored repository,
// keeping every other field, as UpsertRepo would move a stale row holding
// the name aside. When installationID is not 0 and names an installation
// the store knows, the repository is also moved to it; an unknown one
// keeps the stored installation. An unknown repository is ErrNotFound.
func (s *Store) RenameRepo(ctx context.Context, id int64, fullName string, installationID int64) (Repo, error) {
	const op = "rename repo"
	if id == 0 || fullName == "" {
		return Repo{}, invalid(op, "id and full name are required")
	}
	var out Repo
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if err := claimRepoName(ctx, tx, id, fullName); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE repos SET
				full_name = $2,
				installation_id = COALESCE((SELECT i.id FROM installations i WHERE i.id = $3), installation_id),
				updated_at = now()
			WHERE id = $1`, id, fullName, installationID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		out, err = queryOne[Repo](ctx, tx, repoSelect+` WHERE r.id = $1`, id)
		return err
	})
	return out, wrap(op, err)
}

// SetRepoDefaultBranch records a repository's default branch, keeping its
// name and installation, which only UpsertRepo and RenameRepo write. An
// unknown repository is ErrNotFound.
func (s *Store) SetRepoDefaultBranch(ctx context.Context, id int64, branch string) (Repo, error) {
	const op = "set repo default branch"
	if id == 0 || branch == "" {
		return Repo{}, invalid(op, "id and branch are required")
	}
	var out Repo
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE repos SET default_branch = $2, updated_at = now() WHERE id = $1`, id, branch)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		out, err = queryOne[Repo](ctx, tx, repoSelect+` WHERE r.id = $1`, id)
		return err
	})
	return out, wrap(op, err)
}

// GetRepo returns one repository by GitHub id.
func (s *Store) GetRepo(ctx context.Context, id int64) (Repo, error) {
	out, err := queryOne[Repo](ctx, s.db, repoSelect+` WHERE r.id = $1`, id)
	return out, wrap("get repo", err)
}

// GetRepoByName returns one repository by "owner/repo", ignoring case.
func (s *Store) GetRepoByName(ctx context.Context, fullName string) (Repo, error) {
	out, err := queryOne[Repo](ctx, s.db, repoSelect+` WHERE lower(r.full_name) = lower($1)`, fullName)
	return out, wrap("get repo by name", err)
}

// ListRepos returns repositories ordered by full name. When accounts are
// given, only repositories of installations on those accounts are listed;
// an empty account name matches nothing.
func (s *Store) ListRepos(ctx context.Context, accounts ...string) ([]Repo, error) {
	out, err := queryAll[Repo](ctx, s.db, repoSelect+`
		WHERE $1::boolean OR lower(i.account) = ANY($2::text[])
		ORDER BY r.full_name`, len(accounts) == 0, lowerAll(accounts))
	return out, wrap("list repos", err)
}

// SetRepoArchived records whether GitHub has the repository archived; an
// unknown repository is ErrNotFound.
func (s *Store) SetRepoArchived(ctx context.Context, id int64, archived bool) error {
	return s.execOne(ctx, "set repo archived", `
		UPDATE repos SET archived = $2, updated_at = now() WHERE id = $1`, id, archived)
}

// UpdateRepoConfig stores the parsed default branch stackorder.yaml and the
// commit it was read at.
func (s *Store) UpdateRepoConfig(ctx context.Context, id int64, cfg *v1.RepoConfig, sha string) error {
	tag, err := s.db.Exec(ctx, `
		UPDATE repos SET config = $2, config_sha = $3, updated_at = now() WHERE id = $1`,
		id, cfg, sha)
	if err != nil {
		return wrap("update repo config", err)
	}
	if tag.RowsAffected() == 0 {
		return notFound("update repo config")
	}
	return nil
}

// SetDefaultGraph records the graph that stands for the repository's
// default branch and reconciles stacks.removed_at to the change: a stack
// the previous default graph listed and this one does not is stamped
// removed, and a stack this graph lists has removed_at cleared, so the
// stack lists and /v1/overview follow the default branch. It returns the
// stacks this change stamped removed, with their removal time, and those
// it restored; a stack that was already removed is not returned again.
// The graph must belong to the repository, or ErrNotFound is returned and
// no stack is touched.
func (s *Store) SetDefaultGraph(ctx context.Context, repoID int64, graphID uuid.UUID) (DefaultGraphChange, error) {
	const op = "set default graph"
	var change DefaultGraphChange
	err := s.InTx(ctx, func(tx *Store) error {
		var old *uuid.UUID
		if err := tx.db.QueryRow(ctx, `SELECT default_graph_id FROM repos WHERE id = $1 FOR UPDATE`, repoID).Scan(&old); err != nil {
			return wrap(op, err)
		}
		if err := tx.execOne(ctx, op, `
			UPDATE repos SET default_graph_id = $2, updated_at = now()
			WHERE id = $1 AND EXISTS (SELECT 1 FROM graphs g WHERE g.id = $2 AND g.repo_id = $1)`,
			repoID, graphID); err != nil {
			return err
		}
		var err error
		change, err = tx.reconcileRemovedStacks(ctx, repoID, old, graphID)
		return err
	})
	if err != nil {
		return DefaultGraphChange{}, err
	}
	return change, nil
}

// MergeGraph is what CaptureMergeGraph keeps for one merge: the
// default-branch graph from before it, nil when there was none, and whether
// SetMergeDefaultGraph has since recorded the merge's own graph.
type MergeGraph struct {
	Previous *v1.Graph
	Recorded bool
}

// CaptureMergeGraph keeps the repository's current default-branch graph as
// the graph from before the merge of pull request pr at mergeSHA, unless that
// merge already has one, and returns what is kept for it, so every attempt to
// handle the merge reads the graph the first one captured.
func (s *Store) CaptureMergeGraph(ctx context.Context, repoID int64, pr int, mergeSHA string) (MergeGraph, error) {
	const op = "capture merge graph"
	var (
		prev *uuid.UUID
		out  MergeGraph
	)
	err := s.db.QueryRow(ctx, `
		WITH ins AS (
			INSERT INTO merge_default_graphs (repo_id, pr_number, merge_sha, previous_graph_id)
			SELECT id, $2, $3, default_graph_id FROM repos WHERE id = $1
			ON CONFLICT (repo_id, pr_number, merge_sha) DO NOTHING
			RETURNING previous_graph_id, recorded
		)
		SELECT previous_graph_id, recorded FROM ins
		UNION ALL
		SELECT previous_graph_id, recorded FROM merge_default_graphs
		WHERE repo_id = $1 AND pr_number = $2 AND merge_sha = $3
		LIMIT 1`, repoID, pr, mergeSHA).Scan(&prev, &out.Recorded)
	if err != nil {
		return MergeGraph{}, wrap(op, err)
	}
	if prev != nil {
		if out.Previous, err = s.GetGraphByID(ctx, *prev); err != nil {
			return MergeGraph{}, err
		}
	}
	return out, nil
}

// SetMergeDefaultGraph records graphID as the default-branch graph for the
// merge of pull request pr at mergeSHA, as SetDefaultGraph does, and marks
// the graph CaptureMergeGraph kept for that merge as recorded.
func (s *Store) SetMergeDefaultGraph(ctx context.Context, repoID int64, pr int, mergeSHA string, graphID uuid.UUID) (DefaultGraphChange, error) {
	const op = "set merge default graph"
	var change DefaultGraphChange
	err := s.InTx(ctx, func(tx *Store) error {
		var err error
		if change, err = tx.SetDefaultGraph(ctx, repoID, graphID); err != nil {
			return err
		}
		_, err = tx.db.Exec(ctx, `
			UPDATE merge_default_graphs SET recorded = true
			WHERE repo_id = $1 AND pr_number = $2 AND merge_sha = $3`, repoID, pr, mergeSHA)
		return wrap(op, err)
	})
	if err != nil {
		return DefaultGraphChange{}, err
	}
	return change, nil
}

// GetDefaultGraph returns the repository's default-branch graph and its id,
// or ErrNotFound when none was recorded.
func (s *Store) GetDefaultGraph(ctx context.Context, repoID int64) (*v1.Graph, uuid.UUID, error) {
	return s.loadGraph(ctx, "get default graph", graphSelect+`
		JOIN repos d ON d.default_graph_id = g.id WHERE d.id = $1`, repoID)
}

// DeleteRepo removes a repository and everything recorded for it, queueing
// the plan objects its runs kept in the artifact store for removal in the
// same transaction. The stack rows are deleted explicitly first and their
// objects queued from the deleted rows, so a plan_url a concurrent result
// records up to the moment of deletion is captured rather than escaping
// through the cascade. Only a repository stored under installationID is
// deleted, so a removal from the installation a repository was transferred
// away from leaves it under its new one; it reports whether one was.
func (s *Store) DeleteRepo(ctx context.Context, installationID, id int64) (bool, error) {
	var deleted bool
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT true FROM repos WHERE id = $1 AND installation_id = $2 FOR UPDATE`, id, installationID).Scan(&deleted)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			WITH deleted AS (
				DELETE FROM run_stacks rs
				USING runs r, stacks s
				WHERE rs.run_id = r.id AND r.repo_id = $1 AND s.id = rs.stack_id
				RETURNING rs.run_id, s.key AS stack_key, rs.plan_url
			)
			INSERT INTO object_deletions (run_id, stack_key)
			SELECT run_id, stack_key FROM deleted WHERE plan_url <> ''
			ON CONFLICT (run_id, stack_key) DO NOTHING`, id); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM repos WHERE id = $1`, id)
		return err
	})
	if err != nil {
		return false, wrap("delete repo", err)
	}
	return deleted, nil
}

func lowerAll(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v != "" {
			out = append(out, strings.ToLower(v))
		}
	}
	return out
}
