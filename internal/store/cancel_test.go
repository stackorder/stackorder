//go:build integration

package store_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/store"
)

func TestCancelRun(t *testing.T) {
	f := newFixture(t)
	_, ids := f.saveGraph(f.repo.ID, &v1.Graph{Repo: f.repo.FullName, SHA: "sha-1",
		Stacks: []v1.Stack{{Key: "a", Path: "a"}, {Key: "b", Path: "b"}, {Key: "c", Path: "c"}}})
	run := f.run(store.CreateRunParams{Mode: v1.ModeApply, Status: v1.RunApplying, PRNumber: 7})
	require.NoError(t, f.s.UpsertRunStacks(f.ctx, run.ID, []store.RunStack{
		{StackID: ids["a"], Status: v1.StackApplying},
		{StackID: ids["b"], Wave: 1, Status: v1.StackPlanned},
		{StackID: ids["c"], Wave: 1, Status: v1.StackPlanned},
	}))

	got, err := f.s.CancelRun(f.ctx, run.ID, "alice", true)
	require.NoError(t, err)
	assert.Equal(t, v1.RunCancelled, got.Status)
	assert.Equal(t, "alice", got.CancelledBy)
	assert.True(t, got.CancelInterrupt, "the interrupt is kept for workflow runs bound after the cancel")
	assert.NotNil(t, got.FinishedAt)
	assert.NotNil(t, got.RenderDueAt, "a cancelled run renders its final status")
	_, err = f.s.CancelRun(f.ctx, run.ID, "bob", false)
	require.ErrorIs(t, err, store.ErrConflict, "a terminal run is not cancelled again")
	_, err = f.s.CancelRun(f.ctx, uuid.New(), "bob", false)
	require.ErrorIs(t, err, store.ErrNotFound)

	moved, err := f.s.CancelRunStacks(f.ctx, run.ID, []v1.StackStatus{v1.StackPlanned}, ids["b"])
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{ids["b"]}, moved, "only the named stacks move")
	moved, err = f.s.CancelRunStacks(f.ctx, run.ID, []v1.StackStatus{v1.StackPlanned, v1.StackPending})
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{ids["c"]}, moved, "no stack ids means every stack in the given statuses")
	rows, err := f.s.GetRunStacks(f.ctx, run.ID)
	require.NoError(t, err)
	for _, rs := range rows {
		if rs.StackID == ids["a"] {
			assert.Equal(t, v1.StackApplying, rs.Status)
			continue
		}
		assert.Equal(t, v1.StackCancelled, rs.Status)
		assert.NotNil(t, rs.FinishedAt)
	}

	claimed, err := f.s.ClaimCancelSettle(f.ctx, run.ID)
	require.NoError(t, err)
	assert.True(t, claimed)
	claimed, err = f.s.ClaimCancelSettle(f.ctx, run.ID)
	require.NoError(t, err)
	assert.False(t, claimed, "a cancelled run settles once")
	other := f.run(store.CreateRunParams{Mode: v1.ModeApply, Status: v1.RunApplying, PRNumber: 8})
	claimed, err = f.s.ClaimCancelSettle(f.ctx, other.ID)
	require.NoError(t, err)
	assert.False(t, claimed, "a run that was not cancelled has nothing to settle")
}

func TestUnsettledCancelledRunsPages(t *testing.T) {
	f := newFixture(t)
	cancelled := make([]uuid.UUID, 0, 3)
	for range 3 {
		run := f.run(store.CreateRunParams{Mode: v1.ModeApply, Status: v1.RunApplying, PRNumber: 7})
		_, err := f.s.CancelRun(f.ctx, run.ID, "alice", false)
		require.NoError(t, err)
		cancelled = append(cancelled, run.ID)
	}
	settled := f.run(store.CreateRunParams{Mode: v1.ModeApply, Status: v1.RunApplying, PRNumber: 8})
	_, err := f.s.CancelRun(f.ctx, settled.ID, "alice", false)
	require.NoError(t, err)
	claimed, err := f.s.ClaimCancelSettle(f.ctx, settled.ID)
	require.NoError(t, err)
	require.True(t, claimed)
	f.run(store.CreateRunParams{Mode: v1.ModeApply, Status: v1.RunApplying, PRNumber: 9})

	var got []uuid.UUID
	var after *store.Run
	for {
		page, err := f.s.UnsettledCancelledRuns(f.ctx, time.Now().Add(time.Minute), after, 1)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		require.Len(t, page, 1)
		got = append(got, page[0].ID)
		after = &page[0]
	}
	assert.ElementsMatch(t, cancelled, got, "every unsettled cancelled run is reached, page by page, and no other run")

	none, err := f.s.UnsettledCancelledRuns(f.ctx, time.Now().Add(-time.Hour), nil, 10)
	require.NoError(t, err)
	assert.Empty(t, none, "a run cancelled after the cutoff waits for its own settlement")
}
