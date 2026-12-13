//go:build unix

package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
)

const stubbornHook = `#!/usr/bin/env bash
trap '' INT
touch "$HOOK_STARTED"
while :; do sleep 0.1; done
`

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func shortActionsTimeouts(t *testing.T) {
	t.Helper()
	interrupt, report := actionsInterruptTimeout, actionsReportTimeout
	actionsInterruptTimeout, actionsReportTimeout = 200*time.Millisecond, 500*time.Millisecond
	t.Cleanup(func() { actionsInterruptTimeout, actionsReportTimeout = interrupt, report })
}

func startCLI(t *testing.T, h *harness, ctx context.Context, args ...string) (<-chan error, *lockedBuffer) {
	t.Helper()
	require.NoError(t, os.WriteFile(h.tfCfg, []byte(h.tf.shellEnv()), 0o600))
	var stdout, stderr lockedBuffer
	done := make(chan error, 1)
	go func() { done <- Run(ctx, args, &stdout, &stderr) }()
	return done, &stderr
}

func TestCancelledJobInActionsStopsAndReportsWithinTheRunnerWindow(t *testing.T) {
	shortActionsTimeouts(t)
	h := newHarness(t)
	fs := newFakeServer(t)
	h.ci(fs, "pull_request", prPayload())
	started := filepath.Join(t.TempDir(), "started")
	t.Setenv("HOOK_STARTED", started)
	hook := filepath.Join(h.root, ".stackorder", "hooks", "pre-plan.sh")
	require.NoError(t, os.MkdirAll(filepath.Dir(hook), 0o750))
	require.NoError(t, os.WriteFile(hook, []byte(stubbornHook), 0o755)) //nolint:gosec
	fs.delayNext("result", 5*time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done, stderr := startCLI(t, h, ctx, "plan", "--stack", "stacks/app", "--run-id", "run-1")
	require.Eventually(t, func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, cliTimeout, 10*time.Millisecond)
	cancel()
	begin := time.Now()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled, stderr.String())
	case <-time.After(4 * time.Second):
		t.Fatalf("stackorder plan was still running 4s after its context was cancelled; the runner kills a cancelled job after about 10s\nstderr:\n%s", stderr.String())
	}
	assert.Less(t, time.Since(begin), 4*time.Second)
	assert.Contains(t, stderr.String(), "::warning::stackorder plan of stacks/app was interrupted")
	assert.Contains(t, stderr.String(), "the state lock of stacks/app may still be held")
}

func TestFinishedJobDoesNotWarnOfAnInterrupt(t *testing.T) {
	h := newHarness(t)
	fs := newFakeServer(t)
	h.ci(fs, "pull_request", prPayload())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done, stderr := startCLI(t, h, ctx, "plan", "--stack", "stacks/app", "--run-id", "run-1")
	require.NoError(t, <-done, stderr.String())
	cancel()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, v1.ResultSuccess, fs.lastResult().Result.Status)
	assert.NotContains(t, stderr.String(), "was interrupted")
}
