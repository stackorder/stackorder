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
	checkOwnerTeam = "security"
	checkOwner     = "alice"
)

func waiveConfig() *v1.RepoConfig {
	cfg := baseConfig()
	cfg.Apply.CheckOwners = map[string][]string{"policy": {"acme/" + checkOwnerTeam}}
	return cfg
}

func newWaiveEnv(t *testing.T, cfg *v1.RepoConfig) *env {
	e := newEnv(t, cfg)
	e.gh.SetCollaboratorPermission(repoName, checkOwner, "write")
	e.gh.SetTeamMembership("acme", checkOwnerTeam, checkOwner, gh.MembershipActive)
	return e
}

func waiveAudits(e *env) []store.AuditEntry {
	var out []store.AuditEntry
	for _, r := range e.audit("command") {
		if r.Details["verb"] == string(command.Waive) {
			out = append(out, r)
		}
	}
	return out
}

func vpcPolicy(e *env, runID string) v1.Check {
	e.t.Helper()
	for _, rs := range e.run(runID).Stacks {
		if rs.Key != vpc {
			continue
		}
		for _, c := range rs.Checks {
			if c.Name == "policy" {
				return c
			}
		}
	}
	e.t.Fatalf("no policy check on %s in run %s", vpc, runID)
	return v1.Check{}
}

func TestWaiveLetsACheckOwnerAcceptAFailedCheck(t *testing.T) {
	e := newWaiveEnv(t, waiveConfig())
	runID := e.plannedGraphWith(7, testGraph(headSHA), failPolicy(e))

	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "**Layer 4, policy checks** (`stacks/prod/vpc`)")
	require.Empty(t, e.gh.Dispatches())

	cm := e.comment(7, checkOwner, "stackorder waive policy -- SEC-7: temporary rule for the migration")
	assert.Equal(t, []string{gh.ReactionEyes}, e.gh.Reactions(cm.ID))
	assert.Equal(t, "**`policy` waived** by @alice on `stacks/prod/vpc` at `3333333`. "+
		"The apply gate treats these failed verdicts as passing until the stacks are planned again or the check reports a new verdict.\n", e.lastComment(7))

	c := vpcPolicy(e, runID)
	assert.Equal(t, v1.CheckFail, c.Status, "the verdict stays as the hook reported it")
	assert.Equal(t, "public bucket", c.Summary)
	require.NotNil(t, c.Waiver)
	assert.Equal(t, checkOwner, c.Waiver.WaivedBy)
	assert.Equal(t, "SEC-7: temporary rule for the migration", c.Waiver.Reason)
	assert.Equal(t, "public bucket", c.Waiver.Summary)

	policy := e.check(report.PolicyCheckName("policy", vpc))
	assert.Equal(t, gh.ConclusionNeutral, policy.Conclusion, "branch protection that requires the check accepts a waived failure")
	assert.Equal(t, "Waived by alice: fail: public bucket", policy.Output.Title)
	assert.Contains(t, policy.Output.Summary, "> SEC-7: temporary rule for the migration")
	assert.Contains(t, e.check(report.StackCheckName(report.CheckPlan, vpc)).Output.Summary, "| policy | fail, waived by @alice | public bucket<br>Waiver: SEC-7: temporary rule for the migration |")
	assert.Contains(t, e.sticky(7), "- `policy` on `stacks/prod/vpc`, waived by @alice (public bucket): SEC-7: temporary rule for the migration")

	rows := e.audit("waive_check")
	require.Len(t, rows, 1)
	assert.Equal(t, checkOwner, rows[0].Actor)
	assert.Equal(t, v1.QualifiedStackKey(repoName, vpc), rows[0].Target)
	assert.Equal(t, "policy", rows[0].Details["check"])
	assert.Equal(t, headSHA, rows[0].Details["sha"])
	assert.Equal(t, runID, rows[0].Details["run_id"])
	assert.Equal(t, "SEC-7: temporary rule for the migration", rows[0].Details["reason"])
	assert.Equal(t, "public bucket", rows[0].Details["summary"])
	assert.EqualValues(t, 7, rows[0].Details["pr"])
	cmds := waiveAudits(e)
	require.Len(t, cmds, 1)
	assert.Equal(t, true, cmds[0].Details["accepted"])
	assert.Equal(t, "policy", cmds[0].Details["check"])

	job := e.planJob(7)
	_, err := e.svc.RecordCheck(e.ctx, job.p, runID, vpc, "policy", v1.CheckVerdict{Status: v1.CheckFail, Summary: "public bucket"})
	require.NoError(t, err, "the plan job may report the same verdict again")
	require.NotNil(t, vpcPolicy(e, runID).Waiver, "a verdict the finished plan run refuses to change stays waived")

	e.comment(7, checkOwner, "stackorder waive policy stacks/prod/vpc\nagain")
	assert.Equal(t, "The failed `policy` verdict of `stacks/prod/vpc` at `3333333` was already waived.\n", e.lastComment(7))
	assert.Len(t, e.audit("waive_check"), 1)

	e.comment(7, applier, "stackorder apply")
	assert.NotEmpty(t, e.gh.Dispatches(), "the waived check no longer refuses the apply")
}

