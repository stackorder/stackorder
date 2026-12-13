//go:build integration

package runs_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/testutil/ghfake"
)

func (e *env) plannedWithVPCOutputs(pr int, outputChanges int, adds map[string]int) {
	e.t.Helper()
	e.openPull(pr, headSHA)
	job, runID, resp := e.startPlan(pr, headSHA)
	for _, a := range resp.Affected {
		n, ok := adds[a.Key]
		if !ok {
			n = 1
		}
		res := planResult(a.Key, headSHA, n)
		if a.Key == vpc {
			res.Summary.OutputChanges = outputChanges
		}
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, res)
		require.NoError(e.t, err)
	}
}

func (e *env) report(d ghfake.Dispatch, key string, res v1.StackResult) {
	e.t.Helper()
	for _, en := range entries(e.t, d) {
		if en.Key != key {
			continue
		}
		p := e.dispatchJob(d.RunID, en.Environment)
		_, err := e.svc.GetRunForPrincipal(e.ctx, p, d.Inputs["run_id"])
		require.NoError(e.t, err)
		_, err = e.svc.RecordResult(e.ctx, p, d.Inputs["run_id"], key, res)
		require.NoError(e.t, err, "result of %s", key)
		return
	}
	e.t.Fatalf("dispatch %d does not carry %s", d.RunID, key)
}

func replanned(r v1.Run) map[string][]string {
	out := map[string][]string{}
	for _, rs := range r.Stacks {
		if len(rs.ReplanAfter) > 0 {
			out[rs.Key] = rs.ReplanAfter
		}
	}
	return out
}

func TestApplyPlansDependentsAgainAfterAStackChangesOutputs(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 1, map[string]int{eks: 0, apps: 0})

	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackPlanned, staging: v1.StackPlanned, eks: v1.StackPlanned, apps: v1.StackPlanned},
		stackStatuses(e.run(apply.ID)), "dependents with empty plans are not noop before the stack whose outputs they read applies")
	assert.Equal(t, map[string][]string{eks: {vpc}, apps: {vpc}}, replanned(e.run(apply.ID)))

	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	wave1 := e.dispatchesFrom(2)
	require.Len(t, wave1, 1)
	assert.Equal(t, []string{eks}, entryKeys(entries(t, wave1[0])), "the dependent is dispatched to be planned again")
	empty := v1.StackResult{Mode: v1.ModeApply, Status: v1.ResultSuccess, Summary: &v1.PlanSummary{}, DurationMS: 1000}
	e.report(wave1[0], eks, empty)

	wave2 := e.dispatchesFrom(3)
	require.Len(t, wave2, 1, "a noop dependent blocks nothing")
	assert.Equal(t, []string{apps}, entryKeys(entries(t, wave2[0])))
	e.report(wave2[0], apps, empty)

	done := e.run(apply.ID)
	assert.Equal(t, v1.RunApplied, done.Status)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, staging: v1.StackApplied, eks: v1.StackNoop, apps: v1.StackNoop}, stackStatuses(done),
		"a dependent whose new plan is empty is noop")
	assert.Equal(t, gh.ConclusionSuccess, e.check(report.CheckApply).Conclusion)
}

