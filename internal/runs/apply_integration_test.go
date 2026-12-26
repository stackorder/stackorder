//go:build integration

package runs_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/runs"
	"github.com/stackorder/stackorder/internal/store"
	"github.com/stackorder/stackorder/internal/testutil/ghfake"
)

func TestApplyGateLayers(t *testing.T) {
	tests := []struct {
		name     string
		cfg      func(*v1.RepoConfig)
		postPlan func(e *env, job planJob, runID string)
		setup    func(e *env)
		by       string
		want     []string
	}{
		{
			name: "layer 1 names the team",
			cfg:  func(c *v1.RepoConfig) { c.Apply.AllowedTeams = []string{"platform"} },
			want: []string{"**Layer 1, authorization**", "`acme/platform`", "octocat is not an active member"},
		},
		{
			name: "layer 1 reads a stack's narrower teams from the default branch",
			cfg:  func(c *v1.RepoConfig) { c.Apply.AllowedTeams = []string{"platform"} },
			setup: func(e *env) {
				e.gh.SetTeamMembership("acme", "platform", applier, gh.MembershipActive)
				g := testGraph(mainSHA)
				for i := range g.Stacks {
					if g.Stacks[i].Key == vpc {
						g.Stacks[i].Config = &v1.StackConfig{Apply: &v1.StackApplyConfig{AllowedTeams: []string{"acme/platform-prod"}}}
					}
				}
				id, _, err := e.st.SaveGraph(e.ctx, repoID, &g)
				require.NoError(e.t, err)
				_, err = e.st.SetDefaultGraph(e.ctx, repoID, id)
				require.NoError(e.t, err)
			},
			want: []string{"**Layer 1, authorization** (`stacks/prod/vpc`)", "`acme/platform-prod`"},
		},
		{
			name: "layer 1 reads a stack's teams through the Contents API before the first merge",
			cfg:  func(c *v1.RepoConfig) { c.Apply.AllowedTeams = []string{"platform"} },
			setup: func(e *env) {
				e.gh.SetTeamMembership("acme", "platform", applier, gh.MembershipActive)
				e.gh.SetContents(repoName, "main", "stacks/prod/vpc/.stackorder.yaml", []byte("apply:\n  allowed_teams: [acme/platform-prod]\n"))
			},
			want: []string{"**Layer 1, authorization** (`stacks/prod/vpc`)", "`acme/platform-prod`"},
		},
		{
			name: "layer 1 refuses a stack whose default-branch configuration does not render",
			setup: func(e *env) {
				e.gh.SetContents(repoName, "main", "stacks/prod/vpc/.stackorder.yaml",
					[]byte("environment: '{{ if eq .Path \"stacks/prod/vpc\" }}{{ .Nope }}{{ end }}'\n"))
			},
			want: []string{"**Layer 1, authorization** (`stacks/prod/vpc`)", "apply.allowed_teams is unknown", "Nope"},
		},
		{
			name: "layer 2 counts approvals on the head commit",
			cfg:  func(c *v1.RepoConfig) { c.Apply.RequireApprovals = 1 },
			setup: func(e *env) {
				e.gh.SetReviews(repoName, 7, []gh.Review{{User: gh.User{Login: "bob"}, State: gh.ReviewApproved, CommitID: baseSHA}})
			},
			want: []string{"**Layer 2, approvals**", "0 of 1 required approvals on the head commit 3333333"},
		},
		{
			name: "layer 2 counts only approvals from users with write access",
			cfg:  func(c *v1.RepoConfig) { c.Apply.RequireApprovals = 2 },
			setup: func(e *env) {
				e.gh.SetCollaboratorPermission(repoName, "bob", "write")
				e.gh.SetCollaboratorPermission(repoName, "reader", "read")
				e.gh.SetReviews(repoName, 7, []gh.Review{
					{User: gh.User{Login: "bob"}, State: gh.ReviewApproved, CommitID: headSHA},
					{User: gh.User{Login: "reader"}, State: gh.ReviewApproved, CommitID: headSHA},
					{User: gh.User{Login: "passer-by"}, State: gh.ReviewApproved, CommitID: headSHA},
				})
			},
			want: []string{"**Layer 2, approvals**", "1 of 2 required approvals on the head commit 3333333"},
		},
		{
			name: "layer 2 four eyes",
			cfg:  func(c *v1.RepoConfig) { c.Apply.FourEyes = true },
			by:   author,
			want: []string{"**Layer 2, four eyes**", "author opened this pull request"},
		},
		{
			name: "layer 2 mergeability",
			setup: func(e *env) {
				e.gh.SetPull(repoName, gh.PullRequest{Number: 7, State: gh.IssueOpen, HeadSHA: headSHA, BaseSHA: baseSHA,
					User: gh.User{Login: author}, Mergeable: ptr(false), MergeableState: "dirty"})
			},
			want: []string{"**Layer 2, approvals**", "not mergeable"},
		},
		{
			name: "layer 2 refuses a draft pull request",
			setup: func(e *env) {
				e.gh.SetPull(repoName, gh.PullRequest{Number: 7, State: gh.IssueOpen, Draft: true, HeadSHA: headSHA, BaseSHA: baseSHA,
					User: gh.User{Login: author}, Mergeable: ptr(true), MergeableState: "draft"})
			},
			want: []string{"**Layer 2, approvals**", "the pull request is a draft; mark it ready for review before applying"},
		},
		{
			name: "layer 2 refuses a closed pull request",
			setup: func(e *env) {
				e.gh.SetPull(repoName, gh.PullRequest{Number: 7, State: gh.IssueClosed, HeadSHA: headSHA, BaseSHA: baseSHA,
					User: gh.User{Login: author}, Mergeable: ptr(true), MergeableState: "clean"})
			},
			want: []string{"**Layer 2, approvals**", "the pull request is closed"},
		},
		{
			name: "layer 2 refuses a merged pull request",
			setup: func(e *env) {
				e.gh.SetPull(repoName, gh.PullRequest{Number: 7, State: gh.IssueClosed, Merged: true, HeadSHA: headSHA, BaseSHA: baseSHA,
					User: gh.User{Login: author}, MergeableState: "unknown"})
			},
			want: []string{"**Layer 2, approvals**", "the pull request is already merged"},
		},
		{
			name: "layer 2 code owner review",
			cfg:  func(c *v1.RepoConfig) { c.Apply.RequireCodeownerReview = true },
			setup: func(e *env) {
				e.gh.SetContents(repoName, "main", ".github/CODEOWNERS", []byte("/stacks/prod/ @acme/platform-prod\n/stacks/staging/ @carol\n"))
				e.gh.SetTeamMembership("acme", "platform-prod", "dave", gh.MembershipActive)
				for _, login := range []string{"bob", "carol", "dave"} {
					e.gh.SetCollaboratorPermission(repoName, login, "write")
				}
				e.gh.SetReviews(repoName, 7, []gh.Review{
					{User: gh.User{Login: "bob"}, State: gh.ReviewApproved, CommitID: headSHA},
					{User: gh.User{Login: "carol"}, State: gh.ReviewApproved, CommitID: headSHA},
					{User: gh.User{Login: "dave"}, State: gh.ReviewApproved, CommitID: headSHA},
					{User: gh.User{Login: "dave"}, State: gh.ReviewChangesRequested, CommitID: headSHA},
				})
			},
			want: []string{"**Layer 2, code owner review** (`stacks/prod/vpc`)", "@acme/platform-prod", "(`stacks/prod/eks`)"},
		},
		{
			name: "layer 2 code owner review under a catch-all rule",
			cfg:  func(c *v1.RepoConfig) { c.Apply.RequireCodeownerReview = true },
			setup: func(e *env) {
				e.gh.SetContents(repoName, "main", ".github/CODEOWNERS", []byte("* @acme/infra\n"))
			},
			want: []string{"**Layer 2, code owner review** (`stacks/prod/vpc`)", "@acme/infra", "(`stacks/staging/vpc`)"},
		},
		{
			name: "layer 2 code owner review follows the rule of the stack's files",
			cfg:  func(c *v1.RepoConfig) { c.Apply.RequireCodeownerReview = true },
			setup: func(e *env) {
				e.gh.SetContents(repoName, "main", ".github/CODEOWNERS", []byte("/stacks/ @acme/a\n*.tf @acme/b\n"))
				e.gh.SetTeamMembership("acme", "a", "dave", gh.MembershipActive)
				e.gh.SetCollaboratorPermission(repoName, "dave", "write")
				e.gh.SetReviews(repoName, 7, []gh.Review{{User: gh.User{Login: "dave"}, State: gh.ReviewApproved, CommitID: headSHA}})
			},
			want: []string{"**Layer 2, code owner review** (`stacks/prod/vpc`)", "code owner: @acme/b"},
		},
		{
			name: "layer 3 needs a plan of the head commit",
			setup: func(e *env) {
				e.openPull(7, newHeadSHA)
			},
			want: []string{"**Layer 3, plans for the head commit**", "no plan exists for the head commit 4444444"},
		},
		{
			name: "layer 3 refuses a failed plan",
			setup: func(e *env) {
				e.openPull(7, newHeadSHA)
				job, runID, _ := e.startPlan(7, newHeadSHA)
				for _, key := range []string{vpc, staging, eks} {
					_, err := e.svc.RecordResult(e.ctx, job.p, runID, key, planResult(key, newHeadSHA, 1))
					require.NoError(e.t, err)
				}
				_, err := e.svc.RecordResult(e.ctx, job.p, runID, apps, v1.StackResult{Mode: v1.ModePlan, Status: v1.ResultFailure, ExitCode: 1})
				require.NoError(e.t, err)
			},
			want: []string{"**Layer 3, plans for the head commit** (`stacks/prod/apps`)", "the plan did not succeed"},
		},
		{
			name: "layer 3 refuses a head behind the default branch on an applied stack",
			setup: func(e *env) {
				e.gh.SetComparison(repoName, headSHA, mainSHA, gh.Comparison{AheadBy: 2,
					Commits: []gh.ComparisonCommit{{SHA: "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"}, {SHA: "e4f5a6b7c8d90123456789abcdef0123456789ab"}},
					Files: []gh.ComparisonFile{
						{Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"},
						{Filename: "README.md", Status: "modified", SHA: "r1"},
					}})
			},
			want: []string{"**Layer 3, current base** (`stacks/prod/vpc`): the default branch `main` (at 1111111) has 2 commits (a1b2c3d, e4f5a6b) that the head commit 3333333 does not contain, and they change these stacks"},
		},
		{
			name: "layer 3 refuses a head behind the default branch through a local module",
			setup: func(e *env) {
				e.gh.SetComparison(repoName, headSHA, mainSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{
					{Filename: "modules/vpc/main.tf", Status: "modified", SHA: "m1"},
				}})
			},
			want: []string{"**Layer 3, current base** (`stacks/prod/vpc`, `stacks/staging/vpc`): the default branch `main` (at 1111111) has 1 commit that"},
		},
		{
			name: "layer 3 refuses a head behind the default branch on more files than GitHub lists",
			setup: func(e *env) {
				files := make([]gh.ComparisonFile, gh.MaxComparisonFiles)
				for i := range files {
					files[i] = gh.ComparisonFile{Filename: fmt.Sprintf("docs/page-%d.md", i), Status: "modified", SHA: "d1"}
				}
				e.gh.SetComparison(repoName, headSHA, mainSHA, gh.Comparison{AheadBy: 40, Files: files})
			},
			want: []string{"**Layer 3, current base** (", "`stacks/prod/apps`", "`stacks/prod/eks`", "they change more than 299 files, so they may change these stacks"},
		},
		{
			name: "layer 4 refuses a failing policy check",
			postPlan: func(e *env, job planJob, runID string) {
				_, err := e.svc.RecordCheck(e.ctx, job.p, runID, vpc, "policy",
					v1.CheckVerdict{Status: v1.CheckFail, Summary: "public bucket"})
				require.NoError(e.t, err)
				c := e.check(report.PolicyCheckName("policy", vpc))
				assert.Equal(e.t, gh.ConclusionFailure, c.Conclusion)
				_, err = e.svc.RecordCheck(e.ctx, job.p, runID, eks, "cost", v1.CheckVerdict{Status: v1.CheckWarn})
				require.NoError(e.t, err)
			},
			want: []string{"**Layer 4, policy checks** (`stacks/prod/vpc`)", "check `policy` failed: public bucket"},
		},
		{
			name: "layer 5 refuses a stack locked by another pull request",
			setup: func(e *env) {
				other, err := e.st.CreateRun(e.ctx, store.CreateRunParams{RepoID: repoID, SHA: baseSHA, PRNumber: 8, Trigger: v1.TriggerComment, Mode: v1.ModeApply})
				require.NoError(e.t, err)
				st, err := e.st.GetStackByKey(e.ctx, repoID, vpc)
				require.NoError(e.t, err)
				conflicts, err := e.st.TryLockStacks(e.ctx, []uuid.UUID{st.ID}, other.ID, 8, "apply of #8")
				require.NoError(e.t, err)
				require.Empty(e.t, conflicts)
			},
			want: []string{"**Layer 5, locks** (`stacks/prod/vpc`)", "locked by #8"},
		},
		{
			name: "every failure is reported at once",
			cfg: func(c *v1.RepoConfig) {
				c.Apply.AllowedTeams = []string{"platform"}
				c.Apply.RequireApprovals = 2
			},
			want: []string{"**Layer 1, authorization**", "0 of 2 required approvals"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := baseConfig()
			if tt.cfg != nil {
				tt.cfg(cfg)
			}
			e := newEnv(t, cfg)
			var postPlan func(job planJob, runID string)
			if tt.postPlan != nil {
				postPlan = func(job planJob, runID string) { tt.postPlan(e, job, runID) }
			}
			e.plannedGraphWith(7, testGraph(headSHA), postPlan)
			if tt.setup != nil {
				tt.setup(e)
			}
			by := tt.by
			if by == "" {
				by = applier
			}
			cm := e.comment(7, by, "stackorder apply")
			body := e.lastComment(7)
			assert.Contains(t, body, "**`stackorder apply` was refused.** Nothing was dispatched.")
			for _, w := range tt.want {
				assert.Contains(t, body, w)
			}
			assert.Empty(t, e.gh.Dispatches())
			assert.Equal(t, []string{gh.ReactionEyes}, e.gh.Reactions(cm.ID), "no rocket for a refusal")
			for key, pr := range e.locks() {
				assert.NotEqual(t, 7, pr, "a refused apply takes no lock on %s", key)
			}
			rows := e.audit("command")
			require.Len(t, rows, 1)
			assert.Equal(t, false, rows[0].Details["accepted"])
			_, _, cmds := e.m.snapshot()
			assert.Equal(t, 1, cmds["apply:false"])
		})
	}
}

func TestEvaluateApplyGatePasses(t *testing.T) {
	e := newEnv(t, baseConfig())
	runID := e.planned(7, headSHA)
	run, err := e.st.GetRun(e.ctx, uuid.MustParse(runID))
	require.NoError(t, err)
	failures, err := e.svc.EvaluateApplyGate(e.ctx, &run, applier, nil)
	require.NoError(t, err)
	assert.Empty(t, failures)
	failures, err = e.svc.EvaluateApplyGate(e.ctx, &run, "", nil)
	require.NoError(t, err)
	require.Len(t, failures, 1, "an apply nobody requested is not authorized")
	assert.Equal(t, report.LayerAuthorization, failures[0].Layer)
	cfg := baseConfig()
	cfg.Apply.RequireApprovals = 1
	e.setConfig(cfg)
	e.gh.SetCollaboratorPermission(repoName, "maintainer", "maintain")
	e.gh.SetReviews(repoName, 7, []gh.Review{{User: gh.User{Login: "maintainer"}, State: gh.ReviewApproved, CommitID: headSHA}})
	failures, err = e.svc.EvaluateApplyGate(e.ctx, &run, applier, nil)
	require.NoError(t, err)
	assert.Empty(t, failures, "an approval from a maintainer counts")
	failures, err = e.svc.EvaluateApplyGate(e.ctx, &run, applier, []string{vpc, "stacks/none"})
	require.NoError(t, err)
	require.Len(t, failures, 1)
	assert.Equal(t, report.LayerPlans, failures[0].Layer)
	assert.Equal(t, []string{"stacks/none"}, failures[0].Stacks)
}

func TestApplyGateIgnoresDefaultBranchCommitsOnOtherPaths(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.SetComparison(repoName, headSHA, mainSHA, gh.Comparison{AheadBy: 3, Files: []gh.ComparisonFile{
		{Filename: "stacks/dev/other/main.tf", Status: "modified", SHA: "o1"},
		{Filename: "docs/index.md", Status: "modified", SHA: "d1"},
	}})
	e.comment(7, applier, "stackorder apply")
	assert.NotEmpty(t, e.gh.Dispatches(), "a head behind only on stacks it does not apply may apply")
}

func TestApplyGateResolvesDefaultBranchCommitsOverTheDefaultGraphToo(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.setDefaultGraph()
	g := testGraph(headSHA)
	g.Edges = slices.DeleteFunc(g.Edges, func(ed v1.Edge) bool { return ed.From == v1.StackRef(vpc) && ed.Type == v1.EdgeUsesModule })
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlanGraph(7, g, vpc+"/main.tf")
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, 1))
		require.NoError(t, err)
	}
	e.gh.SetComparison(repoName, headSHA, mainSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{
		{Filename: "modules/vpc/main.tf", Status: "modified", SHA: "m1"},
	}})
	e.comment(7, applier, "stackorder apply")
	assert.Empty(t, e.gh.Dispatches(), "the default branch changed a module its stack still uses there")
	assert.Contains(t, e.lastComment(7), "**Layer 3, current base** (`stacks/prod/vpc`): the default branch `main` (at 1111111) has 1 commit")
}

func TestApplyGateIgnoresDependentsOfAStackTheDefaultBranchChanged(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.SetComparison(repoName, headSHA, mainSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{
		{Filename: "stacks/prod/vpc/main.tf", Status: "modified", SHA: "v1"},
	}})
	e.comment(7, applier, "stackorder apply "+eks+" "+apps)
	assert.NotContains(t, e.lastComment(7), "current base", "eks and apps only depend on the changed vpc")
	assert.Contains(t, e.lastComment(7), "**Layer 3, dependency order** (`"+eks+"`): depends on `"+vpc+"`")
}

func TestApplyGateWithoutRequireCurrentBase(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.RequireCurrentBase = ptr(false)
	e := newEnv(t, cfg)
	e.planned(7, headSHA)
	e.gh.SetComparison(repoName, headSHA, mainSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{
		{Filename: "stacks/prod/vpc/main.tf", Status: "modified", SHA: "v1"},
	}})
	e.comment(7, applier, "stackorder apply")
	assert.NotEmpty(t, e.gh.Dispatches(), "apply.require_current_base: false turns the check off")
}