func TestRepeatingAWaiverShowsItOnTheCheckRunAgain(t *testing.T) {
	e := newWaiveEnv(t, waiveConfig())
	e.plannedGraphWith(7, testGraph(headSHA), failPolicy(e))
	name := report.PolicyCheckName("policy", vpc)

	e.gh.FailNext(patchCheckRun, http.StatusServiceUnavailable, 1000)
	e.comment(7, checkOwner, "stackorder waive policy\naccepted")
	e.gh.ClearFailures()
	assert.Equal(t, "**`policy` waived** by @alice on `stacks/prod/vpc` at `3333333`. "+
		"The apply gate treats these failed verdicts as passing until the stacks are planned again or the check reports a new verdict.\n\n"+
		"The `policy` check run of `stacks/prod/vpc` could not be updated on GitHub, so it may still show the failure; "+
		"comment the command again to show the waiver there.\n", e.lastComment(7))
	require.Equal(t, gh.ConclusionFailure, e.check(name).Conclusion)

	e.comment(7, checkOwner, "stackorder waive policy\nagain")
	assert.Equal(t, "The failed `policy` verdict of `stacks/prod/vpc` at `3333333` was already waived.\n", e.lastComment(7))
	assert.Equal(t, gh.ConclusionNeutral, e.check(name).Conclusion, "repeating the waiver shows it on the check run")
	assert.Len(t, e.audit("waive_check"), 1)
}

func TestAWaiverIsNotRecordedWithoutItsAuditEntry(t *testing.T) {
	e := newWaiveEnv(t, waiveConfig())
	runID := e.plannedGraphWith(7, testGraph(headSHA), failPolicy(e))
	_, err := e.st.Pool().Exec(e.ctx, `CREATE FUNCTION refuse_waive_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'audit unavailable'; END $$`)
	require.NoError(t, err)
	_, err = e.st.Pool().Exec(e.ctx, `CREATE TRIGGER refuse_waive_audit BEFORE INSERT ON audit FOR EACH ROW WHEN (NEW.action = 'waive_check') EXECUTE FUNCTION refuse_waive_audit()`)
	require.NoError(t, err)

	e.comment(7, checkOwner, "stackorder waive policy\naccepted")
	assert.Contains(t, e.lastComment(7), "**`stackorder waive policy` failed.**")
	assert.Nil(t, vpcPolicy(e, runID).Waiver, "a waiver the audit log cannot record is not kept")
	assert.Empty(t, e.audit("waive_check"))
	assert.Equal(t, gh.ConclusionFailure, e.check(report.PolicyCheckName("policy", vpc)).Conclusion)

	_, err = e.st.Pool().Exec(e.ctx, `DROP TRIGGER refuse_waive_audit ON audit`)
	require.NoError(t, err)
	e.comment(7, checkOwner, "stackorder waive policy\naccepted")
	require.NotNil(t, vpcPolicy(e, runID).Waiver)
	assert.Len(t, e.audit("waive_check"), 1)
}

