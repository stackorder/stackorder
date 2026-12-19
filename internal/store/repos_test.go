//go:build integration

package store_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/config"
	"github.com/stackorder/stackorder/internal/store"
)

func TestInstallations(t *testing.T) {
	f := newFixture(t)

	in, err := f.s.UpsertInstallation(f.ctx, store.Installation{ID: 1, Account: "acme-renamed", AccountType: "Organization"})
	require.NoError(t, err)
	assert.Equal(t, "acme-renamed", in.Account)

	applied, err := f.s.SuspendInstallation(f.ctx, 1, true, time.Time{})
	require.NoError(t, err)
	assert.True(t, applied)
	got, err := f.s.GetInstallation(f.ctx, 1)
	require.NoError(t, err)
	require.NotNil(t, got.SuspendedAt)
	first := *got.SuspendedAt

	applied, err = f.s.SuspendInstallation(f.ctx, 1, true, time.Time{})
	require.NoError(t, err)
	assert.True(t, applied)
	got, err = f.s.GetInstallation(f.ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, first, *got.SuspendedAt, "suspending twice keeps the first time")

	repo, err := f.s.GetRepo(f.ctx, f.repo.ID)
	require.NoError(t, err)
	assert.True(t, repo.Suspended)

	_, err = f.s.UpsertInstallation(f.ctx, store.Installation{ID: 1, Account: "acme"})
	require.NoError(t, err)
	got, err = f.s.GetInstallation(f.ctx, 1)
	require.NoError(t, err)
	assert.NotNil(t, got.SuspendedAt, "upsert leaves suspension alone")

	applied, err = f.s.SuspendInstallation(f.ctx, 1, false, time.Time{})
	require.NoError(t, err)
	assert.True(t, applied)
	got, err = f.s.GetInstallation(f.ctx, 1)
	require.NoError(t, err)
	assert.Nil(t, got.SuspendedAt)

	applied, err = f.s.SuspendInstallation(f.ctx, 404, true, time.Time{})
	require.NoError(t, err)
	assert.False(t, applied, "an unknown installation is a no-op, not an error")
	_, err = f.s.GetInstallation(f.ctx, 404)
	require.ErrorIs(t, err, store.ErrNotFound)

	f.stacks("stacks/a")
	require.NoError(t, f.s.DeleteInstallation(f.ctx, 1))
	require.NoError(t, f.s.DeleteInstallation(f.ctx, 1), "deleting twice is not an error")
	_, err = f.s.GetRepo(f.ctx, f.repo.ID)
	require.ErrorIs(t, err, store.ErrNotFound, "repos go with their installation")
	stacks, err := f.s.ListStacks(f.ctx, f.repo.ID, true)
	require.NoError(t, err)
	assert.Empty(t, stacks)
}

