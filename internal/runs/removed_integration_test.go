//go:build integration

package runs_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/store"
)

func (e *env) recordResources(st store.Stack, total int, obj *v1.StateObject) {
	e.t.Helper()
	run, err := e.st.CreateRun(e.ctx, store.CreateRunParams{RepoID: repoID, SHA: mainSHA, Trigger: v1.TriggerSchedule, Mode: v1.ModeDrift})
	require.NoError(e.t, err)
	items := make([]v1.StackResource, total)
	for i := range items {
		items[i] = v1.StackResource{Address: "aws_route53_record.r" + string(rune('a'+i)), Type: "aws_route53_record"}
	}
	require.NoError(e.t, e.st.SetStackResources(e.ctx, st.ID, run.ID, v1.ResourceList{Total: total, Items: items}, store.ObservedAtRunCreation))
	if obj != nil {
		require.NoError(e.t, e.st.SetStackStateObject(e.ctx, st.ID, *obj, run.ID))
	}
}

func (e *env) uploadPlan(pr int, g v1.Graph, changed ...string) (string, *v1.ResolveResponse, error) {
	e.t.Helper()
	job := e.planJob(pr)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: g.SHA, BaseSHA: baseSHA, PRNumber: pr, Mode: v1.ModePlan})
	require.NoError(e.t, err)
	resp, err := e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{Graph: g, ChangedPaths: changed})
	return created.RunID, resp, err
}

func TestPullRequestThatDeletesAStackDirectoryListsTheStack(t *testing.T) {
	e := newEnv(t, baseConfig())
	st := e.defaultGraphWithLegacy()
	obj := &v1.StateObject{Bucket: "state", Key: legacy + ".tfstate", Region: "eu-west-1"}
	e.recordResources(st, 3, obj)
	e.openPull(7, headSHA)

	runID, resp, err := e.uploadPlan(7, testGraph(headSHA), legacy+"/main.tf", legacy+"/versions.tf", "modules/vpc/main.tf")
	require.NoError(t, err)
	want := []v1.RemovedStack{{Key: legacy, Path: legacy, Resources: ptr(3), State: obj}}
	assert.Equal(t, want, resp.Removed)
	for _, a := range resp.Affected {
		assert.NotEqual(t, legacy, a.Key, "a removed stack is not affected")
	}
	assert.Equal(t, want, e.storedRun(runID).Removed)
	assert.Equal(t, want, e.run(runID).Removed)
	assert.Empty(t, e.checksNamed("stackorder/plan: "+legacy), "a removed stack gets no plan check")

	resolve := e.check("stackorder/resolve")
	require.NotNil(t, resolve.Output)
	assert.Equal(t, "success", resolve.Conclusion)
	assert.Contains(t, resolve.Output.Summary, "**Removed stacks**")
	assert.Contains(t, resolve.Output.Summary, "`stacks/prod/legacy`: 3 resources in its last recorded resource list, state in `s3://state/stacks/prod/legacy.tfstate`.")
	sticky := e.sticky(7)
	assert.Contains(t, sticky, "**Removed stacks**")
	assert.Contains(t, sticky, "Deleting this directory does not destroy these resources.")
	assert.Contains(t, sticky, "`stacks/prod/legacy`: 3 resources in its last recorded resource list")
}

func TestSubmoduleBumpThatDropsAStackListsTheStack(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.defaultGraphWithLegacy()
	e.openPull(7, headSHA)

	_, resp, err := e.uploadPlan(7, testGraph(headSHA), "stacks/prod")
	require.NoError(t, err)
	assert.Equal(t, []v1.RemovedStack{{Key: legacy, Path: legacy, State: &v1.StateObject{Bucket: "state", Key: legacy + ".tfstate"}}}, resp.Removed,
		"git reports a submodule bump as the submodule's path alone, so a stack the bump drops is under no changed file")
}

