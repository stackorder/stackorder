//go:build unix

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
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

const cooperativePlan = `#!/bin/sh
if [ "$1" = plan ]; then
  trap 'echo TERM >> "$SIGNALS"' TERM
  trap 'echo INT >> "$SIGNALS"; for _ in $(seq 1 100); do [ ! -e "$RELEASE" ] || break; sleep 0.05; done; rm -f "$LOCK"; exit 130' INT
  : > "$LOCK"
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
	fs.failWith("result", http.StatusServiceUnavailable, "unavailable")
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
	assert.Empty(t, fs.neutralChecks(), "an interrupted plan must not spend the runner's window on the fallback check")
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

func TestInterruptDuringTheResultPostKeepsTheResult(t *testing.T) {
	shortActionsTimeouts(t)
	h := newHarness(t)
	fs := newFakeServer(t)
	h.ci(fs, "pull_request", prPayload())
	require.NoError(t, os.WriteFile(h.tfCfg, []byte(h.tf.shellEnv()), 0o600))
	arrived := fs.arrivalOfNext("result")
	fs.delayNext("result", 200*time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		select {
		case <-arrived:
			cancel()
		case <-ctx.Done():
		}
	}()

	var stdout, stderr bytes.Buffer
	err := Run(ctx, []string{"plan", "--stack", "stacks/app", "--run-id", "run-1"}, &stdout, &stderr)
	require.Error(t, ctx.Err(), "the job was not cancelled while its result was being posted")
	require.NoError(t, err, stderr.String())
	assert.NotContains(t, stderr.String(), "reporting the plan result")
	assert.Equal(t, v1.ResultSuccess, fs.lastResult().Result.Status)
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

func TestResultRetryAfterAnInterruptInActionsSharesTheReportTimeout(t *testing.T) {
	report := actionsReportTimeout
	actionsReportTimeout = time.Second
	t.Cleanup(func() { actionsReportTimeout = report })
	h, fs := newApplyHarness(t)
	h.savedPlan(h.sha)
	h.tf.StateJSON = stateFixture(t)
	require.NoError(t, os.WriteFile(h.tfCfg, []byte(h.tf.shellEnv()), 0o600))
	arrived := fs.arrivalOfNext("result")
	fs.rejectNext("result", http.StatusRequestEntityTooLarge, v1.Error{Code: "invalid"})
	fs.delayNext("result", 800*time.Millisecond)
	fs.delayNext("result", 2*time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancelled := make(chan time.Time, 1)
	go func() {
		select {
		case <-arrived:
			cancelled <- time.Now()
			cancel()
		case <-ctx.Done():
		}
	}()

	var stdout, stderr bytes.Buffer
	err := Run(ctx, []string{"apply", "--stack", "stacks/app"}, &stdout, &stderr)
	returned := time.Now()
	require.Error(t, err, stderr.String())
	assert.Contains(t, stderr.String(), "reported again without the list")
	assert.Less(t, returned.Sub(<-cancelled), 1500*time.Millisecond, "the retry without the resource list got a report window of its own")
}

func TestInterruptDuringTheFallbackCheckStopsIt(t *testing.T) {
	h := newHarness(t)
	fs := newFakeServer(t)
	h.ci(fs, "pull_request", prPayload())
	t.Setenv(EnvServerURL, deadURL(t))
	require.NoError(t, os.WriteFile(h.tfCfg, []byte(h.tf.shellEnv()), 0o600))
	arrived := fs.arrivalOfNext("check-runs")
	fs.delayNext("check-runs", 3*time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancelled := make(chan time.Time, 1)
	go func() {
		select {
		case <-arrived:
			cancelled <- time.Now()
			cancel()
		case <-ctx.Done():
		}
	}()

	var stdout, stderr bytes.Buffer
	_ = Run(ctx, []string{"plan", "--stack", "stacks/app", "--run-id", "run-1"}, &stdout, &stderr)
	returned := time.Now()
	require.Len(t, cancelled, 1, "the plan created no fallback check: %s", stderr.String())
	assert.Less(t, returned.Sub(<-cancelled), time.Second, "the fallback check outlived the interrupt")
}

func TestInterruptDuringTheResultPostOutsideActionsStopsIt(t *testing.T) {
	h := newHarness(t)
	fs := newFakeServer(t)
	fs.runID = "run-local"
	sha := initGit(t, h.root)
	gitRun(t, h.root, "remote", "add", "origin", "git@github.com:acme/infra.git")
	t.Setenv(EnvServerURL, fs.url())
	t.Setenv(EnvAPIKey, "sk_live_key")
	h.savedPlan(sha)
	require.NoError(t, os.WriteFile(h.tfCfg, []byte(h.tf.shellEnv()), 0o600))
	arrived := fs.arrivalOfNext("result")
	fs.delayNext("result", 5*time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancelled := make(chan time.Time, 1)
	go func() {
		select {
		case <-arrived:
			cancelled <- time.Now()
			cancel()
		case <-ctx.Done():
		}
	}()

	var stdout, stderr bytes.Buffer
	err := Run(ctx, []string{"--repo-root", h.root, "apply", "--stack", "stacks/app", "--local"}, &stdout, &stderr)
	returned := time.Now()
	require.Len(t, cancelled, 1, "the apply posted no result: %s", stderr.String())
	require.Error(t, err)
	assert.Less(t, returned.Sub(<-cancelled), 2*time.Second, "a local interrupt did not stop the result post in flight")
}

func TestSignalInActionsInterruptsTerraformOnceAndReportsTheResult(t *testing.T) {
	h := newHarness(t)
	fs := newFakeServer(t)
	h.ci(fs, "pull_request", prPayload())
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "terraform")
	require.NoError(t, os.WriteFile(wrapper, []byte(cooperativePlan), 0o755)) //nolint:gosec
	t.Setenv("FAKE_TERRAFORM", fakeTFBin)
	t.Setenv(tf.EnvTerraformBin, wrapper)
	t.Setenv(tf.EnvTofuBin, wrapper)
	started, lock, signals, release := filepath.Join(dir, "started"), filepath.Join(dir, "lock"), filepath.Join(dir, "signals"), filepath.Join(dir, "release")
	t.Setenv("STARTED", started)
	t.Setenv("LOCK", lock)
	t.Setenv("SIGNALS", signals)
	t.Setenv("RELEASE", release)
	require.NoError(t, os.WriteFile(h.tfCfg, []byte(h.tf.shellEnv()), 0o600))
	stdout, err := os.Create(filepath.Join(dir, "stdout"))
	require.NoError(t, err)
	stderr, err := os.Create(filepath.Join(dir, "stderr"))
	require.NoError(t, err)
	args, out, errOut := os.Args, os.Stdout, os.Stderr
	t.Cleanup(func() {
		os.Args, os.Stdout, os.Stderr = args, out, errOut
		_ = stdout.Close()
		_ = stderr.Close()
	})
	os.Args, os.Stdout, os.Stderr = []string{"stackorder", "plan", "--stack", "stacks/app", "--run-id", "run-1"}, stdout, stderr
	done := make(chan error, 1)
	go func() { done <- Execute() }()
	logged := func() string {
		b, _ := os.ReadFile(signals)
		return string(b)
	}

	require.Eventually(t, func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, cliTimeout, 10*time.Millisecond)
	signalled := time.Now()
	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGINT))
	require.Eventually(t, func() bool { return logged() != "" }, 4*time.Second, 10*time.Millisecond, "terraform never received the interrupt")
	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
	time.Sleep(200 * time.Millisecond)
	require.NoError(t, os.WriteFile(release, nil, 0o600))
	select {
	case err = <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("stackorder was still running 4s after the interrupt; the runner kills a cancelled job after about 10s")
	}

	b, _ := os.ReadFile(stderr.Name())
	require.ErrorIs(t, err, context.Canceled, string(b))
	assert.Less(t, time.Since(signalled), 4*time.Second)
	assert.Equal(t, "INT\n", logged(), "terraform must receive the interrupt once and no later signal")
	assert.NoFileExists(t, lock, "terraform did not get to release the state lock")
	assert.Contains(t, string(b), "::warning::stackorder plan of stacks/app was interrupted")
	body, err := json.Marshal(fs.lastResult().Result)
	require.NoError(t, err)
	assertInterruptedPlanResult(t, body, "plan interrupted")
}