func TestApplyAcrossThreeWaves(t *testing.T) {
	e := newEnv(t, baseConfig())
	planRun := e.planned(7, headSHA)
	planIDs := e.planRunIDs(planRun)
	stickyID := e.gh.Comments(repoName, 7)[0].ID
	stickyPatches := e.patches(stickyID)

	cm := e.comment(7, applier, "stackorder apply")
	assert.Equal(t, []string{gh.ReactionEyes, gh.ReactionRocket}, e.gh.Reactions(cm.ID))
	apply := e.applyRun(7)
	assert.Equal(t, e.via(planRun)[eks], e.via(apply.ID)[eks], "the apply carries the via of its plan")
	assert.Equal(t, []string{vpc}, e.via(apply.ID)[eks])
	assert.Equal(t, v1.RunApplying, apply.Status)
	assert.Equal(t, v1.TriggerComment, apply.Trigger)
	assert.Equal(t, applier, apply.RequestedBy)
	assert.Equal(t, headSHA, apply.SHA)
	assert.Equal(t, 3, apply.Waves)
	assert.Equal(t, map[string]int{vpc: 7, staging: 7, eks: 7, apps: 7}, e.locks())
	thread := e.gh.Comments(repoName, 7)
	require.Len(t, thread, 3, "the sticky, the command and the apply comment")
	assert.True(t, strings.HasPrefix(thread[0].Body, report.Marker))
	assert.Equal(t, cm.ID, thread[1].ID)
	applyComment := e.runComment(7, apply.ID)
	assert.Equal(t, applyComment.ID, thread[2].ID, "the apply comment directly follows the command")
	assert.True(t, strings.HasPrefix(applyComment.Body, report.RunMarker(apply.ID)+"\n### Stackorder apply: applying"), applyComment.Body)
	assert.Contains(t, applyComment.Body, "Requested by octocat. This comment is updated as the apply runs.")
	assert.NotContains(t, applyComment.Body, "<details>")
	stored := e.storedRun(apply.ID).CommentID
	require.NotNil(t, stored)
	assert.Equal(t, applyComment.ID, *stored)
	applyLink := "[Apply comment](https://github.com/acme/infra/pull/7#issuecomment-" + strconv.FormatInt(applyComment.ID, 10) + ")"
	sticky := e.sticky(7)
	assert.Contains(t, sticky, "### Stackorder: planned")
	assert.Contains(t, sticky, "**Applies**")
	assert.Contains(t, sticky, "- [`3333333`](https://github.com/acme/infra/commit/"+headSHA+"): applying, requested by octocat. "+applyLink,
		"the sticky links the apply comment created earlier in the same render")
	assert.NotContains(t, sticky, "Waiting for approval")
	assert.NotContains(t, sticky, "| applied |")
	assert.NotContains(t, sticky, "awaiting approval")

	wave0 := e.gh.Dispatches()
	require.Len(t, wave0, 2, "one dispatch per environment")
	byEnv := map[string]int{}
	for i, d := range wave0 {
		assert.Equal(t, runs.DefaultWorkflowFile, d.Workflow)
		assert.Equal(t, "main", d.Ref)
		assert.Equal(t, apply.ID, d.Inputs["run_id"])
		assert.Equal(t, "apply", d.Inputs["mode"])
		assert.Equal(t, "0", d.Inputs["wave"])
		assert.Equal(t, headSHA, d.Inputs["sha"])
		es := entries(t, d)
		require.Len(t, es, 1)
		byEnv[es[0].Environment] = i
		assert.Equal(t, headSHA, es[0].SHA)
		assert.Equal(t, v1.PlanArtifactName(es[0].Key, headSHA), es[0].Artifact)
		assert.Equal(t, planIDs[es[0].Key], es[0].PlanRunID)
		assert.NotZero(t, es[0].PlanRunID)
		assert.Equal(t, v1.ToolTerraform, es[0].Tool)
	}
	assert.Equal(t, []string{vpc}, entryKeys(entries(t, wave0[byEnv["production"]])))
	assert.Equal(t, []string{staging}, entryKeys(entries(t, wave0[byEnv["staging"]])))
	assert.Equal(t, gh.CheckRunInProgress, e.check(report.CheckApply).Status)
	assert.Equal(t, gh.CheckRunQueued, e.check(report.StackCheckName(report.CheckApply, apps)).Status)

	createdBefore := e.m.createdRuns()
	again := e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "apply run "+apply.ID+" of this pull request is still applying")
	assert.Equal(t, []string{gh.ReactionEyes}, e.gh.Reactions(again.ID), "a refused apply gets no rocket")
	assert.Len(t, e.gh.Dispatches(), 2, "a second apply while one runs dispatches nothing")
	assert.Equal(t, apply.ID, e.applyRun(7).ID)
	assert.Len(t, e.runComments(7), 1, "a refused apply gets no apply comment")
	assert.Equal(t, createdBefore, e.m.createdRuns(), "an apply refused because one is already running rolls back its insert and is not counted")

	prod := wave0[byEnv["production"]]
	bound, err := e.svc.GetRunForPrincipal(e.ctx, e.dispatchJob(prod.RunID, "production"), apply.ID)
	require.NoError(t, err, "the first job of a dispatch binds it")
	assert.Equal(t, apply.ID, bound.ID)
	_, err = e.svc.GetRunForPrincipal(e.ctx, e.dispatchJob(prod.RunID+1000, "production"), apply.ID)
	require.ErrorIs(t, err, principal.ErrForbidden, "a duplicated dispatch's jobs are refused")
	_, err = e.svc.GetRunForPrincipal(e.ctx, e.dispatchJob(prod.RunID, "staging"), apply.ID)
	require.ErrorIs(t, err, principal.ErrForbidden, "the environment claim must match the dispatch")
	_, err = e.svc.RecordResult(e.ctx, e.dispatchJob(prod.RunID, "production"), apply.ID, staging, applyResult(true))
	require.ErrorIs(t, err, principal.ErrForbidden, "a job cannot report a stack of another environment")

	e.gh.SetPendingDeployments(repoName, prod.RunID, []gh.PendingDeployment{{Environment: gh.Environment{Name: "production"}}})
	waiting := gh.WorkflowJob{RunID: prod.RunID, Name: "run / apply (" + vpc + ", " + vpc + ", production, 0)", Status: gh.RunStatusWaiting,
		HTMLURL: "https://github.com/acme/infra/actions/runs/9/job/1"}
	require.NoError(t, e.svc.HandleWorkflowJob(e.ctx, e.gh.WorkflowJobEvent("waiting", repoName, waiting)))
	waitingBody := e.runComment(7, apply.ID).Body
	assert.Contains(t, waitingBody, "**Waiting for approval**")
	assert.Contains(t, waitingBody, "https://github.com/acme/infra/actions/runs/")
	assert.Contains(t, waitingBody, "awaiting approval")
	assert.NotContains(t, e.sticky(7), "Waiting for approval", "pending approvals are shown on the apply comment only")
	assert.Equal(t, v1.StackApplying, stackStatuses(e.run(apply.ID))[vpc])
	e.gh.SetPendingDeployments(repoName, prod.RunID, nil)

	e.reportAll(wave0[byEnv["production"]], nil)
	assert.Len(t, e.gh.Dispatches(), 2, "wave 1 waits for all of wave 0")
	e.reportAll(wave0[byEnv["staging"]], nil)

	wave1 := e.dispatchesFrom(2)
	require.Len(t, wave1, 1)
	assert.Equal(t, "1", wave1[0].Inputs["wave"])
	assert.Equal(t, []string{eks}, entryKeys(entries(t, wave1[0])))
	require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("requested", repoName, gh.WorkflowRun{ID: wave1[0].RunID})))
	d, err := e.st.FindDispatchByWorkflowRun(e.ctx, wave1[0].RunID)
	require.NoError(t, err, "the display title binds the dispatch")
	assert.Equal(t, 1, d.Wave)
	assert.Equal(t, 1, e.run(apply.ID).CurrentWave)

	e.reportAll(wave1[0], nil)
	wave2 := e.dispatchesFrom(3)
	require.Len(t, wave2, 1)
	assert.Equal(t, []string{apps}, entryKeys(entries(t, wave2[0])))
	e.reportAll(wave2[0], nil)
	_, err = e.svc.RecordResult(e.ctx, e.dispatchJob(wave2[0].RunID, "production"), apply.ID, apps, applyResult(true))
	require.NoError(t, err, "a duplicate last result is accepted")
	assert.Len(t, e.gh.Dispatches(), 4)
	e.gh.CompleteWorkflowRun(repoName, wave2[0].RunID, gh.ConclusionSuccess)
	require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("completed", repoName, gh.WorkflowRun{ID: wave2[0].RunID})))
	_, err = e.svc.GetRunForPrincipal(e.ctx, e.dispatchJob(wave2[0].RunID, "production"), apply.ID)
	require.ErrorIs(t, err, principal.ErrForbidden, "a token of a completed workflow run is refused")

	done := e.run(apply.ID)
	assert.Equal(t, v1.RunApplied, done.Status)
	for _, rs := range done.Stacks {
		assert.Equal(t, v1.StackApplied, rs.Status, rs.Key)
	}
	check := e.check(report.CheckApply)
	assert.Equal(t, gh.ConclusionSuccess, check.Conclusion)
	assert.Equal(t, headSHA, check.HeadSHA)
	sticky = e.sticky(7)
	assert.Contains(t, sticky, "### Stackorder: planned", "the sticky keeps the plans once the apply ran")
	assert.Contains(t, sticky, "): applied, requested by octocat. "+applyLink)
	assert.Equal(t, stickyPatches+2, e.patches(stickyID), "the sticky is edited when the apply starts and when it ends")
	require.Len(t, e.runComments(7), 1, "a duplicate last result and the completed workflow run post no second apply comment")
	assert.Contains(t, e.runComment(7, apply.ID).Body, "### Stackorder apply: applied")
	assert.Equal(t, map[string]int{vpc: 7, staging: 7, eks: 7, apps: 7}, e.locks(), "before_merge keeps the locks until the merge")
	body := e.lastComment(7)
	assert.True(t, strings.HasPrefix(body, "**Apply of `3333333` succeeded.** Applied 4 stacks in 3 waves: "), body)
	assert.Contains(t, body, "stay held until this pull request merges")
	assert.Contains(t, body, "Per-stack results are in the [apply comment](https://github.com/acme/infra/pull/7#issuecomment-"+
		strconv.FormatInt(applyComment.ID, 10)+") and the [run details](https://stackorder.test/runs/"+apply.ID+").")
	announced := 0
	for _, c := range e.comments(7) {
		if strings.HasPrefix(c, "**Apply of ") {
			announced++
		}
	}
	assert.Equal(t, 1, announced, "a duplicate last result posts no second reply")

	e.gh.SetRef(repoName, "heads/main", mergeSHA)
	merged := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{
		Number: 7, State: gh.IssueClosed, Merged: true, MergeCommitSHA: mergeSHA, HeadSHA: headSHA, BaseSHA: baseSHA, User: gh.User{Login: author},
	})
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, merged))
	assert.Empty(t, e.locks())
	assert.Contains(t, e.lastComment(7), "Released 4 orchestration locks")
	assert.Len(t, e.audit("unlock"), 4)
	_, id, err := e.st.GetDefaultGraph(e.ctx, repoID)
	require.NoError(t, err, "the merged graph becomes the default-branch graph")
	planStored, err := e.st.GetRun(e.ctx, uuid.MustParse(planRun))
	require.NoError(t, err)
	assert.Equal(t, *planStored.GraphID, id)
	n := len(e.comments(7))
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, merged))
	assert.Len(t, e.comments(7), n, "a redelivered merge changes nothing")
}

func TestApplyRunsTheToolVersionThatMadeEachPlan(t *testing.T) {
	cfg := baseConfig()
	cfg.ToolVersion = "latest"
	e := newEnv(t, cfg)
	e.openPull(7, headSHA)
	job, planRun, resp := e.startPlan(7, headSHA)
	made := map[string]v1.MatrixEntry{
		vpc:     {Tool: v1.ToolTerraform, ToolVersion: "1.9.5"},
		staging: {Tool: v1.ToolTofu, ToolVersion: "1.10.6"},
		eks:     {Tool: v1.ToolTerraform, ToolVersion: "1.9.6"},
	}
	for _, a := range resp.Affected {
		res := planResult(a.Key, headSHA, 1)
		res.Tool, res.ToolVersion = made[a.Key].Tool, made[a.Key].ToolVersion
		_, err := e.svc.RecordResult(e.ctx, job.p, planRun, a.Key, res)
		require.NoError(t, err)
	}
	for _, rs := range e.run(planRun).Stacks {
		assert.Equal(t, made[rs.Key].Tool, rs.Tool, rs.Key)
		assert.Equal(t, made[rs.Key].ToolVersion, rs.ToolVersion, rs.Key)
	}

	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	for _, rs := range e.run(apply.ID).Stacks {
		assert.Equal(t, made[rs.Key].ToolVersion, rs.ToolVersion, "the apply row keeps the version of its plan: %s", rs.Key)
	}
	dispatched := map[string]v1.MatrixEntry{}
	for seen := 0; seen < len(e.gh.Dispatches()); {
		wave := e.dispatchesFrom(seen)
		seen += len(wave)
		for _, d := range wave {
			for _, en := range entries(t, d) {
				dispatched[en.Key] = en
			}
			e.reportAll(d, nil)
		}
	}
	require.Len(t, dispatched, 4)
	for key, want := range made {
		assert.Equal(t, want.Tool, dispatched[key].Tool, key)
		assert.Equal(t, want.ToolVersion, dispatched[key].ToolVersion, "an apply installs the version that made the plan, not the configured one: %s", key)
	}
	assert.Equal(t, v1.ToolTerraform, dispatched[apps].Tool)
	assert.Equal(t, "latest", dispatched[apps].ToolVersion, "a plan that recorded no version keeps the configured one")
	assert.Equal(t, v1.RunApplied, e.run(apply.ID).Status)
}

func TestApplyEnvironmentIsReadFromTheDefaultBranchBeforeTheFirstMerge(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.gh.SetContents(repoName, "main", eks+"/.stackorder.yaml", []byte("depends_on: [stacks/prod/vpc]\nenvironment: prod-eks\n"))
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	envs := map[string]string{}
	for _, rs := range e.applyRun(7).Stacks {
		envs[rs.Key] = rs.Environment
	}
	assert.Equal(t, map[string]string{vpc: "production", staging: "staging", eks: "prod-eks", apps: "production"}, envs,
		"without a default-branch graph the stack's environment override is read at the default branch")
}

func TestConcurrentWorkersOnOneRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	req := v1.CreateRunRequest{Repo: repoName, SHA: headSHA, BaseSHA: baseSHA, PRNumber: 7, Mode: v1.ModePlan}
	ids := make([]string, 4)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() {
			resp, err := e.svc.CreateRun(e.ctx, e.planJob(7).p, req)
			if assert.NoError(t, err) {
				ids[i] = resp.RunID
			}
		})
	}
	wg.Wait()
	for _, id := range ids {
		assert.Equal(t, ids[0], id, "jobs registering one head at once share its run")
	}
	job := e.planJob(7)
	resp, err := e.svc.UploadGraph(e.ctx, job.p, ids[0], v1.GraphUploadRequest{Graph: testGraph(headSHA), ChangedPaths: []string{"modules/vpc/main.tf"}})
	require.NoError(t, err)
	for _, a := range resp.Affected {
		wg.Go(func() {
			_, err := e.svc.RecordResult(e.ctx, job.p, ids[0], a.Key, planResult(a.Key, headSHA, 1))
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	assert.Equal(t, v1.RunPlanned, e.run(ids[0]).Status)
	assert.Len(t, e.checksNamed(report.CheckPlan), 1, "concurrent renders create the roll-up once")

	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	wave0 := e.gh.Dispatches()
	require.Len(t, wave0, 2)
	for _, d := range wave0 {
		for _, en := range entries(t, d) {
			for range 3 {
				wg.Go(func() {
					_, err := e.svc.RecordResult(e.ctx, e.dispatchJob(d.RunID, en.Environment), apply.ID, en.Key, applyResult(true))
					assert.NoError(t, err, "a duplicated post of %s is idempotent", en.Key)
				})
			}
		}
	}
	wg.Wait()
	next := e.dispatchesFrom(2)
	require.Len(t, next, 1, "the last results of a wave arriving together dispatch the next wave once")
	assert.Equal(t, []string{eks}, entryKeys(entries(t, next[0])))
	r := e.run(apply.ID)
	assert.Equal(t, 1, r.CurrentWave)
	assert.Equal(t, v1.RunApplying, r.Status)
	assert.Len(t, e.checksNamed(report.CheckApply), 1)
	assert.Len(t, e.runComments(7), 1, "concurrent renders post the apply comment once")
}

func TestApplyFailureBlocksDependents(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedGraph(7, wideGraph(headSHA))
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	wave1 := e.dispatchesFrom(2)
	require.Len(t, wave1, 1)
	assert.Equal(t, []string{"stacks/prod/cache", eks}, entryKeys(entries(t, wave1[0])))
	e.reportAll(wave1[0], map[string]bool{eks: false})

	assert.Len(t, e.gh.Dispatches(), 3, "wave 2 is never dispatched")
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Equal(t, map[string]v1.StackStatus{
		vpc: v1.StackApplied, staging: v1.StackApplied, "stacks/prod/cache": v1.StackApplied,
		eks: v1.StackFailed, apps: v1.StackBlocked, "stacks/prod/jobs": v1.StackBlocked,
	}, stackStatuses(r))
	for _, rs := range r.Stacks {
		if rs.Status == v1.StackBlocked {
			assert.Equal(t, []string{eks}, rs.BlockedBy)
		}
	}
	assert.Len(t, e.locks(), 6, "a failed before_merge apply keeps its locks")
	body := e.lastComment(7)
	assert.Contains(t, body, "**Apply failed** in wave 1")
	assert.Contains(t, body, "`stacks/prod/eks` (failed)")
	assert.Contains(t, body, "Blocked dependents: `stacks/prod/apps`, `stacks/prod/jobs`")
	assert.Contains(t, body, "stay held")
	failedComment := e.runComment(7, apply.ID)
	assert.Contains(t, body, "Later waves were not dispatched. Per-stack results are in the [apply comment](https://github.com/acme/infra/pull/7#issuecomment-"+
		strconv.FormatInt(failedComment.ID, 10)+").")
	applyBody := failedComment.Body
	assert.Contains(t, applyBody, "### Stackorder apply: failed")
	assert.Contains(t, applyBody, "| blocked |")
	assert.Equal(t, gh.ConclusionFailure, e.check(report.CheckApply).Conclusion)
	blocked := e.check(report.StackCheckName(report.CheckApply, apps))
	assert.Equal(t, gh.ConclusionFailure, blocked.Conclusion)
	assert.Equal(t, "Blocked by stacks/prod/eks", blocked.Output.Title)

	_, err := e.svc.RecordResult(e.ctx, e.dispatchJob(wave1[0].RunID, "production"), apply.ID, eks, applyResult(false))
	require.NoError(t, err, "a duplicate failure is accepted")
	assert.Len(t, e.gh.Dispatches(), 3)
}

func TestApplyCommentIsCreatedOnce(t *testing.T) {
	const commentsRoute = "POST /repos/{owner}/{repo}/issues/{issue_number}/comments"
	t.Run("failed, lost, duplicated and concurrent", func(t *testing.T) {
		e := newEnv(t, baseConfig())
		e.planned(7, headSHA)
		posts := func() int {
			n := 0
			for _, r := range e.gh.Requests() {
				if r.Pattern == commentsRoute {
					n++
				}
			}
			return n
		}
		forget := func(id string) {
			_, err := e.st.Pool().Exec(e.ctx, `UPDATE runs SET comment_id = NULL WHERE id = $1`, id)
			require.NoError(t, err)
		}

		e.gh.FailNext(commentsRoute, http.StatusUnprocessableEntity, 1)
		e.comment(7, applier, "stackorder apply")
		apply := e.applyRun(7)
		assert.Empty(t, e.runComments(7), "GitHub refused the apply comment")
		assert.Nil(t, e.storedRun(apply.ID).CommentID)

		var prod ghfake.Dispatch
		for _, d := range e.gh.Dispatches() {
			if entries(t, d)[0].Environment == "production" {
				prod = d
			}
		}
		_, err := e.svc.GetRunForPrincipal(e.ctx, e.dispatchJob(prod.RunID, "production"), apply.ID)
		require.NoError(t, err)
		jobs := 0
		jobEvent := func() *gh.WorkflowJobEvent {
			jobs++
			return e.gh.WorkflowJobEvent("in_progress", repoName, gh.WorkflowJob{
				RunID: prod.RunID, Name: "run / apply (" + vpc + ", " + vpc + ", production, 0)", Status: gh.RunStatusInProgress,
				HTMLURL: "https://github.com/acme/infra/actions/runs/9/job/" + itoa(jobs),
			})
		}

		require.NoError(t, e.svc.HandleWorkflowJob(e.ctx, jobEvent()))
		first := e.runComment(7, apply.ID)
		stored := e.storedRun(apply.ID).CommentID
		require.NotNil(t, stored, "the next render posts the comment")
		assert.Equal(t, first.ID, *stored)
		posted := posts()

		forget(apply.ID)
		require.NoError(t, e.svc.HandleWorkflowJob(e.ctx, jobEvent()))
		require.Len(t, e.runComments(7), 1)
		assert.Equal(t, first.ID, *e.storedRun(apply.ID).CommentID, "a lost id is found again by the marker")
		assert.Equal(t, posted, posts(), "nothing is posted again")

		c, err := e.app.Client(e.ctx, instID)
		require.NoError(t, err)
		dup, err := c.CreateIssueComment(e.ctx, repoName, 7, report.RunMarker(apply.ID)+"\n### Stackorder apply: applying")
		require.NoError(t, err)
		forget(apply.ID)
		require.NoError(t, e.svc.HandleWorkflowJob(e.ctx, jobEvent()))
		marked := e.runComments(7)
		require.Len(t, marked, 1, "the later duplicate is deleted")
		assert.Equal(t, first.ID, marked[0].ID, "the oldest comment is kept")
		assert.NotEqual(t, dup.ID, marked[0].ID)
		assert.Equal(t, first.ID, *e.storedRun(apply.ID).CommentID)

		forget(apply.ID)
		e.gh.DeleteComment(repoName, first.ID)
		events := make([]*gh.WorkflowJobEvent, 8)
		for i := range events {
			events[i] = jobEvent()
		}
		posted = posts()
		var wg sync.WaitGroup
		for _, ev := range events {
			wg.Go(func() { assert.NoError(t, e.svc.HandleWorkflowJob(e.ctx, ev)) })
		}
		wg.Wait()
		marked = e.runComments(7)
		require.Len(t, marked, 1, "concurrent renders post one comment")
		assert.NotEqual(t, first.ID, marked[0].ID)
		assert.Equal(t, marked[0].ID, *e.storedRun(apply.ID).CommentID)
		assert.Equal(t, posted+1, posts(), "concurrent renders post once")
		assert.Greater(t, e.patches(marked[0].ID), 1, "the other renders edit the comment")
	})
	t.Run("redelivered command", func(t *testing.T) {
		e := newEnv(t, baseConfig())
		e.planned(7, headSHA)
		ev := e.gh.IssueCommentEvent(repoName, 7, "stackorder apply", applier)
		require.NoError(t, e.svc.HandleIssueComment(e.ctx, ev))
		require.NoError(t, e.svc.HandleIssueComment(e.ctx, ev))
		applies, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModeApply})
		require.NoError(t, err)
		require.Len(t, applies, 1)
		assert.Len(t, e.runComments(7), 1)
	})
}

func TestDeletedApplyCommentIsPostedAgain(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	deleted := e.runComment(7, apply.ID).ID
	e.gh.DeleteComment(repoName, deleted)

	wave0 := e.gh.Dispatches()
	require.Len(t, wave0, 2)
	e.reportAll(wave0[0], nil)
	reposted := e.runComments(7)
	require.Len(t, reposted, 1, "a deleted comment of a live apply is posted again")
	assert.NotEqual(t, deleted, reposted[0].ID)
	stored := e.storedRun(apply.ID).CommentID
	require.NotNil(t, stored)
	assert.Equal(t, reposted[0].ID, *stored, "the run tracks the new comment, not a suppressing zero")

	reported := map[int64]bool{wave0[0].RunID: true}
	for progressed := true; progressed; {
		progressed = false
		for _, d := range e.gh.Dispatches() {
			if !reported[d.RunID] {
				reported[d.RunID] = true
				e.reportAll(d, nil)
				progressed = true
			}
		}
	}
	assert.Equal(t, v1.RunApplied, e.run(apply.ID).Status)
	final := e.runComments(7)
	require.Len(t, final, 1, "the apply comment persists through completion")
	reply := e.lastComment(7)
	assert.Contains(t, reply, "**Apply of `3333333` succeeded.**")
	assert.Contains(t, reply, "Per-stack results are in the [apply comment](https://github.com/acme/infra/pull/7#issuecomment-"+
		strconv.FormatInt(final[0].ID, 10)+")")
}

