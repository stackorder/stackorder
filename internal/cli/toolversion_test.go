package cli

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/config"
)

func TestPlanDeclaredToolVersion(t *testing.T) {
	req := []config.RequiredVersion{{Constraint: "~> 1.9.0", Source: "stacks/app/versions.tf:2"}}
	tests := []struct {
		name         string
		rootConfig   string
		env          map[string]string
		declared     config.DeclaredToolVersion
		declaredErr  error
		tofu         bool
		wantWarnings []string
		wantTool     string
	}{
		{
			name:     "a version file the binary matches",
			declared: config.DeclaredToolVersion{File: "1.14.4", FileSource: "stacks/.terraform-version"},
			wantTool: "**Tool:** terraform 1.14.4 (version from `stacks/.terraform-version`)",
		},
		{
			name:         "a version file the binary does not match",
			declared:     config.DeclaredToolVersion{File: "1.9.8", FileSource: "stacks/.terraform-version"},
			wantWarnings: []string{"stack stacks/app wants terraform 1.9.8 but"},
			wantTool:     "**Tool:** terraform 1.14.4 (version from `stacks/.terraform-version`)",
		},
		{
			name:         "a required_version the binary does not satisfy",
			declared:     config.DeclaredToolVersion{Required: req},
			wantWarnings: []string{"stack stacks/app requires terraform ~> 1.9.0 in stacks/app/versions.tf:2 but"},
			wantTool:     "**Tool:** terraform 1.14.4 (version from `stacks/app/versions.tf:2`)",
		},
		{
			name:       "a configured tool_version that contradicts required_version",
			rootConfig: "version: 1\ntool_version: \"1.14.4\"\n",
			declared:   config.DeclaredToolVersion{Required: req},
			wantWarnings: []string{
				`stacks/app: tool_version "1.14.4" in stackorder.yaml does not satisfy required_version "~> 1.9.0" in stacks/app/versions.tf:2`,
				"stack stacks/app requires terraform ~> 1.9.0",
			},
			wantTool: "**Tool:** terraform 1.14.4 (version from `stackorder.yaml`)",
		},
		{
			name:         "warnings of reading the declared version",
			declared:     config.DeclaredToolVersion{Warnings: []string{`stacks/app/.terraform-version: "latest:^1.9" is not a version Stackorder can install; the file is ignored`}},
			wantWarnings: []string{"is not a version Stackorder can install"},
			wantTool:     "**Tool:** terraform 1.14.4\n",
		},
		{
			name:         "a declared version that cannot be read",
			rootConfig:   "version: 1\ntool_version: \"1.14.4\"\n",
			declaredErr:  errors.New("permission denied"),
			wantWarnings: []string{"stack stacks/app: the tool version it declares cannot be read and is not checked: permission denied"},
			wantTool:     "**Tool:** terraform 1.14.4 (version from `stackorder.yaml`)",
		},
		{
			name:     "the environment overrides the version",
			env:      map[string]string{EnvToolVersion: "1.14"},
			declared: config.DeclaredToolVersion{File: "1.9.8", FileSource: "stacks/.terraform-version"},
			wantTool: "**Tool:** terraform 1.14.4 (version from `STACKORDER_TOOL_VERSION`)",
		},
		{
			name:         "a blank environment value does not override the version",
			env:          map[string]string{EnvToolVersion: " "},
			declared:     config.DeclaredToolVersion{File: "1.9.8", FileSource: "stacks/.terraform-version"},
			wantWarnings: []string{"stack stacks/app wants terraform 1.9.8 but"},
			wantTool:     "**Tool:** terraform 1.14.4 (version from `stacks/.terraform-version`)",
		},
		{
			name:     "the environment overrides the tool whose declarations are read",
			env:      map[string]string{EnvTool: "tofu"},
			tofu:     true,
			declared: config.DeclaredToolVersion{File: "1.14.4", FileSource: "stacks/.opentofu-version"},
			wantTool: "**Tool:** tofu 1.14.4 (version from `stacks/.opentofu-version`)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			fs := newFakeServer(t)
			h.ci(fs, "pull_request", prPayload())
			h.tf.Tofu = tt.tofu
			if tt.rootConfig != "" {
				writeFile(t, filepath.Join(h.root, "stackorder.yaml"), tt.rootConfig)
			}
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			saved := declaredToolVersion
			t.Cleanup(func() { declaredToolVersion = saved })
			var gotPath string
			var gotTool v1.Tool
			declaredToolVersion = func(_ context.Context, _, stackPath string, tool v1.Tool) (config.DeclaredToolVersion, error) {
				gotPath, gotTool = stackPath, tool
				return tt.declared, tt.declaredErr
			}
			r := h.run("plan", "--stack", "stacks/app", "--run-id", "run-1")
			require.Equal(t, 0, r.code, r.stderr)
			assert.Equal(t, "stacks/app", gotPath)
			wantDeclared := v1.ToolTerraform
			if tt.tofu {
				wantDeclared = v1.ToolTofu
			}
			assert.Equal(t, wantDeclared, gotTool)
			if len(tt.wantWarnings) == 0 {
				assert.NotContains(t, r.stderr, "::warning::")
			}
			for _, w := range tt.wantWarnings {
				assert.Contains(t, r.stderr, w)
			}
			assert.Contains(t, h.stepSummary(), tt.wantTool)
		})
	}
}
