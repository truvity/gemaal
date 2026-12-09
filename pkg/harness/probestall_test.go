package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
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
	mu           sync.Mutex
	phase        func() string
	podLabel     string
	release      string // helm release of the install's own Cluster "pg"
	noAnnotation bool   // the Cluster carries only the app.kubernetes.io/instance label
	labels       string // extra labels JSON members of the own Cluster, e.g. `"gemaal.io/execution-id":"ci-123"`
	other        bool   // a stalled Cluster "other-pg" of ANOTHER release, same namespace
	podUID       string // the uid `get pod` reports
	currentUID   string // the uid the API server holds at delete time; podUID when empty
	deleteErr    error  // returned AFTER the delete was accepted, like a lost response
	podDelay     time.Duration
	listHook     func(n int) error // called with the 1-based list call number
	listCalls    int
	deleted      []string
	calls        []string
	helmDone     chan struct{}
}

func newStallRunner(phase func() string) *stallRunner {
	return &stallRunner{phase: phase, podLabel: "pg", release: "app-ci-1-db", podUID: "uid-1", helmDone: make(chan struct{})}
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

	if strings.HasPrefix(joined, "helm ") {
		<-ctx.Done()
		close(r.helmDone)

		return ctx.Err()
	}

	return nil
}

func (r *stallRunner) Output(_ context.Context, argv ...string) (string, error) {
	joined := r.record(argv)

	switch {
	case strings.Contains(joined, " get clusters.postgresql.cnpg.io "):
		r.mu.Lock()
		r.listCalls++
		n := r.listCalls
		hook := r.listHook
		r.mu.Unlock()

		if hook != nil {
			if err := hook(n); err != nil {
				return "", err
			}
		}

		ann := fmt.Sprintf(`"annotations":{"meta.helm.sh/release-name":%q}`, r.release)
		labels := r.labels

		if r.noAnnotation {
			ann = `"annotations":{}`
			labels = fmt.Sprintf(`"app.kubernetes.io/instance":%q`, r.release)
		}

		items := fmt.Sprintf(`{"metadata":{"name":"pg",%s,"labels":{%s}},`+
			`"status":{"phase":%q,"currentPrimary":"pg-1"}}`, ann, labels, r.phase())
		if r.other {
			items += fmt.Sprintf(`,{"metadata":{"name":"other-pg","annotations":{"meta.helm.sh/release-name":"other-emp-abcde-db"}},`+
				`"status":{"phase":%q,"currentPrimary":"other-1"}}`, stallPhase)
		}

		return `{"items":[` + items + `]}`, nil
	case strings.Contains(joined, " get pod ") && strings.Contains(joined, "jsonpath") && strings.HasSuffix(joined, " -- pg-1"):
		return "i-0abc", nil
	case strings.Contains(joined, " get pod ") && strings.HasSuffix(joined, " -o json -- other-1"):
		return `{"metadata":{"uid":"uid-other","labels":{"cnpg.io/cluster":"other-pg"}},"spec":{"nodeName":"i-0other"}}`, nil
	case strings.Contains(joined, " get pod ") && strings.HasSuffix(joined, " -o json -- pg-1"):
		if r.podDelay > 0 {
			time.Sleep(r.podDelay)
		}

		return fmt.Sprintf(`{"metadata":{"uid":%q,"labels":{"cnpg.io/cluster":%q}},"spec":{"nodeName":"i-0abc"}}`,
			r.podUID, r.podLabel), nil
	case strings.Contains(joined, " delete --raw "):
		return r.rawDelete(argv)
	}

	return "", nil
}

