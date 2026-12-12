// Package testguard keeps a unit-test suite away from the real aws and
// kubectl. A package's TestMain calls Run: it puts stub aws and kubectl
// binaries first on PATH, each of which says it was reached, records that in
// a marker file and exits non-zero. If anything was recorded, the suite
// fails after m.Run even when every test passed, so a test that swallows
// the error still fails.
package testguard

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// KindGate is the environment variable that points the opt-in integration
// tests at a real kind cluster. While it is set the suite is MEANT to run
// real kubectl and helm, so the guard stands down.
const KindGate = "GEMAAL_TEST_KIND_KUBECONFIG"

// guarded are the binaries a unit test must never reach. helm is not among
// them: unit tests drive it through a fake runner, and the kind tests need
// the real one.
var guarded = []string{"aws", "kubectl"}

// Run is the body of a TestMain: os.Exit(testguard.Run(m)).
func Run(m *testing.M) int {
	if os.Getenv(KindGate) != "" || runtime.GOOS == "windows" {
		return m.Run()
	}

	dir, err := os.MkdirTemp("", "gemaal-testguard-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, "testguard:", err)

		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()

	marker := filepath.Join(dir, "reached")

	for _, name := range guarded {
		script := fmt.Sprintf("#!/bin/sh\necho \"test reached real %[1]s: $*\" >&2\necho \"%[1]s $*\" >> '%[2]s'\nexit 97\n", name, marker)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil { //nolint:gosec // a stub must be executable
			fmt.Fprintln(os.Stderr, "testguard:", err)

			return 1
		}
	}

	oldPath := os.Getenv("PATH")

	if err := os.Setenv("PATH", dir+string(os.PathListSeparator)+oldPath); err != nil {
		fmt.Fprintln(os.Stderr, "testguard:", err)

		return 1
	}

	defer func() { _ = os.Setenv("PATH", oldPath) }()

	code := m.Run()

	if data, err := os.ReadFile(marker); err == nil && strings.TrimSpace(string(data)) != "" {
		fmt.Fprintf(os.Stderr, "\ntestguard: the unit suite reached a real aws or kubectl (stubbed; each call was refused):\n%s", data)

		return 1
	}

	return code
}