func TestPullRequestBehindTheDefaultBranchRemovesNothing(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.defaultGraphWithLegacy()
	e.openPull(7, headSHA)

	_, resp, err := e.uploadPlan(7, testGraph(headSHA), "modules/vpc/main.tf")
	require.NoError(t, err)
	assert.Empty(t, resp.Removed, "a stack the default branch added after the pull request's base is not removed by it")
	assert.NotContains(t, e.sticky(7), "Removed stacks")
}

func TestRootConfigurationChangeRemovesAStackWhoseDirectoryStays(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.defaultGraphWithLegacy()
	e.openPull(7, headSHA)
	e.gh.SetContents(repoName, headSHA, legacy+"/main.tf", []byte("terraform {}\n"))

	_, resp, err := e.uploadPlan(7, testGraph(headSHA), "stackorder.yaml")
	require.NoError(t, err)
	assert.Equal(t, []v1.RemovedStack{{Key: legacy, Path: legacy, State: &v1.StateObject{Bucket: "state", Key: legacy + ".tfstate"}}}, resp.Removed,
		"a stackorder.yaml change that stops discovering a directory or matching an instance file removes the stack")
	assert.Contains(t, e.sticky(7), "**Removed stacks**")
}

func TestRemovalCheckThatGitHubFailsRefusesPlansUntilItRuns(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.defaultGraphWithLegacy()
	e.openPull(7, headSHA)
	e.gh.SetContents(repoName, headSHA, legacy+"/main.tf", []byte("terraform {}\n"))
	e.gh.FailNext("GET /repos/{owner}/{repo}/contents/{path...}", http.StatusServiceUnavailable, 100)

	runID, resp, err := e.uploadPlan(7, testGraph(headSHA), "stackorder.yaml")
	require.Error(t, err)
	assert.Nil(t, resp)
	run := e.storedRun(runID)
	assert.Equal(t, v1.RunFailed, run.Status)
	require.NotNil(t, run.GraphID, "the run records the graph it could not check")
	assert.Equal(t, "failure", e.check("stackorder/resolve").Conclusion)

	e.comment(7, applier, "stackorder plan "+apps)
	assert.Contains(t, e.lastComment(7), "was refused.** The server could not check whether this pull request removes a stack")
	assert.Empty(t, e.gh.Dispatches(), "a plan comment cannot skip the removal check")

	e.gh.ClearFailures()
	job := e.planJob(7)
	claims := *job.p.Claims
	claims.RunAttempt = "2"
	again := principal.Principal{Kind: principal.OIDC, Login: claims.Actor, Claims: &claims}
	created, err := e.svc.CreateRun(e.ctx, again, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	resp, err = e.svc.UploadGraph(e.ctx, again, created.RunID, v1.GraphUploadRequest{Graph: testGraph(headSHA), ChangedPaths: []string{"stackorder.yaml"}})
	require.NoError(t, err, "a re-run of the resolve job checks again")
	assert.Equal(t, []string{legacy}, removedKeys(resp.Removed))
}

func TestBaselineProbeThatGitHubFailsRefusesPlansToo(t *testing.T) {
	const dns = "legacy/dns"
	cfg := baseConfig()
	cfg.Stacks.Include = []string{dns}
	e := newEnv(t, cfg)
	onMain := testGraph(mainSHA)
	onMain.Stacks = append(onMain.Stacks, v1.Stack{Key: dns, Path: dns, Backend: &v1.Backend{Type: "s3", Bucket: "state", Key: dns + ".tfstate"}})
	id, _, err := e.st.SaveGraph(e.ctx, repoID, &onMain)
	require.NoError(t, err)
	_, err = e.st.SetDefaultGraph(e.ctx, repoID, id)
	require.NoError(t, err)
	e.openPull(7, headSHA)
	e.gh.FailNext("GET /repos/{owner}/{repo}/contents/{path...}", http.StatusServiceUnavailable, 100)

	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	_, err = e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{
		Graph: testGraph(headSHA), ChangedPaths: []string{"stackorder.yaml", dns + "/main.tf", "stacks/staging/vpc/main.tf"}, Config: baseConfig(),
	})
	require.Error(t, err)
	run := e.storedRun(created.RunID)
	assert.Equal(t, v1.RunFailed, run.Status)
	require.NotNil(t, run.GraphID, "the run records the graph it could not check")

	e.comment(7, applier, "stackorder plan "+staging)
	assert.Contains(t, e.lastComment(7), "was refused.** The server could not check whether this pull request removes a stack")
	assert.Empty(t, e.gh.Dispatches())
}