// rawDelete plays the API server for `kubectl delete --raw <uri> -f <body>`:
// the uid precondition in the DeleteOptions must match the pod's current
// uid, else 409.
func (r *stallRunner) rawDelete(argv []string) (string, error) {
	uri := argv[indexOf(argv, "--raw")+1]
	body, err := os.ReadFile(argv[indexOf(argv, "-f")+1])

	if err != nil {
		return "", err
	}

	var opts struct {
		Kind          string `json:"kind"`
		Preconditions struct {
			UID string `json:"uid"`
		} `json:"preconditions"`
	}

	if err := json.Unmarshal(body, &opts); err != nil {
		return "", err
	}

	if opts.Kind != "DeleteOptions" {
		return "", fmt.Errorf("not a DeleteOptions body: %s", body)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	cur := r.currentUID
	if cur == "" {
		cur = r.podUID
	}

	if opts.Preconditions.UID != cur {
		return "", fmt.Errorf("Operation cannot be fulfilled: Precondition failed: UID in precondition: %s, UID in object meta: %s", opts.Preconditions.UID, cur)
	}

	// /api/v1/namespaces/<ns>/pods/<pod>
	parts := strings.Split(uri, "/")
	r.deleted = append(r.deleted, parts[len(parts)-1]+" "+parts[len(parts)-3])

	return "", r.deleteErr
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

func (r *stallRunner) saw(substr string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, c := range r.calls {
		if strings.Contains(c, substr) {
			return true
		}
	}

	return false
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
	return cnpgClusterState{Name: "pg", Release: "app-ci-1-db", Phase: stallPhase, CurrentPrimary: "pg-1"}
}

func healthyState() cnpgClusterState {
	return cnpgClusterState{Name: "pg", Release: "app-ci-1-db", Phase: "Cluster in healthy state", CurrentPrimary: "pg-1"}
}

func TestStallDetectorContinuousThreeMinutesActs(t *testing.T) {
	d := newStallDetector(3*time.Minute, 5*time.Minute)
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
	d := newStallDetector(3*time.Minute, 5*time.Minute)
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
	d := newStallDetector(3*time.Minute, 5*time.Minute)
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	d.observe(t0, "ci-org-app", stalledState())
	v, _ := d.observe(t0.Add(3*time.Minute), "ci-org-app", stalledState())
	require.Equal(t, stallRecreate, v)

	require.True(t, d.claim("ci-org-app", "pg", stallRecord{Pod: "pg-1", Node: "i-0abc"}))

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

func TestStallScopeTierGuard(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		release   string
		want      string
	}{
		{"ci prefix", "ci-myorg-myapp", "app-ci-1-db", TierCI},
		{"emp prefix", "emp-jdoe", "app-emp-abcde", TierEmployee},
		{"ci prefix, any release", "ci-myorg-myapp", "app", TierCI},
		{"-test ci lane", "wallet-pr-app-test", "app-ci-12", TierCI},
		{"-test ci lane, infra companion", "wallet-pr-app-test", "app-ci-12-infra", TierCI},
		{"-test ci lane, db companion", "wallet-pr-app-test", "app-ci-12-db", TierCI},
		{"-test emp lane", "wallet-jdoe-app-test", "app-emp-abcde-db", TierEmployee},
		{"-test emp lane, longest slug", "wallet-jdoe-app-test", "app-emp-abcdefghijkl", TierEmployee},
		{"-test emp lane with a hyphenated slug is outside the grammar", "wallet-jdoe-app-test", "app-emp-ab-cd", ""},
		{"-test emp slug over 12 characters", "wallet-jdoe-app-test", "app-emp-abcdefghijklm", ""},
		{"-test emp slug starting with a digit", "wallet-jdoe-app-test", "app-emp-1abc", ""},
		{"-test emp slug of one character", "wallet-jdoe-app-test", "app-emp-a", ""},
		{"-test ci run id of 12 digits", "wallet-pr-app-test", "app-ci-123456789012", TierCI},
		{"-test ci run id of 13 digits", "wallet-pr-app-test", "app-ci-1234567890123", ""},
		{"-test ci lane with an attempt suffix is outside the grammar", "wallet-pr-app-test", "app-ci-12-a1", ""},
		{"-test, non-lane release", "wallet-pr-app-test", "wallet-primary", ""},
		{"-test, preview release", "wallet-pr-app-test", "wallet-alpha-db", ""},
		{"-test, lane in the middle only", "wallet-pr-app-test", "app-ci-12-extra", ""},
		{"-test, ci lane without digits", "wallet-pr-app-test", "app-ci-x", ""},
		{"lane release, non-test namespace", "wallet-primary", "app-ci-12", ""},
		{"primary lane", "wallet-primary", "wallet-primary", ""},
		{"preview lane", "wallet-alpha", "wallet-alpha", ""},
		{"kube-system", "kube-system", "app-ci-12", ""},
		{"cnpg-system", "cnpg-system", "app-ci-12", ""},
		{"retired prefix", "employee-jdoe", "app-emp-abcde", ""},
		{"empty", "", "", ""},
		{"-test alone is not a suffix of a name", "test", "app-ci-12", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := stallScope{Namespace: tt.namespace, Release: tt.release}
			assert.Equal(t, tt.want, sc.tier())
			assert.Equal(t, tt.want != "", sc.allowed())
		})
	}
}

func TestStallScopeOwnsOnlyTheInstallsOwnFamily(t *testing.T) {
	sc := stallScope{Namespace: "wallet-pr-app-test", Release: "app-ci-12-db"}

	for release, want := range map[string]bool{
		"app-ci-12":          true,
		"app-ci-12-infra":    true,
		"app-ci-12-db":       true,
		"app-ci-13-db":       false, // another CI lane of the same component
		"app-emp-abcde-db":   false, // somebody's emp lane
		"other-ci-12-db":     false,
		"app-ci-1":           false, // prefix of ours, not ours
		"app-ci-12-db-extra": false,
		"":                   false, // no release stamp: never ours
	} {
		assert.Equal(t, want, sc.owns(cnpgClusterState{Name: "pg", Release: release}), release)
	}
}

func TestStallScopeOwnsByLaneClusterName(t *testing.T) {
	sc := stallScope{Namespace: "wallet-pr-app-test", Release: "app-emp-abcde-db"}

	tests := []struct {
		name string
		st   cnpgClusterState
		want bool
	}{
		{"the lane's own <lane>-pg, release stamped", cnpgClusterState{Name: "emp-abcde-pg", Release: "app-emp-abcde-db"}, true},
		{"the lane's own <lane>-pg, no release stamp", cnpgClusterState{Name: "emp-abcde-pg"}, true},
		{"the lane's own <lane>-pg, label of this lane", cnpgClusterState{Name: "emp-abcde-pg", ExecutionID: "emp-abcde"}, true},
		{"the lane's own <lane>-pg, label of another lane", cnpgClusterState{Name: "emp-abcde-pg", ExecutionID: "emp-other"}, false},
		{"another lane's <lane>-pg", cnpgClusterState{Name: "emp-other-pg"}, false},
		{"another lane's <lane>-pg, release stamped of that lane", cnpgClusterState{Name: "emp-other-pg", Release: "app-emp-other-db"}, false},
		{"<lane>-pg rendered by a release of another family", cnpgClusterState{Name: "emp-abcde-pg", Release: "other-emp-abcde-db"}, false},
		{"<release>-infra-pg, no release stamp", cnpgClusterState{Name: "app-emp-abcde-infra-pg"}, true},
		{"<release>-pg of another lane, no release stamp", cnpgClusterState{Name: "app-emp-other-pg"}, false},
		{"lane prefix of ours, not ours", cnpgClusterState{Name: "emp-abcdef-pg"}, false},
		{"no stamp, no pg suffix", cnpgClusterState{Name: "emp-abcde"}, false},
		{"no stamp, unrelated name", cnpgClusterState{Name: "pg"}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, sc.owns(tt.st))
		})
	}
}

