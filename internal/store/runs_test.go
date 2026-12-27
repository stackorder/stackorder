//go:build integration

package store_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/store"
)

func TestCreateAndFindRuns(t *testing.T) {
	f := newFixture(t)
	r := f.run(store.CreateRunParams{SHA: "s1", BaseSHA: "b1", PRNumber: 7, RequestedBy: "octocat", WorkflowRunID: 55, WorkflowRunAttempt: 2})
	assert.Equal(t, v1.RunPending, r.Status)
	assert.Equal(t, "acme/infra", r.Repo)
	assert.Equal(t, int64(55), r.WorkflowRunID)
	assert.Nil(t, r.StartedAt)
	assert.Nil(t, r.GraphID)

	got, err := f.s.GetRun(f.ctx, r.ID)
	require.NoError(t, err)
	assert.Equal(t, r, got)

	open, err := f.s.FindOpenRun(f.ctx, f.repo.ID, "s1", 7, v1.ModePlan)
	require.NoError(t, err)
	assert.Equal(t, r.ID, open.ID)
	_, err = f.s.FindOpenRun(f.ctx, f.repo.ID, "s1", 7, v1.ModeApply)
	require.ErrorIs(t, err, store.ErrNotFound)

	_, err = f.s.UpdateRunStatus(f.ctx, r.ID, v1.RunFailed)
	require.NoError(t, err)
	_, err = f.s.FindOpenRun(f.ctx, f.repo.ID, "s1", 7, v1.ModePlan)
	require.ErrorIs(t, err, store.ErrNotFound, "terminal runs are not open")

	started := f.run(store.CreateRunParams{SHA: "s2", Status: v1.RunUnconfirmed})
	assert.NotNil(t, started.FinishedAt, "a terminal initial status stamps finished_at")

	_, err = f.s.CreateRun(f.ctx, store.CreateRunParams{RepoID: f.repo.ID})
	require.ErrorIs(t, err, store.ErrInvalid)
	_, err = f.s.CreateRun(f.ctx, store.CreateRunParams{RepoID: f.repo.ID, SHA: "x", Trigger: "cron", Mode: v1.ModePlan})
	require.ErrorIs(t, err, store.ErrInvalid)
	_, err = f.s.GetRun(f.ctx, uuid.New())
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestCreateRunRecordsABreakGlassApply(t *testing.T) {
	f := newFixture(t)
	bg := &v1.BreakGlass{Reason: "NAT gateway down", Overridden: []v1.GateFailure{
		{Layer: 2, Name: "four eyes", Reason: "octocat opened this pull request"},
		{Layer: 4, Stacks: []string{"stacks/prod/vpc"}, Reason: "check `policy` failed"},
	}}
	r := f.run(store.CreateRunParams{Mode: v1.ModeApply, Trigger: v1.TriggerComment, PRNumber: 7, RequestedBy: "octocat", BreakGlass: bg})
	assert.Equal(t, bg, r.BreakGlass)
	got, err := f.s.GetRun(f.ctx, r.ID)
	require.NoError(t, err)
	assert.Equal(t, bg, got.BreakGlass)
	assert.Equal(t, bg, got.ToV1().BreakGlass)

	plain := f.run(store.CreateRunParams{Mode: v1.ModeApply, Trigger: v1.TriggerComment, PRNumber: 7, SHA: "s2"})
	assert.Nil(t, plain.BreakGlass)
	assert.Nil(t, plain.ToV1().BreakGlass)
}

func TestFindOrCreateRunConcurrent(t *testing.T) {
	f := newFixture(t)
	p := store.CreateRunParams{RepoID: f.repo.ID, SHA: "s1", PRNumber: 3, Trigger: v1.TriggerPullRequest, Mode: v1.ModePlan}
	const callers = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		ids     = map[uuid.UUID]int{}
		created int
	)
	for range callers {
		wg.Go(func() {
			r, c, err := f.s.FindOrCreateRun(f.ctx, p)
			assert.NoError(t, err)
			mu.Lock()
			defer mu.Unlock()
			ids[r.ID]++
			if c {
				created++
			}
		})
	}
	wg.Wait()
	assert.Len(t, ids, 1)
	assert.Equal(t, 1, created)
}

func TestListRuns(t *testing.T) {
	f := newFixture(t)
	other := f.addRepo(1, 101, "acme", "acme/apps")
	all := make([]store.Run, 0, 7)
	for i := range 7 {
		p := store.CreateRunParams{SHA: "s", PRNumber: 1 + i%2}
		if i == 6 {
			p.RepoID, p.Mode, p.Trigger = other.ID, v1.ModeDrift, v1.TriggerSchedule
		}
		all = append(all, f.run(p))
	}
	_, err := f.s.UpdateRunStatus(f.ctx, all[0].ID, v1.RunPlanning)
	require.NoError(t, err)

	cases := []struct {
		name   string
		filter store.RunFilter
		want   int
	}{
		{"all", store.RunFilter{}, 7},
		{"repo", store.RunFilter{RepoID: f.repo.ID}, 6},
		{"pr", store.RunFilter{RepoID: f.repo.ID, PRNumber: 1}, 3},
		{"status", store.RunFilter{Status: v1.RunPlanning}, 1},
		{"mode", store.RunFilter{Mode: v1.ModeDrift}, 1},
		{"sha", store.RunFilter{SHA: "nope"}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runs, next, err := f.s.ListRuns(f.ctx, tc.filter)
			require.NoError(t, err)
			assert.Len(t, runs, tc.want)
			assert.Empty(t, next)
		})
	}

	var paged []uuid.UUID
	cursor := ""
	for page := 0; ; page++ {
		runs, next, err := f.s.ListRuns(f.ctx, store.RunFilter{Limit: 3, Cursor: cursor})
		require.NoError(t, err)
		for _, r := range runs {
			paged = append(paged, r.ID)
		}
		if next == "" {
			break
		}
		require.Less(t, page, 5)
		cursor = next
	}
	require.Len(t, paged, 7)
	for i := range all {
		assert.Equal(t, all[len(all)-1-i].ID, paged[i], "newest first")
	}

	_, _, err = f.s.ListRuns(f.ctx, store.RunFilter{Cursor: "!!"})
	require.ErrorIs(t, err, store.ErrInvalid)
}

func TestUpdateRunStatus(t *testing.T) {
	f := newFixture(t)
	r := f.run(store.CreateRunParams{})

	steps := []struct {
		status       v1.RunStatus
		from         []v1.RunStatus
		wantErr      error
		wantStarted  bool
		wantFinished bool
		wantDue      bool
	}{
		{status: v1.RunPlanning, wantStarted: true},
		{status: v1.RunPlanned, from: []v1.RunStatus{v1.RunPlanning}, wantStarted: true, wantFinished: true, wantDue: true},
		{status: v1.RunApplying, from: []v1.RunStatus{v1.RunPending}, wantErr: store.ErrConflict, wantDue: true},
		{status: v1.RunApplying, from: []v1.RunStatus{v1.RunPlanned}, wantStarted: true},
		{status: v1.RunApplied, wantStarted: true, wantFinished: true, wantDue: true},
		{status: v1.RunSuperseded, wantStarted: true, wantFinished: true},
	}
	var firstStart *string
	for _, st := range steps {
		got, err := f.s.UpdateRunStatus(f.ctx, r.ID, st.status, st.from...)
		if st.wantErr != nil {
			require.ErrorIs(t, err, st.wantErr, st.status)
			stored, err := f.s.GetRun(f.ctx, r.ID)
			require.NoError(t, err)
			assert.Equal(t, st.wantDue, stored.RenderDueAt != nil, "a refused update keeps render_due_at")
			continue
		}
		require.NoError(t, err, st.status)
		assert.Equal(t, st.status, got.Status)
		assert.Equal(t, st.wantStarted, got.StartedAt != nil, st.status)
		assert.Equal(t, st.wantFinished, got.FinishedAt != nil, st.status)
		assert.Equal(t, st.wantDue, got.RenderDueAt != nil, st.status)
		if got.StartedAt != nil {
			s := got.StartedAt.String()
			if firstStart == nil {
				firstStart = &s
			}
			assert.Equal(t, *firstStart, s, "started_at keeps the first start")
		}
	}

	_, err := f.s.UpdateRunStatus(f.ctx, uuid.New(), v1.RunPlanning)
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = f.s.UpdateRunStatus(f.ctx, uuid.New(), v1.RunPlanning, v1.RunPending)
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = f.s.UpdateRunStatus(f.ctx, r.ID, "bogus")
	require.ErrorIs(t, err, store.ErrInvalid)
}