func TestRemovalCheckCutShortByTheRequestStillRefusesPlans(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.defaultGraphWithLegacy()
	e.openPull(7, headSHA)
	e.gh.SetContents(repoName, headSHA, legacy+"/main.tf", []byte("terraform {}\n"))
	job := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	e.gh.BeforeNext("GET /repos/{owner}/{repo}/contents/{path...}", cancel)

	_, err = e.svc.UploadGraph(ctx, job.p, created.RunID, v1.GraphUploadRequest{Graph: testGraph(headSHA), ChangedPaths: []string{"stackorder.yaml"}})
	require.ErrorIs(t, err, context.Canceled)
	run := e.storedRun(created.RunID)
	assert.Equal(t, v1.RunFailed, run.Status)
	require.NotNil(t, run.GraphID, "the failure is recorded although the request is gone")

	e.comment(7, applier, "stackorder plan "+apps)
	assert.Contains(t, e.lastComment(7), "was refused.** The server could not check whether this pull request removes a stack")
}

func TestUncheckedRemovalLeavesARunAnotherAttemptTookOver(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.defaultGraphWithLegacy()
	e.openPull(7, headSHA)
	e.gh.SetContents(repoName, headSHA, legacy+"/main.tf", []byte("terraform {}\n"))
	job := e.planJob(7)
	req := v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan, WorkflowRunID: 101, Attempt: 1}
	created, err := e.svc.CreateRun(e.ctx, job.p, req)
	require.NoError(t, err)
	claims := *job.p.Claims
	claims.RunAttempt = "2"
	again := principal.Principal{Kind: principal.OIDC, Login: claims.Actor, Claims: &claims}
	e.gh.BeforeNext("GET /repos/{owner}/{repo}/contents/{path...}", func() {
		retry := req
		retry.Attempt = 2
		took, err := e.svc.CreateRun(e.ctx, again, retry)
		assert.NoError(t, err)
		assert.Equal(t, created.RunID, took.RunID, "the new attempt takes over the pending run")
	})
	e.gh.FailNext("GET /repos/{owner}/{repo}/contents/{path...}", http.StatusServiceUnavailable, 100)

	_, err = e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{Graph: testGraph(headSHA), ChangedPaths: []string{"stackorder.yaml"}})
	require.Error(t, err)
	run := e.storedRun(created.RunID)
	assert.Equal(t, v1.RunPending, run.Status, "the earlier attempt does not fail the run the new one owns")
	assert.Nil(t, run.GraphID)
	assert.Equal(t, 2, run.WorkflowRunAttempt)
}

func TestUncheckedRemovalOfAnEarlierAttemptLeavesTheRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.defaultGraphWithLegacy()
	e.openPull(7, headSHA)
	e.gh.SetContents(repoName, headSHA, legacy+"/main.tf", []byte("terraform {}\n"))
	first := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, first.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	second := withAttempt(first, 2)
	_, err = e.svc.CreateRun(e.ctx, second.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	e.gh.FailNext("GET /repos/{owner}/{repo}/contents/{path...}", http.StatusServiceUnavailable, 100)

	_, err = e.svc.UploadGraph(e.ctx, first.p, created.RunID, v1.GraphUploadRequest{Graph: testGraph(headSHA), ChangedPaths: []string{"stackorder.yaml"}})
	require.Error(t, err)
	run := e.storedRun(created.RunID)
	assert.Equal(t, v1.RunPending, run.Status, "a delayed upload of an earlier attempt does not settle the run the new attempt owns")
	assert.Nil(t, run.GraphID)
}

