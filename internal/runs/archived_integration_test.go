//go:build integration

package runs_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/runs"
	"github.com/stackorder/stackorder/internal/store"
)

func repositoryEvent(action string, archived bool) *gh.RepositoryEvent {
	return &gh.RepositoryEvent{EventCommon: gh.EventCommon{
		Action:       action,
		Installation: &gh.Installation{ID: instID},
		Repository:   &gh.Repository{ID: repoID, FullName: repoName, DefaultBranch: "main", Private: true, Archived: archived},
	}}
}

func (e *env) archiveOnGitHub(archived bool) {
	e.t.Helper()
	e.gh.SetRepo(repoName, gh.Repository{ID: repoID, DefaultBranch: "main", Private: true, Archived: archived})
}

func (e *env) storedRepo() store.Repo {
	e.t.Helper()
	r, err := e.st.GetRepo(e.ctx, repoID)
	require.NoError(e.t, err)
	return r
}

func TestArchivedRepositoryGetsNoDriftChecks(t *testing.T) {
	cfg := baseConfig()
	cfg.Drift = v1.DriftConfig{Schedule: "0 6 * * *"}
	e := newEnv(t, cfg)
	g := testGraph(mainSHA)
	gid, _, err := e.st.SaveGraph(e.ctx, repoID, &g)
	require.NoError(t, err)
	_, err = e.st.SetDefaultGraph(e.ctx, repoID, gid)
	require.NoError(t, err)
	st := e.stack(vpc)
	e.reportDrift(e.startDriftCheck(st), vpc, true)
	_, drifted, _ := e.m.snapshot()
	require.Equal(t, 1, drifted)
	dispatched := len(e.gh.Dispatches())

	e.archiveOnGitHub(true)
	require.NoError(t, e.svc.HandleRepository(e.ctx, repositoryEvent("archived", true)))
	assert.True(t, e.storedRepo().Archived)
	_, drifted, _ = e.m.snapshot()
	assert.Zero(t, drifted, "an archived repository's stacks leave the drifted gauge")

	q := &jobQueue{keys: map[string]bool{}}
	require.NoError(t, e.svc.ScheduleDrift(e.ctx, repoID, q.enqueue))
	assert.Empty(t, q.take(), "no drift check is scheduled for an archived repository")
	payload, err := json.Marshal(runs.DriftJob{RepoID: repoID, StackID: st.ID.String()})
	require.NoError(t, err)
	require.NoError(t, e.svc.HandleJob(e.ctx, runs.JobDrift, payload))
	assert.Len(t, e.gh.Dispatches(), dispatched, "a drift job queued before the archival dispatches nothing")
	latest, err := e.st.LatestDrift(e.ctx, st.ID)
	require.NoError(t, err)
	assert.True(t, latest.Drifted, "the drift history is kept")

	e.archiveOnGitHub(false)
	require.NoError(t, e.svc.HandleRepository(e.ctx, repositoryEvent("unarchived", false)))
	assert.False(t, e.storedRepo().Archived)
	_, drifted, _ = e.m.snapshot()
	assert.Equal(t, 1, drifted)
	require.NoError(t, e.svc.ScheduleDrift(e.ctx, repoID, q.enqueue))
	assert.Len(t, q.take(), 5, "checks resume once the repository is unarchived")
}

func TestRepositoryEventRecordsTheArchivalGitHubReports(t *testing.T) {
	e := newEnv(t, baseConfig())

	e.archiveOnGitHub(true)
	require.NoError(t, e.svc.HandleRepository(e.ctx, repositoryEvent("archived", true)))
	require.NoError(t, e.svc.HandleRepository(e.ctx, repositoryEvent("unarchived", false)))
	assert.True(t, e.storedRepo().Archived, "a late unarchived delivery does not undo a later archival")

	e.archiveOnGitHub(false)
	require.NoError(t, e.svc.HandleRepository(e.ctx, repositoryEvent("archived", true)))
	assert.False(t, e.storedRepo().Archived, "a late archived delivery does not undo a later unarchival")

	e.archiveOnGitHub(true)
	require.NoError(t, e.svc.HandleRepository(e.ctx, repositoryEvent("renamed", true)))
	assert.False(t, e.storedRepo().Archived, "other actions leave the flag to archived and unarchived")

	unknown := repositoryEvent("archived", true)
	unknown.Repository = &gh.Repository{ID: 999, FullName: "acme/unknown"}
	require.NoError(t, e.svc.HandleRepository(e.ctx, unknown), "a repository the server does not know is ignored")

	require.NoError(t, e.svc.HandleRepository(e.ctx, repositoryEvent("deleted", false)))
	_, err := e.st.GetRepo(e.ctx, repoID)
	require.ErrorIs(t, err, store.ErrNotFound, "a deleted repository is forgotten as a removed one is")
}

