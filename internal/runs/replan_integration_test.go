//go:build integration

package runs_test

import (
	"slices"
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

func (e *env) applyVPCWithOutputs(pr int) v1.Run {
	e.t.Helper()
	from := len(e.gh.Dispatches())
	e.comment(pr, applier, "stackorder apply "+vpc)
	apply := e.applyRun(pr)
	res := applyResult(true)
	res.Summary.OutputChanges = 1
	for _, d := range e.dispatchesFrom(from) {
		e.report(d, vpc, res)
	}
	done := e.run(apply.ID)
	require.Equal(e.t, v1.RunApplied, done.Status)
	return done
}

func (e *env) planAgain(pr int, key string, adds int) {
	e.t.Helper()
	from := len(e.gh.Dispatches())
	e.comment(pr, applier, "stackorder plan "+key)
	ds := e.dispatchesFrom(from)
	require.Len(e.t, ds, 1)
	require.NoError(e.t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("requested", repoName, gh.WorkflowRun{ID: ds[0].RunID})))
	_, err := e.svc.RecordResult(e.ctx, e.dispatchJob(ds[0].RunID, v1.DefaultEnvironment), ds[0].Inputs["run_id"], key, planResult(key, headSHA, adds))
	require.NoError(e.t, err)
	e.uploadPlan(ds[0].RunID, key)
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
		ErrorText: "the plan of " + eks + " changed after " + vpc + " applied and changed outputs; review the new plan and apply again; refusing to apply",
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

func TestApplyAfterARefusedNewPlanPlansAgainUntilANewPlan(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 2, map[string]int{eks: 0})

	e.comment(7, applier, "stackorder apply")
	first := e.applyRun(7)
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	e.report(e.dispatchesFrom(2)[0], eks, v1.StackResult{
		Mode: v1.ModeApply, Status: v1.ResultFailure, ExitCode: 3, ReplanRefused: true, HasChanges: true,
		Summary:   &v1.PlanSummary{Changes: 1, Changed: []string{"aws_eks_node_group.main"}},
		ErrorText: "the plan of " + eks + " changed after " + vpc + " applied; refusing to apply",
	})
	require.Equal(t, v1.RunFailed, e.run(first.ID).Status)

	for _, tt := range []struct {
		body string
		want map[string][]string
	}{
		{"stackorder apply", map[string][]string{eks: {vpc}, apps: {vpc}}},
		{"stackorder apply " + eks, map[string][]string{eks: {vpc}}},
	} {
		e.comment(7, applier, tt.body)
		retry := e.applyRun(7)
		require.NotEqual(t, first.ID, retry.ID, tt.body)
		assert.Equal(t, tt.want, replanned(retry), "%s plans the refused stack again after the stack an earlier run applied", tt.body)
		assert.Equal(t, v1.StackPlanned, stackStatuses(retry)[eks], tt.body)
		e.reportAll(e.dispatchesFrom(len(e.gh.Dispatches()) - 1)[0], map[string]bool{eks: false})
	}

	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply "+eks)
	assert.Empty(t, replanned(e.applyRun(7)), "a newer plan of the stack an earlier run applied changes no outputs")
}

func TestApplyAfterARefusedNewPlanPlansAgainThroughANoopStack(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 2, map[string]int{eks: 0, apps: 0})

	e.comment(7, applier, "stackorder apply")
	first := e.applyRun(7)
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	e.report(e.dispatchesFrom(2)[0], eks, v1.StackResult{Mode: v1.ModeApply, Status: v1.ResultSuccess, Summary: &v1.PlanSummary{}, DurationMS: 1000})
	e.report(e.dispatchesFrom(3)[0], apps, v1.StackResult{
		Mode: v1.ModeApply, Status: v1.ResultFailure, ExitCode: 3, ReplanRefused: true, HasChanges: true,
		Summary:   &v1.PlanSummary{Changes: 1, Changed: []string{"kubernetes_deployment.web"}},
		ErrorText: "the plan of " + apps + " changed after " + vpc + " applied; refusing to apply",
	})
	require.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, staging: v1.StackApplied, eks: v1.StackNoop, apps: v1.StackFailed},
		stackStatuses(e.run(first.ID)))

	e.comment(7, applier, "stackorder apply")
	retry := e.applyRun(7)
	require.NotEqual(t, first.ID, retry.ID)
	assert.Equal(t, map[string][]string{apps: {vpc}}, replanned(retry),
		"the refused stack is planned again after the stack an earlier run applied, through the stack it left noop")
	assert.Equal(t, v1.StackPlanned, stackStatuses(retry)[apps])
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

