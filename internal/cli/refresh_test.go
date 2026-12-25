package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func refreshArgs(args []string) []string {
	out := []string{}
	for _, a := range args {
		if strings.HasPrefix(a, "-refresh") {
			out = append(out, a)
		}
	}
	return out
}

const driftWarning = "cannot find changes made outside Terraform or OpenTofu"

func TestRefreshOfPlanAndDrift(t *testing.T) {
	tests := []struct {
		name          string
		command       string
		root          string
		stack         string
		key           string
		env           map[string]string
		wantArgs      []string
		wantNoRefresh bool
		wantWarning   bool
	}{
		{name: "a plan refreshes by default", wantArgs: []string{}},
		{name: "refresh true passes nothing", root: "refresh: true\n", wantArgs: []string{}},
		{name: "a plan without refresh", root: "refresh: false\n", wantArgs: []string{"-refresh=false"}, wantNoRefresh: true},
		{name: "a stack without refresh", stack: "refresh: false\n", wantArgs: []string{"-refresh=false"}, wantNoRefresh: true},
		{
			name:          "an instance without refresh",
			root:          "refresh: true\n",
			stack:         "instances:\n  prod: { refresh: false }\n  dev: {}\n",
			key:           "stacks/app:prod",
			wantArgs:      []string{"-refresh=false"},
			wantNoRefresh: true,
		},
		{
			name:     "an instance that refreshes again",
			root:     "refresh: false\n",
			stack:    "instances:\n  prod: { refresh: true }\n  dev: {}\n",
			key:      "stacks/app:prod",
			wantArgs: []string{},
		},
		{name: "TF_CLI_ARGS_plan skips refresh", env: map[string]string{"TF_CLI_ARGS_plan": "-refresh=false"}, wantArgs: []string{}, wantNoRefresh: true},
		{name: "a configured TF_CLI_ARGS skips refresh", root: "env:\n  TF_CLI_ARGS: \"-parallelism=4 -refresh=false\"\n", wantArgs: []string{}, wantNoRefresh: true},
		{name: "TF_CLI_ARGS comes after TF_CLI_ARGS_plan", env: map[string]string{"TF_CLI_ARGS": "-refresh=true", "TF_CLI_ARGS_plan": "-refresh=false"}, wantArgs: []string{}},
		{name: "a variable named refresh is not the flag", env: map[string]string{"TF_CLI_ARGS_plan": "-var refresh=false"}, wantArgs: []string{}},
		{name: "a drift check refreshes by default", command: "drift", wantArgs: []string{}},
		{name: "a drift check ignores refresh false", command: "drift", root: "refresh: false\n", wantArgs: []string{}},
		{
			name:     "a drift check ignores an instance's refresh false",
			command:  "drift",
			stack:    "refresh: false\ninstances:\n  prod: { refresh: false }\n  dev: {}\n",
			key:      "stacks/app:prod",
			wantArgs: []string{},
		},
		{
			name:          "a drift check warns about TF_CLI_ARGS_plan",
			command:       "drift",
			root:          "env:\n  TF_CLI_ARGS_plan: { plan: \"-refresh=false\" }\n",
			wantArgs:      []string{},
			wantNoRefresh: true,
			wantWarning:   true,
		},
		{
			name:          "a drift check warns about TF_CLI_ARGS",
			command:       "drift",
			env:           map[string]string{"TF_CLI_ARGS": "-refresh=false"},
			wantArgs:      []string{},
			wantNoRefresh: true,
			wantWarning:   true,
		},
		{name: "a drift value that refreshes", command: "drift", root: "env:\n  TF_CLI_ARGS_plan: { plan: \"-refresh=false\", drift: \"\" }\n", wantArgs: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			fs := newFakeServer(t)
			command := tt.command
			if command == "" {
				command = "plan"
				h.ci(fs, "pull_request", prPayload())
			} else {
				h.ci(fs, "workflow_dispatch", dispatchPayload("run-drift", headSHA))
				h.tf.PlanExit = 0
				h.tf.ShowJSON = filepath.Join(filepath.Dir(h.tf.ShowJSON), "plan_noop.json")
			}
			writeFile(t, filepath.Join(h.root, "stackorder.yaml"), "version: 1\n"+tt.root)
			if tt.stack != "" {
				writeFile(t, filepath.Join(h.root, "stacks", "app", ".stackorder.yaml"), tt.stack)
			}
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			key := tt.key
			if key == "" {
				key = "stacks/app"
			}
			r := h.run(command, "--stack", key, "--run-id", "run-1")
			require.Equal(t, 0, r.code, r.stdout+r.stderr)
			assert.Equal(t, tt.wantArgs, refreshArgs(h.tfCall("plan").args))
			for _, c := range h.tfLog() {
				if c.args[0] != "plan" {
					assert.Empty(t, refreshArgs(c.args), "terraform %s", c.args[0])
				}
			}
			assert.Equal(t, tt.wantNoRefresh, fs.lastResult().Result.WithoutRefresh())
			assert.Equal(t, tt.wantNoRefresh, strings.Contains(h.stepSummary(), " without refresh:**"), h.stepSummary())
			if tt.wantWarning {
				assert.Contains(t, r.stderr, driftWarning)
			} else {
				assert.NotContains(t, r.stderr, driftWarning)
			}
		})
	}
}

