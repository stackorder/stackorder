//go:build integration

package store_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/store"
)

func TestRemovedWithResources(t *testing.T) {
	f := newFixture(t)
	other := f.addRepo(2, 200, "globex", "globex/platform")
	graph := func(repoID int64, name, sha string, keys ...string) (uuid.UUID, map[string]uuid.UUID) {
		g := &v1.Graph{Repo: name, SHA: sha}
		for _, k := range keys {
			g.Stacks = append(g.Stacks, v1.Stack{Key: k, Path: k})
		}
		return f.saveGraph(repoID, g)
	}
	full, ids := graph(f.repo.ID, f.repo.FullName, "full", "kept", "emptied", "full", "unknown")
	_, err := f.s.SetDefaultGraph(f.ctx, f.repo.ID, full)
	require.NoError(t, err)
	otherFull, otherIDs := graph(other.ID, other.FullName, "o1", "gone")
	_, err = f.s.SetDefaultGraph(f.ctx, other.ID, otherFull)
	require.NoError(t, err)
	report := func(repoID int64, stackID uuid.UUID, total int) {
		run, err := f.s.CreateRun(f.ctx, store.CreateRunParams{RepoID: repoID, SHA: "full", Trigger: v1.TriggerSchedule, Mode: v1.ModeDrift})
		require.NoError(t, err)
		require.NoError(t, f.s.SetStackResources(f.ctx, stackID, run.ID, v1.ResourceList{Total: total, Items: []v1.StackResource{}}, store.ObservedAtRunCreation))
	}
	report(f.repo.ID, ids["emptied"], 0)
	report(f.repo.ID, ids["full"], 7)
	report(f.repo.ID, ids["kept"], 3)
	report(other.ID, otherIDs["gone"], 1)

	trimmed, _ := graph(f.repo.ID, f.repo.FullName, "trimmed", "kept")
	_, err = f.s.SetDefaultGraph(f.ctx, f.repo.ID, trimmed)
	require.NoError(t, err)
	otherEmpty, _ := graph(other.ID, other.FullName, "o2")
	_, err = f.s.SetDefaultGraph(f.ctx, other.ID, otherEmpty)
	require.NoError(t, err)

	flag := func(key string) *bool {
		st, err := f.s.GetStackByKey(f.ctx, f.repo.ID, key)
		require.NoError(t, err)
		return st.RemovedWithResources
	}
	assert.Nil(t, flag("kept"), "a live stack is never flagged")
	assert.Nil(t, flag("emptied"), "an empty resource list leaves nothing behind")
	assert.Nil(t, flag("unknown"), "a stack with no resource list is not flagged")
	require.NotNil(t, flag("full"))
	assert.True(t, *flag("full"))
	st, err := f.s.GetStack(f.ctx, ids["full"])
	require.NoError(t, err)
	d := st.Detail()
	assert.True(t, d.RemovedWithResources)
	require.NotNil(t, d.RemovedAt)

	keys := func(stacks []store.Stack) []string {
		out := make([]string, len(stacks))
		for i, s := range stacks {
			out[i] = s.Repo + " " + s.Key
		}
		return out
	}
	listed, err := f.s.ListRemovedWithResources(f.ctx, []int64{f.repo.ID})
	require.NoError(t, err)
	assert.Equal(t, []string{"acme/infra full"}, keys(listed))
	listed, err = f.s.ListRemovedWithResources(f.ctx, []int64{f.repo.ID, other.ID})
	require.NoError(t, err)
	assert.Equal(t, []string{"acme/infra full", "globex/platform gone"}, keys(listed))
	listed, err = f.s.ListRemovedWithResources(f.ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, listed)
	n, err := f.s.CountRemovedWithResources(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	gone, err := f.s.GetStack(f.ctx, otherIDs["gone"])
	require.NoError(t, err)
	cleared, at, err := f.s.AcknowledgeRemoval(f.ctx, otherIDs["gone"], nil)
	require.NoError(t, err)
	assert.True(t, cleared)
	require.NotNil(t, at)
	assert.Equal(t, gone.RemovedAt.UTC(), *at, "the removal the flag was cleared for")
	cleared, _, err = f.s.AcknowledgeRemoval(f.ctx, otherIDs["gone"], nil)
	require.NoError(t, err)
	assert.False(t, cleared, "a second acknowledgement clears nothing")
	_, _, err = f.s.AcknowledgeRemoval(f.ctx, uuid.New(), nil)
	require.ErrorIs(t, err, store.ErrNotFound)
	n, err = f.s.CountRemovedWithResources(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	_, err = f.s.SetDefaultGraph(f.ctx, f.repo.ID, full)
	require.NoError(t, err)
	assert.Nil(t, flag("full"), "a restored stack loses the flag")
	n, err = f.s.CountRemovedWithResources(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, n)

	_, err = f.s.SetDefaultGraph(f.ctx, f.repo.ID, trimmed)
	require.NoError(t, err)
	require.NotNil(t, flag("full"))
	_, err = f.s.Pool().Exec(f.ctx, `UPDATE stacks SET removed_at = NULL WHERE id = $1`, ids["full"])
	require.NoError(t, err, "a restore by an older release clears removed_at and leaves the flag")
	listed, err = f.s.ListRemovedWithResources(f.ctx, []int64{f.repo.ID})
	require.NoError(t, err)
	assert.Empty(t, listed, "a stack that is not removed is not listed")
	n, err = f.s.CountRemovedWithResources(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, n)
	st, err = f.s.GetStack(f.ctx, ids["full"])
	require.NoError(t, err)
	assert.False(t, st.Detail().RemovedWithResources)
}

func TestRunRemovedStacks(t *testing.T) {
	f := newFixture(t)
	run, err := f.s.CreateRun(f.ctx, store.CreateRunParams{RepoID: f.repo.ID, SHA: "head", PRNumber: 7, Trigger: v1.TriggerPullRequest, Mode: v1.ModePlan})
	require.NoError(t, err)
	assert.Nil(t, run.Removed, "a run no graph upload resolved records nothing")
	assert.Nil(t, run.ToV1().Removed)

	removed := []v1.RemovedStack{
		{Key: "stacks/prod/legacy", Path: "stacks/prod/legacy", Resources: new(int), State: &v1.StateObject{Bucket: "state", Key: "legacy.tfstate"}},
		{Key: "stacks/prod/old", Path: "stacks/prod/old"},
	}
	require.NoError(t, f.s.SetRunRemoved(f.ctx, run.ID, removed))
	got, err := f.s.GetRun(f.ctx, run.ID)
	require.NoError(t, err)
	assert.Equal(t, removed, got.Removed)
	assert.Equal(t, removed, got.ToV1().Removed)

	require.NoError(t, f.s.SetRunRemoved(f.ctx, run.ID, nil))
	got, err = f.s.GetRun(f.ctx, run.ID)
	require.NoError(t, err)
	assert.NotNil(t, got.Removed, "a resolution that removes nothing is recorded")
	assert.Empty(t, got.Removed)
	assert.Nil(t, got.ToV1().Removed)
	require.ErrorIs(t, f.s.SetRunRemoved(f.ctx, uuid.New(), nil), store.ErrNotFound)
}