func TestAWaiverThatFailsKeepsTheOthersOfItsCommand(t *testing.T) {
	e := newWaiveEnv(t, waiveConfig())
	runID := e.plannedGraphWith(7, testGraph(headSHA), func(job planJob, runID string) {
		for _, key := range []string{vpc, eks} {
			_, err := e.svc.RecordCheck(e.ctx, job.p, runID, key, "policy", v1.CheckVerdict{Status: v1.CheckFail, Summary: "public bucket"})
			require.NoError(t, err)
		}
	})
	_, err := e.st.Pool().Exec(e.ctx, `CREATE FUNCTION refuse_eks_waive_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'audit unavailable'; END $$`)
	require.NoError(t, err)
	_, err = e.st.Pool().Exec(e.ctx, `CREATE TRIGGER refuse_eks_waive_audit BEFORE INSERT ON audit FOR EACH ROW
		WHEN (NEW.action = 'waive_check' AND NEW.details->>'stack' = '`+eks+`') EXECUTE FUNCTION refuse_eks_waive_audit()`)
	require.NoError(t, err)

	e.comment(7, checkOwner, "stackorder waive policy\naccepted")
	assert.Equal(t, "**`policy` waived** by @alice on `stacks/prod/vpc` at `3333333`. "+
		"The apply gate treats these failed verdicts as passing until the stacks are planned again or the check reports a new verdict.\n\n"+
		"The `policy` verdict of `stacks/prod/eks` is not waived: Stackorder hit an error recording the waiver, and the server log has the details. "+
		"Comment the command again.\n", e.lastComment(7))
	require.NotNil(t, vpcPolicy(e, runID).Waiver, "the waiver recorded before the failure is kept")
	assert.Contains(t, e.sticky(7), "- `policy` on `stacks/prod/vpc`, waived by @alice", "the sticky comment shows the waiver recorded")
	assert.Contains(t, e.check(report.StackCheckName(report.CheckPlan, vpc)).Output.Summary, "fail, waived by @alice")
	assert.Equal(t, gh.ConclusionFailure, e.check(report.PolicyCheckName("policy", eks)).Conclusion)
	rows := e.audit("waive_check")
	require.Len(t, rows, 1)
	assert.Equal(t, vpc, rows[0].Details["stack"])
	assert.Equal(t, true, waiveAudits(e)[0].Details["accepted"])
}

func TestAWaiverRecordedMeanwhileIsReportedAsAlreadyWaived(t *testing.T) {
	e := newWaiveEnv(t, waiveConfig())
	runID := e.plannedGraphWith(7, testGraph(headSHA), failPolicy(e))
	run, err := e.st.GetRun(e.ctx, uuid.MustParse(runID))
	require.NoError(t, err)
	stack, err := e.st.GetStackByKey(e.ctx, run.RepoID, vpc)
	require.NoError(t, err)

	pool := e.st.Pool()
	hold, err := pool.Begin(e.ctx)
	require.NoError(t, err)
	defer func() { _ = hold.Rollback(e.ctx) }()
	_, err = hold.Exec(e.ctx, `SELECT 1 FROM checks WHERE run_id = $1 AND stack_id = $2 AND name = 'policy' FOR UPDATE`, run.ID, stack.ID)
	require.NoError(t, err)
	_, err = hold.Exec(e.ctx, `INSERT INTO check_waivers (run_id, stack_id, name, waived_by, reason, summary, verdict_at)
		SELECT run_id, stack_id, name, 'bob', 'accepted first', summary, updated_at FROM checks WHERE run_id = $1 AND stack_id = $2 AND name = 'policy'`, run.ID, stack.ID)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		done <- e.svc.HandleIssueComment(e.ctx, e.gh.IssueCommentEvent(repoName, 7, "stackorder waive policy\naccepted", checkOwner))
	}()
	require.Eventually(t, func() bool {
		var n int
		require.NoError(t, pool.QueryRow(e.ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n))
		return n == 1
	}, 10*time.Second, 10*time.Millisecond, "the waiver waits for the one being recorded")
	require.NoError(t, hold.Commit(e.ctx))
	require.NoError(t, <-done)

	assert.Equal(t, "The failed `policy` verdict of `stacks/prod/vpc` at `3333333` was already waived.\n", e.lastComment(7))
	c := vpcPolicy(e, runID)
	require.NotNil(t, c.Waiver)
	assert.Equal(t, "bob", c.Waiver.WaivedBy)
	assert.Empty(t, e.audit("waive_check"), "the waiver recorded first is not audited twice")
	assert.Equal(t, gh.ConclusionNeutral, e.check(report.PolicyCheckName("policy", vpc)).Conclusion)
}