func TestRefreshOfApply(t *testing.T) {
	tests := []struct {
		name          string
		root          string
		saved         bool
		upstream      bool
		planNoRefresh bool
		wantPlan      bool
		wantPlanArgs  []string
		wantNoRefresh *bool
		wantNote      bool
	}{
		{name: "a saved plan is applied as it is", root: "refresh: false\n", saved: true},
		{name: "a saved plan made without refresh keeps its note", root: "refresh: false\n", saved: true, planNoRefresh: true, wantNote: true},
		{
			name:          "a new plan when apply.from_plan is false",
			root:          "refresh: false\napply:\n  from_plan: false\n",
			saved:         true,
			wantPlan:      true,
			wantPlanArgs:  []string{"-refresh=false"},
			wantNoRefresh: new(true),
			wantNote:      true,
		},
		{name: "a new plan of a missing plan file", root: "refresh: false\n", wantPlan: true, wantPlanArgs: []string{"-refresh=false"}, wantNoRefresh: new(true), wantNote: true},
		{name: "a new plan refreshes by default", root: "apply:\n  from_plan: false\n", saved: true, wantPlan: true, wantPlanArgs: []string{}, wantNoRefresh: new(false)},
		{
			name:          "a new plan that refreshes although the plan job did not",
			root:          "env:\n  TF_CLI_ARGS_plan: { plan: \"-refresh=false\" }\napply:\n  from_plan: false\n",
			saved:         true,
			wantPlan:      true,
			wantPlanArgs:  []string{},
			wantNoRefresh: new(false),
			planNoRefresh: true,
		},
		{
			name:          "a new plan after upstream stacks applied",
			root:          "refresh: false\n",
			saved:         true,
			upstream:      true,
			wantPlan:      true,
			wantPlanArgs:  []string{"-refresh=false"},
			wantNoRefresh: new(true),
			wantNote:      true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, fs := newApplyHarness(t)
			row := plannedRow()
			row.NoRefresh = tt.planNoRefresh
			if tt.upstream {
				row.ReplanAfter = []string{"stacks/vpc"}
			}
			fs.setRun(applyRun(h.sha, v1.RunApplying, row))
			if tt.saved {
				h.savedPlan(h.sha)
			}
			writeFile(t, filepath.Join(h.root, "stackorder.yaml"), "version: 1\n"+tt.root)
			r := h.run("apply", "--stack", "stacks/app")
			require.Equal(t, 0, r.code, r.stdout+r.stderr)
			assert.Empty(t, refreshArgs(h.tfCall("apply").args))
			if tt.wantPlan {
				assert.Equal(t, tt.wantPlanArgs, refreshArgs(h.tfCall("plan").args))
			} else {
				assert.NotContains(t, h.tfCommands(), "plan")
			}
			assert.Equal(t, tt.wantNoRefresh, fs.lastResult().Result.NoRefresh)
			assert.Equal(t, tt.wantNote, strings.Contains(h.stepSummary(), "**Planned without refresh:**"), h.stepSummary())
		})
	}
}
