package cli

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/config"
)

func TestCheckPostsTheVerdict(t *testing.T) {
	h := newHarness(t)
	fs := newFakeServer(t)
	h.ci(fs, "pull_request", prPayload())
	details := writeFile(t, filepath.Join(t.TempDir(), "report.txt"), "db_password = \"hunter2hunter2\"\n3 findings\n")

	r := h.run("check", "--stack", "./stacks/app:blue", "--run-id", "run-1", "--name", "policy/opa",
		"--status", "FAIL", "--summary", "3 findings", "--details-url", "https://ci.example/report", "--details-file", details)
	require.Equal(t, 0, r.code, r.stderr)
	assert.Equal(t, "stackorder/policy/opa: stacks/app:blue: fail\n", r.stdout)
	require.Len(t, fs.checks, 1)
	c := fs.checks[0]
	assert.Equal(t, "run-1", c.RunID)
	assert.Equal(t, "stacks/app:blue", c.Key)
	assert.Equal(t, "policy/opa", c.Name)
	assert.Equal(t, v1.CheckVerdict{
		Status:     v1.CheckFail,
		Summary:    "3 findings",
		Details:    "db_password = \"***\"\n3 findings\n",
		DetailsURL: "https://ci.example/report",
	}, c.Verdict)
	assert.Equal(t, []string{"Bearer oidc-token"}, fs.auth["check"])
}

func TestCheckJSONOutput(t *testing.T) {
	h := newHarness(t)
	fs := newFakeServer(t)
	h.ci(fs, "pull_request", prPayload())
	t.Setenv(EnvRunID, "run-env")
	r := h.run("--format", "json", "check", "--stack", "stacks/app", "--name", "cost", "--status", "warn")
	require.Equal(t, 0, r.code, r.stderr)
	var chk v1.Check
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &chk))
	assert.Equal(t, v1.CheckWarn, chk.Status)
	assert.Equal(t, "run-env", fs.checks[0].RunID)
}

func TestCheckErrors(t *testing.T) {
	tests := []struct {
		name  string
		args  []string
		setup func(t *testing.T, fs *fakeServer)
		want  int
		msg   string
	}{
		{name: "bad status", args: []string{"--run-id", "run-1", "--status", "maybe"}, want: ExitFailure, msg: `"maybe" is not one of pass, fail, warn`},
		{name: "no run id", args: []string{"--status", "pass"}, want: ExitFailure, msg: "check needs --run-id"},
		{name: "blank name", args: []string{"--run-id", "run-1", "--status", "pass", "--name", " "}, want: ExitFailure, msg: "--name is required"},
		{name: "missing details file", args: []string{"--run-id", "run-1", "--status", "pass", "--details-file", "/nonexistent/report"}, want: ExitFailure, msg: "--details-file"},
		{
			name:  "no server",
			args:  []string{"--run-id", "run-1", "--status", "pass"},
			setup: func(t *testing.T, _ *fakeServer) { t.Setenv(EnvServerURL, "") },
			want:  ExitFailure,
			msg:   "no server is configured",
		},
		{
			name:  "refused",
			args:  []string{"--run-id", "run-1", "--status", "pass"},
			setup: func(_ *testing.T, fs *fakeServer) { fs.failWith("check", 409, "conflict") },
			want:  ExitRefused,
			msg:   "injected conflict",
		},
		{
			name:  "unreachable",
			args:  []string{"--run-id", "run-1", "--status", "pass"},
			setup: func(t *testing.T, _ *fakeServer) { t.Setenv(EnvServerURL, deadURL(t)) },
			want:  ExitFailure,
			msg:   "server unreachable",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			fs := newFakeServer(t)
			h.ci(fs, "pull_request", prPayload())
			if tt.setup != nil {
				tt.setup(t, fs)
			}
			args := append([]string{"check", "--stack", "stacks/app", "--name", "policy"}, tt.args...)
			r := h.run(args...)
			assert.Equal(t, tt.want, r.code, r.stderr)
			assert.Contains(t, r.stderr, tt.msg)
		})
	}
}

func TestCheckResolvesTheStack(t *testing.T) {
	const secret = "s3cr3t-prod-value"
	tests := []struct {
		name      string
		stack     string
		wantCode  int
		wantErr   string
		wantKey   string
		wantWarn  string
		wantClean bool

		declaredErr error
	}{
		{name: "instance key", stack: "stacks/app:prod", wantKey: "stacks/app:prod", wantClean: true},
		{name: "bare path of a directory with instances", stack: "stacks/app", wantCode: ExitFailure, wantErr: "stack stacks/app has instances; name one as stacks/app:<instance> (dev, prod)"},
		{name: "unknown instance", stack: "stacks/app:qa", wantCode: ExitFailure, wantErr: `stack stacks/app has no instance "qa"`},
		{name: "stack missing from the checkout", stack: "stacks/gone:prod", wantKey: "stacks/gone:prod", wantWarn: "configured secrets of stacks/gone:prod are not redacted"},
		{name: "declared tool version that cannot be read", stack: "stacks/app:prod", wantKey: "stacks/app:prod", wantClean: true, declaredErr: errors.New("permission denied")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.declaredErr != nil {
				saved := declaredToolVersion
				t.Cleanup(func() { declaredToolVersion = saved })
				declaredToolVersion = func(context.Context, string, string, v1.Tool) (config.DeclaredToolVersion, error) {
					return config.DeclaredToolVersion{}, tt.declaredErr
				}
			}
			h := newHarness(t)
			fs := newFakeServer(t)
			h.ci(fs, "pull_request", prPayload())
			writeFile(t, filepath.Join(h.root, "stackorder.yaml"), "version: 1\nenv:\n  TF_VAR_db_password: \"s3cr3t-{{ .Instance }}-value\"\n")
			writeFile(t, filepath.Join(h.root, "stacks", "app", ".stackorder.yaml"), "instances: [prod, dev]\n")
			details := writeFile(t, filepath.Join(t.TempDir(), "report.txt"), "db_password = \""+secret+"\"\n")
			r := h.run("check", "--stack", tt.stack, "--run-id", "run-1", "--name", "policy", "--status", "pass",
				"--summary", "found "+secret, "--details-file", details)
			require.Equal(t, tt.wantCode, r.code, r.stderr)
			if tt.wantErr != "" {
				assert.Contains(t, r.stderr, tt.wantErr)
				assert.Empty(t, fs.checks)
				return
			}
			require.Len(t, fs.checks, 1)
			c := fs.checks[0]
			assert.Equal(t, tt.wantKey, c.Key)
			if tt.wantWarn != "" {
				assert.Contains(t, r.stderr, "::warning::")
				assert.Contains(t, r.stderr, tt.wantWarn)
			}
			if tt.wantClean {
				assert.Equal(t, "found ***", c.Verdict.Summary)
				assert.Equal(t, "db_password = \"***\"\n", c.Verdict.Details)
			}
		})
	}
}
