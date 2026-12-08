package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/truvity/gemaal/pkg/config"
	"github.com/truvity/gemaal/pkg/engine"
	"github.com/truvity/gemaal/pkg/service"
)

func TestHelp(t *testing.T) {
	var out bytes.Buffer

	cmd := newCommand()
	cmd.Writer = &out

	require.NoError(t, cmd.Run(context.Background(), []string{"gemaalctl", "--help"}))
	assert.Contains(t, out.String(), "plan")
	assert.Contains(t, out.String(), "checkout")
	assert.Contains(t, out.String(), "extend")
}

func TestVersion(t *testing.T) {
	require.NoError(t, newCommand().Run(context.Background(), []string{"gemaalctl", "version"}))
}

func TestPipelineHelp(t *testing.T) {
	var out bytes.Buffer

	cmd := newCommand()
	cmd.Writer = &out

	require.NoError(t, cmd.Run(context.Background(), []string{"gemaalctl", "pipeline", "--help"}))
	assert.Contains(t, out.String(), "snapshot")
	assert.Contains(t, out.String(), "push-preview")
	assert.Contains(t, out.String(), "release-stable")
	assert.Contains(t, out.String(), "push-main")
}

// TestPushMainIsReachableTwoWays: `gemaalctl push-main` for a CI step and
// `gemaalctl pipeline push-main` beside its siblings, one definition, and
// neither starts from an unloadable configuration.
func TestPushMainIsReachableTwoWays(t *testing.T) {
	for _, path := range [][]string{{"push-main"}, {"pipeline", "push-main"}} {
		argv := append(append([]string{"gemaalctl"}, path...), "--config", "/nonexistent/pipeline.yaml", "--force-ref")

		err := newCommand().Run(context.Background(), argv)
		require.Error(t, err, path)
		assert.Contains(t, err.Error(), "read pipeline config", path)
	}

	var out bytes.Buffer

	cmd := newCommand()
	cmd.Writer = &out

	require.NoError(t, cmd.Run(context.Background(), []string{"gemaalctl", "push-main", "--help"}))
	assert.Contains(t, out.String(), "--force-ref")
}

// TestPipelineRefusesBadConfig proves a flow never starts from an
// unloadable per-project configuration.
func TestPipelineRefusesBadConfig(t *testing.T) {
	err := newCommand().Run(context.Background(), []string{
		"gemaalctl", "pipeline", "snapshot", "--config", "/nonexistent/pipeline.yaml",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read pipeline config")
}

// emptyKeeper is a Housekeeper over an empty cluster, for client smoke
// tests against a real server.
type emptyKeeper struct{}

func (emptyKeeper) View(context.Context) (*engine.View, error) { return &engine.View{}, nil }

func (emptyKeeper) Plan(context.Context, engine.Narrow) (*engine.Plan, error) {
	return &engine.Plan{}, nil
}

func (emptyKeeper) Apply(context.Context, *engine.Plan, bool, string) (*engine.SweepRecord, error) {
	return &engine.SweepRecord{}, nil
}

func (emptyKeeper) StampKeepUntil(context.Context, engine.Tenant, time.Time) error { return nil }

func (emptyKeeper) Decommission(context.Context, string, string, bool) (*engine.SweepRecord, error) {
	return &engine.SweepRecord{}, nil
}

// startStubServer serves the service over an empty cluster.
func startStubServer(t *testing.T) string {
	t.Helper()

	cfg, err := config.Parse([]byte("awsRegion: eu-example-1\ntierLabel: example.com/tier"))
	require.NoError(t, err)

	svc := service.New(service.Deps{
		Config: cfg,
		Logger: slog.New(slog.DiscardHandler),
		Keeper: emptyKeeper{},
	})

	mux := http.NewServeMux()
	path, handler := svc.Handler()
	mux.Handle(path, handler)

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	return server.URL
}

func TestPlanAgainstStubServer(t *testing.T) {
	url := startStubServer(t)

	err := newCommand().Run(context.Background(), []string{"gemaalctl", "plan", "--server", url})
	require.NoError(t, err)
}

func TestCheckoutWithoutCredentialsIsUnauthenticated(t *testing.T) {
	// gemaalctl sends no Authorization yet; the mutating RPC must refuse
	// rather than act for an anonymous caller.
	url := startStubServer(t)

	err := newCommand().Run(context.Background(), []string{
		"gemaalctl", "checkout", "--server", url, "--namespace", "emp-jdoe", "--release", "myapp",
	})
	require.Error(t, err)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}