func TestRunRenderDue(t *testing.T) {
	f := newFixture(t)
	applied := f.run(store.CreateRunParams{SHA: "a", PRNumber: 7, Mode: v1.ModeApply})
	_, err := f.s.UpdateRunStatus(f.ctx, applied.ID, v1.RunApplied)
	require.NoError(t, err)
	failed := f.run(store.CreateRunParams{SHA: "b", PRNumber: 7})
	_, err = f.s.UpdateRunStatus(f.ctx, failed.ID, v1.RunFailed)
	require.NoError(t, err)
	planning := f.run(store.CreateRunParams{SHA: "c", PRNumber: 7, Status: v1.RunPlanning})
	other := f.addRepo(2, 200, "globex", "globex/infra")
	suspended := f.run(store.CreateRunParams{RepoID: other.ID, SHA: "d", PRNumber: 3})
	_, err = f.s.UpdateRunStatus(f.ctx, suspended.ID, v1.RunApplied)
	require.NoError(t, err)
	_, err = f.s.SuspendInstallation(f.ctx, 2, true, time.Time{})
	require.NoError(t, err)

	due := func(id uuid.UUID) *time.Time {
		t.Helper()
		got, err := f.s.GetRun(f.ctx, id)
		require.NoError(t, err)
		return got.RenderDueAt
	}
	ids := func(runs []store.Run) []uuid.UUID {
		out := make([]uuid.UUID, len(runs))
		for i, r := range runs {
			out[i] = r.ID
		}
		return out
	}
	f.exec(`UPDATE runs SET render_due_at = now() - interval '10 minutes' WHERE id = $1`, failed.ID)
	f.exec(`UPDATE runs SET render_due_at = now() - interval '5 minutes' WHERE id = $1`, applied.ID)

	listed, err := f.s.RunsWithRenderDue(f.ctx, time.Now().Add(-time.Minute), 10)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{failed.ID, applied.ID}, ids(listed), "oldest mark first, without suspended installations")
	listed, err = f.s.RunsWithRenderDue(f.ctx, time.Now().Add(-time.Minute), 1)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{failed.ID}, ids(listed))
	listed, err = f.s.RunsWithRenderDue(f.ctx, time.Now().Add(-7*time.Minute), 10)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{failed.ID}, ids(listed), "a newer mark is not listed yet")
	n, err := f.s.CountRunsWithRenderDue(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n)

	read := due(applied.ID)
	require.NotNil(t, read)
	f.exec(`UPDATE runs SET render_due_at = render_due_at + interval '1 second' WHERE id = $1`, applied.ID)
	require.NoError(t, f.s.ClearRunRenderDue(f.ctx, applied.ID, *read))
	assert.NotNil(t, due(applied.ID), "a mark set after the read is kept")
	require.NoError(t, f.s.ClearRunRenderDue(f.ctx, applied.ID, *due(applied.ID)))
	assert.Nil(t, due(applied.ID))

	require.NoError(t, f.s.MarkRunRenderDue(f.ctx, applied.ID))
	assert.NotNil(t, due(applied.ID), "a failed render of a finished run marks it")
	f.exec(`UPDATE runs SET render_due_at = now() - interval '5 minutes' WHERE id = $1`, applied.ID)
	require.NoError(t, f.s.MarkRunRenderDue(f.ctx, failed.ID))
	assert.True(t, due(failed.ID).After(*due(applied.ID)), "a failed render moves the mark to now")
	listed, err = f.s.RunsWithRenderDue(f.ctx, time.Now().Add(time.Minute), 1)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{applied.ID}, ids(listed), "a run whose render failed waits behind runs marked before it")
	require.NoError(t, f.s.MarkRunRenderDue(f.ctx, planning.ID))
	assert.Nil(t, due(planning.ID), "a run still in progress is never marked")
	_, err = f.s.UpdateRunStatus(f.ctx, applied.ID, v1.RunSuperseded)
	require.NoError(t, err)
	require.NoError(t, f.s.MarkRunRenderDue(f.ctx, applied.ID))
	assert.Nil(t, due(applied.ID), "a superseded run is never marked")

	_, err = f.s.UpdateRunStatus(f.ctx, planning.ID, v1.RunPlanned)
	require.NoError(t, err)
	require.NotNil(t, due(planning.ID))
	_, err = f.s.SupersedeRuns(f.ctx, f.repo.ID, 7, "head")
	require.NoError(t, err)
	assert.Nil(t, due(planning.ID), "superseding a planned run clears its mark")
}

func TestRunGraphWaveAndWorkflow(t *testing.T) {
	f := newFixture(t)
	r := f.run(store.CreateRunParams{})
	graphID, _ := f.saveGraph(f.repo.ID, sampleGraph(f.repo.FullName, "abc123"))

	require.NoError(t, f.s.SetRunGraph(f.ctx, r.ID, graphID, 3, []string{"w1"}))
	require.NoError(t, f.s.SetRunWave(f.ctx, r.ID, 2))
	require.NoError(t, f.s.SetRunWorkflowRun(f.ctx, r.ID, 99, 3))
	got, err := f.s.GetRun(f.ctx, r.ID)
	require.NoError(t, err)
	require.NotNil(t, got.GraphID)
	assert.Equal(t, graphID, *got.GraphID)
	assert.Equal(t, 3, got.Waves)
	assert.Equal(t, 2, got.CurrentWave)
	assert.Equal(t, []string{"w1"}, got.Warnings)
	assert.Equal(t, int64(99), got.WorkflowRunID)
	assert.Equal(t, 3, got.WorkflowRunAttempt)
	assert.Equal(t, []string{"w1"}, got.ToV1().Warnings)

	require.ErrorIs(t, f.s.SetRunWave(f.ctx, uuid.New(), 1), store.ErrNotFound)
	require.ErrorIs(t, f.s.SetRunGraph(f.ctx, r.ID, uuid.New(), 1, nil), store.ErrNotFound)
}

func TestSetRunComment(t *testing.T) {
	f := newFixture(t)
	r := f.run(store.CreateRunParams{PRNumber: 7, Mode: v1.ModeApply, Trigger: v1.TriggerComment})
	assert.Nil(t, r.CommentID, "a new run has not looked up its comment")

	require.NoError(t, f.s.SetRunComment(f.ctx, r.ID, 123))
	got, err := f.s.GetRun(f.ctx, r.ID)
	require.NoError(t, err)
	require.NotNil(t, got.CommentID)
	assert.Equal(t, int64(123), *got.CommentID)
	listed, _, err := f.s.ListRuns(f.ctx, store.RunFilter{RepoID: f.repo.ID, PRNumber: 7})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.NotNil(t, listed[0].CommentID)
	assert.Equal(t, int64(123), *listed[0].CommentID)

	require.NoError(t, f.s.SetRunComment(f.ctx, r.ID, 0))
	got, err = f.s.GetRun(f.ctx, r.ID)
	require.NoError(t, err)
	require.NotNil(t, got.CommentID)
	assert.Equal(t, int64(0), *got.CommentID, "0 records that the run gets no comment")

	require.ErrorIs(t, f.s.SetRunComment(f.ctx, r.ID, -1), store.ErrInvalid)
	require.ErrorIs(t, f.s.SetRunComment(f.ctx, uuid.New(), 1), store.ErrNotFound)
}

