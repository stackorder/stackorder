//go:build integration

package runs_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/command"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

const (
	breakGlassTeam = "sre-oncall"
	reviewsRoute   = "GET /repos/{owner}/{repo}/pulls/{pull_number}/reviews"
)

func breakGlassConfig() *v1.RepoConfig {
	cfg := baseConfig()
	cfg.Apply.RequireApprovals = 1
	cfg.Apply.FourEyes = true
	cfg.Apply.BreakGlass = &v1.BreakGlassConfig{Teams: []string{"acme/" + breakGlassTeam}}
	return cfg
}

func failPolicy(e *env) func(job planJob, runID string) {
	return func(job planJob, runID string) {
		_, err := e.svc.RecordCheck(e.ctx, job.p, runID, vpc, "policy", v1.CheckVerdict{Status: v1.CheckFail, Summary: "public bucket"})
		require.NoError(e.t, err)
	}
}

func commandAudits(e *env) []store.AuditEntry {
	rows := e.audit("command")
	out := make([]store.AuditEntry, 0, len(rows))
	for _, r := range rows {
		if r.Details["verb"] == string(command.BreakGlass) {
			out = append(out, r)
		}
	}
	return out
}

func TestBreakGlassApply(t *testing.T) {
	e := newEnv(t, breakGlassConfig())
	e.plannedGraphWith(7, testGraph(headSHA), failPolicy(e))

	e.comment(7, author, "stackorder apply")
	refused := e.lastComment(7)
	assert.Contains(t, refused, "**`stackorder apply` was refused.**")
	assert.Contains(t, refused, "0 of 1 required approvals")
	assert.Contains(t, refused, "**Layer 2, four eyes**")
	assert.Contains(t, refused, "**Layer 4, policy checks** (`stacks/prod/vpc`)")

	e.comment(7, applier, "stackorder break-glass\n\nNAT gateway down")
	refused = e.lastComment(7)
	assert.Contains(t, refused, "**`stackorder break-glass` was refused.**")
	assert.Contains(t, refused, "**Layer 1, break glass**: octocat is not an active member of `acme/sre-oncall`, which apply.break_glass.teams requires")
	assert.NotContains(t, refused, "four eyes", "a refusal lists what the requester cannot override")
	assert.Empty(t, e.gh.Dispatches(), "a non-member breaks no glass")
	assert.Empty(t, e.audit("break_glass_apply"))

	e.gh.SetTeamMembership("acme", breakGlassTeam, author, gh.MembershipActive)
	cm := e.comment(7, author, "stackorder break-glass\n\nINC-42: NAT gateway down in us-east-1.\nThe on-call engineer is the only reviewer.")
	assert.Equal(t, []string{gh.ReactionEyes, gh.ReactionRocket}, e.gh.Reactions(cm.ID))
	ds := e.gh.Dispatches()
	require.Len(t, ds, 2, "the apply goes through the normal dispatch, one per environment")

	apply := e.applyRun(7)
	assert.Equal(t, v1.TriggerComment, apply.Trigger)
	assert.Equal(t, author, apply.RequestedBy)
	require.NotNil(t, apply.BreakGlass)
	assert.Equal(t, "INC-42: NAT gateway down in us-east-1.\nThe on-call engineer is the only reviewer.", apply.BreakGlass.Reason)
	overridden := map[string]v1.GateFailure{}
	for _, f := range apply.BreakGlass.Overridden {
		overridden[f.Name+"|"+f.Reason] = f
	}
	assert.Len(t, overridden, 3)
	assert.Contains(t, overridden, "|0 of 1 required approvals on the head commit 3333333")
	assert.Contains(t, overridden, "four eyes|author opened this pull request, and apply.four_eyes requires someone else to apply it")
	assert.Equal(t, v1.GateFailure{Layer: report.LayerChecks, Stacks: []string{vpc}, Reason: "check `policy` failed: public bucket"},
		overridden["|check `policy` failed: public bucket"])

	rows := e.audit("break_glass_apply")
	require.Len(t, rows, 1)
	assert.Equal(t, author, rows[0].Actor)
	assert.Equal(t, repoName, rows[0].Target)
	assert.Equal(t, apply.ID, rows[0].Details["run_id"])
	assert.Equal(t, headSHA, rows[0].Details["sha"])
	assert.EqualValues(t, 7, rows[0].Details["pr"])
	assert.Equal(t, apply.BreakGlass.Reason, rows[0].Details["reason"])
	assert.Len(t, rows[0].Details["overridden"], 3)
	assert.ElementsMatch(t, []any{vpc, eks, apps, staging}, rows[0].Details["stacks"])

	announced := e.runComment(7, apply.ID).Body
	assert.Contains(t, announced, "**Break-glass apply.** @author started this apply with `stackorder break-glass`", "the pull request says the apply bypassed the gate")
	assert.Contains(t, announced, "> INC-42: NAT gateway down in us-east-1. The on-call engineer is the only reviewer.")
	assert.Contains(t, announced, "**Layer 2, four eyes**")
	assert.Contains(t, announced, "**Layer 4, policy checks** (`stacks/prod/vpc`)")
	assert.Equal(t, 1, e.m.breakGlassApplies(repoName))

	cmds := commandAudits(e)
	require.Len(t, cmds, 2)
	assert.Equal(t, false, cmds[1].Details["accepted"])
	assert.Equal(t, true, cmds[0].Details["accepted"])
	_, _, counted := e.m.snapshot()
	assert.Equal(t, 1, counted["break-glass:true"])
	assert.Equal(t, 1, counted["break-glass:false"])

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
	e.gh.FailNext(reviewsRoute, http.StatusBadGateway, 1000)
	require.NoError(t, e.svc.HandleDeploymentProtectionRule(e.ctx, e.gh.DeploymentProtectionRuleEvent(repoName, prod, "production", mainSHA)),
		"the protection rule reads no reviews of a break-glass apply")
	e.gh.ClearFailures()
	decisions := e.gh.ProtectionRuleDecisions()
	require.Len(t, decisions, 1)
	assert.Equal(t, gh.DeploymentApproved, decisions[0].State, decisions[0].Comment)
	assert.Contains(t, decisions[0].Comment, "is an active member of an apply.break_glass team")
	assert.Contains(t, decisions[0].Comment, "This is a break-glass apply, so approvals, four eyes and code owner review were not checked")

	e.gh.SetTeamMembership("acme", breakGlassTeam, author, gh.MembershipNone)
	e.clock.Advance(61 * time.Second)
	require.NoError(t, e.svc.HandleDeploymentProtectionRule(e.ctx, e.gh.DeploymentProtectionRuleEvent(repoName, stage, "staging", mainSHA)))
	decisions = e.gh.ProtectionRuleDecisions()
	require.Len(t, decisions, 2)
	assert.Equal(t, gh.DeploymentRejected, decisions[1].State)
	assert.Contains(t, decisions[1].Comment, "**`stackorder break-glass` was refused.**")
	assert.Contains(t, decisions[1].Comment, "**Layer 1, break glass**: author is not an active member of `acme/sre-oncall`")
	assert.NotContains(t, decisions[1].Comment, "four eyes", "the protection rule still skips the review checks of a break-glass apply")
}

