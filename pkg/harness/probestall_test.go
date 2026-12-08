package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const stallPhase = "Instance Status Extraction Error: HTTP communication issue"

// stallRunner is a goroutine-safe Runner for the watcher, which polls
// concurrently with the helm install it guards. Clusters answers
// `get clusters.postgresql.cnpg.io`; helm blocks until its context ends,
// like a `helm --wait` that never converges.
type stallRunner struct {
	mu       sync.Mutex
	phase    func() string
	podLabel string
	deleted  []string
	calls    []string
	helmDone chan struct{}
}

func newStallRunner(phase func() string) *stallRunner {
	return &stallRunner{phase: phase, podLabel: "pg", helmDone: make(chan struct{})}
}

func (r *stallRunner) record(argv []string) string {
	r.mu.Lock()
	defer r.mu.Unlock()

	joined := strings.Join(argv, " ")
	r.calls = append(r.calls, joined)

	return joined
}

func (r *stallRunner) Run(ctx context.Context, argv ...string) error {
	joined := r.record(argv)

	switch {
	case strings.HasPrefix(joined, "helm "):
		<-ctx.Done()
		close(r.helmDone)

		return ctx.Err()
	case strings.Contains(joined, " delete pod "):
		i := indexOf(argv, "pod")
		r.mu.Lock()
		r.deleted = append(r.deleted, argv[i+1]+" "+argv[i+3])
		r.mu.Unlock()
	}

	return nil
}

func (r *stallRunner) Output(_ context.Context, argv ...string) (string, error) {
	joined := r.record(argv)

	switch {
	case strings.Contains(joined, " get clusters.postgresql.cnpg.io "):
		return fmt.Sprintf(`{"items":[{"metadata":{"name":"pg"},"status":{"phase":%q,"currentPrimary":"pg-1"}}]}`, r.phase()), nil
	case strings.Contains(joined, " get pod pg-1 ") && strings.HasSuffix(joined, "-o json"):
		return fmt.Sprintf(`{"metadata":{"labels":{"cnpg.io/cluster":%q}},"spec":{"nodeName":"i-0abc"}}`, r.podLabel), nil
	case strings.Contains(joined, " get pod pg-1 "):
		return "i-0abc", nil
	}

	return "", nil
}

func indexOf(argv []string, want string) int {
	for i, a := range argv {
		if a == want {
			return i
		}
	}

	return -1
}

func (r *stallRunner) deletions() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]string(nil), r.deleted...)
}

func (r *stallRunner) sawPrefix(prefix string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, c := range r.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}

	return false
}

func jsonLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func logEvents(t *testing.T, buf *bytes.Buffer, event string) []map[string]any {
	t.Helper()

	var out []map[string]any

	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}

		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec))

		if rec["event"] == event {
			out = append(out, rec)
		}
	}

	return out
}

func stalledState() cnpgClusterState {
	return cnpgClusterState{Name: "pg", Phase: stallPhase, CurrentPrimary: "pg-1"}
}

func healthyState() cnpgClusterState {
	return cnpgClusterState{Name: "pg", Phase: "Cluster in healthy state", CurrentPrimary: "pg-1"}
}

func TestStallDetectorContinuousThreeMinutesActs(t *testing.T) {
	d := newStallDetector(3 * time.Minute)
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	for _, off := range []time.Duration{0, time.Minute, 2 * time.Minute, 2*time.Minute + 59*time.Second} {
		v, _ := d.observe(t0.Add(off), "ci-org-app", stalledState())
		assert.Equal(t, stallNone, v, "at +%s", off)
	}

	v, held := d.observe(t0.Add(3*time.Minute), "ci-org-app", stalledState())
	assert.Equal(t, stallRecreate, v)
	assert.Equal(t, 3*time.Minute, held)
}