func TestSupersedeRuns(t *testing.T) {
	f := newFixture(t)
	oldPlanning := f.run(store.CreateRunParams{SHA: "old", PRNumber: 5, Status: v1.RunPlanning})
	oldPlanned := f.run(store.CreateRunParams{SHA: "old", PRNumber: 5, Status: v1.RunPlanned})
	oldFailed := f.run(store.CreateRunParams{SHA: "older", PRNumber: 5, Status: v1.RunFailed})
	head := f.run(store.CreateRunParams{SHA: "head", PRNumber: 5})
	otherPR := f.run(store.CreateRunParams{SHA: "old", PRNumber: 6})
	push := f.run(store.CreateRunParams{SHA: "main1", Trigger: v1.TriggerPush})

	n, err := f.s.SupersedeRuns(f.ctx, f.repo.ID, 5, "head")
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	want := map[uuid.UUID]v1.RunStatus{
		oldPlanning.ID: v1.RunSuperseded,
		oldPlanned.ID:  v1.RunSuperseded,
		oldFailed.ID:   v1.RunFailed,
		head.ID:        v1.RunPending,
		otherPR.ID:     v1.RunPending,
		push.ID:        v1.RunPending,
	}
	for id, status := range want {
		got, err := f.s.GetRun(f.ctx, id)
		require.NoError(t, err)
		assert.Equal(t, status, got.Status, id)
		if status == v1.RunSuperseded {
			assert.NotNil(t, got.FinishedAt)
		}
	}

	n, err = f.s.SupersedeRuns(f.ctx, f.repo.ID, 0, "x")
	require.NoError(t, err)
	assert.Zero(t, n, "runs without a pull request are never superseded")
}

func TestRunStackPlanRunGuardAndLookup(t *testing.T) {
	f := newFixture(t)
	ids := f.stacks("stacks/a", "stacks/b")
	plan := f.run(store.CreateRunParams{Mode: v1.ModePlan})
	apply := f.run(store.CreateRunParams{Mode: v1.ModeApply})
	require.NoError(t, f.s.UpsertRunStacks(f.ctx, plan.ID, []store.RunStack{{StackID: ids["stacks/a"]}, {StackID: ids["stacks/b"]}}))
	require.NoError(t, f.s.UpsertRunStacks(f.ctx, apply.ID, []store.RunStack{{StackID: ids["stacks/a"]}}))
	planned := v1.StackPlanned
	for _, run := range []uuid.UUID{plan.ID, apply.ID} {
		_, err := f.s.UpdateRunStack(f.ctx, run, ids["stacks/a"], store.RunStackPatch{Status: &planned, PlanRunID: ptr(int64(41)), PlanRunAttempt: ptr(2)})
		require.NoError(t, err)
	}

	runs, err := f.s.ListRunsByPlanRun(f.ctx, plan.RepoID, 41, 2)
	require.NoError(t, err)
	require.Len(t, runs, 1, "only plan runs")
	assert.Equal(t, plan.ID, runs[0].ID)
	for _, miss := range []struct {
		repo, run int64
		attempt   int
	}{{plan.RepoID, 41, 1}, {plan.RepoID, 42, 2}, {plan.RepoID + 1, 41, 2}, {plan.RepoID, 0, 0}} {
		runs, err = f.s.ListRunsByPlanRun(f.ctx, miss.repo, miss.run, miss.attempt)
		require.NoError(t, err)
		assert.Empty(t, runs, "%+v", miss)
	}

	failed := v1.StackFailed
	_, err = f.s.UpdateRunStack(f.ctx, plan.ID, ids["stacks/a"], store.RunStackPatch{Status: &failed, IfPlanRunID: ptr(int64(41)), IfPlanRunAttempt: ptr(1)})
	require.ErrorIs(t, err, store.ErrConflict, "another attempt")
	_, err = f.s.UpdateRunStack(f.ctx, plan.ID, ids["stacks/a"], store.RunStackPatch{Status: &failed, IfPlanRunID: ptr(int64(40)), IfPlanRunAttempt: ptr(2)})
	require.ErrorIs(t, err, store.ErrConflict, "another workflow run")
	one, err := f.s.UpdateRunStack(f.ctx, plan.ID, ids["stacks/a"], store.RunStackPatch{Status: &failed, IfPlanRunID: ptr(int64(41)), IfPlanRunAttempt: ptr(2)})
	require.NoError(t, err)
	assert.Equal(t, v1.StackFailed, one.Status)
}

func TestRunStackStateLock(t *testing.T) {
	f := newFixture(t)
	ids := f.stacks("stacks/a")
	a := ids["stacks/a"]
	r := f.run(store.CreateRunParams{Mode: v1.ModePlan})
	require.NoError(t, f.s.UpsertRunStacks(f.ctx, r.ID, []store.RunStack{{StackID: a}}))

	created := time.Date(2026, 12, 1, 10, 15, 2, 123456000, time.UTC)
	lock := &v1.StateLockInfo{ID: "5f1c", Path: "acme-state/prod/vpc.tfstate", Operation: "OperationTypePlan", Who: "runner@x", Version: "1.10.5",
		Created: &created, Tool: v1.ToolTofu, Holder: &v1.StateLockHolder{RunID: "r-1", Mode: v1.ModePlan, Status: v1.StackUnknown, JobURL: "https://github.com/acme/infra/actions/runs/1/job/2"}}
	failed := v1.StackFailed
	errText := strings.Repeat("é", v1.MaxRunStackErrorText)
	updated, err := f.s.UpdateRunStack(f.ctx, r.ID, a, store.RunStackPatch{Status: &failed, ErrorText: &errText, SetStateLock: true, StateLock: lock})
	require.NoError(t, err)
	assert.Equal(t, lock, updated.StateLock)
	view := updated.ToV1()
	assert.Equal(t, lock, view.StateLock)
	assert.LessOrEqual(t, len(view.ErrorText), v1.MaxRunStackErrorText)
	assert.True(t, strings.HasPrefix(errText, view.ErrorText), "error text is cut on a rune boundary")
	assert.NotEmpty(t, view.ErrorText)

	history, _, err := f.s.StackHistory(f.ctx, a, 10, "")
	require.NoError(t, err)
	require.Len(t, history, 1)
	assert.Equal(t, lock, history[0].ToV1().StateLock)

	one, err := f.s.UpdateRunStack(f.ctx, r.ID, a, store.RunStackPatch{JobURL: ptr("https://example.com")})
	require.NoError(t, err)
	assert.Equal(t, lock, one.StateLock, "a patch that does not set the lock keeps it")

	planned := v1.StackPlanned
	one, err = f.s.UpdateRunStack(f.ctx, r.ID, a, store.RunStackPatch{Status: &planned, SetStateLock: true})
	require.NoError(t, err)
	assert.Nil(t, one.StateLock, "setting no lock clears it")
	assert.Nil(t, one.ToV1().StateLock)
}

