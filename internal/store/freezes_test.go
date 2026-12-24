//go:build integration

package store_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stackorder/stackorder/internal/store"
)

func TestFreezeScopesAndLifting(t *testing.T) {
	f := newFixture(t)
	other := f.addRepo(2, 200, "globex", "globex/platform")
	now := time.Now().UTC().Truncate(time.Microsecond)

	_, err := f.s.ActiveFreeze(f.ctx, f.repo.ID, now)
	require.ErrorIs(t, err, store.ErrNotFound, "nothing is frozen before a freeze is set")

	repoFreeze, err := f.s.CreateFreeze(f.ctx, store.NewFreeze{RepoID: &f.repo.ID, Reason: "incident 42", CreatedBy: "alice", At: now.Add(-time.Minute)})
	require.NoError(t, err)
	assert.Equal(t, "acme/infra", repoFreeze.Repo)
	assert.Equal(t, "acme", repoFreeze.Account)
	assert.False(t, repoFreeze.ServerWide())
	_, err = f.s.CreateFreeze(f.ctx, store.NewFreeze{RepoID: &f.repo.ID, Reason: "again", CreatedBy: "bob", At: now})
	require.ErrorIs(t, err, store.ErrConflict, "a repository holds one active freeze")

	got, err := f.s.ActiveFreeze(f.ctx, f.repo.ID, now)
	require.NoError(t, err)
	assert.Equal(t, repoFreeze.ID, got.ID)
	_, err = f.s.ActiveFreeze(f.ctx, other.ID, now)
	require.ErrorIs(t, err, store.ErrNotFound, "a repository freeze covers only its repository")

	expiry := now.Add(time.Hour)
	server, err := f.s.CreateFreeze(f.ctx, store.NewFreeze{Reason: "change freeze", IncludeDrift: true, CreatedBy: "apikey:ops", At: now, ExpiresAt: &expiry})
	require.NoError(t, err)
	assert.True(t, server.ServerWide())
	assert.Empty(t, server.Repo)
	_, err = f.s.CreateFreeze(f.ctx, store.NewFreeze{Reason: "second", CreatedBy: "apikey:ops", At: now})
	require.ErrorIs(t, err, store.ErrConflict, "the server holds one active server-wide freeze")

	got, err = f.s.ActiveFreeze(f.ctx, f.repo.ID, now)
	require.NoError(t, err)
	assert.Equal(t, repoFreeze.ID, got.ID, "the freeze set first wins")
	got, err = f.s.ActiveFreeze(f.ctx, other.ID, now)
	require.NoError(t, err)
	assert.Equal(t, server.ID, got.ID, "a server-wide freeze covers every repository")

	active, err := f.s.ListActiveFreezes(f.ctx, now)
	require.NoError(t, err)
	require.Len(t, active, 2)
	assert.Equal(t, []uuid.UUID{server.ID, repoFreeze.ID}, []uuid.UUID{active[0].ID, active[1].ID}, "server-wide first")

	lifted, err := f.s.LiftFreeze(f.ctx, repoFreeze.ID, "carol", now)
	require.NoError(t, err)
	assert.Equal(t, "carol", lifted.LiftedBy)
	require.NotNil(t, lifted.LiftedAt)
	_, err = f.s.LiftFreeze(f.ctx, repoFreeze.ID, "carol", now)
	require.ErrorIs(t, err, store.ErrNotFound, "a lifted freeze cannot be lifted again")
	got, err = f.s.ActiveFreeze(f.ctx, f.repo.ID, now)
	require.NoError(t, err)
	assert.Equal(t, server.ID, got.ID)

	again, err := f.s.CreateFreeze(f.ctx, store.NewFreeze{RepoID: &f.repo.ID, Reason: "next incident", CreatedBy: "alice", At: now})
	require.NoError(t, err, "a lifted freeze leaves room for a new one")
	stored, err := f.s.GetFreeze(f.ctx, repoFreeze.ID)
	require.NoError(t, err)
	assert.Equal(t, "carol", stored.LiftedBy)

	later := expiry.Add(time.Second)
	_, err = f.s.ActiveFreeze(f.ctx, other.ID, expiry)
	require.ErrorIs(t, err, store.ErrNotFound, "a freeze stops at its expiry before anything lifts it")
	expired, err := f.s.ExpireFreezes(f.ctx, later)
	require.NoError(t, err)
	require.Len(t, expired, 1)
	assert.Equal(t, server.ID, expired[0].ID)
	assert.Equal(t, store.SystemActor, expired[0].LiftedBy)
	require.NotNil(t, expired[0].LiftedAt)
	assert.True(t, expiry.Equal(*expired[0].LiftedAt), "an expired freeze is lifted at its expiry")
	expired, err = f.s.ExpireFreezes(f.ctx, later)
	require.NoError(t, err)
	assert.Empty(t, expired, "expiry lifts a freeze once")

	active, err = f.s.ListActiveFreezes(f.ctx, later)
	require.NoError(t, err)
	require.Len(t, active, 1)
	assert.Equal(t, again.ID, active[0].ID)
}