func TestBreakGlassOverridesAllowedTeams(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.AllowedTeams = []string{"platform"}
	cfg.Apply.BreakGlass = &v1.BreakGlassConfig{Teams: []string{"acme/" + breakGlassTeam}}
	e := newEnv(t, cfg)
	e.planned(7, headSHA)
	e.gh.SetTeamMembership("acme", breakGlassTeam, applier, gh.MembershipActive)

	e.comment(7, applier, "stackorder apply")
	refused := e.lastComment(7)
	assert.Contains(t, refused, "**`stackorder apply` was refused.**")
	assert.Contains(t, refused, "which apply.allowed_teams requires")

	e.comment(7, applier, "stackorder break-glass\n\nINC-43: the platform team is asleep")
	ds := e.gh.Dispatches()
	require.Len(t, ds, 2, "a break-glass team reaches stacks outside its allowed_teams")
	apply := e.applyRun(7)
	require.NotNil(t, apply.BreakGlass, "going past allowed_teams alone is a break-glass apply")
	require.NotEmpty(t, apply.BreakGlass.Overridden)
	for _, f := range apply.BreakGlass.Overridden {
		assert.Equal(t, report.LayerAuthorization, f.Layer)
		assert.Contains(t, f.Reason, "which apply.allowed_teams requires")
	}
	rows := e.audit("break_glass_apply")
	require.Len(t, rows, 1)
	assert.Equal(t, apply.BreakGlass.Reason, rows[0].Details["reason"])
	assert.Contains(t, e.runComment(7, apply.ID).Body, "**Layer 1, authorization**")

	e.gh.SetJobs(repoName, ds[0].RunID, nil)
	env := entries(t, ds[0])[0].Environment
	require.NoError(t, e.svc.HandleDeploymentProtectionRule(e.ctx, e.gh.DeploymentProtectionRuleEvent(repoName, ds[0].RunID, env, mainSHA)))
	decisions := e.gh.ProtectionRuleDecisions()
	require.Len(t, decisions, 1)
	assert.Equal(t, gh.DeploymentApproved, decisions[0].State, decisions[0].Comment)
	assert.Contains(t, decisions[0].Comment, "layer 1, the requester has write access and is an active member of an apply.break_glass team")
}

