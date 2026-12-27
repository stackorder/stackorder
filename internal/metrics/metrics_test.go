package metrics_test

import (
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/metrics"
	"github.com/stackorder/stackorder/internal/testutil/metricstest"
)

type runsMetrics interface {
	RunStatusChanged(repo string, status v1.RunStatus, trigger v1.Trigger, mode v1.RunMode)
	RunCreated(repo string, trigger v1.Trigger, mode v1.RunMode)
	StackFinished(repo string, mode v1.RunMode, status v1.StackStatus, d time.Duration)
	Dispatched(repo string, mode v1.RunMode, ok bool)
	RepoMark() uint64
	SetDriftedStacks(byRepo map[string]int, mark uint64)
	DriftCheckSkipped(reason string)
	LockMark() uint64
	SetLocksHeld(n int, mark uint64)
	SetPendingObjectDeletions(n int)
	SetPendingRenders(n int)
	SetRemovedWithResources(n int)
	SetFreezesActive(repository, server int)
	CommandReceived(verb string, accepted bool)
	BreakGlassApplied(repo string)
	ArtifactWrite(ok bool)
}

var (
	_ runsMetrics = (*metrics.Registry)(nil)
	_ gh.Metrics  = (*metrics.Registry)(nil)
)

func touchAll(r *metrics.Registry) {
	r.RunStatusChanged("acme/infra", v1.RunPlanning, v1.TriggerPullRequest, v1.ModePlan)
	r.RunCreated("acme/infra", v1.TriggerPullRequest, v1.ModePlan)
	r.StackFinished("acme/infra", v1.ModeApply, v1.StackApplied, 42*time.Second)
	r.Dispatched("acme/infra", v1.ModeApply, true)
	r.SetDriftedStacks(map[string]int{"acme/infra": 3}, r.RepoMark())
	r.InitRepos("acme/dns")
	r.DriftCheckSkipped("locked")
	r.SetLocksHeld(2, r.LockMark())
	r.SetPendingObjectDeletions(5)
	r.SetPendingRenders(1)
	r.SetRemovedWithResources(2)
	r.SetFreezesActive(1, 1)
	r.CommandReceived("apply", true)
	r.BreakGlassApplied("acme/infra")
	r.WebhookReceived("push")
	r.WebhookDuplicate()
	r.ObserveWebhookLag(150 * time.Millisecond)
	r.EventProcessed("push", metrics.ResultDead)
	r.JobProcessed("reconcile", metrics.ResultOK)
	r.SetQueueDepth(metrics.QueueEvents, 7)
	r.SetBacklog(metrics.Backlog{Locks: metrics.Unfinished{Count: 1, Oldest: time.Hour}}, r.LockMark())
	r.SetSchedulerLeader(true)
	r.ArtifactWrite(true)
	r.ArtifactRead(false)
	r.ObserveRequest(http.MethodPost, "/repos/{owner}/{repo}/check-runs", http.StatusCreated, 80*time.Millisecond)
	r.ObserveRateLimit("42", 4999, time.Unix(1_800_000_000, 0))
	r.HTTPMiddleware("GET /v1/me")(http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/me", nil))
	r.InitEventKind("push")
	r.InitJobKind("reconcile")
	r.InitArtifactStore()
}

func TestRegistryExportsEveryMetric(t *testing.T) {
	first, second := metrics.New(), metrics.New()
	touchAll(first)
	touchAll(second)

	families, err := first.Registry().Gather()
	require.NoError(t, err)
	var names []string
	goRuntime := false
	for _, f := range families {
		if strings.HasPrefix(f.GetName(), metrics.Namespace+"_") {
			names = append(names, f.GetName())
		}
		goRuntime = goRuntime || f.GetName() == "go_goroutines"
	}
	want := []string{
		"stackorder_artifact_operations_total",
		"stackorder_break_glass_applies_total",
		"stackorder_build_info",
		"stackorder_commands_total",
		"stackorder_dispatch_oldest_open_seconds",
		"stackorder_dispatches_open",
		"stackorder_dispatches_total",
		"stackorder_drift_checks_skipped_total",
		"stackorder_drifted_stacks",
		"stackorder_events_dead_total",
		"stackorder_events_processed_total",
		"stackorder_freezes_active",
		"stackorder_github_rate_limit_remaining",
		"stackorder_github_request_duration_seconds",
		"stackorder_github_requests_total",
		"stackorder_http_request_duration_seconds",
		"stackorder_http_requests_total",
		"stackorder_jobs_processed_total",
		"stackorder_lock_oldest_held_seconds",
		"stackorder_locks_held",
		"stackorder_pending_object_deletions",
		"stackorder_pending_renders",
		"stackorder_queue_depth",
		"stackorder_run_oldest_open_seconds",
		"stackorder_runs_created_total",
		"stackorder_runs_open",
		"stackorder_runs_total",
		"stackorder_scheduler_leader",
		"stackorder_stack_duration_seconds",
		"stackorder_stack_finished_total",
		"stackorder_stack_oldest_in_flight_seconds",
		"stackorder_stacks_in_flight",
		"stackorder_stacks_removed_with_resources",
		"stackorder_webhook_duplicates_total",
		"stackorder_webhook_lag_seconds",
		"stackorder_webhook_received_total",
	}
	assert.Equal(t, want, names)
	assert.True(t, goRuntime, "the Go runtime collector is registered")

	problems, err := testutil.GatherAndLint(first.Registry(), want...)
	require.NoError(t, err)
	assert.Empty(t, problems)
}

func repoSeries(want map[string]bool, repo string) {
	for _, mode := range []string{"plan", "apply", "drift"} {
		for _, result := range []string{"ok", "error"} {
			want[`stackorder_dispatches_total{mode="`+mode+`",repo="`+repo+`",result="`+result+`"}`] = true
		}
		for _, status := range []string{"applied", "planned", "failed", "blocked", "noop", "unconfirmed", "unknown", "skipped", "cancelled"} {
			want[`stackorder_stack_finished_total{mode="`+mode+`",repo="`+repo+`",status="`+status+`"}`] = true
		}
		for _, trigger := range []string{"pull_request", "comment", "push", "schedule", "rerequest", "manual"} {
			want[`stackorder_runs_created_total{mode="`+mode+`",repo="`+repo+`",trigger="`+trigger+`"}`] = true
			want[`stackorder_runs_total{mode="`+mode+`",repo="`+repo+`",status="failed",trigger="`+trigger+`"}`] = true
		}
	}
}

func zeroCounters(t *testing.T, r *metrics.Registry) map[string]bool {
	t.Helper()
	got := map[string]bool{}
	for series, value := range metricstest.Scrape(t, r) {
		if !strings.HasPrefix(series, metrics.Namespace+"_") || !strings.Contains(series, "_total{") {
			continue
		}
		assert.Zero(t, value, series)
		got[series] = true
	}
	return got
}

func TestFreshRegistryExportsClosedLabelSetsAtZero(t *testing.T) {
	want := map[string]bool{`stackorder_events_processed_total{kind="other",result="ignored"}`: true}
	for _, verb := range []string{"plan", "apply", "break-glass", "waive", "cancel", "unlock", "help", "other"} {
		for _, accepted := range []string{"true", "false"} {
			want[`stackorder_commands_total{accepted="`+accepted+`",verb="`+verb+`"}`] = true
		}
	}
	assert.Equal(t, want, zeroCounters(t, metrics.New()),
		"a fresh registry exports exactly the closed label sets, no repository's series before InitRepos and no artifact series without a bucket")

	r := metrics.New()
	r.InitRepos("acme/infra-network", "acme/dns", "acme/dns")
	withRepos := maps.Clone(want)
	repoSeries(withRepos, "acme/infra-network")
	repoSeries(withRepos, "acme/dns")
	assert.Equal(t, withRepos, zeroCounters(t, r), "InitRepos exports each repository's closed label sets")

	withoutLabel := maps.Clone(want)
	repoSeries(withoutLabel, "")
	assert.Equal(t, withoutLabel, zeroCounters(t, metrics.New(metrics.WithoutRepoLabel())),
		"without the repo label the closed label sets are exported once, with an empty repo")
}

func TestFirstRecordOfARepositoryExportsItsClosedLabelSets(t *testing.T) {
	r := metrics.New()
	r.RunCreated("acme/infra-network", v1.TriggerComment, v1.ModeApply)

	samples := metricstest.Scrape(t, r)
	assert.InDelta(t, 1, samples[`stackorder_runs_created_total{mode="apply",repo="acme/infra-network",trigger="comment"}`], 0)
	for _, series := range []string{
		`stackorder_dispatches_total{mode="apply",repo="acme/infra-network",result="error"}`,
		`stackorder_stack_finished_total{mode="apply",repo="acme/infra-network",status="failed"}`,
		`stackorder_runs_total{mode="apply",repo="acme/infra-network",status="failed",trigger="comment"}`,
	} {
		value, ok := samples[series]
		if assert.True(t, ok, "no sample %s", series) {
			assert.Zero(t, value, series)
		}
	}
}

func TestRepoLabelSets(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []metrics.Option
		repo string
	}{
		{name: "with the repo label", repo: "acme/infra-network"},
		{name: "without the repo label", opts: []metrics.Option{metrics.WithoutRepoLabel()}, repo: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := metrics.New(tc.opts...)
			r.RunStatusChanged("acme/infra-network", v1.RunApplied, v1.TriggerComment, v1.ModeApply)
			r.RunCreated("acme/infra-network", v1.TriggerComment, v1.ModeApply)
			r.StackFinished("acme/infra-network", v1.ModeApply, v1.StackFailed, time.Minute)
			r.Dispatched("acme/infra-network", v1.ModeApply, false)
			r.SetDriftedStacks(map[string]int{"acme/infra-network": 2}, r.RepoMark())

			want := map[string][]string{
				"stackorder_runs_total":             {"mode", "repo", "status", "trigger"},
				"stackorder_runs_created_total":     {"mode", "repo", "trigger"},
				"stackorder_stack_finished_total":   {"mode", "repo", "status"},
				"stackorder_stack_duration_seconds": {"mode", "repo"},
				"stackorder_dispatches_total":       {"mode", "repo", "result"},
				"stackorder_drifted_stacks":         {"repo"},
			}
			families, err := r.Registry().Gather()
			require.NoError(t, err)
			seen := 0
			for _, f := range families {
				labels, ok := want[f.GetName()]
				if !ok {
					continue
				}
				seen++
				for _, m := range f.GetMetric() {
					names := make([]string, 0, len(m.GetLabel()))
					for _, l := range m.GetLabel() {
						names = append(names, l.GetName())
						if l.GetName() == "repo" {
							assert.Equal(t, tc.repo, l.GetValue(), f.GetName())
						}
					}
					assert.Equal(t, labels, names, f.GetName())
				}
			}
			assert.Equal(t, len(want), seen)

			samples := metricstest.Scrape(t, r)
			repo := `repo="` + tc.repo + `"`
			assert.InDelta(t, 1, samples[`stackorder_stack_finished_total{mode="apply",`+repo+`,status="failed"}`], 0)
			assert.InDelta(t, 1, samples[`stackorder_dispatches_total{mode="apply",`+repo+`,result="error"}`], 0)
			assert.InDelta(t, 1, samples[`stackorder_stack_duration_seconds_count{mode="apply",`+repo+`}`], 0)
			assert.InDelta(t, 2, samples[`stackorder_drifted_stacks{`+repo+`}`], 0)
		})
	}
}