func TestStallDetectorIntermittentNeverActs(t *testing.T) {
	d := newStallDetector(3 * time.Minute)
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	steps := []struct {
		off   time.Duration
		state cnpgClusterState
	}{
		{0, stalledState()},
		{2 * time.Minute, stalledState()},
		{2*time.Minute + 30*time.Second, healthyState()}, // one healthy poll restarts the clock
		{3 * time.Minute, stalledState()},
		{5 * time.Minute, stalledState()},
		{5*time.Minute + 59*time.Second, stalledState()},
	}

	for _, s := range steps {
		v, _ := d.observe(t0.Add(s.off), "ci-org-app", s.state)
		assert.Equal(t, stallNone, v, "at +%s", s.off)
	}

	// Three continuous minutes after the restart do act.
	v, _ := d.observe(t0.Add(6*time.Minute), "ci-org-app", stalledState())
	assert.Equal(t, stallRecreate, v)
}

func TestStallDetectorSecondStallFails(t *testing.T) {
	d := newStallDetector(3 * time.Minute)
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	d.observe(t0, "ci-org-app", stalledState())
	v, _ := d.observe(t0.Add(3*time.Minute), "ci-org-app", stalledState())
	require.Equal(t, stallRecreate, v)

	d.recreated("ci-org-app", "pg", stallRecord{Pod: "pg-1", Node: "i-0abc"})

	// The clock restarts at the deletion: a lingering status is not yet a recurrence.
	v, _ = d.observe(t0.Add(3*time.Minute+time.Second), "ci-org-app", stalledState())
	assert.Equal(t, stallNone, v)

	v, _ = d.observe(t0.Add(6*time.Minute), "ci-org-app", stalledState())
	assert.Equal(t, stallNone, v)

	v, _ = d.observe(t0.Add(6*time.Minute+time.Second), "ci-org-app", stalledState())
	assert.Equal(t, stallFail, v, "second stall fails, never recreates")
}

func TestStallSignalIsThePhasePrefix(t *testing.T) {
	assert.True(t, cnpgClusterState{Phase: stallPhase}.stalled())
	assert.True(t, cnpgClusterState{Phase: "Instance Status Extraction Error: reworded"}.stalled())
	assert.False(t, cnpgClusterState{Phase: "Cluster in healthy state"}.stalled())
	assert.False(t, cnpgClusterState{Phase: "Waiting for the instances to become active"}.stalled())
	assert.False(t, cnpgClusterState{}.stalled())
}

func TestStallAllowedNamespaceIsCIAndEmployeeOnly(t *testing.T) {
	for ns, want := range map[string]bool{
		"ci-myorg-myapp": true,
		"emp-jdoe":       true,
		"wallet-primary": false,
		"wallet-alpha":   false, // a preview lane
		"kube-system":    false,
		"cnpg-system":    false,
		"employee-jdoe":  false,
		"":               false,
	} {
		assert.Equal(t, want, stallAllowedNamespace(ns), ns)
	}
}

// actCluster drives actOnStall poll by poll under a fake clock.
func actCluster(r Runner, buf *bytes.Buffer, now *time.Time) (*Cluster, CNPGProbeStall) {
	cfg := CNPGProbeStall{Recreate: true, After: 3 * time.Minute, Logger: jsonLogger(buf)}
	c := &Cluster{Kubecontext: "devel@oidc", Runner: r, CNPGProbeStall: cfg, stallClock: func() time.Time { return *now }}

	return c, cfg
}

func TestActOnStallDeletesTheNamedPodOnceAndLogsIt(t *testing.T) {
	r := newStallRunner(func() string { return stallPhase })
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	var buf bytes.Buffer

	c, cfg := actCluster(r, &buf, &now)
	det := c.stallDetectorFor(cfg.After)
	problem := func(msg string, _ ...any) { t.Fatalf("unexpected problem: %s", msg) }

	for off := time.Duration(0); off <= 3*time.Minute; off += 15 * time.Second {
		now = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).Add(off)
		require.NoError(t, c.actOnStall(context.Background(), cfg, det, "ci-org-app", stalledState(), problem))
	}

	assert.Equal(t, []string{"pg-1 ci-org-app"}, r.deletions())

	deleteArgv := ""

	for _, c := range r.calls {
		if strings.Contains(c, " delete pod ") {
			deleteArgv = c
		}
	}

	assert.Equal(t, "kubectl --context devel@oidc delete pod pg-1 -n ci-org-app --wait=false", deleteArgv)

	events := logEvents(t, &buf, EventCNPGProbeStallPodRecreated)
	require.Len(t, events, 1)
	assert.Equal(t, "ci-org-app", events[0]["namespace"])
	assert.Equal(t, "pg-1", events[0]["pod"])
	assert.Equal(t, "i-0abc", events[0]["node"])
	assert.Equal(t, "pg", events[0]["cluster"])
	assert.Equal(t, "3m0s", events[0]["elapsed"])
}

