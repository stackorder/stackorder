package cli

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func variantArgs(args []string) []string {
	out := []string{}
	for _, a := range args {
		if strings.HasPrefix(a, "-replace") || strings.HasPrefix(a, "-refresh") {
			out = append(out, a)
		}
	}
	return out
}

func planRunWith(variant *v1.PlanVariant) v1.Run {
	return v1.Run{ID: "run-1", SHA: headSHA, Mode: v1.ModePlan, Status: v1.RunPending,
		Stacks: []v1.RunStack{{Key: "stacks/app", Path: "stacks/app", Status: v1.StackPlanning, Variant: variant}}}
}

func dispatchedPlan(t *testing.T, variant *v1.PlanVariant) (*harness, *fakeServer) {
	t.Helper()
	h := newHarness(t)
	fs := newFakeServer(t)
	payload := dispatchPayload("run-1", headSHA)
	payload["inputs"].(map[string]any)["mode"] = "plan"
	h.ci(fs, "workflow_dispatch", payload)
	fs.setRun(planRunWith(variant))
	return h, fs
}

func TestPlanTakesTheVariantOfItsRun(t *testing.T) {
	tests := []struct {
		name     string
		root     string
		env      map[string]string
		variant  *v1.PlanVariant
		showJSON string
		wantArgs []string
		wantSum  v1.PlanSummary
	}{
		{name: "an ordinary plan", wantArgs: []string{}, wantSum: changesSummary()},
		{
			name:     "a requested replacement",
			variant:  &v1.PlanVariant{Replace: []string{"aws_instance.web", `aws_iam_user.u["a"]`}, RequestedBy: "alice"},
			wantArgs: []string{"-replace=aws_instance.web", `-replace=aws_iam_user.u["a"]`},
			wantSum:  changesSummary(),
		},
		{
			name:     "a refresh-only plan reads the drift",
			root:     "refresh: false\n",
			variant:  &v1.PlanVariant{RefreshOnly: true, RequestedBy: "alice"},
			showJSON: "plan_refresh_only.json",
			wantArgs: []string{"-refresh-only"},
			wantSum:  v1.PlanSummary{Drifts: 2, Drifted: []string{"aws_s3_bucket.old", "aws_security_group.web"}, OutputChanges: 1},
		},
		{
			name:     "a refresh-only plan refreshes although TF_CLI_ARGS_plan does not",
			env:      map[string]string{"TF_CLI_ARGS_plan": "-refresh=false"},
			variant:  &v1.PlanVariant{RefreshOnly: true},
			showJSON: "plan_refresh_only.json",
			wantArgs: []string{"-refresh=true", "-refresh-only"},
			wantSum:  v1.PlanSummary{Drifts: 2, Drifted: []string{"aws_s3_bucket.old", "aws_security_group.web"}, OutputChanges: 1},
		},
		{
			name:     "a refresh-only plan refreshes although a configured TF_CLI_ARGS does not",
			root:     "env:\n  TF_CLI_ARGS: \"-parallelism=4 -refresh=false\"\n",
			variant:  &v1.PlanVariant{RefreshOnly: true},
			showJSON: "plan_refresh_only.json",
			wantArgs: []string{"-refresh=true", "-refresh-only"},
			wantSum:  v1.PlanSummary{Drifts: 2, Drifted: []string{"aws_s3_bucket.old", "aws_security_group.web"}, OutputChanges: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, fs := dispatchedPlan(t, tt.variant)
			writeFile(t, filepath.Join(h.root, "stackorder.yaml"), "version: 1\n"+tt.root)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			if tt.showJSON != "" {
				h.tf.ShowJSON = filepath.Join(filepath.Dir(h.tf.ShowJSON), tt.showJSON)
			}
			r := h.run("plan", "--stack", "stacks/app")
			require.Equal(t, 0, r.code, r.stdout+r.stderr)
			assert.Equal(t, tt.wantArgs, variantArgs(h.tfCall("plan").args))
			assert.Equal(t, 1, fs.hitCount("run"))
			got := fs.lastResult().Result
			require.NotNil(t, got.Summary)
			assert.Equal(t, tt.wantSum, *got.Summary)
			if tt.variant == nil {
				assert.Nil(t, got.Variant)
				assert.NotContains(t, h.stepSummary(), "(requested)")
				return
			}
			assert.Contains(t, h.stepSummary(), "(requested):**", "the step summary marks the variant")
			assert.Equal(t, &v1.PlanVariant{Replace: tt.variant.Replace, RefreshOnly: tt.variant.RefreshOnly}, got.Variant, "the result echoes the variant")
			assert.False(t, got.WithoutRefresh(), "a refresh-only plan refreshes whatever refresh says")
		})
	}
}