func TestApplyRefusalOfANewPlanBlocksDependentsAndKeepsLocks(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 2, map[string]int{eks: 0})

	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	assert.Equal(t, map[string][]string{eks: {vpc}, apps: {vpc}}, replanned(e.run(apply.ID)))
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	wave1 := e.dispatchesFrom(2)
	require.Len(t, wave1, 1)
	e.report(wave1[0], eks, v1.StackResult{
		Mode: v1.ModeApply, Status: v1.ResultFailure, ExitCode: 3, ReplanRefused: true, HasChanges: true,
		Summary:   &v1.PlanSummary{Changes: 1, Changed: []string{"aws_eks_node_group.main"}},
		PlanText:  "  # aws_eks_node_group.main will be updated in-place",
		ErrorText: "the plan of " + eks + " changed after " + vpc + " applied in run " + apply.ID + " and changed outputs; review the new plan and apply again; refusing to apply",
	})

	assert.Len(t, e.gh.Dispatches(), 3, "the dependents of the refused stack are not dispatched")
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, staging: v1.StackApplied, eks: v1.StackFailed, apps: v1.StackBlocked}, stackStatuses(r))
	assert.Len(t, e.locks(), 4, "the pull request keeps its locks for the review of the new plan")
	stack := e.check(report.StackCheckName(report.CheckApply, eks))
	assert.Equal(t, gh.ConclusionFailure, stack.Conclusion)
	assert.Contains(t, stack.Output.Text, "aws_eks_node_group.main will be updated in-place", "the stack's check shows the new plan")
	assert.Equal(t, gh.ConclusionFailure, e.check(report.CheckApply).Conclusion)
	sticky := e.sticky(7)
	assert.Contains(t, sticky, "<code>"+eks+"</code>: planned again after "+vpc+" applied, 0 to add, 1 to change, 0 to destroy</summary>")
	assert.Contains(t, sticky, "aws_eks_node_group.main will be updated in-place", "the sticky comment shows the new plan")

	e.planned(7, headSHA)
	assert.NotContains(t, e.sticky(7), "Planned again", "a newer plan replaces the refused one")
}

func TestStickyCommentShowsOnlyRefusedNewPlans(t *testing.T) {
	tests := []struct {
		name string
		res  v1.StackResult
	}{
		{name: "a new plan that matched and then failed to apply", res: v1.StackResult{
			Mode: v1.ModeApply, Status: v1.ResultFailure, ExitCode: 1, HasChanges: true,
			Summary:   &v1.PlanSummary{Changes: 1, Changed: []string{"aws_eks_node_group.main"}},
			ErrorText: "Error: updating EKS Node Group",
		}},
		{name: "a post-apply hook exiting 3 after the matching new plan applied", res: v1.StackResult{
			Mode: v1.ModeApply, Status: v1.ResultFailure, ExitCode: 3, HasChanges: true,
			Summary:   &v1.PlanSummary{Changes: 1, Changed: []string{"aws_eks_node_group.main"}},
			ErrorText: "applied " + eks + ", but tf: hook post-apply exited 3",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, baseConfig())
			e.plannedWithVPCOutputs(7, 2, map[string]int{eks: 0})

			e.comment(7, applier, "stackorder apply")
			for _, d := range e.gh.Dispatches() {
				e.reportAll(d, nil)
			}
			e.report(e.dispatchesFrom(2)[0], eks, tt.res)

			assert.NotContains(t, e.sticky(7), "planned again after", "the new plan was not refused")
		})
	}
}

func TestStickyCommentShowsANewPlanRefusedOnMerge(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.Mode = v1.ApplyOnMerge
	e := newEnv(t, cfg)
	e.plannedWithVPCOutputs(7, 2, map[string]int{eks: 0})

	e.merge(7, mergeSHA, headSHA)
	apply := e.applyRun(7)
	require.Equal(t, mergeSHA, apply.SHA)
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	e.report(e.dispatchesFrom(2)[0], eks, v1.StackResult{
		Mode: v1.ModeApply, Status: v1.ResultFailure, ExitCode: 3, ReplanRefused: true, HasChanges: true,
		Summary:   &v1.PlanSummary{Changes: 1, Changed: []string{"aws_eks_node_group.main"}},
		PlanText:  "  # aws_eks_node_group.main will be updated in-place",
		ErrorText: "the plan of " + eks + " changed after " + vpc + " applied; refusing to apply",
	})

	sticky := e.sticky(7)
	assert.Contains(t, sticky, "<code>"+eks+"</code>: planned again after "+vpc+" applied", "the apply on the merge commit belongs to the head commit's plan")
	assert.Contains(t, sticky, "`stackorder apply --local --stack <stack>`")
	assert.NotContains(t, sticky, "Comment `stackorder plan` to review the new plans")
}

func TestApplyKeepsSavedPlansWhenNoStackChangesOutputs(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 0, map[string]int{eks: 0, apps: 0})

	done := e.applyThrough(7, "stackorder apply")
	assert.Empty(t, replanned(done))
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, staging: v1.StackApplied, eks: v1.StackNoop, apps: v1.StackNoop}, stackStatuses(done))
	assert.Len(t, e.gh.Dispatches(), 2, "noop dependents are not dispatched")
}