func TestConcurrentArchivalDeliveriesLeaveTheCurrentState(t *testing.T) {
	e := newEnv(t, baseConfig())
	pool := e.st.Pool()
	lockWaiters := func() int {
		var n int
		require.NoError(t, pool.QueryRow(e.ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n))
		return n
	}
	hold, err := pool.Begin(e.ctx)
	require.NoError(t, err)
	defer func() { _ = hold.Rollback(e.ctx) }()
	_, err = hold.Exec(e.ctx, `SELECT 1 FROM repos WHERE id = $1 FOR UPDATE`, repoID)
	require.NoError(t, err)

	e.archiveOnGitHub(true)
	archivedDone := make(chan error, 1)
	go func() { archivedDone <- e.svc.HandleRepository(e.ctx, repositoryEvent("archived", true)) }()
	require.Eventually(t, func() bool { return lockWaiters() == 1 }, 10*time.Second, 10*time.Millisecond,
		"the archived delivery has read GitHub and waits to record it")

	e.archiveOnGitHub(false)
	unarchivedDone := make(chan error, 1)
	go func() { unarchivedDone <- e.svc.HandleRepository(e.ctx, repositoryEvent("unarchived", false)) }()
	require.Eventually(t, func() bool { return len(unarchivedDone) == 1 || lockWaiters() == 2 }, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, hold.Commit(e.ctx))

	require.NoError(t, <-archivedDone)
	require.NoError(t, <-unarchivedDone)
	assert.False(t, e.storedRepo().Archived, "the unarchival GitHub reports last is what is recorded")
}

func TestRecordedRepositoryKeepsTheArchivalGitHubReports(t *testing.T) {
	e := newEnv(t, baseConfig())
	stale := &gh.InstallationRepositoriesEvent{
		EventCommon:       gh.EventCommon{Action: "added", Installation: &gh.Installation{ID: instID, Account: gh.User{Login: "acme"}}},
		RepositoriesAdded: []gh.Repository{{ID: repoID, FullName: repoName, DefaultBranch: "main", Private: true, Archived: true}},
	}
	require.NoError(t, e.svc.HandleInstallationRepositories(e.ctx, stale))
	assert.False(t, e.storedRepo().Archived, "a listing taken before an unarchival does not undo it")

	e.archiveOnGitHub(true)
	require.NoError(t, e.svc.HandleInstallationRepositories(e.ctx, stale))
	assert.True(t, e.storedRepo().Archived, "a listing that differs records what GitHub reports now")
	stale.RepositoriesAdded[0].Archived = false
	require.NoError(t, e.svc.HandleInstallationRepositories(e.ctx, stale))
	assert.True(t, e.storedRepo().Archived, "a listing taken before an archival does not undo it")

	e.gh.SetRepo("acme/legacy", gh.Repository{ID: 701, DefaultBranch: "main", Archived: true})
	added := &gh.InstallationRepositoriesEvent{
		EventCommon:       stale.EventCommon,
		RepositoriesAdded: []gh.Repository{{ID: 701, FullName: "acme/legacy", DefaultBranch: "main"}},
	}
	require.NoError(t, e.svc.HandleInstallationRepositories(e.ctx, added))
	legacy, err := e.st.GetRepo(e.ctx, 701)
	require.NoError(t, err)
	assert.True(t, legacy.Archived, "a new repository records what GitHub reports after it is stored, not the listing")
}

