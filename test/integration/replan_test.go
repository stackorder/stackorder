//go:build integration

package integration

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/testutil/faketf"
)

func (f *fixture) vpcOutputChanges() {
	f.setStack(prodVPC, func(b *faketf.Behavior) { b.ShowJSON = fixturePath(f.t, "vpc-outputs.json") })
}

func (f *fixture) applyWave0(a *applying) {
	f.t.Helper()
	for _, d := range a.wave0 {
		for _, res := range f.apply(d, nil) {
			requireExit(f.t, 0, res)
		}
		f.complete(d, "success")
	}
}

func TestApplyPlansAnUnchangedDependentAgainAfterVPCOutputsChange(t *testing.T) {
	e := shared(t)
	f := newFixture(t, e, "apply-replan-noop")
	f.vpcOutputChanges()
	a := f.startApply(12, applyCommand)

	stacks := runStacks(e.run(a.runID))
	assert.Equal(t, v1.StackPlanned, stacks[prodEKS].Status, "a dependent of a stack that changes outputs is not noop before it applies")
	assert.Equal(t, []string{prodVPC}, stacks[prodEKS].ReplanAfter)
	assert.Equal(t, []string{prodVPC}, stacks[prodApps].ReplanAfter)
	assert.Equal(t, v1.StackNoop, stacks[stagingApps].Status, "staging/vpc changes no outputs")
	assert.Empty(t, stacks[stagingApps].ReplanAfter)

	f.applyWave0(a)
	wave1 := f.waitDispatches(a.runID, 1, 1)
	keys := make([]string, 0, 2)
	for _, en := range dispatchEntries(t, wave1[0]) {
		keys = append(keys, en.Key)
	}
	assert.ElementsMatch(t, []string{prodEKS, prodApps}, keys, "the dependents are dispatched to be planned again")
	results := f.apply(wave1[0], nil)
	for _, key := range []string{prodEKS, prodApps} {
		requireExit(t, 0, results[key])
		assert.Contains(t, results[key].stderr, "stacks/prod/vpc planned changes to outputs and applied earlier in run "+a.runID+", so "+key+" is planned again")
		assert.Equal(t, 2, planCalls(t, f, key), "%s is planned again in its apply job", key)
	}
	f.complete(wave1[0], "success")

	run := e.waitRun(a.runID, v1.RunApplied)
	stacks = runStacks(run)
	assert.Equal(t, v1.StackApplied, stacks[prodVPC].Status)
	assert.Equal(t, v1.StackNoop, stacks[prodEKS].Status, "its new plan is empty")
	assert.Equal(t, v1.StackNoop, stacks[prodApps].Status)
	assert.Equal(t, report.ConclusionSuccess, f.check(f.co.head, report.CheckApply).Conclusion)
}

func TestApplyRefusesAChangedDependentWhoseNewPlanDiffers(t *testing.T) {
	e := shared(t)
	f := newFixture(t, e, "apply-replan-refused")
	f.vpcOutputChanges()
	f.eksChanges()
	a := f.startApply(13, applyCommand)
	head := f.co.head

	f.applyWave0(a)
	f.setStack(prodEKS, func(b *faketf.Behavior) { b.ShowJSON = fixturePath(t, "eks-replanned.json") })
	wave1 := f.waitDispatches(a.runID, 1, 1)
	results := f.apply(wave1[0], nil)
	requireExit(t, 0, results[prodApps])
	eks := results[prodEKS]
	requireExit(t, 3, eks)
	assert.Contains(t, eks.stderr, "the plan of stacks/prod/eks changed after stacks/prod/vpc applied in run "+a.runID+" and changed outputs; review the new plan and apply again")
	for _, c := range faketf.Calls(t, f.tf.Log) {
		if c.Stack() == prodEKS {
			assert.NotEqual(t, "apply", c.Args[0], "the new plan is not applied")
		}
	}
	f.complete(wave1[0], "failure")

	run := e.waitRun(a.runID, v1.RunFailed)
	stacks := runStacks(run)
	assert.Equal(t, v1.StackFailed, stacks[prodEKS].Status)
	require.NotNil(t, stacks[prodEKS].ExitCode)
	assert.Equal(t, 3, *stacks[prodEKS].ExitCode)
	assert.Equal(t, v1.StackNoop, stacks[prodApps].Status, "a sibling whose new plan is empty is noop")
	assert.Len(t, f.locks(), 5, "the pull request keeps its locks for the review")
	check := f.check(head, report.StackCheckName(report.CheckApply, prodEKS))
	assert.Equal(t, report.ConclusionFailure, check.Conclusion)
	assert.Contains(t, check.Output.Text, "module.eks.terraform_data.cluster will be updated in-place", "the stack's check shows the new plan")
}