func TestBreakGlassAnnouncementSurvivesAFailedComment(t *testing.T) {
	e := newEnv(t, breakGlassConfig())
	e.planned(7, headSHA)
	e.gh.SetTeamMembership("acme", breakGlassTeam, applier, gh.MembershipActive)
	e.gh.FailNext("POST /repos/{owner}/{repo}/issues/{issue_number}/comments", http.StatusBadGateway, 1000)
	e.comment(7, applier, "stackorder break-glass\n\nINC-7: database failover")
	apply := e.applyRun(7)
	require.NotNil(t, apply.BreakGlass)
	for i := 0; i < len(e.gh.Dispatches()); i++ {
		e.reportAll(e.gh.Dispatches()[i], nil)
	}
	require.Equal(t, v1.RunApplied, e.run(apply.ID).Status)
	require.Empty(t, e.runComments(7), "GitHub refused every comment")
	require.NotNil(t, e.storedRun(apply.ID).RenderDueAt)

	e.gh.ClearFailures()
	e.clock.Advance(2 * time.Minute)
	require.NoError(t, e.svc.Reconcile(e.ctx))
	body := e.runComment(7, apply.ID).Body
	assert.Contains(t, body, "### Stackorder apply: applied")
	assert.Contains(t, body, "**Break-glass apply.** @"+applier+" started this apply with `stackorder break-glass`",
		"the finished run's comment still announces the break-glass apply")
	assert.Contains(t, body, "> INC-7: database failover")
	assert.Contains(t, body, "0 of 1 required approvals")
}

func TestDeploymentProtectionRuleChecksTheReviewsOfAnApplyThatBrokeNoGlass(t *testing.T) {
	cfg := breakGlassConfig()
	cfg.Apply.FourEyes = false
	cfg.Apply.RequireApprovals = 0
	e := newEnv(t, cfg)
	e.planned(7, headSHA)
	e.comment(7, author, "stackorder apply")
	ds := e.gh.Dispatches()
	require.NotEmpty(t, ds)
	require.Nil(t, e.applyRun(7).BreakGlass)

	cfg.Apply.FourEyes = true
	e.setConfig(cfg)
	e.gh.SetTeamMembership("acme", breakGlassTeam, author, gh.MembershipActive)
	e.gh.SetJobs(repoName, ds[0].RunID, nil)
	env := entries(t, ds[0])[0].Environment
	require.NoError(t, e.svc.HandleDeploymentProtectionRule(e.ctx, e.gh.DeploymentProtectionRuleEvent(repoName, ds[0].RunID, env, mainSHA)))
	decisions := e.gh.ProtectionRuleDecisions()
	require.Len(t, decisions, 1)
	assert.Equal(t, gh.DeploymentRejected, decisions[0].State)
	assert.Contains(t, decisions[0].Comment, "**Layer 2, four eyes**", "only a break-glass apply skips the review checks, whoever requested it")
}

func TestBreakGlassThatOverridesNothingIsAnOrdinaryApply(t *testing.T) {
	cfg := breakGlassConfig()
	cfg.Apply.RequireApprovals = 0
	e := newEnv(t, cfg)
	e.planned(7, headSHA)
	e.gh.SetTeamMembership("acme", breakGlassTeam, applier, gh.MembershipActive)
	e.comment(7, applier, "stackorder break-glass\njust in case")
	require.NotEmpty(t, e.gh.Dispatches())
	assert.Nil(t, e.applyRun(7).BreakGlass)
	assert.Empty(t, e.audit("break_glass_apply"))
	assert.Equal(t, 0, e.m.breakGlassApplies(repoName))
	for _, c := range e.comments(7) {
		assert.NotContains(t, c, "**Break-glass apply.**", "nothing was overridden, so nothing is announced")
	}
}