func TestProbableStateLockHolder(t *testing.T) {
	f := newFixture(t)
	ids := f.stacks("stacks/a", "stacks/b")
	a := ids["stacks/a"]
	created := time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)
	row := func(mode v1.RunMode, status v1.StackStatus, started time.Time, finished *time.Time) store.Run {
		r := f.run(store.CreateRunParams{Mode: mode})
		require.NoError(t, f.s.UpsertRunStacks(f.ctx, r.ID, []store.RunStack{{StackID: a}, {StackID: ids["stacks/b"]}}))
		f.exec(`UPDATE run_stacks SET status = $3, started_at = $4, finished_at = $5, job_url = 'job-' || $1::text WHERE run_id = $1 AND stack_id = $2`,
			r.ID, a, string(status), started, finished)
		return r
	}
	at := func(d time.Duration) *time.Time { t := created.Add(d); return &t }

	current := row(v1.ModePlan, v1.StackFailed, created.Add(10*time.Minute), at(11*time.Minute))
	_, err := f.s.ProbableStateLockHolder(f.ctx, a, current.ID, created)
	require.ErrorIs(t, err, store.ErrNotFound, "the run that found the lock is never its holder")

	row(v1.ModePlan, v1.StackPlanned, created.Add(-10*time.Minute), at(-5*time.Minute))
	row(v1.ModePlan, v1.StackFailed, created.Add(-3*time.Minute), at(5*time.Minute))
	row(v1.ModePlan, v1.StackUnknown, created.Add(5*time.Minute), at(8*time.Minute))
	_, err = f.s.ProbableStateLockHolder(f.ctx, a, current.ID, created)
	require.ErrorIs(t, err, store.ErrNotFound, "finished before, failed, or started after the lock")

	unknown := row(v1.ModeDrift, v1.StackUnknown, created.Add(-20*time.Minute), at(30*time.Minute))
	got, err := f.s.ProbableStateLockHolder(f.ctx, a, current.ID, created)
	require.NoError(t, err)
	assert.Equal(t, unknown.ID, got.RunID)
	assert.Equal(t, v1.ModeDrift, got.RunMode)

	superseded := row(v1.ModePlan, v1.StackPlanned, created.Add(-2*time.Minute), nil)
	f.exec(`UPDATE runs SET status = 'superseded' WHERE id = $1`, superseded.ID)
	got, err = f.s.ProbableStateLockHolder(f.ctx, a, current.ID, created)
	require.NoError(t, err)
	assert.Equal(t, superseded.ID, got.RunID, "the row that started last wins")

	skewed := row(v1.ModeApply, v1.StackApplying, created.Add(30*time.Second), nil)
	got, err = f.s.ProbableStateLockHolder(f.ctx, a, current.ID, created)
	require.NoError(t, err)
	assert.Equal(t, skewed.ID, got.RunID, "a start within the clock skew counts")
	assert.Equal(t, "job-"+skewed.ID.String(), got.JobURL)

	_, err = f.s.ProbableStateLockHolder(f.ctx, ids["stacks/b"], current.ID, created)
	require.ErrorIs(t, err, store.ErrNotFound, "rows of other stacks never match")
}

