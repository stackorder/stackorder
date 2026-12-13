package faketf

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const createPlan = `{"format_version":"1.2","resource_changes":[` +
	`{"address":"terraform_data.vpc","change":{"actions":["create"]}},` +
	`{"address":"terraform_data.old","change":{"actions":["delete","create"]}},` +
	`{"address":"data.x.y","change":{"actions":["read"]}}]}`

type fixture struct {
	t    *testing.T
	root string
	cfg  Config
	env  []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	show := filepath.Join(dir, "create.json")
	require.NoError(t, os.WriteFile(show, []byte(createPlan), 0o600))
	root := filepath.Join(dir, "repo")
	for _, d := range []string{"stacks/prod/vpc", "stacks/prod/apps", "other"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, d), 0o750))
	}
	return &fixture{t: t, root: root, cfg: Config{
		Log:     filepath.Join(dir, "calls.jsonl"),
		Default: Behavior{PlanExit: 0, ShowJSON: show},
		Stacks: map[string]Behavior{
			"stacks/prod/vpc": {PlanExit: 2, ShowJSON: show, ApplyExit: 1},
			"vpc":             {PlanExit: 1},
		},
	}}
}

type result struct {
	code           int
	stdout, stderr string
}

func (f *fixture) run(dir string, args ...string) result {
	f.t.Helper()
	path := WriteConfig(f.t, f.cfg)
	var stdout, stderr bytes.Buffer
	code := Run(args, append([]string{EnvConfig + "=" + path}, f.env...), filepath.Join(f.root, dir), &stdout, &stderr)
	return result{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func TestVersion(t *testing.T) {
	f := newFixture(t)
	r := f.run("other", "version", "-json")
	require.Equal(t, 0, r.code, r.stderr)
	var v map[string]any
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &v))
	assert.Equal(t, DefaultVersion, v["terraform_version"])
	assert.Contains(t, v, "terraform_outdated", "terraform reports terraform_outdated")

	f.cfg.Tofu, f.cfg.Version = true, "1.12.0"
	r = f.run("other", "version", "-json")
	v = nil
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &v))
	assert.Equal(t, "1.12.0", v["terraform_version"])
	assert.NotContains(t, v, "terraform_outdated", "tofu does not")
}

func TestStackBehaviorByLongestSuffix(t *testing.T) {
	f := newFixture(t)
	tests := []struct {
		dir  string
		want int
	}{
		{"stacks/prod/vpc", 2},
		{"stacks/prod/apps", 0},
		{"other", 0},
	}
	for _, tt := range tests {
		t.Run(tt.dir, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "plan.tfplan")
			r := f.run(tt.dir, "plan", "-input=false", "-detailed-exitcode", "-out="+out)
			assert.Equal(t, tt.want, r.code, r.stderr)
			assert.FileExists(t, out, "a plan that does not fail writes its -out file")
		})
	}
	assert.Equal(t, 1, f.cfg.Stack("/x/vpc").PlanExit, "a shorter key matches a directory that ends with it")
}

func TestStackBehaviorByKey(t *testing.T) {
	f := newFixture(t)
	f.cfg.Stacks["stacks/prod/apps:blue"] = Behavior{PlanExit: 2}
	f.cfg.Stacks["stacks/prod/apps:red"] = Behavior{PlanExit: 1}
	tests := []struct {
		name  string
		dir   string
		stack string
		want  int
	}{
		{name: "a key names its instance", dir: "stacks/prod/apps", stack: "stacks/prod/apps:blue", want: 2},
		{name: "another instance of the directory", dir: "stacks/prod/apps", stack: "stacks/prod/apps:red", want: 1},
		{name: "an unknown key falls back to the directory", dir: "stacks/prod/vpc", stack: "stacks/prod/vpc:green", want: 2},
		{name: "a key without an instance", dir: "stacks/prod/vpc", stack: "stacks/prod/vpc", want: 2},
		{name: "no key", dir: "stacks/prod/apps", want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f.env = nil
			if tt.stack != "" {
				f.env = []string{EnvStack + "=" + tt.stack}
			}
			out := filepath.Join(t.TempDir(), "plan.tfplan")
			r := f.run(tt.dir, "plan", "-detailed-exitcode", "-out="+out)
			assert.Equal(t, tt.want, r.code, r.stderr)
		})
	}
}