func TestListInstallations(t *testing.T) {
	f := newFixture(t)
	f.addRepo(3, 300, "Globex", "Globex/platform")
	f.addRepo(2, 200, "acme-labs", "acme-labs/sandbox")
	_, err := f.s.SuspendInstallation(f.ctx, 2, true, time.Time{})
	require.NoError(t, err)

	got, err := f.s.ListInstallations(f.ctx)
	require.NoError(t, err)
	accounts := make([]string, len(got))
	for i, in := range got {
		accounts[i] = in.Account
	}
	assert.Equal(t, []string{"acme", "acme-labs", "Globex"}, accounts)
	assert.Nil(t, got[0].SuspendedAt)
	assert.NotNil(t, got[1].SuspendedAt, "suspended installations are listed")

	require.NoError(t, f.s.DeleteInstallation(f.ctx, 1))
	require.NoError(t, f.s.DeleteInstallation(f.ctx, 2))
	require.NoError(t, f.s.DeleteInstallation(f.ctx, 3))
	got, err = f.s.ListInstallations(f.ctx)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestRepos(t *testing.T) {
	f := newFixture(t)
	other := f.addRepo(2, 200, "globex", "globex/platform")

	cases := []struct {
		name     string
		accounts []string
		want     []string
	}{
		{"all", nil, []string{"acme/infra", "globex/platform"}},
		{"one account", []string{"ACME"}, []string{"acme/infra"}},
		{"two accounts", []string{"acme", "globex"}, []string{"acme/infra", "globex/platform"}},
		{"unknown account", []string{"initech"}, nil},
		{"empty account name matches nothing", []string{""}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repos, err := f.s.ListRepos(f.ctx, tc.accounts...)
			require.NoError(t, err)
			var names []string
			for _, r := range repos {
				names = append(names, r.FullName)
			}
			assert.Equal(t, tc.want, names)
		})
	}

	byName, err := f.s.GetRepoByName(f.ctx, "ACME/Infra")
	require.NoError(t, err)
	assert.Equal(t, f.repo.ID, byName.ID)
	assert.Equal(t, "acme", byName.Account)
	assert.Equal(t, "main", byName.DefaultBranch)

	cfg := config.Default()
	cfg.Tool = v1.ToolTofu
	require.NoError(t, f.s.UpdateRepoConfig(f.ctx, f.repo.ID, cfg, "cfgsha"))
	got, err := f.s.GetRepo(f.ctx, f.repo.ID)
	require.NoError(t, err)
	require.NotNil(t, got.Config)
	assert.Equal(t, v1.ToolTofu, got.Config.Tool)
	assert.Equal(t, "cfgsha", got.ConfigSHA)
	require.ErrorIs(t, f.s.UpdateRepoConfig(f.ctx, 404, cfg, "x"), store.ErrNotFound)

	renamed, err := f.s.UpsertRepo(f.ctx, store.RepoParams{ID: f.repo.ID, InstallationID: 1, FullName: "acme/infrastructure", Private: true})
	require.NoError(t, err)
	assert.Equal(t, "acme/infrastructure", renamed.FullName)
	assert.Equal(t, "main", renamed.DefaultBranch, "empty default branch keeps the stored one")
	assert.True(t, renamed.Private)
	require.NotNil(t, renamed.Config, "upsert keeps the stored config")

	reused, err := f.s.UpsertRepo(f.ctx, store.RepoParams{ID: 300, InstallationID: 2, FullName: "globex/platform", DefaultBranch: "trunk"})
	require.NoError(t, err)
	assert.Equal(t, "trunk", reused.DefaultBranch)
	stale, err := f.s.GetRepo(f.ctx, other.ID)
	require.NoError(t, err)
	assert.Equal(t, "globex/platform~200", stale.FullName, "a stale row holding the name is moved aside")

	_, err = f.s.UpsertRepo(f.ctx, store.RepoParams{ID: 400, InstallationID: 404, FullName: "nobody/x"})
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = f.s.UpsertRepo(f.ctx, store.RepoParams{})
	require.ErrorIs(t, err, store.ErrInvalid)

	deleted, err := f.s.DeleteRepo(f.ctx, 1, 300)
	require.NoError(t, err)
	assert.False(t, deleted, "a removal from another installation keeps the repository")
	_, err = f.s.GetRepo(f.ctx, 300)
	require.NoError(t, err)
	deleted, err = f.s.DeleteRepo(f.ctx, 2, 300)
	require.NoError(t, err)
	assert.True(t, deleted)
	_, err = f.s.GetRepo(f.ctx, 300)
	require.ErrorIs(t, err, store.ErrNotFound)
	deleted, err = f.s.DeleteRepo(f.ctx, 2, 300)
	require.NoError(t, err)
	assert.False(t, deleted, "deleting an unknown repository is not an error")
}

