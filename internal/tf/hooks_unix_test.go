//go:build unix

package tf

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeHook(t *testing.T, root, name, body string, mode os.FileMode) {
	t.Helper()
	p := HookPath(root, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(body), mode))
}

func TestRunHook(t *testing.T) {
	tests := []struct {
		name       string
		hook       string
		setup      func(t *testing.T, root string)
		env        map[string]string
		wantRan    bool
		wantErr    error
		wantExit   int
		wantStdout string
		wantStderr string
		wantOutput []string
	}{
		{
			name:  "missing hook",
			hook:  HookPrePlan,
			setup: func(*testing.T, string) {},
		},
		{
			name: "success with env and cwd",
			hook: HookPostPlan,
			setup: func(t *testing.T, root string) {
				writeHook(t, root, HookPostPlan, "set -eu\necho \"stack=$STACKORDER_STACK run=$STACKORDER_RUN_ID\"\n[ -f stackorder.yaml ] && echo in-root\necho warn >&2\n", 0o755)
				require.NoError(t, os.WriteFile(filepath.Join(root, "stackorder.yaml"), []byte("version: 1\n"), 0o600))
			},
			env:        map[string]string{HookEnvStack: "stacks/prod/vpc", HookEnvRunID: "run-1"},
			wantRan:    true,
			wantStdout: "stack=stacks/prod/vpc run=run-1\nin-root\n",
			wantStderr: "warn\n",
		},
		{
			name: "bash features without shebang",
			hook: HookPreApply,
			setup: func(t *testing.T, root string) {
				writeHook(t, root, HookPreApply, "arr=(a b c)\necho \"${#arr[@]}\"\n", 0o755)
			},
			wantRan:    true,
			wantStdout: "3\n",
		},
		{
			name: "failing hook",
			hook: HookPostApply,
			setup: func(t *testing.T, root string) {
				writeHook(t, root, HookPostApply, "echo checking endpoint\necho policy failed >&2\nexit 3\n", 0o755)
			},
			wantRan:    true,
			wantExit:   3,
			wantStdout: "checking endpoint\n",
			wantStderr: "policy failed\n",
			wantOutput: []string{"checking endpoint", "policy failed"},
		},
		{
			name: "not executable",
			hook: HookPrePlan,
			setup: func(t *testing.T, root string) {
				writeHook(t, root, HookPrePlan, "echo should not run\n", 0o644)
			},
			wantErr: ErrHookNotExecutable,
		},
		{
			name:    "invalid name",
			hook:    "../escape",
			setup:   func(*testing.T, string) {},
			wantErr: ErrInvalidHookName,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			tt.setup(t, root)
			var stdout, stderr bytes.Buffer
			ran, err := RunHook(execContext(t), root, tt.hook, tt.env, &stdout, &stderr, 0)
			assert.Equal(t, tt.wantRan, ran)
			switch {
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr)
			case tt.wantExit != 0:
				var exitErr *ExitError
				require.ErrorAs(t, err, &exitErr)
				assert.Equal(t, tt.wantExit, exitErr.ExitCode)
				assert.Equal(t, "hook "+tt.hook, exitErr.Command)
				assert.True(t, exitErr.Hook)
				for _, want := range tt.wantOutput {
					assert.Contains(t, exitErr.Output, want)
				}
			default:
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantStdout, stdout.String())
			assert.Equal(t, tt.wantStderr, stderr.String())
		})
	}
}

func TestRunHookLeavesOutTheFallbackCheckToken(t *testing.T) {
	t.Setenv(EnvGitHubToken, "ghs_actions")
	t.Setenv("GITHUB_TOKEN", "ghp_provider")
	root := t.TempDir()
	writeHook(t, root, HookPrePlan, "echo \"check=${STACKORDER_GITHUB_TOKEN-unset} provider=$GITHUB_TOKEN\"\n", 0o755)
	var stdout bytes.Buffer
	ran, err := RunHook(execContext(t), root, HookPrePlan, nil, &stdout, nil, 0)
	require.NoError(t, err)
	assert.True(t, ran)
	assert.Equal(t, "check=unset provider=ghp_provider\n", stdout.String())
}