func TestPlanFailure(t *testing.T) {
	f := newFixture(t)
	f.cfg.Default.PlanExit = 1
	out := filepath.Join(t.TempDir(), "plan.tfplan")
	r := f.run("other", "plan", "-detailed-exitcode", "-out="+out)
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "Error: ")
	assert.NoFileExists(t, out)
}

func TestShow(t *testing.T) {
	f := newFixture(t)
	plan := filepath.Join(t.TempDir(), "p.tfplan")
	require.NoError(t, os.WriteFile(plan, []byte("x"), 0o600))

	r := f.run("stacks/prod/vpc", "show", "-json", "-no-color", plan)
	require.Equal(t, 0, r.code, r.stderr)
	assert.JSONEq(t, createPlan, r.stdout)

	r = f.run("stacks/prod/vpc", "show", "-no-color", plan)
	require.Equal(t, 0, r.code, r.stderr)
	assert.Contains(t, r.stdout, "# terraform_data.vpc will be created")
	assert.Contains(t, r.stdout, "# terraform_data.old will be replaced")
	assert.NotContains(t, r.stdout, "data.x.y")

	r = f.run("stacks/prod/vpc", "show", "-json", filepath.Join(t.TempDir(), "missing"))
	assert.Equal(t, 1, r.code)
}

func TestShowOfAPlanFilePrintsTheFixtureOfItsPlan(t *testing.T) {
	f := newFixture(t)
	plan := filepath.Join(t.TempDir(), "p.tfplan")
	r := f.run("stacks/prod/vpc", "plan", "-detailed-exitcode", "-out="+plan)
	require.Equal(t, 2, r.code, r.stderr)

	other := filepath.Join(t.TempDir(), "noop.json")
	require.NoError(t, os.WriteFile(other, []byte(`{"format_version":"1.2"}`), 0o600))
	vpc := f.cfg.Stacks["stacks/prod/vpc"]
	vpc.ShowJSON = other
	f.cfg.Stacks["stacks/prod/vpc"] = vpc

	r = f.run("stacks/prod/vpc", "show", "-json", "-no-color", plan)
	require.Equal(t, 0, r.code, r.stderr)
	assert.JSONEq(t, createPlan, r.stdout, "a saved plan keeps what it planned")

	fresh := filepath.Join(t.TempDir(), "fresh.tfplan")
	require.Equal(t, 2, f.run("stacks/prod/vpc", "plan", "-detailed-exitcode", "-out="+fresh).code)
	r = f.run("stacks/prod/vpc", "show", "-json", "-no-color", fresh)
	require.Equal(t, 0, r.code, r.stderr)
	assert.JSONEq(t, `{"format_version":"1.2"}`, r.stdout)
}

func TestShowState(t *testing.T) {
	const state = `{"format_version":"1.0","values":{"root_module":{"resources":[{"address":"terraform_data.vpc","mode":"managed","type":"terraform_data"}]}}}`
	f := newFixture(t)
	f.cfg.Stacks["stacks/prod/apps"] = Behavior{StateJSON: state}

	r := f.run("stacks/prod/apps", "show", "-json", "-no-color")
	require.Equal(t, 0, r.code, r.stderr)
	assert.JSONEq(t, state, r.stdout)

	r = f.run("other", "show", "-json", "-no-color")
	require.Equal(t, 0, r.code, r.stderr)
	assert.JSONEq(t, EmptyState, r.stdout)

	r = f.run("stacks/prod/apps", "show", "-json", "-no-color", filepath.Join(t.TempDir(), "missing"))
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "Failed to read the given file")
}