func TestRepositoriesAreCountedApart(t *testing.T) {
	r := metrics.New()
	r.StackFinished("acme/infra-network", v1.ModeApply, v1.StackFailed, 0)
	r.StackFinished("acme/infra-network", v1.ModeApply, v1.StackFailed, 0)
	r.StackFinished("acme/dns", v1.ModeApply, v1.StackFailed, 0)
	r.Dispatched("acme/dns", v1.ModePlan, false)

	samples := metricstest.Scrape(t, r)
	assert.InDelta(t, 2, samples[`stackorder_stack_finished_total{mode="apply",repo="acme/infra-network",status="failed"}`], 0)
	assert.InDelta(t, 1, samples[`stackorder_stack_finished_total{mode="apply",repo="acme/dns",status="failed"}`], 0)
	assert.InDelta(t, 1, samples[`stackorder_dispatches_total{mode="plan",repo="acme/dns",result="error"}`], 0)
	assert.Zero(t, samples[`stackorder_dispatches_total{mode="plan",repo="acme/infra-network",result="error"}`])
}

func TestDriftedStacksByRepository(t *testing.T) {
	r := metrics.New()
	r.SetDriftedStacks(map[string]int{"acme/infra-network": 3, "acme/dns": 1, "acme/legacy": 0}, r.RepoMark())
	r.SetDriftedStacks(map[string]int{"acme/infra-network": 2, "acme/legacy": 0}, r.RepoMark())

	samples := metricstest.Scrape(t, r)
	assert.InDelta(t, 2, samples[`stackorder_drifted_stacks{repo="acme/infra-network"}`], 0)
	value, ok := samples[`stackorder_drifted_stacks{repo="acme/legacy"}`]
	assert.True(t, ok, "a repository without drift is exported at 0")
	assert.Zero(t, value)
	_, ok = samples[`stackorder_drifted_stacks{repo="acme/dns"}`]
	assert.False(t, ok, "a repository the last read left out is no longer exported")

	r.SetDriftedStacks(map[string]int{}, r.RepoMark())
	for series := range metricstest.Scrape(t, r) {
		assert.NotContains(t, series, "stackorder_drifted_stacks")
	}
}

