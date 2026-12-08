package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/truvity/gemaal/pkg/harness"
	"github.com/truvity/gemaal/pkg/identity"
)

// writeLanesYAML writes a gemaal.yaml that has opted into lane mode.
func writeLanesYAML(t *testing.T, extra string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "gemaal.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
lanes: true
testNamespace: acme-shop-customer-test
identity:
  emails:
    j.doe@example.com: jdoe
`+extra), 0o600))

	return path
}

// sleepingLaneJSON is a lane that slept: one Deployment of lane emp-jdoe
// at 0 with its record, and another lane's Deployment that must not move.
const sleepingLaneJSON = `{"kind":"List","items":[
 {"kind":"Deployment","metadata":{"name":"myapp-api","annotations":{
   "meta.helm.sh/release-name":"myapp-emp-jdoe","gemaal.io/replicas-before-sleep":"2"}},"spec":{"replicas":0}},
 {"kind":"Deployment","metadata":{"name":"myapp-api-jane","annotations":{
   "meta.helm.sh/release-name":"myapp-emp-jane"}},"spec":{"replicas":2}}]}`

const runningLaneJSON = `{"kind":"List","items":[
 {"kind":"Deployment","metadata":{"name":"myapp-api","annotations":{
   "meta.helm.sh/release-name":"myapp-emp-jdoe"}},"spec":{"replicas":2}}]}`

func TestWhoamiShowsTheLane(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")
	stubTheRunner(t)

	out, err := runCLI(t, "whoami", "--config", writeLanesYAML(t, ""), "--app", "myapp")
	require.NoError(t, err)

	assert.Contains(t, out, "namespace: acme-shop-customer-test")
	assert.Contains(t, out, "lane:      emp-jdoe")
	assert.Contains(t, out, "tier:      employee", "a -test namespace takes its tier from the lane")
	assert.Contains(t, out, "release:   myapp-emp-jdoe")
}

func TestWhoamiInCIUsesTheRunIdLane(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "ci@example.com")
	t.Setenv(harness.EnvCIRunID, "424242")
	t.Setenv("GITHUB_RUN_ATTEMPT", "3")
	stubTheRunner(t)

	out, err := runCLI(t, "whoami", "--config", writeLanesYAML(t, ""), "--app", "myapp")
	require.NoError(t, err)

	assert.Contains(t, out, "lane:      ci-424242")
	assert.Contains(t, out, "tier:      ci")
	assert.Contains(t, out, "release:   myapp-ci-424242")
}

func TestWhoamiLaneModeOffPrintsNoLane(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")
	stubTheRunner(t)

	out, err := runCLI(t, "whoami", "--config", writeGemaalYAML(t), "--app", "myapp")
	require.NoError(t, err)

	assert.NotContains(t, out, "lane:")
	assert.Contains(t, out, "namespace: emp-jdoe")
}

func TestSleepScalesTheLaneAndOnlyTheLane(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("kubectl get deployments,statefulsets -n acme-shop-customer-test -o json", runningLaneJSON)

	out, err := runCLI(t, "sleep", "--config", writeLanesYAML(t, ""))
	require.NoError(t, err)

	calls := strings.Join(s.joined(), "\n")
	assert.Contains(t, calls,
		"kubectl annotate deployment/myapp-api -n acme-shop-customer-test gemaal.io/replicas-before-sleep=2 --overwrite --field-manager=gemaal")
	assert.Contains(t, calls,
		`kubectl patch deployment/myapp-api -n acme-shop-customer-test --subresource=scale --type=merge -p {"spec":{"replicas":0}} --field-manager=gemaal`)
	assert.Contains(t, out, "slept deployment/myapp-api")
	assert.Contains(t, out, "sleep lane emp-jdoe in acme-shop-customer-test: 1 changed, 0 unchanged")
}

func TestWakeRestoresTheLane(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("kubectl get deployments,statefulsets -n acme-shop-customer-test -o json", sleepingLaneJSON)

	out, err := runCLI(t, "wake", "--config", writeLanesYAML(t, ""))
	require.NoError(t, err)

	calls := strings.Join(s.joined(), "\n")
	assert.Contains(t, calls,
		`kubectl patch deployment/myapp-api -n acme-shop-customer-test --subresource=scale --type=merge -p {"spec":{"replicas":2}} --field-manager=gemaal`)
	assert.Contains(t, calls, "kubectl annotate deployment/myapp-api -n acme-shop-customer-test gemaal.io/replicas-before-sleep- --field-manager=gemaal")
	assert.NotContains(t, calls, "myapp-api-jane -n", "another lane's workload is never written")
	assert.Contains(t, out, "woke deployment/myapp-api")
}

func TestSleepWithNothingToSleepSaysSo(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")
	stubTheRunner(t).on("kubectl get deployments,statefulsets", `{"items":[]}`)

	out, err := runCLI(t, "sleep", "--config", writeLanesYAML(t, ""))
	require.NoError(t, err)
	assert.Contains(t, out, "nothing of lane emp-jdoe in namespace acme-shop-customer-test")
}

func TestSleepTakesLaneAndNamespaceFlags(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)
	s.on("kubectl get deployments,statefulsets -n other-test -o json", runningLaneJSON)

	// No identity needed: the lane and the namespace are explicit.
	_, err := runCLI(t, "sleep", "--lane", "emp-jdoe", "-n", "other-test", "--config", filepath.Join(t.TempDir(), "none.yaml"))
	require.NoError(t, err)
	assert.Contains(t, strings.Join(s.joined(), "\n"), "kubectl annotate deployment/myapp-api -n other-test")

	_, err = runCLI(t, "sleep", "--lane", "jdoe", "-n", "other-test", "--config", filepath.Join(t.TempDir(), "none.yaml"))
	require.ErrorContains(t, err, "lane")
}

func TestLaneInstallWakesFirstAndForcesConflictsOnHelm4(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("helm version", "v4.3.0")
	s.on("kubectl get deployments,statefulsets -n acme-shop-customer-test -o json", sleepingLaneJSON)

	out, err := runCLI(t, "install", "--config", writeLanesYAML(t, ""), "--app", "myapp", "--chart", "app.tgz")
	require.NoError(t, err)

	calls := s.joined()
	wake, helm := indexWith(calls, "--subresource=scale"), indexWith(calls, "helm upgrade --install")

	require.GreaterOrEqual(t, wake, 0)
	require.GreaterOrEqual(t, helm, 0)
	assert.Less(t, wake, helm, "the sleeping lane wakes BEFORE helm upgrades it")
	assert.Contains(t, calls[helm], "helm upgrade --install myapp-emp-jdoe app.tgz --namespace acme-shop-customer-test")
	assert.Contains(t, calls[helm], "--force-conflicts")
	assert.Contains(t, out, "woke lane emp-jdoe: deployment/myapp-api")
	assert.Contains(t, out, "installed acme-shop-customer-test/myapp-emp-jdoe")
}

func TestLaneInstallOnHelm3AddsNoFlag(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("helm version", "v3.18.4")
	s.on("kubectl get deployments,statefulsets", `{"items":[]}`)

	_, err := runCLI(t, "install", "--config", writeLanesYAML(t, ""), "--app", "myapp", "--chart", "app.tgz")
	require.NoError(t, err)

	calls := s.joined()
	helm := indexWith(calls, "helm upgrade --install")
	require.GreaterOrEqual(t, helm, 0)
	assert.NotContains(t, calls[helm], "--force-conflicts")
}

func TestCILaneInstallSkipsTheWake(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "ci@example.com")
	t.Setenv(harness.EnvCIRunID, "424242")

	s := stubTheRunner(t)
	s.on("helm version", "v4.3.0")

	_, err := runCLI(t, "install", "--config", writeLanesYAML(t, ""), "--app", "myapp", "--chart", "app.tgz")
	require.NoError(t, err)

	calls := strings.Join(s.joined(), "\n")
	assert.NotContains(t, calls, "kubectl get deployments", "a CI lane never sleeps: nothing to wake")
	assert.Contains(t, calls, "helm upgrade --install myapp-ci-424242 app.tgz --namespace acme-shop-customer-test")
}

func TestLaneInstallRingNamesAreLaneDerived(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("kubectl get deployments,statefulsets", `{"items":[]}`)

	_, err := runCLI(t, "install", "--config", writeLanesYAML(t, ""), "--app", "myapp",
		"--chart", "app.tgz", "--infra-chart", "infra.tgz", "--db-chart", "db.tgz")
	require.NoError(t, err)

	var releases []string

	for _, c := range s.joined() {
		if strings.HasPrefix(c, "helm upgrade --install") {
			releases = append(releases, strings.Fields(c)[3])
		}
	}

	assert.Equal(t, []string{"myapp-emp-jdoe-db", "myapp-emp-jdoe-infra", "myapp-emp-jdoe"}, releases)
}

func TestInstallWithoutLaneModeIsUnchanged(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "--config", writeGemaalYAML(t), "--app", "myapp", "--chart", "app.tgz")
	require.NoError(t, err)

	calls := strings.Join(s.joined(), "\n")
	assert.Contains(t, calls, "helm upgrade --install myapp app.tgz --namespace emp-jdoe")
	assert.NotContains(t, calls, "--force-conflicts")
	assert.NotContains(t, calls, "helm version")
	assert.NotContains(t, calls, "kubectl get deployments")
}

func indexWith(calls []string, sub string) int {
	for i, c := range calls {
		if strings.Contains(c, sub) {
			return i
		}
	}

	return -1
}