// actCluster drives actOnStall poll by poll under a fake clock.
func actCluster(r Runner, buf *bytes.Buffer, now *time.Time) (*Cluster, CNPGProbeStall) {
	cfg := CNPGProbeStall{Recreate: true, After: 3 * time.Minute, PollInterval: 15 * time.Second, Logger: jsonLogger(buf)}
	c := &Cluster{Kubecontext: "devel@oidc", Runner: r, CNPGProbeStall: cfg, stallClock: func() time.Time { return *now }}

	return c, cfg
}

func TestActOnStallDeletesTheNamedPodOnceAndLogsIt(t *testing.T) {
	r := newStallRunner(func() string { return stallPhase })
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	var buf bytes.Buffer

	c, cfg := actCluster(r, &buf, &now)
	det := c.stallDetectorFor(cfg.After, cfg.PollInterval)
	problem := func(msg string, _ ...any) { t.Fatalf("unexpected problem: %s", msg) }

	for off := time.Duration(0); off <= 3*time.Minute; off += 15 * time.Second {
		now = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).Add(off)
		require.NoError(t, c.actOnStall(context.Background(), cfg, det, stallScope{Namespace: "ci-org-app", Release: "app-ci-1-db"}, stalledState(), problem))
	}

	assert.Equal(t, []string{"pg-1 ci-org-app"}, r.deletions())

	deleteArgv := ""

	for _, c := range r.calls {
		if strings.Contains(c, " delete --raw ") {
			deleteArgv = c
		}
	}

	assert.True(t, strings.HasPrefix(deleteArgv, "kubectl --context devel@oidc delete --raw /api/v1/namespaces/ci-org-app/pods/pg-1 -f "), deleteArgv)
	assert.True(t, r.saw(" get pod -n ci-org-app -o json -- pg-1"), "the name goes after --")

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
	det := c.stallDetectorFor(cfg.After, cfg.PollInterval)
	problem := func(msg string, _ ...any) { t.Fatalf("unexpected problem: %s", msg) }

	for off := time.Duration(0); off < 3*time.Minute; off += 15 * time.Second {
		now = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).Add(off)
		require.NoError(t, c.actOnStall(context.Background(), cfg, det, stallScope{Namespace: "ci-org-app", Release: "app-ci-1-db"}, stalledState(), problem))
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
			det := c.stallDetectorFor(cfg.After, cfg.PollInterval)

			for off := time.Duration(0); off <= 10*time.Minute; off += 15 * time.Second {
				now = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).Add(off)
				require.NoError(t, c.actOnStall(context.Background(), cfg, det, stallScope{Namespace: ns, Release: "app-ci-1-db"}, stalledState(), func(string, ...any) {}))
			}

			assert.Empty(t, r.deletions())
			assert.False(t, r.saw(" delete --raw "))
		})
	}
}