func TestApplyCheckRunIsRecreatedWhenEditIsRefused(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	first := e.check(report.CheckApply)

	var prod ghfake.Dispatch
	for _, d := range e.gh.Dispatches() {
		if entries(t, d)[0].Environment == "production" {
			prod = d
		}
	}
	_, err := e.svc.GetRunForPrincipal(e.ctx, e.dispatchJob(prod.RunID, "production"), apply.ID)
	require.NoError(t, err)
	jobEvent := func() *gh.WorkflowJobEvent {
		return e.gh.WorkflowJobEvent("in_progress", repoName, gh.WorkflowJob{
			RunID: prod.RunID, Name: "run / apply (" + vpc + ", " + vpc + ", production, 0)", Status: gh.RunStatusInProgress,
			HTMLURL: "https://github.com/acme/infra/actions/runs/9/job/1",
		})
	}

	e.gh.FailNext("PATCH /repos/{owner}/{repo}/check-runs/{check_run_id}", http.StatusForbidden, 50)
	require.NoError(t, e.svc.HandleWorkflowJob(e.ctx, jobEvent()))
	applies := e.checksNamed(report.CheckApply)
	require.Len(t, applies, 2, "a refused check run update creates a new check run")
	recreated := e.storedRun(apply.ID).CheckRuns[report.CheckApply]
	assert.NotEqual(t, first.ID, recreated)
	assert.Equal(t, applies[1].ID, recreated, "the run tracks the new check run")
	assert.Equal(t, gh.CheckRunInProgress, applies[1].Status)
}

func TestApplyCommentIsRecreatedWhenCommentIdIsZero(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	e.gh.DeleteComment(repoName, e.runComment(7, apply.ID).ID)
	_, err := e.st.Pool().Exec(e.ctx, `UPDATE runs SET comment_id = 0 WHERE id = $1`, apply.ID)
	require.NoError(t, err)

	wave0 := e.gh.Dispatches()
	require.NotEmpty(t, wave0)
	e.reportAll(wave0[0], nil)

	reposted := e.runComments(7)
	require.Len(t, reposted, 1, "a stored zero no longer suppresses a live apply's comment")
	stored := e.storedRun(apply.ID).CommentID
	require.NotNil(t, stored)
	assert.Equal(t, reposted[0].ID, *stored)
}

func TestStickyListsEveryApplyOfThePullRequest(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	first := e.applyRun(7)
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, map[string]bool{vpc: false})
	}
	require.Equal(t, v1.RunFailed, e.run(first.ID).Status)

	e.comment(7, applier, "stackorder apply")
	second := e.applyRun(7)
	require.NotEqual(t, first.ID, second.ID, "a failed apply can be applied again")
	require.Len(t, e.runComments(7), 2)
	firstComment, secondComment := e.runComment(7, first.ID), e.runComment(7, second.ID)
	link := func(c gh.Comment) string {
		return "[Apply comment](https://github.com/acme/infra/pull/7#issuecomment-" + strconv.FormatInt(c.ID, 10) + ")"
	}
	sticky := e.sticky(7)
	newer := strings.Index(sticky, "): applying, requested by octocat. "+link(secondComment))
	older := strings.Index(sticky, "): failed, requested by octocat. "+link(firstComment))
	require.GreaterOrEqual(t, newer, 0, sticky)
	require.GreaterOrEqual(t, older, 0, sticky)
	assert.Less(t, newer, older, "the newest apply is listed first")

	firstPatches := e.patches(firstComment.ID)
	e.openPull(7, newHeadSHA)
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, e.gh.PullRequestEvent("synchronize", repoName, gh.PullRequest{
		Number: 7, State: gh.IssueOpen, HeadSHA: newHeadSHA, BaseSHA: baseSHA, User: gh.User{Login: author}, Mergeable: ptr(true),
	})))
	e.planned(7, newHeadSHA)
	sticky = e.sticky(7)
	assert.Contains(t, sticky, "### Stackorder: planned")
	assert.Contains(t, sticky, "**Commit:** [`4444444`]", "the sticky shows the plan of the new head")
	assert.Contains(t, sticky, "- [`3333333`](https://github.com/acme/infra/commit/"+headSHA+"): applying, requested by octocat. "+link(secondComment))
	assert.Contains(t, sticky, "- [`3333333`](https://github.com/acme/infra/commit/"+headSHA+"): failed, requested by octocat. "+link(firstComment))
	assert.Equal(t, firstComment.Body, e.runComment(7, first.ID).Body, "a push leaves the comment of a finished apply alone")
	assert.Equal(t, firstPatches, e.patches(firstComment.ID))
}

func TestStickyFollowsAnApplyOnceItsPlansAreSuperseded(t *testing.T) {
	e := newEnv(t, baseConfig())
	plan := e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply "+staging)
	apply := e.applyRun(7)
	ds := e.gh.Dispatches()
	require.Len(t, ds, 1)
	require.Contains(t, e.sticky(7), "): applying, requested by octocat. ")

	e.openPull(7, newHeadSHA)
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, e.gh.PullRequestEvent("synchronize", repoName, gh.PullRequest{
		Number: 7, State: gh.IssueOpen, HeadSHA: newHeadSHA, BaseSHA: baseSHA, User: gh.User{Login: author}, Mergeable: ptr(true),
	})))
	require.Equal(t, v1.RunSuperseded, e.run(plan).Status)
	e.reportAll(ds[0], nil)
	require.Equal(t, v1.RunApplied, e.run(apply.ID).Status)

	sticky := e.sticky(7)
	assert.Contains(t, sticky, "### Stackorder: superseded", "the sticky shows the superseded plan until the new head registers one")
	assert.Contains(t, sticky, "Superseded: `3333333` is no longer the head of this pull request")
	assert.Contains(t, sticky, "- [`3333333`](https://github.com/acme/infra/commit/"+headSHA+"): applied, requested by octocat. ")
}

func TestStickyCountsEveryApplyOfThePullRequest(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	_, err := e.st.Pool().Exec(e.ctx, `INSERT INTO runs (repo_id, sha, base_sha, pr_number, trigger, mode, status, requested_by)
		SELECT $1, $2, $3, 7, 'comment', 'apply', 'failed', $4 FROM generate_series(1, 501)`, repoID, headSHA, baseSHA, applier)
	require.NoError(t, err)
	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.sticky(7), "- … and 482 more\n", "the list counts all 502 applies past the first page")
}

func TestApplyCommentOfASubset(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply "+staging)
	apply := e.applyRun(7)
	ds := e.gh.Dispatches()
	require.Len(t, ds, 1)
	e.reportAll(ds[0], nil)
	require.Equal(t, v1.RunApplied, e.run(apply.ID).Status)
	body := e.runComment(7, apply.ID).Body
	assert.Contains(t, body, "### Stackorder apply: applied")
	assert.Contains(t, body, "Applied 1 stack in 1 wave, skipped 3 not in the requested subset")
	for _, key := range []string{vpc, eks, apps} {
		assert.Regexp(t, "\\| `"+key+"` \\|.*\\| skipped \\|", body, key)
	}
	assert.Regexp(t, "\\| `"+staging+"` \\|.*\\| applied \\|", body)
}

func (e *env) applyThrough(pr int, body string) v1.Run {
	e.t.Helper()
	from := len(e.gh.Dispatches())
	e.comment(pr, applier, body)
	apply := e.applyRun(pr)
	for i := from; i < len(e.gh.Dispatches()); i++ {
		e.reportAll(e.gh.Dispatches()[i], nil)
	}
	done := e.run(apply.ID)
	require.Equal(e.t, v1.RunApplied, done.Status)
	return done
}

func TestSubsetApplyWaitsForTheAffectedStacksItDependsOn(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)

	e.comment(7, applier, "stackorder apply "+apps)
	assert.Empty(t, e.gh.Dispatches())
	assert.Contains(t, e.lastComment(7), "**Layer 3, dependency order** (`"+apps+"`): depends on `"+eks+"`, `"+vpc+"`, "+
		"which this pull request affects and which are not applied at 3333333; name them in the same comment or apply them first")

	e.comment(7, applier, "stackorder apply "+vpc)
	failed := e.applyRun(7)
	e.reportAll(e.gh.Dispatches()[0], map[string]bool{vpc: false})
	require.Equal(t, v1.RunFailed, e.run(failed.ID).Status)
	e.comment(7, applier, "stackorder apply "+eks)
	assert.Equal(t, failed.ID, e.applyRun(7).ID, "a failed apply of the stack it depends on keeps it waiting")
	assert.Contains(t, e.lastComment(7), "**Layer 3, dependency order** (`"+eks+"`): depends on `"+vpc+"`, "+
		"which this pull request affects and which is not applied at 3333333; name it in the same comment or apply it first")

	e.applyThrough(7, "stackorder apply "+vpc)
	done := e.applyThrough(7, "stackorder apply "+eks)
	assert.Equal(t, v1.StackApplied, stackStatuses(done)[eks], "a stack is applied once the stacks it depends on are")
	done = e.applyThrough(7, "stackorder apply "+apps)
	assert.Equal(t, v1.StackApplied, stackStatuses(done)[apps])
}

func TestSubsetApplyRechecksTheStacksItDependsOnOnceItHoldsTheApplyLock(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.applyThrough(7, "stackorder apply "+vpc)

	var retry v1.Run
	e.gh.BeforeNext(compareRoute, func() {
		from := len(e.gh.Dispatches())
		e.comment(7, applier, "stackorder apply "+vpc)
		retry = e.applyRun(7)
		e.reportAll(e.gh.Dispatches()[from], map[string]bool{vpc: false})
	})
	from := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder apply "+eks)
	require.Equal(t, v1.RunFailed, e.run(retry.ID).Status, "the retry of vpc failed while the apply of eks passed the gate")
	assert.Equal(t, retry.ID, e.applyRun(7).ID, "the failed retry of vpc keeps eks waiting")
	assert.Len(t, e.dispatchesFrom(from), 1, "only the retry of vpc is dispatched")
	assert.Contains(t, e.lastComment(7), "**Layer 3, dependency order** (`"+eks+"`): depends on `"+vpc+"`, "+
		"which this pull request affects and which is not applied at 3333333; name it in the same comment or apply it first")
}

func TestSubsetApplyPassesThroughAStackWithNothingToApply(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlan(7, headSHA)
	for _, a := range resp.Affected {
		adds := 1
		if a.Key == eks {
			adds = 0
		}
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, adds))
		require.NoError(t, err)
	}

	e.comment(7, applier, "stackorder apply "+vpc+" "+apps)
	apply := e.applyRun(7)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackPlanned, staging: v1.StackSkipped, eks: v1.StackSkipped, apps: v1.StackPlanned},
		stackStatuses(apply), "a predecessor whose plan is a no-op does not hold the stack back")
	waves := map[string]int{}
	for _, rs := range apply.Stacks {
		waves[rs.Key] = rs.Wave
	}
	assert.Equal(t, 0, waves[vpc])
	assert.Equal(t, 1, waves[apps], "the stacks are still ordered through the no-op stack between them")
}

func TestSubsetApplyTrustsANoopPlanMadeAfterTheStackItDependsOnApplied(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.plannedWithVPCOutputs(7, 1, map[string]int{eks: 0})
	e.applyVPCWithOutputs(7)

	from := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder apply "+apps)
	assert.Empty(t, e.dispatchesFrom(from), "the no-op plan of eks predates the new outputs of vpc")
	assert.Contains(t, e.lastComment(7), "**Layer 3, dependency order** (`"+apps+"`): depends on `"+eks+"`, "+
		"which this pull request affects and which is not applied at 3333333; name it in the same comment or apply it first")

	e.planAgain(7, eks, 0)

	done := e.applyThrough(7, "stackorder apply "+apps)
	assert.Equal(t, v1.StackApplied, stackStatuses(done)[apps], "a no-op plan of eks made after vpc applied lets apps through")
}

func TestApplyCheckWaitsForEveryAffectedStackAcrossSubsets(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)

	first := e.applyThrough(7, "stackorder apply "+vpc)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, staging: v1.StackSkipped, eks: v1.StackSkipped, apps: v1.StackSkipped}, stackStatuses(first))
	check := e.check(report.CheckApply)
	assert.Equal(t, gh.ConclusionActionRequired, check.Conclusion)
	assert.Equal(t, "Applied 1 of 4 stacks; 3 not applied: "+staging+", "+eks+", "+apps, check.Output.Title)
	assert.Contains(t, check.Output.Summary, "Comment `stackorder apply "+staging+" "+eks+" "+apps+"`")
	assert.Contains(t, e.runComment(7, first.ID).Body, "Applied 1 stack in 1 wave, skipped 3 not in the requested subset",
		"the run comment keeps the result of its own subset")

	second := e.applyThrough(7, "stackorder apply "+staging+" "+eks)
	assert.Equal(t, v1.StackSkipped, stackStatuses(second)[vpc], "the second subset skips the stack the first applied")
	check = e.check(report.CheckApply)
	assert.Equal(t, gh.ConclusionActionRequired, check.Conclusion)
	assert.Equal(t, "Applied 3 of 4 stacks; 1 not applied: "+apps, check.Output.Title, "a stack applied by an earlier subset counts as applied")

	rest := e.applyThrough(7, "stackorder apply")
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackSkipped, staging: v1.StackSkipped, eks: v1.StackSkipped, apps: v1.StackApplied}, stackStatuses(rest),
		"a bare apply after subsets applies only the stacks not applied yet")
	check = e.check(report.CheckApply)
	assert.Equal(t, gh.ConclusionSuccess, check.Conclusion)
	assert.Equal(t, headSHA, check.HeadSHA)
	assert.Equal(t, "Applied 4 stacks: 4 added, 0 changed, 0 destroyed", check.Output.Title)
	assert.Contains(t, check.Output.Summary, "4 stacks in 3 waves.", "the roll-up counts the waves of the plan, not of the last subset")
	assert.Regexp(t, "\\| 2 \\| `"+apps+"`", check.Output.Text, "each stack keeps its wave in the plan")

	again := e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "Every stack planned at 3333333 is already applied, so there is nothing to apply.")
	assert.Equal(t, []string{gh.ReactionEyes}, e.gh.Reactions(again.ID))
	assert.Equal(t, rest.ID, e.applyRun(7).ID, "a bare apply with nothing left starts no run")
}

func TestBareApplyKeepsAStackWithNothingToApplyThatNoApplyCovered(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlan(7, headSHA)
	for _, a := range resp.Affected {
		adds := 1
		if a.Key == eks {
			adds = 0
		}
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, adds))
		require.NoError(t, err)
	}
	e.applyThrough(7, "stackorder apply "+vpc)
	rest := e.applyThrough(7, "stackorder apply")
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackSkipped, staging: v1.StackApplied, eks: v1.StackNoop, apps: v1.StackApplied}, stackStatuses(rest),
		"the bare apply still records and locks the no-op stack, as a full apply does")
	assert.Equal(t, gh.ConclusionSuccess, e.check(report.CheckApply).Conclusion)
}

func TestApplyCheckWaitsForAnApplyToRecordAStackWithNothingToApply(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlan(7, headSHA)
	for _, a := range resp.Affected {
		if a.Key != eks {
			_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, 1))
			require.NoError(t, err)
		}
	}
	e.comment(7, applier, "stackorder apply "+vpc+" "+staging+" "+apps)
	assert.Empty(t, e.gh.Dispatches(), "a stack still planning holds back the stacks after it")
	assert.Contains(t, e.lastComment(7), "**Layer 3, dependency order** (`"+apps+"`): depends on `"+eks+"`")
	e.applyThrough(7, "stackorder apply "+vpc+" "+staging)
	require.Equal(t, gh.ConclusionActionRequired, e.check(report.CheckApply).Conclusion)

	_, err := e.svc.RecordResult(e.ctx, job.p, runID, eks, planResult(eks, headSHA, 0))
	require.NoError(t, err)
	e.applyThrough(7, "stackorder apply "+apps)
	check := e.check(report.CheckApply)
	assert.Equal(t, gh.ConclusionActionRequired, check.Conclusion, "an empty plan is not a no-op result until an apply records it")
	assert.Equal(t, "Applied 3 of 4 stacks; 1 not applied: "+eks, check.Output.Title)

	rest := e.applyThrough(7, "stackorder apply")
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackSkipped, staging: v1.StackSkipped, eks: v1.StackNoop, apps: v1.StackSkipped}, stackStatuses(rest))
	check = e.check(report.CheckApply)
	assert.Equal(t, gh.ConclusionSuccess, check.Conclusion)
	assert.Equal(t, "Applied 4 stacks: 3 added, 0 changed, 0 destroyed", check.Output.Title)
}

func TestApplyCheckWaitsForAStackWithNothingToApplyThatTheGateRefuses(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlan(7, headSHA)
	_, err := e.svc.RecordCheck(e.ctx, job.p, runID, eks, "policy", v1.CheckVerdict{Status: v1.CheckFail, Summary: "public bucket"})
	require.NoError(t, err)
	for _, a := range resp.Affected {
		adds := 1
		if a.Key == eks {
			adds = 0
		}
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, adds))
		require.NoError(t, err)
	}
	subset := e.applyThrough(7, "stackorder apply "+vpc+" "+staging+" "+apps)

	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "check `policy` failed: public bucket")
	assert.Equal(t, subset.ID, e.applyRun(7).ID, "the gate refuses the stack's apply")
	check := e.check(report.CheckApply)
	assert.Equal(t, gh.ConclusionActionRequired, check.Conclusion, "a stack the gate refuses is not credited as a no-op")
	assert.Equal(t, "Applied 3 of 4 stacks; 1 not applied: "+eks, check.Output.Title)
}

func TestApplyCheckCountsAFailedStackUntilItIsAppliedAgain(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply "+vpc+" "+staging)
	ds := e.gh.Dispatches()
	for _, d := range ds {
		e.reportAll(d, map[string]bool{staging: false})
	}
	check := e.check(report.CheckApply)
	assert.Equal(t, gh.ConclusionFailure, check.Conclusion)
	assert.Equal(t, "1 failed", check.Output.Title)

	e.applyThrough(7, "stackorder apply "+staging+" "+eks+" "+apps)
	check = e.check(report.CheckApply)
	assert.Equal(t, gh.ConclusionSuccess, check.Conclusion, "a later apply of the failed stack replaces its failure")
}

func TestApplyCheckWaitsForAStackWithoutASuccessfulPlan(t *testing.T) {
	for _, tt := range []struct {
		name string
		eks  *v1.StackResult
	}{
		{name: "still planning"},
		{name: "plan failed", eks: &v1.StackResult{Mode: v1.ModePlan, Status: v1.ResultFailure, ExitCode: 1, ErrorText: "Error: boom", DurationMS: 1500}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, baseConfig())
			e.openPull(7, headSHA)
			job, runID, resp := e.startPlan(7, headSHA)
			for _, a := range resp.Affected {
				res := planResult(a.Key, headSHA, 1)
				if a.Key == eks {
					if tt.eks == nil {
						continue
					}
					res = *tt.eks
				}
				_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, res)
				require.NoError(t, err)
			}
			e.applyThrough(7, "stackorder apply "+vpc+" "+staging)
			check := e.check(report.CheckApply)
			assert.Equal(t, gh.ConclusionActionRequired, check.Conclusion)
			assert.True(t, strings.HasPrefix(check.Output.Title, "Applied 2 of 4 stacks; 2 not applied: "), check.Output.Title)
			assert.Contains(t, check.Output.Title, eks, "a stack without a successful plan is not applied")
		})
	}
}

func TestApplyCheckReopensWhenANoopStackIsReplannedWithChanges(t *testing.T) {
	e := newEnv(t, baseConfig())
	replan := func(adds int) {
		t.Helper()
		e.clock.Advance(time.Minute)
		from := len(e.gh.Dispatches())
		e.comment(7, applier, "stackorder plan "+eks)
		ds := e.gh.Dispatches()
		require.Len(t, ds, from+1)
		d := ds[from]
		require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("requested", repoName, gh.WorkflowRun{ID: d.RunID})))
		_, err := e.svc.RecordResult(e.ctx, e.dispatchJob(d.RunID, v1.DefaultEnvironment), d.Inputs["run_id"], eks, planResult(eks, headSHA, adds))
		require.NoError(t, err)
		e.succeedJobs(d)
	}
	e.planned(7, headSHA)
	first := e.applyThrough(7, "stackorder apply")
	require.Equal(t, v1.StackApplied, stackStatuses(first)[eks])

	replan(0)
	noop := e.applyThrough(7, "stackorder apply "+eks)
	require.Equal(t, v1.StackNoop, stackStatuses(noop)[eks])
	require.Equal(t, gh.ConclusionSuccess, e.check(report.CheckApply).Conclusion)

	replan(2)
	check := e.check(report.CheckApply)
	assert.Equal(t, gh.ConclusionActionRequired, check.Conclusion, "the newest no-op no longer matches the plan, and the earlier apply does not stand in for it")
	assert.Equal(t, "Applied 3 of 4 stacks; 1 not applied: "+eks, check.Output.Title)

	rest := e.applyThrough(7, "stackorder apply")
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackSkipped, staging: v1.StackSkipped, eks: v1.StackApplied, apps: v1.StackSkipped}, stackStatuses(rest),
		"a bare apply applies the stack whose plan now has changes")
	assert.Equal(t, gh.ConclusionSuccess, e.check(report.CheckApply).Conclusion)
}

func TestUndispatchedReapplyNamesItsStacksToRetry(t *testing.T) {
	for _, tt := range []struct {
		name string
		cmd  string
	}{
		{name: "subset", cmd: "stackorder apply " + vpc},
		{name: "every affected stack", cmd: "stackorder apply " + vpc + " " + staging + " " + eks + " " + apps},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, baseConfig())
			e.planned(7, headSHA)
			e.applyThrough(7, "stackorder apply")
			e.gh.FailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusUnprocessableEntity, 1)
			e.comment(7, applier, tt.cmd)
			failed := e.applyRun(7)
			require.Equal(t, v1.RunFailed, failed.Status)
			assert.Contains(t, e.lastComment(7), "then comment `"+tt.cmd+"` again.", "a bare apply would find every stack applied")

			e.comment(7, applier, "stackorder apply")
			assert.Contains(t, e.lastComment(7), "is already applied, so there is nothing to apply. Name a stack to apply it again.")
			again := e.applyThrough(7, tt.cmd)
			assert.Equal(t, v1.StackApplied, stackStatuses(again)[vpc])
		})
	}
}

func TestApplyUndispatchedInALaterWaveNamesOnlyItsUnappliedStacksToRetry(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	from := len(e.gh.Dispatches())
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	wave0 := e.dispatchesFrom(from)
	require.NotEmpty(t, wave0)
	e.gh.FailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusUnprocessableEntity, 1)
	for _, d := range wave0 {
		e.reportAll(d, nil)
	}

	r := e.run(apply.ID)
	require.Equal(t, v1.RunFailed, r.Status)
	require.Equal(t, v1.StackApplied, stackStatuses(r)[vpc])
	assert.Contains(t, e.lastComment(7), "then comment `stackorder apply "+eks+" "+apps+"` again.", "the stacks of wave 0 are already applied")
}

