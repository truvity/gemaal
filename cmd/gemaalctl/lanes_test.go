package main

import (
	"os"
	"path/filepath"
	"regexp"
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

// quietCluster scripts the reads a lane operation makes that these tests
// have no opinion on: no CNPG Clusters, no release Secrets.
func quietCluster(s *cliStubRunner) {
	s.on("kubectl get clusters.postgresql.cnpg.io", `{"items":[]}`)
	s.on("kubectl get secrets", "")
}

// releaseSecretTable is what `kubectl get secrets --show-labels
// --no-headers` prints for the given helm releases.
func releaseSecretTable(releases ...string) string {
	var b strings.Builder
	for _, r := range releases {
		b.WriteString("sh.helm.release.v1." + r + ".v1 helm.sh/release.v1 1 5m name=" + r + ",owner=helm,version=1\n")
	}

	return b.String()
}

func TestWhoamiShowsTheLane(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")
	stubTheRunner(t)

	out, err := runCLI(t, "whoami", "--config", writeLanesYAML(t, ""), "--app", "myapp")
	require.NoError(t, err)

	assert.Contains(t, out, "namespace: acme-shop-customer-test  (source: config testNamespace)")
	assert.Contains(t, out, "lane:      emp-jdoe  (source: derived: identity slug)")
	assert.Contains(t, out, "tier:      employee", "a -test namespace takes its tier from the lane")
	assert.Contains(t, out, "release:   myapp-emp-jdoe  (source: derived: <app>-<lane>)")
}

func TestWhoamiNamesTheSourceOfAnExplicitValueAndRefusesOffLaneOnes(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")
	t.Setenv(harness.EnvRelease, "myapp-emp-jdoe")
	stubTheRunner(t)

	out, err := runCLI(t, "whoami", "--config", writeLanesYAML(t, ""), "--app", "myapp")
	require.NoError(t, err)
	assert.Contains(t, out, "release:   myapp-emp-jdoe  (source: env GEMAAL_RELEASE)")

	// An explicit release of another lane is refused, and whoami says so.
	t.Setenv(harness.EnvRelease, "myapp-emp-jane")

	out, err = runCLI(t, "whoami", "--config", writeLanesYAML(t, ""), "--app", "myapp")
	require.NoError(t, err)
	assert.Contains(t, out, `release:   (unresolved: lane mode: release "myapp-emp-jane" (env GEMAAL_RELEASE) is not a release of lane "emp-jdoe"`)

	t.Setenv(harness.EnvRelease, "")

	out, err = runCLI(t, "whoami", "--config", writeLanesYAML(t, ""), "--app", "myapp", "-n", "elsewhere")
	require.NoError(t, err)
	assert.Contains(t, out, `namespace: (unresolved: lane mode: namespace "elsewhere" (flag) is not the installation's test namespace`)
}

func TestLanesFalseSwitchesACommittedLanesTrueOff(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")
	stubTheRunner(t)

	out, err := runCLI(t, "whoami", "--config", writeLanesYAML(t, ""), "--app", "myapp", "--lanes=false")
	require.NoError(t, err)
	assert.NotContains(t, out, "lane:")
	assert.Contains(t, out, "namespace: emp-jdoe")
	assert.Contains(t, out, "release:   myapp  (source: derived: the application name)")
}

func TestAMalformedLanesEnvDoesNotBreakARepoThatNeverOptedIn(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")
	t.Setenv(harness.EnvLanes, "maybe")
	stubTheRunner(t)

	out, err := runCLI(t, "whoami", "--config", writeGemaalYAML(t), "--app", "myapp")
	require.NoError(t, err)
	assert.Contains(t, out, "release:   myapp")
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
	quietCluster(s)
	s.on("kubectl get secrets", "sh.helm.release.v1.myapp-emp-jdoe.v1 helm.sh/release.v1 1 5m name=myapp-emp-jdoe,owner=helm,version=1\n")

	out, err := runCLI(t, "sleep", "--config", writeLanesYAML(t, ""))
	require.NoError(t, err)

	calls := strings.Join(s.joined(), "\n")
	assert.Contains(t, calls,
		"kubectl annotate deployment/myapp-api -n acme-shop-customer-test gemaal.io/replicas-before-sleep=2 --overwrite --field-manager=gemaal")
	assert.Contains(t, calls,
		`kubectl patch deployment/myapp-api -n acme-shop-customer-test --subresource=scale --type=merge -p {"spec":{"replicas":0}} --field-manager=gemaal`)
	assert.Contains(t, out, "slept deployment/myapp-api")
	assert.Contains(t, out, "sleep lane emp-jdoe in acme-shop-customer-test: 2 changed, 0 unchanged")
}

func TestWakeRestoresTheLane(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("kubectl get deployments,statefulsets -n acme-shop-customer-test -o json", sleepingLaneJSON)
	quietCluster(s)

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
	s := stubTheRunner(t)
	s.on("kubectl get deployments,statefulsets", `{"items":[]}`)
	quietCluster(s)

	out, err := runCLI(t, "sleep", "--config", writeLanesYAML(t, ""))
	require.NoError(t, err)
	assert.Contains(t, out, "nothing of lane emp-jdoe in namespace acme-shop-customer-test")
}

func TestSleepTakesLaneAndNamespaceFlags(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)
	s.on("kubectl get deployments,statefulsets -n other-test -o json", runningLaneJSON)
	quietCluster(s)
	s.on("kubectl get secrets", "sh.helm.release.v1.myapp-emp-jdoe.v1 helm.sh/release.v1 1 5m name=myapp-emp-jdoe,owner=helm,version=1\n")

	none := filepath.Join(t.TempDir(), "none.yaml")

	// No identity needed: the lane and the namespace are explicit.
	_, err := runCLI(t, "sleep", "--lanes", "--lane", "emp-jdoe", "-n", "other-test", "--config", none)
	require.NoError(t, err)
	assert.Contains(t, strings.Join(s.joined(), "\n"), "kubectl annotate deployment/myapp-api -n other-test")

	_, err = runCLI(t, "sleep", "--lanes", "--lane", "jdoe", "-n", "other-test", "--config", none)
	require.ErrorContains(t, err, "lane")
}