func TestPlanOfAPullRequestDoesNotReadItsRun(t *testing.T) {
	h := newHarness(t)
	fs := newFakeServer(t)
	h.ci(fs, "pull_request", prPayload())
	r := h.run("plan", "--stack", "stacks/app", "--run-id", "run-1")
	require.Equal(t, 0, r.code, r.stdout+r.stderr)
	assert.Zero(t, fs.hitCount("run"), "only the plans the server dispatches can carry a variant")
	assert.Nil(t, fs.lastResult().Result.Variant)
}

func TestPlanWhoseRunCannotBeReadIsOrdinary(t *testing.T) {
	h, fs := dispatchedPlan(t, &v1.PlanVariant{RefreshOnly: true})
	fs.failWith("run", http.StatusBadGateway, "internal")
	r := h.run("plan", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stdout+r.stderr)
	assert.Contains(t, r.stderr, "is planned as an ordinary plan, which the server refuses if the run requested a plan variant for it")
	assert.Empty(t, variantArgs(h.tfCall("plan").args))
	assert.Nil(t, fs.lastResult().Result.Variant)
}

func TestPlanVariantFlags(t *testing.T) {
	t.Run("plan locally with replacements", func(t *testing.T) {
		h := newHarness(t)
		r := h.run("plan", "--stack", "stacks/app", "--replace", "aws_instance.web", "--replace", "module.db.aws_db_instance.main", "--replace", "aws_instance.web")
		require.Equal(t, 0, r.code, r.stdout+r.stderr)
		assert.Equal(t, []string{"-replace=aws_instance.web", "-replace=module.db.aws_db_instance.main"}, variantArgs(h.tfCall("plan").args))
	})
	t.Run("plan locally with a replacement written as plans do not write it", func(t *testing.T) {
		h := newHarness(t)
		r := h.run("plan", "--stack", "stacks/app", "--replace", `terraform_data.web["\u0061"]`, "--replace", `terraform_data.web["a"]`, "--replace", "terraform_data.n[01]")
		require.Equal(t, 0, r.code, r.stdout+r.stderr)
		assert.Equal(t, []string{`-replace=terraform_data.web["a"]`, "-replace=terraform_data.n[1]"}, variantArgs(h.tfCall("plan").args))
	})
	t.Run("plan locally refresh-only", func(t *testing.T) {
		h := newHarness(t)
		r := h.run("plan", "--stack", "stacks/app", "--refresh-only")
		require.Equal(t, 0, r.code, r.stdout+r.stderr)
		assert.Equal(t, []string{"-refresh-only"}, variantArgs(h.tfCall("plan").args))
	})
	t.Run("flags that match the run", func(t *testing.T) {
		h, fs := dispatchedPlan(t, &v1.PlanVariant{RefreshOnly: true})
		r := h.run("plan", "--stack", "stacks/app", "--refresh-only")
		require.Equal(t, 0, r.code, r.stdout+r.stderr)
		assert.True(t, fs.lastResult().Result.Variant.RefreshOnly)
	})
	for _, tt := range []struct {
		name    string
		args    []string
		variant *v1.PlanVariant
		want    string
	}{
		{name: "both options", args: []string{"--replace", "aws_instance.web", "--refresh-only"}, want: "--replace and --refresh-only cannot be combined"},
		{name: "a data source", args: []string{"--replace", "data.aws_ami.base"}, want: `--replace "data.aws_ami.base": not the address of a managed resource`},
		{name: "a template in an instance key", args: []string{"--replace", `terraform_data.web["${foo}"]`}, want: "not the address of a managed resource"},
		{name: "flags that differ from the run", args: []string{"--replace", "aws_instance.db"}, variant: &v1.PlanVariant{Replace: []string{"aws_instance.web"}},
			want: "run run-1 requested a plan with -replace=aws_instance.web for stacks/app"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			if tt.variant != nil {
				h, _ = dispatchedPlan(t, tt.variant)
			}
			r := h.run(append([]string{"plan", "--stack", "stacks/app"}, tt.args...)...)
			assert.NotEqual(t, 0, r.code)
			assert.Contains(t, r.stdout+r.stderr, tt.want)
		})
	}
}