func TestRepositoryLeftOutOfTheDriftReadIsRetired(t *testing.T) {
	r := metrics.New()
	r.InitRepos("acme/infra-network", "acme/legacy")
	r.StackFinished("acme/legacy", v1.ModeApply, v1.StackFailed, time.Minute)
	r.RunStatusChanged("acme/legacy", v1.RunApplied, v1.TriggerComment, v1.ModeApply)
	r.StackFinished("acme/infra-network", v1.ModeApply, v1.StackFailed, 0)

	r.SetDriftedStacks(map[string]int{"acme/infra-network": 0}, r.RepoMark())

	samples := metricstest.Scrape(t, r)
	for series := range samples {
		assert.NotContains(t, series, `repo="acme/legacy"`, "a repository the server no longer stores stops being exported")
	}
	assert.InDelta(t, 1, samples[`stackorder_stack_finished_total{mode="apply",repo="acme/infra-network",status="failed"}`], 0)
	_, ok := samples[`stackorder_dispatches_total{mode="plan",repo="acme/infra-network",result="error"}`]
	assert.True(t, ok, "a stored repository keeps its series")

	r.Dispatched("acme/legacy", v1.ModePlan, false)
	samples = metricstest.Scrape(t, r)
	assert.InDelta(t, 1, samples[`stackorder_dispatches_total{mode="plan",repo="acme/legacy",result="error"}`], 0)
	value, ok := samples[`stackorder_stack_finished_total{mode="apply",repo="acme/legacy",status="failed"}`]
	assert.True(t, ok, "a repository recorded again gets its series back at 0")
	assert.Zero(t, value)
}