func TestAPolicyCheckRunShowsTheVerdictStoredWhenItIsRendered(t *testing.T) {
	e := newWaiveEnv(t, waiveConfig())
	runID := e.plannedGraphWith(7, testGraph(headSHA), failPolicy(e))
	e.comment(7, checkOwner, "stackorder waive policy\naccepted")
	name := report.PolicyCheckName("policy", vpc)
	require.Equal(t, gh.ConclusionNeutral, e.check(name).Conclusion)

	run, err := e.st.GetRun(e.ctx, uuid.MustParse(runID))
	require.NoError(t, err)
	stack, err := e.st.GetStackByKey(e.ctx, run.RepoID, vpc)
	require.NoError(t, err)
	_, err = e.st.UpsertCheck(e.ctx, store.Check{RunID: run.ID, StackID: stack.ID, Name: "policy", Status: v1.CheckFail, Summary: "two public buckets"})
	require.NoError(t, err)
	require.NoError(t, e.svc.RenderPolicyCheck(e.ctx, run, e.repo, stack.ID, "policy"))
	got := e.check(name)
	assert.Equal(t, gh.ConclusionFailure, got.Conclusion, "a verdict reported after the waiver is not shown as waived")
	assert.Equal(t, "fail: two public buckets", got.Output.Title)
}

func TestWaiveCoversOnlyTheNamedCheckAndStacks(t *testing.T) {
	cfg := waiveConfig()
	cfg.Apply.CheckOwners["cost"] = []string{"platform"}
	e := newWaiveEnv(t, cfg)
	runID := e.plannedGraphWith(7, testGraph(headSHA), func(job planJob, runID string) {
		for _, key := range []string{vpc, eks} {
			_, err := e.svc.RecordCheck(e.ctx, job.p, runID, key, "policy", v1.CheckVerdict{Status: v1.CheckFail, Summary: "public bucket"})
			require.NoError(t, err)
		}
		_, err := e.svc.RecordCheck(e.ctx, job.p, runID, vpc, "cost", v1.CheckVerdict{Status: v1.CheckFail, Summary: "over budget"})
		require.NoError(t, err)
	})

	e.comment(7, checkOwner, "stackorder waive policy stacks/prod/vpc\naccepted for vpc only")
	assert.Contains(t, e.lastComment(7), "**`policy` waived** by @alice on `stacks/prod/vpc` at `3333333`.")
	e.comment(7, applier, "stackorder apply")
	refused := e.lastComment(7)
	assert.Contains(t, refused, "**Layer 4, policy checks** (`stacks/prod/eks`)")
	assert.Contains(t, refused, "check `policy` failed: public bucket")
	assert.Contains(t, refused, "check `cost` failed: over budget", "a waiver of one check leaves the others failed")
	assert.NotContains(t, refused, "(`stacks/prod/vpc`): check `policy`")
	assert.Empty(t, e.gh.Dispatches())

	e.comment(7, checkOwner, "stackorder waive policy\nand the rest")
	assert.Equal(t, "**`policy` waived** by @alice on `stacks/prod/eks` at `3333333`. "+
		"The apply gate treats these failed verdicts as passing until the stacks are planned again or the check reports a new verdict.\n\n"+
		"The failed `policy` verdict of `stacks/prod/vpc` at `3333333` was already waived.\n", e.lastComment(7),
		"without stacks the waiver covers every stack whose verdict still fails")
	assert.Len(t, e.audit("waive_check"), 2)
	require.NotNil(t, vpcPolicy(e, runID).Waiver)
}