func TestRunStacks(t *testing.T) {
	f := newFixture(t)
	ids := f.stacks("stacks/a", "stacks/b", "stacks/c")
	r := f.run(store.CreateRunParams{Mode: v1.ModeApply})

	source := f.run(store.CreateRunParams{Mode: v1.ModePlan}).ID
	rows := []store.RunStack{
		{StackID: ids["stacks/b"], Wave: 1, Reasons: []v1.Reason{v1.ReasonDependent}, Environment: "production", ReplanAfter: []string{"stacks/a"}, SourceRunID: &source,
			Tool: v1.ToolTofu, ToolVersion: "1.10.6", NoRefresh: true, Variant: &v1.PlanVariant{Replace: []string{`aws_instance.web["a"]`}, RequestedBy: "alice"}},
		{StackID: ids["stacks/a"], Wave: 0, Reasons: []v1.Reason{v1.ReasonChanged, v1.ReasonModule}, Environment: "production"},
		{StackID: ids["stacks/c"], Wave: 0, Status: v1.StackSkipped, Mode: v1.ModePlan},
	}
	require.NoError(t, f.s.UpsertRunStacks(f.ctx, r.ID, rows))
	require.NoError(t, f.s.UpsertRunStacks(f.ctx, r.ID, nil))

	got, err := f.s.GetRunStacks(f.ctx, r.ID)
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, []string{"stacks/a", "stacks/c", "stacks/b"}, []string{got[0].Key, got[1].Key, got[2].Key}, "ordered by wave then key")
	assert.Equal(t, v1.StackPending, got[0].Status)
	assert.Equal(t, v1.ModeApply, got[0].Mode, "mode defaults to the run's")
	assert.Equal(t, []v1.Reason{v1.ReasonChanged, v1.ReasonModule}, got[0].Reasons)
	assert.Equal(t, v1.StackSkipped, got[1].Status)
	assert.Equal(t, v1.ModePlan, got[1].Mode)
	assert.Empty(t, got[1].Reasons)
	assert.Equal(t, v1.DefaultEnvironment, got[1].Environment, "no environment mapping runs under the default one")
	assert.Empty(t, got[0].ReplanAfter)
	assert.Equal(t, []string{"stacks/a"}, got[2].ReplanAfter)
	assert.Equal(t, []string{"stacks/a"}, got[2].ToV1().ReplanAfter)
	assert.Nil(t, got[0].ToV1().ReplanAfter)
	assert.Nil(t, got[0].SourceRunID)
	require.NotNil(t, got[2].SourceRunID)
	assert.Equal(t, source, *got[2].SourceRunID)
	assert.Equal(t, v1.ToolTofu, got[2].Tool)
	assert.Equal(t, "1.10.6", got[2].ToolVersion)
	assert.Equal(t, v1.ToolTofu, got[2].ToV1().Tool)
	assert.Equal(t, "1.10.6", got[2].ToV1().ToolVersion)
	assert.Empty(t, got[0].Tool)
	assert.Empty(t, got[0].ToolVersion)
	assert.True(t, got[2].NoRefresh)
	assert.True(t, got[2].ToV1().NoRefresh)
	assert.False(t, got[0].NoRefresh)
	assert.Equal(t, &v1.PlanVariant{Replace: []string{`aws_instance.web["a"]`}, RequestedBy: "alice"}, got[2].Variant)
	assert.Equal(t, got[2].Variant, got[2].ToV1().Variant)
	assert.Nil(t, got[0].Variant)
	assert.Nil(t, got[0].ToV1().Variant)

	a := ids["stacks/a"]
	planned := v1.StackPlanned
	summary := &v1.PlanSummary{Adds: 2, Changes: 1, Replaces: 1, Added: []string{"aws_vpc.main"}}
	text := strings.Repeat("é", store.MaxPlanTextBytes)
	updated, err := f.s.UpdateRunStack(f.ctx, r.ID, a, store.RunStackPatch{
		Status:         &planned,
		Summary:        summary,
		HasChanges:     ptr(true),
		ExitCode:       ptr(2),
		ReplanRefused:  ptr(true),
		JobURL:         ptr("https://github.com/acme/infra/actions/runs/1/job/2"),
		PlanArtifact:   ptr(v1.PlanArtifactName("stacks/a", "abc123")),
		PlanRunID:      ptr(int64(1)),
		PlanRunAttempt: ptr(3),
		Tool:           ptr(v1.ToolTerraform),
		ToolVersion:    ptr("1.14.4"),
		NoRefresh:      ptr(true),
		Variant:        &v1.PlanVariant{RefreshOnly: true},
		PlanText:       &text,
	})
	require.NoError(t, err)
	assert.Equal(t, v1.StackPlanned, updated.Status)
	assert.Equal(t, 2, updated.Adds)
	assert.Equal(t, 1, updated.Replaces)
	assert.True(t, updated.HasChanges)
	require.NotNil(t, updated.ExitCode)
	assert.Equal(t, 2, *updated.ExitCode)
	assert.True(t, updated.ReplanRefused)
	assert.False(t, got[0].ReplanRefused)
	assert.Equal(t, int64(1), updated.PlanRunID)
	assert.Equal(t, 3, updated.PlanRunAttempt)
	assert.Zero(t, got[0].PlanRunAttempt)
	assert.Equal(t, v1.ToolTerraform, updated.Tool)
	assert.Equal(t, "1.14.4", updated.ToolVersion)
	assert.True(t, updated.NoRefresh)
	assert.Equal(t, &v1.PlanVariant{RefreshOnly: true}, updated.Variant)
	assert.Equal(t, summary, updated.Summary)
	assert.True(t, updated.PlanTextTruncated)
	assert.LessOrEqual(t, len(updated.PlanText), store.MaxPlanTextBytes)
	assert.True(t, strings.HasPrefix(text, updated.PlanText))
	assert.Equal(t, "é", updated.PlanText[len(updated.PlanText)-2:], "cut on a rune boundary")
	assert.NotNil(t, updated.FinishedAt)
	assert.Nil(t, updated.StartedAt)

	listed, err := f.s.GetRunStacks(f.ctx, r.ID)
	require.NoError(t, err)
	assert.Empty(t, listed[0].PlanText, "lists omit plan text")
	assert.True(t, listed[0].PlanTextTruncated)
	one, err := f.s.GetRunStack(f.ctx, r.ID, a)
	require.NoError(t, err)
	assert.Equal(t, updated.PlanText, one.PlanText)

	require.NoError(t, f.s.UpsertRunStacks(f.ctx, r.ID, []store.RunStack{{StackID: a, Wave: 4, Status: v1.StackPending}}))
	one, err = f.s.GetRunStack(f.ctx, r.ID, a)
	require.NoError(t, err)
	assert.Equal(t, 4, one.Wave)
	assert.Equal(t, v1.StackPlanned, one.Status, "re-upserting keeps reported results")
	assert.Equal(t, "1.14.4", one.ToolVersion, "re-upserting keeps the plan's tool version")
	assert.True(t, one.NoRefresh, "re-upserting keeps the plan's refresh")
	assert.Equal(t, &v1.PlanVariant{RefreshOnly: true}, one.Variant, "re-upserting keeps the plan's variant")

	applying := v1.StackApplying
	mode := v1.ModeApply
	one, err = f.s.UpdateRunStack(f.ctx, r.ID, a, store.RunStackPatch{
		Status: &applying, Mode: &mode, Environment: ptr(""), IfStatus: []v1.StackStatus{v1.StackPlanned},
	})
	require.NoError(t, err)
	assert.Equal(t, v1.DefaultEnvironment, one.Environment)
	assert.NotNil(t, one.StartedAt)
	assert.Nil(t, one.FinishedAt, "starting a phase clears finished_at")
	assert.Equal(t, updated.PlanText, one.PlanText, "nil fields are kept")

	_, err = f.s.UpdateRunStack(f.ctx, r.ID, a, store.RunStackPatch{Status: &planned, IfStatus: []v1.StackStatus{v1.StackPending}})
	require.ErrorIs(t, err, store.ErrConflict)
	_, err = f.s.UpdateRunStack(f.ctx, r.ID, uuid.New(), store.RunStackPatch{Status: &planned, IfStatus: []v1.StackStatus{v1.StackPending}})
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = f.s.UpdateRunStack(f.ctx, r.ID, uuid.New(), store.RunStackPatch{Status: &planned})
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = f.s.GetRunStack(f.ctx, r.ID, uuid.New())
	require.ErrorIs(t, err, store.ErrNotFound)

	_, err = f.s.UpdateRunStack(f.ctx, r.ID, a, store.RunStackPatch{PlanText: ptr("a\x00b")})
	require.ErrorIs(t, err, store.ErrInvalid, "Postgres text cannot hold NUL")
	_, err = f.s.UpdateRunStack(f.ctx, r.ID, a, store.RunStackPatch{ErrorText: ptr("bad \xff byte")})
	require.ErrorIs(t, err, store.ErrInvalid, "nor invalid UTF-8")

	err = f.s.UpsertRunStacks(f.ctx, r.ID, []store.RunStack{{StackID: uuid.New()}})
	require.ErrorIs(t, err, store.ErrNotFound)
	err = f.s.UpsertRunStacks(f.ctx, uuid.New(), []store.RunStack{{StackID: a}})
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestRunDetailChecksAndHistory(t *testing.T) {
	f := newFixture(t)
	ids := f.stacks("stacks/a", "stacks/b")
	a, b := ids["stacks/a"], ids["stacks/b"]

	runs := make([]store.Run, 0, 3)
	for i := range 3 {
		r := f.run(store.CreateRunParams{SHA: "s" + string(rune('0'+i)), PRNumber: 9})
		require.NoError(t, f.s.UpsertRunStacks(f.ctx, r.ID, []store.RunStack{{StackID: a}, {StackID: b, Wave: 1}}))
		runs = append(runs, r)
	}
	last := runs[2]
	applied, mode := v1.StackApplied, v1.ModeApply
	_, err := f.s.UpdateRunStack(f.ctx, runs[1].ID, a, store.RunStackPatch{Status: &applied, Mode: &mode})
	require.NoError(t, err)

	c, err := f.s.UpsertCheck(f.ctx, store.Check{RunID: last.ID, StackID: a, Name: "policy", Status: v1.CheckFail, Summary: "2 violations"})
	require.NoError(t, err)
	assert.Equal(t, "stacks/a", c.StackKey)
	c, err = f.s.UpsertCheck(f.ctx, store.Check{RunID: last.ID, StackID: a, Name: "policy", Status: v1.CheckPass, DetailsURL: "https://x"})
	require.NoError(t, err)
	assert.Equal(t, v1.CheckPass, c.Status)
	_, err = f.s.UpsertCheck(f.ctx, store.Check{RunID: last.ID, StackID: b, Name: "cost", Status: v1.CheckWarn})
	require.NoError(t, err)

	checkErrs := []struct {
		name  string
		check store.Check
		want  error
	}{
		{"stack not in run", store.Check{RunID: last.ID, StackID: uuid.New(), Name: "policy", Status: v1.CheckPass}, store.ErrNotFound},
		{"missing name", store.Check{RunID: last.ID, StackID: a, Status: v1.CheckPass}, store.ErrInvalid},
		{"bad status", store.Check{RunID: last.ID, StackID: a, Name: "x", Status: "maybe"}, store.ErrInvalid},
	}
	for _, tc := range checkErrs {
		_, err := f.s.UpsertCheck(f.ctx, tc.check)
		require.ErrorIs(t, err, tc.want, tc.name)
	}

	checks, err := f.s.ListChecks(f.ctx, last.ID)
	require.NoError(t, err)
	require.Len(t, checks, 2)
	assert.Equal(t, "policy", checks[0].Name)

	detail, err := f.s.RunDetail(f.ctx, last.ID)
	require.NoError(t, err)
	assert.Equal(t, last.ID.String(), detail.ID)
	require.Len(t, detail.Stacks, 2)
	assert.Equal(t, "stacks/a", detail.Stacks[0].Key)
	require.Len(t, detail.Stacks[0].Checks, 1)
	assert.Equal(t, v1.CheckPass, detail.Stacks[0].Checks[0].Status)
	assert.Equal(t, "cost", detail.Stacks[1].Checks[0].Name)
	assert.Nil(t, detail.Stacks[0].Lock)
	_, err = f.s.RunDetail(f.ctx, uuid.New())
	require.ErrorIs(t, err, store.ErrNotFound)

	conflicts, err := f.s.TryLockStacks(f.ctx, []uuid.UUID{a}, runs[1].ID, 9, "apply of #9")
	require.NoError(t, err)
	require.Empty(t, conflicts)
	detail, err = f.s.RunDetail(f.ctx, last.ID)
	require.NoError(t, err)
	require.NotNil(t, detail.Stacks[0].Lock)
	assert.Equal(t, runs[1].ID.String(), detail.Stacks[0].Lock.RunID)
	assert.Equal(t, "stacks/a", detail.Stacks[0].Lock.StackKey)
	assert.Equal(t, 9, detail.Stacks[0].Lock.PRNumber)
	assert.Nil(t, detail.Stacks[1].Lock)

	latestPlan, err := f.s.LatestRunStackForStack(f.ctx, a, v1.ModePlan)
	require.NoError(t, err)
	assert.Equal(t, last.ID, latestPlan.RunID)
	assert.Equal(t, 9, latestPlan.PRNumber)
	latestApply, err := f.s.LatestRunStackForStack(f.ctx, a, v1.ModeApply, v1.StackApplied)
	require.NoError(t, err)
	assert.Equal(t, runs[1].ID, latestApply.RunID)
	ref := latestApply.ToV1()
	assert.Equal(t, v1.StackApplied, ref.Status)
	assert.Equal(t, runs[1].SHA, ref.SHA)
	_, err = f.s.LatestRunStackForStack(f.ctx, b, v1.ModeApply)
	require.ErrorIs(t, err, store.ErrNotFound)

	var history []uuid.UUID
	cursor := ""
	for {
		page, next, err := f.s.StackHistory(f.ctx, a, 2, cursor)
		require.NoError(t, err)
		for _, h := range page {
			history = append(history, h.RunID)
		}
		if next == "" {
			break
		}
		cursor = next
	}
	assert.Equal(t, []uuid.UUID{runs[2].ID, runs[1].ID, runs[0].ID}, history)
	_, _, err = f.s.StackHistory(f.ctx, a, 2, "bad cursor")
	require.ErrorIs(t, err, store.ErrInvalid)
}