func TestArchivedRepositoryGetsNoCrossRepoPlan(t *testing.T) {
	e := newEnv(t, baseConfig())
	const downstream = "acme/apps"
	archived := true
	e.gh.SetRepo(downstream, gh.Repository{ID: 300, DefaultBranch: "main", Archived: true})
	e.gh.AddInstallation(instID, "acme", downstream)
	e.gh.SetRef(downstream, "heads/main", baseSHA)
	down, err := e.st.UpsertRepo(e.ctx, store.RepoParams{ID: 300, InstallationID: instID, FullName: downstream, DefaultBranch: "main", Archived: &archived})
	require.NoError(t, err)
	_, _, err = e.st.SaveGraph(e.ctx, down.ID, &v1.Graph{Repo: downstream, SHA: baseSHA, Stacks: []v1.Stack{{Key: "stacks/api", Path: "stacks/api"}}})
	require.NoError(t, err)

	require.NoError(t, e.svc.RunCrossRepoPlan(e.ctx, runs.CrossRepoPlanJob{Repo: downstream, StackKeys: []string{"stacks/api"}, UpstreamRunID: "00000000-0000-0000-0000-000000000001"}))
	assert.Empty(t, e.gh.Dispatches(), "nothing is dispatched to an archived repository")
	downRuns, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: down.ID})
	require.NoError(t, err)
	assert.Empty(t, downRuns, "no run is created for an archived repository")
}

func TestInstallationRepositoriesRecordArchival(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.gh.SetRepo("beta/legacy", gh.Repository{ID: 701, DefaultBranch: "main", Archived: true})
	e.gh.SetRepo("beta/infra", gh.Repository{ID: 700, DefaultBranch: "main"})
	e.gh.AddInstallation(2, "beta", "beta/legacy", "beta/infra")
	added := &gh.InstallationRepositoriesEvent{
		EventCommon:       gh.EventCommon{Action: "added", Installation: &gh.Installation{ID: 2, Account: gh.User{Login: "beta"}}},
		RepositoriesAdded: []gh.Repository{{ID: 701, FullName: "beta/legacy"}, {ID: 700, FullName: "beta/infra"}},
	}
	require.NoError(t, e.svc.HandleInstallationRepositories(e.ctx, added))
	legacy, err := e.st.GetRepo(e.ctx, 701)
	require.NoError(t, err)
	assert.True(t, legacy.Archived, "the flag is read from GitHub when the payload omits it")
	infra, err := e.st.GetRepo(e.ctx, 700)
	require.NoError(t, err)
	assert.False(t, infra.Archived)

	e.gh.SetRepo("beta/legacy", gh.Repository{ID: 701, DefaultBranch: "main"})
	e.gh.SetRepo("beta/infra", gh.Repository{ID: 700, DefaultBranch: "main", Archived: true})
	require.NoError(t, e.svc.SyncInstallations(e.ctx))
	legacy, err = e.st.GetRepo(e.ctx, 701)
	require.NoError(t, err)
	assert.False(t, legacy.Archived, "the daily sync records an unarchival")
	infra, err = e.st.GetRepo(e.ctx, 700)
	require.NoError(t, err)
	assert.True(t, infra.Archived, "the daily sync records an archival the webhook missed")
}

func TestArchivedRepositoryStartsNoRunFromADelayedWebhook(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	inFlight := e.gh.Dispatches()
	require.Len(t, inFlight, 2)
	require.NoError(t, e.st.SetRepoArchived(e.ctx, repoID, true))

	rerequest := e.gh.CheckRunEvent("rerequested", repoName, gh.CheckRun{
		Name: report.StackCheckName(report.CheckPlan, vpc), HeadSHA: headSHA,
		PullRequests: []gh.PullRequestRef{{Number: 7}},
	}, "")
	rerequest.Sender = gh.User{Login: applier}
	require.NoError(t, e.svc.HandleCheckRun(e.ctx, rerequest))
	e.comment(7, applier, "stackorder plan")
	assert.Len(t, e.gh.Dispatches(), 2, "a re-run or comment delivered after the archival dispatches nothing")
	assert.Equal(t, "stackorder plan", e.lastComment(7), "nothing is posted to an archived repository")
	planRuns, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	assert.Len(t, planRuns, 1, "no plan run is created")

	var prod int64
	for _, d := range inFlight {
		if entries(t, d)[0].Environment == "production" {
			prod = d.RunID
		}
	}
	_, err = e.svc.GetRunForPrincipal(e.ctx, e.dispatchJob(prod, "production"), apply.ID)
	require.NoError(t, err)
	e.gh.CompleteWorkflowRun(repoName, prod, gh.ConclusionFailure)
	require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("completed", repoName, gh.WorkflowRun{ID: prod})))
	assert.Equal(t, v1.StackUnknown, stackStatuses(e.run(apply.ID))[vpc], "a run dispatched before the archival still completes")
}

