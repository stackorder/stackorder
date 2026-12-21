package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/tf"
)

const realStack = `terraform {
  backend "local" {}
}

variable "db_password" {
  type    = string
  default = "not-sensitive"
}

resource "terraform_data" "app" {
  input = "password = \"${var.db_password}\""
}

resource "terraform_data" "keyed" {
  for_each = toset(["y.z/w"])
  input    = var.db_password
}

output "value" {
  value = terraform_data.app.output
}
`

func TestRealToolPlanApplyAndDrift(t *testing.T) {
	for _, tool := range []v1.Tool{v1.ToolTerraform, v1.ToolTofu} {
		t.Run(string(tool), func(t *testing.T) {
			h := newHarness(t)
			t.Setenv(tf.EnvTerraformBin, "")
			t.Setenv(tf.EnvTofuBin, "")
			if _, err := tf.Detect(tool); errors.Is(err, tf.ErrToolNotFound) {
				t.Skipf("%s is not on PATH", tool)
			}
			fs := newFakeServer(t)
			writeFile(t, filepath.Join(h.root, "stackorder.yaml"), "version: 1\ntool: "+string(tool)+"\n")
			writeFile(t, filepath.Join(h.root, "stacks", "app", "main.tf"), realStack)
			sha := initGit(t, h.root)
			pr := prPayload()
			pr["pull_request"].(map[string]any)["head"].(map[string]any)["sha"] = sha
			h.ci(fs, "pull_request", pr)
			t.Setenv("TF_VAR_db_password", "hunter2hunter2")

			r := h.run("plan", "--stack", "stacks/app", "--run-id", "run-1")
			require.Equal(t, 0, r.code, r.stdout+r.stderr)
			planned := fs.lastResult().Result
			assert.Equal(t, v1.ResultSuccess, planned.Status)
			assert.True(t, planned.HasChanges)
			assert.Equal(t, 2, planned.ExitCode)
			assert.Equal(t, tool, planned.Tool)
			assert.NotEmpty(t, planned.ToolVersion)
			assert.Equal(t, &v1.Backend{Type: "local"}, planned.Backend)
			require.NotNil(t, planned.Summary)
			assert.Equal(t, []string{"terraform_data.app", `terraform_data.keyed["y.z/w"]`}, planned.Summary.Added)
			assert.Nil(t, planned.Resources)
			assert.Contains(t, planned.PlanText, "terraform_data.app will be created")
			assert.NotContains(t, planned.PlanText, "hunter2hunter2")
			assert.Contains(t, r.stdout, "::add-mask::hunter2hunter2")
			assert.NotContains(t, stripMaskCommands(r.stdout), "hunter2hunter2")
			planFile := h.outputs()["plan-file"]
			require.FileExists(t, planFile)
			var planJSON map[string]any
			data, err := os.ReadFile(planJSONPath(planFile))
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(data, &planJSON))
			assert.Contains(t, planJSON, "resource_changes")

			h.ci(fs, "workflow_dispatch", dispatchPayload("run-1", sha))
			fs.setRun(v1.Run{ID: "run-1", SHA: sha, Status: v1.RunApplying, Stacks: []v1.RunStack{{Key: "stacks/app", Status: v1.StackApplying, Summary: planned.Summary, Lock: &v1.LockInfo{RunID: "run-1"}}}})
			r = h.run("apply", "--stack", "stacks/app")
			require.Equal(t, 0, r.code, r.stdout+r.stderr)
			applied := fs.lastResult().Result
			assert.Equal(t, v1.ModeApply, applied.Mode)
			assert.Equal(t, v1.ResultSuccess, applied.Status)
			assert.NotContains(t, r.stderr, "not available", "the saved plan must be applied, not a new one")
			assert.Contains(t, r.stdout, "Apply complete!")
			assert.FileExists(t, filepath.Join(h.root, "stacks", "app", "terraform.tfstate"))
			builtin := "terraform.io/builtin/terraform"
			want := &v1.ResourceList{Total: 2, Items: []v1.StackResource{
				{Address: "terraform_data.app", Type: "terraform_data", Provider: builtin},
				{Address: `terraform_data.keyed["y.z/w"]`, Type: "terraform_data", Provider: builtin},
			}}
			assert.Equal(t, want, applied.Resources)
			assert.NotContains(t, stripMaskCommands(r.stdout), "hunter2hunter2")
			assert.NotContains(t, r.stderr, "hunter2hunter2")

			r = h.run("drift", "--stack", "stacks/app", "--run-id", "run-2")
			require.Equal(t, 0, r.code, r.stdout+r.stderr)
			drift := fs.lastResult()
			assert.Equal(t, "run-2", drift.RunID)
			assert.Equal(t, v1.ModeDrift, drift.Result.Mode)
			assert.False(t, drift.Result.HasChanges)
			assert.Equal(t, "false", h.outputs()["drifted"])
			assert.Equal(t, want, drift.Result.Resources)
			assert.NotContains(t, stripMaskCommands(r.stdout), "hunter2hunter2")
			assert.NotContains(t, r.stderr, "hunter2hunter2")
			bodies := fs.requestBodies("result")
			require.Len(t, bodies, 3)
			for _, body := range bodies[1:] {
				assert.NotContains(t, string(body), "hunter2hunter2")
			}
		})
	}
}