func TestDispatches(t *testing.T) {
	f := newFixture(t)
	r := f.run(store.CreateRunParams{Mode: v1.ModeApply})

	d, created, err := f.s.CreateDispatch(f.ctx, r.ID, 0, "production", v1.ModeApply)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, f.repo.ID, d.RepoID)
	assert.Nil(t, d.WorkflowRunID)

	again, created, err := f.s.CreateDispatch(f.ctx, r.ID, 0, "production", v1.ModeApply)
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, d.ID, again.ID)

	staging, _, err := f.s.CreateDispatch(f.ctx, r.ID, 0, "staging", v1.ModeApply)
	require.NoError(t, err)
	wave1, _, err := f.s.CreateDispatch(f.ctx, r.ID, 1, "production", v1.ModeApply)
	require.NoError(t, err)

	require.NoError(t, f.s.SetDispatchWorkflowRun(f.ctx, d.ID, 4242))
	require.NoError(t, f.s.SetDispatchWorkflowRun(f.ctx, d.ID, 4242), "linking the same run again is idempotent")
	require.ErrorIs(t, f.s.SetDispatchWorkflowRun(f.ctx, d.ID, 9999), store.ErrConflict,
		"another workflow run cannot claim a linked dispatch")
	require.ErrorIs(t, f.s.SetDispatchWorkflowRun(f.ctx, wave1.ID, 4242), store.ErrConflict,
		"one workflow run cannot stand for two dispatches")
	otherRun := f.run(store.CreateRunParams{SHA: "other", Mode: v1.ModeApply})
	otherDispatch, _, err := f.s.CreateDispatch(f.ctx, otherRun.ID, 0, "production", v1.ModeApply)
	require.NoError(t, err)
	require.ErrorIs(t, f.s.SetDispatchWorkflowRun(f.ctx, otherDispatch.ID, 4242), store.ErrConflict,
		"nor for a dispatch of another run")
	found, err := f.s.FindDispatchByWorkflowRun(f.ctx, 4242)
	require.NoError(t, err)
	assert.Equal(t, d.ID, found.ID)
	_, err = f.s.FindDispatchByWorkflowRun(f.ctx, 1)
	require.ErrorIs(t, err, store.ErrNotFound)

	done, err := f.s.CompleteDispatch(f.ctx, d.ID, "success")
	require.NoError(t, err)
	require.NotNil(t, done.CompletedAt)
	redone, err := f.s.CompleteDispatch(f.ctx, d.ID, "failure")
	require.NoError(t, err)
	assert.Equal(t, *done.CompletedAt, *redone.CompletedAt, "first completion time is kept")
	require.NoError(t, f.s.SetDispatchWorkflowRun(f.ctx, d.ID, 4242), "a completed dispatch keeps its workflow run")
	assert.Equal(t, "failure", redone.Conclusion)

	open, err := f.s.OpenDispatches(f.ctx)
	require.NoError(t, err)
	openIDs := make([]uuid.UUID, 0, len(open))
	for _, o := range open {
		openIDs = append(openIDs, o.ID)
	}
	assert.Equal(t, []uuid.UUID{staging.ID, wave1.ID, otherDispatch.ID}, openIDs, "open dispatches, oldest first")

	list, err := f.s.ListDispatches(f.ctx, r.ID)
	require.NoError(t, err)
	require.Len(t, list, 3)
	assert.Equal(t, []string{"production", "staging", "production"}, []string{list[0].Environment, list[1].Environment, list[2].Environment})

	unmapped, created, err := f.s.CreateDispatch(f.ctx, r.ID, 2, "", v1.ModeApply)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, v1.DefaultEnvironment, unmapped.Environment, "never an empty environment name")
	same, created, err := f.s.CreateDispatch(f.ctx, r.ID, 2, v1.DefaultEnvironment, v1.ModeApply)
	require.NoError(t, err)
	assert.False(t, created, "empty and default name the same (run, wave, environment)")
	assert.Equal(t, unmapped.ID, same.ID)
	replan, created, err := f.s.CreateDispatch(f.ctx, r.ID, 2, v1.DefaultEnvironment, v1.ModePlan)
	require.NoError(t, err)
	assert.True(t, created, "a plan dispatch of the wave must not stand in for its apply dispatch")
	assert.NotEqual(t, unmapped.ID, replan.ID)
	assert.Equal(t, v1.ModePlan, replan.Mode)
	f.exec(`UPDATE dispatches SET dispatched_at = dispatched_at - interval '1 hour' WHERE id = $1`, replan.ID)
	list, err = f.s.ListDispatches(f.ctx, r.ID)
	require.NoError(t, err)
	require.Len(t, list, 5)
	assert.Equal(t, []uuid.UUID{replan.ID, unmapped.ID}, []uuid.UUID{list[3].ID, list[4].ID},
		"dispatches of one wave and environment come in dispatch order")

	_, err = f.s.CompleteDispatch(f.ctx, uuid.New(), "x")
	require.ErrorIs(t, err, store.ErrNotFound)
	require.ErrorIs(t, f.s.SetDispatchWorkflowRun(f.ctx, uuid.New(), 1), store.ErrNotFound)
	_, _, err = f.s.CreateDispatch(f.ctx, uuid.New(), 0, "x", v1.ModeApply)
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestRestartUnsentDispatch(t *testing.T) {
	f := newFixture(t)
	r := f.run(store.CreateRunParams{Mode: v1.ModeApply})
	unsent, _, err := f.s.CreateDispatch(f.ctx, r.ID, 0, "production", v1.ModeApply)
	require.NoError(t, err)
	sent, _, err := f.s.CreateDispatch(f.ctx, r.ID, 1, "production", v1.ModeApply)
	require.NoError(t, err)
	_, err = f.s.MarkDispatchSent(f.ctx, sent.ID)
	require.NoError(t, err)

	at := unsent.DispatchedAt.Add(time.Hour).UTC().Truncate(time.Microsecond)
	moved, err := f.s.RestartUnsentDispatch(f.ctx, unsent.ID, at)
	require.NoError(t, err)
	assert.True(t, moved)
	got, err := f.s.GetDispatch(f.ctx, unsent.ID)
	require.NoError(t, err)
	assert.True(t, at.Equal(got.TimeoutFrom()))
	assert.True(t, unsent.DispatchedAt.Equal(got.DispatchedAt), "the dispatch time still bounds the search for its workflow run")

	moved, err = f.s.RestartUnsentDispatch(f.ctx, unsent.ID, at.Add(-time.Minute))
	require.NoError(t, err)
	assert.False(t, moved, "an older time does not move a dispatch back")
	got, err = f.s.GetDispatch(f.ctx, unsent.ID)
	require.NoError(t, err)
	assert.True(t, at.Equal(got.TimeoutFrom()))

	moved, err = f.s.RestartUnsentDispatch(f.ctx, sent.ID, at)
	require.NoError(t, err)
	assert.False(t, moved, "a sent dispatch keeps its time")
	got, err = f.s.GetDispatch(f.ctx, sent.ID)
	require.NoError(t, err)
	assert.Nil(t, got.HeldAt)
	assert.True(t, sent.DispatchedAt.Equal(got.TimeoutFrom()))
}