func TestActOnStallUnderThreeMinutesDeletesNothing(t *testing.T) {
	r := newStallRunner(func() string { return stallPhase })
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	var buf bytes.Buffer

	c, cfg := actCluster(r, &buf, &now)
	det := c.stallDetectorFor(cfg.After)
	problem := func(msg string, _ ...any) { t.Fatalf("unexpected problem: %s", msg) }

	for off := time.Duration(0); off < 3*time.Minute; off += 15 * time.Second {
		now = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).Add(off)
		require.NoError(t, c.actOnStall(context.Background(), cfg, det, "ci-org-app", stalledState(), problem))
	}

	assert.Empty(t, r.deletions())
}

func TestActOnStallNeverActsOutsideCIAndEmployeeTiers(t *testing.T) {
	for _, ns := range []string{"wallet-primary", "wallet-alpha", "kube-system", "default"} {
		t.Run(ns, func(t *testing.T) {
			r := newStallRunner(func() string { return stallPhase })
			now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

			var buf bytes.Buffer

			c, cfg := actCluster(r, &buf, &now)
			det := c.stallDetectorFor(cfg.After)

			for off := time.Duration(0); off <= 10*time.Minute; off += 15 * time.Second {
				now = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).Add(off)
				require.NoError(t, c.actOnStall(context.Background(), cfg, det, ns, stalledState(), func(string, ...any) {}))
			}

			assert.Empty(t, r.deletions())
			assert.False(t, r.sawPrefix("kubectl --context devel@oidc delete"))
		})
	}
}

func TestActOnStallRefusesAPodOfAnotherCluster(t *testing.T) {
	r := newStallRunner(func() string { return stallPhase })
	r.podLabel = "someone-elses"
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	var buf bytes.Buffer

	c, cfg := actCluster(r, &buf, &now)
	det := c.stallDetectorFor(cfg.After)

	var problems []string

	for off := time.Duration(0); off <= 4*time.Minute; off += 15 * time.Second {
		now = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).Add(off)
		require.NoError(t, c.actOnStall(context.Background(), cfg, det, "ci-org-app", stalledState(),
			func(msg string, _ ...any) { problems = append(problems, msg) }))
	}

	assert.Empty(t, r.deletions())
	require.NotEmpty(t, problems)
	assert.Contains(t, problems[0], "cnpg.io/cluster")
}

// installWith runs Install against stallRunner with the watcher on a
// real, fast clock.
func installWith(t *testing.T, namespace string, cfg CNPGProbeStall, r *stallRunner) error {
	t.Helper()

	c := &Cluster{Runner: r, CNPGProbeStall: cfg}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	return c.Install(ctx, namespace, Install{Release: "app-ci-1-db", Chart: "chart"})
}

func TestInstallRecreatesOnceThenFailsTheWaitOnSecondStall(t *testing.T) {
	r := newStallRunner(func() string { return stallPhase }) // never recovers

	var buf bytes.Buffer

	err := installWith(t, "ci-org-app", CNPGProbeStall{
		Recreate: true, After: 60 * time.Millisecond, PollInterval: 5 * time.Millisecond, Logger: jsonLogger(&buf),
	}, r)

	var stallErr *CNPGProbeStallError

	require.ErrorAs(t, err, &stallErr)
	assert.Equal(t, "ci-org-app", stallErr.Namespace)
	assert.Equal(t, "pg", stallErr.Cluster)
	assert.Equal(t, "i-0abc", stallErr.Node)
	assert.Contains(t, err.Error(), "probe stall")
	assert.Contains(t, err.Error(), "i-0abc")
	assert.Contains(t, err.Error(), "not deleting a second time")

	assert.Equal(t, []string{"pg-1 ci-org-app"}, r.deletions(), "exactly one deletion, none for the second stall")
	assert.Len(t, logEvents(t, &buf, EventCNPGProbeStallPodRecreated), 1)
	assert.Len(t, logEvents(t, &buf, EventCNPGProbeStallFailed), 1)
}