func stripMaskCommands(s string) string {
	var b strings.Builder
	for line := range strings.Lines(s) {
		if !strings.HasPrefix(line, "::add-mask::") {
			b.WriteString(line)
		}
	}
	return b.String()
}

type promptWriter struct {
	mu     sync.Mutex
	buf    strings.Builder
	prompt chan struct{}
	once   sync.Once
}

func (w *promptWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	if strings.Contains(w.buf.String(), "Enter a value") {
		w.once.Do(func() { close(w.prompt) })
	}
	return len(p), nil
}

func (w *promptWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestRealToolWaitsForAHeldStateLock(t *testing.T) {
	for _, tool := range []v1.Tool{v1.ToolTerraform, v1.ToolTofu} {
		t.Run(string(tool), func(t *testing.T) {
			h := newHarness(t)
			t.Setenv(tf.EnvTerraformBin, "")
			t.Setenv(tf.EnvTofuBin, "")
			bin, err := tf.Detect(tool)
			if errors.Is(err, tf.ErrToolNotFound) {
				t.Skipf("%s is not on PATH", tool)
			}
			require.NoError(t, err)
			fs := newFakeServer(t)
			writeFile(t, filepath.Join(h.root, "stackorder.yaml"), "version: 1\ntool: "+string(tool)+"\nstate_lock_timeout: 0s\n")
			dir := filepath.Dir(writeFile(t, filepath.Join(h.root, "stacks", "app", "main.tf"), realStack))
			sha := initGit(t, h.root)
			pr := prPayload()
			pr["pull_request"].(map[string]any)["head"].(map[string]any)["sha"] = sha
			h.ci(fs, "pull_request", pr)

			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			initCmd := exec.CommandContext(ctx, bin, "init", "-input=false", "-no-color")
			initCmd.Dir = dir
			out, err := initCmd.CombinedOutput()
			require.NoError(t, err, string(out))
			holder := exec.CommandContext(ctx, bin, "apply", "-no-color")
			holder.Dir = dir
			stdin, err := holder.StdinPipe()
			require.NoError(t, err)
			held := &promptWriter{prompt: make(chan struct{})}
			holder.Stdout, holder.Stderr = held, held
			require.NoError(t, holder.Start())
			wait := sync.OnceValue(holder.Wait)
			t.Cleanup(func() {
				_ = stdin.Close()
				cancel()
				_ = wait()
			})
			select {
			case <-held.prompt:
			case <-ctx.Done():
				t.Fatalf("%s apply never asked for approval:\n%s", tool, held.String())
			}

			r := h.run("plan", "--stack", "stacks/app", "--run-id", "run-1")
			require.Equal(t, ExitFailure, r.code, r.stdout+r.stderr)
			failed := fs.lastResult().Result
			assert.Equal(t, v1.ResultFailure, failed.Status)
			assert.Contains(t, failed.ErrorText, "Error acquiring the state lock")

			const hold = 2 * time.Second
			go func() {
				time.Sleep(hold)
				_, _ = io.WriteString(stdin, "no\n")
				_ = stdin.Close()
			}()
			start := time.Now()
			r = h.run("plan", "--stack", "stacks/app", "--run-id", "run-1", "--lock-timeout", "1m")
			require.Equal(t, 0, r.code, r.stdout+r.stderr)
			assert.GreaterOrEqual(t, time.Since(start), hold, "the plan waited for the lock")
			assert.Equal(t, v1.ResultSuccess, fs.lastResult().Result.Status)
			_ = wait()
			assert.Contains(t, held.String(), "Apply cancelled")
		})
	}
}