func TestSubsetApplyPlansAgainOnlyAfterStacksItApplies(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 1, map[string]int{eks: 0, apps: 0})

	done := e.applyThrough(7, "stackorder apply "+staging+" "+eks+" "+apps)
	assert.Empty(t, replanned(done), "a stack the subset leaves out changes no outputs in it")
	assert.Equal(t, v1.StackNoop, stackStatuses(done)[eks])
}

func TestApplyRecordsADependentWhosePlanBecomesEmptyAsNoop(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 1, map[string]int{eks: 1, apps: 0})

	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	empty := v1.StackResult{Mode: v1.ModeApply, Status: v1.ResultSuccess, Summary: &v1.PlanSummary{}, DurationMS: 1000}
	e.report(e.dispatchesFrom(2)[0], eks, empty)
	e.report(e.dispatchesFrom(3)[0], apps, empty)

	done := e.run(apply.ID)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, staging: v1.StackApplied, eks: v1.StackNoop, apps: v1.StackNoop}, stackStatuses(done))
	assert.Equal(t, gh.ConclusionSuccess, e.check(report.CheckApply).Conclusion,
		"a dependent whose plan had changes and is empty when planned again counts as done")

	e.comment(7, applier, "stackorder apply")
	assert.Equal(t, apply.ID, e.applyRun(7).ID, "no stack is left to apply")
	assert.Contains(t, e.lastComment(7), "is already applied")
}

func TestApplyDoesNotCountANoopForAPlanMadeWhileTheStackWasPlannedAgain(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 1, map[string]int{eks: 1, apps: 0})

	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	wave1 := e.dispatchesFrom(2)[0]
	for _, en := range entries(t, wave1) {
		if en.Key == eks {
			_, err := e.svc.GetRunForPrincipal(e.ctx, e.dispatchJob(wave1.RunID, en.Environment), wave1.Inputs["run_id"])
			require.NoError(t, err)
		}
	}
	e.planned(7, headSHA)
	e.report(wave1, eks, v1.StackResult{Mode: v1.ModeApply, Status: v1.ResultSuccess, Summary: &v1.PlanSummary{}, DurationMS: 1})
	e.report(e.dispatchesFrom(3)[0], apps, applyResult(true))

	require.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, staging: v1.StackApplied, eks: v1.StackNoop, apps: v1.StackApplied}, stackStatuses(e.run(apply.ID)))
	assert.NotEqual(t, gh.ConclusionSuccess, e.check(report.CheckApply).Conclusion,
		"the noop of "+eks+" says nothing about a plan made after its job started planning it again")
}

func TestApplyAgainAfterARefusalPlansTheDependentsAgain(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 2, map[string]int{eks: 0})

	e.comment(7, applier, "stackorder apply")
	first := e.applyRun(7)
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	e.report(e.dispatchesFrom(2)[0], eks, v1.StackResult{
		Mode: v1.ModeApply, Status: v1.ResultFailure, ExitCode: 3, HasChanges: true,
		Summary:   &v1.PlanSummary{Changes: 1, Changed: []string{"aws_eks_node_group.main"}},
		ErrorText: "the plan of " + eks + " changed after " + vpc + " applied; refusing to apply",
	})
	require.Equal(t, v1.RunFailed, e.run(first.ID).Status)

	e.comment(7, applier, "stackorder apply")
	second := e.applyRun(7)
	require.NotEqual(t, first.ID, second.ID)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackSkipped, staging: v1.StackSkipped, eks: v1.StackPlanned, apps: v1.StackPlanned},
		stackStatuses(second), "the stacks the first apply did not finish are applied")
	assert.Equal(t, map[string][]string{eks: {vpc}, apps: {vpc}}, replanned(second),
		"they are still planned again, since their plans were made before "+vpc+" applied")
}

