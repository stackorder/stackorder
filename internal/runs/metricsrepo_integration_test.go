//go:build integration

package runs_test

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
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
}
