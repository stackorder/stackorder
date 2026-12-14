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

type appliesFixture struct {
	*fixture
	ids map[string]uuid.UUID
	at  time.Time
}

func newAppliesFixture(t *testing.T) *appliesFixture {
	f := newFixture(t)
	return &appliesFixture{fixture: f, ids: f.stacks("stacks/a", "stacks/b"), at: time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC)}
}

func (f *appliesFixture) row(r store.Run, key string, mode v1.RunMode, status v1.StackStatus, started *time.Time, finished time.Time) {
	f.t.Helper()
	require.NoError(f.t, f.s.UpsertRunStacks(f.ctx, r.ID, []store.RunStack{{StackID: f.ids[key], Mode: mode, Status: status}}))
	f.exec(`UPDATE run_stacks SET started_at = $3, finished_at = $4 WHERE run_id = $1 AND stack_id = $2`, r.ID, f.ids[key], started, finished)
}

func (f *appliesFixture) apply(pr int, key string, status v1.StackStatus, finished time.Time) store.Run {
	f.t.Helper()
	trigger := v1.TriggerComment
	if pr == 0 {
		trigger = v1.TriggerManual
	}
	r := f.run(store.CreateRunParams{PRNumber: pr, Mode: v1.ModeApply, Trigger: trigger, SHA: uuid.NewString()})
	f.row(r, key, v1.ModeApply, status, ptr(finished.Add(-time.Minute)), finished)
	return r
}

func (f *appliesFixture) plan(pr int, key string, started *time.Time, created time.Time) store.Run {
	f.t.Helper()
	r := f.run(store.CreateRunParams{PRNumber: pr, Mode: v1.ModePlan, SHA: uuid.NewString()})
	f.exec(`UPDATE runs SET created_at = $2 WHERE id = $1`, r.ID, created)
	f.row(r, key, v1.ModePlan, v1.StackPlanned, started, created.Add(5*time.Minute))
	return r
}

func (f *appliesFixture) min(n int) time.Time { return f.at.Add(time.Duration(n) * time.Minute) }

func TestLatestApplies(t *testing.T) {
	f := newAppliesFixture(t)
	a, b := f.ids["stacks/a"], f.ids["stacks/b"]
	f.apply(41, "stacks/a", v1.StackApplied, f.min(1))
	newest := f.apply(0, "stacks/a", v1.StackApplied, f.min(5))
	f.apply(42, "stacks/a", v1.StackApplied, f.min(9))
	f.apply(43, "stacks/a", v1.StackFailed, f.min(20))
	f.apply(43, "stacks/b", v1.StackNoop, f.min(20))
	planRow := f.run(store.CreateRunParams{PRNumber: 44, Mode: v1.ModePlan})
	f.row(planRow, "stacks/b", v1.ModePlan, v1.StackPlanned, nil, f.min(30))

	got, err := f.s.LatestApplies(f.ctx, []uuid.UUID{a, b}, 42)
	require.NoError(t, err)
	require.Len(t, got, 1, "a noop, a failed apply and a plan are not applies")
	assert.Equal(t, store.StackApply{StackID: a, RunID: newest.ID, PRNumber: 0, FinishedAt: f.min(5)}, got[a], "the newest apply outside #42, a manual one")

	got, err = f.s.LatestApplies(f.ctx, []uuid.UUID{a}, 0)
	require.NoError(t, err)
	assert.Equal(t, 42, got[a].PRNumber, "no pull request is left out")

	got, err = f.s.LatestApplies(f.ctx, nil, 0)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestPlansOvertakenBy(t *testing.T) {
	f := newAppliesFixture(t)
	a := f.ids["stacks/a"]
	apply := f.apply(41, "stacks/a", v1.StackApplied, f.min(10))

	started := f.plan(42, "stacks/a", ptr(f.min(9)), f.min(8))
	fallback := f.plan(43, "stacks/a", nil, f.min(7))
	f.plan(44, "stacks/a", ptr(f.min(11)), f.min(8))
	f.plan(41, "stacks/a", ptr(f.min(4)), f.min(4))
	superseded := f.plan(45, "stacks/a", ptr(f.min(4)), f.min(4))
	f.exec(`UPDATE runs SET status = 'superseded' WHERE id = $1`, superseded.ID)
	f.plan(46, "stacks/a", ptr(f.min(2)), f.min(1))
	f.apply(47, "stacks/a", v1.StackApplied, f.min(3))
	ownApplied := f.plan(48, "stacks/a", ptr(f.min(4)), f.min(4))
	f.apply(48, "stacks/a", v1.StackApplied, f.min(5))
	failedRow := f.run(store.CreateRunParams{PRNumber: 49, Mode: v1.ModePlan})
	f.row(failedRow, "stacks/a", v1.ModePlan, v1.StackFailed, ptr(f.min(4)), f.min(5))

	got, err := f.s.PlansOvertakenBy(f.ctx, apply.ID, a)
	require.NoError(t, err)
	assert.Equal(t, []store.PlanRef{
		{RunID: started.ID, PRNumber: 42, SHA: started.SHA},
		{RunID: fallback.ID, PRNumber: 43, SHA: fallback.SHA},
		{RunID: ownApplied.ID, PRNumber: 48, SHA: ownApplied.SHA},
	}, got, "a plan started after the apply, the applier's own plan, a superseded plan, a failed row and a row #47 already overtook are left out")

	got, err = f.s.PlansOvertakenBy(f.ctx, uuid.New(), a)
	require.NoError(t, err)
	assert.Empty(t, got, "a run that applied nothing overtakes nothing")

	failed := f.apply(50, "stacks/a", v1.StackFailed, f.min(30))
	got, err = f.s.PlansOvertakenBy(f.ctx, failed.ID, a)
	require.NoError(t, err)
	assert.Empty(t, got, "a failed apply overtakes nothing")
}

func TestAppliedSinceRun(t *testing.T) {
	f := newAppliesFixture(t)
	a, b := f.ids["stacks/a"], f.ids["stacks/b"]
	drift := f.run(store.CreateRunParams{Mode: v1.ModeDrift, Trigger: v1.TriggerSchedule})
	f.exec(`UPDATE runs SET created_at = $2 WHERE id = $1`, drift.ID, f.min(10))
	f.apply(41, "stacks/a", v1.StackApplied, f.min(9))
	f.apply(42, "stacks/a", v1.StackFailed, f.min(11))
	f.apply(43, "stacks/a", v1.StackNoop, f.min(12))
	f.apply(44, "stacks/b", v1.StackApplied, f.min(11))

	got, err := f.s.AppliedSinceRun(f.ctx, a, drift.ID)
	require.NoError(t, err)
	assert.False(t, got, "an apply finished before the run, a failed apply and a noop do not count")

	got, err = f.s.AppliedSinceRun(f.ctx, b, drift.ID)
	require.NoError(t, err)
	assert.True(t, got)

	f.apply(0, "stacks/a", v1.StackApplied, f.min(13))
	got, err = f.s.AppliedSinceRun(f.ctx, a, drift.ID)
	require.NoError(t, err)
	assert.True(t, got, "a manual apply counts")

	got, err = f.s.AppliedSinceRun(f.ctx, a, uuid.New())
	require.NoError(t, err)
	assert.False(t, got, "an unknown run has no applies since it")
}
