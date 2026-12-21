package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func lockArgs(args []string) []string {
	out := []string{}
	for _, a := range args {
		if strings.HasPrefix(a, "-lock") {
			out = append(out, a)
		}
	}
	return out
}

func TestStateLockFlagsOfPlanAndDrift(t *testing.T) {
	tests := []struct {
		name    string
		root    string
		stack   string
		key     string
		env     map[string]string
		flags   []string
		command string
		want    []string
	}{
		{name: "plan waits five minutes by default", want: []string{"-lock-timeout=5m0s"}},
		{name: "drift waits five minutes by default", command: "drift", want: []string{"-lock-timeout=5m0s"}},
		{name: "a root duration", root: "state_lock_timeout: 90s\n", want: []string{"-lock-timeout=1m30s"}},
		{name: "the plan value of a root object", root: "state_lock_timeout: { plan: 1m, apply: 10m }\n", want: []string{"-lock-timeout=1m0s"}},
		{name: "drift falls back to plan", command: "drift", root: "state_lock_timeout: { plan: 1m, apply: 10m }\n", want: []string{"-lock-timeout=1m0s"}},
		{name: "the drift value", command: "drift", root: "state_lock_timeout: { plan: 1m, drift: 15m }\n", want: []string{"-lock-timeout=15m0s"}},
		{
			name:  "an instance overrides the stack and the root",
			root:  "state_lock_timeout: 1m\n",
			stack: "state_lock_timeout: 2m\ninstances:\n  prod:\n    state_lock_timeout: { plan: 20s }\n  dev: {}\n",
			key:   "stacks/app:prod",
			want:  []string{"-lock-timeout=20s"},
		},
		{
			name:  "a stack overrides the root",
			root:  "state_lock_timeout: 1m\n",
			stack: "state_lock_timeout: 2m\ninstances:\n  prod:\n    state_lock_timeout: { apply: 20s }\n  dev: {}\n",
			key:   "stacks/app:prod",
			want:  []string{"-lock-timeout=2m0s"},
		},
		{name: "zero passes nothing", root: "state_lock_timeout: 0s\n", want: []string{}},
		{name: "TF_CLI_ARGS_plan carries the timeout", env: map[string]string{"TF_CLI_ARGS_plan": "-lock-timeout=2m"}, want: []string{}},
		{name: "TF_CLI_ARGS carries the timeout", env: map[string]string{"TF_CLI_ARGS": "-parallelism=4 --lock-timeout 3m"}, want: []string{}},
		{name: "TF_CLI_ARGS_apply leaves the plan alone", env: map[string]string{"TF_CLI_ARGS_apply": "-lock-timeout=2m"}, want: []string{"-lock-timeout=5m0s"}},
		{name: "a configured TF_CLI_ARGS_plan", root: "env:\n  TF_CLI_ARGS_plan: \"-lock-timeout=1m\"\n", want: []string{}},
		{name: "a configured TF_CLI_ARGS_plan for apply only", root: "env:\n  TF_CLI_ARGS_plan: { apply: \"-lock-timeout=1m\" }\n", want: []string{"-lock-timeout=5m0s"}},
		{name: "plan without the state lock", root: "state_lock: false\n", want: []string{"-lock=false"}},
		{name: "drift without the state lock", command: "drift", root: "state_lock: false\n", want: []string{"-lock=false"}},
		{name: "drift falls back to the plan's state lock", command: "drift", root: "state_lock: { plan: false }\n", want: []string{"-lock=false"}},
		{name: "drift keeps its own state lock", command: "drift", root: "state_lock: { plan: false, drift: true }\n", want: []string{"-lock-timeout=5m0s"}},
		{name: "an instance takes the lock again", root: "state_lock: false\n", stack: "instances:\n  prod: { state_lock: true }\n  dev: {}\n", key: "stacks/app:prod", want: []string{"-lock-timeout=5m0s"}},
		{name: "TF_CLI_ARGS takes the lock", root: "state_lock: false\n", env: map[string]string{"TF_CLI_ARGS": "-lock=true"}, want: []string{"-lock-timeout=5m0s"}},
		{name: "TF_CLI_ARGS_plan takes the lock with a bare flag", root: "state_lock: false\n", env: map[string]string{"TF_CLI_ARGS_plan": "-lock"}, want: []string{"-lock-timeout=5m0s"}},
		{name: "a zero flag when TF_CLI_ARGS_plan takes the lock", root: "state_lock: false\n", env: map[string]string{"TF_CLI_ARGS_plan": "-lock=true -lock-timeout=10m"}, flags: []string{"--lock-timeout=0"}, want: []string{"-lock-timeout=0s"}},
		{name: "TF_CLI_ARGS turns the lock off", env: map[string]string{"TF_CLI_ARGS": "-lock=false"}, flags: []string{"--lock-timeout=1m"}, want: []string{}},
		{name: "TF_CLI_ARGS comes after TF_CLI_ARGS_plan", env: map[string]string{"TF_CLI_ARGS": "-lock=false", "TF_CLI_ARGS_plan": "-lock=true"}, want: []string{}},
		{name: "a zero flag when TF_CLI_ARGS takes the lock over TF_CLI_ARGS_plan", root: "state_lock: false\n", env: map[string]string{"TF_CLI_ARGS": "-lock=true -lock-timeout=10m", "TF_CLI_ARGS_plan": "-lock=false"}, flags: []string{"--lock-timeout=0"}, want: []string{"-lock-timeout=0s"}},
		{name: "a var file named like the lock flag", root: "state_lock: false\n", env: map[string]string{"TF_CLI_ARGS_plan": `-var-file "-lock=true"`}, want: []string{"-lock=false"}},
		{name: "a var file named like the timeout flag", env: map[string]string{"TF_CLI_ARGS": "-var-file -lock-timeout=1m"}, want: []string{"-lock-timeout=5m0s"}},
		{name: "an operator inside $() is part of the value", root: "state_lock: false\n", env: map[string]string{"TF_CLI_ARGS_plan": "-var x=$(a;b) -lock=true"}, want: []string{"-lock-timeout=5m0s"}},
		{name: "the tool stops at a shell operator", root: "state_lock: false\n", env: map[string]string{"TF_CLI_ARGS_plan": "-parallelism=4 ; -lock=true"}, want: []string{"-lock=false"}},
		{name: "a separate timeout value", env: map[string]string{"TF_CLI_ARGS": "-lock-timeout 2m -lock=true"}, want: []string{}},
		{name: "a variable named lock is not the flag", root: "state_lock: false\n", env: map[string]string{"TF_CLI_ARGS_plan": "-var lock=true"}, want: []string{"-lock=false"}},
		{name: "a quoted value is not a flag", env: map[string]string{"TF_CLI_ARGS_plan": `-var "tags=a -lock-timeout=1m"`}, want: []string{"-lock-timeout=5m0s"}},
		{name: "a quoted flag", env: map[string]string{"TF_CLI_ARGS_plan": `'-lock-timeout=2m'`}, want: []string{}},
		{name: "the flag overrides the configuration", root: "state_lock_timeout: 10m\n", flags: []string{"--lock-timeout", "45s"}, want: []string{"-lock-timeout=45s"}},
		{name: "the flag overrides TF_CLI_ARGS_plan", env: map[string]string{"TF_CLI_ARGS_plan": "-lock-timeout=2m"}, flags: []string{"--lock-timeout=45s"}, want: []string{"-lock-timeout=45s"}},
		{name: "a zero flag overrides the configuration", root: "state_lock_timeout: 10m\n", flags: []string{"--lock-timeout=0"}, want: []string{"-lock-timeout=0s"}},
		{name: "a zero flag overrides TF_CLI_ARGS_plan", env: map[string]string{"TF_CLI_ARGS_plan": "-lock-timeout=10m"}, flags: []string{"--lock-timeout=0"}, want: []string{"-lock-timeout=0s"}},
		{name: "a zero flag overrides TF_CLI_ARGS", env: map[string]string{"TF_CLI_ARGS": "-lock-timeout=10m"}, flags: []string{"--lock-timeout", "0s"}, want: []string{"-lock-timeout=0s"}},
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
			args := append([]string{command, "--stack", key, "--run-id", "run-1"}, tt.flags...)
			r := h.run(args...)
			require.Equal(t, 0, r.code, r.stdout+r.stderr)
			assert.Equal(t, tt.want, lockArgs(h.tfCall("plan").args))
			for _, c := range h.tfLog() {
				if c.args[0] != "plan" {
					assert.Empty(t, lockArgs(c.args), "terraform %s", c.args[0])
				}
			}
		})
	}
}

