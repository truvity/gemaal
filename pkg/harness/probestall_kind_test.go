package harness

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDeletePodByUIDAgainstRealKind proves the uid-precondition delete of
// the CNPG probe-stall mitigation against a real API server, through the
// real ExecRunner and kubectl (no fake runner): a delete carrying the
// wrong uid is refused and leaves the pod; a delete carrying the pod's
// own uid removes it. SKIPPED unless EnvTestKindKubeconfig is set, like
// the other real-kind tests; it creates one throwaway namespace and
// removes it.
func TestDeletePodByUIDAgainstRealKind(t *testing.T) {
	kubeconfig := os.Getenv(EnvTestKindKubeconfig)
	if kubeconfig == "" {
		t.Skipf("SKIPPED: set %s to a kind cluster's kubeconfig to run this test against it", EnvTestKindKubeconfig)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	runner := ExecRunner{}
	c := &Cluster{Kubeconfig: kubeconfig, Runner: runner}

	kubectl := func(args ...string) []string { return c.kubectlArgs(args...) }

	namespace := fmt.Sprintf("gemaal-probestall-it-%d", time.Now().UnixNano())

	require.NoError(t, runner.Run(ctx, kubectl("create", "namespace", namespace)...),
		"a namespace-create failure here means the kubeconfig does not reach a live cluster")

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
		defer cleanupCancel()

		_ = runner.Run(cleanupCtx, kubectl("delete", "namespace", namespace, "--ignore-not-found", "--wait=false")...)
	})

	// The pod is named and labelled the way CNPG names an instance of a
	// Cluster "pg", so the real verifiedInstancePod accepts it.
	const pod = "pg-1"

	manifest := filepath.Join(t.TempDir(), "pod.yaml")
	require.NoError(t, os.WriteFile(manifest, []byte(fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
  labels:
    cnpg.io/cluster: pg
spec:
  terminationGracePeriodSeconds: 0
  containers:
    - name: pause
      image: registry.k8s.io/pause:3.9
`, pod, namespace)), 0o600))

	// The namespace's default ServiceAccount appears a moment after the
	// namespace does; creating the pod before it exists is refused.
	require.Eventually(t, func() bool {
		return runner.Run(ctx, kubectl("apply", "-f", manifest)...) == nil
	}, time.Minute, 2*time.Second, "the pod could not be created")

	require.NoError(t, runner.Run(ctx,
		kubectl("wait", "--for=condition=Ready", "pod/"+pod, "-n", namespace, "--timeout=150s")...))

	// The real read: name validation, `--` before the name, label check,
	// uid and node.
	target, err := c.verifiedInstancePod(ctx, namespace, "pg", pod)
	require.NoError(t, err)
	require.NotEmpty(t, target.UID)
	assert.NotEmpty(t, target.Node)

	podUID := func() (string, error) {
		return runner.Output(ctx, kubectl("get", "pod", "-n", namespace, "-o", "jsonpath={.metadata.uid}", "--", pod)...)
	}

	// A pod replaced since the read has another uid: the delete is refused
	// by the API server and the pod stays.
	wrong := "deadbeef-dead-beef-dead-beefdeadbeef"
	require.NotEqual(t, wrong, target.UID)

	err = c.deletePodByUID(ctx, namespace, pod, wrong)
	// kubectl's stderr (the server's 409 Conflict: "the UID in the
	// precondition ... does not match the UID in record") streams to the
	// test log; the returned error carries only the exit status.
	require.Error(t, err, "a delete with the wrong uid must be refused")

	got, err := podUID()
	require.NoError(t, err, "the pod must still be there after the refused delete")
	assert.Equal(t, target.UID, got)

	// The pod's own uid deletes it.
	require.NoError(t, c.deletePodByUID(ctx, namespace, pod, target.UID))
	require.NoError(t, runner.Run(ctx,
		kubectl("wait", "--for=delete", "pod/"+pod, "-n", namespace, "--timeout=120s")...))

	_, err = podUID()
	require.Error(t, err, "the pod must be gone after the delete with its own uid")
}