func TestRunHookDirectory(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(HookPath(root, HookPrePlan), 0o755))
	ran, err := RunHook(execContext(t), root, HookPrePlan, nil, nil, nil, 0)
	assert.False(t, ran)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a regular file")
}

func TestRunHookNilWriters(t *testing.T) {
	root := t.TempDir()
	writeHook(t, root, HookPrePlan, "echo out\necho err >&2\n", 0o755)
	ran, err := RunHook(execContext(t), root, HookPrePlan, nil, nil, nil, 0)
	require.NoError(t, err)
	assert.True(t, ran)
}

func TestRunHookKillsAnInterruptedHookAfterTheInterruptTimeout(t *testing.T) {
	root := t.TempDir()
	started := filepath.Join(t.TempDir(), "started")
	writeHook(t, root, HookPrePlan, "trap '' INT\ntouch \"$HOOK_STARTED\"\nwhile :; do sleep 0.1; done\n", 0o755)
	ctx, cancel := context.WithCancel(execContext(t))
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(started); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	begin := time.Now()
	ran, err := RunHook(ctx, root, HookPrePlan, map[string]string{"HOOK_STARTED": started}, nil, nil, 200*time.Millisecond)
	assert.True(t, ran)
	require.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(begin), 10*time.Second, "the hook ignoring its interrupt is killed after the interrupt timeout, not DefaultInterruptTimeout")
}