func TestApplyOfAnEarlierPlanKeepsTheRemovalRefusal(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	head := withoutStack(testGraph(headSHA), vpc)
	head.Edges = append(head.Edges, v1.Edge{From: v1.StackRef(eks), To: v1.StackRef(vpc), Type: v1.EdgeDependsOn})
	changed := []string{vpc + "/main.tf", eks + "/main.tf"}
	earlier, resp, err := e.uploadPlan(7, head, changed...)
	require.NoError(t, err)
	job := e.planJob(7)
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, earlier, a.Key, planResult(a.Key, headSHA, 1))
		require.NoError(t, err)
	}

	e.saveDefaultGraph()
	again := withAttempt(job, 2)
	created, err := e.svc.CreateRun(e.ctx, again.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	_, err = e.svc.UploadGraph(e.ctx, again.p, created.RunID, v1.GraphUploadRequest{Graph: head, ChangedPaths: changed})
	var invalid *principal.InvalidError
	require.ErrorAs(t, err, &invalid)

	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "This pull request removes a stack that a stack left in the graph still depends on")
	assert.Empty(t, e.gh.Dispatches(), "the earlier plan cannot be applied while the commit's removal is refused")
}

func TestServerPlanDoesNotHideALaterRemovalRefusal(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	head := withoutStack(testGraph(headSHA), vpc)
	head.Edges = append(head.Edges, v1.Edge{From: v1.StackRef(eks), To: v1.StackRef(vpc), Type: v1.EdgeDependsOn})
	changed := []string{vpc + "/main.tf", eks + "/main.tf"}
	runID, _, err := e.uploadPlan(7, head, changed...)
	require.NoError(t, err)
	e.comment(7, applier, "stackorder plan stacks/dev/other")
	require.Len(t, e.gh.Dispatches(), 1, "a server plan of a stack the run does not plan")

	e.saveDefaultGraph()
	job := e.planJob(7)
	run := e.storedRun(runID)
	claims := *job.p.Claims
	claims.RunID, claims.RunAttempt = fmt.Sprint(run.WorkflowRunID), fmt.Sprint(run.WorkflowRunAttempt)
	same := principal.Principal{Kind: principal.OIDC, Login: claims.Actor, Claims: &claims}
	_, err = e.svc.UploadGraph(e.ctx, same, runID, v1.GraphUploadRequest{Graph: head, ChangedPaths: changed})
	var invalid *principal.InvalidError
	require.ErrorAs(t, err, &invalid, "the repeated upload of the run records the refusal")
	require.Equal(t, v1.RunFailed, e.storedRun(runID).Status)

	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "This pull request removes a stack that a stack left in the graph still depends on")
	e.comment(7, applier, "stackorder plan "+eks)
	assert.Contains(t, e.lastComment(7), "was refused.** This pull request removes a stack that a stack left in the graph still depends on")
	assert.Len(t, e.gh.Dispatches(), 1, "the newer server plan does not hide the refusal")
}

func TestApplyStartingAsTheRemovalIsRefusedKeepsTheRefusal(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	head := withoutStack(testGraph(headSHA), vpc)
	head.Edges = append(head.Edges, v1.Edge{From: v1.StackRef(eks), To: v1.StackRef(vpc), Type: v1.EdgeDependsOn})
	changed := []string{vpc + "/main.tf", eks + "/main.tf"}
	earlier, resp, err := e.uploadPlan(7, head, changed...)
	require.NoError(t, err)
	job := e.planJob(7)
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, earlier, a.Key, planResult(a.Key, headSHA, 1))
		require.NoError(t, err)
	}
	e.saveDefaultGraph()
	e.gh.BeforeNext("GET /repos/{owner}/{repo}/pulls/{pull_number}/reviews", func() {
		again := withAttempt(job, 2)
		created, err := e.svc.CreateRun(e.ctx, again.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
		if assert.NoError(t, err) {
			_, err = e.svc.UploadGraph(e.ctx, again.p, created.RunID, v1.GraphUploadRequest{Graph: head, ChangedPaths: changed})
			var invalid *principal.InvalidError
			assert.ErrorAs(t, err, &invalid, "the refusal lands after the gate read the plan view")
		}
	})

	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "This pull request removes a stack that a stack left in the graph still depends on")
	assert.Empty(t, e.gh.Dispatches(), "the check under the plan-run lock refuses the apply the gate let through")
}