func TestSubsetApplyWaitsForAStackThatChangesOutputs(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 1, map[string]int{eks: 0, apps: 0})

	e.comment(7, applier, "stackorder apply "+staging+" "+eks+" "+apps)
	assert.Empty(t, e.gh.Dispatches(), "a no-op plan is not applied before the stack whose outputs it reads")
	assert.Contains(t, e.lastComment(7), "**Layer 3, dependency order** (`"+eks+"`): depends on `"+vpc+"`")

	first := e.applyVPCWithOutputs(7)
	e.comment(7, applier, "stackorder apply "+apps)
	assert.Equal(t, first.ID, e.applyRun(7).ID)
	assert.Contains(t, e.lastComment(7), "**Layer 3, dependency order** (`"+apps+"`): depends on `"+eks+"`",
		"a no-op plan made before its predecessor changed outputs is planned again before the stacks after it apply")

	e.planAgain(7, vpc, 0)
	e.comment(7, applier, "stackorder apply "+apps)
	assert.Equal(t, first.ID, e.applyRun(7).ID)
	assert.Contains(t, e.lastComment(7), "**Layer 3, dependency order** (`"+apps+"`): depends on `"+eks+"`",
		"planning the predecessor again after its apply keeps the output changes that apply made")
}

func TestSubsetApplyWaitsForAFailedApplyOfAStackPlannedAsANoop(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 1, map[string]int{eks: 0, apps: 0})
	e.applyVPCWithOutputs(7)
	e.planAgain(7, eks, 0)

	from := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder apply "+eks)
	failed := e.applyRun(7)
	for _, d := range e.dispatchesFrom(from) {
		e.reportAll(d, map[string]bool{eks: false})
	}
	require.Equal(t, v1.StackFailed, stackStatuses(e.run(failed.ID))[eks])

	e.comment(7, applier, "stackorder apply "+apps)
	assert.Equal(t, failed.ID, e.applyRun(7).ID)
	assert.Contains(t, e.lastComment(7), "**Layer 3, dependency order** (`"+apps+"`): depends on `"+eks+"`",
		"a no-op plan of eks made before its apply failed does not let apps through")
}

func TestSubsetApplyRemembersOutputsAnEarlierApplyOfTheHeadChanged(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 1, map[string]int{eks: 0, apps: 0})
	first := e.applyVPCWithOutputs(7)
	e.planAgain(7, vpc, 0)
	second := e.applyThrough(7, "stackorder apply "+vpc)
	require.NotEqual(t, first.ID, second.ID)

	e.comment(7, applier, "stackorder apply "+apps)
	assert.Equal(t, second.ID, e.applyRun(7).ID)
	assert.Contains(t, e.lastComment(7), "**Layer 3, dependency order** (`"+apps+"`): depends on `"+eks+"`",
		"a later apply of the predecessor that changes no outputs does not undo the output changes of the first")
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

