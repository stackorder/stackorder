package runs

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/report"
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

func manyStacks(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("stacks/production/eu-west-1/service-%02d", i)
	}
	return out
}

func refusalBullets(t *testing.T, failures []report.GateFailure) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(report.RefusalComment("stackorder apply", failures, report.Options{}), "\n") {
		if strings.HasPrefix(line, "- ") {
			out = append(out, line)
		}
	}
	return out
}

func TestOvertakenFailuresNameTheReplanCommand(t *testing.T) {
	keys := []string{"stacks/prod/vpc", "stacks/prod/eks"}
	failures := overtakenFailures(keys, overtakenBy(41, keys...), false, nil)
	require.Len(t, failures, 1)
	assert.Equal(t, keys, failures[0].Stacks)
	assert.Contains(t, failures[0].Reason, "applied by #41 (run ")
	assert.Contains(t, failures[0].Reason, "comment `stackorder plan stacks/prod/vpc stacks/prod/eks` to plan again")
}

func TestOvertakenFailuresStayWholeForManyStacks(t *testing.T) {
	keys := manyStacks(60)
	failures := overtakenFailures(keys, overtakenBy(41, keys...), false, nil)
	require.Len(t, failures, 1)
	assert.Contains(t, failures[0].Reason, "comment `stackorder plan` to plan every stack again",
		"a command too long for the refusal falls back to planning every stack")
	for _, b := range refusalBullets(t, failures) {
		assert.NotContains(t, b, "…", "the reason is not cut short")
	}
}

func TestOvertakenFailuresNeverPutAnUnplainKeyInACommand(t *testing.T) {
	odd := "stacks/a b;touch x`"
	failures := overtakenFailures([]string{odd}, overtakenBy(41, odd), false, nil)
	require.Len(t, failures, 1)
	assert.NotContains(t, failures[0].Reason, odd)
	assert.Contains(t, failures[0].Reason, "comment `stackorder plan` to plan every stack again")

	failures = overtakenFailures([]string{odd}, overtakenBy(41, odd), true, []string{"stacks/prod/vpc", odd})
	require.Len(t, failures, 2)
	for _, f := range failures {
		assert.NotContains(t, f.Reason, odd, "stack keys are listed apart from the commands, where the report escapes them")
	}
}

func TestOvertakenFailuresOfAMergeListEveryUnappliedStack(t *testing.T) {
	keys := []string{"stacks/prod/vpc", "stacks/staging/vpc", "stacks/prod/eks"}
	unapplied := []string{"stacks/prod/vpc", "stacks/staging/vpc", "stacks/prod/eks"}
	failures := overtakenFailures(keys, overtakenBy(41, "stacks/staging/vpc"), true, unapplied)
	require.Len(t, failures, 2)
	recovery, stale := failures[0], failures[1]
	assert.Equal(t, unapplied, recovery.Stacks, "the stacks a merge left unapplied, not only the stale one")
	assert.Contains(t, recovery.Reason, "the merge applied none of these stacks")
	assert.Contains(t, recovery.Reason, "in the order listed below")
	assert.Contains(t, recovery.Reason, "`stackorder apply --local --stack <stack>`")
	assert.True(t, recovery.Ordered, "the refusal lists the stacks in full and in order")
	assert.Equal(t, []string{"stacks/staging/vpc"}, stale.Stacks)
	assert.NotContains(t, stale.Reason, "comment `stackorder plan", "a merged pull request cannot be planned again")

	many := manyStacks(60)
	failures = overtakenFailures(many, overtakenBy(41, many...), true, many)
	bullets := refusalBullets(t, failures)
	require.Len(t, bullets, 2)
	assert.Contains(t, bullets[0], "(60 stacks, listed in order below)")
	for _, b := range bullets {
		assert.NotContains(t, b, "…", "the reason is not cut short")
	}
	comment := report.RefusalComment("stackorder apply (on merge)", failures, report.Options{})
	for i, key := range many {
		assert.Contains(t, comment, fmt.Sprintf("\n%d. `%s`\n", i+1, key), "every stack is listed, in order")
	}
}

func TestOvertakenFailuresOfAnOpenPullRequestLeaveNoMergeRecovery(t *testing.T) {
	failures := overtakenFailures([]string{"stacks/prod/vpc"}, overtakenBy(41, "stacks/prod/vpc"), true, nil)
	require.Len(t, failures, 1, "a merged pull request outside on_merge mode gets no merge recovery")
	assert.NotContains(t, failures[0].Reason, "comment `stackorder plan")
}

func TestApplyOrderFollowsTheWavesAndLeavesOutNoops(t *testing.T) {
	planned := func(key string, wave int, changes bool) (v1.RunStack, store.RunStack) {
		reasons := []v1.Reason{v1.ReasonDependent}
		if changes {
			reasons = []v1.Reason{v1.ReasonChanged}
		}
		return v1.RunStack{Key: key, Wave: wave}, store.RunStack{Key: key, Reasons: reasons, HasChanges: changes}
	}
	view := planView{stored: map[string]store.RunStack{}}
	for _, s := range []struct {
		key     string
		wave    int
		changes bool
	}{{"a", 0, true}, {"b", 0, true}, {"c", 1, false}, {"d", 1, true}, {"e", 2, true}} {
		row, stored := planned(s.key, s.wave, s.changes)
		view.rows = append(view.rows, row)
		view.stored[s.key] = stored
	}
	waves := map[string]int{"a": 1, "b": 0, "d": 2, "e": 3}
	assert.Equal(t, []string{"b", "a", "d"}, applyOrder(view, []string{"a", "b", "c", "d"}, waves))
	assert.Equal(t, []string{"a", "b", "d", "e"}, applyOrder(view, []string{"a", "b", "c", "d", "e"}, nil), "without waves, the view's order")
}