func TestRenameRepo(t *testing.T) {
	f := newFixture(t)
	stale := f.addRepo(2, 200, "globex", "globex/platform")
	cfg := config.Default()
	require.NoError(t, f.s.UpdateRepoConfig(f.ctx, f.repo.ID, cfg, "cfgsha"))
	require.NoError(t, f.s.SetRepoArchived(f.ctx, f.repo.ID, true))

	renamed, err := f.s.RenameRepo(f.ctx, f.repo.ID, "acme/platform-infra", 0)
	require.NoError(t, err)
	assert.Equal(t, "acme/platform-infra", renamed.FullName)
	assert.Equal(t, int64(1), renamed.InstallationID, "installation 0 keeps the stored one")
	assert.Equal(t, "cfgsha", renamed.ConfigSHA, "a rename keeps the stored configuration")
	assert.True(t, renamed.Archived)
	assert.Equal(t, "main", renamed.DefaultBranch)
	byName, err := f.s.GetRepoByName(f.ctx, "acme/platform-infra")
	require.NoError(t, err)
	assert.Equal(t, f.repo.ID, byName.ID)

	moved, err := f.s.RenameRepo(f.ctx, f.repo.ID, "globex/platform", 2)
	require.NoError(t, err)
	assert.Equal(t, "globex/platform", moved.FullName)
	assert.Equal(t, int64(2), moved.InstallationID, "a transfer moves the repository to a known installation")
	assert.Equal(t, "globex", moved.Account)
	old, err := f.s.GetRepo(f.ctx, stale.ID)
	require.NoError(t, err)
	assert.Equal(t, "globex/platform~200", old.FullName, "a stale row holding the name is moved aside")

	kept, err := f.s.RenameRepo(f.ctx, f.repo.ID, "initech/platform", 404)
	require.NoError(t, err)
	assert.Equal(t, "initech/platform", kept.FullName)
	assert.Equal(t, int64(2), kept.InstallationID, "an unknown installation keeps the stored one")

	_, err = f.s.RenameRepo(f.ctx, 404, "acme/ghost", 0)
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = f.s.GetRepoByName(f.ctx, "acme/ghost")
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = f.s.RenameRepo(f.ctx, f.repo.ID, "", 0)
	require.ErrorIs(t, err, store.ErrInvalid)
}

func TestSetRepoDefaultBranchKeepsTheIdentity(t *testing.T) {
	f := newFixture(t)
	f.addRepo(2, 200, "globex", "globex/platform")
	_, err := f.s.RenameRepo(f.ctx, f.repo.ID, "globex/infra", 2)
	require.NoError(t, err)

	got, err := f.s.SetRepoDefaultBranch(f.ctx, f.repo.ID, "trunk")
	require.NoError(t, err)
	assert.Equal(t, "trunk", got.DefaultBranch)
	assert.Equal(t, "globex/infra", got.FullName, "a default branch change keeps the name recorded since it was read")
	assert.Equal(t, int64(2), got.InstallationID)

	_, err = f.s.SetRepoDefaultBranch(f.ctx, 404, "trunk")
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = f.s.SetRepoDefaultBranch(f.ctx, f.repo.ID, "")
	require.ErrorIs(t, err, store.ErrInvalid)
}

func TestDeleteRepoWaitsForATransfer(t *testing.T) {
	f := newFixture(t)
	_, err := f.s.UpsertInstallation(f.ctx, store.Installation{ID: 2, Account: "globex", AccountType: "Organization"})
	require.NoError(t, err)

	conn, err := f.s.Pool().Acquire(f.ctx)
	require.NoError(t, err)
	defer conn.Release()
	tx, err := conn.Begin(f.ctx)
	require.NoError(t, err)
	_, err = tx.Exec(f.ctx, `UPDATE repos SET installation_id = 2 WHERE id = $1`, f.repo.ID)
	require.NoError(t, err)

	type result struct {
		deleted bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		deleted, err := f.s.DeleteRepo(f.ctx, 1, f.repo.ID)
		done <- result{deleted, err}
	}()
	require.Eventually(t, func() bool {
		var blocked int
		require.NoError(t, f.s.Pool().QueryRow(f.ctx,
			`SELECT count(*) FROM pg_locks WHERE NOT granted`).Scan(&blocked))
		return blocked > 0
	}, 10*time.Second, 10*time.Millisecond, "delete should wait for the concurrent transfer")
	require.NoError(t, tx.Commit(f.ctx))

	got := <-done
	require.NoError(t, got.err)
	assert.False(t, got.deleted, "a removal that lost the race to a transfer keeps the repository")
	repo, err := f.s.GetRepo(f.ctx, f.repo.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), repo.InstallationID)
}