func TestApplyAgainPlansAgainThroughANoopDependent(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 1, map[string]int{eks: 0})

	e.comment(7, applier, "stackorder apply")
	first := e.applyRun(7)
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	e.report(e.dispatchesFrom(2)[0], eks, v1.StackResult{Mode: v1.ModeApply, Status: v1.ResultSuccess, Summary: &v1.PlanSummary{}, DurationMS: 1000})
	e.report(e.dispatchesFrom(3)[0], apps, v1.StackResult{
		Mode: v1.ModeApply, Status: v1.ResultFailure, ExitCode: 3, HasChanges: true,
		Summary:   &v1.PlanSummary{Changes: 1, Changed: []string{"kubernetes_deployment.app"}},
		ErrorText: "the plan of " + apps + " changed after " + vpc + " applied; refusing to apply",
	})
	require.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, staging: v1.StackApplied, eks: v1.StackNoop, apps: v1.StackFailed}, stackStatuses(e.run(first.ID)))

	e.comment(7, applier, "stackorder apply")
	second := e.applyRun(7)
	require.NotEqual(t, first.ID, second.ID)
	assert.Equal(t, v1.StackPlanned, stackStatuses(second)[apps])
	assert.Equal(t, map[string][]string{apps: {vpc}}, replanned(second),
		"the outputs "+vpc+" changed reach "+apps+" through "+eks+", which applied nothing")
}

func TestApplyAfterANewPlanKeepsTheSavedPlans(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 1, map[string]int{eks: 0, apps: 0})

	e.applyThrough(7, "stackorder apply "+vpc+" "+staging)
	e.planned(7, headSHA)
	done := e.applyThrough(7, "stackorder apply")
	assert.Empty(t, replanned(done), "plans made after "+vpc+" applied read its new outputs")
}

func TestApplyPlansAgainAfterOutputsAnApplyHiddenByALaterFailureChanged(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 1, map[string]int{eks: 0, apps: 0})

	e.applyThrough(7, "stackorder apply "+vpc+" "+staging)
	from := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder apply "+vpc)
	again := e.applyRun(7)
	for _, d := range e.dispatchesFrom(from) {
		e.reportAll(d, map[string]bool{vpc: false})
	}
	require.Equal(t, v1.StackFailed, stackStatuses(e.run(again.ID))[vpc])

	e.comment(7, applier, "stackorder apply "+eks)
	third := e.applyRun(7)
	require.NotEqual(t, again.ID, third.ID)
	assert.Equal(t, map[string][]string{eks: {vpc}}, replanned(third),
		"the outputs the first apply of "+vpc+" changed still reach "+eks+" after a later apply of "+vpc+" failed")
}

func TestApplyPlansAgainAfterAnApplyWhosePostApplyHookFailed(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 1, map[string]int{eks: 0, apps: 0})

	from := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder apply "+vpc+" "+staging)
	first := e.applyRun(7)
	for _, d := range e.dispatchesFrom(from) {
		for _, key := range entryKeys(entries(t, d)) {
			res := applyResult(true)
			if key == vpc {
				res.Status, res.ExitCode, res.ErrorText = v1.ResultError, 1, "post-apply hook: exit status 1"
			}
			e.report(d, key, res)
		}
	}
	require.Equal(t, v1.StackFailed, stackStatuses(e.run(first.ID))[vpc])

	e.comment(7, applier, "stackorder apply "+eks)
	second := e.applyRun(7)
	require.NotEqual(t, first.ID, second.ID)
	assert.Equal(t, map[string][]string{eks: {vpc}}, replanned(second),
		"Terraform applied "+vpc+" before its post-apply hook failed, so its outputs may have changed")
}

func TestApplyPlansAgainAfterAPredecessorFailedWithExitThree(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 1, map[string]int{eks: 0, apps: 0})

	from := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder apply "+vpc+" "+staging)
	first := e.applyRun(7)
	for _, d := range e.dispatchesFrom(from) {
		for _, key := range entryKeys(entries(t, d)) {
			res := applyResult(true)
			if key == vpc {
				res.Status, res.ExitCode, res.ErrorText = v1.ResultFailure, v1.ExitRefused, "post-apply hook: exit status 3"
			}
			e.report(d, key, res)
		}
	}
	require.Equal(t, v1.StackFailed, stackStatuses(e.run(first.ID))[vpc])

	e.comment(7, applier, "stackorder apply "+eks)
	second := e.applyRun(7)
	require.NotEqual(t, first.ID, second.ID)
	assert.Equal(t, map[string][]string{eks: {vpc}}, replanned(second),
		"exit code 3 alone does not show that Terraform applied nothing, since a hook can exit 3 after the apply")
}