func TestANewCommitDropsAWaiver(t *testing.T) {
	e := newWaiveEnv(t, waiveConfig())
	e.plannedGraphWith(7, testGraph(headSHA), failPolicy(e))
	e.comment(7, checkOwner, "stackorder waive policy\naccepted")
	require.Len(t, e.audit("waive_check"), 1)

	newRun := e.plannedGraphWith(7, testGraph(newHeadSHA), failPolicy(e))
	assert.Nil(t, vpcPolicy(e, newRun).Waiver, "the plan of a new commit starts without waivers")
	e.comment(7, applier, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "**Layer 4, policy checks** (`stacks/prod/vpc`)", "the new verdict must be waived again")
	assert.Empty(t, e.gh.Dispatches())

	e.comment(7, checkOwner, "stackorder waive policy\nstill accepted")
	assert.Contains(t, e.lastComment(7), "on `stacks/prod/vpc` at `4444444`.")
	e.comment(7, applier, "stackorder apply")
	assert.NotEmpty(t, e.gh.Dispatches())
}

func TestOnMergeHonoursAWaiverGivenBeforeTheMerge(t *testing.T) {
	for _, waived := range []bool{false, true} {
		t.Run(map[bool]string{false: "not waived", true: "waived"}[waived], func(t *testing.T) {
			cfg := waiveConfig()
			cfg.Apply.Mode = v1.ApplyOnMerge
			e := newWaiveEnv(t, cfg)
			e.plannedGraphWith(7, testGraph(headSHA), failPolicy(e))
			if waived {
				e.comment(7, checkOwner, "stackorder waive policy\naccepted before the merge")
				require.Len(t, e.audit("waive_check"), 1)
			}
			e.merge(7, mergeSHA, headSHA)
			if !waived {
				assert.Contains(t, e.lastComment(7), "**`stackorder apply (on merge)` was refused.**")
				assert.Contains(t, e.lastComment(7), "check `policy` failed: public bucket")
				assert.Empty(t, e.gh.Dispatches())
				return
			}
			assert.NotEmpty(t, e.gh.Dispatches(), "the merge applies past the waived check")
		})
	}
}