func TestActOnStallRefusesAPodOfAnotherCluster(t *testing.T) {
	r := newStallRunner(func() string { return stallPhase })
	r.podLabel = "someone-elses"
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	var buf bytes.Buffer

	c, cfg := actCluster(r, &buf, &now)
	det := c.stallDetectorFor(cfg.After, cfg.PollInterval)

	var problems []string

	for off := time.Duration(0); off <= 4*time.Minute; off += 15 * time.Second {
		now = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).Add(off)
		require.NoError(t, c.actOnStall(context.Background(), cfg, det,
			stallScope{Namespace: "ci-org-app", Release: "app-ci-1-db"}, stalledState(),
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
		floor: time.Millisecond, Recreate: true, After: 60 * time.Millisecond, PollInterval: 5 * time.Millisecond, Logger: jsonLogger(&buf),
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

	r.release = "app-emp-abcde-db"

	// Helm "converges" once the pod has been deleted: the stub's helm
	// blocks on ctx, so flip health on the deletion and stop it by timeout.
	var buf bytes.Buffer

	c := &Cluster{Runner: r, CNPGProbeStall: CNPGProbeStall{
		floor: time.Millisecond, Recreate: true, After: 50 * time.Millisecond, PollInterval: 5 * time.Millisecond, Logger: jsonLogger(&buf),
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
	for _, ns := range []string{"wallet-primary", "wallet-alpha", "kube-system", "wallet-pr-app-test"} {
		t.Run(ns, func(t *testing.T) {
			r := newStallRunner(func() string { return stallPhase })

			var buf bytes.Buffer

			c := &Cluster{Runner: r, CNPGProbeStall: CNPGProbeStall{
				floor: time.Millisecond, Recreate: true, After: 10 * time.Millisecond, PollInterval: time.Millisecond, Logger: jsonLogger(&buf),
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

	// Defaults: off; on with 3m.
	t.Setenv(EnvCNPGProbeStallRecreate, "")
	t.Setenv(EnvCNPGProbeStallAfter, "")

	got, err = CNPGProbeStall{}.resolved()
	require.NoError(t, err)
	assert.False(t, got.Recreate)

	got, err = CNPGProbeStall{Recreate: true}.resolved()
	require.NoError(t, err)
	assert.Equal(t, DefaultCNPGProbeStallAfter, got.After)

	// After is floored at 1m: a shorter window would act on a blip.
	t.Setenv(EnvCNPGProbeStallAfter, "5s")

	got, err = CNPGProbeStall{Recreate: true}.resolved()
	require.NoError(t, err)
	assert.Equal(t, MinCNPGProbeStallAfter, got.After)

	got, err = CNPGProbeStall{Recreate: true, After: time.Second}.resolved()
	require.NoError(t, err)
	assert.Equal(t, MinCNPGProbeStallAfter, got.After)

	// A typo in the switch is an error, not a silent "off".
	t.Setenv(EnvCNPGProbeStallRecreate, "yes please")

	_, err = CNPGProbeStall{}.resolved()
	require.Error(t, err)

	// A garbage After is an error only when the mitigation is on.
	t.Setenv(EnvCNPGProbeStallRecreate, "true")
	t.Setenv(EnvCNPGProbeStallAfter, "soon")

	_, err = CNPGProbeStall{}.resolved()
	require.Error(t, err)
}

func TestInstallWithMitigationOffAndGarbageAfterStillRuns(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(EnvCNPGProbeStallRecreate, "")
	t.Setenv(EnvCNPGProbeStallAfter, "not a duration")

	s := &stubRunner{}
	c := &Cluster{Runner: s}

	require.NoError(t, c.Install(context.Background(), "ci-org-app", Install{Release: "app", Chart: "chart"}))
	require.Len(t, s.calls, 1)

	// Explicitly off in code, garbage in the env: same.
	require.NoError(t, (&Cluster{Runner: &stubRunner{}}).Install(context.Background(), "emp-jdoe", Install{Release: "app", Chart: "chart"}))
}

func TestPodNameValidation(t *testing.T) {
	for pod, ok := range map[string]bool{
		"pg-1":         true,
		"pg-12":        true,
		"pg-1.x":       true,
		"other-1":      false, // not this cluster's prefix
		"pg":           false, // no "<cluster>-" prefix
		"":             false,
		"pg-1; rm -rf": false,
		"PG-1":         false, // not DNS-1123
		"--all":        false,
		"pg-1/../x":    false,
		"pg-":          false, // does not end alphanumeric
	} {
		err := validStallPod("ci-org-app", "pg", pod)
		assert.Equal(t, ok, err == nil, "pod %q: %v", pod, err)
	}

	assert.Error(t, validStallPod("Not_A_Namespace", "pg", "pg-1"))
}

func TestDetectorGapsRestartTheClock(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	// A Cluster that drops out of the list (or a poll we never made) for
	// longer than the gap restarts the clock; 10 silent minutes then a
	// stalled poll must not act.
	d := newStallDetector(3*time.Minute, 40*time.Second)

	for off := time.Duration(0); off <= time.Minute; off += 15 * time.Second {
		v, _ := d.observe(t0.Add(off), "ci-org-app", stalledState())
		require.Equal(t, stallNone, v)
	}

	v, _ := d.observe(t0.Add(11*time.Minute), "ci-org-app", stalledState())
	assert.Equal(t, stallNone, v, "stalled 1m, silent 10m, stalled again is not 11m continuous")

	// ... but it does act once the new stall has held for the window.
	for off := 11*time.Minute + 15*time.Second; off < 14*time.Minute; off += 15 * time.Second {
		v, _ = d.observe(t0.Add(off), "ci-org-app", stalledState())
		require.Equal(t, stallNone, v)
	}

	v, _ = d.observe(t0.Add(14*time.Minute), "ci-org-app", stalledState())
	assert.Equal(t, stallRecreate, v)
}

func TestDetectorResetKeepsTheSpentDelete(t *testing.T) {
	d := newStallDetector(3*time.Minute, time.Hour)
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	d.observe(t0, "ci-org-app", stalledState())
	require.True(t, d.claim("ci-org-app", "pg", stallRecord{Pod: "pg-1"}))
	d.reset()

	assert.False(t, d.claim("ci-org-app", "pg", stallRecord{Pod: "pg-2"}), "once stays once across resets")
}

// fakeClock is advanced by the runner on every list call, so the
// watcher's polls run on a controlled clock while its ticker stays tiny.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeClock) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.t
}

func (f *fakeClock) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.t = f.t.Add(d)
}

// A poll that fails mid-stall restarts the clock: the stall is acted on
// only After the first stalled poll following the error.
func TestWatchPollErrorMidStallResetsTheClock(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}

	r := newStallRunner(func() string { return stallPhase })

	const (
		step     = 5 * time.Second
		errorAt  = 9
		after    = 60 * time.Second
		earliest = errorAt + 1 + int(after/step) // first stalled poll after the error, plus the window
	)

	deleteAt := 0

	r.listHook = func(n int) error {
		clk.advance(step)

		if len(r.deletions()) > 0 && deleteAt == 0 {
			deleteAt = n - 1
		}

		if n == errorAt {
			return errors.New("the connection to the server was refused")
		}

		return nil
	}

	var buf bytes.Buffer

	cfg := CNPGProbeStall{Recreate: true, After: after, PollInterval: time.Millisecond, Logger: jsonLogger(&buf)}
	c := &Cluster{Runner: r, CNPGProbeStall: cfg, stallClock: clk.now}
	det := c.stallDetectorFor(cfg.After, cfg.PollInterval)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	go func() {
		for len(r.deletions()) == 0 && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}

		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	// The watch keeps polling after the delete until cancelled; the
	// stall persisting on the fake clock may then fail it, which is fine.
	if werr := c.watchProbeStall(ctx, cfg, det, stallScope{Namespace: "ci-org-app", Release: "app-ci-1-db"}); werr != nil {
		var stallErr *CNPGProbeStallError

		require.ErrorAs(t, werr, &stallErr)
	}

	require.Equal(t, []string{"pg-1 ci-org-app"}, r.deletions())

	r.mu.Lock()
	listsAtDelete := r.listCalls
	r.mu.Unlock()

	// Without the reset, the stall seen from poll 1 would have acted at
	// poll 13; with it, not before the window after poll 10.
	assert.GreaterOrEqual(t, deleteAt, earliest, "acted too early: the error did not restart the clock (lists=%d)", listsAtDelete)
}

// A since left behind by an earlier Install never acts on the first
// poll of a later one.
func TestStaleSinceAcrossInstallsDoesNotAct(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}

	r := newStallRunner(func() string { return stallPhase })

	var buf bytes.Buffer

	cfg := CNPGProbeStall{
		floor: time.Millisecond, Recreate: true, After: time.Minute, PollInterval: time.Millisecond, Logger: jsonLogger(&buf),
	}
	c := &Cluster{Runner: r, CNPGProbeStall: cfg, stallClock: clk.now}
	det := c.stallDetectorFor(cfg.After, cfg.PollInterval)

	// The "earlier install" saw a stall for 10 minutes, polling steadily,
	// and ended 5s ago.
	start := clk.now().Add(-10 * time.Minute)
	for off := time.Duration(0); off < 10*time.Minute; off += 5 * time.Second {
		det.observe(start.Add(off), "ci-org-app", stalledState())
	}

	// The next install's clock is frozen: its polls can only ever show
	// a zero-length stall.
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	c2 := &Cluster{Runner: r, CNPGProbeStall: cfg, stallClock: clk.now, stall: det}
	err := c2.Install(ctx, "ci-org-app", Install{Release: "app-ci-1-db", Chart: "chart"})
	require.ErrorIs(t, err, context.DeadlineExceeded)

	assert.Empty(t, r.deletions(), "the first poll of a new install must not inherit an old stall")
}

func primedPast(t *testing.T, c *Cluster, cfg CNPGProbeStall, clk *fakeClock) *stallDetector {
	t.Helper()

	det := c.stallDetectorFor(cfg.After, cfg.PollInterval)

	for held := time.Duration(0); held < cfg.After; held += cfg.PollInterval {
		det.observe(clk.now(), "ci-org-app", stalledState())
		clk.advance(cfg.PollInterval)
	}

	return det
}

func TestConcurrentActOnStallDeletesOnce(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}

	r := newStallRunner(func() string { return stallPhase })
	r.podDelay = 30 * time.Millisecond // every watcher passes observe and verify before any claims

	var buf bytes.Buffer

	cfg := CNPGProbeStall{Recreate: true, After: 3 * time.Minute, PollInterval: 15 * time.Second, Logger: jsonLogger(&buf)}
	c := &Cluster{Runner: r, CNPGProbeStall: cfg, stallClock: clk.now}
	det := primedPast(t, c, cfg, clk)

	scope := stallScope{Namespace: "ci-org-app", Release: "app-ci-1-db"}

	var wg sync.WaitGroup

	for range 8 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			assert.NoError(t, c.actOnStall(context.Background(), cfg, det, scope, stalledState(), func(string, ...any) {}))
		}()
	}

	wg.Wait()

	assert.Equal(t, []string{"pg-1 ci-org-app"}, r.deletions(), "concurrent watchers of one Cluster delete once")
	assert.Len(t, logEvents(t, &buf, EventCNPGProbeStallPodRecreated), 1)
}

func TestDeleteErrorStillCountsAsTheOneAttempt(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}

	r := newStallRunner(func() string { return stallPhase })
	r.deleteErr = errors.New("unexpected EOF") // the server accepted it, the answer got lost

	var buf bytes.Buffer

	cfg := CNPGProbeStall{Recreate: true, After: 3 * time.Minute, PollInterval: 15 * time.Second, Logger: jsonLogger(&buf)}
	c := &Cluster{Runner: r, CNPGProbeStall: cfg, stallClock: clk.now}
	det := primedPast(t, c, cfg, clk)

	scope := stallScope{Namespace: "ci-org-app", Release: "app-ci-1-db"}
	nop := func(string, ...any) {}

	require.NoError(t, c.actOnStall(context.Background(), cfg, det, scope, stalledState(), nop))
	assert.Equal(t, []string{"pg-1 ci-org-app"}, r.deletions())
	assert.Len(t, logEvents(t, &buf, EventCNPGProbeStallDeleteFailed), 1)
	assert.Empty(t, logEvents(t, &buf, EventCNPGProbeStallPodRecreated))

	// The stall persists on the replacement pod: a full window later it
	// fails the wait. It never deletes again.
	var err error

	for off := time.Duration(0); off <= 4*time.Minute && err == nil; off += 15 * time.Second {
		clk.advance(15 * time.Second)
		err = c.actOnStall(context.Background(), cfg, det, scope, stalledState(), nop)
	}

	var stallErr *CNPGProbeStallError

	require.ErrorAs(t, err, &stallErr)
	assert.Equal(t, []string{"pg-1 ci-org-app"}, r.deletions(), "no retry after a failed attempt")
}

func TestPodUIDChangeBetweenGetAndDeleteIsRefused(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}

	r := newStallRunner(func() string { return stallPhase })
	r.podUID = "uid-old"
	r.currentUID = "uid-new" // the operator replaced the pod after our read

	var buf bytes.Buffer

	cfg := CNPGProbeStall{Recreate: true, After: 3 * time.Minute, PollInterval: 15 * time.Second, Logger: jsonLogger(&buf)}
	c := &Cluster{Runner: r, CNPGProbeStall: cfg, stallClock: clk.now}
	det := primedPast(t, c, cfg, clk)

	require.NoError(t, c.actOnStall(context.Background(), cfg, det,
		stallScope{Namespace: "ci-org-app", Release: "app-ci-1-db"}, stalledState(), func(string, ...any) {}))

	assert.Empty(t, r.deletions(), "the precondition failed: the replacement pod is untouched")
	assert.True(t, r.saw(" delete --raw "), "the delete was attempted, with the uid precondition")

	events := logEvents(t, &buf, EventCNPGProbeStallDeleteFailed)
	require.Len(t, events, 1)
	assert.Contains(t, events[0]["error"], "Precondition failed")
	assert.Contains(t, events[0]["error"], "uid-old")
}

