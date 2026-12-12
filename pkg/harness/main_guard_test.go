package harness_test

import (
	"os"
	"testing"

	"github.com/truvity/gemaal/internal/testguard"
)

// TestMain (in the external test package: harness itself exports a TestMain
// type) keeps this package's tests off a real aws and kubectl: see
// internal/testguard.
func TestMain(m *testing.M) {
	os.Exit(testguard.Run(m))
}
