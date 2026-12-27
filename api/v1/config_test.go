package v1_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func strictYAML(src string, out any) error {
	dec := yaml.NewDecoder(strings.NewReader(src))
	dec.KnownFields(true)
	return dec.Decode(out)
}

func ptr(s string) *string { return &s }

func TestInstancesForms(t *testing.T) {
	prod := v1.InstanceConfig{
		Environment: "production",
		Workspace:   "{{ .Instance }}",
		VarFiles:    []string{"prod.tfvars"},
		Env:         v1.EnvConfig{"ROLE": {Modes: &v1.EnvModes{Apply: ptr("deployer")}}},
		Apply:       &v1.StackApplyConfig{AllowedTeams: []string{"prod-team"}},
	}
	tests := []struct {
		name     string
		yaml     string
		json     string
		want     v1.Instances
		wantJSON string
	}{
		{
			name:     "list",
			yaml:     "instances: [prod, dev]\n",
			json:     `{"instances":["prod","dev"]}`,
			want:     v1.Instances{"prod": {}, "dev": {}},
			wantJSON: `{"instances":{"dev":{},"prod":{}}}`,
		},
		{
			name: "map",
			yaml: `instances:
  dev:
  prod:
    environment: production
    workspace: "{{ .Instance }}"
    var_files: [prod.tfvars]
    env: { ROLE: { apply: deployer } }
    apply: { allowed_teams: [prod-team] }
`,
			json:     `{"instances":{"prod":{"environment":"production","workspace":"{{ .Instance }}","var_files":["prod.tfvars"],"env":{"ROLE":{"apply":"deployer"}},"apply":{"allowed_teams":["prod-team"]}},"dev":{}}}`,
			want:     v1.Instances{"prod": prod, "dev": {}},
			wantJSON: `{"instances":{"dev":{},"prod":{"environment":"production","workspace":"{{ .Instance }}","var_files":["prod.tfvars"],"env":{"ROLE":{"apply":"deployer"}},"apply":{"allowed_teams":["prod-team"]}}}}`,
		},
		{
			name:     "empty list",
			yaml:     "instances: []\n",
			json:     `{"instances":[]}`,
			want:     v1.Instances{},
			wantJSON: `{}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fromYAML v1.StackConfig
			require.NoError(t, strictYAML(tt.yaml, &fromYAML))
			if diff := cmp.Diff(tt.want, fromYAML.Instances); diff != "" {
				t.Errorf("YAML mismatch (-want +got):\n%s", diff)
			}

			var fromJSON v1.StackConfig
			require.NoError(t, json.Unmarshal([]byte(tt.json), &fromJSON))
			if diff := cmp.Diff(tt.want, fromJSON.Instances); diff != "" {
				t.Errorf("JSON mismatch (-want +got):\n%s", diff)
			}

			encoded, err := json.Marshal(fromYAML)
			require.NoError(t, err)
			assert.JSONEq(t, tt.wantJSON, string(encoded))
			again, err := json.Marshal(fromJSON)
			require.NoError(t, err)
			assert.Equal(t, string(encoded), string(again), "deterministic encoding")

			var roundTrip v1.StackConfig
			require.NoError(t, json.Unmarshal(encoded, &roundTrip))
			assert.Equal(t, fromYAML.Instances.Names(), roundTrip.Instances.Names())

			out, err := yaml.Marshal(fromYAML)
			require.NoError(t, err)
			var yamlTrip v1.StackConfig
			require.NoError(t, yaml.Unmarshal(out, &yamlTrip))
			if len(tt.want) > 0 {
				if diff := cmp.Diff(tt.want, yamlTrip.Instances, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("YAML round trip mismatch (-want +got):\n%s", diff)
				}
			}
		})
	}
}

func TestInstancesErrors(t *testing.T) {
	tests := []struct {
		name, yaml, json, want string
	}{
		{name: "duplicate name", yaml: "instances: [a, a]\n", json: `{"instances":["a","a"]}`, want: `"a" is listed twice`},
		{name: "scalar", yaml: "instances: a\n", json: `{"instances":"a"}`, want: "instances"},
		{name: "list of objects", yaml: "instances: [{a: 1}]\n", json: `{"instances":[{"a":1}]}`, want: "cannot"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var s v1.StackConfig
			assert.ErrorContains(t, strictYAML(tt.yaml, &s), tt.want)
			assert.Error(t, json.Unmarshal([]byte(tt.json), &s))
		})
	}
}

func TestYAMLNullsAreRefused(t *testing.T) {
	tests := []struct{ name, yaml, want string }{
		{name: "null instance name", yaml: "instances: [null]\n", want: "instances[0]: empty instance name"},
		{name: "empty list item", yaml: "instances:\n  - a\n  -\n", want: "instances[1]: empty instance name"},
		{name: "null env value", yaml: "env:\n  X: ~\n", want: "env.X: no value"},
		{name: "missing env value", yaml: "env:\n  X:\n", want: "env.X: no value"},
		{name: "null outputs readers", yaml: "outputs:\n  readers: ~\n", want: "outputs.readers: no value; write []"},
		{name: "missing outputs readers", yaml: "outputs:\n  readers:\n  sensitive: share\n", want: "outputs.readers: no value"},
		{name: "missing instance outputs readers", yaml: "instances:\n  blue:\n    outputs: { readers: }\n", want: "outputs.readers: no value"},
		{name: "null reader", yaml: "outputs:\n  readers: [stacks/a, ~]\n", want: "outputs.readers[1]: no value"},
		{name: "only a null reader", yaml: "outputs:\n  readers: [~]\n", want: "outputs.readers[0]: no value"},
		{name: "empty reader item", yaml: "outputs:\n  readers:\n    -\n", want: "outputs.readers[0]: no value"},
		{name: "missing instance outputs", yaml: "instances:\n  blue:\n    outputs:\n", want: "instances.blue.outputs: no value; write { readers: [] }"},
		{name: "null instance outputs", yaml: "instances:\n  blue: { outputs: ~ }\n  green: {}\n", want: "instances.blue.outputs: no value"},
		{name: "null watch glob", yaml: "watch: [null]\n", want: "watch[0]: no value"},
		{name: "empty instance watch item", yaml: "instances:\n  blue:\n    watch:\n      - a.yaml\n      -\n", want: "watch[1]: no value"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var s v1.StackConfig
			assert.ErrorContains(t, strictYAML(tt.yaml, &s), tt.want)
		})
	}
}

func TestInstancesStrictYAML(t *testing.T) {
	var s v1.StackConfig
	err := strictYAML("instances:\n  prod: { stage: x }\n", &s)
	assert.ErrorContains(t, err, "field stage not found")
	err = strictYAML("env:\n  X: { plan: a, deploy: b }\n", &s)
	assert.ErrorContains(t, err, "field deploy not found")
	err = strictYAML("outputs: { reader: [stacks/a] }\n", &s)
	assert.ErrorContains(t, err, "field reader not found")
	err = strictYAML("instances:\n  blue: { outputs: { readers: [], share: true } }\n", &s)
	assert.ErrorContains(t, err, "field share not found")
}

func TestInstancesNames(t *testing.T) {
	assert.Equal(t, []string{"a", "b", "c"}, v1.Instances{"c": {}, "a": {}, "b": {}}.Names())
	assert.Empty(t, v1.Instances(nil).Names())
}

func TestEnvValueShapes(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		json string
		want v1.EnvValue
	}{
		{name: "string", yaml: "x", json: `"x"`, want: v1.EnvString("x")},
		{name: "empty string", yaml: `""`, json: `""`, want: v1.EnvString("")},
		{name: "number spelled in YAML", yaml: "8080", json: `"8080"`, want: v1.EnvString("8080")},
		{name: "template", yaml: `"{{ .Instance }}"`, json: `"{{ .Instance }}"`, want: v1.EnvString("{{ .Instance }}")},
		{
			name: "all modes",
			yaml: "{plan: reader, apply: deployer, drift: auditor}",
			json: `{"plan":"reader","apply":"deployer","drift":"auditor"}`,
			want: v1.EnvValue{Modes: &v1.EnvModes{Plan: ptr("reader"), Apply: ptr("deployer"), Drift: ptr("auditor")}},
		},
		{
			name: "some modes, one empty",
			yaml: `{apply: ""}`,
			json: `{"apply":""}`,
			want: v1.EnvValue{Modes: &v1.EnvModes{Apply: ptr("")}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fromYAML v1.EnvConfig
			require.NoError(t, strictYAML("X: "+tt.yaml+"\n", &fromYAML))
			if diff := cmp.Diff(tt.want, fromYAML["X"]); diff != "" {
				t.Errorf("YAML mismatch (-want +got):\n%s", diff)
			}

			var fromJSON v1.EnvValue
			require.NoError(t, json.Unmarshal([]byte(tt.json), &fromJSON))
			if diff := cmp.Diff(tt.want, fromJSON); diff != "" {
				t.Errorf("JSON mismatch (-want +got):\n%s", diff)
			}

			encoded, err := json.Marshal(tt.want)
			require.NoError(t, err)
			assert.JSONEq(t, tt.json, string(encoded))

			out, err := yaml.Marshal(v1.EnvConfig{"X": tt.want})
			require.NoError(t, err)
			var yamlTrip v1.EnvConfig
			require.NoError(t, strictYAML(string(out), &yamlTrip))
			if diff := cmp.Diff(tt.want, yamlTrip["X"]); diff != "" {
				t.Errorf("YAML round trip mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestEnvValueErrors(t *testing.T) {
	var v v1.EnvValue
	assert.Error(t, json.Unmarshal([]byte(`1`), &v))
	assert.Error(t, json.Unmarshal([]byte(`["a"]`), &v))
	var env v1.EnvConfig
	assert.ErrorContains(t, strictYAML("X: [a]\n", &env), "env value must be a string or a map")
}

func TestOutputsConfigRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		json string
		want v1.OutputsConfig
	}{
		{name: "nothing set", yaml: "{}\n", json: `{"readers":null}`},
		{
			name: "readers unset",
			yaml: "sensitive: share\n",
			json: `{"readers":null,"sensitive":"share"}`,
			want: v1.OutputsConfig{Sensitive: v1.OutputsShare},
		},
		{
			name: "no reader",
			yaml: "readers: []\n",
			json: `{"readers":[]}`,
			want: v1.OutputsConfig{Readers: []string{}},
		},
		{
			name: "readers",
			yaml: "readers:\n  - stacks/prod/eks\n  - \"stacks/prod/apps:*\"\n  - acme/platform//clusters/**\nsensitive: withhold\n",
			json: `{"readers":["stacks/prod/eks","stacks/prod/apps:*","acme/platform//clusters/**"],"sensitive":"withhold"}`,
			want: v1.OutputsConfig{
				Readers:   []string{"stacks/prod/eks", "stacks/prod/apps:*", "acme/platform//clusters/**"},
				Sensitive: v1.OutputsWithhold,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fromYAML v1.OutputsConfig
			require.NoError(t, strictYAML(tt.yaml, &fromYAML))
			if diff := cmp.Diff(tt.want, fromYAML); diff != "" {
				t.Errorf("YAML mismatch (-want +got):\n%s", diff)
			}

			encoded, err := json.Marshal(fromYAML)
			require.NoError(t, err)
			assert.JSONEq(t, tt.json, string(encoded))
			var fromJSON v1.OutputsConfig
			require.NoError(t, json.Unmarshal(encoded, &fromJSON))
			if diff := cmp.Diff(tt.want, fromJSON); diff != "" {
				t.Errorf("JSON round trip mismatch (-want +got):\n%s", diff)
			}

			out, err := yaml.Marshal(fromYAML)
			require.NoError(t, err)
			var yamlTrip v1.OutputsConfig
			require.NoError(t, strictYAML(string(out), &yamlTrip))
			if diff := cmp.Diff(tt.want, yamlTrip); diff != "" {
				t.Errorf("YAML round trip mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestOutputsConfigAtEveryLevel(t *testing.T) {
	var root v1.RepoConfig
	require.NoError(t, strictYAML("outputs: { readers: [\"**\"] }\n", &root))
	var stack v1.StackConfig
	require.NoError(t, strictYAML("outputs: { sensitive: share }\ninstances:\n  blue: { outputs: { readers: [] } }\n  green: {}\n", &stack))

	encoded, err := json.Marshal(stack)
	require.NoError(t, err)
	assert.JSONEq(t, `{"outputs":{"readers":null,"sensitive":"share"},"instances":{"blue":{"outputs":{"readers":[]}},"green":{}}}`, string(encoded))
	var decoded v1.StackConfig
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	want := v1.StackConfig{
		Outputs:   &v1.OutputsConfig{Sensitive: v1.OutputsShare},
		Instances: v1.Instances{"blue": {Outputs: &v1.OutputsConfig{Readers: []string{}}}, "green": {}},
	}
	if diff := cmp.Diff(want, decoded); diff != "" {
		t.Errorf("stack mismatch (-want +got):\n%s", diff)
	}

	encoded, err = json.Marshal(root)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"outputs":{"readers":["**"]}`)
	encoded, err = json.Marshal(v1.StackConfig{})
	require.NoError(t, err)
	assert.JSONEq(t, `{}`, string(encoded), "an unset outputs is left out")
}

func TestRepoConfigJSONOmitsUnsetInstanceKeys(t *testing.T) {
	encoded, err := json.Marshal(v1.RepoConfig{Version: 1})
	require.NoError(t, err)
	for _, key := range []string{"exclude", "instances", "backend_config", "var_files", `"env"`} {
		assert.NotContains(t, string(encoded), key)
	}
	encoded, err = json.Marshal(v1.RepoConfig{Stacks: v1.StacksConfig{Instances: v1.InstancesConfig{FromVarFiles: "w/*.tfvars"}}})
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"instances":{"from_var_files":"w/*.tfvars"}`)
}

func TestStackKeyWithInstance(t *testing.T) {
	tests := []struct {
		path, instance, key string
	}{
		{"./stacks/a/", "", "stacks/a"},
		{"stacks/a", "default", "stacks/a"},
		{"stacks/a", "eu-west-1", "stacks/a:eu-west-1"},
		{"stacks/a", "v1.2_x", "stacks/a:v1.2_x"},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			assert.Equal(t, tt.key, v1.StackKey(tt.path, tt.instance))
			p, instance := v1.SplitStackKey(tt.key)
			assert.Equal(t, strings.Trim(strings.TrimPrefix(tt.path, "./"), "/"), p)
			if tt.instance != "default" {
				assert.Equal(t, tt.instance, instance)
			}
		})
	}
}

func TestStateLockSettingShapes(t *testing.T) {
	off, on := false, true
	tests := []struct {
		name string
		yaml string
		json string
		want v1.StackConfig
	}{
		{
			name: "duration and boolean",
			yaml: "state_lock_timeout: 5m\nstate_lock: false\n",
			json: `{"state_lock_timeout":"5m","state_lock":false}`,
			want: v1.StackConfig{StateLockTimeout: &v1.LockTimeout{Value: "5m"}, StateLock: &v1.StateLock{Value: false}},
		},
		{
			name: "per mode",
			yaml: "state_lock_timeout: {plan: 90s, apply: 10m}\nstate_lock: {plan: false, apply: true}\n",
			json: `{"state_lock_timeout":{"plan":"90s","apply":"10m"},"state_lock":{"plan":false,"apply":true}}`,
			want: v1.StackConfig{
				StateLockTimeout: &v1.LockTimeout{Modes: &v1.LockTimeoutModes{Plan: ptr("90s"), Apply: ptr("10m")}},
				StateLock:        &v1.StateLock{Modes: &v1.StateLockModes{Plan: &off, Apply: &on}},
			},
		},
		{
			name: "number spelled in YAML",
			yaml: "state_lock_timeout: 0\n",
			json: `{"state_lock_timeout":"0"}`,
			want: v1.StackConfig{StateLockTimeout: &v1.LockTimeout{Value: "0"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fromYAML v1.StackConfig
			require.NoError(t, strictYAML(tt.yaml, &fromYAML))
			if diff := cmp.Diff(tt.want, fromYAML); diff != "" {
				t.Errorf("YAML mismatch (-want +got):\n%s", diff)
			}

			var fromJSON v1.StackConfig
			require.NoError(t, json.Unmarshal([]byte(tt.json), &fromJSON))
			if diff := cmp.Diff(tt.want, fromJSON); diff != "" {
				t.Errorf("JSON mismatch (-want +got):\n%s", diff)
			}

			encoded, err := json.Marshal(tt.want)
			require.NoError(t, err)
			assert.JSONEq(t, tt.json, string(encoded))

			out, err := yaml.Marshal(tt.want)
			require.NoError(t, err)
			var yamlTrip v1.StackConfig
			require.NoError(t, strictYAML(string(out), &yamlTrip))
			if diff := cmp.Diff(tt.want, v1.StackConfig{StateLockTimeout: yamlTrip.StateLockTimeout, StateLock: yamlTrip.StateLock}); diff != "" {
				t.Errorf("YAML round trip mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestStateLockSettingErrors(t *testing.T) {
	var c v1.StackConfig
	assert.ErrorContains(t, strictYAML("state_lock_timeout: [5m]\n", &c), "state_lock_timeout must be a duration or a map")
	assert.ErrorContains(t, strictYAML("state_lock_timeout: {deploy: 5m}\n", &c), "field deploy not found")
	assert.ErrorContains(t, strictYAML("state_lock: off-ish\n", &c), "state_lock must be true, false or a map")
	assert.ErrorContains(t, strictYAML("state_lock: [false]\n", &c), "state_lock must be true, false or a map")
	assert.Error(t, json.Unmarshal([]byte(`{"state_lock_timeout":300}`), &c))
	assert.Error(t, json.Unmarshal([]byte(`{"state_lock":"false"}`), &c))
}

func TestRefreshSetting(t *testing.T) {
	var root v1.RepoConfig
	require.NoError(t, strictYAML("refresh: false\n", &root))
	require.NotNil(t, root.Refresh)
	assert.False(t, *root.Refresh)

	var stack v1.StackConfig
	require.NoError(t, strictYAML("refresh: true\ninstances:\n  prod:\n    refresh: false\n", &stack))
	require.NotNil(t, stack.Refresh)
	assert.True(t, *stack.Refresh)
	require.NotNil(t, stack.Instances["prod"].Refresh)
	assert.False(t, *stack.Instances["prod"].Refresh)

	encoded, err := json.Marshal(v1.InstanceConfig{Refresh: stack.Instances["prod"].Refresh})
	require.NoError(t, err)
	assert.JSONEq(t, `{"refresh":false}`, string(encoded))
	encoded, err = json.Marshal(v1.InstanceConfig{})
	require.NoError(t, err)
	assert.JSONEq(t, `{}`, string(encoded))

	assert.Error(t, strictYAML("refresh: sometimes\n", &stack))
}