func TestRepoArchived(t *testing.T) {
	f := newFixture(t)
	assert.False(t, f.repo.Archived, "a repository starts unarchived")

	require.NoError(t, f.s.SetRepoArchived(f.ctx, f.repo.ID, true))
	got, err := f.s.GetRepo(f.ctx, f.repo.ID)
	require.NoError(t, err)
	assert.True(t, got.Archived)

	kept, err := f.s.UpsertRepo(f.ctx, store.RepoParams{ID: f.repo.ID, InstallationID: 1, FullName: "acme/infra", DefaultBranch: "trunk"})
	require.NoError(t, err)
	assert.True(t, kept.Archived, "an upsert that does not know the flag keeps the stored one")

	no, yes := false, true
	cleared, err := f.s.UpsertRepo(f.ctx, store.RepoParams{ID: f.repo.ID, InstallationID: 1, FullName: "acme/infra", Archived: &no})
	require.NoError(t, err)
	assert.False(t, cleared.Archived, "an upsert from GitHub's metadata records an unarchived repository")

	created, err := f.s.UpsertRepo(f.ctx, store.RepoParams{ID: 500, InstallationID: 1, FullName: "acme/legacy-infra", Archived: &yes})
	require.NoError(t, err)
	assert.True(t, created.Archived, "a repository first seen archived is recorded archived")
	listed, err := f.s.ListRepos(f.ctx)
	require.NoError(t, err)
	require.Len(t, listed, 2)
	assert.Equal(t, "acme/legacy-infra", listed[1].FullName)
	assert.True(t, listed[1].Archived)

	require.ErrorIs(t, f.s.SetRepoArchived(f.ctx, 404, true), store.ErrNotFound)
}

func TestUpsertRepoConcurrently(t *testing.T) {
	f := newFixture(t)
	const writers = 8
	for round := range 3 {
		id := int64(500 + round)
		name := fmt.Sprintf("acme/concurrent-%d", round)
		var wg sync.WaitGroup
		errs := make([]error, writers)
		for i := range writers {
			wg.Go(func() {
				_, errs[i] = f.s.UpsertRepo(f.ctx, store.RepoParams{ID: id, InstallationID: 1, FullName: name, DefaultBranch: "main"})
			})
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err, "concurrent upserts of a new repository all succeed")
		}
		got, err := f.s.GetRepo(f.ctx, id)
		require.NoError(t, err)
		assert.Equal(t, name, got.FullName)
	}
}