func TestUndispatchedApplyOfAKeyTheParserWouldSplitSuggestsABareRetry(t *testing.T) {
	e := newEnv(t, baseConfig())
	g := testGraph(headSHA)
	g.Stacks = append(g.Stacks, v1.Stack{Key: "stacks/prod/a,b", Path: "stacks/prod/a,b"})
	g.Edges = append(g.Edges, v1.Edge{From: v1.StackRef("stacks/prod/a,b"), To: v1.ModuleRef("acme/infra//modules/vpc"), Type: v1.EdgeUsesModule, Meta: map[string]string{"ref": "", "source": "../../modules/vpc"}})
	e.plannedGraph(7, g)
	e.gh.FailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusUnprocessableEntity, 1)
	e.comment(7, applier, "stackorder apply")
	failed := e.applyRun(7)
	require.Equal(t, v1.RunFailed, failed.Status)
	require.Contains(t, stackStatuses(failed), "stacks/prod/a,b")
	assert.Contains(t, e.lastComment(7), "then comment `stackorder apply` again.")
}

func TestApplyOfOnlyNoopStacksPostsNoApplyComment(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlan(7, headSHA)
	for _, a := range resp.Affected {
		adds := 1
		if a.Key == eks {
			adds = 0
		}
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, adds))
		require.NoError(t, err)
	}
	e.applyThrough(7, "stackorder apply "+vpc)
	dispatched, posted := len(e.gh.Dispatches()), len(e.runComments(7))
	e.comment(7, applier, "stackorder apply "+eks)
	apply := e.applyRun(7)
	assert.Equal(t, v1.RunApplied, apply.Status, "a run of no-op stacks finishes before its first render")
	assert.Empty(t, e.dispatchesFrom(dispatched))
	assert.Contains(t, e.lastComment(7), "**Apply of `3333333` succeeded.**")
	assert.Len(t, e.runComments(7), posted)
	stored := e.storedRun(apply.ID).CommentID
	require.NotNil(t, stored)
	assert.Zero(t, *stored)
}

func TestMergeIntoAnotherBranchIsNotADefaultBranchMerge(t *testing.T) {
	for _, mode := range []v1.ApplyMode{v1.ApplyOnMerge, v1.ApplyBeforeMerge} {
		t.Run(string(mode), func(t *testing.T) {
			cfg := baseConfig()
			cfg.Apply.Mode = mode
			e := newEnv(t, cfg, withQueue())
			g := testGraph(mainSHA)
			defaultID, _, err := e.st.SaveGraph(e.ctx, repoID, &g)
			require.NoError(t, err)
			_, err = e.st.SetDefaultGraph(e.ctx, repoID, defaultID)
			require.NoError(t, err)
			e.planned(7, headSHA)
			merged := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{
				Number: 7, State: gh.IssueClosed, Merged: true, MergeCommitSHA: mergeSHA, HeadSHA: headSHA, BaseSHA: baseSHA,
				BaseRef: "scratch", User: gh.User{Login: author},
			})
			require.NoError(t, e.svc.HandlePullRequest(e.ctx, merged))

			applyRuns, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModeApply})
			require.NoError(t, err)
			assert.Empty(t, applyRuns, "a merge into another branch applies nothing")
			assert.Empty(t, e.gh.Dispatches())
			_, id, err := e.st.GetDefaultGraph(e.ctx, repoID)
			require.NoError(t, err)
			assert.Equal(t, defaultID, id, "a merge into another branch leaves the default-branch graph alone")
		})
	}
}

func TestMergeIntoARenamedDefaultBranchApplies(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.Mode = v1.ApplyOnMerge
	e := newEnv(t, cfg, withQueue())
	e.planned(7, headSHA)
	e.gh.SetRef(repoName, "heads/trunk", mainSHA)
	merged := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{
		Number: 7, State: gh.IssueClosed, Merged: true, MergeCommitSHA: mergeSHA, HeadSHA: headSHA, BaseSHA: baseSHA,
		BaseRef: "trunk", User: gh.User{Login: author},
	})
	merged.Repository.DefaultBranch = "trunk"
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, merged))

	applyRuns, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModeApply})
	require.NoError(t, err)
	require.Len(t, applyRuns, 1, "the event names the default branch even before a push to it was seen")
	repo, err := e.st.GetRepo(e.ctx, repoID)
	require.NoError(t, err)
	assert.Equal(t, "trunk", repo.DefaultBranch)
	require.NotEmpty(t, e.gh.Dispatches())
	assert.Equal(t, "trunk", e.gh.Dispatches()[0].Ref)
}

func TestApplyOnMerge(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.Mode = v1.ApplyOnMerge
	e := newEnv(t, cfg, withQueue())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "applies on merge", "merge protection is the approval gate of on_merge, so a comment cannot apply first")
	assert.Empty(t, e.gh.Dispatches())
	assert.Empty(t, e.locks())
	merged := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{
		Number: 7, State: gh.IssueClosed, Merged: true, MergeCommitSHA: mergeSHA, HeadSHA: headSHA, BaseSHA: baseSHA, User: gh.User{Login: author},
	})
	merged.Sender = gh.User{Login: applier}
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, merged))
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, merged))

	applyRuns, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModeApply})
	require.NoError(t, err)
	require.Len(t, applyRuns, 1, "a redelivered merge starts no second apply")
	apply := applyRuns[0]
	assert.Equal(t, mergeSHA, apply.SHA)
	assert.Equal(t, v1.TriggerPullRequest, apply.Trigger)
	assert.Equal(t, applier, apply.RequestedBy)
	assert.Len(t, e.locks(), 4)

	for wave := 0; wave < 3; wave++ {
		ds := e.gh.Dispatches()
		for _, d := range ds {
			if d.Inputs["wave"] != itoa(wave) {
				continue
			}
			assert.Equal(t, mergeSHA, d.Inputs["sha"])
			for _, en := range entries(t, d) {
				assert.Equal(t, mergeSHA, en.SHA)
				assert.Equal(t, v1.PlanArtifactName(en.Key, headSHA), en.Artifact, "the plan of the head commit is applied")
			}
			e.reportAll(d, nil)
		}
		jobs := e.queue.take()
		if wave < 2 {
			require.Len(t, jobs, 1)
			assert.Equal(t, runs.JobDispatchWave, jobs[0].Kind)
			assert.Equal(t, "wave:"+apply.ID.String()+":"+itoa(wave+1), jobs[0].Dedupe)
			var j runs.DispatchWaveJob
			require.NoError(t, json.Unmarshal(jobs[0].Payload, &j))
			assert.Equal(t, runs.DispatchWaveJob{RunID: apply.ID.String(), Wave: wave + 1}, j)
			require.NoError(t, e.svc.HandleJob(e.ctx, jobs[0].Kind, jobs[0].Payload))
			require.NoError(t, e.svc.HandleJob(e.ctx, jobs[0].Kind, jobs[0].Payload), "a repeated wave job dispatches nothing")
		} else {
			assert.Empty(t, jobs)
		}
	}
	assert.Len(t, e.gh.Dispatches(), 4)
	assert.Equal(t, v1.RunApplied, e.run(apply.ID.String()).Status)
	assert.Empty(t, e.locks(), "an on_merge apply releases its locks when it completes")
	assert.Contains(t, e.lastComment(7), "**Apply of `5555555` succeeded.**")
	assert.Contains(t, e.lastComment(7), "The run's orchestration locks were released.")
	require.Len(t, e.runComments(7), 1)
	applyBody := e.runComment(7, apply.ID.String()).Body
	assert.Contains(t, applyBody, "Started on merge by octocat.")
	assert.Contains(t, applyBody, "`5555555`")
	sticky := e.sticky(7)
	assert.Contains(t, sticky, "### Stackorder: planned")
	assert.Contains(t, sticky, "[`3333333`](https://github.com/acme/infra/commit/"+headSHA+")", "the sticky keeps the plan of the head commit")
	assert.Contains(t, sticky, "- [`5555555`](https://github.com/acme/infra/commit/"+mergeSHA+"): applied, started on merge by octocat. ")
}

func TestApplyOnMergeRefusesAMergeCommitThatDiffersFromThePlan(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.Mode = v1.ApplyOnMerge
	e := newEnv(t, cfg)
	e.planned(7, headSHA)
	own := gh.ComparisonFile{Filename: "stacks/prod/vpc/tags.tf", Status: "modified", SHA: "t2"}
	e.gh.SetComparison(repoName, headSHA, mergeSHA, gh.Comparison{AheadBy: 2, Files: []gh.ComparisonFile{
		own, {Filename: "stacks/prod/vpc/nat.tf", Status: "added", SHA: "n1"},
	}})
	e.gh.SetComparison(repoName, mergeSHA, headSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{own}})
	merged := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{
		Number: 7, State: gh.IssueClosed, Merged: true, MergeCommitSHA: mergeSHA, HeadSHA: headSHA, BaseSHA: baseSHA, User: gh.User{Login: author},
	})
	merged.Sender = gh.User{Login: applier}
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, merged))

	assert.Empty(t, e.gh.Dispatches())
	assert.Empty(t, e.locks())
	applyRuns, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModeApply})
	require.NoError(t, err)
	assert.Empty(t, applyRuns)
	body := e.lastComment(7)
	assert.Contains(t, body, "**`stackorder apply (on merge)` was refused.** Nothing was dispatched.")
	assert.Contains(t, body, "**Layer 3, current base** (`stacks/prod/vpc`): the merge commit 5555555 differs from the planned head commit 3333333 in these stacks")
	assert.Contains(t, body, "the merge commit was not applied")
}

func TestApplyOnMergeResolvesTheMergeOverTheDefaultGraphFromBeforeIt(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.Mode = v1.ApplyOnMerge
	e := newEnv(t, cfg)
	e.setDefaultGraph()
	g := testGraph(headSHA)
	g.Edges = slices.DeleteFunc(g.Edges, func(ed v1.Edge) bool { return ed.From == v1.StackRef(vpc) && ed.Type == v1.EdgeUsesModule })
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlanGraph(7, g, vpc+"/main.tf")
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, 1))
		require.NoError(t, err)
	}
	own := gh.ComparisonFile{Filename: "stacks/prod/vpc/main.tf", Status: "modified", SHA: "v2"}
	e.gh.SetComparison(repoName, headSHA, mergeSHA, gh.Comparison{AheadBy: 2, Files: []gh.ComparisonFile{
		own, {Filename: "modules/vpc/main.tf", Status: "modified", SHA: "m1"},
	}})
	e.gh.SetComparison(repoName, mergeSHA, headSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{own}})
	e.gh.SetRef(repoName, "heads/main", mergeSHA)
	merged := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{
		Number: 7, State: gh.IssueClosed, Merged: true, MergeCommitSHA: mergeSHA, HeadSHA: headSHA, BaseSHA: baseSHA, User: gh.User{Login: author},
	})
	merged.Sender = gh.User{Login: applier}
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, merged))

	_, defID, err := e.st.GetDefaultGraph(e.ctx, repoID)
	require.NoError(t, err)
	require.Equal(t, *e.storedRun(runID).GraphID, defID, "the merge recorded the planned graph as the default graph")
	assert.Empty(t, e.gh.Dispatches(), "the default branch changed a module its stack used before the merge")
	assert.Contains(t, e.lastComment(7), "**Layer 3, current base** (`stacks/prod/vpc`): the merge commit 5555555 differs from the planned head commit 3333333 in these stacks")
}

func TestApplyOnMergeAppliesASquashOfThePlannedChanges(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.Mode = v1.ApplyOnMerge
	e := newEnv(t, cfg)
	e.planned(7, headSHA)
	own := []gh.ComparisonFile{
		{Filename: "modules/vpc/main.tf", Status: "modified", SHA: "m2"},
		{Filename: "stacks/prod/vpc/old.tf", Status: "removed"},
	}
	e.gh.SetComparison(repoName, headSHA, mergeSHA, gh.Comparison{AheadBy: 2, Files: append(slices.Clone(own),
		gh.ComparisonFile{Filename: "stacks/dev/other/main.tf", Status: "modified", SHA: "o1"})})
	e.gh.SetComparison(repoName, mergeSHA, headSHA, gh.Comparison{AheadBy: 3, BehindBy: 2, Files: own})
	merged := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{
		Number: 7, State: gh.IssueClosed, Merged: true, MergeCommitSHA: mergeSHA, HeadSHA: headSHA, BaseSHA: baseSHA, User: gh.User{Login: author},
	})
	merged.Sender = gh.User{Login: applier}
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, merged))
	assert.NotEmpty(t, e.gh.Dispatches(), "a squash repeats the planned changes, and the base changed only a stack this merge does not apply")
}

func (e *env) reportEveryWave() {
	e.t.Helper()
	for i := 0; i < len(e.gh.Dispatches()); i++ {
		e.reportAll(e.gh.Dispatches()[i], nil)
	}
}

func (e *env) closePull(pr int) *gh.PullRequestEvent {
	e.t.Helper()
	closed := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{Number: pr, State: gh.IssueClosed, HeadSHA: headSHA, User: gh.User{Login: author}})
	require.NoError(e.t, e.svc.HandlePullRequest(e.ctx, closed))
	return closed
}

func TestClosedUnmergedKeepsLocks(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	e.reportEveryWave()
	require.Equal(t, v1.RunApplied, e.applyRun(7).Status)
	require.Len(t, e.locks(), 4)
	closed := e.closePull(7)
	body := e.lastComment(7)
	assert.Contains(t, body, "**Orchestration locks kept.**")
	assert.Contains(t, body, "4 stacks stay locked")
	assert.NotContains(t, body, "No apply of this pull request reached")
	n := len(e.comments(7))
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, closed))
	assert.Len(t, e.comments(7), n, "the warning is posted once")
	assert.Len(t, e.locks(), 4)

	require.NoError(t, e.svc.RemindStaleLocks(e.ctx))
	assert.Len(t, e.comments(7), n, "fresh locks need no reminder")
	e.clock.Advance(25 * time.Hour)
	require.NoError(t, e.svc.RemindStaleLocks(e.ctx))
	require.Len(t, e.comments(7), n+1, "a lock older than a day on a closed pull request is reminded")
	assert.Contains(t, e.lastComment(7), "**Orchestration locks kept.**")
	require.NoError(t, e.svc.RemindStaleLocks(e.ctx))
	assert.Len(t, e.comments(7), n+1, "once a day")
	assert.Len(t, e.audit("lock_reminder"), 4, "one audit row per lock and day")
	e.clock.Advance(25 * time.Hour)
	require.NoError(t, e.svc.RemindStaleLocks(e.ctx))
	assert.Len(t, e.comments(7), n+2, "and again the next day")
}

func TestClosingThePullRequestStopsItsApply(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	wave0 := e.gh.Dispatches()
	require.Len(t, wave0, 2)
	before := len(e.comments(7))

	closed := e.closePull(7)
	assert.Len(t, e.comments(7), before, "the run's end posts the comment, not the close")
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks(), "the stacks no apply of the pull request reached are unlocked")
	unlocks := e.audit("unlock")
	require.Len(t, unlocks, 2)
	for _, a := range unlocks {
		assert.Equal(t, "closed", a.Details["via"])
		assert.Equal(t, author, a.Actor)
	}
	stopped := e.run(apply.ID)
	assert.Equal(t, v1.RunApplying, stopped.Status, "the dispatched wave still runs")
	assert.Contains(t, stopped.Warnings, "Pull request #7 was closed without merging during this apply: stacks already dispatched finish, and no further stack is dispatched.")

	for _, d := range wave0 {
		e.reportAll(d, nil)
	}
	assert.Len(t, e.gh.Dispatches(), 2, "no later wave is dispatched")
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Equal(t, 0, r.CurrentWave)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, staging: v1.StackApplied, eks: v1.StackPlanned, apps: v1.StackPlanned}, stackStatuses(r))
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks(), "the applied stacks stay locked")
	require.Len(t, e.comments(7), before+1, "one comment when the run ends")
	body := e.lastComment(7)
	assert.True(t, strings.HasPrefix(body, "**Apply stopped.**"), body)
	assert.Contains(t, body, "- Applied: `stacks/prod/vpc`, `stacks/staging/vpc`\n")
	assert.Contains(t, body, "- Not applied: `stacks/prod/eks`, `stacks/prod/apps`\n")
	assert.Contains(t, body, "No apply of this pull request reached `stacks/prod/eks`, `stacks/prod/apps`, which are no longer locked by this pull request.")
	assert.Contains(t, body, "**Orchestration locks kept** on 2 stacks")
	assert.NotContains(t, body, "**Apply failed**")
	assert.Equal(t, gh.ConclusionFailure, e.check(report.CheckApply).Conclusion)
	assert.Equal(t, "Not run: the run ended before this stack's turn", e.check(report.StackCheckName(report.CheckApply, eks)).Output.Title)

	require.NoError(t, e.svc.HandlePullRequest(e.ctx, closed))
	assert.Len(t, e.comments(7), before+1, "a redelivered close posts no lock warning after the stopped run's comment")
	require.NoError(t, e.svc.DispatchWave(e.ctx, apply.ID, 1))
	assert.Len(t, e.gh.Dispatches(), 2, "a stopped run dispatches nothing")
	assert.Len(t, e.audit("apply_stopped"), 1)
}

func TestClosingThePullRequestDuringTheLastWaveEndsTheApplyAsApplied(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	e.reportAll(e.gh.Dispatches()[0], nil)
	e.reportAll(e.gh.Dispatches()[1], nil)
	e.reportAll(e.gh.Dispatches()[2], nil)
	last := e.gh.Dispatches()
	require.Len(t, last, 4)
	require.Equal(t, 2, e.run(apply.ID).CurrentWave)
	before := len(e.comments(7))

	e.closePull(7)
	assert.Len(t, e.comments(7), before)
	assert.Len(t, e.locks(), 4, "every stack was dispatched")
	e.reportAll(last[3], nil)
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunApplied, r.Status)
	require.Len(t, e.comments(7), before+1)
	body := e.lastComment(7)
	assert.True(t, strings.HasPrefix(body, "**Apply stopped.**"), body)
	assert.Contains(t, body, "- Applied: `stacks/prod/vpc`, `stacks/staging/vpc`, `stacks/prod/eks`, `stacks/prod/apps`\n")
	assert.NotContains(t, body, "Not applied")
	assert.Contains(t, body, "**Orchestration locks kept** on 4 stacks")
	assert.NotContains(t, body, "stay held until this pull request merges")
}

func TestApplyStopsBeforeTheNextWaveWhenTheCloseWasMissed(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	wave0 := e.gh.Dispatches()
	require.Len(t, wave0, 2)
	e.gh.SetPull(repoName, gh.PullRequest{Number: 7, State: gh.IssueClosed, HeadSHA: headSHA, User: gh.User{Login: author}})

	for _, d := range wave0 {
		e.reportAll(d, nil)
	}
	assert.Len(t, e.gh.Dispatches(), 2, "the closed pull request is read before wave 1")
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Equal(t, 0, r.CurrentWave)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, staging: v1.StackApplied, eks: v1.StackPlanned, apps: v1.StackPlanned}, stackStatuses(r))
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks())
	body := e.lastComment(7)
	assert.True(t, strings.HasPrefix(body, "**Apply stopped.**"), body)
	assert.Contains(t, body, "- Not applied: `stacks/prod/eks`, `stacks/prod/apps`\n")
	for _, a := range e.audit("unlock") {
		assert.Equal(t, "closed", a.Details["via"])
		assert.Equal(t, store.SystemActor, a.Actor)
	}

	n := len(e.comments(7))
	e.closePull(7)
	assert.Len(t, e.comments(7), n, "the late close event posts nothing more")
}

func TestClosingThePullRequestAfterAFailureReleasesTheBlockedStacks(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	wave0 := e.gh.Dispatches()
	require.Len(t, wave0, 2)
	var rest []ghfake.Dispatch
	for _, d := range wave0 {
		if slices.ContainsFunc(entries(t, d), func(en v1.MatrixEntry) bool { return en.Key == vpc }) {
			e.reportAll(d, map[string]bool{vpc: false})
		} else {
			rest = append(rest, d)
		}
	}
	require.Len(t, rest, 1)
	require.Equal(t, map[string]v1.StackStatus{vpc: v1.StackFailed, staging: v1.StackPlanned, eks: v1.StackBlocked, apps: v1.StackBlocked}, stackStatuses(e.run(apply.ID)))

	e.closePull(7)
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks(), "the blocked stacks no apply reached are unlocked")
	assert.Len(t, e.audit("unlock"), 2)

	e.reportAll(rest[0], nil)
	assert.Len(t, e.gh.Dispatches(), 2)
	assert.Equal(t, v1.RunFailed, e.run(apply.ID).Status)
	body := e.lastComment(7)
	assert.True(t, strings.HasPrefix(body, "**Apply stopped.**"), body)
	assert.Contains(t, body, "No apply of this pull request reached `stacks/prod/eks`, `stacks/prod/apps`, which are no longer locked by this pull request.")
	assert.Contains(t, body, "**Orchestration locks kept** on 2 stacks")
}

func TestARedeliveredCloseEndsAStoppedApplyItDidNotAdvance(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	id := uuid.MustParse(apply.ID)
	require.NoError(t, e.st.AddRunWarning(e.ctx, id, "Pull request #7 was closed without merging during this apply: stacks already dispatched finish, and no further stack is dispatched."))
	applied := v1.StackApplied
	for _, rs := range apply.Stacks {
		if rs.Wave == 0 {
			_, err := e.st.UpdateRunStack(e.ctx, id, uuid.MustParse(rs.StackID), store.RunStackPatch{Status: &applied})
			require.NoError(t, err)
		}
	}
	before := len(e.comments(7))

	e.closePull(7)
	assert.Equal(t, v1.RunFailed, e.run(apply.ID).Status)
	assert.Len(t, e.gh.Dispatches(), 2)
	require.Len(t, e.comments(7), before+1)
	assert.True(t, strings.HasPrefix(e.lastComment(7), "**Apply stopped.**"), e.lastComment(7))
}

