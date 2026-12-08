package harness

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestSleepThenUpgradeRestoresReplicasAgainstRealKind is the proof the
// unit tests cannot give: against a REAL cluster and the real helm on
// PATH, a lane that SLEPT (scaled to 0 under the "gemaal" field manager)
// is brought back by the harness's own install path, whatever helm's
// apply strategy — client-side three-way merge (Helm 3) or server-side
// apply (Helm 4, where the field is owned by "gemaal" and the upgrade
// needs --force-conflicts, which Cluster.ForceConflicts adds).
//
// SKIPPED unless EnvTestKindKubeconfig names a throwaway cluster's
// kubeconfig (see kind_integration_test.go for the contract — this test
// never creates a cluster, and only ever creates and deletes its own
// scratch namespace).
func TestSleepThenUpgradeRestoresReplicasAgainstRealKind(t *testing.T) {
	kubeconfig := os.Getenv(EnvTestKindKubeconfig)
	if kubeconfig == "" {
		t.Skipf("SKIPPED: set %s to a kind cluster's kubeconfig to run this test against it", EnvTestKindKubeconfig)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	runner := ExecRunner{}
	cluster := &Cluster{Kubeconfig: kubeconfig, Runner: runner, HelmTimeout: 2 * time.Minute}
	cluster.ForceConflicts = cluster.HelmSupportsForceConflicts(ctx)
	t.Logf("helm force-conflicts: %v", cluster.ForceConflicts)

	namespace := fmt.Sprintf("gemaal-lanes-it-%d-test", time.Now().UnixNano())
	kubectl := func(args ...string) []string { return cluster.kubectlArgs(args...) }

	require.NoError(t, runner.Run(ctx, kubectl("create", "namespace", namespace)...))
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), time.Minute)
		defer done()

		_ = runner.Run(cleanup, kubectl("delete", "namespace", namespace, "--ignore-not-found", "--wait=false")...)
	})

	chart := filepath.Join(t.TempDir(), "lanechart")
	require.NoError(t, os.MkdirAll(filepath.Join(chart, "templates"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(chart, "Chart.yaml"),
		[]byte("apiVersion: v2\nname: lanechart\nversion: 0.1.0\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(chart, "values.yaml"), []byte("replicas: 2\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(chart, "templates", "deploy.yaml"), []byte(`apiVersion: apps/v1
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

	const lane = "emp-itest"

	release, err := ReleaseName("lanechart", lane)
	require.NoError(t, err)

	replicas := func() string {
		out, err := runner.Output(ctx, kubectl("get", "deployment", release, "-n", namespace,
			"-o", "jsonpath={.spec.replicas}")...)
		require.NoError(t, err)

		return strings.TrimSpace(out)
	}

	install := func(set string) {
		require.NoError(t, cluster.Install(ctx, namespace, Install{Release: release, Chart: chart, Set: []string{set}}))
	}

	install("replicas=2")
	require.Equal(t, "2", replicas())

	_, err = cluster.SleepLane(ctx, namespace, lane)
	require.NoError(t, err)
	require.Equal(t, "0", replicas(), "sleep scales the lane to zero")

	// The upgrade of a NEW version re-asserts the chart's replicas.
	install("replicas=3")
	require.Equal(t, "3", replicas(), "helm upgrade restores the replicas a sleep took away")

	// Wake after the upgrade only clears the stale record.
	_, err = cluster.WakeLane(ctx, namespace, lane)
	require.NoError(t, err)
	require.Equal(t, "3", replicas())

	// And a plain sleep/wake round trip restores the recorded count.
	_, err = cluster.SleepLane(ctx, namespace, lane)
	require.NoError(t, err)
	require.Equal(t, "0", replicas())

	_, err = cluster.WakeLane(ctx, namespace, lane)
	require.NoError(t, err)
	require.Equal(t, "3", replicas())
}