func TestRunHookKillsTheChildOfAnInterruptedHook(t *testing.T) {
	root := t.TempDir()
	childPID := filepath.Join(t.TempDir(), "child.pid")
	writeHook(t, root, HookPrePlan, "sh -c 'echo $$ > \"$CHILD_PID.tmp\"; mv \"$CHILD_PID.tmp\" \"$CHILD_PID\"; exec sleep 30'\n", 0o755)
	ctx, cancel := context.WithCancel(execContext(t))
	defer cancel()
	pid := make(chan int, 1)
	go func() {
		for ctx.Err() == nil {
			if b, err := os.ReadFile(childPID); err == nil {
				n, err := strconv.Atoi(strings.TrimSpace(string(b)))
				if err == nil {
					pid <- n
				}
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	ran, err := RunHook(ctx, root, HookPrePlan, map[string]string{"CHILD_PID": childPID}, nil, nil, 200*time.Millisecond)
	assert.True(t, ran)
	require.ErrorIs(t, err, context.Canceled)
	child := <-pid
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	assert.Eventually(t, func() bool {
		return errors.Is(syscall.Kill(child, 0), syscall.ESRCH)
	}, 5*time.Second, 20*time.Millisecond, "the hook's sleep outlived the interrupted hook")
}

func TestRunHookWithTheDefaultTimeoutLeavesTheHelperOfAnInterruptedHookRunning(t *testing.T) {
	root := t.TempDir()
	helperPID := filepath.Join(t.TempDir(), "helper.pid")
	writeHook(t, root, HookPrePlan, "trap 'exit 0' INT\nsleep 30 >/dev/null 2>&1 &\necho $! > \"$HELPER_PID.tmp\"\nmv \"$HELPER_PID.tmp\" \"$HELPER_PID\"\nwhile :; do sleep 0.1; done\n", 0o755)
	ctx, cancel := context.WithCancel(execContext(t))
	defer cancel()
	pid := make(chan int, 1)
	go func() {
		for ctx.Err() == nil {
			if b, err := os.ReadFile(helperPID); err == nil {
				n, err := strconv.Atoi(strings.TrimSpace(string(b)))
				if err == nil {
					pid <- n
				}
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	ran, err := RunHook(ctx, root, HookPrePlan, map[string]string{"HELPER_PID": helperPID}, nil, nil, 0)
	assert.True(t, ran)
	require.ErrorIs(t, err, context.Canceled)
	helper := <-pid
	t.Cleanup(func() { _ = syscall.Kill(helper, syscall.SIGKILL) })
	time.Sleep(200 * time.Millisecond)
	assert.NoError(t, syscall.Kill(helper, 0), "the helper of a hook that exited on its interrupt was killed outside a bounded interrupt timeout")
}

func TestRunHookWaitsPastTheInterruptTimeoutForTheOutputOfAHookThatExited(t *testing.T) {
	root := t.TempDir()
	writeHook(t, root, HookPrePlan, "(sleep 0.5; echo late) &\necho early\n", 0o755)
	var stdout bytes.Buffer
	ran, err := RunHook(execContext(t), root, HookPrePlan, nil, &stdout, nil, 50*time.Millisecond)
	require.NoError(t, err, "the interrupt timeout applies only once the hook is interrupted")
	assert.True(t, ran)
	assert.Equal(t, "early\nlate\n", stdout.String())
}

func TestRunHookBoundsAnInterruptWhileDrainingTheOutputOfAHookThatExited(t *testing.T) {
	root := t.TempDir()
	hookPID := filepath.Join(t.TempDir(), "hook.pid")
	childPID := filepath.Join(t.TempDir(), "child.pid")
	writeHook(t, root, HookPrePlan, "sleep 30 &\necho $! > \"$CHILD_PID\"\necho $$ > \"$HOOK_PID.tmp\"\nmv \"$HOOK_PID.tmp\" \"$HOOK_PID\"\n", 0o755)
	ctx, cancel := context.WithCancel(execContext(t))
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if b, err := os.ReadFile(hookPID); err == nil {
				n, err := strconv.Atoi(strings.TrimSpace(string(b)))
				if err == nil && errors.Is(syscall.Kill(n, 0), syscall.ESRCH) {
					cancel()
					return
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	begin := time.Now()
	ran, err := RunHook(ctx, root, HookPrePlan, map[string]string{"HOOK_PID": hookPID, "CHILD_PID": childPID}, nil, nil, 100*time.Millisecond)
	assert.True(t, ran)
	require.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(begin), 10*time.Second, "an interrupt while draining the output of an exited hook waits only the interrupt timeout")
	b, readErr := os.ReadFile(childPID)
	require.NoError(t, readErr)
	child, convErr := strconv.Atoi(strings.TrimSpace(string(b)))
	require.NoError(t, convErr)
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	assert.Eventually(t, func() bool {
		return errors.Is(syscall.Kill(child, 0), syscall.ESRCH)
	}, 5*time.Second, 20*time.Millisecond, "the child holding the exited hook's output outlived the interrupt")
}

func TestRunHookBoundsAnInterruptWhileAProcessOutsideItsGroupHoldsTheOutputOfAHookThatExited(t *testing.T) {
	root := t.TempDir()
	hookPID := filepath.Join(t.TempDir(), "hook.pid")
	childPID := filepath.Join(t.TempDir(), "child.pid")
	childReady := filepath.Join(t.TempDir(), "child.ready")
	writeHook(t, root, HookPrePlan, "perl -MPOSIX -e 'POSIX::setsid() > 0 or die; open(my $f, \">\", $ENV{CHILD_READY}) or die; close($f); exec \"sleep\", \"30\"' &\necho $! > \"$CHILD_PID\"\nuntil [ -e \"$CHILD_READY\" ]; do sleep 0.01; done\necho $$ > \"$HOOK_PID.tmp\"\nmv \"$HOOK_PID.tmp\" \"$HOOK_PID\"\n", 0o755)
	t.Cleanup(func() {
		if b, err := os.ReadFile(childPID); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				_ = syscall.Kill(n, syscall.SIGKILL)
			}
		}
	})
	ctx, cancel := context.WithCancel(execContext(t))
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if b, err := os.ReadFile(hookPID); err == nil {
				n, err := strconv.Atoi(strings.TrimSpace(string(b)))
				if err == nil && errors.Is(syscall.Kill(n, 0), syscall.ESRCH) {
					cancel()
					return
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	begin := time.Now()
	ran, err := RunHook(ctx, root, HookPrePlan, map[string]string{"HOOK_PID": hookPID, "CHILD_PID": childPID, "CHILD_READY": childReady}, nil, nil, 100*time.Millisecond)
	assert.True(t, ran)
	require.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(begin), 10*time.Second, "an interrupt waits only the interrupt timeout for output held outside the hook's process group")
}

func TestHookPath(t *testing.T) {
	assert.Equal(t, filepath.Join("/repo", ".stackorder", "hooks", "pre-plan.sh"), HookPath("/repo", HookPrePlan))
}
