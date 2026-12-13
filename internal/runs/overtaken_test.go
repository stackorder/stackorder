package runs

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stackorder/stackorder/internal/store"
)

func overtakenBy(pr int, keys ...string) map[string]store.StackApply {
	a := store.StackApply{RunID: uuid.New(), PRNumber: pr, FinishedAt: time.Date(2026, 12, 10, 14, 2, 0, 0, time.UTC)}
	out := map[string]store.StackApply{}
	for _, k := range keys {
		out[k] = a
	}
	return out
}

func TestOvertakenFailuresNameTheReplanCommand(t *testing.T) {
	keys := []string{"stacks/prod/vpc", "stacks/prod/eks"}
	failures := overtakenFailures(keys, overtakenBy(41, keys...), false)
	require.Len(t, failures, 1)
	assert.Equal(t, keys, failures[0].Stacks)
	assert.Contains(t, failures[0].Reason, "applied by #41 (run ")
	assert.Contains(t, failures[0].Reason, "at 2026-12-10 14:02 UTC, after this plan started")
	assert.Contains(t, failures[0].Reason, "comment `stackorder plan stacks/prod/vpc stacks/prod/eks` to plan again")
}

func TestOvertakenFailuresNeverPutAKeyTheParserSplitsInACommand(t *testing.T) {
	odd := "stacks/a b,c"
	failures := overtakenFailures([]string{odd}, overtakenBy(41, odd), false)
	require.Len(t, failures, 1)
	assert.NotContains(t, failures[0].Reason, odd)
	assert.Contains(t, failures[0].Reason, "comment `stackorder plan` to plan every stack again")
}

func TestOvertakenFailuresOfAMergedPullRequestNameAManualRun(t *testing.T) {
	failures := overtakenFailures([]string{"stacks/prod/vpc"}, overtakenBy(0, "stacks/prod/vpc"), true)
	require.Len(t, failures, 1)
	assert.Contains(t, failures[0].Reason, "applied by a manual run (run ")
	assert.Contains(t, failures[0].Reason, "`stackorder apply --local --stack <stack>`")
	assert.NotContains(t, failures[0].Reason, "comment `stackorder plan", "a merged pull request cannot be planned again")
	assert.NotContains(t, failures[0].Reason, "stacks/prod/vpc", "no stack key is pasted into a shell command")
}

func TestOvertakenFailuresKeepEachStackApplyTime(t *testing.T) {
	run := uuid.New()
	at := time.Date(2026, 12, 10, 14, 1, 0, 0, time.UTC)
	overtaken := map[string]store.StackApply{
		"stacks/prod/vpc": {RunID: run, PRNumber: 41, FinishedAt: at},
		"stacks/prod/eks": {RunID: run, PRNumber: 41, FinishedAt: at.Add(4 * time.Minute)},
		"stacks/prod/dns": {RunID: run, PRNumber: 41, FinishedAt: at.Add(20 * time.Second)},
	}
	failures := overtakenFailures([]string{"stacks/prod/vpc", "stacks/prod/eks", "stacks/prod/dns"}, overtaken, false)
	require.Len(t, failures, 2)
	assert.Equal(t, []string{"stacks/prod/vpc", "stacks/prod/dns"}, failures[0].Stacks)
	assert.Contains(t, failures[0].Reason, "at 2026-12-10 14:01 UTC")
	assert.Equal(t, []string{"stacks/prod/eks"}, failures[1].Stacks)
	assert.Contains(t, failures[1].Reason, "at 2026-12-10 14:05 UTC")
}