func TestRepositoryRecordedAfterTheDriftReadBeganIsKept(t *testing.T) {
	r := metrics.New()
	r.InitRepos("acme/infra-network", "acme/legacy")
	mark := r.RepoMark()
	r.InitRepos("acme/dns")
	r.Dispatched("acme/dns", v1.ModeApply, false)
	r.StackFinished("acme/dns", v1.ModeApply, v1.StackFailed, time.Minute)

	r.SetDriftedStacks(map[string]int{"acme/infra-network": 0}, mark)

	samples := metricstest.Scrape(t, r)
	assert.InDelta(t, 1, samples[`stackorder_dispatches_total{mode="apply",repo="acme/dns",result="error"}`], 0)
	assert.InDelta(t, 1, samples[`stackorder_stack_finished_total{mode="apply",repo="acme/dns",status="failed"}`], 0)
	assert.InDelta(t, 1, samples[`stackorder_stack_duration_seconds_count{mode="apply",repo="acme/dns"}`], 0)
	for series := range samples {
		assert.NotContains(t, series, `repo="acme/legacy"`, "a repository missing from the read and not recorded since is retired")
	}

	r.SetDriftedStacks(map[string]int{"acme/infra-network": 0}, r.RepoMark())
	for series := range metricstest.Scrape(t, r) {
		assert.NotContains(t, series, `repo="acme/dns"`, "a later read that still leaves it out retires it")
	}
}

func TestDriftReadThatBeganBeforeOneAlreadySetIsDiscarded(t *testing.T) {
	r := metrics.New()
	r.InitRepos("acme/infra", "acme/dns")
	older := r.RepoMark()
	newer := r.RepoMark()
	r.SetDriftedStacks(map[string]int{"acme/infra-network": 2, "acme/dns": 0}, newer)

	r.SetDriftedStacks(map[string]int{"acme/infra": 3}, older)

	samples := metricstest.Scrape(t, r)
	assert.InDelta(t, 2, samples[`stackorder_drifted_stacks{repo="acme/infra-network"}`], 0, "the newer read stays set")
	_, ok := samples[`stackorder_drifted_stacks{repo="acme/dns"}`]
	assert.True(t, ok, "the older read does not unset a repository the newer one set")
	_, ok = samples[`stackorder_dispatches_total{mode="plan",repo="acme/dns",result="error"}`]
	assert.True(t, ok, "the older read does not retire a repository")
	for series := range samples {
		assert.NotContains(t, series, `repo="acme/infra"`, "the older read does not export a repository the newer one left out")
	}

	r.SetDriftedStacks(map[string]int{"acme/infra": 1}, r.RepoMark())
	assert.InDelta(t, 1, sample(t, r, `stackorder_drifted_stacks{repo="acme/infra"}`), 0, "a read that began later is set")
}

func TestDriftReadWithoutRepoLabelThatBeganBeforeOneAlreadySetIsDiscarded(t *testing.T) {
	r := metrics.New(metrics.WithoutRepoLabel())
	older := r.RepoMark()
	r.SetDriftedStacks(map[string]int{"acme/infra-network": 1}, r.RepoMark())
	r.SetDriftedStacks(map[string]int{"acme/infra-network": 4}, older)
	assert.InDelta(t, 1, sample(t, r, `stackorder_drifted_stacks{repo=""}`), 0)
}

func TestDriftedStacksWithoutRepoLabelSumsRepositories(t *testing.T) {
	r := metrics.New(metrics.WithoutRepoLabel())
	assert.Zero(t, sample(t, r, `stackorder_drifted_stacks{repo=""}`), "exported at 0 from start-up, as before the label")
	r.SetDriftedStacks(map[string]int{"acme/infra-network": 3, "acme/dns": 1}, r.RepoMark())
	assert.InDelta(t, 4, sample(t, r, `stackorder_drifted_stacks{repo=""}`), 0)
	r.SetDriftedStacks(map[string]int{"acme/dns": 1}, r.RepoMark())
	assert.InDelta(t, 1, sample(t, r, `stackorder_drifted_stacks{repo=""}`), 0)
}