func TestClosingThePullRequestAbandonsADispatchGitHubNeverAccepted(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.FailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusServiceUnavailable, 1)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	accepted := e.gh.Dispatches()
	require.Len(t, accepted, 1)
	require.Equal(t, staging, entries(t, accepted[0])[0].Key, "the production group's send failed and waits for Reconcile")

	e.closePull(7)
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks(), "a recorded dispatch keeps its stack locked until Reconcile settles it")
	assert.Equal(t, v1.RunApplying, e.run(apply.ID).Status)

	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Len(t, e.gh.Dispatches(), 1, "the unsent dispatch of a stopped run is not sent")
	assert.Equal(t, map[string]int{staging: 7}, e.locks(), "the stack it carried is unlocked")
	dispatches, err := e.st.ListDispatches(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	for _, d := range dispatches {
		if d.Environment == "production" {
			assert.Equal(t, "cancelled", d.Conclusion)
		}
	}
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunApplying, r.Status, "the accepted workflow still runs")
	assert.Equal(t, v1.StackPlanned, stackStatuses(r)[vpc])

	e.reportAll(accepted[0], nil)
	r = e.run(apply.ID)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackPlanned, staging: v1.StackApplied, eks: v1.StackPlanned, apps: v1.StackPlanned}, stackStatuses(r))
	body := e.lastComment(7)
	assert.True(t, strings.HasPrefix(body, "**Apply stopped.**"), body)
	assert.Contains(t, body, "- Applied: `stacks/staging/vpc`\n")
	assert.Contains(t, body, "- Not applied: `stacks/prod/vpc`, `stacks/prod/eks`, `stacks/prod/apps`\n")
	actors := map[string]string{}
	for _, a := range e.audit("unlock") {
		assert.Equal(t, "closed", a.Details["via"])
		actors[fmt.Sprint(a.Details["stack"])] = a.Actor
	}
	assert.Equal(t, map[string]string{vpc: store.SystemActor, eks: author, apps: author}, actors)

	e.clock.Advance(time.Hour)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Len(t, e.gh.Dispatches(), 1)
}

func TestClosingThePullRequestKeepsAnUnsentDispatchWhileItsWorkflowRunsCannotBeListed(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.FailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusServiceUnavailable, 1)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	require.Len(t, e.gh.Dispatches(), 1, "the production group's send failed and waits for Reconcile")
	e.closePull(7)

	e.clock.Advance(2 * time.Minute)
	e.gh.FailNext("GET /repos/{owner}/{repo}/actions/workflows/{workflow_id}/runs", http.StatusNotFound, 1)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks(), "a listing GitHub answers 404 for does not show that no workflow run is the dispatch's own")
	dispatches, err := e.st.ListDispatches(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	for _, d := range dispatches {
		assert.Nil(t, d.CompletedAt, "%s dispatch kept", d.Environment)
	}

	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, map[string]int{staging: 7}, e.locks(), "a listing that names no workflow run of its own abandons the dispatch")
	assert.Len(t, e.gh.Dispatches(), 1)
}

func TestACloseDuringARateLimitWaitStopsTheRetryOfTheSend(t *testing.T) {
	const route = "POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches"
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.BeforeNext(route, func() {
		e.closePull(7)
		e.gh.SecondaryRateLimitNext(time.Second)
	})
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	assert.Empty(t, e.gh.Dispatches(), "GitHub refused the first attempt, and the close came before its retry")
	assert.Len(t, e.audit("apply_stopped"), 1)

	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Empty(t, e.gh.Dispatches())
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Empty(t, e.locks(), "no stack was reached")
	assert.True(t, strings.HasPrefix(e.lastComment(7), "**Apply stopped.**"), e.lastComment(7))
}

func TestAStoppedApplyEndsWhenItsWorkflowRunsCannotBeListedUntilTheTimeout(t *testing.T) {
	const listing = "GET /repos/{owner}/{repo}/actions/workflows/{workflow_id}/runs"
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.FailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusServiceUnavailable, 1)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	accepted := e.gh.Dispatches()
	require.Len(t, accepted, 1, "the production group's send failed and waits for Reconcile")
	e.reportAll(accepted[0], nil)
	e.closePull(7)

	e.clock.Advance(2 * time.Minute)
	e.gh.FailNext(listing, http.StatusServiceUnavailable, 1000)
	require.Error(t, e.svc.Reconcile(e.ctx))
	require.Equal(t, v1.RunApplying, e.run(apply.ID).Status, "a failed listing abandons nothing before the timeout")
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks())

	e.clock.Advance(runs.DefaultUnboundDispatchTimeout)
	require.Error(t, e.svc.Reconcile(e.ctx), "the listing still fails")
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunFailed, r.Status, "the unsent dispatch timed out, so the stopped apply ends")
	assert.Equal(t, v1.StackUnknown, stackStatuses(r)[vpc])
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks(), "a stack whose dispatch may have reached GitHub keeps its lock")
	assert.True(t, strings.HasPrefix(e.lastComment(7), "**Apply stopped.**"), e.lastComment(7))
}

func TestALateCloseDoesNotStopAnApplyStartedAfterIt(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	run, err := e.st.GetRun(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	closedAt := run.CreatedAt.Add(-time.Minute)

	closed := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{Number: 7, State: gh.IssueClosed, HeadSHA: headSHA, User: gh.User{Login: author}, ClosedAt: &closedAt})
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, closed))
	e.openPull(7, headSHA)
	assert.Empty(t, e.audit("apply_stopped"), "the close came before the apply started, so a reopen must have come between them")
	assert.Len(t, e.locks(), 4)
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	assert.Len(t, e.gh.Dispatches(), 3, "the next wave is dispatched")
}

func TestACloseInTheSecondAnApplyStartedReadsThePullRequest(t *testing.T) {
	for _, reopened := range []bool{false, true} {
		t.Run(fmt.Sprintf("reopened=%v", reopened), func(t *testing.T) {
			e := newEnv(t, baseConfig())
			e.planned(7, headSHA)
			e.comment(7, applier, "stackorder apply")
			apply := e.applyRun(7)
			_, err := e.st.Pool().Exec(e.ctx, `UPDATE runs SET created_at = date_trunc('second', created_at) + interval '500 milliseconds' WHERE id = $1`, apply.ID)
			require.NoError(t, err)
			run, err := e.st.GetRun(e.ctx, uuid.MustParse(apply.ID))
			require.NoError(t, err)
			closedAt := run.CreatedAt.Truncate(time.Second)

			pull := gh.PullRequest{Number: 7, State: gh.IssueClosed, HeadSHA: headSHA, User: gh.User{Login: author}, ClosedAt: &closedAt}
			closed := e.gh.PullRequestEvent("closed", repoName, pull)
			if reopened {
				e.openPull(7, headSHA)
			}
			require.NoError(t, e.svc.HandlePullRequest(e.ctx, closed))
			if reopened {
				assert.Empty(t, e.audit("apply_stopped"))
				assert.Len(t, e.locks(), 4)
				return
			}
			assert.Len(t, e.audit("apply_stopped"), 1, "closed_at has whole seconds, so the close may have come after the apply started")
			assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks())
		})
	}
}

func TestReconcileEndsAStoppedApplyWhoseSettlingFailedAfterTheAbandon(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.FailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusServiceUnavailable, 1)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	accepted := e.gh.Dispatches()
	require.Len(t, accepted, 1)
	e.reportAll(accepted[0], nil)
	e.closePull(7)
	dispatches, err := e.st.ListDispatches(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	for _, d := range dispatches {
		if d.Environment == "production" {
			_, err := e.st.AbandonDispatch(e.ctx, d.ID, "cancelled")
			require.NoError(t, err, "the abandon committed, and settling the run afterwards failed")
		}
	}
	require.Equal(t, v1.RunApplying, e.run(apply.ID).Status)

	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, v1.RunFailed, e.run(apply.ID).Status)
	assert.True(t, strings.HasPrefix(e.lastComment(7), "**Apply stopped.**"), e.lastComment(7))
}

func TestReconcileEndsAStoppedApplyBehindAFullPageOfApplyingRuns(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.FailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusServiceUnavailable, 1)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	accepted := e.gh.Dispatches()
	require.Len(t, accepted, 1)
	e.reportAll(accepted[0], nil)
	e.closePull(7)
	dispatches, err := e.st.ListDispatches(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	for _, d := range dispatches {
		if d.Environment == "production" {
			_, err := e.st.AbandonDispatch(e.ctx, d.ID, "cancelled")
			require.NoError(t, err, "the abandon committed, and settling the run afterwards failed")
		}
	}
	for range 500 {
		_, err := e.st.CreateRun(e.ctx, store.CreateRunParams{RepoID: repoID, SHA: mainSHA, Trigger: v1.TriggerManual, Mode: v1.ModeApply, Status: v1.RunApplying})
		require.NoError(t, err)
	}
	require.Equal(t, v1.RunApplying, e.run(apply.ID).Status)

	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, v1.RunFailed, e.run(apply.ID).Status, "500 newer applying runs fill the first page of the listing")
}

func TestReconcileStopsTheApplyOfAClosedPullRequestBeforeItResendsAWave(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	wave0 := e.gh.Dispatches()
	require.Len(t, wave0, 2)
	e.reportAll(wave0[0], nil)
	e.gh.FailNext("POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", http.StatusServiceUnavailable, 1)
	last := entries(t, wave0[1])
	require.Len(t, last, 1)
	p := e.dispatchJob(wave0[1].RunID, last[0].Environment)
	_, err := e.svc.GetRunForPrincipal(e.ctx, p, apply.ID)
	require.NoError(t, err)
	_, err = e.svc.RecordResult(e.ctx, p, apply.ID, last[0].Key, applyResult(true))
	require.Error(t, err, "the send of wave 1 fails")
	require.Equal(t, 1, e.run(apply.ID).CurrentWave)
	require.Len(t, e.gh.Dispatches(), 2, "the send of wave 1 failed and waits for Reconcile")
	e.gh.SetPull(repoName, gh.PullRequest{Number: 7, State: gh.IssueClosed, HeadSHA: headSHA, User: gh.User{Login: author}})

	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Len(t, e.gh.Dispatches(), 2, "the closed pull request is read before the resend")
	assert.Len(t, e.audit("apply_stopped"), 1)

	e.clock.Advance(time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Len(t, e.gh.Dispatches(), 2)
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, staging: v1.StackApplied, eks: v1.StackPlanned, apps: v1.StackPlanned}, stackStatuses(r))
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks())
	body := e.lastComment(7)
	assert.True(t, strings.HasPrefix(body, "**Apply stopped.**"), body)
	assert.Contains(t, body, "- Not applied: `stacks/prod/eks`, `stacks/prod/apps`\n")
}

func TestClosingThePullRequestKeepsADispatchGitHubAcceptedButNeverMarkedSent(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	accepted := e.gh.Dispatches()
	require.Len(t, accepted, 2)
	_, err := e.st.Pool().Exec(e.ctx, `UPDATE dispatches SET sent_at = NULL WHERE run_id = $1 AND environment = 'production'`, apply.ID)
	require.NoError(t, err, "GitHub accepted the dispatch but marking it sent failed")

	e.closePull(7)
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Len(t, e.gh.Dispatches(), 2, "the dispatch of a stopped run is not sent again")
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks(), "the stack of a workflow GitHub lists stays locked")
	dispatches, err := e.st.ListDispatches(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	for _, d := range dispatches {
		assert.NotNil(t, d.WorkflowRunID, "bound to the workflow run GitHub lists for it")
		assert.Nil(t, d.CompletedAt)
	}

	for _, d := range accepted {
		e.reportAll(d, nil)
	}
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Equal(t, v1.StackApplied, stackStatuses(r)[vpc])
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks())
}

func TestClosingThePullRequestKeepsAnUnsentDispatchWhoseWorkflowRunCouldNotBeAttributed(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	accepted := e.gh.Dispatches()
	require.Len(t, accepted, 2)
	_, err := e.st.Pool().Exec(e.ctx, `UPDATE dispatches SET sent_at = NULL WHERE run_id = $1 AND environment = 'production'`, apply.ID)
	require.NoError(t, err, "GitHub accepted the dispatch but marking it sent failed")
	for _, d := range accepted {
		e.gh.CompleteWorkflowRun(repoName, d.RunID, "success")
	}

	e.closePull(7)
	e.clock.Advance(2 * time.Minute)
	e.gh.FailNext("GET /repos/{owner}/{repo}/actions/runs/{run_id}/jobs", http.StatusServiceUnavailable, 20)
	require.Error(t, e.svc.Reconcile(e.ctx), "the jobs naming the dispatch of each workflow run could not be read")
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks(), "a dispatch whose workflow run is unattributed keeps its stack locked")
	dispatches, err := e.st.ListDispatches(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	for _, d := range dispatches {
		assert.Nil(t, d.CompletedAt, "%s dispatch left for the next pass", d.Environment)
	}
}

func TestReconcileKeepsADispatchOfAStoppedApplyWhileItsResendIsUnderWay(t *testing.T) {
	const route = "POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches"
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.FailNext(route, http.StatusServiceUnavailable, 1)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	require.Len(t, e.gh.Dispatches(), 1, "the production send failed and waits for Reconcile")

	e.gh.BeforeNext(route, func() {
		e.closePull(7)
		assert.NoError(t, e.svc.Reconcile(e.ctx), "another pass lists no workflow run while the resend is under way")
	})
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	accepted := e.gh.Dispatches()
	require.Len(t, accepted, 2, "GitHub accepted the resend that read the pull request as open")
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks(), "the resent stack stays locked")
	dispatches, err := e.st.ListDispatches(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	for _, d := range dispatches {
		assert.Nil(t, d.CompletedAt, "%s dispatch kept", d.Environment)
		assert.NotNil(t, d.SentAt, "%s dispatch sent", d.Environment)
	}
	assert.Equal(t, v1.RunApplying, e.run(apply.ID).Status)

	for _, d := range accepted {
		e.reportAll(d, nil)
	}
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, staging: v1.StackApplied, eks: v1.StackPlanned, apps: v1.StackPlanned}, stackStatuses(r))
	assert.True(t, strings.HasPrefix(e.lastComment(7), "**Apply stopped.**"), e.lastComment(7))
}

func TestACloseDuringAWaveSendAbandonsOnlyTheSiblingsNotSentYet(t *testing.T) {
	const route = "POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches"
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.BeforeNext(route, func() {
		e.closePull(7)
		e.clock.Advance(2 * time.Minute)
		assert.NoError(t, e.svc.Reconcile(e.ctx), "a pass lists no workflow run while the first send is under way")
	})
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	accepted := e.gh.Dispatches()
	require.Len(t, accepted, 1, "the staging send had not started when the close was handled")
	require.Equal(t, vpc, entries(t, accepted[0])[0].Key)
	assert.Equal(t, map[string]int{vpc: 7}, e.locks(), "only the stack never sent is unlocked")
	dispatches, err := e.st.ListDispatches(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	for _, d := range dispatches {
		switch d.Environment {
		case "staging":
			assert.Equal(t, "cancelled", d.Conclusion)
		default:
			assert.Nil(t, d.CompletedAt, "the dispatch whose send was under way is kept")
			assert.NotNil(t, d.SentAt)
		}
	}

	e.reportAll(accepted[0], nil)
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, staging: v1.StackPlanned, eks: v1.StackPlanned, apps: v1.StackPlanned}, stackStatuses(r))
	assert.True(t, strings.HasPrefix(e.lastComment(7), "**Apply stopped.**"), e.lastComment(7))

	e.clock.Advance(time.Hour)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Len(t, e.gh.Dispatches(), 1)
}

func TestStoppedApplyCommentTellsAReachedStackUnlockedByHandFromAReleasedOne(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	ids := map[string]uuid.UUID{}
	for _, rs := range apply.Stacks {
		ids[rs.Key] = uuid.MustParse(rs.StackID)
	}
	earlier, err := e.st.CreateRun(e.ctx, store.CreateRunParams{RepoID: repoID, SHA: "0a1b2c3", PRNumber: 7, Trigger: v1.TriggerComment, Mode: v1.ModeApply, Status: v1.RunFailed})
	require.NoError(t, err)
	require.NoError(t, e.st.UpsertRunStacks(e.ctx, earlier.ID, []store.RunStack{{StackID: ids[eks], Mode: v1.ModeApply, Status: v1.StackFailed}}))

	e.closePull(7)
	require.Equal(t, map[string]int{vpc: 7, staging: 7, eks: 7}, e.locks(), "an earlier apply of the pull request reached eks")
	_, err = e.st.ReleaseLock(e.ctx, ids[eks])
	require.NoError(t, err)
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	require.Equal(t, v1.RunFailed, e.run(apply.ID).Status)
	body := e.lastComment(7)
	assert.Contains(t, body, "No apply of this pull request reached `stacks/prod/apps`, which is no longer locked by this pull request.")
	assert.Contains(t, body, "An apply of this pull request reached `stacks/prod/eks`, which is no longer locked by this pull request: bring the default branch in line with what was applied to it.")
}

func TestStoppedApplyCommentDoesNotCallAStackAnotherPullRequestLockedUnlocked(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	var eksID uuid.UUID
	for _, rs := range apply.Stacks {
		if rs.Key == eks {
			eksID = uuid.MustParse(rs.StackID)
		}
	}
	e.closePull(7)
	require.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks())
	other, err := e.st.CreateRun(e.ctx, store.CreateRunParams{RepoID: repoID, SHA: "0a1b2c3", PRNumber: 8, Trigger: v1.TriggerComment, Mode: v1.ModeApply, Status: v1.RunApplying})
	require.NoError(t, err)
	conflicts, err := e.st.TryLockStacks(e.ctx, []uuid.UUID{eksID}, other.ID, 8, "apply of #8")
	require.NoError(t, err)
	require.Empty(t, conflicts)
	require.Equal(t, map[string]int{vpc: 7, staging: 7, eks: 8}, e.locks(), "another pull request locks a stack the close released")

	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	require.Equal(t, v1.RunFailed, e.run(apply.ID).Status)
	assert.Contains(t, e.lastComment(7), "No apply of this pull request reached `stacks/prod/eks`, `stacks/prod/apps`, which are no longer locked by this pull request.")
}

func TestClosingThePullRequestUnlocksTheNoOpsItsApplyNeverDispatched(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlan(7, headSHA)
	for _, a := range resp.Affected {
		adds := 1
		if a.Key == apps || a.Key == eks {
			adds = 0
		}
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, adds))
		require.NoError(t, err)
	}
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	require.Equal(t, v1.StackNoop, stackStatuses(apply)[eks])
	require.Equal(t, v1.StackNoop, stackStatuses(apply)[apps])

	e.closePull(7)
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks(), "the no-ops no apply of the pull request dispatched are unlocked")
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	assert.Len(t, e.gh.Dispatches(), 2)
	assert.Equal(t, v1.RunApplied, e.run(apply.ID).Status)
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks())
	body := e.lastComment(7)
	assert.True(t, strings.HasPrefix(body, "**Apply stopped.**"), body)
	assert.Contains(t, body, "- No changes: `stacks/prod/eks`, `stacks/prod/apps`\n")
	assert.Contains(t, body, "No apply of this pull request reached `stacks/prod/eks`, `stacks/prod/apps`, which are no longer locked by this pull request.")
}

func TestAStoppedApplyWaitsForItsDispatchedStacksWhenGitHubRefusesASiblingSend(t *testing.T) {
	const route = "POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches"
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.BeforeNext(route, func() {
		e.gh.BeforeNext(route, func() {
			e.closePull(7)
			e.gh.FailNext(route, http.StatusUnprocessableEntity, 1)
		})
	})
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	accepted := e.gh.Dispatches()
	require.Len(t, accepted, 1)
	require.Equal(t, vpc, entries(t, accepted[0])[0].Key)

	r := e.run(apply.ID)
	assert.Equal(t, v1.RunApplying, r.Status, "the accepted dispatch still runs")
	assert.Contains(t, r.Warnings, "Pull request #7 was closed without merging during this apply: stacks already dispatched finish, and no further stack is dispatched.")
	for _, c := range e.comments(7) {
		assert.NotContains(t, c, "could not start")
	}
	assert.Equal(t, map[string]int{vpc: 7}, e.locks(), "the refused stack counts as never dispatched and is unlocked")
	dispatches, err := e.st.ListDispatches(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	for _, d := range dispatches {
		if d.Environment == "staging" {
			assert.Equal(t, "cancelled", d.Conclusion)
		}
	}

	e.reportAll(accepted[0], nil)
	r = e.run(apply.ID)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackApplied, staging: v1.StackPlanned, eks: v1.StackPlanned, apps: v1.StackPlanned}, stackStatuses(r))
	body := e.lastComment(7)
	assert.True(t, strings.HasPrefix(body, "**Apply stopped.**"), body)
	assert.Contains(t, body, "- Not applied: `stacks/staging/vpc`, `stacks/prod/eks`, `stacks/prod/apps`\n")
	for _, c := range e.comments(7) {
		assert.NotContains(t, c, "could not start")
	}
	assert.Len(t, e.gh.Dispatches(), 1)
}

func TestACloseBetweenTheApplyGateAndTheRunStopsTheApplyBeforeItsFirstWave(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.BeforeNext("GET /repos/{owner}/{repo}/pulls/{pull_number}/reviews", func() {
		e.gh.SetPull(repoName, gh.PullRequest{Number: 7, State: gh.IssueClosed, HeadSHA: headSHA, BaseSHA: baseSHA, User: gh.User{Login: author}})
		e.closePull(7)
	})
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)

	assert.Empty(t, e.gh.Dispatches(), "the first wave is not dispatched")
	assert.Equal(t, v1.RunFailed, e.run(apply.ID).Status)
	assert.Empty(t, e.locks(), "no apply of the pull request reached a stack")
	assert.Len(t, e.audit("apply_stopped"), 1)
	body := e.lastComment(7)
	assert.True(t, strings.HasPrefix(body, "**Apply stopped.**"), body)
	assert.Contains(t, body, "- Not applied: `stacks/prod/vpc`, `stacks/staging/vpc`, `stacks/prod/eks`, `stacks/prod/apps`\n")
}