func TestBreakGlassRefusals(t *testing.T) {
	tests := []struct {
		name  string
		cfg   func(*v1.RepoConfig)
		setup func(e *env)
		body  string
		want  []string
	}{
		{
			name: "a repository without apply.break_glass",
			cfg:  func(c *v1.RepoConfig) { c.Apply.BreakGlass = nil },
			body: "stackorder break-glass\nincident",
			want: []string{"sets no `apply.break_glass`, so nobody can break glass"},
		},
		{
			name: "no reason",
			body: "stackorder break-glass stacks/prod/vpc\n\n",
			want: []string{"needs a reason: write it on the lines below `stackorder break-glass stacks/prod/vpc`"},
		},
		{
			name: "a reason longer than 1000 characters",
			body: "stackorder break-glass\n" + strings.Repeat("é", 1001),
			want: []string{"The reason is 1001 characters long; keep it to 1000."},
		},
		{
			name: "on_merge",
			cfg:  func(c *v1.RepoConfig) { c.Apply.Mode = v1.ApplyOnMerge },
			body: "stackorder break-glass\nincident",
			want: []string{"applies on merge"},
		},
		{
			name: "a draft pull request",
			setup: func(e *env) {
				e.gh.SetPull(repoName, gh.PullRequest{Number: 7, State: gh.IssueOpen, Draft: true, HeadSHA: headSHA, BaseSHA: baseSHA,
					User: gh.User{Login: author}, Mergeable: ptr(true), MergeableState: "draft"})
			},
			body: "stackorder break-glass\nincident",
			want: []string{"**Layer 2, approvals**: the pull request is a draft"},
		},
		{
			name: "an unmergeable pull request",
			setup: func(e *env) {
				e.gh.SetPull(repoName, gh.PullRequest{Number: 7, State: gh.IssueOpen, HeadSHA: headSHA, BaseSHA: baseSHA,
					User: gh.User{Login: author}, Mergeable: ptr(false), MergeableState: "dirty"})
			},
			body: "stackorder break-glass\nincident",
			want: []string{"not mergeable"},
		},
		{
			name:  "no plan of the head commit",
			setup: func(e *env) { e.openPull(7, newHeadSHA) },
			body:  "stackorder break-glass\nincident",
			want:  []string{"**Layer 3, plans for the head commit**", "no plan exists for the head commit 4444444"},
		},
		{
			name: "a stack locked by another pull request",
			setup: func(e *env) {
				other, err := e.st.CreateRun(e.ctx, store.CreateRunParams{RepoID: repoID, SHA: baseSHA, PRNumber: 8, Trigger: v1.TriggerComment, Mode: v1.ModeApply})
				require.NoError(e.t, err)
				st, err := e.st.GetStackByKey(e.ctx, repoID, vpc)
				require.NoError(e.t, err)
				conflicts, err := e.st.TryLockStacks(e.ctx, []uuid.UUID{st.ID}, other.ID, 8, "apply of #8")
				require.NoError(e.t, err)
				require.Empty(e.t, conflicts)
			},
			body: "stackorder break-glass\nincident",
			want: []string{"**Layer 5, locks** (`stacks/prod/vpc`)", "locked by #8"},
		},
		{
			name: "a frozen repository",
			setup: func(e *env) {
				_, err := e.st.CreateFreeze(e.ctx, store.NewFreeze{RepoID: &e.repo.ID, Reason: "change freeze", CreatedBy: "alice", At: e.clock.Now()})
				require.NoError(e.t, err)
			},
			body: "stackorder break-glass\nincident",
			want: []string{"change freeze"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := breakGlassConfig()
			if tt.cfg != nil {
				tt.cfg(cfg)
			}
			e := newEnv(t, cfg)
			e.gh.SetTeamMembership("acme", breakGlassTeam, author, gh.MembershipActive)
			e.plannedGraphWith(7, testGraph(headSHA), failPolicy(e))
			if tt.setup != nil {
				tt.setup(e)
			}
			cm := e.comment(7, author, tt.body)
			body := e.lastComment(7)
			assert.Contains(t, body, "was refused.**")
			for _, w := range tt.want {
				assert.Contains(t, body, w)
			}
			assert.Empty(t, e.gh.Dispatches())
			assert.Equal(t, []string{gh.ReactionEyes}, e.gh.Reactions(cm.ID))
			assert.Empty(t, e.audit("break_glass_apply"))
			cmds := commandAudits(e)
			require.Len(t, cmds, 1)
			assert.Equal(t, false, cmds[0].Details["accepted"])
		})
	}
}

func TestHelpOffersBreakGlassWhereItIsConfigured(t *testing.T) {
	e := newEnv(t, breakGlassConfig())
	e.openPull(7, headSHA)
	e.comment(7, applier, "stackorder help")
	assert.Equal(t, command.HelpText(command.Offer{BreakGlass: true}), e.lastComment(7))
	assert.Contains(t, e.lastComment(7), "`stackorder break-glass [stack…]`")
}