func TestInitKindsAndArtifactStoreExportZero(t *testing.T) {
	r := metrics.New()
	r.EventProcessed("push", metrics.ResultOK)
	r.InitEventKind("push")
	r.InitJobKind("prune")
	r.InitArtifactStore()

	samples := metricstest.Scrape(t, r)
	want := map[string]float64{
		`stackorder_events_processed_total{kind="push",result="ok"}`:             1,
		`stackorder_events_processed_total{kind="push",result="error"}`:          0,
		`stackorder_events_processed_total{kind="push",result="dead"}`:           0,
		`stackorder_events_dead_total{kind="push"}`:                              0,
		`stackorder_jobs_processed_total{kind="prune",result="ok"}`:              0,
		`stackorder_jobs_processed_total{kind="prune",result="error"}`:           0,
		`stackorder_jobs_processed_total{kind="prune",result="dead"}`:            0,
		`stackorder_artifact_operations_total{operation="write",result="ok"}`:    0,
		`stackorder_artifact_operations_total{operation="write",result="error"}`: 0,
		`stackorder_artifact_operations_total{operation="read",result="ok"}`:     0,
		`stackorder_artifact_operations_total{operation="read",result="error"}`:  0,
	}
	for series, value := range want {
		got, ok := samples[series]
		if assert.True(t, ok, "no sample %s", series) {
			assert.InDelta(t, value, got, 0, series)
		}
	}
	_, ignored := samples[`stackorder_events_processed_total{kind="push",result="ignored"}`]
	assert.False(t, ignored, "a handled kind is never ignored, so it gets no ignored series")
	_, ignored = samples[`stackorder_jobs_processed_total{kind="prune",result="ignored"}`]
	assert.False(t, ignored)
}