func TestStateLockFlagsOfApply(t *testing.T) {
	tests := []struct {
		name      string
		root      string
		env       map[string]string
		flags     []string
		replan    bool
		wantApply []string
		wantPlan  []string
	}{
		{name: "apply waits five minutes by default", wantApply: []string{"-lock-timeout=5m0s"}},
		{
			name:      "the apply value, and the lock although plans run without it",
			root:      "state_lock_timeout: { plan: 1m, apply: 10m }\nstate_lock: false\n",
			wantApply: []string{"-lock-timeout=10m0s"},
		},
		{
			name:      "a new plan in the apply job uses the apply value",
			root:      "state_lock_timeout: { plan: 1m, apply: 10m }\nstate_lock: false\napply:\n  from_plan: false\n",
			replan:    true,
			wantPlan:  []string{"-lock-timeout=10m0s"},
			wantApply: []string{"-lock-timeout=10m0s"},
		},
		{
			name:      "TF_CLI_ARGS_plan affects only the new plan",
			root:      "apply:\n  from_plan: false\n",
			env:       map[string]string{"TF_CLI_ARGS_plan": "-lock-timeout=1m"},
			replan:    true,
			wantPlan:  []string{},
			wantApply: []string{"-lock-timeout=5m0s"},
		},
		{name: "TF_CLI_ARGS_apply carries the timeout", env: map[string]string{"TF_CLI_ARGS_apply": "-lock-timeout=1m"}, wantApply: []string{}},
		{name: "zero passes nothing", root: "state_lock_timeout: { apply: 0 }\n", wantApply: []string{}},
		{name: "the flag", root: "state_lock_timeout: 10m\n", flags: []string{"--lock-timeout", "2m"}, wantApply: []string{"-lock-timeout=2m0s"}},
		{name: "a zero flag overrides TF_CLI_ARGS_apply", env: map[string]string{"TF_CLI_ARGS_apply": "-lock-timeout=10m"}, flags: []string{"--lock-timeout=0"}, wantApply: []string{"-lock-timeout=0s"}},
		{name: "TF_CLI_ARGS_apply turns the lock off", env: map[string]string{"TF_CLI_ARGS_apply": "-lock=false"}, wantApply: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _ := newApplyHarness(t)
			h.savedPlan(h.sha)
			writeFile(t, filepath.Join(h.root, "stackorder.yaml"), "version: 1\n"+tt.root)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			r := h.run(append([]string{"apply", "--stack", "stacks/app"}, tt.flags...)...)
			require.Equal(t, 0, r.code, r.stdout+r.stderr)
			assert.Equal(t, tt.wantApply, lockArgs(h.tfCall("apply").args))
			if tt.replan {
				assert.Equal(t, tt.wantPlan, lockArgs(h.tfCall("plan").args))
			} else {
				assert.NotContains(t, h.tfCommands(), "plan")
			}
		})
	}
}

