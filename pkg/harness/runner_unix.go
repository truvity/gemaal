//go:build unix

package harness

import (
	"os/exec"
	"syscall"
)

// setupCancel makes cancellation SIGTERM. With group set the command is
// its own process group leader and the signal goes to the whole group, so
// the children of helm and kubectl (credential plugins) stop too.
func setupCancel(cmd *exec.Cmd, group bool) {
	if group {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		}

		return
	}

	cmd.Cancel = func() error {
		return cmd.Process.Signal(syscall.SIGTERM)
	}
}
