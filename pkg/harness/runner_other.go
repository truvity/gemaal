//go:build !unix

package harness

import "os/exec"

// setupCancel is a no-op where there are no process groups or SIGTERM:
// exec's default (kill) applies.
func setupCancel(*exec.Cmd, bool) {}
