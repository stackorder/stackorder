//go:build integration

package runs_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/store"
	"github.com/stackorder/stackorder/internal/testutil/ghfake"
)

const other = "stacks/dev/other"

func (e *env) requestPlan(pr int, body string) ghfake.Dispatch {
	e.t.Helper()
	e.clock.Advance(time.Minute)
	from := len(e.gh.Dispatches())
	e.comment(pr, applier, body)
	ds := e.gh.Dispatches()
	require.Len(e.t, ds, from+1, "%s dispatches one plan", body)
	d := ds[from]
	require.NoError(e.t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("requested", repoName, gh.WorkflowRun{ID: d.RunID})))
	return d
}

func (e *env) reportPlan(d ghfake.Dispatch, key string, res v1.StackResult) v1.RunStack {
	e.t.Helper()
	got, err := e.svc.RecordResult(e.ctx, e.dispatchJob(d.RunID, v1.DefaultEnvironment), d.Inputs["run_id"], key, res)
	require.NoError(e.t, err)
	return *got
}

func (e *env) storedRunStack(runID, key string) store.RunStack {
	e.t.Helper()
	rows, err := e.st.GetRunStacks(e.ctx, uuid.MustParse(runID))
	require.NoError(e.t, err)
	for _, rs := range rows {
		if rs.Key == key {
			return rs
		}
	}
	e.t.Fatalf("run %s has no stack %s", runID, key)
	return store.RunStack{}
}

func runStackOf(t *testing.T, r v1.Run, key string) v1.RunStack {
	t.Helper()
	for _, rs := range r.Stacks {
		if rs.Key == key {
			return rs
		}
	}
	t.Fatalf("run %s has no stack %s", r.ID, key)
	return v1.RunStack{}
}

func TestRequestedReplacementGoesThroughTheGate(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)

	d := e.requestPlan(7, "stackorder plan "+eks+" --replace aws_instance.web --replace `aws_acm_certificate.api`")
	planRun := e.run(d.Inputs["run_id"])
	require.Len(t, planRun.Stacks, 1, "the variant plans the one named stack")
	want := &v1.PlanVariant{Replace: []string{"aws_instance.web", "aws_acm_certificate.api"}, RequestedBy: applier}
	assert.Equal(t, want, runStackOf(t, planRun, eks).Variant)
	job, err := e.svc.GetRunForPrincipal(e.ctx, e.dispatchJob(d.RunID, v1.DefaultEnvironment), planRun.ID)
	require.NoError(t, err)
	assert.Equal(t, want, runStackOf(t, *job, eks).Variant, "the plan job reads the variant from the run")

	ordinary := planResult(eks, headSHA, 1)
	failed := e.reportPlan(d, eks, ordinary)
	assert.Equal(t, v1.StackFailed, failed.Status, "a plan made without the requested replacements is not accepted")
	stored := e.storedRunStack(planRun.ID, eks)
	assert.Contains(t, stored.ErrorText, "The job planned an ordinary plan, but a plan replacing aws_instance.web, aws_acm_certificate.api was requested")

	echoed := planResult(eks, headSHA, 0)
	echoed.Summary = &v1.PlanSummary{Replaces: 2, Replaced: []string{"aws_acm_certificate.api", "aws_instance.web"}}
	echoed.HasChanges = true
	echoed.Variant = &v1.PlanVariant{Replace: []string{"aws_instance.web", "aws_acm_certificate.api"}}
	assert.Equal(t, v1.StackPlanned, e.reportPlan(d, eks, echoed).Status)
	e.succeedJobs(d)

	var audited bool
	for _, a := range e.audit("command") {
		if a.Details["verb"] == "plan" && a.Details["replace"] != nil {
			audited = true
			assert.Equal(t, []any{"aws_instance.web", "aws_acm_certificate.api"}, a.Details["replace"])
		}
	}
	assert.True(t, audited, "the command's audit entry names the replacements")

	apply := e.applyThrough(7, "stackorder apply")
	assert.Equal(t, v1.StackApplied, stackStatuses(apply)[eks])
	assert.Equal(t, want, runStackOf(t, apply, eks).Variant, "the apply row keeps the variant of its plan")
	assert.Nil(t, runStackOf(t, apply, vpc).Variant)

	d = e.requestPlan(7, "stackorder plan "+eks)
	assert.Nil(t, runStackOf(t, e.run(d.Inputs["run_id"]), eks).Variant, "a later plan without the option is an ordinary plan")

	e.openPull(7, newHeadSHA)
	_, runID, _ := e.startPlan(7, newHeadSHA)
	for _, rs := range e.run(runID).Stacks {
		assert.Nil(t, rs.Variant, "a push plans %s without the variant", rs.Key)
	}
}