func TestRemovalRefusalOfAnEarlierAttemptLeavesTheRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.saveDefaultGraph()
	e.openPull(7, headSHA)
	first := e.planJob(7)
	created, err := e.svc.CreateRun(e.ctx, first.p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	_, err = e.svc.CreateRun(e.ctx, withAttempt(first, 2).p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	head := withoutStack(testGraph(headSHA), vpc)
	head.Edges = append(head.Edges, v1.Edge{From: v1.StackRef(eks), To: v1.StackRef(vpc), Type: v1.EdgeDependsOn})

	_, err = e.svc.UploadGraph(e.ctx, first.p, created.RunID, v1.GraphUploadRequest{Graph: head, ChangedPaths: []string{vpc + "/main.tf"}})
	var invalid *principal.InvalidError
	require.ErrorAs(t, err, &invalid, "the earlier attempt is still told why")
	run := e.storedRun(created.RunID)
	assert.Equal(t, v1.RunPending, run.Status, "a delayed upload of an earlier attempt does not fail the run the new attempt owns")
	assert.Nil(t, run.GraphID)
}

func removedKeys(removed []v1.RemovedStack) []string {
	keys := make([]string, 0, len(removed))
	for _, r := range removed {
		keys = append(keys, r.Key)
	}
	return keys
}

func TestRootConfigurationChangeDoesNotRemoveAStackWhosePathIsAFileAtTheHead(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.defaultGraphWithLegacy()
	e.openPull(7, headSHA)
	e.gh.SetContents(repoName, headSHA, legacy, []byte("not a stack\n"))

	_, resp, err := e.uploadPlan(7, testGraph(headSHA), "stackorder.yaml")
	require.NoError(t, err)
	assert.Empty(t, resp.Removed, "a file where the default branch has the stack's directory is not that directory")
}

func TestRootConfigurationChangeThatExcludesAnEditedStackRemovesIt(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.saveDefaultGraph()
	prConfig := baseConfig()
	prConfig.Stacks.Exclude = []string{vpc}
	upload := func(pr int, sha string, head v1.Graph) (string, *v1.ResolveResponse, error) {
		e.openPull(pr, sha)
		e.gh.SetContents(repoName, sha, vpc+"/main.tf", []byte("terraform {}\n"))
		job := e.planJob(pr)
		created, err := e.svc.CreateRun(e.ctx, job.p, v1.CreateRunRequest{Repo: repoName, SHA: sha, BaseSHA: baseSHA, PRNumber: pr, Mode: v1.ModePlan})
		require.NoError(t, err)
		resp, err := e.svc.UploadGraph(e.ctx, job.p, created.RunID, v1.GraphUploadRequest{
			Graph: head, ChangedPaths: []string{"stackorder.yaml", vpc + "/main.tf"}, Config: prConfig,
		})
		return created.RunID, resp, err
	}
	removed := []v1.RemovedStack{{Key: vpc, Path: vpc, State: &v1.StateObject{Bucket: "state", Key: vpc + ".tfstate"}}}

	head := withoutStack(testGraph(headSHA), vpc)
	head.Edges = append(head.Edges, v1.Edge{From: v1.StackRef(eks), To: v1.StackRef(vpc), Type: v1.EdgeDependsOn})
	runID, _, err := upload(7, headSHA, head)
	var invalid *principal.InvalidError
	require.ErrorAs(t, err, &invalid, "planning the edited stack under the default branch's configuration does not hide its removal")
	assert.Contains(t, invalid.Reason, "stack stacks/prod/eks depends_on stack stacks/prod/vpc")
	assert.Equal(t, removed, e.storedRun(runID).Removed)

	_, resp, err := upload(8, newHeadSHA, withoutStack(testGraph(newHeadSHA), vpc))
	require.NoError(t, err)
	assert.Equal(t, removed, resp.Removed)
	assert.Contains(t, e.sticky(8), "**Removed stacks**")
}

func TestRootConfigurationChangeBehindTheDefaultBranchRemovesNothing(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.defaultGraphWithLegacy()
	e.openPull(7, headSHA)

	_, resp, err := e.uploadPlan(7, testGraph(headSHA), "stackorder.yaml")
	require.NoError(t, err)
	assert.Empty(t, resp.Removed, "a stack whose directory the head commit lacks was added to the default branch after the pull request's base")
}

func TestRemovedStackWithoutARecordTakesItsStateFromTheBackend(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.defaultGraphWithLegacy()
	e.openPull(7, headSHA)

	_, resp, err := e.uploadPlan(7, testGraph(headSHA), legacy+"/main.tf")
	require.NoError(t, err)
	assert.Equal(t, []v1.RemovedStack{{Key: legacy, Path: legacy, State: &v1.StateObject{Bucket: "state", Key: legacy + ".tfstate"}}}, resp.Removed)
	assert.Contains(t, e.sticky(7), "`stacks/prod/legacy`: no resource list recorded, state in `s3://state/stacks/prod/legacy.tfstate`.")
}

func TestPullRequestCannotRemoveAStackThatAnotherDependsOn(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.saveDefaultGraph()
	e.openPull(7, headSHA)
	head := withoutStack(testGraph(headSHA), vpc)
	head.Edges = append(head.Edges, v1.Edge{From: v1.StackRef(eks), To: v1.StackRef(vpc), Type: v1.EdgeDependsOn})

	runID, resp, err := e.uploadPlan(7, head, vpc+"/main.tf")
	var invalid *principal.InvalidError
	require.ErrorAs(t, err, &invalid)
	assert.Nil(t, resp)
	assert.Contains(t, invalid.Reason, "stack stacks/prod/eks depends_on stack stacks/prod/vpc")

	run := e.storedRun(runID)
	assert.Equal(t, v1.RunFailed, run.Status)
	assert.Equal(t, []v1.RemovedStack{{Key: vpc, Path: vpc, State: &v1.StateObject{Bucket: "state", Key: vpc + ".tfstate"}}}, run.Removed)
	assert.Empty(t, e.run(runID).Stacks, "nothing is planned")
	resolve := e.check("stackorder/resolve")
	assert.Equal(t, "failure", resolve.Conclusion)
	assert.Contains(t, resolve.Output.Summary, "stack stacks/prod/eks depends_on stack stacks/prod/vpc")
	assert.Contains(t, resolve.Output.Summary, "**Removed stacks**")
	assert.Equal(t, "failure", e.check("stackorder/plan").Conclusion)
	assert.Contains(t, e.sticky(7), "**Removed stacks**")

	e.comment(7, applier, "stackorder plan")
	last := e.lastComment(7)
	assert.Contains(t, last, "was refused.** This pull request removes a stack that a stack left in the graph still depends on: stack stacks/prod/eks depends_on stack stacks/prod/vpc.")
	assert.Empty(t, e.gh.Dispatches(), "a comment cannot plan around the refusal")
}

func TestRemovalRefusalOutranksADependencyCycle(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.saveDefaultGraph()
	e.openPull(7, headSHA)
	const other = "stacks/dev/other"
	head := withoutStack(testGraph(headSHA), vpc)
	head.Edges = append(head.Edges,
		v1.Edge{From: v1.StackRef(eks), To: v1.StackRef(vpc), Type: v1.EdgeDependsOn},
		v1.Edge{From: v1.StackRef(staging), To: v1.StackRef(other), Type: v1.EdgeDependsOn},
		v1.Edge{From: v1.StackRef(other), To: v1.StackRef(staging), Type: v1.EdgeDependsOn})

	runID, resp, err := e.uploadPlan(7, head, vpc+"/main.tf", staging+"/main.tf", other+"/main.tf")
	var invalid *principal.InvalidError
	require.ErrorAs(t, err, &invalid)
	assert.Nil(t, resp)
	assert.Contains(t, invalid.Reason, "stack stacks/prod/eks depends_on stack stacks/prod/vpc")
	assert.Equal(t, v1.RunFailed, e.storedRun(runID).Status)

	e.comment(7, applier, "stackorder plan "+eks)
	assert.Contains(t, e.lastComment(7), "was refused.** This pull request removes a stack that a stack left in the graph still depends on")
	assert.Empty(t, e.gh.Dispatches(), "a named plan cannot get around the refusal behind a cycle")
}

func TestRerunOfAnEarlierPlanKeepsTheRemovalRefusal(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	head := withoutStack(testGraph(headSHA), vpc)
	head.Edges = append(head.Edges, v1.Edge{From: v1.StackRef(eks), To: v1.StackRef(vpc), Type: v1.EdgeDependsOn})
	changed := []string{vpc + "/main.tf", eks + "/main.tf"}
	earlier, resp, err := e.uploadPlan(7, head, changed...)
	require.NoError(t, err, "with no default-branch graph there is nothing to remove")
	require.NotEmpty(t, resp.Affected)
	job := e.planJob(7)
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, earlier, a.Key, planResult(a.Key, headSHA, 1))
		require.NoError(t, err)
	}
	require.Equal(t, v1.RunPlanned, e.storedRun(earlier).Status)

	e.saveDefaultGraph()
	claims := *job.p.Claims
	claims.RunAttempt = "2"
	again := principal.Principal{Kind: principal.OIDC, Login: claims.Actor, Claims: &claims}
	created, err := e.svc.CreateRun(e.ctx, again, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
	require.NoError(t, err)
	require.NotEqual(t, earlier, created.RunID, "the refusal is recorded on a run of its own")
	_, err = e.svc.UploadGraph(e.ctx, again, created.RunID, v1.GraphUploadRequest{Graph: head, ChangedPaths: changed})
	var invalid *principal.InvalidError
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, v1.RunFailed, e.storedRun(created.RunID).Status)

	_, err = e.svc.Rerun(e.ctx, applier, earlier)
	require.ErrorIs(t, err, principal.ErrConflict)
	assert.Contains(t, err.Error(), "stack stacks/prod/eks depends_on stack stacks/prod/vpc")
	assert.Empty(t, e.gh.Dispatches(), "a rerun of the earlier plan cannot get around the refusal")

	for attempt := 3; attempt < 3+51; attempt++ {
		c := claims
		c.RunAttempt = fmt.Sprint(attempt)
		p := principal.Principal{Kind: principal.OIDC, Login: c.Actor, Claims: &c}
		created, err := e.svc.CreateRun(e.ctx, p, v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan})
		require.NoError(t, err)
		_, err = e.svc.ReportResolveFailure(e.ctx, p, created.RunID, v1.ResolveFailureRequest{Error: "git fetch failed"})
		require.NoError(t, err)
	}
	_, err = e.svc.Rerun(e.ctx, applier, earlier)
	require.ErrorIs(t, err, principal.ErrConflict, "more than a page of runs without a graph does not hide the refusal")
	e.comment(7, applier, "stackorder plan "+eks)
	assert.Contains(t, e.lastComment(7), "This pull request removes a stack that a stack left in the graph still depends on")
	assert.Empty(t, e.gh.Dispatches())
}

