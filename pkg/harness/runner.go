package harness

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Runner executes external commands (helm, kubectl). The cluster helpers
// depend on this seam only; tests inject scripted stubs and assert argv.
type Runner interface {
	// Run executes the command, streaming its output through.
	Run(ctx context.Context, argv ...string) error

	// Output executes the command and captures its stdout (stderr still
	// streams through).
	Output(ctx context.Context, argv ...string) (string, error)
}

// ExecRunner is the real Runner: os/exec with stderr and stdin attached,
// so interactive credential flows and helm/kubectl progress reach the
// terminal.
type ExecRunner struct{}

// execWaitDelay is how long a cancelled command gets, after SIGTERM, to
// clean up (helm releasing its release lock) before it is killed.
const execWaitDelay = 30 * time.Second

func (ExecRunner) command(ctx context.Context, argv []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin

	// A cancelled command is asked to stop (SIGTERM), not killed: a
	// SIGKILLed `helm --wait` cannot release its lock and leaves the
	// release pending-install. Only after execWaitDelay does it die.
	cmd.WaitDelay = execWaitDelay
	setupCancel(cmd, !stdinIsTerminal())

	return cmd
}

// stdinIsTerminal reports whether stdin is a real terminal (a character
// device that is not /dev/null). A command that may read a terminal must
// stay in the shell's foreground process group; everything else (CI) is
// put in its own group so its children get the SIGTERM too.
func stdinIsTerminal() bool {
	fi, err := os.Stdin.Stat()
	if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return false
	}

	null, err := os.Stat(os.DevNull)

	return err != nil || !os.SameFile(fi, null)
}

// Run implements Runner.
func (r ExecRunner) Run(ctx context.Context, argv ...string) error {
	cmd := r.command(ctx, argv)
	cmd.Stdout = os.Stdout

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
	}

	return nil
}

// Output implements Runner. Stderr still streams through; its tail is
// also folded into the error, so a caller can tell "not found" from "not
// allowed" without parsing the terminal.
func (r ExecRunner) Output(ctx context.Context, argv ...string) (string, error) {
	var (
		stdout bytes.Buffer
		tail   tailBuffer
	)

	cmd := r.command(ctx, argv)
	cmd.Stdout = &stdout
	cmd.Stderr = io.MultiWriter(os.Stderr, &tail)

	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(tail.String()); msg != "" {
			return stdout.String(), fmt.Errorf("%s: %w: %s", strings.Join(argv, " "), err, msg)
		}

		return stdout.String(), fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
	}

	return stdout.String(), nil
}

// tailBuffer keeps the last tailMax bytes written to it.
type tailBuffer struct{ b []byte }

const tailMax = 2048

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > tailMax {
		t.b = t.b[len(t.b)-tailMax:]
	}

	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.b) }