func TestActiveDriftFreezeLooksPastAFreezeWithoutDrift(t *testing.T) {
	cases := []struct {
		name                     string
		repoDrift, serverDrift   bool
		repoFirst, wantRepo, any bool
	}{
		{name: "repository first without drift", serverDrift: true, repoFirst: true, any: true},
		{name: "server first without drift", repoDrift: true, wantRepo: true, any: true},
		{name: "both with drift", repoDrift: true, serverDrift: true, repoFirst: true, wantRepo: true, any: true},
		{name: "neither with drift", repoFirst: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			now := time.Now().UTC().Truncate(time.Microsecond)
			repoAt, serverAt := now.Add(-time.Minute), now.Add(-2*time.Minute)
			if tc.repoFirst {
				repoAt, serverAt = serverAt, repoAt
			}
			repoFreeze, err := f.s.CreateFreeze(f.ctx, store.NewFreeze{RepoID: &f.repo.ID, Reason: "incident 42", IncludeDrift: tc.repoDrift, CreatedBy: "alice", At: repoAt})
			require.NoError(t, err)
			server, err := f.s.CreateFreeze(f.ctx, store.NewFreeze{Reason: "change freeze", IncludeDrift: tc.serverDrift, CreatedBy: "alice", At: serverAt})
			require.NoError(t, err)

			got, err := f.s.ActiveDriftFreeze(f.ctx, f.repo.ID, now)
			if !tc.any {
				require.ErrorIs(t, err, store.ErrNotFound)
				return
			}
			require.NoError(t, err)
			want := server.ID
			if tc.wantRepo {
				want = repoFreeze.ID
			}
			assert.Equal(t, want, got.ID)
		})
	}
}

func TestCreateFreezeValidates(t *testing.T) {
	f := newFixture(t)
	now := time.Now()
	_, err := f.s.CreateFreeze(f.ctx, store.NewFreeze{CreatedBy: "alice", At: now})
	require.ErrorIs(t, err, store.ErrInvalid, "a reason is required")
	long := make([]byte, 501)
	for i := range long {
		long[i] = 'x'
	}
	_, err = f.s.CreateFreeze(f.ctx, store.NewFreeze{Reason: string(long), CreatedBy: "alice", At: now})
	require.ErrorIs(t, err, store.ErrInvalid, "the schema caps the reason at 500 characters")
	missing := int64(999)
	_, err = f.s.CreateFreeze(f.ctx, store.NewFreeze{RepoID: &missing, Reason: "x", CreatedBy: "alice", At: now})
	require.ErrorIs(t, err, store.ErrNotFound, "a freeze of an unknown repository is refused")
}

func TestCreateFreezeWaitsForTheHoldersOfFreezes(t *testing.T) {
	f := newFixture(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	held, release := make(chan struct{}), make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- f.s.InTx(f.ctx, func(tx *store.Store) error {
			if err := tx.HoldFreezes(f.ctx); err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	require.NoError(t, f.s.InTx(f.ctx, func(tx *store.Store) error { return tx.HoldFreezes(f.ctx) }), "holders do not wait for each other")

	created := make(chan error, 1)
	go func() {
		_, err := f.s.CreateFreeze(f.ctx, store.NewFreeze{RepoID: &f.repo.ID, Reason: "incident", CreatedBy: "alice", At: now})
		created <- err
	}()
	require.Eventually(t, func() bool {
		var waiting int
		require.NoError(t, f.s.Pool().QueryRow(f.ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`).Scan(&waiting))
		return waiting > 0
	}, 10*time.Second, 10*time.Millisecond, "setting a freeze waits for the holder")
	assert.Empty(t, created)
	_, err := f.s.ActiveFreeze(f.ctx, f.repo.ID, now)
	require.ErrorIs(t, err, store.ErrNotFound, "the freeze is not set while a holder runs")

	close(release)
	require.NoError(t, <-holder)
	require.NoError(t, <-created)
	_, err = f.s.ActiveFreeze(f.ctx, f.repo.ID, now)
	require.NoError(t, err)
}