// A shared -test namespace holds the Clusters of other lanes. Only the
// install's own family is ever acted on.
func TestInstallInSharedTestNamespaceNeverTouchesAnotherLanesCluster(t *testing.T) {
	r := newStallRunner(func() string { return stallPhase }) // both Clusters stalled, forever
	r.release = "app-ci-12-db"
	r.other = true

	var buf bytes.Buffer

	c := &Cluster{Runner: r, CNPGProbeStall: CNPGProbeStall{
		floor: time.Millisecond, Recreate: true, After: 60 * time.Millisecond, PollInterval: 5 * time.Millisecond, Logger: jsonLogger(&buf),
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := c.Install(ctx, "wallet-pr-app-test", Install{Release: "app-ci-12-db", Chart: "chart"})

	var stallErr *CNPGProbeStallError

	require.ErrorAs(t, err, &stallErr)
	assert.Equal(t, "pg", stallErr.Cluster)

	assert.Equal(t, []string{"pg-1 wallet-pr-app-test"}, r.deletions(), "only the install's own primary, once")
	assert.False(t, r.saw(" -- other-1"), "the other lane's pod is never even read")

	for _, ev := range logEvents(t, &buf, EventCNPGProbeStallPodRecreated) {
		assert.Equal(t, "pg", ev["cluster"])
	}
}

func TestInstallWhoseOnlyStalledClusterIsAnotherLanesDeletesNothing(t *testing.T) {
	r := newStallRunner(func() string { return "Cluster in healthy state" })
	r.release = "app-ci-12-db"
	r.other = true // other-pg stalls; ours is healthy

	var buf bytes.Buffer

	c := &Cluster{Runner: r, CNPGProbeStall: CNPGProbeStall{
		floor: time.Millisecond, Recreate: true, After: 20 * time.Millisecond, PollInterval: 2 * time.Millisecond, Logger: jsonLogger(&buf),
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	err := c.Install(ctx, "wallet-pr-app-test", Install{Release: "app-ci-12", Chart: "chart"})
	require.ErrorIs(t, err, context.DeadlineExceeded)

	assert.Empty(t, r.deletions())
	assert.False(t, r.saw(" -- other-1"))
	assert.False(t, r.saw(" delete --raw "))
}

func TestInstallInTestNamespaceWithANonLaneReleaseNeverWatches(t *testing.T) {
	r := newStallRunner(func() string { return stallPhase })
	r.release = "wallet-primary-db"

	var buf bytes.Buffer

	c := &Cluster{Runner: r, CNPGProbeStall: CNPGProbeStall{
		floor: time.Millisecond, Recreate: true, After: 10 * time.Millisecond, PollInterval: time.Millisecond, Logger: jsonLogger(&buf),
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	err := c.Install(ctx, "wallet-pr-app-test", Install{Release: "wallet-primary-db", Chart: "chart"})
	require.ErrorIs(t, err, context.DeadlineExceeded)

	assert.False(t, r.sawPrefix("kubectl"))
	assert.Len(t, logEvents(t, &buf, EventCNPGProbeStallRefused), 1)
}

func TestInstallInTestNamespaceWithALaneReleaseRecreatesOnce(t *testing.T) {
	r := newStallRunner(func() string { return stallPhase })
	r.release = "app-emp-abcde-db"

	var buf bytes.Buffer

	c := &Cluster{Runner: r, CNPGProbeStall: CNPGProbeStall{
		floor: time.Millisecond, Recreate: true, After: 60 * time.Millisecond, PollInterval: 5 * time.Millisecond, Logger: jsonLogger(&buf),
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := c.Install(ctx, "wallet-jdoe-app-test", Install{Release: "app-emp-abcde-db", Chart: "chart"})

	var stallErr *CNPGProbeStallError

	require.ErrorAs(t, err, &stallErr)
	assert.Equal(t, []string{"pg-1 wallet-jdoe-app-test"}, r.deletions())
}

// url-shortener-shaped names (url-shortener#118): releases us-<lane>,
// us-<lane>-infra, us-<lane>-db; the Cluster is us-<lane>-infra-pg,
// rendered by the -infra release, not by -db.
func TestStallScopeUrlShortenerShapedNames(t *testing.T) {
	const ns = "wallet-pr-url-shortener-test"

	for _, lane := range []string{"ci-123", "emp-abc"} {
		for _, rel := range []string{"us-" + lane, "us-" + lane + "-infra", "us-" + lane + "-db"} {
			sc := stallScope{Namespace: ns, Release: rel}
			require.True(t, sc.allowed(), "%s in %s", rel, ns)
			assert.Equal(t, lane, sc.lane())

			own := cnpgClusterState{Name: "us-" + lane + "-infra-pg", Release: "us-" + lane + "-infra", ExecutionID: lane}
			assert.True(t, sc.owns(own), "%s owns its infra-rendered cluster, whichever release is installing", rel)

			// Same lane family, Cluster without the execution-id label: owned by release.
			own.ExecutionID = ""
			assert.True(t, sc.owns(own))

			// Another lane's infra cluster, a mislabelled one, and an unstamped one.
			other := "ci-124"
			if lane == "ci-123" {
				other = "emp-abc"
			}

			assert.False(t, sc.owns(cnpgClusterState{Name: "us-" + other + "-infra-pg", Release: "us-" + other + "-infra", ExecutionID: other}))
			assert.False(t, sc.owns(cnpgClusterState{Name: "x", Release: "us-" + lane + "-infra", ExecutionID: other}),
				"our release but another lane's execution-id: not ours")
			assert.False(t, sc.owns(cnpgClusterState{Name: "x", ExecutionID: lane}), "execution-id alone, no release: not ours")
		}
	}
}

func TestInstallUrlShortenerShapedInfraClusterRecreatedOnceOthersUntouched(t *testing.T) {
	r := newStallRunner(func() string { return stallPhase })
	r.release = "us-ci-123-infra" // rendered by -infra; the install being waited on is -infra too
	r.labels = `"gemaal.io/execution-id":"ci-123"`
	r.other = true

	var buf bytes.Buffer

	c := &Cluster{Runner: r, CNPGProbeStall: CNPGProbeStall{
		floor: time.Millisecond, Recreate: true, After: 60 * time.Millisecond, PollInterval: 5 * time.Millisecond, Logger: jsonLogger(&buf),
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := c.Install(ctx, "wallet-pr-url-shortener-test", Install{Release: "us-ci-123-infra", Chart: "chart"})

	var stallErr *CNPGProbeStallError

	require.ErrorAs(t, err, &stallErr)
	assert.Equal(t, []string{"pg-1 wallet-pr-url-shortener-test"}, r.deletions())
	assert.False(t, r.saw(" -- other-1"))
}

func TestInstallOwnsClusterByInstanceLabelWhenNoHelmAnnotation(t *testing.T) {
	r := newStallRunner(func() string { return stallPhase })
	r.release = "us-emp-abc-infra"
	r.noAnnotation = true

	var buf bytes.Buffer

	c := &Cluster{Runner: r, CNPGProbeStall: CNPGProbeStall{
		floor: time.Millisecond, Recreate: true, After: 60 * time.Millisecond, PollInterval: 5 * time.Millisecond, Logger: jsonLogger(&buf),
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := c.Install(ctx, "wallet-jdoe-url-shortener-test", Install{Release: "us-emp-abc-db", Chart: "chart"})

	var stallErr *CNPGProbeStallError

	require.ErrorAs(t, err, &stallErr)
	assert.Equal(t, []string{"pg-1 wallet-jdoe-url-shortener-test"}, r.deletions())
}

func TestInstallClusterWithAnotherLanesExecutionIDIsNeverDeleted(t *testing.T) {
	r := newStallRunner(func() string { return stallPhase })
	r.release = "us-ci-123-infra"
	r.labels = `"gemaal.io/execution-id":"ci-999"`

	var buf bytes.Buffer

	c := &Cluster{Runner: r, CNPGProbeStall: CNPGProbeStall{
		floor: time.Millisecond, Recreate: true, After: 20 * time.Millisecond, PollInterval: 2 * time.Millisecond, Logger: jsonLogger(&buf),
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	err := c.Install(ctx, "wallet-pr-url-shortener-test", Install{Release: "us-ci-123-infra", Chart: "chart"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Empty(t, r.deletions())
}