func TestRecording(t *testing.T) {
	cases := []struct {
		name   string
		record func(r *metrics.Registry)
		series string
		want   float64
	}{
		{
			name: "run status",
			record: func(r *metrics.Registry) {
				r.RunStatusChanged("acme/infra", v1.RunApplied, v1.TriggerComment, v1.ModeApply)
				r.RunStatusChanged("acme/infra", v1.RunApplied, v1.TriggerComment, v1.ModeApply)
				r.RunStatusChanged("acme/infra", v1.RunFailed, v1.TriggerComment, v1.ModeApply)
			},
			series: `stackorder_runs_total{mode="apply",repo="acme/infra",status="applied",trigger="comment"}`,
			want:   2,
		},
		{
			name: "run created",
			record: func(r *metrics.Registry) {
				r.RunCreated("acme/infra", v1.TriggerComment, v1.ModeApply)
				r.RunCreated("acme/infra", v1.TriggerComment, v1.ModeApply)
			},
			series: `stackorder_runs_created_total{mode="apply",repo="acme/infra",trigger="comment"}`,
			want:   2,
		},
		{
			name:   "stack finished",
			record: func(r *metrics.Registry) { r.StackFinished("acme/infra", v1.ModePlan, v1.StackPlanned, time.Minute) },
			series: `stackorder_stack_finished_total{mode="plan",repo="acme/infra",status="planned"}`,
			want:   1,
		},
		{
			name: "stack duration observed only when known",
			record: func(r *metrics.Registry) {
				r.StackFinished("acme/infra", v1.ModeDrift, v1.StackPlanned, 90*time.Second)
				r.StackFinished("acme/infra", v1.ModeDrift, v1.StackUnknown, 0)
			},
			series: `stackorder_stack_duration_seconds_count{mode="drift",repo="acme/infra"}`,
			want:   1,
		},
		{
			name:   "dispatch failed",
			record: func(r *metrics.Registry) { r.Dispatched("acme/infra", v1.ModeDrift, false) },
			series: `stackorder_dispatches_total{mode="drift",repo="acme/infra",result="error"}`,
			want:   1,
		},
		{
			name:   "dispatch ok",
			record: func(r *metrics.Registry) { r.Dispatched("acme/infra", v1.ModeApply, true) },
			series: `stackorder_dispatches_total{mode="apply",repo="acme/infra",result="ok"}`,
			want:   1,
		},
		{
			name: "drifted stacks",
			record: func(r *metrics.Registry) {
				r.SetDriftedStacks(map[string]int{"acme/infra": 5}, r.RepoMark())
				r.SetDriftedStacks(map[string]int{"acme/infra": 4}, r.RepoMark())
			},
			series: `stackorder_drifted_stacks{repo="acme/infra"}`,
			want:   4,
		},
		{
			name: "drift checks skipped",
			record: func(r *metrics.Registry) {
				r.DriftCheckSkipped("locked")
				r.DriftCheckSkipped("applied")
				r.DriftCheckSkipped("locked")
			},
			series: `stackorder_drift_checks_skipped_total{reason="locked"}`,
			want:   2,
		},
		{
			name:   "locks held",
			record: func(r *metrics.Registry) { r.SetLocksHeld(9, r.LockMark()) },
			series: "stackorder_locks_held",
			want:   9,
		},
		{
			name:   "pending object deletions",
			record: func(r *metrics.Registry) { r.SetPendingObjectDeletions(7); r.SetPendingObjectDeletions(3) },
			series: "stackorder_pending_object_deletions",
			want:   3,
		},
		{
			name:   "pending renders",
			record: func(r *metrics.Registry) { r.SetPendingRenders(4); r.SetPendingRenders(2) },
			series: "stackorder_pending_renders",
			want:   2,
		},
		{
			name:   "removed stacks with resources",
			record: func(r *metrics.Registry) { r.SetRemovedWithResources(5); r.SetRemovedWithResources(1) },
			series: "stackorder_stacks_removed_with_resources",
			want:   1,
		},
		{
			name:   "repository freezes",
			record: func(r *metrics.Registry) { r.SetFreezesActive(3, 1); r.SetFreezesActive(2, 0) },
			series: `stackorder_freezes_active{scope="repository"}`,
			want:   2,
		},
		{
			name:   "server-wide freeze",
			record: func(r *metrics.Registry) { r.SetFreezesActive(0, 1) },
			series: `stackorder_freezes_active{scope="server"}`,
			want:   1,
		},
		{
			name: "break-glass apply",
			record: func(r *metrics.Registry) {
				r.BreakGlassApplied("acme/infra")
				r.BreakGlassApplied("acme/infra")
				r.BreakGlassApplied("acme/dns")
			},
			series: `stackorder_break_glass_applies_total{repo="acme/infra"}`,
			want:   2,
		},
		{
			name:   "command refused",
			record: func(r *metrics.Registry) { r.CommandReceived("unlock", false) },
			series: `stackorder_commands_total{accepted="false",verb="unlock"}`,
			want:   1,
		},
		{
			name:   "unknown command verb",
			record: func(r *metrics.Registry) { r.CommandReceived("deploy-everything-now", false) },
			series: `stackorder_commands_total{accepted="false",verb="other"}`,
			want:   1,
		},
		{
			name:   "artifact write failed",
			record: func(r *metrics.Registry) { r.ArtifactWrite(false); r.ArtifactWrite(true) },
			series: `stackorder_artifact_operations_total{operation="write",result="error"}`,
			want:   1,
		},
		{
			name:   "artifact read ok",
			record: func(r *metrics.Registry) { r.ArtifactRead(true); r.ArtifactRead(true) },
			series: `stackorder_artifact_operations_total{operation="read",result="ok"}`,
			want:   2,
		},
		{
			name:   "webhook received",
			record: func(r *metrics.Registry) { r.WebhookReceived("pull_request"); r.WebhookReceived("pull_request") },
			series: `stackorder_webhook_received_total{event="pull_request"}`,
			want:   2,
		},
		{
			name:   "webhook duplicate",
			record: func(r *metrics.Registry) { r.WebhookDuplicate() },
			series: "stackorder_webhook_duplicates_total",
			want:   1,
		},
		{
			name:   "webhook lag",
			record: func(r *metrics.Registry) { r.ObserveWebhookLag(time.Second); r.ObserveWebhookLag(-time.Second) },
			series: "stackorder_webhook_lag_seconds_count",
			want:   2,
		},
		{
			name:   "event processed",
			record: func(r *metrics.Registry) { r.EventProcessed("push", metrics.ResultError) },
			series: `stackorder_events_processed_total{kind="push",result="error"}`,
			want:   1,
		},
		{
			name: "event dead",
			record: func(r *metrics.Registry) {
				r.EventProcessed("check_run", metrics.ResultDead)
				r.EventProcessed("check_run", metrics.ResultError)
			},
			series: `stackorder_events_dead_total{kind="check_run"}`,
			want:   1,
		},
		{
			name:   "job processed",
			record: func(r *metrics.Registry) { r.JobProcessed("prune", metrics.ResultIgnored) },
			series: `stackorder_jobs_processed_total{kind="prune",result="ignored"}`,
			want:   1,
		},
		{
			name:   "queue depth",
			record: func(r *metrics.Registry) { r.SetQueueDepth(metrics.QueueJobs, 12) },
			series: `stackorder_queue_depth{queue="jobs"}`,
			want:   12,
		},
		{
			name:   "scheduler leader",
			record: func(r *metrics.Registry) { r.SetSchedulerLeader(true); r.SetSchedulerLeader(false) },
			series: "stackorder_scheduler_leader",
			want:   0,
		},
		{
			name: "github request",
			record: func(r *metrics.Registry) {
				r.ObserveRequest(http.MethodGet, "/repos/{owner}/{repo}/pulls/{pull_number}", 0, time.Second)
			},
			series: `stackorder_github_requests_total{route="GET /repos/{owner}/{repo}/pulls/{pull_number}",status="0"}`,
			want:   1,
		},
		{
			name: "github request duration",
			record: func(r *metrics.Registry) {
				r.ObserveRequest(http.MethodPatch, "/repos/{owner}/{repo}/check-runs/{check_run_id}", http.StatusOK, time.Second)
				r.ObserveRequest(http.MethodPatch, "/repos/{owner}/{repo}/check-runs/{check_run_id}", http.StatusBadGateway, time.Second)
			},
			series: `stackorder_github_request_duration_seconds_count{route="PATCH /repos/{owner}/{repo}/check-runs/{check_run_id}"}`,
			want:   2,
		},
		{
			name:   "rate limit",
			record: func(r *metrics.Registry) { r.ObserveRateLimit("app", 123, time.Now()) },
			series: `stackorder_github_rate_limit_remaining{installation="app"}`,
			want:   123,
		},
		{
			name:   "build info",
			record: func(*metrics.Registry) {},
			series: `stackorder_build_info{commit="none",version="dev"}`,
			want:   1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := metrics.New()
			tc.record(r)
			assert.InDelta(t, tc.want, sample(t, r, tc.series), 1e-9)
		})
	}
}