func TestApply(t *testing.T) {
	f := newFixture(t)
	plan := filepath.Join(t.TempDir(), "p.tfplan")
	require.NoError(t, os.WriteFile(plan, []byte("x"), 0o600))

	r := f.run("stacks/prod/apps", "apply", "-input=false", plan)
	assert.Equal(t, 0, r.code, r.stderr)
	assert.Contains(t, r.stdout, "Apply complete!")

	r = f.run("stacks/prod/vpc", "apply", "-input=false", plan)
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "Error: ")

	r = f.run("stacks/prod/apps", "apply", filepath.Join(t.TempDir(), "missing"))
	assert.Equal(t, 1, r.code, "apply needs a saved plan")
}

func TestApplyWaitsForFile(t *testing.T) {
	f := newFixture(t)
	plan := filepath.Join(t.TempDir(), "p.tfplan")
	require.NoError(t, os.WriteFile(plan, []byte("x"), 0o600))
	gate := filepath.Join(t.TempDir(), "go")
	f.cfg.Default.ApplyWaitFile = gate
	done := make(chan result, 1)
	go func() { done <- f.run("other", "apply", plan) }()
	select {
	case r := <-done:
		t.Fatalf("apply returned before the file appeared: %+v", r)
	case <-time.After(100 * time.Millisecond):
	}
	require.NoError(t, os.WriteFile(gate, nil, 0o600))
	select {
	case r := <-done:
		assert.Equal(t, 0, r.code, r.stderr)
	case <-time.After(10 * time.Second):
		t.Fatal("apply did not finish after the file appeared")
	}
}

func TestCallsAreRecorded(t *testing.T) {
	f := newFixture(t)
	f.run("stacks/prod/vpc", "init", "-input=false")
	f.run("other", "workspace", "select", "blue")
	calls := Calls(t, f.cfg.Log)
	require.Len(t, calls, 2)
	assert.Equal(t, []string{"init", "-input=false"}, calls[0].Args)
	assert.Equal(t, filepath.ToSlash(filepath.Join(f.root, "stacks/prod/vpc")), calls[0].Dir)
	assert.Equal(t, "workspace", calls[1].Args[0])
	assert.Nil(t, calls[0].Env)
	assert.Empty(t, Calls(t, filepath.Join(t.TempDir(), "none")))
}

func TestCallsRecordTheStackEnvironment(t *testing.T) {
	f := newFixture(t)
	f.env = []string{
		"TF_VAR_environment=production",
		"TF_VAR_role=deploy",
		"STACKORDER_STACK=stacks/prod/apps:blue",
		"STACKORDER_INSTANCE=blue",
		"AWS_REGION=eu-west-1",
		"TF_IN_AUTOMATION=1",
		"TF_VAR_empty=",
	}
	f.run("stacks/prod/apps", "plan", "-var-file=workspaces/blue.tfvars.json")
	calls := Calls(t, f.cfg.Log)
	require.Len(t, calls, 1)
	assert.Equal(t, map[string]string{
		"TF_VAR_environment":  "production",
		"TF_VAR_role":         "deploy",
		"TF_VAR_empty":        "",
		"STACKORDER_STACK":    "stacks/prod/apps:blue",
		"STACKORDER_INSTANCE": "blue",
	}, calls[0].Env, "only TF_VAR_ and STACKORDER_ variables are kept, never the fake's own config")
	assert.Equal(t, "stacks/prod/apps:blue", calls[0].Stack())
}

func TestMisconfigured(t *testing.T) {
	var stderr bytes.Buffer
	code := Run([]string{"version"}, nil, t.TempDir(), &bytes.Buffer{}, &stderr)
	assert.Equal(t, ExitMisconfigured, code)
	assert.Contains(t, stderr.String(), EnvConfig)
}

func TestBuild(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("the go command is not on PATH")
	}
	dir := Build(t)
	cfg := WriteConfig(t, Config{Version: "1.14.2"})
	for _, name := range []string{"terraform", "tofu"} {
		cmd := exec.CommandContext(t.Context(), filepath.Join(dir, name), "version", "-json")
		cmd.Env = append(os.Environ(), EnvConfig+"="+cfg)
		out, err := cmd.Output()
		require.NoError(t, err, name)
		assert.Contains(t, string(out), `"terraform_version":"1.14.2"`, name)
	}
}