func TestPullRequestCannotRemoveAStackWhoseStateAnotherReads(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.saveDefaultGraph()
	e.openPull(7, headSHA)

	_, _, err := e.uploadPlan(7, withoutStack(testGraph(headSHA), eks), eks+"/main.tf")
	var invalid *principal.InvalidError
	require.ErrorAs(t, err, &invalid)
	assert.Contains(t, invalid.Reason, "stack stacks/prod/apps reads the state of stack stacks/prod/eks")
	assert.NotContains(t, invalid.Reason, "depends_on", "the removed stack's own depends_on does not count")

	e.openPull(8, newHeadSHA)
	_, _, err = e.uploadPlan(8, withoutStack(testGraph(newHeadSHA), eks), eks+"/main.tf", apps+"/README.md")
	require.ErrorAs(t, err, &invalid, "an unrelated edit in the reader's directory does not lift the refusal")
	assert.Contains(t, invalid.Reason, "stack stacks/prod/apps reads the state of stack stacks/prod/eks")
}

func TestDependsOnAKeyThatNeverExistedStillOnlyWarns(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.saveDefaultGraph()
	e.openPull(7, headSHA)
	head := testGraph(headSHA)
	head.Edges = append(head.Edges, v1.Edge{From: v1.StackRef(apps), To: v1.StackRef("stacks/prod/typo"), Type: v1.EdgeDependsOn})

	_, resp, err := e.uploadPlan(7, head, apps+"/main.tf")
	require.NoError(t, err)
	assert.Contains(t, resp.Warnings, "stack stacks/prod/apps depends_on unknown stack stacks/prod/typo")
	assert.Empty(t, resp.Removed)
}

