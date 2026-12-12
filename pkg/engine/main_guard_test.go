package engine_test

import (
	"os"
	"testing"

	"github.com/truvity/gemaal/internal/testguard"
)

// TestMain keeps this package's tests off a real aws and kubectl: see
// internal/testguard.
func TestMain(m *testing.M) {
	os.Exit(testguard.Run(m))
}