func TestArchivedRepositoryStartsNoApplyOnADelayedMerge(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.Mode = v1.ApplyOnMerge
	e := newEnv(t, cfg, withQueue())
	e.planned(7, headSHA)
	e.gh.SetRef(repoName, "heads/main", mergeSHA)
	require.NoError(t, e.st.SetRepoArchived(e.ctx, repoID, true))
	merged := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{
		Number: 7, State: gh.IssueClosed, Merged: true, MergeCommitSHA: mergeSHA, HeadSHA: headSHA, BaseSHA: baseSHA, User: gh.User{Login: author},
	})
	merged.Sender = gh.User{Login: applier}
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, merged))

	assert.Empty(t, e.gh.Dispatches())
	applyRuns, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModeApply})
	require.NoError(t, err)
	assert.Empty(t, applyRuns, "a merge delivered after the archival starts no apply")
	g, _, err := e.st.GetDefaultGraph(e.ctx, repoID)
	require.NoError(t, err)
	assert.Equal(t, headSHA, g.SHA, "the merged graph is still recorded")
}

func TestUnsentDispatchIsNotResentAfterTheArchival(t *testing.T) {
	cfg := baseConfig()
	cfg.Drift = v1.DriftConfig{Schedule: "0 6 * * *"}
	e := newEnv(t, cfg)
	g := testGraph(mainSHA)
	gid, _, err := e.st.SaveGraph(e.ctx, repoID, &g)
	require.NoError(t, err)
	_, err = e.st.SetDefaultGraph(e.ctx, repoID, gid)
	require.NoError(t, err)
	st := e.stack(vpc)
	e.gh.FailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusServiceUnavailable, 1)
	require.Error(t, e.svc.RunDriftStack(e.ctx, repoID, st.ID.String()))
	driftRuns, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, Mode: v1.ModeDrift})
	require.NoError(t, err)
	require.Len(t, driftRuns, 1)
	drift := driftRuns[0]

	e.archiveOnGitHub(true)
	require.NoError(t, e.svc.HandleRepository(e.ctx, repositoryEvent("archived", true)))
	e.clock.Advance(runs.DefaultUnboundDispatchTimeout + time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))

	assert.Empty(t, e.gh.Dispatches(), "a dispatch left unsent before the archival is not resent")
	r := e.run(drift.ID.String())
	assert.True(t, r.Status.Terminal(), "the run is closed")
	assert.Equal(t, v1.StackUnknown, stackStatuses(r)[vpc])
	warnings := strings.Join(r.Warnings, "\n")
	assert.Contains(t, warnings, "was archived")
	assert.NotContains(t, warnings, "workflow dispatch failed", "the warning names the archival, not a missing workflow")
	ds, err := e.st.ListDispatches(e.ctx, drift.ID)
	require.NoError(t, err)
	require.Len(t, ds, 1)
	assert.NotNil(t, ds[0].CompletedAt, "the dropped dispatch is not retried again")
	_, err = e.st.LatestDrift(e.ctx, st.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestDispatchAcceptedBeforeTheArchivalKeepsItsWorkflowRun(t *testing.T) {
	cfg := baseConfig()
	cfg.Drift = v1.DriftConfig{Schedule: "0 6 * * *"}
	e := newEnv(t, cfg)
	g := testGraph(mainSHA)
	gid, _, err := e.st.SaveGraph(e.ctx, repoID, &g)
	require.NoError(t, err)
	_, err = e.st.SetDefaultGraph(e.ctx, repoID, gid)
	require.NoError(t, err)
	st := e.stack(vpc)
	e.gh.ApplyThenFailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusBadGateway, 1)
	require.Error(t, e.svc.RunDriftStack(e.ctx, repoID, st.ID.String()))
	sent := e.gh.Dispatches()
	require.Len(t, sent, 1, "GitHub accepted the dispatch before the 502")
	driftRuns, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, Mode: v1.ModeDrift})
	require.NoError(t, err)
	require.Len(t, driftRuns, 1)
	drift := driftRuns[0]

	e.archiveOnGitHub(true)
	require.NoError(t, e.svc.HandleRepository(e.ctx, repositoryEvent("archived", true)))
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))

	assert.Len(t, e.gh.Dispatches(), 1, "nothing is resent")
	ds, err := e.st.ListDispatches(e.ctx, drift.ID)
	require.NoError(t, err)
	require.Len(t, ds, 1)
	require.NotNil(t, ds[0].WorkflowRunID, "the dispatch is bound to the workflow run GitHub started")
	assert.Equal(t, sent[0].RunID, *ds[0].WorkflowRunID)
	assert.Nil(t, ds[0].CompletedAt)
	r := e.run(drift.ID.String())
	assert.False(t, r.Status.Terminal(), "the run waits for its workflow run")
	assert.NotEqual(t, v1.StackUnknown, stackStatuses(r)[vpc])
	assert.NotContains(t, strings.Join(r.Warnings, "\n"), "was archived")
}