func TestRemovedStackWithResourcesStaysFlaggedUntilAcknowledged(t *testing.T) {
	e := newEnv(t, baseConfig())
	st := e.defaultGraphWithLegacy()
	e.recordResources(st, 2, nil)
	e.pushWithoutLegacy()

	got := e.stack(legacy)
	require.NotNil(t, got.RemovedAt)
	require.NotNil(t, got.RemovedWithResources)
	assert.True(t, *got.RemovedWithResources)
	assert.Equal(t, 1, e.m.removedWithResources())

	err := e.svc.AcknowledgeRemoval(e.ctx, "mallory", st.ID.String(), v1.AcknowledgeRemovalRequest{})
	require.ErrorIs(t, err, principal.ErrForbidden, "only someone with push permission acknowledges")
	assert.NotNil(t, e.stack(legacy).RemovedWithResources)

	earlier := got.RemovedAt.Add(-time.Hour)
	err = e.svc.AcknowledgeRemoval(e.ctx, applier, st.ID.String(), v1.AcknowledgeRemovalRequest{Reason: "destroyed by hand", RemovedAt: &earlier})
	require.ErrorIs(t, err, principal.ErrConflict, "an acknowledgement of another removal of the stack is refused")
	assert.NotNil(t, e.stack(legacy).RemovedWithResources)
	assert.Empty(t, e.audit("acknowledge_removal"))

	require.NoError(t, e.svc.AcknowledgeRemoval(e.ctx, applier, st.ID.String(), v1.AcknowledgeRemovalRequest{Reason: "destroyed by hand", RemovedAt: got.RemovedAt}))
	assert.Nil(t, e.stack(legacy).RemovedWithResources)
	assert.Equal(t, 0, e.m.removedWithResources())
	entries := e.audit("acknowledge_removal")
	require.Len(t, entries, 1)
	assert.Equal(t, applier, entries[0].Actor)
	assert.Equal(t, repoName+"//"+legacy, entries[0].Target)
	assert.Equal(t, "destroyed by hand", entries[0].Details["reason"])

	require.NoError(t, e.svc.AcknowledgeRemoval(e.ctx, applier, st.ID.String(), v1.AcknowledgeRemovalRequest{}))
	assert.Len(t, e.audit("acknowledge_removal"), 1, "acknowledging again records nothing")

	e.restoreLegacy()
	assert.Nil(t, e.stack(legacy).RemovedWithResources)
}

func TestRemovedStackWithoutResourcesIsNotFlagged(t *testing.T) {
	e := newEnv(t, baseConfig())
	st := e.defaultGraphWithLegacy()
	e.recordResources(st, 0, nil)
	e.pushWithoutLegacy()

	got := e.stack(legacy)
	require.NotNil(t, got.RemovedAt)
	assert.Nil(t, got.RemovedWithResources)
	assert.Equal(t, 0, e.m.removedWithResources())
}
