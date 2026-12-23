//go:build !windows

package tools

import (
	"os/exec"
	"syscall"
	"time"
)

func applySubprocessIsolation(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
	cmd.SysProcAttr.Setctty = false
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return terminateProcessTree(cmd.Process.Pid)
	}
	cmd.WaitDelay = 2 * time.Second
}
