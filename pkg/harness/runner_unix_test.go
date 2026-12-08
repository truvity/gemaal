//go:build unix

package harness

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A cancelled command is asked to stop with SIGTERM — so helm can
// release its lock — not killed. The fake binary only writes its marker
// from a TERM trap; SIGKILL would leave nothing.
func TestExecRunnerCancelSendsSIGTERM(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-helm.sh")
	up := filepath.Join(dir, "up")
	term := filepath.Join(dir, "term")

	require.NoError(t, os.WriteFile(script, []byte(`#!/bin/sh
trap 'echo got-term > "$2"; exit 0' TERM
echo up > "$1"
while :; do sleep 0.05; done
`), 0o700))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)

	go func() { done <- ExecRunner{}.Run(ctx, script, up, term) }()

	require.Eventually(t, func() bool { _, err := os.Stat(up); return err == nil }, 5*time.Second, 10*time.Millisecond)

	cancel()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled command never stopped")
	}

	got, err := os.ReadFile(term)
	require.NoError(t, err, "the TERM trap did not run: the command was killed, not asked to stop")
	assert.Equal(t, "got-term\n", string(got))
}