func TestASiblingDispatchDoesNotCarryTheStackOfARefusedOne(t *testing.T) {
	const (
		dns   = "stacks/prod/dns"
		route = "POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches"
	)
	cfg := baseConfig()
	cfg.Apply.MaxParallel = 1
	e := newEnv(t, cfg)
	g := testGraph(headSHA)
	g.Stacks = append(g.Stacks, v1.Stack{Key: dns, Path: dns})
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlanGraph(7, g, "modules/vpc/main.tf", dns+"/main.tf")
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, 1))
		require.NoError(t, err)
	}
	e.gh.BeforeNext(route, func() {
		e.gh.BeforeNext(route, func() {
			e.closePull(7)
			e.gh.FailNext(route, http.StatusUnprocessableEntity, 1)
		})
	})
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	ds := e.gh.Dispatches()
	require.Len(t, ds, 1)
	require.Equal(t, []string{dns}, entryKeys(entries(t, ds[0])), "the production chunk of vpc was refused")
	sibling := e.dispatchJob(ds[0].RunID, "production")
	_, err := e.svc.GetRunForPrincipal(e.ctx, sibling, apply.ID)
	require.NoError(t, err)
	_, err = e.svc.RecordResult(e.ctx, sibling, apply.ID, vpc, applyResult(true))
	require.Error(t, err, "the dns workflow run cannot report the refused vpc stack")
	require.Equal(t, v1.StackPlanned, stackStatuses(e.run(apply.ID))[vpc])

	e.reportAll(ds[0], nil)
	e.gh.CompleteWorkflowRun(repoName, ds[0].RunID, "success")
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Equal(t, v1.StackApplied, stackStatuses(r)[dns])
	assert.Equal(t, v1.StackPlanned, stackStatuses(r)[vpc], "the dns workflow run never carried the refused vpc stack")
	assert.NotContains(t, e.locks(), vpc)
	assert.True(t, strings.HasPrefix(e.lastComment(7), "**Apply stopped.**"), e.lastComment(7))
}

func TestASiblingDispatchCannotReportAStackAbandonedBetweenItsRunAndStackReads(t *testing.T) {
	const (
		dns   = "stacks/prod/dns"
		route = "POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches"
	)
	cfg := baseConfig()
	cfg.Apply.MaxParallel = 1
	e := newEnv(t, cfg)
	g := testGraph(headSHA)
	g.Stacks = append(g.Stacks, v1.Stack{Key: dns, Path: dns})
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlanGraph(7, g, "modules/vpc/main.tf", dns+"/main.tf")
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, 1))
		require.NoError(t, err)
	}
	e.gh.BeforeNext(route, func() {
		e.gh.BeforeNext(route, func() { e.gh.FailNext(route, http.StatusServiceUnavailable, 1) })
	})
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	ds := e.gh.Dispatches()
	require.Len(t, ds, 2, "the send of the production chunk of vpc failed and waits for Reconcile")
	require.Equal(t, []string{dns}, entryKeys(entries(t, ds[0])))
	var vpcDispatch uuid.UUID
	dispatches, err := e.st.ListDispatches(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	for _, d := range dispatches {
		if d.Environment == "production" && d.SentAt == nil {
			vpcDispatch = d.ID
		}
	}
	require.NotEqual(t, uuid.Nil, vpcDispatch)
	sibling := e.dispatchJob(ds[0].RunID, "production")
	_, err = e.svc.GetRunForPrincipal(e.ctx, sibling, apply.ID)
	require.NoError(t, err)

	tx, err := e.st.Pool().Begin(e.ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(e.ctx) }()
	_, err = tx.Exec(e.ctx, `LOCK TABLE run_stacks IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)
	reported := make(chan error, 1)
	go func() {
		_, err := e.svc.RecordResult(e.ctx, sibling, apply.ID, vpc, applyResult(true))
		reported <- err
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := e.st.Pool().QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND relation = 'run_stacks'::regclass)`).Scan(&waiting)
		return err == nil && waiting
	}, 10*time.Second, 10*time.Millisecond, "the result read the run and waits to read the stack")
	_, err = tx.Exec(e.ctx, `UPDATE runs SET warnings = warnings || to_jsonb($2::text) WHERE id = $1`,
		apply.ID, "Pull request #7 was closed without merging during this apply: stacks already dispatched finish, and no further stack is dispatched.")
	require.NoError(t, err, "a close stops the run")
	tag, err := tx.Exec(e.ctx, `
		WITH d AS (UPDATE dispatches SET completed_at = now(), conclusion = 'cancelled' WHERE id = $1 RETURNING id)
		UPDATE run_stacks SET dispatch_id = NULL WHERE dispatch_id IN (SELECT id FROM d)`, vpcDispatch)
	require.NoError(t, err)
	require.Equal(t, int64(1), tag.RowsAffected(), "Reconcile abandons the unsent vpc dispatch")
	require.NoError(t, tx.Commit(e.ctx))

	require.Error(t, <-reported, "the dns workflow run cannot report the abandoned vpc stack")
	assert.Equal(t, v1.StackPlanned, stackStatuses(e.run(apply.ID))[vpc])
	_, err = e.svc.RecordResult(e.ctx, sibling, apply.ID, dns, applyResult(true))
	require.NoError(t, err, "the dns workflow run still reports its own stack")
}

func TestAStoppedApplyKeepsADispatchWhoseResendGitHubRefused(t *testing.T) {
	const route = "POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches"
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.ApplyThenFailNext(route, http.StatusBadGateway, 1)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	accepted := e.gh.Dispatches()
	require.Len(t, accepted, 2, "GitHub accepted the production send it answered with 502")

	e.gh.BeforeNext(route, func() {
		e.closePull(7)
		e.gh.FailNext(route, http.StatusUnprocessableEntity, 1)
	})
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks(), "a refused resend says nothing of the first send, so its stack stays locked")
	dispatches, err := e.st.ListDispatches(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	for _, d := range dispatches {
		assert.Nil(t, d.CompletedAt, "%s dispatch kept", d.Environment)
	}
	assert.Equal(t, v1.RunApplying, e.run(apply.ID).Status)

	require.NoError(t, e.svc.Reconcile(e.ctx))
	for _, d := range accepted {
		e.reportAll(d, nil)
	}
	r := e.run(apply.ID)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Equal(t, v1.StackApplied, stackStatuses(r)[vpc], "the workflow GitHub accepted first applied its stack")
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks())
	assert.True(t, strings.HasPrefix(e.lastComment(7), "**Apply stopped.**"), e.lastComment(7))
}

func TestAStoppedApplyKeepsAnUnsentDispatchWhileACompletedWorkflowRunIsUnattributed(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	accepted := e.gh.Dispatches()
	require.Len(t, accepted, 2)
	_, err := e.st.Pool().Exec(e.ctx, `UPDATE dispatches SET sent_at = NULL WHERE run_id = $1 AND environment = 'production'`, apply.ID)
	require.NoError(t, err, "GitHub accepted the dispatch but marking it sent failed")
	for _, d := range accepted {
		if entries(t, d)[0].Key == vpc {
			e.gh.SetJobs(repoName, d.RunID, []gh.WorkflowJob{})
			e.gh.CompleteWorkflowRun(repoName, d.RunID, "failure")
		}
	}

	e.closePull(7)
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks(), "a completed workflow run no dispatch could claim may be the production one")
	dispatches, err := e.st.ListDispatches(e.ctx, uuid.MustParse(apply.ID))
	require.NoError(t, err)
	for _, d := range dispatches {
		if d.Environment == "production" {
			assert.Nil(t, d.CompletedAt)
		}
	}

	e.clock.Advance(time.Hour)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	r := e.run(apply.ID)
	assert.Equal(t, v1.StackUnknown, stackStatuses(r)[vpc], "the dispatch times out instead")
	assert.Equal(t, map[string]int{vpc: 7, staging: 7}, e.locks())
}

func TestACloseHandledAfterTheNextWaveReadAnOpenPullRequestLeavesTheRunOnItsWave(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	wave0 := e.gh.Dispatches()
	require.Len(t, wave0, 2)
	e.reportAll(wave0[0], nil)
	e.gh.BeforeNext("GET /repos/{owner}/{repo}/pulls/{pull_number}", func() {
		e.closePull(7)
		e.openPull(7, headSHA)
	})
	e.reportAll(wave0[1], nil)

	r := e.run(apply.ID)
	assert.Equal(t, v1.RunFailed, r.Status)
	assert.Equal(t, 0, r.CurrentWave, "the stopped run does not move to a wave it never dispatches")
	assert.Len(t, e.gh.Dispatches(), 2)
	assert.True(t, strings.HasPrefix(e.lastComment(7), "**Apply stopped.**"), e.lastComment(7))
}

func TestReconcileDispatchesAWaveWhoseDispatchJobCouldNotReadThePullRequest(t *testing.T) {
	e := newEnv(t, baseConfig(), withQueue())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	wave0 := e.gh.Dispatches()
	require.Len(t, wave0, 2)
	for _, d := range wave0 {
		e.reportAll(d, nil)
	}
	jobs := e.queue.take()
	require.Len(t, jobs, 1)
	require.Equal(t, runs.JobDispatchWave, jobs[0].Kind)
	e.gh.FailNext("GET /repos/{owner}/{repo}/pulls/{pull_number}", http.StatusForbidden, 1)
	require.Error(t, e.svc.HandleJob(e.ctx, jobs[0].Kind, jobs[0].Payload), "the last try of the job could not read the pull request")
	require.Len(t, e.gh.Dispatches(), 2)
	require.Equal(t, v1.RunApplying, e.run(apply.ID).Status)

	e.clock.Advance(3 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	ds := e.gh.Dispatches()
	require.Len(t, ds, 3)
	assert.Equal(t, "1", ds[2].Inputs["wave"])
	assert.Equal(t, 1, e.run(apply.ID).CurrentWave)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	assert.Len(t, e.gh.Dispatches(), 3, "a dispatched wave is not dispatched again")
}

func TestApplyOfAMergedPullRequestDispatchesItsNextWave(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	e.gh.SetPull(repoName, gh.PullRequest{Number: 7, State: gh.IssueClosed, Merged: true, HeadSHA: headSHA, User: gh.User{Login: author}})
	for _, d := range e.gh.Dispatches() {
		e.reportAll(d, nil)
	}
	assert.Len(t, e.gh.Dispatches(), 3, "only a close without a merge stops the apply")
	assert.Empty(t, e.audit("apply_stopped"))
}

func TestLockWarningSeparatesStacksNoApplyReached(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	wave0 := e.gh.Dispatches()
	for _, d := range wave0 {
		e.reportAll(d, map[string]bool{vpc: false})
	}
	require.Equal(t, v1.RunFailed, e.applyRun(7).Status)
	require.Len(t, e.locks(), 4)

	e.closePull(7)
	body := e.lastComment(7)
	assert.Contains(t, body, "**Orchestration locks kept.**")
	assert.Contains(t, body, "2 stacks stay locked so no other pull request applies over those changes:\n\n- `stacks/prod/vpc`")
	assert.Contains(t, body, "No apply of this pull request reached 2 locked stacks it holds")
	assert.Contains(t, body, "`stackorder unlock stacks/prod/apps stacks/prod/eks`")
	assert.Len(t, e.locks(), 4, "a close after the apply ended releases nothing")
}

func TestStaleLockReminderNotDuplicatedAfterUnknownCreate(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	require.Len(t, e.locks(), 4)
	closed := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{Number: 7, State: gh.IssueClosed, HeadSHA: headSHA, User: gh.User{Login: author}})
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, closed))
	n := len(e.comments(7))

	e.clock.Advance(25 * time.Hour)
	e.gh.ApplyThenFailNext("POST /repos/{owner}/{repo}/issues/{issue_number}/comments", http.StatusBadGateway, 1)
	require.Error(t, e.svc.RemindStaleLocks(e.ctx), "a reminder GitHub applied but answered 502 surfaces the error")
	assert.Len(t, e.comments(7), n+1, "GitHub applied the reminder once")
	require.NoError(t, e.svc.RemindStaleLocks(e.ctx))
	assert.Len(t, e.comments(7), n+1, "the same day's reminder is not posted a second time after an unknown-outcome create")
}

func TestManualRunLocks(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	req := v1.CreateRunRequest{Repo: repoName, SHA: mainSHA, Mode: v1.ModeApply, Trigger: v1.TriggerManual, Stacks: []string{"./" + vpc + "/"}}
	first, err := e.svc.CreateRun(e.ctx, apiKey(), req)
	require.NoError(t, err)
	assert.Equal(t, v1.RunApplying, first.Status)
	assert.Equal(t, v1.TriggerManual, first.Run.Trigger)
	assert.Equal(t, "apikey:ci", first.Run.RequestedBy)
	require.Len(t, first.Run.Stacks, 1)
	assert.Equal(t, v1.StackPlanned, first.Run.Stacks[0].Status)
	assert.Equal(t, map[string]int{vpc: 0}, e.locks())

	createdBefore := e.m.createdRuns()
	_, err = e.svc.CreateRun(e.ctx, apiKey(), req)
	var locked *principal.LockedError
	require.ErrorAs(t, err, &locked)
	require.ErrorIs(t, err, principal.ErrLocked)
	require.Len(t, locked.Conflicts, 1)
	assert.Equal(t, vpc, locked.Conflicts[0].StackKey)
	assert.Equal(t, first.RunID, locked.Conflicts[0].RunID)
	manual, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, Mode: v1.ModeApply})
	require.NoError(t, err)
	assert.Len(t, manual, 1, "a refused manual run leaves nothing behind")
	assert.Equal(t, createdBefore, e.m.createdRuns(), "a manual run refused by a lock conflict rolls back its insert and is not counted")

	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "locked by a manual run", "a pull request cannot apply over a manual lock")

	_, err = e.svc.RecordResult(e.ctx, e.planJob(7).p, first.RunID, vpc, applyResult(true))
	require.ErrorIs(t, err, principal.ErrForbidden)
	row, err := e.svc.RecordResult(e.ctx, apiKey(), first.RunID, vpc, applyResult(true))
	require.NoError(t, err)
	assert.Equal(t, v1.StackApplied, row.Status)
	assert.Equal(t, v1.RunApplied, e.run(first.RunID).Status)
	assert.Empty(t, e.locks(), "the result releases the manual run's locks")

	_, err = e.svc.CreateRun(e.ctx, apiKey(), req)
	require.NoError(t, err)
	_, err = e.svc.CreateRun(e.ctx, apiKey(), v1.CreateRunRequest{Repo: repoName, SHA: mainSHA, Mode: v1.ModeApply, Trigger: v1.TriggerManual, Stacks: []string{"stacks/none"}})
	require.ErrorIs(t, err, principal.ErrInvalid)
}

func TestInstallationScopedKeyManualRun(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	req := v1.CreateRunRequest{Repo: repoName, SHA: mainSHA, Mode: v1.ModeApply, Trigger: v1.TriggerManual, Stacks: []string{vpc}}

	_, err := e.svc.CreateRun(e.ctx, scopedAPIKey(instID+1), req)
	require.ErrorIs(t, err, principal.ErrNotFound, "a key of another installation cannot start a run and the repo looks absent")

	run, err := e.svc.CreateRun(e.ctx, scopedAPIKey(instID), req)
	require.NoError(t, err, "a key of the repository's installation may start a manual run")
	require.Equal(t, v1.RunApplying, run.Status)

	_, err = e.svc.RecordResult(e.ctx, scopedAPIKey(instID+1), run.RunID, vpc, applyResult(true))
	require.ErrorIs(t, err, principal.ErrNotFound, "a key of another installation cannot report a result and the run looks absent")

	row, err := e.svc.RecordResult(e.ctx, scopedAPIKey(instID), run.RunID, vpc, applyResult(true))
	require.NoError(t, err)
	assert.Equal(t, v1.StackApplied, row.Status)
}

func TestDeploymentProtectionRule(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.AllowedTeams = []string{"platform"}
	e := newEnv(t, cfg)
	e.gh.SetTeamMembership("acme", "platform", applier, gh.MembershipActive)
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	ds := e.gh.Dispatches()
	require.Len(t, ds, 2)
	var prod, stage int64
	for _, d := range ds {
		if entries(t, d)[0].Environment == "production" {
			prod = d.RunID
		} else {
			stage = d.RunID
		}
	}
	e.gh.SetJobs(repoName, prod, nil)
	e.gh.SetJobs(repoName, stage, nil)

	require.NoError(t, e.svc.HandleDeploymentProtectionRule(e.ctx, e.gh.DeploymentProtectionRuleEvent(repoName, prod, "production", mainSHA)))
	bound, err := e.st.FindDispatchByWorkflowRun(e.ctx, prod)
	require.NoError(t, err, "the environment of the rule tells two dispatches with one display title apart")
	assert.Equal(t, "production", bound.Environment)
	assert.Equal(t, apply.ID, bound.RunID.String())
	decisions := e.gh.ProtectionRuleDecisions()
	require.Len(t, decisions, 1)
	assert.Equal(t, gh.DeploymentApproved, decisions[0].State)
	assert.Equal(t, "production", decisions[0].EnvironmentName)
	assert.Contains(t, decisions[0].Comment, "layer 1")
	assert.Contains(t, decisions[0].Comment, "layer 2")
	assert.Contains(t, decisions[0].Comment, vpc)

	e.gh.SetTeamMembership("acme", "platform", applier, gh.MembershipNone)
	e.clock.Advance(61 * time.Second)
	require.NoError(t, e.svc.HandleDeploymentProtectionRule(e.ctx, e.gh.DeploymentProtectionRuleEvent(repoName, stage, "staging", mainSHA)))
	decisions = e.gh.ProtectionRuleDecisions()
	require.Len(t, decisions, 2)
	assert.Equal(t, gh.DeploymentRejected, decisions[1].State)
	assert.Contains(t, decisions[1].Comment, "**Layer 1, authorization** (`stacks/staging/vpc`)")
	_, err = e.st.FindDispatchByWorkflowRun(e.ctx, stage)
	require.NoError(t, err, "an unbound dispatch is bound by its display title first")

	stranger := e.gh.AddWorkflowRun(repoName, gh.WorkflowRun{Path: ".github/workflows/stackorder-run.yml", Event: "workflow_dispatch", DisplayTitle: "manual"})
	require.NoError(t, e.svc.HandleDeploymentProtectionRule(e.ctx, e.gh.DeploymentProtectionRuleEvent(repoName, stranger.ID, "production", mainSHA)))
	decisions = e.gh.ProtectionRuleDecisions()
	require.Len(t, decisions, 3)
	assert.Equal(t, gh.DeploymentRejected, decisions[2].State)
	assert.Contains(t, decisions[2].Comment, "did not dispatch")
}

const membershipRoute = "GET /orgs/{org}/teams/{team_slug}/memberships/{username}"

func rateLimitMembership(e *env) {
	e.gh.BeforeNext(membershipRoute, func() { e.gh.RateLimitNext(time.Now().Add(time.Hour)) })
}

func TestApplyCommandReportsARateLimitedTeamCheckAsAFailure(t *testing.T) {
	for name, limit := range map[string]func(e *env){
		"primary":   rateLimitMembership,
		"secondary": func(e *env) { e.gh.BeforeNext(membershipRoute, func() { e.gh.SecondaryRateLimitNext(time.Hour) }) },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := baseConfig()
			cfg.Apply.AllowedTeams = []string{"platform"}
			e := newEnv(t, cfg)
			e.gh.SetTeamMembership("acme", "platform", applier, gh.MembershipActive)
			e.planned(7, headSHA)
			limit(e)
			e.comment(7, applier, "stackorder apply")
			body := e.lastComment(7)
			assert.Contains(t, body, "**`stackorder apply` failed.** GitHub rate limited the App's installation")
			assert.NotContains(t, body, "Members: Read")
			assert.Empty(t, e.gh.Dispatches())

			e.comment(7, applier, "stackorder apply")
			assert.NotEmpty(t, e.gh.Dispatches(), "the command goes through once the rate limit resets")
		})
	}
}

func TestApplyOnMergeRetriesARateLimitedTeamCheck(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.Mode = v1.ApplyOnMerge
	cfg.Apply.AllowedTeams = []string{"platform"}
	e := newEnv(t, cfg)
	e.gh.SetTeamMembership("acme", "platform", applier, gh.MembershipActive)
	e.planned(7, headSHA)
	before := len(e.comments(7))
	merged := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{
		Number: 7, State: gh.IssueClosed, Merged: true, MergeCommitSHA: mergeSHA, HeadSHA: headSHA, BaseSHA: baseSHA, User: gh.User{Login: author},
	})
	merged.Sender = gh.User{Login: applier}
	rateLimitMembership(e)
	err := e.svc.HandlePullRequest(e.ctx, merged)
	require.ErrorIs(t, err, gh.ErrRateLimited, "the queue retries the merge event")
	assert.Len(t, e.comments(7), before, "no refusal is posted")
	applyRuns, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModeApply})
	require.NoError(t, err)
	assert.Empty(t, applyRuns)

	require.NoError(t, e.svc.HandlePullRequest(e.ctx, merged))
	applyRuns, _, err = e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: 7, Mode: v1.ModeApply})
	require.NoError(t, err)
	assert.Len(t, applyRuns, 1, "the retried merge event applies")
}

