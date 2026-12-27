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

type backlogKey struct {
	mode   v1.RunMode
	status string
}

func byKey(t *testing.T, entries []store.Unfinished) map[backlogKey]store.Unfinished {
	t.Helper()
	out := map[backlogKey]store.Unfinished{}
	for _, e := range entries {
		k := backlogKey{e.Mode, e.Status}
		require.NotContains(t, out, k, "one entry per mode and status")
		out[k] = e
	}
	return out
}

func assertUnfinished(t *testing.T, got store.Unfinished, count int64, oldest time.Duration, msg string) {
	t.Helper()
	assert.Equal(t, count, got.Count, msg)
	assert.InDelta(t, oldest.Seconds(), got.Oldest.Seconds(), 60, msg)
}

func TestBacklog(t *testing.T) {
	f := newFixture(t)

	empty, err := f.s.Backlog(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, store.Backlog{}, empty, "nothing unfinished")

	aged := func(mode v1.RunMode, status v1.RunStatus, age time.Duration) store.Run {
		r := f.run(store.CreateRunParams{Mode: mode, SHA: uuid.NewString()})
		f.exec(`UPDATE runs SET status = $2, created_at = now() - $3::bigint * interval '1 second' WHERE id = $1`,
			r.ID, string(status), int64(age.Seconds()))
		return r
	}
	planPendingOld := aged(v1.ModePlan, v1.RunPending, 2*time.Hour)
	aged(v1.ModePlan, v1.RunPending, 10*time.Minute)
	planned := aged(v1.ModePlan, v1.RunPlanned, 30*24*time.Hour)
	aged(v1.ModeDrift, v1.RunPlanned, 20*24*time.Hour)
	aged(v1.ModeDrift, v1.RunPlanning, 5*time.Minute)
	aged(v1.ModeApply, v1.RunPlanned, 3*time.Hour)
	applying := aged(v1.ModeApply, v1.RunApplying, time.Hour)
	superseded := aged(v1.ModePlan, v1.RunSuperseded, 10*24*time.Hour)
	cancelled := aged(v1.ModeApply, v1.RunCancelled, 6*time.Hour)
	aged(v1.ModeApply, v1.RunApplied, 40*24*time.Hour)
	aged(v1.ModePlan, v1.RunFailed, 40*24*time.Hour)

	ids := f.stacks("stacks/a", "stacks/b", "stacks/c")
	a, b, c := ids["stacks/a"], ids["stacks/b"], ids["stacks/c"]
	stack := func(run store.Run, stackID uuid.UUID, mode v1.RunMode, status v1.StackStatus, started *time.Duration, updated time.Duration) {
		require.NoError(t, f.s.UpsertRunStacks(f.ctx, run.ID, []store.RunStack{{StackID: stackID, Mode: mode}}))
		var startedAt any
		if started != nil {
			startedAt = int64(started.Seconds())
		}
		f.exec(`UPDATE run_stacks SET status = $3,
			started_at = now() - $4::bigint * interval '1 second',
			updated_at = now() - $5::bigint * interval '1 second'
			WHERE run_id = $1 AND stack_id = $2`, run.ID, stackID, string(status), startedAt, int64(updated.Seconds()))
	}
	dur := func(d time.Duration) *time.Duration { return &d }
	stack(applying, a, v1.ModeApply, v1.StackApplying, dur(50*time.Minute), time.Minute)
	stack(applying, b, v1.ModeApply, v1.StackPlanned, nil, time.Minute)
	stack(applying, c, v1.ModeApply, v1.StackApplying, dur(20*time.Minute), time.Minute)
	stack(cancelled, a, v1.ModeApply, v1.StackApplying, dur(5*time.Hour), time.Hour)
	stack(superseded, a, v1.ModePlan, v1.StackPlanning, dur(10*24*time.Hour), 10*24*time.Hour)
	stack(planned, a, v1.ModePlan, v1.StackPlanning, nil, 20*24*time.Hour)
	stack(planPendingOld, a, v1.ModePlan, v1.StackPlanning, nil, 15*time.Minute)

	openApply, _, err := f.s.CreateDispatch(f.ctx, applying.ID, 0, "production", v1.ModeApply)
	require.NoError(t, err)
	f.exec(`UPDATE dispatches SET dispatched_at = now() - interval '40 minutes' WHERE id = $1`, openApply.ID)
	done, _, err := f.s.CreateDispatch(f.ctx, cancelled.ID, 0, "production", v1.ModeApply)
	require.NoError(t, err)
	f.exec(`UPDATE dispatches SET dispatched_at = now() - interval '10 days' WHERE id = $1`, done.ID)
	_, err = f.s.CompleteDispatch(f.ctx, done.ID, "success")
	require.NoError(t, err)
	_, _, err = f.s.CreateDispatch(f.ctx, planPendingOld.ID, 0, "production", v1.ModePlan)
	require.NoError(t, err)

	conflicts, err := f.s.TryLockStacks(f.ctx, []uuid.UUID{a, b}, applying.ID, 0, "apply")
	require.NoError(t, err)
	require.Empty(t, conflicts)
	f.exec(`UPDATE locks SET taken_at = now() - interval '2 days' WHERE stack_id = $1`, a)

	got, err := f.s.Backlog(f.ctx)
	require.NoError(t, err)

	runs := byKey(t, got.Runs)
	assert.Len(t, runs, 4, "finished runs, and planned plan and drift runs, are left out: %v", runs)
	assertUnfinished(t, runs[backlogKey{v1.ModePlan, "pending"}], 2, 2*time.Hour, "the oldest pending plan run")
	assertUnfinished(t, runs[backlogKey{v1.ModeDrift, "planning"}], 1, 5*time.Minute, "a drift run planning")
	assertUnfinished(t, runs[backlogKey{v1.ModeApply, "planned"}], 1, 3*time.Hour, "a planned apply run has not finished")
	assertUnfinished(t, runs[backlogKey{v1.ModeApply, "applying"}], 1, time.Hour, "an apply run applying")

	stacks := byKey(t, got.Stacks)
	assert.Len(t, stacks, 2, "stacks of superseded runs and of finished plan runs are left out: %v", stacks)
	assertUnfinished(t, stacks[backlogKey{v1.ModeApply, "applying"}], 3, 5*time.Hour,
		"a stack still applying in a cancelled apply run counts, from its start")
	assertUnfinished(t, stacks[backlogKey{v1.ModePlan, "planning"}], 1, 15*time.Minute,
		"a stack without a start time is aged from its last update")

	dispatches := byKey(t, got.Dispatches)
	assert.Len(t, dispatches, 2, "a completed dispatch is left out")
	assertUnfinished(t, dispatches[backlogKey{v1.ModeApply, ""}], 1, 40*time.Minute, "an open apply dispatch")
	assertUnfinished(t, dispatches[backlogKey{v1.ModePlan, ""}], 1, 0, "a plan dispatch just sent")

	assertUnfinished(t, got.Locks, 2, 48*time.Hour, "the oldest lock")
	assert.Empty(t, got.Locks.Mode)
	assert.Empty(t, got.Locks.Status)
}
