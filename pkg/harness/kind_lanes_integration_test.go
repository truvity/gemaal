package harness

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// EnvTestHelmOther names the OTHER major of helm than the one on PATH
// (Helm 3 when PATH has Helm 4 and the reverse), for the one case that
// needs both: a release installed by one and upgraded by the other.
// .github/workflows/kind.yaml supplies it.
const EnvTestHelmOther = "GEMAAL_TEST_HELM_OTHER"

// These tests are the proof the unit tests cannot give: against a REAL
// cluster and the real helm, a lane that SLEPT (scaled to 0 under the
// "gemaal" field manager) is brought back by the harness's own install
// path, whatever helm's apply strategy — client-side three-way merge
// (Helm 3) or server-side apply (Helm 4, where the field is owned by
// "gemaal" and the upgrade needs --force-conflicts).
//
// They run only against a throwaway cluster (EnvTestKindKubeconfig; see
// kind_integration_test.go: nothing here creates a cluster, and the only
// objects created or deleted are a scratch namespace's). They SKIP without
// the variable — and `just test-kind`, the only place they are meant to
// run for real, refuses a run that skipped. Once the variable is set they
// never skip: a missing precondition fails.

// laneFixture is one scratch "-test" namespace and a one-Deployment chart
// whose name makes it a release of lane emp-itest.
type laneFixture struct {
	t         *testing.T
	ctx       context.Context
	runner    Runner
	namespace string
	chart     string
	release   string
	lane      string
	cluster   *Cluster
}