func TestApplyOnMergeRetriesOverTheDefaultGraphFromBeforeTheMerge(t *testing.T) {
	const newerSHA = "7777777777777777777777777777777777777777"
	pushGraph := func(sha string) func(e *env, g v1.Graph) {
		return func(e *env, g v1.Graph) {
			g.SHA = sha
			gid, _, err := e.st.SaveGraph(e.ctx, repoID, &g)
			require.NoError(e.t, err)
			_, err = e.st.SetDefaultGraph(e.ctx, repoID, gid)
			require.NoError(e.t, err)
		}
	}
	tests := []struct {
		name     string
		head     string
		between  func(e *env, g v1.Graph)
		recorded bool
	}{
		{name: "retried", head: mergeSHA, between: func(*env, v1.Graph) {}, recorded: true},
		{name: "after a push records a graph", head: mergeSHA, between: pushGraph(mergeSHA), recorded: true},
		{name: "after the branch moved past the merge", head: newerSHA, between: pushGraph(newerSHA)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := baseConfig()
			cfg.Apply.Mode = v1.ApplyOnMerge
			cfg.Apply.AllowedTeams = []string{"platform"}
			e := newEnv(t, cfg)
			e.gh.SetTeamMembership("acme", "platform", applier, gh.MembershipActive)
			e.setDefaultGraph()
			_, before, err := e.st.GetDefaultGraph(e.ctx, repoID)
			require.NoError(t, err)
			g := testGraph(headSHA)
			g.Edges = slices.DeleteFunc(g.Edges, func(ed v1.Edge) bool { return ed.From == v1.StackRef(vpc) && ed.Type == v1.EdgeUsesModule })
			e.openPull(7, headSHA)
			job, runID, resp := e.startPlanGraph(7, g, vpc+"/main.tf")
			for _, a := range resp.Affected {
				_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, 1))
				require.NoError(t, err)
			}
			own := gh.ComparisonFile{Filename: "stacks/prod/vpc/main.tf", Status: "modified", SHA: "v2"}
			e.gh.SetComparison(repoName, headSHA, mergeSHA, gh.Comparison{AheadBy: 2, Files: []gh.ComparisonFile{
				own, {Filename: "modules/vpc/main.tf", Status: "modified", SHA: "m1"},
			}})
			e.gh.SetComparison(repoName, mergeSHA, headSHA, gh.Comparison{AheadBy: 1, Files: []gh.ComparisonFile{own}})
			e.gh.SetRef(repoName, "heads/main", tt.head)
			merged := e.gh.PullRequestEvent("closed", repoName, gh.PullRequest{
				Number: 7, State: gh.IssueClosed, Merged: true, MergeCommitSHA: mergeSHA, HeadSHA: headSHA, BaseSHA: baseSHA, User: gh.User{Login: author},
			})
			merged.Sender = gh.User{Login: applier}
			rateLimitMembership(e)
			require.ErrorIs(t, e.svc.HandlePullRequest(e.ctx, merged), gh.ErrRateLimited)
			_, defID, err := e.st.GetDefaultGraph(e.ctx, repoID)
			require.NoError(t, err)
			if tt.recorded {
				require.Equal(t, *e.storedRun(runID).GraphID, defID, "the failed attempt recorded the planned graph as the default graph")
			} else {
				require.Equal(t, before, defID, "the branch head is not the merge commit, so nothing was recorded")
			}
			tt.between(e, g)
			_, want, err := e.st.GetDefaultGraph(e.ctx, repoID)
			require.NoError(t, err)

			require.NoError(t, e.svc.HandlePullRequest(e.ctx, merged))
			assert.Empty(t, e.gh.Dispatches(), "the default branch changed a module its stack used before the merge")
			assert.Contains(t, e.lastComment(7), "**Layer 3, current base** (`stacks/prod/vpc`): the merge commit 5555555 differs from the planned head commit 3333333 in these stacks")
			_, defID, err = e.st.GetDefaultGraph(e.ctx, repoID)
			require.NoError(t, err)
			assert.Equal(t, want, defID, "the retry does not record the planned graph again")
		})
	}
}

func TestDeploymentProtectionRuleDefersARateLimitedTeamCheck(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.AllowedTeams = []string{"platform"}
	e := newEnv(t, cfg)
	e.gh.SetTeamMembership("acme", "platform", applier, gh.MembershipActive)
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	e.applyRun(7)
	ds := e.gh.Dispatches()
	require.NotEmpty(t, ds)
	for _, d := range ds {
		e.gh.SetJobs(repoName, d.RunID, nil)
	}
	d := ds[0]
	environment := entries(t, d)[0].Environment
	e.clock.Advance(61 * time.Second)

	rateLimitMembership(e)
	err := e.svc.HandleDeploymentProtectionRule(e.ctx, e.gh.DeploymentProtectionRuleEvent(repoName, d.RunID, environment, mainSHA))
	require.ErrorIs(t, err, gh.ErrRateLimited, "the queue retries the protection rule event")
	assert.Empty(t, e.gh.ProtectionRuleDecisions(), "no decision is made while the team check is rate limited")

	require.NoError(t, e.svc.HandleDeploymentProtectionRule(e.ctx, e.gh.DeploymentProtectionRuleEvent(repoName, d.RunID, environment, mainSHA)))
	decisions := e.gh.ProtectionRuleDecisions()
	require.Len(t, decisions, 1)
	assert.Equal(t, gh.DeploymentApproved, decisions[0].State)
}

func TestApplyGateRefusalQuotesGitHubWhenTheTeamCheckIsForbidden(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.AllowedTeams = []string{"platform"}
	e := newEnv(t, cfg)
	e.gh.SetTeamMembership("acme", "platform", applier, gh.MembershipActive)
	e.planned(7, headSHA)
	e.gh.FailNextWithMessage(membershipRoute, http.StatusForbidden, 1, "Resource not accessible by integration")
	e.comment(7, applier, "stackorder apply")
	body := e.lastComment(7)
	assert.Contains(t, body, "**`stackorder apply` was refused.**")
	assert.Contains(t, body, `**Layer 1, authorization**`)
	assert.Contains(t, body, `team membership could not be checked (GitHub: "Resource not accessible by integration"); the App needs the Members: Read permission for apply.allowed_teams`)
	assert.Empty(t, e.gh.Dispatches())
}

func TestStacklessFirstContactBindsOnlyTheDispatchItsJobsCarry(t *testing.T) {
	const dns = "stacks/prod/dns"
	setup := func(t *testing.T) (*env, string, ghfake.Dispatch, ghfake.Dispatch) {
		cfg := baseConfig()
		cfg.Apply.MaxParallel = 1
		e := newEnv(t, cfg)
		g := testGraph(headSHA)
		g.Stacks = append(g.Stacks, v1.Stack{Key: dns, Path: dns})
		e.openPull(7, headSHA)
		job, runID, resp := e.startPlanGraph(7, g, "modules/vpc/main.tf", dns+"/main.tf")
		for _, a := range resp.Affected {
			_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, 1))
			require.NoError(t, err)
		}
		e.comment(7, applier, "stackorder apply")
		apply := e.applyRun(7)
		var p0, p1 *ghfake.Dispatch
		for _, d := range e.gh.Dispatches() {
			switch entryKeys(entries(t, d))[0] {
			case dns:
				p0 = &d
			case vpc:
				p1 = &d
			}
		}
		require.NotNil(t, p0)
		require.NotNil(t, p1)
		return e, apply.ID, *p0, *p1
	}
	duplicate := func(e *env, applyID string, of ghfake.Dispatch) int64 {
		dup := e.gh.AddWorkflowRun(repoName, gh.WorkflowRun{Path: ".github/workflows/stackorder-run.yml", Event: "workflow_dispatch",
			DisplayTitle: "stackorder apply " + applyID + " wave 0"})
		e.gh.SetJobs(repoName, dup.ID, matrixJobs(of))
		return dup.ID
	}
	boundTo := func(e *env, workflowRunID int64) []string {
		d, err := e.st.FindDispatchByWorkflowRun(e.ctx, workflowRunID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		require.NoError(e.t, err)
		rows, err := e.st.GetRunStacks(e.ctx, d.RunID)
		require.NoError(e.t, err)
		var keys []string
		for _, rs := range rows {
			if rs.DispatchID != nil && *rs.DispatchID == d.ID {
				keys = append(keys, rs.Key)
			}
		}
		return keys
	}

	t.Run("the sibling chunk is still unbound", func(t *testing.T) {
		e, applyID, p0, p1 := setup(t)
		require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("requested", repoName, gh.WorkflowRun{ID: p0.RunID})))
		require.Equal(t, []string{dns}, boundTo(e, p0.RunID))
		dup := duplicate(e, applyID, p0)
		_, err := e.svc.GetRunForPrincipal(e.ctx, e.dispatchJob(dup, "production"), applyID)
		require.ErrorIs(t, err, principal.ErrForbidden, "a duplicated dispatch's jobs are refused")
		assert.Nil(t, boundTo(e, dup))
		_, err = e.svc.GetRunForPrincipal(e.ctx, e.dispatchJob(p1.RunID, "production"), applyID)
		require.NoError(t, err, "the real sibling chunk keeps its dispatch")
		assert.Equal(t, []string{vpc}, boundTo(e, p1.RunID))
	})

	t.Run("both chunks are unbound", func(t *testing.T) {
		e, applyID, p0, p1 := setup(t)
		_, err := e.svc.GetRunForPrincipal(e.ctx, e.dispatchJob(p1.RunID, "production"), applyID)
		require.NoError(t, err)
		assert.Equal(t, []string{vpc}, boundTo(e, p1.RunID), "the jobs of the workflow run choose its dispatch")
		_, err = e.svc.GetRunForPrincipal(e.ctx, e.dispatchJob(p0.RunID, "production"), applyID)
		require.NoError(t, err)
		assert.Equal(t, []string{dns}, boundTo(e, p0.RunID))
		dup := duplicate(e, applyID, p0)
		_, err = e.svc.GetRunForPrincipal(e.ctx, e.dispatchJob(dup, "production"), applyID)
		require.ErrorIs(t, err, principal.ErrForbidden)
	})

	t.Run("a stack no dispatch carries", func(t *testing.T) {
		e, applyID, _, p1 := setup(t)
		e.undispatch(applyID, dns, 0)
		job := e.dispatchJob(p1.RunID, "production")
		_, err := e.svc.RecordResult(e.ctx, job, applyID, dns, applyResult(true))
		require.NoError(t, err)
		assert.Equal(t, []string{vpc}, boundTo(e, p1.RunID), "the jobs of the workflow run choose its dispatch, not the order of the chunks")
		_, err = e.svc.RecordResult(e.ctx, job, applyID, vpc, applyResult(true))
		require.NoError(t, err, "the job still reports the stack its dispatch carries")
	})
}

func TestResultFromAnotherWaveIsRefused(t *testing.T) {
	applying := func(t *testing.T, command string) (*env, string, ghfake.Dispatch) {
		t.Helper()
		e := newEnv(t, baseConfig())
		e.planned(7, headSHA)
		e.comment(7, applier, command)
		apply := e.applyRun(7)
		for _, d := range e.gh.Dispatches() {
			if entries(t, d)[0].Environment == "production" {
				return e, apply.ID, d
			}
		}
		t.Fatal("wave 0 has no production dispatch")
		return nil, "", ghfake.Dispatch{}
	}

	refused := []struct {
		name    string
		command string
		key     string
		bound   bool
		status  v1.StackStatus
	}{
		{"a stack of wave 1 on the job's first contact", "stackorder apply", eks, false, v1.StackPlanned},
		{"a stack of wave 1 once the job is bound", "stackorder apply", eks, true, v1.StackPlanned},
		{"a stack of wave 2 once the job is bound", "stackorder apply", apps, true, v1.StackPlanned},
		{"a stack a subset skips on the job's first contact", "stackorder apply " + vpc, eks, false, v1.StackSkipped},
		{"a stack a subset skips once the job is bound", "stackorder apply " + vpc, apps, true, v1.StackSkipped},
	}
	for _, tt := range refused {
		t.Run(tt.name, func(t *testing.T) {
			e, applyID, prod := applying(t, tt.command)
			require.Equal(t, tt.status, stackStatuses(e.run(applyID))[tt.key])
			job := e.dispatchJob(prod.RunID, "production")
			if tt.bound {
				_, err := e.svc.GetRunForPrincipal(e.ctx, job, applyID)
				require.NoError(t, err)
			}
			_, err := e.svc.RecordResult(e.ctx, job, applyID, tt.key, applyResult(true))
			require.ErrorIs(t, err, principal.ErrForbidden, "a job of wave 0 cannot report %s", tt.key)
			assert.Equal(t, tt.status, stackStatuses(e.run(applyID))[tt.key])
			_, err = e.svc.RecordResult(e.ctx, job, applyID, vpc, applyResult(true))
			require.NoError(t, err, "the job still reports the stack its dispatch carries")
			assert.Equal(t, v1.StackApplied, stackStatuses(e.run(applyID))[vpc])
		})
	}

	t.Run("a job of the stack's wave reports it", func(t *testing.T) {
		e, applyID, _ := applying(t, "stackorder apply")
		for _, d := range e.gh.Dispatches() {
			e.reportAll(d, nil)
		}
		wave1 := e.dispatchesFrom(2)
		require.Len(t, wave1, 1)
		e.undispatch(applyID, eks, 1)
		job := e.dispatchJob(wave1[0].RunID, "production")
		_, err := e.svc.GetRunForPrincipal(e.ctx, job, applyID)
		require.NoError(t, err)
		_, err = e.svc.RecordResult(e.ctx, job, applyID, eks, applyResult(true))
		require.NoError(t, err, "a stack no dispatch carries is reported by a job of its wave and environment")
		assert.Equal(t, v1.StackApplied, stackStatuses(e.run(applyID))[eks])
	})

	unaffected := []struct {
		name  string
		start func(e *env)
		res   v1.StackResult
	}{
		{"a plan dispatch", func(e *env) {
			e.comment(7, applier, "stackorder plan "+vpc+" "+eks)
		}, planResult(eks, headSHA, 1)},
		{"a drift dispatch", func(e *env) {
			st, err := e.st.GetStackByKey(e.ctx, repoID, eks)
			require.NoError(e.t, err)
			require.NoError(e.t, e.svc.RunDriftStack(e.ctx, repoID, st.ID.String()))
		}, v1.StackResult{Mode: v1.ModeDrift, Status: v1.ResultSuccess, Summary: &v1.PlanSummary{}}},
	}
	for _, tt := range unaffected {
		t.Run(tt.name+" reports a stack of any wave", func(t *testing.T) {
			e := newEnv(t, baseConfig())
			e.planned(7, headSHA)
			tt.start(e)
			ds := e.gh.Dispatches()
			require.Len(t, ds, 1)
			d := ds[0]
			require.Equal(t, "0", d.Inputs["wave"])
			runID := d.Inputs["run_id"]
			e.undispatch(runID, eks, 1)
			job := e.dispatchJob(d.RunID, v1.DefaultEnvironment)
			_, err := e.svc.GetRunForPrincipal(e.ctx, job, runID)
			require.NoError(t, err)
			_, err = e.svc.RecordResult(e.ctx, job, runID, eks, tt.res)
			require.NoError(t, err, "a run of one dispatch binds its job to every stack of the run")
			assert.Equal(t, v1.StackPlanned, stackStatuses(e.run(runID))[eks])
		})
	}
}

func TestDeploymentProtectionRuleVetsOnlyTheStacksOfASubset(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.AllowedTeams = []string{"platform"}
	e := newEnv(t, cfg)
	e.gh.SetTeamMembership("acme", "platform", applier, gh.MembershipActive)
	g := testGraph(mainSHA)
	for i := range g.Stacks {
		if g.Stacks[i].Key == eks {
			g.Stacks[i].Config = &v1.StackConfig{Apply: &v1.StackApplyConfig{AllowedTeams: []string{"acme/platform-prod"}}}
		}
	}
	id, _, err := e.st.SaveGraph(e.ctx, repoID, &g)
	require.NoError(t, err)
	_, err = e.st.SetDefaultGraph(e.ctx, repoID, id)
	require.NoError(t, err)
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply "+vpc)
	ds := e.gh.Dispatches()
	require.Len(t, ds, 1)
	require.Equal(t, []string{vpc}, entryKeys(entries(t, ds[0])))
	e.gh.SetJobs(repoName, ds[0].RunID, nil)

	require.NoError(t, e.svc.HandleDeploymentProtectionRule(e.ctx, e.gh.DeploymentProtectionRuleEvent(repoName, ds[0].RunID, "production", mainSHA)))
	decisions := e.gh.ProtectionRuleDecisions()
	require.Len(t, decisions, 1)
	assert.Equal(t, gh.DeploymentApproved, decisions[0].State, decisions[0].Comment)
	assert.Contains(t, decisions[0].Comment, "production deployment of "+vpc+" for run", "skipped stacks are not named as deployed")
}

func TestDeploymentProtectionRuleRefusesAPullRequestConvertedToDraft(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	ds := e.gh.Dispatches()
	require.NotEmpty(t, ds)
	e.gh.SetJobs(repoName, ds[0].RunID, nil)
	env := entries(t, ds[0])[0].Environment
	e.gh.SetPull(repoName, gh.PullRequest{Number: 7, State: gh.IssueOpen, Draft: true, HeadSHA: headSHA, HeadRef: "feature", BaseSHA: baseSHA,
		User: gh.User{Login: author}, Mergeable: ptr(true), MergeableState: "draft"})

	require.NoError(t, e.svc.HandleDeploymentProtectionRule(e.ctx, e.gh.DeploymentProtectionRuleEvent(repoName, ds[0].RunID, env, mainSHA)))
	decisions := e.gh.ProtectionRuleDecisions()
	require.Len(t, decisions, 1)
	assert.Equal(t, gh.DeploymentRejected, decisions[0].State)
	assert.Contains(t, decisions[0].Comment, "**Layer 2, approvals**")
	assert.Contains(t, decisions[0].Comment, "the pull request is a draft; mark it ready for review before applying")
}

func TestDeploymentProtectionRuleRefusesFinishedWork(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	decide := func(runID int64, env string) ghfake.ProtectionRuleDecision {
		t.Helper()
		n := len(e.gh.ProtectionRuleDecisions())
		require.NoError(t, e.svc.HandleDeploymentProtectionRule(e.ctx, e.gh.DeploymentProtectionRuleEvent(repoName, runID, env, mainSHA)))
		ds := e.gh.ProtectionRuleDecisions()
		require.Len(t, ds, n+1)
		return ds[n]
	}

	e.comment(7, applier, "stackorder plan "+eks)
	plan := e.gh.Dispatches()[0]
	assert.Equal(t, gh.DeploymentApproved, decide(plan.RunID, v1.DefaultEnvironment).State)
	assert.Equal(t, gh.DeploymentRejected, decide(plan.RunID, "production").State,
		"a plan dispatch deploys to the default environment only, even once it is bound")
	_, err := e.svc.RecordResult(e.ctx, e.dispatchJob(plan.RunID, v1.DefaultEnvironment), plan.Inputs["run_id"], eks, planResult(eks, headSHA, 1))
	require.NoError(t, err)
	e.succeedJobs(plan)

	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	ds := e.dispatchesFrom(1)
	require.Len(t, ds, 2)
	prod, stage := ds[0], ds[1]
	if entries(t, prod)[0].Environment != "production" {
		prod, stage = stage, prod
	}
	e.reportAll(stage, nil)
	e.gh.CompleteWorkflowRun(repoName, stage.RunID, gh.ConclusionSuccess)
	require.NoError(t, e.svc.HandleWorkflowRun(e.ctx, e.gh.WorkflowRunEvent("completed", repoName, gh.WorkflowRun{ID: stage.RunID})))
	rerun := decide(stage.RunID, "staging")
	assert.Equal(t, gh.DeploymentRejected, rerun.State, "a re-run of a completed dispatch is not vouched for")
	assert.Contains(t, rerun.Comment, "already completed")

	_, err = e.svc.RecordResult(e.ctx, e.dispatchJob(prod.RunID, "production"), apply.ID, vpc, applyResult(false))
	require.NoError(t, err)
	require.Equal(t, v1.RunFailed, e.run(apply.ID).Status)
	late := decide(prod.RunID, "production")
	assert.Equal(t, gh.DeploymentRejected, late.State, "a finished run deploys nothing more")
	assert.Contains(t, late.Comment, "already failed")
}

func TestUnlock(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.gh.SetCollaboratorPermission(repoName, "reader", "read")
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	require.Len(t, e.locks(), 4)

	_, err := e.svc.UnlockByKey(e.ctx, "reader", v1.UnlockRequest{Repo: repoName, StackKey: vpc})
	require.ErrorIs(t, err, principal.ErrForbidden)
	_, err = e.svc.UnlockByKey(e.ctx, applier, v1.UnlockRequest{Repo: repoName})
	require.ErrorIs(t, err, principal.ErrInvalid)

	resp, err := e.svc.UnlockByKey(e.ctx, applier, v1.UnlockRequest{Repo: repoName, StackKey: vpc, Reason: "runner died", ForceState: true})
	require.NoError(t, err)
	require.Len(t, resp.Released, 1)
	assert.Equal(t, vpc, resp.Released[0].StackKey)
	assert.Equal(t, 7, resp.Released[0].PRNumber)
	rows := e.audit("unlock")
	require.Len(t, rows, 1)
	assert.Equal(t, applier, rows[0].Actor)
	assert.Equal(t, true, rows[0].Details["force_state"])
	assert.Equal(t, "runner died", rows[0].Details["reason"])
	body := e.lastComment(7)
	assert.Contains(t, body, "Released 1 orchestration lock at the request of @octocat")
	assert.Contains(t, body, "--force-state")

	again, err := e.svc.UnlockByKey(e.ctx, applier, v1.UnlockRequest{Repo: repoName, StackKey: vpc})
	require.NoError(t, err)
	assert.Empty(t, again.Released, "unlocking twice releases nothing")

	st, err := e.st.GetStackByKey(e.ctx, repoID, eks)
	require.NoError(t, err)
	byID, err := e.svc.Unlock(e.ctx, "apikey:ops", st.ID.String(), v1.UnlockRequest{})
	require.NoError(t, err)
	require.Len(t, byID.Released, 1)

	e.comment(7, applier, "stackorder unlock")
	assert.Contains(t, e.lastComment(7), "Released 2 orchestration locks")
	assert.Empty(t, e.locks())
	assert.Len(t, e.audit("unlock"), 4)
}