func TestArchivedDispatchIsKeptWhileItsWorkflowRunCannotBeMatched(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.ApplyThenFailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusBadGateway, 2)
	_ = e.svc.HandleIssueComment(e.ctx, e.gh.IssueCommentEvent(repoName, 7, "stackorder apply", applier))
	sent := e.gh.Dispatches()
	require.Len(t, sent, 2, "GitHub accepted both dispatches of the wave before the 502s")
	for _, d := range sent {
		e.gh.SetJobs(repoName, d.RunID, matrixJobs(d))
	}
	apply := e.applyRun(7)

	e.archiveOnGitHub(true)
	require.NoError(t, e.svc.HandleRepository(e.ctx, repositoryEvent("archived", true)))
	e.clock.Advance(runs.DefaultUnboundDispatchTimeout + time.Minute)
	e.gh.FailNext("GET /repos/{owner}/{repo}/actions/runs/{run_id}/jobs", http.StatusForbidden, 2)
	require.Error(t, e.svc.Reconcile(e.ctx))
	ds, err := e.st.ListDispatches(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	require.Len(t, ds, 2)
	for _, d := range ds {
		assert.Nil(t, d.CompletedAt, "a dispatch whose workflow run could not be matched is not dropped")
	}

	require.NoError(t, e.svc.Reconcile(e.ctx))
	ds, err = e.st.ListDispatches(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	for _, d := range ds {
		assert.NotNil(t, d.WorkflowRunID, "the next reconciliation binds it")
		assert.Nil(t, d.CompletedAt)
	}
	assert.NotContains(t, strings.Join(e.run(apply.ID).Warnings, "\n"), "was archived")
}

func TestArchivedDispatchIsDroppedWhenTheWorkflowIsMissing(t *testing.T) {
	cfg := baseConfig()
	cfg.Drift = v1.DriftConfig{Schedule: "0 6 * * *"}
	e := newEnv(t, cfg)
	g := testGraph(mainSHA)
	gid, _, err := e.st.SaveGraph(e.ctx, repoID, &g)
	require.NoError(t, err)
	_, err = e.st.SetDefaultGraph(e.ctx, repoID, gid)
	require.NoError(t, err)
	st := e.stack(vpc)
	e.gh.FailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusServiceUnavailable, 1)
	require.Error(t, e.svc.RunDriftStack(e.ctx, repoID, st.ID.String()))
	driftRuns, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, Mode: v1.ModeDrift})
	require.NoError(t, err)
	require.Len(t, driftRuns, 1)

	e.archiveOnGitHub(true)
	require.NoError(t, e.svc.HandleRepository(e.ctx, repositoryEvent("archived", true)))
	e.clock.Advance(runs.DefaultUnboundDispatchTimeout + time.Minute)
	e.gh.FailNext("GET /repos/{owner}/{repo}/actions/workflows/{workflow_id}/runs", http.StatusNotFound, 1)
	require.NoError(t, e.svc.Reconcile(e.ctx))

	r := e.run(driftRuns[0].ID.String())
	assert.True(t, r.Status.Terminal(), "a workflow GitHub does not have started no run to wait for")
	assert.Equal(t, v1.StackUnknown, stackStatuses(r)[vpc])
}

func TestArchivedRepositoryStillTakesAnUnlockComment(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	require.NotEmpty(t, e.locks())
	require.NoError(t, e.st.SetRepoArchived(e.ctx, repoID, true))

	e.comment(7, applier, "stackorder unlock")
	assert.Empty(t, e.locks(), "an unlock starts no run, so it is not ignored")
}