func newLaneFixture(t *testing.T) *laneFixture {
	t.Helper()

	kubeconfig := os.Getenv(EnvTestKindKubeconfig)
	if kubeconfig == "" {
		t.Skipf("SKIPPED: set %s to a kind cluster's kubeconfig to run this test against it", EnvTestKindKubeconfig)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)

	f := &laneFixture{
		t: t, ctx: ctx, runner: ExecRunner{}, lane: "emp-itest",
		namespace: fmt.Sprintf("gemaal-lanes-it-%d-test", time.Now().UnixNano()),
	}
	f.cluster = &Cluster{Kubeconfig: kubeconfig, Runner: f.runner, HelmTimeout: 3 * time.Minute}

	require.NoError(t, f.runner.Run(ctx, f.kubectl("create", "namespace", f.namespace)...))
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), time.Minute)
		defer done()

		_ = f.runner.Run(cleanup, f.kubectl("delete", "namespace", f.namespace, "--ignore-not-found", "--wait=false")...)
	})

	f.chart = filepath.Join(t.TempDir(), "lanechart")
	require.NoError(t, os.MkdirAll(filepath.Join(f.chart, "templates"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(f.chart, "Chart.yaml"),
		[]byte("apiVersion: v2\nname: lanechart\nversion: 0.1.0\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(f.chart, "values.yaml"), []byte("replicas: 2\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(f.chart, "templates", "deploy.yaml"), []byte(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Release.Name }}
  labels:
    app.kubernetes.io/instance: {{ .Release.Name }}
spec:
  replicas: {{ .Values.replicas }}
  selector:
    matchLabels: {app.kubernetes.io/instance: {{ .Release.Name }}}
  template:
    metadata:
      labels: {app.kubernetes.io/instance: {{ .Release.Name }}}
    spec:
      containers:
        - name: pause
          image: registry.k8s.io/pause:3.9
`), 0o600))

	var err error

	f.release, err = ReleaseName("lanechart", f.lane)
	require.NoError(t, err)

	return f
}

func (f *laneFixture) kubectl(args ...string) []string {
	return (&Cluster{Kubeconfig: f.cluster.Kubeconfig}).kubectlArgs(args...)
}

func (f *laneFixture) replicas() string {
	f.t.Helper()

	out, err := f.runner.Output(f.ctx, f.kubectl("get", "deployment", f.release, "-n", f.namespace,
		"-o", "jsonpath={.spec.replicas}")...)
	require.NoError(f.t, err)

	return strings.TrimSpace(out)
}

func (f *laneFixture) annotation(key string) string {
	f.t.Helper()

	out, err := f.runner.Output(f.ctx, f.kubectl("get", "deployment", f.release, "-n", f.namespace,
		"-o", `jsonpath={.metadata.annotations.`+strings.ReplaceAll(key, ".", `\.`)+`}`)...)
	require.NoError(f.t, err)

	return strings.TrimSpace(out)
}

// holdLabels is the keep-until and sleep-hold labels of the NEWEST helm
// release Secret of the fixture's release: what the engine would read.
func (f *laneFixture) holdLabels() (keepUntil, marker string) {
	f.t.Helper()

	secrets, err := f.cluster.releaseSecrets(f.ctx, f.namespace, "owner=helm,name in ("+f.release+")",
		func(r string) bool { return r == f.release })
	require.NoError(f.t, err)
	require.Len(f.t, secrets, 1)

	return secrets[0].labels[f.cluster.keepUntilKey()], secrets[0].labels[f.cluster.sleepHoldKey()]
}

// install runs Cluster.Install as a lane install of the given replicas.
func (f *laneFixture) install(c *Cluster, lane string, replicas int) {
	f.t.Helper()

	require.NoError(f.t, c.Install(f.ctx, f.namespace, Install{
		Release: f.release, Chart: f.chart, Set: []string{fmt.Sprintf("replicas=%d", replicas)}, Lane: lane,
	}))
}

func TestSleepThenUpgradeRestoresReplicasAgainstRealKind(t *testing.T) {
	f := newLaneFixture(t)
	c := f.cluster

	major4, err := c.HelmSupportsForceConflicts(f.ctx)
	require.NoError(t, err)
	t.Logf("helm on PATH supports --force-conflicts (Helm 4+): %v", major4)

	f.install(c, f.lane, 2)
	require.Equal(t, "2", f.replicas())

	// Sleep: replicas recorded, workload at zero, lane held against the TTL sweep.
	report, err := c.SleepLane(f.ctx, f.namespace, f.lane)
	require.NoError(t, err)
	require.Contains(t, report.Changed, "deployment/"+f.release)
	require.Equal(t, "0", f.replicas(), "sleep scales the lane to zero")
	require.Equal(t, "2", f.annotation("gemaal.io/replicas-before-sleep"))

	keep, marker := f.holdLabels()
	require.NotEmpty(t, keep, "sleep holds the lane against the TTL sweep")
	require.Equal(t, keep, marker, "the marker names the keep-until sleep wrote")

	// The lane install of a NEW version: wakes, then upgrades with the
	// flag where helm has one, and ends at the chart's replicas.
	f.install(c, f.lane, 3)
	require.Equal(t, "3", f.replicas(), "an install into a slept lane restores replicas")
	require.Empty(t, f.annotation("gemaal.io/replicas-before-sleep"), "the record is dropped")

	// The install ended the hold: Helm carries the labels into the new
	// revision, so they are removed afterwards (never --labels ...=null,
	// which a first install stores literally, and the engine reads an
	// unparsable keep-until as a hold forever).
	keep, marker = f.holdLabels()
	require.Empty(t, keep, "an install ends the sleep hold")
	require.Empty(t, marker)

	// The force flag ALONE (no wake, no lane): a plain upgrade of a slept
	// release must end at the chart's replicas too — a server-side apply
	// that does not force fails here with a spec.replicas conflict.
	_, err = c.SleepLane(f.ctx, f.namespace, f.lane)
	require.NoError(t, err)
	require.Equal(t, "0", f.replicas())

	forced := &Cluster{Kubeconfig: c.Kubeconfig, Runner: f.runner, HelmTimeout: c.HelmTimeout, ForceConflicts: major4}
	f.install(forced, "", 4)
	require.Equal(t, "4", f.replicas(), "a plain helm upgrade restores the replicas a sleep took away")

	// Wake after the upgrade only clears the stale record.
	_, err = c.WakeLane(f.ctx, f.namespace, f.lane)
	require.NoError(t, err)
	require.Equal(t, "4", f.replicas())

	// And a plain sleep/wake round trip restores the recorded count.
	_, err = c.SleepLane(f.ctx, f.namespace, f.lane)
	require.NoError(t, err)
	require.Equal(t, "0", f.replicas())

	_, err = c.WakeLane(f.ctx, f.namespace, f.lane)
	require.NoError(t, err)
	require.Equal(t, "4", f.replicas())
}

// TestHelm3ThenHelm4ForceConflictsAgainstRealKind is the migration case: a
// release first installed by Helm 3 (client-side apply) and then upgraded
// by Helm 4 with --force-conflicts, after a sleep. Needs both majors: the
// one on PATH and the other named by GEMAAL_TEST_HELM_OTHER — it FAILS,
// not skips, without it.
func TestHelm3ThenHelm4ForceConflictsAgainstRealKind(t *testing.T) {
	f := newLaneFixture(t)

	other := os.Getenv(EnvTestHelmOther)
	require.NotEmpty(t, other, "%s must name the other major of helm (Helm 3 beside a Helm 4 PATH, or the reverse)", EnvTestHelmOther)

	onPath := f.cluster

	otherCluster := &Cluster{Kubeconfig: onPath.Kubeconfig, Runner: f.runner, HelmTimeout: onPath.HelmTimeout, HelmBinary: other}

	pathIs4, err := onPath.HelmSupportsForceConflicts(f.ctx)
	require.NoError(t, err)

	otherIs4, err := otherCluster.HelmSupportsForceConflicts(f.ctx)
	require.NoError(t, err)
	require.NotEqual(t, pathIs4, otherIs4, "the two helms must be different majors")

	helm3, helm4 := onPath, otherCluster
	if pathIs4 {
		helm3, helm4 = otherCluster, onPath
	}

	// Installed by Helm 3 ...
	f.install(helm3, "", 2)
	require.Equal(t, "2", f.replicas())

	// ... slept (the field now belongs to the gemaal manager) ...
	_, err = helm4.SleepLane(f.ctx, f.namespace, f.lane)
	require.NoError(t, err)
	require.Equal(t, "0", f.replicas())

	// ... and upgraded by Helm 4 as a lane install, which forces conflicts.
	f.install(helm4, f.lane, 3)
	require.Equal(t, "3", f.replicas(), "Helm 4 takes spec.replicas back from a release Helm 3 installed")

	// Once more, now that Helm 4 owns the release.
	_, err = helm4.SleepLane(f.ctx, f.namespace, f.lane)
	require.NoError(t, err)

	f.install(helm4, f.lane, 5)
	require.Equal(t, "5", f.replicas())
}

// TestDeployAppOnASleptLaneAgainstRealKind goes through the helper
// harness.Suite deploys with: DeployApp in lane mode must stamp the lane as
// the execution id (not local-<time>, which lane mode refuses), wake the
// lane and end the hold.
func TestDeployAppOnASleptLaneAgainstRealKind(t *testing.T) {
	f := newLaneFixture(t)
	c := f.cluster

	f.install(c, f.lane, 2)

	_, err := c.SleepLane(f.ctx, f.namespace, f.lane)
	require.NoError(t, err)
	require.Equal(t, "0", f.replicas())

	gitRoot := t.TempDir()
	charts := filepath.Join(gitRoot, "dist", "lanechart", "charts")
	require.NoError(t, os.MkdirAll(charts, 0o750))
	require.NoError(t, f.runner.Run(f.ctx, "helm", "package", f.chart, "--destination", charts))

	tenant := Tenant{Namespace: f.namespace, Release: f.release, Lane: f.lane}
	require.NoError(t, DeployApp(f.ctx, c, tenant, gitRoot, "lanechart", nil, []string{"replicas=3"}))
	require.Equal(t, "3", f.replicas(), "the deploy woke the lane and restored the chart's replicas")

	secrets, err := c.releaseSecrets(f.ctx, f.namespace, "owner=helm,name in ("+f.release+")",
		func(r string) bool { return r == f.release })
	require.NoError(t, err)
	require.Len(t, secrets, 1)
	assert.Equal(t, f.lane, secrets[0].labels["gemaal.io/execution-id"], "the lane, exactly")

	keep, marker := f.holdLabels()
	assert.Empty(t, keep)
	assert.Empty(t, marker)
}
