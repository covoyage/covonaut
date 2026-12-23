//go:build windows

package tools

import (
	"os/exec"
	"time"
)

func applySubprocessIsolation(cmd *exec.Cmd) {
	// Windows: no terminal isolation needed (no /dev/tty concept).
	// Stdin is already set to nil. Use a process group so timeouts terminate child trees.
	configureProcessGroup(cmd)
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return terminateProcessTree(cmd.Process.Pid)
	}
	cmd.WaitDelay = 2 * time.Second
}
