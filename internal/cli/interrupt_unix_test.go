//go:build unix

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/tf"
)

const stubbornHook = `#!/usr/bin/env bash
trap '' INT
: > "$STARTED"
while :; do sleep 0.1; done
`

const stubbornPlan = `#!/bin/sh
if [ "$1" = plan ]; then
  trap '' INT
  : > "$STARTED"
  while :; do sleep 0.1; done
fi
exec "$FAKE_TERRAFORM" "$@"
`

func shortActionsTimeouts(t *testing.T) {
	t.Helper()
	interrupt, report := actionsInterruptTimeout, actionsReportTimeout
	actionsInterruptTimeout, actionsReportTimeout = 200*time.Millisecond, 500*time.Millisecond
	t.Cleanup(func() { actionsInterruptTimeout, actionsReportTimeout = interrupt, report })
}

func cancelOnceStarted(t *testing.T, h *harness, args ...string) (string, error) {
	t.Helper()
	started := filepath.Join(t.TempDir(), "started")
	t.Setenv("STARTED", started)
	require.NoError(t, os.WriteFile(h.tfCfg, []byte(h.tf.shellEnv()), 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var stdout, stderr bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- Run(ctx, args, &stdout, &stderr) }()
	require.Eventually(t, func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, cliTimeout, 10*time.Millisecond)
	cancel()
	select {
	case err := <-done:
		return stderr.String(), err
	case <-time.After(4 * time.Second):
		t.Fatal("stackorder was still running 4s after its context was cancelled; the runner kills a cancelled job after about 10s")
		return "", nil
	}
}

func assertInterruptedPlanResult(t *testing.T, body []byte, wantErr string) {
	t.Helper()
	var res v1.StackResult
	require.NoError(t, json.Unmarshal(body, &res))
	assert.Equal(t, v1.ModePlan, res.Mode)
	assert.Equal(t, v1.ResultError, res.Status)
	assert.Contains(t, res.ErrorText, wantErr)
}

func TestCancelledHookInActionsIsKilledAndReported(t *testing.T) {
	shortActionsTimeouts(t)
	h := newHarness(t)
	fs := newFakeServer(t)
	h.ci(fs, "pull_request", prPayload())
	hook := filepath.Join(h.root, ".stackorder", "hooks", "pre-plan.sh")
	require.NoError(t, os.MkdirAll(filepath.Dir(hook), 0o750))
	require.NoError(t, os.WriteFile(hook, []byte(stubbornHook), 0o755)) //nolint:gosec

	stderr, err := cancelOnceStarted(t, h, "plan", "--stack", "stacks/app", "--run-id", "run-1")
	require.ErrorIs(t, err, context.Canceled, stderr)
	assert.Contains(t, stderr, "::warning::stackorder plan of stacks/app was interrupted")
	assert.Contains(t, stderr, "the state lock of stacks/app may still be held")
	bodies := fs.requestBodies("result")
	require.NotEmpty(t, bodies, "the interrupted plan reported no result")
	assertInterruptedPlanResult(t, bodies[0], "hook pre-plan interrupted")
}

func TestCancelledTerraformInActionsIsKilledAndReportedWithinTheReportTimeout(t *testing.T) {
	shortActionsTimeouts(t)
	h := newHarness(t)
	fs := newFakeServer(t)
	h.ci(fs, "pull_request", prPayload())
	wrapper := filepath.Join(t.TempDir(), "terraform")
	require.NoError(t, os.WriteFile(wrapper, []byte(stubbornPlan), 0o755)) //nolint:gosec
	t.Setenv("FAKE_TERRAFORM", fakeTFBin)
	t.Setenv(tf.EnvTerraformBin, wrapper)
	t.Setenv(tf.EnvTofuBin, wrapper)
	fs.delayNext("result", 5*time.Second)

	stderr, err := cancelOnceStarted(t, h, "plan", "--stack", "stacks/app", "--run-id", "run-1")
	require.ErrorIs(t, err, context.Canceled, stderr)
	assert.Contains(t, stderr, "::warning::stackorder plan of stacks/app was interrupted")
	require.Eventually(t, func() bool { return len(fs.postedResults()) > 0 }, 8*time.Second, 20*time.Millisecond, "the interrupted plan reported no result")
	posted := fs.lastResult()
	assert.Equal(t, "stacks/app", posted.Key)
	body, err := json.Marshal(posted.Result)
	require.NoError(t, err)
	assertInterruptedPlanResult(t, body, "plan interrupted")
}

func TestFinishedJobDoesNotWarnOfAnInterrupt(t *testing.T) {
	h := newHarness(t)
	fs := newFakeServer(t)
	h.ci(fs, "pull_request", prPayload())
	require.NoError(t, os.WriteFile(h.tfCfg, []byte(h.tf.shellEnv()), 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var stdout, stderr bytes.Buffer
	require.NoError(t, Run(ctx, []string{"plan", "--stack", "stacks/app", "--run-id", "run-1"}, &stdout, &stderr), stderr.String())
	cancel()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, v1.ResultSuccess, fs.lastResult().Result.Status)
	assert.NotContains(t, stderr.String(), "was interrupted")
}