func TestWaiveRefusals(t *testing.T) {
	tests := []struct {
		name  string
		login string
		setup func(e *env)
		body  string
		want  string
	}{
		{name: "a check without owners", login: checkOwner, body: "stackorder waive cost\nok",
			want: "names no owners of the `cost` check in `apply.check_owners`, so nobody can waive it."},
		{name: "no reason", login: checkOwner, body: "stackorder waive policy stacks/prod/vpc\n\n",
			want: "A waiver needs a reason: write it after `--` or on the lines below `stackorder waive policy stacks/prod/vpc`"},
		{name: "a reason longer than 500 characters", login: checkOwner, body: "stackorder waive policy\n" + strings.Repeat("é", 501),
			want: "The reason is 501 characters long; keep it to 500."},
		{name: "the pull request's author", login: author,
			setup: func(e *env) { e.gh.SetTeamMembership("acme", checkOwnerTeam, author, gh.MembershipActive) },
			body:  "stackorder waive policy\nmy own change", want: "author opened this pull request, and nobody may waive a check on their own pull request."},
		{name: "a member of no owning team", login: applier, body: "stackorder waive policy\nok",
			want: "octocat is not an active member of `acme/security`, which `apply.check_owners` names as the owners of the `policy` check."},
		{name: "a pending member", login: checkOwner,
			setup: func(e *env) { e.gh.SetTeamMembership("acme", checkOwnerTeam, checkOwner, gh.MembershipPending) },
			body:  "stackorder waive policy\nok", want: "alice is not an active member of `acme/security`"},
		{name: "membership the App cannot read", login: checkOwner,
			setup: func(e *env) {
				e.gh.FailNext("GET /orgs/{org}/teams/{team_slug}/memberships/{username}", http.StatusForbidden, 1)
			},
			body: "stackorder waive policy\nok", want: "team membership could not be checked"},
		{name: "a named stack without a failed verdict", login: checkOwner, body: "stackorder waive policy stacks/prod/vpc stacks/prod/eks\nok",
			want: "`stacks/prod/eks` has no failed `policy` verdict in the plan of the head commit 3333333, so there is nothing to waive."},
		{name: "a stack the plan does not cover", login: checkOwner, body: "stackorder waive policy stacks/dev/other\nok",
			want: "`stacks/dev/other` has no failed `policy` verdict in the plan of the head commit 3333333"},
		{name: "no plan of the head commit", login: checkOwner, setup: func(e *env) { e.openPull(7, newHeadSHA) },
			body: "stackorder waive policy\nok", want: "No plan exists for the head commit 4444444"},
		{name: "a closed pull request", login: checkOwner,
			setup: func(e *env) {
				e.gh.SetPull(repoName, gh.PullRequest{Number: 7, State: gh.IssueClosed, HeadSHA: headSHA, BaseSHA: baseSHA, User: gh.User{Login: author}})
			},
			body: "stackorder waive policy\nok", want: "The pull request is closed; reopen it before waiving a check."},
		{name: "an invalid check name", login: checkOwner, body: "stackorder waive stacks/prod/vpc\nok",
			want: "`stacks/prod/vpc` is not the name of a check"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newWaiveEnv(t, waiveConfig())
			runID := e.plannedGraphWith(7, testGraph(headSHA), failPolicy(e))
			if tt.setup != nil {
				tt.setup(e)
			}
			e.comment(7, tt.login, tt.body)
			body := e.lastComment(7)
			assert.Contains(t, body, "was refused.**")
			assert.Contains(t, body, tt.want)
			assert.Empty(t, e.audit("waive_check"))
			assert.Nil(t, vpcPolicy(e, runID).Waiver)
			cmds := waiveAudits(e)
			require.Len(t, cmds, 1)
			assert.Equal(t, false, cmds[0].Details["accepted"])
		})
	}
}

func TestWaiveIgnoresAnOwnerWithoutPushPermission(t *testing.T) {
	e := newWaiveEnv(t, waiveConfig())
	runID := e.plannedGraphWith(7, testGraph(headSHA), failPolicy(e))
	e.gh.SetCollaboratorPermission(repoName, checkOwner, "read")
	before := len(e.comments(7))

	e.comment(7, checkOwner, "stackorder waive policy\naccepted")
	assert.Len(t, e.comments(7), before+1, "a command from someone without push permission gets no reply, as every command does")
	assert.Equal(t, "stackorder waive policy\naccepted", e.lastComment(7))
	assert.Nil(t, vpcPolicy(e, runID).Waiver)
	assert.Empty(t, e.audit("waive_check"))
	assert.Len(t, e.audit("command_ignored"), 1)
}

func TestWaiveRefusesAStackWithoutAFailedVerdict(t *testing.T) {
	e := newWaiveEnv(t, waiveConfig())
	e.plannedGraphWith(7, testGraph(headSHA), func(job planJob, runID string) {
		_, err := e.svc.RecordCheck(e.ctx, job.p, runID, vpc, "policy", v1.CheckVerdict{Status: v1.CheckWarn, Summary: "advisory"})
		require.NoError(t, err)
	})
	e.comment(7, checkOwner, "stackorder waive policy\nok")
	assert.Contains(t, e.lastComment(7), "No stack has a failed `policy` verdict in the plan of the head commit 3333333, so there is nothing to waive.")
	assert.Empty(t, e.audit("waive_check"))
}

func TestHelpOffersWaiveWhereCheckOwnersAreConfigured(t *testing.T) {
	e := newWaiveEnv(t, waiveConfig())
	e.openPull(7, headSHA)
	e.comment(7, applier, "stackorder help")
	assert.Equal(t, command.HelpText(command.Offer{Waive: true}), e.lastComment(7))
	assert.Contains(t, e.lastComment(7), "`stackorder waive <check> [stack…]`")
}