func backlogSeries(t *testing.T, r *metrics.Registry) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	for series, value := range metricstest.Scrape(t, r) {
		for _, name := range []string{"runs_open", "run_oldest_open_seconds", "stacks_in_flight", "stack_oldest_in_flight_seconds",
			"dispatches_open", "dispatch_oldest_open_seconds", "lock_oldest_held_seconds", "locks_held"} {
			if strings.HasPrefix(series, metrics.Namespace+"_"+name+"{") || series == metrics.Namespace+"_"+name {
				out[series] = value
			}
		}
	}
	return out
}

func TestSetBacklog(t *testing.T) {
	r := metrics.New()
	assert.Equal(t, map[string]float64{"stackorder_locks_held": 0, "stackorder_lock_oldest_held_seconds": 0}, backlogSeries(t, r),
		"no open run, stack or dispatch series before the first read")

	r.SetBacklog(metrics.Backlog{
		Runs: []metrics.Unfinished{
			{Mode: v1.ModeApply, Status: "applying", Count: 2, Oldest: 3 * time.Hour},
			{Mode: v1.ModeApply, Status: "planned", Count: 1, Oldest: time.Minute},
			{Mode: v1.ModePlan, Status: "pending", Count: 4, Oldest: 90 * time.Second},
		},
		Stacks: []metrics.Unfinished{
			{Mode: v1.ModeApply, Status: "applying", Count: 5, Oldest: 5 * time.Hour},
		},
		Dispatches: []metrics.Unfinished{
			{Mode: v1.ModeApply, Count: 1, Oldest: 40 * time.Minute},
		},
		Locks: metrics.Unfinished{Count: 3, Oldest: 72 * time.Hour},
	}, r.LockMark())
	want := map[string]float64{
		"stackorder_locks_held":               3,
		"stackorder_lock_oldest_held_seconds": 72 * 3600,
	}
	for _, mode := range []string{"plan", "apply", "drift"} {
		statuses := []string{"pending", "planning", "applying"}
		if mode == "apply" {
			statuses = append(statuses, "planned")
		}
		for _, status := range statuses {
			want[`stackorder_runs_open{mode="`+mode+`",status="`+status+`"}`] = 0
			want[`stackorder_run_oldest_open_seconds{mode="`+mode+`",status="`+status+`"}`] = 0
		}
		for _, status := range []string{"planning", "applying"} {
			want[`stackorder_stacks_in_flight{mode="`+mode+`",status="`+status+`"}`] = 0
			want[`stackorder_stack_oldest_in_flight_seconds{mode="`+mode+`",status="`+status+`"}`] = 0
		}
		want[`stackorder_dispatches_open{mode="`+mode+`"}`] = 0
		want[`stackorder_dispatch_oldest_open_seconds{mode="`+mode+`"}`] = 0
	}
	zero := maps.Clone(want)
	want[`stackorder_runs_open{mode="apply",status="applying"}`] = 2
	want[`stackorder_run_oldest_open_seconds{mode="apply",status="applying"}`] = 3 * 3600
	want[`stackorder_runs_open{mode="apply",status="planned"}`] = 1
	want[`stackorder_run_oldest_open_seconds{mode="apply",status="planned"}`] = 60
	want[`stackorder_runs_open{mode="plan",status="pending"}`] = 4
	want[`stackorder_run_oldest_open_seconds{mode="plan",status="pending"}`] = 90
	want[`stackorder_stacks_in_flight{mode="apply",status="applying"}`] = 5
	want[`stackorder_stack_oldest_in_flight_seconds{mode="apply",status="applying"}`] = 5 * 3600
	want[`stackorder_dispatches_open{mode="apply"}`] = 1
	want[`stackorder_dispatch_oldest_open_seconds{mode="apply"}`] = 40 * 60
	assert.Equal(t, want, backlogSeries(t, r), "every mode and status the read can list is set, at 0 when it lists none")

	r.SetBacklog(metrics.Backlog{}, r.LockMark())
	zero["stackorder_locks_held"], zero["stackorder_lock_oldest_held_seconds"] = 0, 0
	assert.Equal(t, zero, backlogSeries(t, r), "work that finished drops to 0 rather than going stale")
}