func TestInstallRecoveryAfterTheDeletionLeavesTheWaitAlone(t *testing.T) {
	var (
		mu      sync.Mutex
		healthy bool
	)

	r := newStallRunner(func() string {
		mu.Lock()
		defer mu.Unlock()

		if healthy {
			return "Cluster in healthy state"
		}

		return stallPhase
	})

	// Helm "converges" once the pod has been deleted: the stub's helm
	// blocks on ctx, so flip health on the deletion and stop it by timeout.
	var buf bytes.Buffer

	c := &Cluster{Runner: r, CNPGProbeStall: CNPGProbeStall{
		Recreate: true, After: 50 * time.Millisecond, PollInterval: 5 * time.Millisecond, Logger: jsonLogger(&buf),
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	go func() {
		for len(r.deletions()) == 0 {
			time.Sleep(time.Millisecond)
		}

		mu.Lock()
		healthy = true
		mu.Unlock()
	}()

	err := c.Install(ctx, "emp-jdoe", Install{Release: "app-emp-abcde-db", Chart: "chart"})

	var stallErr *CNPGProbeStallError

	assert.False(t, errors.As(err, &stallErr), "a recovered cluster never fails the wait: %v", err)
	assert.Len(t, r.deletions(), 1)
}

func TestInstallOutsideCIAndEmployeeTiersNeverWatchesOrDeletes(t *testing.T) {
	for _, ns := range []string{"wallet-primary", "wallet-alpha", "kube-system"} {
		t.Run(ns, func(t *testing.T) {
			r := newStallRunner(func() string { return stallPhase })

			var buf bytes.Buffer

			c := &Cluster{Runner: r, CNPGProbeStall: CNPGProbeStall{
				Recreate: true, After: 10 * time.Millisecond, PollInterval: time.Millisecond, Logger: jsonLogger(&buf),
			}}

			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()

			err := c.Install(ctx, ns, Install{Release: "app", Chart: "chart"})
			require.ErrorIs(t, err, context.DeadlineExceeded)

			assert.False(t, r.sawPrefix("kubectl"), "no kubectl at all: the watch never starts")
			assert.Empty(t, r.deletions())
			assert.Len(t, logEvents(t, &buf, EventCNPGProbeStallRefused), 1)
		})
	}
}

func TestInstallWithTheMitigationOffTouchesNothing(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(EnvCNPGProbeStallRecreate, "")

	s := &stubRunner{}
	c := &Cluster{Runner: s}

	require.NoError(t, c.Install(context.Background(), "ci-org-app", Install{Release: "app", Chart: "chart"}))
	require.Len(t, s.calls, 1, "only helm: no status polling, no clusters read")
	assert.Equal(t, "helm", s.calls[0][0])
}

func TestProbeStallConfigFromEnvironment(t *testing.T) {
	t.Setenv(EnvCNPGProbeStallRecreate, "true")
	t.Setenv(EnvCNPGProbeStallAfter, "90s")

	got, err := CNPGProbeStall{}.resolved()
	require.NoError(t, err)
	assert.True(t, got.Recreate)
	assert.Equal(t, 90*time.Second, got.After)
	assert.Equal(t, DefaultCNPGProbeStallPoll, got.PollInterval)

	// Defaults: off, 3m.
	t.Setenv(EnvCNPGProbeStallRecreate, "")
	t.Setenv(EnvCNPGProbeStallAfter, "")

	got, err = CNPGProbeStall{}.resolved()
	require.NoError(t, err)
	assert.False(t, got.Recreate)
	assert.Equal(t, DefaultCNPGProbeStallAfter, got.After)

	// A typo is an error, not a silent "off".
	t.Setenv(EnvCNPGProbeStallRecreate, "yes please")

	_, err = CNPGProbeStall{}.resolved()
	require.Error(t, err)

	t.Setenv(EnvCNPGProbeStallRecreate, "true")
	t.Setenv(EnvCNPGProbeStallAfter, "soon")

	_, err = CNPGProbeStall{}.resolved()
	require.Error(t, err)
}