func TestSleepAndWakeRefuseWithoutLaneModeAndForNonEmployeeLanes(t *testing.T) {
	clearTenantEnv(t)
	stubTheRunner(t)

	none := filepath.Join(t.TempDir(), "none.yaml")

	for _, verb := range []string{"sleep", "wake"} {
		_, err := runCLI(t, verb, "--lane", "emp-jdoe", "-n", "other-test", "--config", none)
		require.ErrorContains(t, err, "switch lane mode on", verb)

		_, err = runCLI(t, verb, "--lanes", "--lane", "ci-123", "-n", "other-test", "--config", none)
		require.ErrorContains(t, err, "only employee", verb)
	}
}

func TestSleepAndWakeHoldFlags(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("kubectl get deployments,statefulsets", `{"items":[]}`)
	s.on("kubectl get clusters.postgresql.cnpg.io", `{"items":[]}`)
	s.on("kubectl get secrets", "sh.helm.release.v1.myapp-emp-jdoe.v1 helm.sh/release.v1 1 5m name=myapp-emp-jdoe,owner=helm,version=1\n")

	_, err := runCLI(t, "sleep", "--config", writeLanesYAML(t, ""), "--hold", "48h")
	require.NoError(t, err)

	calls := strings.Join(s.joined(), "\n")
	assert.Contains(t, calls, "kubectl label secret sh.helm.release.v1.myapp-emp-jdoe.v1 -n acme-shop-customer-test gemaal.io/keep-until=")
	m := regexp.MustCompile(`gemaal.io/keep-until=(\S+) gemaal.io/sleep-hold=(\S+) `).FindStringSubmatch(calls)
	require.Len(t, m, 3, calls)
	assert.Equal(t, m[1], m[2], "the marker names the value sleep wrote")

	_, err = runCLI(t, "sleep", "--config", writeLanesYAML(t, ""), "--hold=-1h")
	require.ErrorContains(t, err, "must not be negative")

	_, err = runCLI(t, "sleep", "--config", writeLanesYAML(t, ""), "--hold=200h")
	require.ErrorContains(t, err, "longer than")

	_, err = runCLI(t, "sleep", "--config", writeLanesYAML(t, ""), "--hold", "0")
	require.ErrorContains(t, err, "--hold must be > 0 for sleep")
}

func TestLaneInstallWakesFirstAndForcesConflictsOnHelm4(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("helm version", "v4.3.0")
	s.on("kubectl get deployments,statefulsets -n acme-shop-customer-test -o json", sleepingLaneJSON)
	quietCluster(s)

	_, err := runCLI(t, "install", "--config", writeLanesYAML(t, ""), "--app", "myapp", "--chart", "app.tgz")
	require.NoError(t, err)

	calls := s.joined()
	wake, helm := indexWith(calls, "--subresource=scale"), indexWith(calls, "helm upgrade --install")

	require.GreaterOrEqual(t, wake, 0)
	require.GreaterOrEqual(t, helm, 0)
	assert.Less(t, wake, helm, "the sleeping lane wakes BEFORE helm upgrades it")
	assert.Contains(t, calls[helm], "helm upgrade --install myapp-emp-jdoe app.tgz --namespace acme-shop-customer-test")
	assert.Contains(t, calls[helm], "--force-conflicts")
	assert.Contains(t, calls[helm], "--labels gemaal.io/execution-id=emp-jdoe", "the execution id is the lane, exactly")
}

func TestLaneInstallOnHelm3AddsNoFlag(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("helm version", "v3.18.4")
	s.on("kubectl get deployments,statefulsets", `{"items":[]}`)
	quietCluster(s)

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
	assert.Contains(t, calls, "--labels gemaal.io/execution-id=ci-424242", "never r<run>-a<attempt> in lane mode")
}

func TestLaneInstallRingNamesAreLaneDerived(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("kubectl get deployments,statefulsets", `{"items":[]}`)
	quietCluster(s)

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