func TestRestartHeldDispatches(t *testing.T) {
	f := newFixture(t)
	other := f.addRepo(2, 200, "globex", "globex/platform")
	unsent := func(p store.CreateRunParams) store.Dispatch {
		t.Helper()
		r := f.run(p)
		d, _, err := f.s.CreateDispatch(f.ctx, r.ID, 0, "production", p.Mode)
		require.NoError(t, err)
		return d
	}
	apply := unsent(store.CreateRunParams{Mode: v1.ModeApply, Trigger: v1.TriggerComment})
	drift := unsent(store.CreateRunParams{Mode: v1.ModeDrift, Trigger: v1.TriggerSchedule})
	plan := unsent(store.CreateRunParams{Mode: v1.ModePlan})
	elsewhere := unsent(store.CreateRunParams{RepoID: other.ID, Mode: v1.ModeApply, Trigger: v1.TriggerComment})
	sent := unsent(store.CreateRunParams{Mode: v1.ModeApply, Trigger: v1.TriggerComment})
	_, err := f.s.MarkDispatchSent(f.ctx, sent.ID)
	require.NoError(t, err)
	restarted := func(d store.Dispatch, at time.Time) bool {
		t.Helper()
		got, err := f.s.GetDispatch(f.ctx, d.ID)
		require.NoError(t, err)
		return at.Equal(got.TimeoutFrom()) && d.DispatchedAt.Equal(got.DispatchedAt)
	}

	at := apply.DispatchedAt.Add(time.Hour).UTC().Truncate(time.Microsecond)
	moved, err := f.s.RestartHeldDispatches(f.ctx, &f.repo.ID, false, at)
	require.NoError(t, err)
	assert.Equal(t, int64(1), moved)
	assert.True(t, restarted(apply, at))
	assert.False(t, restarted(drift, at), "a freeze without drift held no drift check")
	assert.False(t, restarted(plan, at), "a freeze holds no plan")
	assert.False(t, restarted(elsewhere, at), "a freeze of a repository holds nothing of another")
	assert.False(t, restarted(sent, at), "a sent dispatch keeps its time")

	later := at.Add(time.Hour)
	moved, err = f.s.RestartHeldDispatches(f.ctx, nil, true, later)
	require.NoError(t, err)
	assert.Equal(t, int64(3), moved)
	assert.True(t, restarted(apply, later))
	assert.True(t, restarted(drift, later))
	assert.True(t, restarted(elsewhere, later))
	assert.False(t, restarted(plan, later))
}

func TestAbandonUnsentDispatch(t *testing.T) {
	f := newFixture(t)
	r := f.run(store.CreateRunParams{Mode: v1.ModeDrift})
	unsent, _, err := f.s.CreateDispatch(f.ctx, r.ID, 0, "production", v1.ModeDrift)
	require.NoError(t, err)
	sent, _, err := f.s.CreateDispatch(f.ctx, r.ID, 1, "production", v1.ModeDrift)
	require.NoError(t, err)
	_, err = f.s.MarkDispatchSent(f.ctx, sent.ID)
	require.NoError(t, err)
	bound, _, err := f.s.CreateDispatch(f.ctx, r.ID, 2, "production", v1.ModeDrift)
	require.NoError(t, err)
	require.NoError(t, f.s.SetDispatchWorkflowRun(f.ctx, bound.ID, 4242))

	_, err = f.s.AbandonUnsentDispatch(f.ctx, sent.ID, "archived")
	require.ErrorIs(t, err, store.ErrConflict, "a sent dispatch is not abandoned")
	_, err = f.s.AbandonUnsentDispatch(f.ctx, bound.ID, "archived")
	require.ErrorIs(t, err, store.ErrConflict, "a bound dispatch is not abandoned")
	_, err = f.s.AbandonUnsentDispatch(f.ctx, uuid.New(), "archived")
	require.ErrorIs(t, err, store.ErrNotFound)

	done, err := f.s.AbandonUnsentDispatch(f.ctx, unsent.ID, "archived")
	require.NoError(t, err)
	require.NotNil(t, done.CompletedAt)
	assert.Equal(t, "archived", done.Conclusion)
	_, err = f.s.AbandonUnsentDispatch(f.ctx, unsent.ID, "archived")
	require.ErrorIs(t, err, store.ErrConflict, "a completed dispatch is not abandoned again")
	require.ErrorIs(t, f.s.SetDispatchWorkflowRun(f.ctx, unsent.ID, 5151), store.ErrConflict,
		"an abandoned dispatch is not bound to a workflow run")
	_, err = f.s.CompleteDispatch(f.ctx, bound.ID, "success")
	require.NoError(t, err)
	require.NoError(t, f.s.SetDispatchWorkflowRun(f.ctx, bound.ID, 4242), "relinking a completed dispatch to its own run is still a no-op")
}

func TestAbandonDispatch(t *testing.T) {
	f := newFixture(t)
	ids := f.stacks("stacks/a", "stacks/b", "stacks/c", "stacks/d")
	a, b, c, d := ids["stacks/a"], ids["stacks/b"], ids["stacks/c"], ids["stacks/d"]
	r := f.run(store.CreateRunParams{Mode: v1.ModeApply})
	rows := []store.RunStack{
		{StackID: a, Mode: v1.ModeApply, Status: v1.StackPlanned},
		{StackID: b, Mode: v1.ModeApply, Status: v1.StackPlanned},
		{StackID: c, Mode: v1.ModeApply, Status: v1.StackPlanned},
		{StackID: d, Mode: v1.ModeApply, Status: v1.StackPlanned},
	}
	require.NoError(t, f.s.UpsertRunStacks(f.ctx, r.ID, rows))
	carry := func(env string, stacks ...uuid.UUID) store.Dispatch {
		dp, _, err := f.s.CreateDispatch(f.ctx, r.ID, 0, env, v1.ModeApply)
		require.NoError(t, err)
		for _, id := range stacks {
			_, err := f.s.UpdateRunStack(f.ctx, r.ID, id, store.RunStackPatch{DispatchID: &dp.ID})
			require.NoError(t, err)
		}
		return dp
	}
	unsent := carry("production", a, b)
	sent := carry("staging", c)
	running := carry("eu", d)
	_, err := f.s.MarkDispatchSent(f.ctx, sent.ID)
	require.NoError(t, err)
	applying := v1.StackApplying
	_, err = f.s.UpdateRunStack(f.ctx, r.ID, d, store.RunStackPatch{Status: &applying})
	require.NoError(t, err)

	dropped, err := f.s.AbandonDispatch(f.ctx, unsent.ID, "cancelled")
	require.NoError(t, err)
	assert.ElementsMatch(t, []uuid.UUID{a, b}, dropped)
	got, err := f.s.GetDispatch(f.ctx, unsent.ID)
	require.NoError(t, err)
	require.NotNil(t, got.CompletedAt)
	assert.Equal(t, "cancelled", got.Conclusion)
	again, err := f.s.AbandonDispatch(f.ctx, unsent.ID, "cancelled")
	require.NoError(t, err)
	assert.Empty(t, again, "a completed dispatch is left alone")
	require.ErrorIs(t, f.s.SetDispatchWorkflowRun(f.ctx, unsent.ID, 4242), store.ErrConflict,
		"no workflow run binds to an abandoned dispatch")

	for _, dp := range []store.Dispatch{sent, running} {
		kept, err := f.s.AbandonDispatch(f.ctx, dp.ID, "cancelled")
		require.NoError(t, err)
		assert.Empty(t, kept, "a sent dispatch, or one with a stack past planned, reached GitHub")
		open, err := f.s.GetDispatch(f.ctx, dp.ID)
		require.NoError(t, err)
		assert.Nil(t, open.CompletedAt)
	}
	stacks, err := f.s.GetRunStacks(f.ctx, r.ID)
	require.NoError(t, err)
	for _, rs := range stacks {
		switch rs.StackID {
		case a, b:
			assert.Nil(t, rs.DispatchID)
		default:
			assert.NotNil(t, rs.DispatchID)
		}
	}
}