func (e *env) refuseNewPlanOfEKS(body string) {
	e.t.Helper()
	from := len(e.gh.Dispatches())
	e.comment(7, applier, body)
	e.applyRun(7)
	for i := from; i < len(e.gh.Dispatches()); i++ {
		d := e.gh.Dispatches()[i]
		if !slices.Contains(entryKeys(entries(e.t, d)), eks) {
			e.reportAll(d, nil)
			continue
		}
		e.report(d, eks, v1.StackResult{
			Mode: v1.ModeApply, Status: v1.ResultFailure, ExitCode: 3, ReplanRefused: true, HasChanges: true,
			Summary:   &v1.PlanSummary{Changes: 1, Changed: []string{"aws_eks_node_group.main"}},
			ErrorText: "the plan of " + eks + " changed after " + vpc + " applied; refusing to apply",
		})
	}
	require.Contains(e.t, e.sticky(7), "<code>"+eks+"</code>: planned again after "+vpc+" applied")
}

func TestStickyCommentKeepsARefusedNewPlanAfterALaterSubsetApply(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 2, map[string]int{eks: 0})
	e.refuseNewPlanOfEKS("stackorder apply " + vpc + " " + eks)

	later := e.applyThrough(7, "stackorder apply "+staging)
	require.Equal(t, v1.StackSkipped, stackStatuses(later)[eks])
	assert.Contains(t, e.sticky(7), "<code>"+eks+"</code>: planned again after "+vpc+" applied",
		"an apply that leaves the refused stack out does not hide its new plan")
}

func TestStickyCommentKeepsARefusedNewPlanAfterAPlanOfAnotherStack(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 2, map[string]int{eks: 0})
	e.refuseNewPlanOfEKS("stackorder apply " + vpc + " " + eks)
	plan := func(key string) {
		t.Helper()
		from := len(e.gh.Dispatches())
		e.comment(7, applier, "stackorder plan "+key)
		ds := e.gh.Dispatches()
		require.Len(t, ds, from+1)
		d := ds[from]
		require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("requested", repoName, gh.WorkflowRun{ID: d.RunID})))
		_, err := e.svc.RecordResult(e.ctx, e.dispatchJob(d.RunID, v1.DefaultEnvironment), d.Inputs["run_id"], key, planResult(key, headSHA, 1))
		require.NoError(t, err)
	}

	plan(staging)
	assert.Contains(t, e.sticky(7), "<code>"+eks+"</code>: planned again after "+vpc+" applied",
		"a plan of another stack leaves the refused stack's reviewed plan as it was")

	plan(eks)
	assert.NotContains(t, e.sticky(7), "planned again after", "a new plan of the refused stack replaces the refused one")
}

func TestApplyDoesNotCountANoopForARerunOfThePlanWorkflow(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	plan := func(job planJob) {
		t.Helper()
		created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
		require.NoError(t, err)
		resp, err := e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{Graph: testGraph(headSHA), ChangedPaths: []string{"modules/vpc/main.tf"}})
		require.NoError(t, err)
		for _, a := range resp.Affected {
			res := planResult(a.Key, headSHA, 1)
			switch a.Key {
			case vpc:
				res.Summary.OutputChanges = 1
			case apps:
				res = planResult(a.Key, headSHA, 0)
			}
			_, err := e.svc.RecordResult(e.ctx, job.p, created.RunID, a.Key, res)
			require.NoError(t, err)
		}
	}
	job := e.planJob(7)
	plan(job)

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
	claims := *job.p.Claims
	claims.RunAttempt = "2"
	rerun := job
	rerun.p.Claims = &claims
	plan(rerun)
	e.report(wave1, eks, v1.StackResult{Mode: v1.ModeApply, Status: v1.ResultSuccess, Summary: &v1.PlanSummary{}, DurationMS: 1})
	e.report(e.dispatchesFrom(3)[0], apps, applyResult(true))

	require.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, staging: v1.StackApplied, eks: v1.StackNoop, apps: v1.StackApplied}, stackStatuses(e.run(apply.ID)))
	assert.NotEqual(t, gh.ConclusionSuccess, e.check(report.CheckApply).Conclusion,
		"a rerun of the plan workflow keeps the Actions run id and the artifact name, but its plan is not the one the noop was planned again from")
}
