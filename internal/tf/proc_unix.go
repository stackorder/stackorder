//go:build unix

package tf

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func configureInterrupt(cmd *exec.Cmd, timeout time.Duration) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = max(timeout, DefaultInterruptTimeout)
	cmd.Cancel = func() error {
		// os/exec starts the WaitDelay timer of a cancelled command only after Cancel returns.
		cmd.WaitDelay = timeout
		err := cmd.Process.Signal(os.Interrupt)
		if errors.Is(err, os.ErrProcessDone) {
			return err
		}
		if err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}

func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