func TestRefreshOnlyPlans(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)

	e.comment(7, applier, "stackorder plan --refresh-only "+eks)
	refusal := e.lastComment(7)
	assert.Contains(t, refusal, "**`stackorder plan --refresh-only "+eks+"` was refused.**")
	assert.Contains(t, refusal, "The current plan of `"+eks+"` at 3333333 proposes resource changes")
	assert.Empty(t, e.gh.Dispatches(), "a refused refresh-only plan dispatches nothing")

	d := e.requestPlan(7, "stackorder plan --refresh-only "+other)
	rs := runStackOf(t, e.run(d.Inputs["run_id"]), other)
	assert.Equal(t, &v1.PlanVariant{RefreshOnly: true, RequestedBy: applier}, rs.Variant, "a stack the pull request does not affect may accept drift")
	assert.Equal(t, []v1.Reason{v1.ReasonRequested}, rs.Reasons)

	res := v1.StackResult{
		Mode: v1.ModePlan, Status: v1.ResultSuccess, HasChanges: true, ExitCode: 2,
		Summary:  &v1.PlanSummary{Drifts: 1, Drifted: []string{"aws_s3_bucket.old"}},
		Artifact: v1.PlanArtifactName(other, headSHA), Variant: &v1.PlanVariant{RefreshOnly: true},
	}
	assert.Equal(t, v1.StackPlanned, e.reportPlan(d, other, res).Status)
	e.succeedJobs(d)

	apply := e.applyThrough(7, "stackorder apply "+other)
	assert.Equal(t, v1.StackApplied, stackStatuses(apply)[other], "a refresh-only plan that found drift is applied, not skipped as empty")
	assert.Equal(t, &v1.PlanVariant{RefreshOnly: true, RequestedBy: applier}, runStackOf(t, apply, other).Variant)
}

func TestRefreshOnlyIsAcceptedForAnAffectedStackWithoutChanges(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlan(7, headSHA)
	for _, a := range resp.Affected {
		adds := 1
		if a.Key == apps {
			adds = 0
		}
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, adds))
		require.NoError(t, err)
	}
	e.gh.SetFiles(repoName, 7, []string{apps + "/main.tf"})
	d := e.requestPlan(7, "stackorder plan --refresh-only "+apps)
	assert.True(t, runStackOf(t, e.run(d.Inputs["run_id"]), apps).Variant.RefreshOnly)
	res := v1.StackResult{
		Mode: v1.ModePlan, Status: v1.ResultSuccess, HasChanges: true, ExitCode: 2,
		Summary:  &v1.PlanSummary{Drifts: 1, Drifted: []string{"aws_s3_bucket.old"}},
		Artifact: v1.PlanArtifactName(apps, headSHA), Variant: &v1.PlanVariant{RefreshOnly: true},
	}
	assert.Equal(t, v1.StackPlanned, e.reportPlan(d, apps, res).Status)
	e.succeedJobs(d)

	d = e.requestPlan(7, "stackorder plan --refresh-only "+apps)
	assert.True(t, runStackOf(t, e.run(d.Inputs["run_id"]), apps).Variant.RefreshOnly, "a refresh-only plan can be planned again on the ordinary plan without changes")
}