func TestWaiveCheck(t *testing.T) {
	f := newFixture(t)
	ids := f.stacks("stacks/a", "stacks/b")
	a, b := ids["stacks/a"], ids["stacks/b"]
	r := f.run(store.CreateRunParams{SHA: "s1", PRNumber: 9})
	require.NoError(t, f.s.UpsertRunStacks(f.ctx, r.ID, []store.RunStack{{StackID: a}, {StackID: b}}))

	failed, err := f.s.UpsertCheck(f.ctx, store.Check{RunID: r.ID, StackID: a, Name: "policy", Status: v1.CheckFail, Summary: "2 violations"})
	require.NoError(t, err)
	assert.False(t, failed.Waived())
	passed, err := f.s.UpsertCheck(f.ctx, store.Check{RunID: r.ID, StackID: b, Name: "policy", Status: v1.CheckPass})
	require.NoError(t, err)

	waive := store.CheckWaiver{RunID: r.ID, StackID: a, Name: "policy", WaivedBy: "alice", Reason: "temporary rule for the migration", VerdictAt: failed.UpdatedAt}
	got, err := f.s.WaiveCheck(f.ctx, waive)
	require.NoError(t, err)
	require.True(t, got.Waived())
	assert.Equal(t, "stacks/a", got.StackKey)
	assert.Equal(t, v1.CheckFail, got.Status, "the verdict stays as the hook reported it")
	waiver := got.ToV1().Waiver
	require.NotNil(t, waiver)
	assert.Equal(t, "alice", waiver.WaivedBy)
	assert.Equal(t, "temporary rule for the migration", waiver.Reason)
	assert.Equal(t, "2 violations", waiver.Summary)
	assert.False(t, waiver.WaivedAt.IsZero())

	_, err = f.s.WaiveCheck(f.ctx, store.CheckWaiver{RunID: r.ID, StackID: a, Name: "policy", WaivedBy: "bob", VerdictAt: failed.UpdatedAt})
	require.ErrorIs(t, err, store.ErrConflict, "a waived verdict is not waived again")
	_, err = f.s.WaiveCheck(f.ctx, store.CheckWaiver{RunID: r.ID, StackID: b, Name: "policy", WaivedBy: "bob", VerdictAt: passed.UpdatedAt})
	require.ErrorIs(t, err, store.ErrConflict, "only a failed verdict can be waived")
	_, err = f.s.WaiveCheck(f.ctx, store.CheckWaiver{RunID: r.ID, StackID: b, Name: "cost", WaivedBy: "bob", VerdictAt: passed.UpdatedAt})
	require.ErrorIs(t, err, store.ErrConflict, "a check never reported cannot be waived")

	detail, err := f.s.RunDetail(f.ctx, r.ID)
	require.NoError(t, err)
	require.Len(t, detail.Stacks[0].Checks, 1)
	require.NotNil(t, detail.Stacks[0].Checks[0].Waiver)
	assert.Equal(t, "alice", detail.Stacks[0].Checks[0].Waiver.WaivedBy)
	assert.Nil(t, detail.Stacks[1].Checks[0].Waiver)
	stored, err := f.s.GetCheck(f.ctx, r.ID, a, "policy")
	require.NoError(t, err)
	require.True(t, stored.Waived())
	assert.Equal(t, "alice", *stored.WaivedBy)
	assert.Equal(t, "stacks/a", stored.StackKey)
	_, err = f.s.GetCheck(f.ctx, r.ID, a, "cost")
	require.ErrorIs(t, err, store.ErrNotFound)

	again, err := f.s.UpsertCheck(f.ctx, store.Check{RunID: r.ID, StackID: a, Name: "policy", Status: v1.CheckFail, Summary: "2 violations"})
	require.NoError(t, err)
	assert.False(t, again.Waived(), "a verdict reported again after the waiver is not waived")
	checks, err := f.s.ListChecks(f.ctx, r.ID)
	require.NoError(t, err)
	assert.False(t, checks[0].Waived())
	stored, err = f.s.GetCheck(f.ctx, r.ID, a, "policy")
	require.NoError(t, err)
	assert.False(t, stored.Waived(), "the verdict reported again is read without the earlier waiver")

	_, err = f.s.WaiveCheck(f.ctx, store.CheckWaiver{RunID: r.ID, StackID: a, Name: "policy", WaivedBy: "bob", VerdictAt: failed.UpdatedAt})
	require.ErrorIs(t, err, store.ErrConflict, "a waiver names the verdict it accepts")
	got, err = f.s.WaiveCheck(f.ctx, store.CheckWaiver{RunID: r.ID, StackID: a, Name: "policy", WaivedBy: "bob", Reason: "still accepted", VerdictAt: again.UpdatedAt})
	require.NoError(t, err)
	assert.Equal(t, "bob", *got.WaivedBy, "the new verdict can be waived again")

	_, err = f.s.WaiveCheck(f.ctx, store.CheckWaiver{RunID: r.ID, StackID: a, Name: "policy", VerdictAt: again.UpdatedAt})
	require.ErrorIs(t, err, store.ErrInvalid)
}

func TestEachVerdictOfACheckHasItsOwnTime(t *testing.T) {
	f := newFixture(t)
	a := f.stacks("stacks/a")["stacks/a"]
	r := f.run(store.CreateRunParams{SHA: "s1", PRNumber: 9})
	require.NoError(t, f.s.UpsertRunStacks(f.ctx, r.ID, []store.RunStack{{StackID: a}}))
	verdict := store.Check{RunID: r.ID, StackID: a, Name: "policy", Status: v1.CheckFail, Summary: "2 violations"}
	require.NoError(t, f.s.InTx(f.ctx, func(tx *store.Store) error {
		first, err := tx.UpsertCheck(f.ctx, verdict)
		require.NoError(t, err)
		_, err = tx.WaiveCheck(f.ctx, store.CheckWaiver{RunID: r.ID, StackID: a, Name: "policy", WaivedBy: "alice", Reason: "accepted", VerdictAt: first.UpdatedAt})
		require.NoError(t, err)
		again, err := tx.UpsertCheck(f.ctx, verdict)
		require.NoError(t, err)
		assert.True(t, again.UpdatedAt.After(first.UpdatedAt), "a verdict written in the same transaction is still a new one")
		assert.False(t, again.Waived(), "the waiver of the first verdict does not cover the next")
		return nil
	}))
}

func TestWaiveCheckWaitsForANewerVerdict(t *testing.T) {
	f := newFixture(t)
	a := f.stacks("stacks/a")["stacks/a"]
	r := f.run(store.CreateRunParams{SHA: "s1", PRNumber: 9})
	require.NoError(t, f.s.UpsertRunStacks(f.ctx, r.ID, []store.RunStack{{StackID: a}}))
	first, err := f.s.UpsertCheck(f.ctx, store.Check{RunID: r.ID, StackID: a, Name: "policy", Status: v1.CheckFail, Summary: "2 violations"})
	require.NoError(t, err)

	conn, err := f.s.Pool().Acquire(f.ctx)
	require.NoError(t, err)
	defer conn.Release()
	tx, err := conn.Begin(f.ctx)
	require.NoError(t, err)
	var newer time.Time
	require.NoError(t, tx.QueryRow(f.ctx, `UPDATE checks SET summary = '3 violations', updated_at = now()
		WHERE run_id = $1 AND stack_id = $2 AND name = 'policy' RETURNING updated_at`, r.ID, a).Scan(&newer))
	_, err = tx.Exec(f.ctx, `INSERT INTO check_waivers (run_id, stack_id, name, waived_by, reason, summary, verdict_at)
		VALUES ($1, $2, 'policy', 'bob', 'accepted', '3 violations', $3)`, r.ID, a, newer)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		_, err := f.s.WaiveCheck(f.ctx, store.CheckWaiver{RunID: r.ID, StackID: a, Name: "policy", WaivedBy: "alice", Reason: "old", VerdictAt: first.UpdatedAt})
		done <- err
	}()
	f.waitBlockedBy(tx, "the waiver of the earlier verdict should wait for the newer verdict")
	require.NoError(t, tx.Commit(f.ctx))

	require.ErrorIs(t, <-done, store.ErrConflict, "the earlier verdict is no longer the one to waive")
	got, err := f.s.GetCheck(f.ctx, r.ID, a, "policy")
	require.NoError(t, err)
	require.True(t, got.Waived(), "the newer verdict keeps its waiver")
	assert.Equal(t, "bob", *got.WaivedBy)
}