func TestUnlockNeedsTheStacksAllowedTeams(t *testing.T) {
	const dev = "dev"
	cfg := baseConfig()
	cfg.Apply.AllowedTeams = []string{"platform"}
	e := newEnv(t, cfg)
	e.gh.SetCollaboratorPermission(repoName, dev, "write")
	for _, login := range []string{applier, dev} {
		e.gh.SetTeamMembership("acme", "platform", login, gh.MembershipActive)
	}
	e.gh.SetTeamMembership("acme", "platform-prod", applier, gh.MembershipActive)
	g := testGraph(mainSHA)
	for i := range g.Stacks {
		if g.Stacks[i].Key == vpc {
			g.Stacks[i].Config = &v1.StackConfig{Apply: &v1.StackApplyConfig{AllowedTeams: []string{"acme/platform-prod"}}}
		}
	}
	id, _, err := e.st.SaveGraph(e.ctx, repoID, &g)
	require.NoError(t, err)
	_, err = e.st.SetDefaultGraph(e.ctx, repoID, id)
	require.NoError(t, err)
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	require.Len(t, e.locks(), 4)

	_, err = e.svc.UnlockByKey(e.ctx, dev, v1.UnlockRequest{Repo: repoName, StackKey: vpc, Reason: "stuck"})
	require.ErrorIs(t, err, principal.ErrForbidden, "push permission alone does not release a stack the person may not apply")
	assert.Contains(t, err.Error(), "dev is not an active member of `acme/platform-prod`, which apply.allowed_teams requires")
	assert.Equal(t, 7, e.locks()[vpc])
	assert.Empty(t, e.audit("unlock"))

	resp, err := e.svc.UnlockByKey(e.ctx, dev, v1.UnlockRequest{Repo: repoName, StackKey: eks, Reason: "stuck"})
	require.NoError(t, err, "a member of the stack's allowed team unlocks it")
	require.Len(t, resp.Released, 1)

	e.comment(7, dev, "stackorder unlock "+vpc)
	body := e.lastComment(7)
	assert.Contains(t, body, "**Kept 1 orchestration lock.**")
	assert.Contains(t, body, "**Layer 1, authorization** (`"+vpc+"`): dev is not an active member of `acme/platform-prod`")
	assert.NotContains(t, body, "Released")
	assert.Equal(t, 7, e.locks()[vpc])

	e.comment(7, dev, "stackorder unlock")
	body = e.lastComment(7)
	assert.Contains(t, body, "Released 2 orchestration locks at the request of @dev")
	assert.Contains(t, body, "**Kept 1 orchestration lock.**")
	assert.Equal(t, map[string]int{vpc: 7}, e.locks(), "the permitted locks go and the refused one stays")
	var refusals []store.AuditEntry
	for _, r := range e.audit("command") {
		if r.Details["verb"] == "unlock" && r.Details["accepted"] == false {
			refusals = append(refusals, r)
		}
	}
	require.Len(t, refusals, 2)
	for _, r := range refusals {
		assert.Contains(t, r.Details["reason"], "kept "+vpc+": dev is not an active member of `acme/platform-prod`")
	}
	assert.Len(t, e.audit("unlock"), 3)

	e.gh.SetCollaboratorPermission(repoName, "newcomer", "write")
	e.gh.FailNextWithMessage(membershipRoute, http.StatusForbidden, 1, "Resource not accessible by integration")
	_, err = e.svc.UnlockByKey(e.ctx, "newcomer", v1.UnlockRequest{Repo: repoName, StackKey: vpc})
	require.ErrorIs(t, err, principal.ErrForbidden)
	assert.Contains(t, err.Error(), "the App needs the Members: Read permission for apply.allowed_teams")

	_, err = e.svc.UnlockByKey(e.ctx, applier, v1.UnlockRequest{Repo: repoName, StackKey: vpc})
	require.NoError(t, err, "a member of the stack's narrower team unlocks it")
	assert.Empty(t, e.locks())
}

func TestUnlockWithAnAPIKeyIgnoresAllowedTeams(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.AllowedTeams = []string{"platform"}
	e := newEnv(t, cfg)
	e.gh.SetTeamMembership("acme", "platform", applier, gh.MembershipActive)
	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	require.Len(t, e.locks(), 4)

	resp, err := e.svc.UnlockByKey(e.ctx, "apikey:ops", v1.UnlockRequest{Repo: repoName, StackKey: vpc})
	require.NoError(t, err, "an API key stays the way to release a lock when no team member is available")
	require.Len(t, resp.Released, 1)
}

func TestHumanAuditRowsNameTheirRepository(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.gh.SetCollaboratorPermission(repoName, "reader", "read")
	planRun := e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	e.comment(7, "reader", "stackorder help")
	_, err := e.svc.UnlockByKey(e.ctx, applier, v1.UnlockRequest{Repo: repoName, StackKey: vpc, Reason: "runner died"})
	require.NoError(t, err)
	st, err := e.st.GetStackByKey(e.ctx, repoID, eks)
	require.NoError(t, err)
	_, err = e.svc.Unlock(e.ctx, "apikey:ops", st.ID.String(), v1.UnlockRequest{})
	require.NoError(t, err)
	e.comment(7, applier, "stackorder unlock")
	_, err = e.svc.Rerun(e.ctx, applier, planRun)
	require.NoError(t, err)
	for range 11 {
		e.comment(8, applier, "stackorder help")
	}

	rows, _, err := e.st.ListAudit(e.ctx, store.AuditFilter{Limit: 500})
	require.NoError(t, err)
	seen := map[string]int{}
	for _, r := range rows {
		switch r.Action {
		case "unlock":
			key, _ := r.Details["stack"].(string)
			assert.Equal(t, v1.QualifiedStackKey(repoName, key), r.Target, "an unlock names the stack as owner/repo//key")
		case "rerun", "command", "command_ignored", "command_rate_limited":
			assert.Equal(t, repoName, r.Target, "%s names the repository", r.Action)
			assert.NotNil(t, r.Details["pr"], "%s keeps its pull request", r.Action)
		default:
			continue
		}
		assert.Equal(t, repoName, r.Details["repo"], "%s carries details.repo", r.Action)
		seen[r.Action]++
	}
	assert.Equal(t, map[string]int{"unlock": 4, "rerun": 1, "command": 13, "command_ignored": 1, "command_rate_limited": 1}, seen)

	help := e.comment(7, applier, "stackorder help")
	assert.Equal(t, []string{gh.ReactionEyes}, e.gh.Reactions(help.ID),
		"the rate limit of another pull request of the same repository leaves this one alone")
}

func TestCrossRepoPlanIsRetriedAfterAFailedFirstAttempt(t *testing.T) {
	e := newEnv(t, baseConfig())
	const downstream = "acme/apps"
	e.gh.SetRepo(downstream, gh.Repository{ID: 300, DefaultBranch: "main"})
	e.gh.AddInstallation(instID, "acme", downstream)
	e.gh.SetRef(downstream, "heads/main", baseSHA)
	down, err := e.st.UpsertRepo(e.ctx, store.RepoParams{ID: 300, InstallationID: instID, FullName: downstream, DefaultBranch: "main"})
	require.NoError(t, err)
	_, _, err = e.st.SaveGraph(e.ctx, down.ID, &v1.Graph{Repo: downstream, SHA: baseSHA, Stacks: []v1.Stack{{Key: "stacks/api", Path: "stacks/api"}}})
	require.NoError(t, err)
	job := runs.CrossRepoPlanJob{Repo: downstream, StackKeys: []string{"stacks/api"}, UpstreamRunID: uuid.NewString()}
	downstreamRuns := func() int {
		rs, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: down.ID, Mode: v1.ModePlan})
		require.NoError(t, err)
		return len(rs)
	}

	e.gh.FailNext("GET /repos/{owner}/{repo}/contents/{path...}", http.StatusServiceUnavailable, 5)
	require.Error(t, e.svc.RunCrossRepoPlan(e.ctx, job))
	assert.Zero(t, downstreamRuns())
	assert.Empty(t, e.m.createdRuns(), "a cross-repo plan that fails before inserting a run counts nothing")

	require.NoError(t, e.svc.RunCrossRepoPlan(e.ctx, job))
	assert.Equal(t, 1, downstreamRuns(), "the retry plans what the failed attempt did not")
	created := e.m.createdRuns()
	assert.Equal(t, []string{"plan/push"}, created, "the cross-repo plan is counted once when it is created")
	require.NoError(t, e.svc.RunCrossRepoPlan(e.ctx, job))
	assert.Equal(t, 1, downstreamRuns(), "the plan is still started once per upstream run")
	assert.Equal(t, created, e.m.createdRuns(), "a cross-repo plan already claimed by an earlier attempt rolls back and is not counted")
}

func TestCrossRepoPlanFollowsTheStacksAFailedApplyApplied(t *testing.T) {
	cfg := baseConfig()
	cfg.Propagate.CrossRepo = v1.CrossRepoPlan
	e := newEnv(t, cfg, withQueue())
	const downstream = "acme/apps"
	e.gh.SetRepo(downstream, gh.Repository{ID: 300, DefaultBranch: "main"})
	e.gh.AddInstallation(instID, "acme", downstream)
	down, err := e.st.UpsertRepo(e.ctx, store.RepoParams{ID: 300, InstallationID: instID, FullName: downstream, DefaultBranch: "main"})
	require.NoError(t, err)
	_, _, err = e.st.SaveGraph(e.ctx, down.ID, &v1.Graph{
		Repo: downstream, SHA: baseSHA,
		Stacks: []v1.Stack{
			{Key: "stacks/api", Path: "stacks/api"},
			{Key: "acme/infra//" + vpc, Path: vpc, Repo: repoName, External: true},
		},
		Edges: []v1.Edge{{From: v1.StackRef("stacks/api"), To: v1.StackRef("acme/infra//" + vpc), Type: v1.EdgeDependsOn}},
	})
	require.NoError(t, err)

	e.planned(7, headSHA)
	e.comment(7, applier, "stackorder apply")
	var kept []queuedJob
	reported := map[int64]bool{}
	for progressed := true; progressed; {
		progressed = false
		for _, d := range e.gh.Dispatches() {
			if !reported[d.RunID] {
				reported[d.RunID] = true
				e.reportAll(d, map[string]bool{eks: false})
				progressed = true
			}
		}
		for _, j := range e.queue.take() {
			if j.Kind != runs.JobDispatchWave {
				kept = append(kept, j)
				continue
			}
			require.NoError(t, e.svc.HandleJob(e.ctx, j.Kind, j.Payload))
			progressed = true
		}
	}
	apply := e.applyRun(7)
	require.Equal(t, v1.RunFailed, apply.Status)
	require.Equal(t, v1.StackApplied, stackStatuses(apply)[vpc])
	require.Len(t, kept, 1, "vpc applied, so its downstream dependents are planned")
	assert.Equal(t, runs.JobCrossRepoPlan, kept[0].Kind)
	var cj runs.CrossRepoPlanJob
	require.NoError(t, json.Unmarshal(kept[0].Payload, &cj))
	assert.Equal(t, runs.CrossRepoPlanJob{Repo: downstream, StackKeys: []string{"stacks/api"}, UpstreamRunID: apply.ID}, cj)
}

func (e *env) crossRepoDownstream(repo string, deps map[string]string) {
	e.t.Helper()
	e.gh.SetRepo(repo, gh.Repository{ID: 300, DefaultBranch: "main"})
	e.gh.AddInstallation(instID, "acme", repo)
	down, err := e.st.UpsertRepo(e.ctx, store.RepoParams{ID: 300, InstallationID: instID, FullName: repo, DefaultBranch: "main"})
	require.NoError(e.t, err)
	g := &v1.Graph{Repo: repo, SHA: baseSHA}
	for _, from := range slices.Sorted(maps.Keys(deps)) {
		to := deps[from]
		g.Stacks = append(g.Stacks, v1.Stack{Key: from, Path: from},
			v1.Stack{Key: "acme/infra//" + to, Path: to, Repo: repoName, External: true})
		g.Edges = append(g.Edges, v1.Edge{From: v1.StackRef(from), To: v1.StackRef("acme/infra//" + to), Type: v1.EdgeDependsOn})
	}
	_, _, err = e.st.SaveGraph(e.ctx, down.ID, g)
	require.NoError(e.t, err)
}

func (e *env) applyReporting(pr int, result func(key string) v1.StackResult) (v1.Run, []queuedJob) {
	e.t.Helper()
	e.comment(pr, applier, "stackorder apply")
	var kept []queuedJob
	reported := map[int64]bool{}
	for progressed := true; progressed; {
		progressed = false
		for _, d := range e.gh.Dispatches() {
			if reported[d.RunID] {
				continue
			}
			reported[d.RunID] = true
			progressed = true
			for _, en := range entries(e.t, d) {
				p := e.dispatchJob(d.RunID, en.Environment)
				_, err := e.svc.GetRunForPrincipal(e.ctx, p, d.Inputs["run_id"])
				require.NoError(e.t, err)
				_, err = e.svc.RecordResult(e.ctx, p, d.Inputs["run_id"], en.Key, result(en.Key))
				require.NoError(e.t, err, "result of %s", en.Key)
			}
		}
		for _, j := range e.queue.take() {
			if j.Kind != runs.JobDispatchWave {
				kept = append(kept, j)
				continue
			}
			require.NoError(e.t, e.svc.HandleJob(e.ctx, j.Kind, j.Payload))
			progressed = true
		}
	}
	apply := e.applyRun(pr)
	require.Equal(e.t, v1.RunApplied, apply.Status)
	return apply, kept
}

func crossRepoPlans(t *testing.T, jobs []queuedJob) []runs.CrossRepoPlanJob {
	t.Helper()
	var out []runs.CrossRepoPlanJob
	for _, j := range jobs {
		if j.Kind != runs.JobCrossRepoPlan {
			continue
		}
		var cj runs.CrossRepoPlanJob
		require.NoError(t, json.Unmarshal(j.Payload, &cj))
		out = append(out, cj)
	}
	return out
}

func unchangedApply() v1.StackResult {
	return v1.StackResult{Mode: v1.ModeApply, Status: v1.ResultSuccess, Summary: &v1.PlanSummary{}, DurationMS: 2000}
}

func TestCrossRepoPlanSkipsAnApplyThatChangedNothing(t *testing.T) {
	cfg := baseConfig()
	cfg.Propagate.CrossRepo = v1.CrossRepoPlan
	e := newEnv(t, cfg, withQueue())
	e.crossRepoDownstream("acme/apps", map[string]string{"stacks/api": vpc})
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlan(7, headSHA)
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, 0))
		require.NoError(t, err)
	}

	apply, kept := e.applyReporting(7, func(string) v1.StackResult { return unchangedApply() })
	require.Equal(t, v1.StackApplied, stackStatuses(apply)[vpc], "a directly changed stack is applied even when its plan is empty")
	assert.Empty(t, crossRepoPlans(t, kept), "an apply that changed nothing plans no downstream stack")
}

func TestCrossRepoPlanFollowsAnApplyThatChangedOnlyOutputs(t *testing.T) {
	cfg := baseConfig()
	cfg.Propagate.CrossRepo = v1.CrossRepoPlan
	e := newEnv(t, cfg, withQueue())
	e.crossRepoDownstream("acme/apps", map[string]string{"stacks/api": vpc})
	e.planned(7, headSHA)

	apply, kept := e.applyReporting(7, func(key string) v1.StackResult {
		res := unchangedApply()
		if key == vpc {
			res.Summary.OutputChanges = 1
		}
		return res
	})
	assert.Equal(t, []runs.CrossRepoPlanJob{{Repo: "acme/apps", StackKeys: []string{"stacks/api"}, UpstreamRunID: apply.ID}},
		crossRepoPlans(t, kept))
}

func TestCrossRepoPlanFollowsOnlyTheStacksWhoseApplyChangedSomething(t *testing.T) {
	cfg := baseConfig()
	cfg.Propagate.CrossRepo = v1.CrossRepoPlan
	e := newEnv(t, cfg, withQueue())
	e.crossRepoDownstream("acme/apps", map[string]string{"stacks/api": vpc, "stacks/web": staging})
	e.planned(7, headSHA)

	apply, kept := e.applyReporting(7, func(key string) v1.StackResult {
		if key == staging {
			return unchangedApply()
		}
		return applyResult(true)
	})
	statuses := stackStatuses(apply)
	require.Equal(t, v1.StackApplied, statuses[vpc])
	require.Equal(t, v1.StackApplied, statuses[staging])
	assert.Equal(t, []runs.CrossRepoPlanJob{{Repo: "acme/apps", StackKeys: []string{"stacks/api"}, UpstreamRunID: apply.ID}},
		crossRepoPlans(t, kept))
}

func TestCrossRepoPlanJob(t *testing.T) {
	cfg := baseConfig()
	cfg.Propagate.CrossRepo = v1.CrossRepoPlan
	e := newEnv(t, cfg, withQueue())
	const downstream = "acme/apps"
	e.gh.SetRepo(downstream, gh.Repository{ID: 300, DefaultBranch: "main"})
	e.gh.AddInstallation(instID, "acme", downstream)
	e.gh.SetRef(downstream, "heads/main", baseSHA)
	down, err := e.st.UpsertRepo(e.ctx, store.RepoParams{ID: 300, InstallationID: instID, FullName: downstream, DefaultBranch: "main"})
	require.NoError(t, err)
	_, _, err = e.st.SaveGraph(e.ctx, down.ID, &v1.Graph{
		Repo: downstream, SHA: baseSHA,
		Stacks: []v1.Stack{
			{Key: "stacks/api", Path: "stacks/api"},
			{Key: "stacks/web", Path: "stacks/web"},
			{Key: "acme/infra//" + vpc, Path: vpc, Repo: repoName, External: true},
		},
		Edges: []v1.Edge{{From: v1.StackRef("stacks/api"), To: v1.StackRef("acme/infra//" + vpc), Type: v1.EdgeDependsOn}},
	})
	require.NoError(t, err)

	e.openPull(7, headSHA)
	job, runID, resp := e.startPlan(7, headSHA)
	assert.Equal(t, []string{"acme/apps//stacks/api"}, resp.External)
	assert.Contains(t, e.run(runID).Warnings, "external dependent acme/apps//stacks/api is not scheduled by this run")
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, 1))
		require.NoError(t, err)
	}
	e.comment(7, applier, "stackorder apply")
	var kept []queuedJob
	reported := map[int64]bool{}
	for progressed := true; progressed; {
		progressed = false
		for _, d := range e.gh.Dispatches() {
			if d.Repo == repoName && !reported[d.RunID] {
				reported[d.RunID] = true
				e.reportAll(d, nil)
				progressed = true
			}
		}
		for _, j := range e.queue.take() {
			if j.Kind != runs.JobDispatchWave {
				kept = append(kept, j)
				continue
			}
			require.NoError(t, e.svc.HandleJob(e.ctx, j.Kind, j.Payload))
			progressed = true
		}
	}
	assert.Equal(t, v1.RunApplied, e.applyRun(7).Status)
	jobs := kept
	require.Len(t, jobs, 1)
	assert.Equal(t, runs.JobCrossRepoPlan, jobs[0].Kind)
	var cj runs.CrossRepoPlanJob
	require.NoError(t, json.Unmarshal(jobs[0].Payload, &cj))
	assert.Equal(t, runs.CrossRepoPlanJob{Repo: downstream, StackKeys: []string{"stacks/api"}, UpstreamRunID: e.applyRun(7).ID}, cj)

	require.NoError(t, e.svc.HandleJob(e.ctx, jobs[0].Kind, jobs[0].Payload))
	require.NoError(t, e.svc.HandleJob(e.ctx, jobs[0].Kind, jobs[0].Payload), "the plan is dispatched once per upstream run")
	var planned []string
	for _, d := range e.gh.Dispatches() {
		if d.Repo == downstream {
			assert.Equal(t, "plan", d.Inputs["mode"])
			assert.Equal(t, baseSHA, d.Inputs["sha"])
			planned = append(planned, entryKeys(entries(t, d))...)
		}
	}
	assert.Equal(t, []string{"stacks/api"}, planned)
	downChecks := e.gh.CheckRuns(downstream)
	names := make([]string, 0, len(downChecks))
	for _, c := range downChecks {
		names = append(names, c.Name)
	}
	assert.Contains(t, names, report.StackCheckName(report.CheckPlan, "stacks/api"))
	downRuns, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: down.ID})
	require.NoError(t, err)
	require.Len(t, downRuns, 1)
	assert.Equal(t, v1.TriggerPush, downRuns[0].Trigger)
	assert.True(t, strings.Contains(strings.Join(downRuns[0].Warnings, " "), e.applyRun(7).ID))
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestApplyDoesNotLockANoopStack(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, resp := e.startPlan(7, headSHA, vpc+"/main.tf")
	for _, a := range resp.Affected {
		adds := 1
		if a.Key == apps {
			adds = 0
		}
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, headSHA, adds))
		require.NoError(t, err)
	}
	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	assert.Equal(t, map[string]v1.StackStatus{vpc: v1.StackPlanned, eks: v1.StackPlanned, apps: v1.StackNoop}, stackStatuses(apply))
	assert.Equal(t, map[string]int{vpc: 7, eks: 7}, e.locks(), "a no-op stack is never dispatched, so the apply does not lock it")

	e.openPull(8, newHeadSHA)
	job, runID, resp = e.startPlan(8, newHeadSHA, apps+"/main.tf")
	for _, a := range resp.Affected {
		_, err := e.svc.RecordResult(e.ctx, job.p, runID, a.Key, planResult(a.Key, newHeadSHA, 1))
		require.NoError(t, err)
	}
	e.comment(8, applier, "stackorder apply")
	assert.Equal(t, map[string]v1.StackStatus{apps: v1.StackPlanned}, stackStatuses(e.applyRun(8)), "another pull request can apply the stack meanwhile")
	assert.Equal(t, 8, e.locks()[apps])
}

func TestPlansWithoutRefreshAreRecordedAndKeptByTheApply(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, planRun, resp := e.startPlan(7, headSHA)
	for _, a := range resp.Affected {
		res := planResult(a.Key, headSHA, 1)
		if a.Key != apps {
			res.NoRefresh = new(true)
		}
		_, err := e.svc.RecordResult(e.ctx, job.p, planRun, a.Key, res)
		require.NoError(t, err)
	}
	for _, rs := range e.run(planRun).Stacks {
		assert.Equal(t, rs.Key != apps, rs.NoRefresh, rs.Key)
	}

	e.comment(7, applier, "stackorder apply")
	apply := e.applyRun(7)
	for _, rs := range e.run(apply.ID).Stacks {
		assert.Equal(t, rs.Key != apps, rs.NoRefresh, "the apply row keeps the refresh of its plan: %s", rs.Key)
	}
	newPlans := map[string]*bool{eks: new(false), apps: new(true)}
	for seen := 0; seen < len(e.gh.Dispatches()); {
		wave := e.dispatchesFrom(seen)
		seen += len(wave)
		for _, d := range wave {
			for _, en := range entries(t, d) {
				res := applyResult(true)
				res.NoRefresh = newPlans[en.Key]
				_, err := e.svc.RecordResult(e.ctx, e.dispatchJob(d.RunID, en.Environment), d.Inputs["run_id"], en.Key, res)
				require.NoError(t, err, "result of %s", en.Key)
			}
		}
	}
	require.Equal(t, v1.RunApplied, e.run(apply.ID).Status)
	for _, rs := range e.run(apply.ID).Stacks {
		want := rs.Key != apps
		if p, ok := newPlans[rs.Key]; ok {
			want = *p
		}
		assert.Equal(t, want, rs.NoRefresh, "an apply result keeps the plan's refresh unless it carries a new plan: %s", rs.Key)
	}
}