func TestCaptureMergeGraphKeepsTheFirstCapture(t *testing.T) {
	f := newFixture(t)
	graph := func(sha string) uuid.UUID {
		id, _ := f.saveGraph(f.repo.ID, &v1.Graph{Repo: f.repo.FullName, SHA: sha, Stacks: []v1.Stack{{Key: "a", Path: "a"}}})
		return id
	}
	planned, before, pushed := graph("head"), graph("before"), graph("merge-8")

	m, err := f.s.CaptureMergeGraph(f.ctx, f.repo.ID, 7, "merge-7")
	require.NoError(t, err)
	assert.Equal(t, store.MergeGraph{}, m, "there was no default graph before the merge")
	_, err = f.s.SetMergeDefaultGraph(f.ctx, f.repo.ID, 7, "merge-7", planned)
	require.NoError(t, err)
	m, err = f.s.CaptureMergeGraph(f.ctx, f.repo.ID, 7, "merge-7")
	require.NoError(t, err)
	assert.Nil(t, m.Previous)
	assert.True(t, m.Recorded)

	_, err = f.s.SetDefaultGraph(f.ctx, f.repo.ID, before)
	require.NoError(t, err)
	m, err = f.s.CaptureMergeGraph(f.ctx, f.repo.ID, 8, "merge-8")
	require.NoError(t, err)
	require.NotNil(t, m.Previous)
	assert.Equal(t, "before", m.Previous.SHA)
	assert.False(t, m.Recorded)
	_, err = f.s.SetDefaultGraph(f.ctx, f.repo.ID, pushed)
	require.NoError(t, err)
	m, err = f.s.CaptureMergeGraph(f.ctx, f.repo.ID, 8, "merge-8")
	require.NoError(t, err)
	require.NotNil(t, m.Previous)
	assert.Equal(t, "before", m.Previous.SHA, "a later capture keeps the first one")
	assert.False(t, m.Recorded)

	_, err = f.s.SetMergeDefaultGraph(f.ctx, f.repo.ID, 8, "merge-8", uuid.New())
	require.ErrorIs(t, err, store.ErrNotFound)
	m, err = f.s.CaptureMergeGraph(f.ctx, f.repo.ID, 8, "merge-8")
	require.NoError(t, err)
	assert.False(t, m.Recorded, "a graph of another repository records nothing")
	_, defID, err := f.s.GetDefaultGraph(f.ctx, f.repo.ID)
	require.NoError(t, err)
	assert.Equal(t, pushed, defID)

	_, err = f.s.CaptureMergeGraph(f.ctx, 999, 1, "merge")
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestSetDefaultGraphConcurrentTransitions(t *testing.T) {
	f := newFixture(t)
	graph := func(sha string, keys ...string) uuid.UUID {
		g := &v1.Graph{Repo: f.repo.FullName, SHA: sha}
		for _, k := range keys {
			g.Stacks = append(g.Stacks, v1.Stack{Key: k, Path: k})
		}
		id, _, err := f.s.SaveGraph(f.ctx, f.repo.ID, g)
		require.NoError(t, err)
		return id
	}
	blocked := func(want int) {
		require.Eventually(t, func() bool {
			var n int
			require.NoError(t, f.s.Pool().QueryRow(f.ctx, `
				SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock' AND state = 'active'`).Scan(&n))
			return n >= want
		}, 5*time.Second, 10*time.Millisecond, "expected %d blocked writers", want)
	}

	old := graph("old", "a")
	mid := graph("mid", "a", "b")
	end := graph("end", "a")
	_, err := f.s.SetDefaultGraph(f.ctx, f.repo.ID, old)
	require.NoError(t, err)

	hold, err := f.s.Pool().Begin(f.ctx)
	require.NoError(t, err)
	_, err = hold.Exec(f.ctx, `SELECT default_graph_id FROM repos WHERE id = $1 FOR UPDATE`, f.repo.ID)
	require.NoError(t, err)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Go(func() { _, errs[0] = f.s.SetDefaultGraph(f.ctx, f.repo.ID, mid) })
	blocked(1)
	wg.Go(func() { _, errs[1] = f.s.SetDefaultGraph(f.ctx, f.repo.ID, end) })
	blocked(2)

	require.NoError(t, hold.Rollback(f.ctx))
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])

	_, gid, err := f.s.GetDefaultGraph(f.ctx, f.repo.ID)
	require.NoError(t, err)
	require.Equal(t, end, gid, "the later transition wins the default graph")
	b, err := f.s.GetStackByKey(f.ctx, f.repo.ID, "b")
	require.NoError(t, err)
	assert.NotNil(t, b.RemovedAt,
		"a stack added in the intermediate graph and dropped by the final one is removed, not leaked live")
}