func TestLockCountThatBeganBeforeOneAlreadySetIsDiscarded(t *testing.T) {
	r := metrics.New()
	tick := r.LockMark()
	refresh := r.LockMark()
	r.SetLocksHeld(3, refresh)
	r.SetBacklog(metrics.Backlog{Locks: metrics.Unfinished{Count: 2, Oldest: time.Hour}}, tick)
	assert.InDelta(t, 3, metricstest.Value(t, r, "stackorder_locks_held"), 0,
		"a tick that counted before a lock was taken does not undo the count taken after it")
	assert.InDelta(t, 3600, metricstest.Value(t, r, "stackorder_lock_oldest_held_seconds"), 0)

	r.SetBacklog(metrics.Backlog{Locks: metrics.Unfinished{Count: 4}}, r.LockMark())
	assert.InDelta(t, 4, metricstest.Value(t, r, "stackorder_locks_held"), 0, "a later tick sets it")
	r.SetLocksHeld(1, refresh)
	assert.InDelta(t, 4, metricstest.Value(t, r, "stackorder_locks_held"), 0, "nor does an older refresh")
}

func TestNilRegistryDiscards(t *testing.T) {
	var r *metrics.Registry
	require.NotPanics(t, func() { touchAll(r) })
	h := http.NotFoundHandler()
	wrapped := r.HTTPMiddleware("GET /x")(h)
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestHTTPMiddleware(t *testing.T) {
	r := metrics.New()
	mux := http.NewServeMux()
	mux.Handle("POST /v1/runs", r.HTTPMiddleware("POST /v1/runs")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{}`)
	})))
	mux.Handle("/v1/me", r.HTTPMiddleware("/v1/me")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{}`)
	})))
	mux.Handle("GET /v1/runs/{id}", r.HTTPMiddleware("GET /v1/runs/{id}")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "missing", http.StatusNotFound)
	})))
	mux.Handle("GET /v1/empty", r.HTTPMiddleware("GET /v1/empty")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))

	for _, req := range []struct{ method, path string }{
		{http.MethodPost, "/v1/runs"},
		{http.MethodPost, "/v1/runs"},
		{http.MethodGet, "/v1/me"},
		{"BREW", "/v1/me"},
		{http.MethodGet, "/v1/runs/1"},
		{http.MethodGet, "/v1/runs/2"},
		{http.MethodGet, "/v1/empty"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(req.method, req.path, nil))
	}

	counts := []struct {
		series string
		want   float64
	}{
		{`stackorder_http_requests_total{method="POST",route="POST /v1/runs",status="201"}`, 2},
		{`stackorder_http_requests_total{method="GET",route="/v1/me",status="200"}`, 1},
		{`stackorder_http_requests_total{method="OTHER",route="/v1/me",status="200"}`, 1},
		{`stackorder_http_requests_total{method="GET",route="GET /v1/runs/{id}",status="404"}`, 2},
		{`stackorder_http_requests_total{method="GET",route="GET /v1/empty",status="200"}`, 1},
	}
	for _, c := range counts {
		assert.InDelta(t, c.want, sample(t, r, c.series), 1e-9, c.series)
	}
	assert.InDelta(t, 2, sample(t, r, `stackorder_http_request_duration_seconds_count{method="GET",route="GET /v1/runs/{id}"}`), 1e-9)
	n, err := testutil.GatherAndCount(r.Registry(), "stackorder_http_requests_total")
	require.NoError(t, err)
	assert.Equal(t, 5, n, "one series per route, method and status, never per path")
}

func TestHTTPMiddlewareKeepsResponseController(t *testing.T) {
	r := metrics.New()
	var flushErr error
	h := r.HTTPMiddleware("GET /stream")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "x")
		flushErr = http.NewResponseController(w).Flush()
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stream", nil))
	require.NoError(t, flushErr)
	assert.True(t, rec.Flushed)
}

func TestHandlerServesTextExposition(t *testing.T) {
	r := metrics.New()
	r.WebhookReceived("push")
	srv := httptest.NewServer(r.Handler())
	t.Cleanup(srv.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, resp.Header.Get("Content-Type"), "text/plain")
	text := string(body)
	assert.Contains(t, text, `stackorder_build_info{commit="none",version="dev"} 1`)
	assert.Contains(t, text, `stackorder_webhook_received_total{event="push"} 1`)
	assert.Contains(t, text, "# TYPE stackorder_webhook_lag_seconds histogram")
	assert.Contains(t, text, "go_goroutines")
}

func sample(t *testing.T, r *metrics.Registry, series string) float64 {
	t.Helper()
	value, ok := metricstest.Scrape(t, r)[series]
	require.True(t, ok, "no sample %s", series)
	return value
}
