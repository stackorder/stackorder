//go:build !unix

package tf

import (
	"os/exec"
	"time"
)

func configureInterrupt(cmd *exec.Cmd, timeout time.Duration) {
	cmd.WaitDelay = max(timeout, DefaultInterruptTimeout)
	kill := cmd.Cancel
	cmd.Cancel = func() error {
		// os/exec starts the WaitDelay timer of a cancelled command only after Cancel returns.
		cmd.WaitDelay = timeout
		return kill()
	}
}

func killGroup(*exec.Cmd) {}