func TestRefreshOnlyIsRefusedForAChangedStackTheWorkflowLeftOut(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	changed := []string{"modules/vpc/main.tf", other + "/main.tf"}
	e.gh.SetFiles(repoName, 7, changed)
	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	resp, err := e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{Graph: testGraph(headSHA), ChangedPaths: changed, Stacks: []string{vpc}})
	require.NoError(t, err)
	for _, a := range resp.Affected {
		require.NotEqual(t, other, a.Key, "the workflow resolved a subset without the changed stack")
		_, err := e.svc.RecordResult(e.ctx, job.p, created.RunID, a.Key, planResult(a.Key, headSHA, 1))
		require.NoError(t, err)
	}

	e.comment(7, applier, "stackorder plan --refresh-only "+other)
	refusal := e.lastComment(7)
	assert.Contains(t, refusal, "This pull request affects `"+other+"`, which has no plan of 3333333 yet")
	assert.Contains(t, refusal, "Comment `stackorder plan "+other+"` first")
	assert.Empty(t, e.gh.Dispatches(), "a refresh-only plan of a changed stack without a plan dispatches nothing")

	e.comment(7, applier, "stackorder plan --refresh-only "+eks)
	assert.Contains(t, e.lastComment(7), "This pull request affects `"+eks+"`, which has no plan of 3333333 yet",
		"a dependent of a changed stack needs a plan of its own first")
	assert.Empty(t, e.gh.Dispatches())

	d := e.requestPlan(7, "stackorder plan "+other)
	assert.Equal(t, v1.StackPlanned, e.reportPlan(d, other, planResult(other, headSHA, 1)).Status)
	e.succeedJobs(d)
	e.comment(7, applier, "stackorder plan --refresh-only "+other)
	assert.Contains(t, e.lastComment(7), "The current plan of `"+other+"` at 3333333 proposes resource changes",
		"a plan requested by name of a stack the pull request changes still holds its changes")
	assert.Len(t, e.gh.Dispatches(), 1)
}

func TestRefreshOnlyIsRefusedForAnUnplannedDependentWithPropagationOff(t *testing.T) {
	cfg := baseConfig()
	off := false
	cfg.Propagate.Dependents = &off
	e := newEnv(t, cfg)
	e.openPull(7, headSHA)
	changed := []string{"modules/vpc/main.tf"}
	e.gh.SetFiles(repoName, 7, changed)
	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	resp, err := e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{Graph: testGraph(headSHA), ChangedPaths: changed})
	require.NoError(t, err)
	for _, a := range resp.Affected {
		require.NotEqual(t, eks, a.Key, "without propagation the workflow does not plan the dependent")
		_, err := e.svc.RecordResult(e.ctx, job.p, created.RunID, a.Key, planResult(a.Key, headSHA, 0))
		require.NoError(t, err)
	}

	e.comment(7, applier, "stackorder plan --refresh-only "+eks)
	assert.Contains(t, e.lastComment(7), "This pull request affects `"+eks+"`, which has no plan of 3333333 yet")
	assert.Empty(t, e.gh.Dispatches())
}

func TestRefreshOnlyIsRefusedWhenThePullRequestFilesAreTruncated(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.SetPull(repoName, gh.PullRequest{
		Number: 7, Title: "change", State: gh.IssueOpen, HeadSHA: headSHA, HeadRef: "feature", BaseSHA: baseSHA,
		User: gh.User{Login: author}, Mergeable: ptr(true), MergeableState: "clean", ChangedFiles: 3001,
	})
	e.comment(7, applier, "stackorder plan --refresh-only "+other)
	assert.Contains(t, e.lastComment(7), "the server cannot tell whether it changes the named stacks")
	assert.Empty(t, e.gh.Dispatches())
}

func TestInvalidPlanOptionsAreRefused(t *testing.T) {
	for _, tt := range []struct {
		body, refusal string
	}{
		{"stackorder plan --replace aws_instance.web", "`--replace` needs exactly one stack"},
		{"stackorder plan " + eks + " --replace data.aws_ami.base", "`data.aws_ami.base` is not the address of a managed resource"},
		{"stackorder plan " + eks + " --target aws_instance.web", "`--target` is not an option of `stackorder plan`"},
		{"stackorder apply " + eks + " --refresh-only", "`--refresh-only` is an option of `stackorder plan` only"},
	} {
		t.Run(tt.body, func(t *testing.T) {
			e := newEnv(t, baseConfig())
			e.planned(7, headSHA)
			e.comment(7, applier, tt.body)
			assert.Contains(t, e.lastComment(7), "was refused.** "+tt.refusal)
			assert.Empty(t, e.gh.Dispatches())
		})
	}
}

func TestAnOrdinaryPlanResultMustNotCarryAVariant(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	d := e.requestPlan(7, "stackorder plan "+eks)
	res := planResult(eks, headSHA, 1)
	res.Variant = &v1.PlanVariant{RefreshOnly: true}
	assert.Equal(t, v1.StackFailed, e.reportPlan(d, eks, res).Status, "a plan job may not plan a variant nobody requested")
}
