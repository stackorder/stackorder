//go:build integration

package runs_test

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/store"
)

func TestMetricsNameTheStoredRepository(t *testing.T) {
	cfg := baseConfig()
	cfg.Drift = v1.DriftConfig{Schedule: "0 6 * * *"}
	e := newEnv(t, cfg)
	e.planReported(7, testGraph(headSHA), "stacks/prod/vpc/main.tf")
	applied := e.applyReported(7, nil)
	require.Equal(t, v1.RunApplied, applied.Status)
	e.mergeReleasingLocks(7)
	st := e.stack(vpc)
	e.reportDrift(e.startDriftCheck(st), vpc, true)

	recorded := e.m.recordedRepos()
	assert.Equal(t, []string{repoName}, slices.Collect(maps.Keys(recorded)), "every run, stack and dispatch observation names the run's repository")
	assert.Equal(t, map[string]int{repoName: 1}, e.m.driftedByRepo())

	removed := &gh.InstallationRepositoriesEvent{
		EventCommon:         gh.EventCommon{Action: "removed", Installation: &gh.Installation{ID: instID, Account: gh.User{Login: "acme"}}},
		RepositoriesRemoved: []gh.Repository{{ID: repoID, FullName: repoName}},
	}
	require.NoError(t, e.svc.HandleInstallationRepositories(e.ctx, removed))
	assert.Empty(t, e.m.driftedByRepo(), "a repository removed from the installation leaves the drifted gauge")
}

func TestDeletedInstallationLeavesTheDriftedGauge(t *testing.T) {
	cfg := baseConfig()
	cfg.Drift = v1.DriftConfig{Schedule: "0 6 * * *"}
	e := newEnv(t, cfg)
	g := testGraph(mainSHA)
	gid, _, err := e.st.SaveGraph(e.ctx, repoID, &g)
	require.NoError(t, err)
	_, err = e.st.SetDefaultGraph(e.ctx, repoID, gid)
	require.NoError(t, err)
	e.reportDrift(e.startDriftCheck(e.stack(vpc)), vpc, true)
	require.Equal(t, map[string]int{repoName: 1}, e.m.driftedByRepo())

	deleted := &gh.InstallationEvent{EventCommon: gh.EventCommon{Action: "deleted", Installation: &gh.Installation{ID: instID, Account: gh.User{Login: "acme"}}}}
	require.NoError(t, e.svc.HandleInstallation(e.ctx, deleted))
	assert.Empty(t, e.m.driftedByRepo(), "an uninstalled repository leaves the drifted gauge")
}

func TestRemovingRepositoriesReadsTheDriftedGaugeOnce(t *testing.T) {
	e := newEnv(t, baseConfig())
	const otherID, otherName = int64(300), "acme/dns"
	_, err := e.st.UpsertRepo(e.ctx, store.RepoParams{ID: otherID, InstallationID: instID, FullName: otherName, DefaultBranch: "main"})
	require.NoError(t, err)
	reads := e.m.driftGaugeReads()

	removed := &gh.InstallationRepositoriesEvent{
		EventCommon: gh.EventCommon{Action: "removed", Installation: &gh.Installation{ID: instID, Account: gh.User{Login: "acme"}}},
		RepositoriesRemoved: []gh.Repository{
			{ID: repoID, FullName: repoName},
			{ID: 999, FullName: "acme/unknown"},
			{ID: otherID, FullName: otherName},
		},
	}
	require.NoError(t, e.svc.HandleInstallationRepositories(e.ctx, removed))
	assert.Equal(t, reads+1, e.m.driftGaugeReads(), "a removal of several repositories reads the drifted gauge once")
	assert.Empty(t, e.m.driftedByRepo())

	again := e.m.driftGaugeReads()
	require.NoError(t, e.svc.HandleInstallationRepositories(e.ctx, removed))
	assert.Equal(t, again, e.m.driftGaugeReads(), "a removal that deletes nothing does not read the gauge")
}

func TestRenamedRepositoryMovesItsDriftedGauge(t *testing.T) {
	cfg := baseConfig()
	cfg.Drift = v1.DriftConfig{Schedule: "0 6 * * *"}
	e := newEnv(t, cfg)
	e.saveDefaultGraph()
	e.reportDrift(e.startDriftCheck(e.stack(vpc)), vpc, true)
	require.Equal(t, map[string]int{repoName: 1}, e.m.driftedByRepo())

	e.renameOnGitHub(instID, "acme", renamedName)
	renamed := repositoryEvent("renamed", false)
	renamed.Repository.FullName = renamedName
	require.NoError(t, e.svc.HandleRepository(e.ctx, renamed))
	assert.Equal(t, map[string]int{renamedName: 1}, e.m.driftedByRepo(), "the drifted gauge follows the new name at once")
}