func TestStateLockRefusals(t *testing.T) {
	t.Run("a flag that is not a duration", func(t *testing.T) {
		for _, command := range []string{"plan", "apply", "drift"} {
			h := newHarness(t)
			r := h.run(command, "--stack", "stacks/app", "--lock-timeout", "soon")
			assert.Equal(t, ExitFailure, r.code, command)
			assert.Contains(t, r.stderr, `--lock-timeout: "soon" is not a duration`, command)
			assert.Empty(t, h.tfCalls(), command)
		}
	})
	t.Run("a negative flag", func(t *testing.T) {
		h := newHarness(t)
		r := h.run("plan", "--stack", "stacks/app", "--lock-timeout=-1m")
		assert.Equal(t, ExitFailure, r.code)
		assert.Contains(t, r.stderr, `--lock-timeout: "-1m" is negative`)
	})
	t.Run("an apply without the state lock", func(t *testing.T) {
		h := newHarness(t)
		fs := newFakeServer(t)
		h.ci(fs, "pull_request", prPayload())
		writeFile(t, filepath.Join(h.root, "stackorder.yaml"), "version: 1\nstate_lock: { apply: false }\n")
		r := h.run("plan", "--stack", "stacks/app", "--run-id", "run-1")
		assert.Equal(t, ExitFailure, r.code)
		assert.Contains(t, r.stderr, "state_lock.apply: an apply always takes the state lock")
		assert.NotContains(t, h.tfCommands(), "plan")
	})
}

func TestShellFields(t *testing.T) {
	tests := map[string][]string{
		"":                                  {},
		"-var x=$(a;b) -lock=true":          {"-var", "x=$(a;b)", "-lock=true"},
		"  -lock=false \t -parallelism=4\n": {"-lock=false", "-parallelism=4"},
		`-var 'a=b c' -var "d=e f"`:         {"-var", "a=b c", "-var", "d=e f"},
		`-var a\ b -var "x=\"y\""`:          {"-var", "a b", "-var", `x="y"`},
		`-var 'a=\n' ''`:                    {"-var", `a=\n`, ""},
		"-parallelism=4 ; -lock=false":      {"-parallelism=4"},
		"-var a=b| -lock=false":             {"-var", "a=b"},
		`-var "a=;" -var a\&b`:              {"-var", "a=;", "-var", "a&b"},
	}
	for in, want := range tests {
		assert.Equal(t, want, shellFields(in), in)
	}
}