func TestApplyPlansAgainWithTheVariantOfItsPlan(t *testing.T) {
	tests := []struct {
		name     string
		root     string
		variant  *v1.PlanVariant
		summary  v1.PlanSummary
		saved    bool
		upstream bool
		newPlan  string
		wantArgs []string
		wantCode int
		wantErr  string
	}{
		{
			name:     "a requested replacement when apply.from_plan is false",
			root:     "apply:\n  from_plan: false\n",
			variant:  &v1.PlanVariant{Replace: []string{"aws_instance.web"}},
			summary:  changesSummary(),
			saved:    true,
			wantArgs: []string{"-replace=aws_instance.web"},
		},
		{
			name:     "a refresh-only plan whose plan file is missing",
			variant:  &v1.PlanVariant{RefreshOnly: true},
			summary:  v1.PlanSummary{Drifts: 2, Drifted: []string{"aws_s3_bucket.old", "aws_security_group.web"}, OutputChanges: 1},
			newPlan:  "plan_refresh_only.json",
			wantArgs: []string{"-refresh-only"},
		},
		{
			name:     "a new ordinary plan never matches a refresh-only plan",
			summary:  v1.PlanSummary{Drifts: 2, Drifted: []string{"aws_s3_bucket.old", "aws_security_group.web"}, OutputChanges: 1},
			newPlan:  "plan_refresh_only.json",
			wantArgs: []string{},
			wantCode: ExitRefused,
			wantErr:  "missing from the new plan: aws_s3_bucket.old, aws_security_group.web",
		},
		{
			name:     "a refresh-only plan after upstream stacks applied",
			variant:  &v1.PlanVariant{RefreshOnly: true},
			summary:  v1.PlanSummary{Drifts: 2, Drifted: []string{"aws_s3_bucket.old", "aws_security_group.web"}, OutputChanges: 1},
			saved:    true,
			upstream: true,
			newPlan:  "plan_refresh_only.json",
			wantArgs: []string{"-refresh-only"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, fs := newApplyHarness(t)
			row := plannedRow()
			row.Summary, row.Variant = &tt.summary, tt.variant
			if tt.upstream {
				row.ReplanAfter = []string{"stacks/vpc"}
			}
			fs.setRun(applyRun(h.sha, v1.RunApplying, row))
			writeFile(t, filepath.Join(h.root, "stackorder.yaml"), "version: 1\n"+tt.root)
			if tt.saved {
				h.savedPlan(h.sha)
			}
			if tt.newPlan != "" {
				h.tf.ShowJSON = filepath.Join(filepath.Dir(h.tf.ShowJSON), tt.newPlan)
				h.tf.NewPlanJSON = h.tf.ShowJSON
			}
			r := h.run("apply", "--stack", "stacks/app")
			require.Equal(t, tt.wantCode, r.code, r.stdout+r.stderr)
			assert.Equal(t, tt.wantArgs, variantArgs(h.tfCall("plan").args))
			got := fs.lastResult().Result
			if tt.wantErr != "" {
				assert.Contains(t, got.ErrorText, tt.wantErr)
				return
			}
			assert.Contains(t, h.tfCommands(), "apply")
			require.NotNil(t, got.Summary)
			assert.Equal(t, tt.summary, *got.Summary)
			assert.True(t, got.HasChanges)
			assert.Equal(t, &v1.PlanVariant{Replace: tt.variant.Replace, RefreshOnly: tt.variant.RefreshOnly}, got.Variant)
		})
	}
}

func TestApplyVariantFlags(t *testing.T) {
	t.Run("a dispatched apply takes its variant from the run", func(t *testing.T) {
		h, fs := newApplyHarness(t)
		h.savedPlan(h.sha)
		r := h.run("apply", "--stack", "stacks/app", "--refresh-only")
		require.Equal(t, ExitFailure, r.code, r.stdout+r.stderr)
		assert.Contains(t, r.stderr, "--replace and --refresh-only need --local")
		assert.Zero(t, fs.hitCount("run"))
	})
	t.Run("apply --local plans the variant and reports it", func(t *testing.T) {
		h := newHarness(t)
		fs := newFakeServer(t)
		fs.runID = "run-local"
		initGit(t, h.root)
		gitRun(t, h.root, "remote", "add", "origin", "git@github.com:acme/infra.git")
		t.Setenv(EnvServerURL, fs.url())
		t.Setenv(EnvAPIKey, "sk_live_key")
		r := h.run("apply", "--stack", "stacks/app", "--local", "--replace", "aws_instance.web")
		require.Equal(t, 0, r.code, r.stdout+r.stderr)
		assert.Equal(t, []string{"-replace=aws_instance.web"}, variantArgs(h.tfCall("plan").args))
		assert.Equal(t, &v1.PlanVariant{Replace: []string{"aws_instance.web"}}, fs.lastResult().Result.Variant)
	})
}
