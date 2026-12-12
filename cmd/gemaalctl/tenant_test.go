package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/truvity/gemaal/pkg/harness"
	"github.com/truvity/gemaal/pkg/identity"
)

// cliStubRunner records helm/kubectl argv instead of executing. Rules
// script the stdout of matched commands (prefix of the space-joined
// argv); unmatched commands succeed with empty output.
type cliStubRunner struct {
	calls [][]string
	rules map[string]string
	errs  map[string]error
}

// failOn makes commands whose argv starts with prefix fail with err.
func (s *cliStubRunner) failOn(prefix string, err error) {
	if s.errs == nil {
		s.errs = map[string]error{}
	}

	s.errs[prefix] = err
}

// on scripts the output for commands whose argv starts with prefix.
func (s *cliStubRunner) on(prefix, out string) {
	if s.rules == nil {
		s.rules = map[string]string{}
	}

	s.rules[prefix] = out
}

func (s *cliStubRunner) Run(_ context.Context, argv ...string) error {
	s.calls = append(s.calls, argv)

	joined := strings.Join(argv, " ")
	for prefix, err := range s.errs {
		if strings.HasPrefix(joined, prefix) {
			return err
		}
	}

	return nil
}

func (s *cliStubRunner) Output(_ context.Context, argv ...string) (string, error) {
	s.calls = append(s.calls, argv)

	joined := strings.Join(argv, " ")

	for prefix, err := range s.errs {
		if strings.HasPrefix(joined, prefix) {
			return "", err
		}
	}

	for prefix, out := range s.rules {
		if strings.HasPrefix(joined, prefix) {
			return out, nil
		}
	}

	return "", nil
}

func (s *cliStubRunner) joined() []string {
	out := make([]string, len(s.calls))
	for i, c := range s.calls {
		out[i] = strings.Join(c, " ")
	}

	return out
}

// stubTheRunner swaps the CLI's executor for the test's lifetime.
func stubTheRunner(t *testing.T) *cliStubRunner {
	t.Helper()

	s := &cliStubRunner{}
	prev := newRunner
	newRunner = func() harness.Runner { return s }

	t.Cleanup(func() { newRunner = prev })

	return s
}

// clearTenantEnv neutralizes the resolution environment — including the
// CI variables a real runner sets.
func clearTenantEnv(t *testing.T) {
	t.Helper()

	for _, k := range []string{
		harness.EnvNamespace, harness.EnvRelease, harness.EnvKubecontext,
		harness.EnvCIRunNumber, harness.EnvCIRunAttempt, harness.EnvCIRunID, identity.EnvEmail,
		harness.EnvLane, harness.EnvLanes, harness.EnvTestNamespace,
	} {
		t.Setenv(k, "")
	}
}

// writeGemaalYAML writes a config with an identity map and cluster
// values, returning its path.
func writeGemaalYAML(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "gemaal.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
clusters:
  devel@oidc:
    values:
      region: eu-central-1
identity:
  emails:
    j.doe@example.com: jdoe
`), 0o600))

	return path
}

func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()

	var out bytes.Buffer

	cmd := newCommand()
	cmd.Writer = &out

	err := cmd.Run(context.Background(), append([]string{"gemaalctl"}, args...))

	return out.String(), err
}

func TestHelpListsTenantCommands(t *testing.T) {
	out, err := runCLI(t, "--help")
	require.NoError(t, err)

	for _, name := range []string{"whoami", "install", "uninstall", "sleep", "wake"} {
		assert.Contains(t, out, name)
	}
}

func TestWhoamiResolvesTheFullChain(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	stubTheRunner(t)

	out, err := runCLI(t, "whoami", "--config", writeGemaalYAML(t), "--app", "myapp")
	require.NoError(t, err)

	assert.Contains(t, out, "evidence:  env: j.doe@example.com")
	assert.Contains(t, out, "email:     j.doe@example.com (env)")
	assert.Contains(t, out, "slug:      jdoe")
	assert.Contains(t, out, "namespace: emp-jdoe")
	assert.Contains(t, out, "tier:      employee")
	assert.Contains(t, out, "release:   myapp")
}

// writeGemaalYAMLNoIdentity writes a config WITHOUT an identity map —
// the shape of a repo that commits no people data (bar#488).
func writeGemaalYAMLNoIdentity(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "gemaal.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
clusters:
  devel@oidc:
    values:
      region: eu-central-1
`), 0o600))

	return path
}

const whoamiGroupsJSON = `{"status":{"userInfo":{"username":"j.doe@example.com",` +
	`"groups":["system:authenticated","emp:jdoe"]}}}`

func TestWhoamiResolvesWithoutAnIdentityMap(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("kubectl --context devel@oidc auth whoami", whoamiGroupsJSON)

	out, err := runCLI(t, "whoami", "--config", writeGemaalYAMLNoIdentity(t), "-c", "devel@oidc", "--app", "myapp")
	require.NoError(t, err)

	assert.Contains(t, out, "slug:      jdoe", "the interim kubectl-groups resolver serves when no identity map is committed")
	assert.Contains(t, out, "namespace: emp-jdoe")
	assert.Contains(t, out, "tier:      employee")
	assert.Contains(t, out, "release:   myapp")
}

func TestInstallResolvesWithoutAnIdentityMap(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("kubectl --context devel@oidc auth whoami", whoamiGroupsJSON)

	_, err := runCLI(t, "install",
		"--config", writeGemaalYAMLNoIdentity(t),
		"-c", "devel@oidc",
		"--app", "myapp",
		"--chart", "app.tgz",
	)
	require.NoError(t, err)

	installs := 0

	for _, call := range s.joined() {
		if strings.HasPrefix(call, "helm upgrade --install") {
			installs++

			assert.Contains(t, call, "--namespace emp-jdoe",
				"the tenant namespace must come from the caller's own emp:{slug} token group")
		}
	}

	assert.Equal(t, 1, installs)
}

func TestWhoamiPrintsHalvesIndependently(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "nobody@example.com")

	// Mapped nowhere and no app: slug, namespace and release all fail —
	// and whoami still reports each one instead of dying on the first.
	out, err := runCLI(t, "whoami", "--config", writeGemaalYAML(t))
	require.NoError(t, err)

	assert.Contains(t, out, "email:     nobody@example.com (env)")
	assert.Contains(t, out, "slug:      (unresolved")
	assert.Contains(t, out, "namespace: (unresolved")
	assert.Contains(t, out, "release:   (unresolved")
}

func TestInstallStampsLabelsAndClusterValues(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	out, err := runCLI(t, "install",
		"--config", writeGemaalYAML(t),
		"-c", "devel@oidc",
		"-n", "emp-jdoe", "-r", "myapp",
		"--chart", "app.tgz",
		"--ttl", "24h",
		"--execution-id", "x1",
		"-f", "extra.yaml",
	)
	require.NoError(t, err)
	assert.Contains(t, out, "installed emp-jdoe/myapp")

	require.Len(t, s.calls, 1)
	call := s.joined()[0]
	assert.Contains(t, call, "helm upgrade --install myapp app.tgz --namespace emp-jdoe")
	assert.Contains(t, call, "--kube-context devel@oidc")
	assert.Contains(t, call, "--labels gemaal.io/ttl=24h,gemaal.io/execution-id=x1")

	// The cluster values ride first so the caller's -f can override them.
	values := valuesArgs(s.calls[0])
	require.Len(t, values, 2)
	assert.Contains(t, values[0], "gemaal-values-")
	assert.Equal(t, "extra.yaml", values[1])
}

func TestInstallDerivesAnExecutionID(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp", "--chart", "app.tgz")
	require.NoError(t, err)

	require.Len(t, s.calls, 1)
	assert.Contains(t, s.joined()[0], "gemaal.io/execution-id=local-",
		"an unnamed execution still gets a distinct id — re-run filtering depends on it")
}

func TestInstallPairInstallsInfraFirst(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "install",
		"-n", "emp-jdoe", "-r", "myapp",
		"--chart", "app.tgz", "--infra-chart", "infra.tgz",
	)
	require.NoError(t, err)

	require.Len(t, s.calls, 2)
	assert.Contains(t, s.joined()[0], "--install myapp-infra infra.tgz")
	assert.Contains(t, s.joined()[1], "--install myapp app.tgz")
}

func TestInstallWithDBChartInstallsTheDatabaseFirst(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "install",
		"-n", "emp-jdoe", "-r", "myapp",
		"--chart", "app.tgz", "--infra-chart", "infra.tgz",
		"--db-chart", "db.tgz", "--db-values", "db.yaml", "--db-set", "slot.lane=emp-jdoex",
		"-f", "app.yaml",
	)
	require.NoError(t, err)

	require.Len(t, s.calls, 3)
	calls := s.joined()
	assert.Contains(t, calls[0], "--install myapp-db db.tgz")
	assert.Contains(t, calls[0], "--values db.yaml")
	assert.Contains(t, calls[0], "--set slot.lane=emp-jdoex")
	assert.NotContains(t, calls[0], "app.yaml", "the application's values never reach the database chart")
	assert.Contains(t, calls[1], "--install myapp-infra infra.tgz")
	assert.Contains(t, calls[2], "--install myapp app.tgz")
}

func TestUninstallRemovesTheRingInReverse(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	out, err := runCLI(t, "uninstall", "-n", "emp-jdoe", "-r", "myapp")
	require.NoError(t, err)
	assert.Contains(t, out, "uninstalled emp-jdoe/myapp")

	require.Len(t, s.calls, 3)
	assert.Contains(t, s.joined()[0], "helm uninstall myapp --namespace emp-jdoe")
	assert.Contains(t, s.joined()[1], "helm uninstall myapp-infra --namespace emp-jdoe")
	assert.Contains(t, s.joined()[2], "helm uninstall myapp-db --namespace emp-jdoe")

	for _, call := range s.joined() {
		assert.Contains(t, call, "--ignore-not-found")
	}
}

func TestUninstallInLaneModeRemovesTheWholeLane(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("kubectl get secrets -n acme-shop-customer-test", releaseSecretTable(
		"atoom-emp-jdoe-db", "myapp-emp-jdoe-db", "myapp-emp-jdoe-infra", "myapp-emp-jdoe",
		"myapp-emp-jane", "myapp-emp-jane-db", "us-emp-jdoe-atoom-db", "wallet"))

	out, err := runCLI(t, "uninstall", "--config", writeLanesYAML(t, ""), "--app", "myapp")
	require.NoError(t, err)

	var removed []string

	for _, c := range s.joined() {
		if strings.HasPrefix(c, "helm uninstall") {
			assert.Contains(t, c, "--namespace acme-shop-customer-test")
			removed = append(removed, strings.Fields(c)[2])
		}
	}

	assert.Equal(t, []string{"myapp-emp-jdoe", "myapp-emp-jdoe-infra", "atoom-emp-jdoe-db", "myapp-emp-jdoe-db"}, removed,
		"apps, infra, then every database; another lane's and standing releases stay")
	assert.Contains(t, out, "uninstalled acme-shop-customer-test/atoom-emp-jdoe-db")
	assert.Contains(t, out, "acme-shop-customer-test/us-emp-jdoe-atoom-db: not attributed, kept")
	assert.NotContains(t, out, "jane")
}

func TestUninstallInLaneModeStopsAtAFailureAndSaysSoWhenThereIsNothing(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("kubectl get secrets", releaseSecretTable("myapp-emp-jdoe", "myapp-emp-jdoe-infra", "myapp-emp-jdoe-db"))
	s.failOn("helm uninstall myapp-emp-jdoe --namespace", errors.New("boom"))

	_, err := runCLI(t, "uninstall", "--config", writeLanesYAML(t, ""), "--app", "myapp")
	require.ErrorContains(t, err, "boom")
	require.ErrorContains(t, err, "later releases kept: myapp-emp-jdoe-infra, myapp-emp-jdoe-db")

	s = stubTheRunner(t)
	s.on("kubectl get secrets", releaseSecretTable("wallet"))

	out, err := runCLI(t, "uninstall", "--config", writeLanesYAML(t, ""), "--app", "myapp")
	require.NoError(t, err)
	assert.Contains(t, out, "nothing of lane emp-jdoe in namespace acme-shop-customer-test")
	assert.Equal(t, -1, indexWith(s.joined(), "helm uninstall"))
}

func TestInstallRequiresAChart(t *testing.T) {
	clearTenantEnv(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "chart")
}

func TestInstallBadKeepUntil(t *testing.T) {
	clearTenantEnv(t)

	stubTheRunner(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp", "--chart", "app.tgz", "--keep-until", "tomorrow")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--keep-until")
}

// valuesArgs extracts every --values argument from an argv.
func valuesArgs(argv []string) []string {
	var out []string

	for i, a := range argv {
		if a == "--values" && i+1 < len(argv) {
			out = append(out, argv[i+1])
		}
	}

	return out
}

// releaseValueArgs returns, for the helm install of one release, its
// --values and --set arguments in order ("--values f", "--set k=v").
func releaseValueArgs(t *testing.T, s *cliStubRunner, release string) []string {
	t.Helper()

	for _, argv := range s.calls {
		if len(argv) > 3 && argv[0] == "helm" && argv[1] == "upgrade" && argv[3] == release {
			var out []string

			for i, a := range argv {
				if (a == "--values" || a == "--set") && i+1 < len(argv) {
					out = append(out, a+" "+argv[i+1])
				}
			}

			return out
		}
	}

	t.Fatalf("no helm install of %s in %v", release, s.joined())

	return nil
}

func TestInstallPerReleaseValuesReachOnlyTheirRelease(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp",
		"--chart", "app.tgz", "--infra-chart", "infra.tgz",
		"-f", "shared.yaml", "--set", "shared=1",
		"--infra-values", "infra.yaml", "--infra-set", "infra=1",
		"--app-values", "app.yaml", "--app-set", "app=1",
	)
	require.NoError(t, err)

	assert.Equal(t, []string{"--values shared.yaml", "--values infra.yaml", "--set shared=1", "--set infra=1"},
		releaseValueArgs(t, s, "myapp-infra"), "shared reaches infra, then its own; no app keys")
	assert.Equal(t, []string{"--values shared.yaml", "--values app.yaml", "--set shared=1", "--set app=1"},
		releaseValueArgs(t, s, "myapp"), "shared reaches the app, then its own; no infra keys")
}

func TestInstallClusterValuesComeBeforeSharedAndOwnValues(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "--config", writeGemaalYAML(t), "-c", "devel@oidc", "-n", "emp-jdoe", "-r", "myapp",
		"--chart", "app.tgz", "--infra-chart", "infra.tgz",
		"-f", "shared.yaml", "--infra-values", "infra.yaml", "--app-values", "app.yaml")
	require.NoError(t, err)

	infra, app := releaseValueArgs(t, s, "myapp-infra"), releaseValueArgs(t, s, "myapp")

	require.Len(t, infra, 3)
	require.Len(t, app, 3)
	assert.Contains(t, infra[0], "gemaal-values-")
	assert.Contains(t, app[0], "gemaal-values-")
	assert.Equal(t, []string{"--values shared.yaml", "--values infra.yaml"}, infra[1:])
	assert.Equal(t, []string{"--values shared.yaml", "--values app.yaml"}, app[1:])
}

func TestInstallWithoutInfraChartAppValuesApplyToTheSingleRelease(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp", "--chart", "app.tgz",
		"-f", "shared.yaml", "--set", "shared=1", "--app-values", "app.yaml", "--app-set", "app=1")
	require.NoError(t, err)

	assert.Equal(t, []string{"--values shared.yaml", "--values app.yaml", "--set shared=1", "--set app=1"},
		releaseValueArgs(t, s, "myapp"))
}

func TestInstallWithoutPerReleaseFlagsIsUnchanged(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp",
		"--chart", "app.tgz", "--infra-chart", "infra.tgz", "-f", "a.yaml", "-f", "b.yaml", "--set", "k=v")
	require.NoError(t, err)

	want := []string{"--values a.yaml", "--values b.yaml", "--set k=v"}
	assert.Equal(t, want, releaseValueArgs(t, s, "myapp-infra"))
	assert.Equal(t, want, releaseValueArgs(t, s, "myapp"))
}

func TestInstallInfraValuesWithoutInfraChartIsRefused(t *testing.T) {
	clearTenantEnv(t)

	for _, flag := range []string{"--infra-values", "--infra-set"} {
		s := stubTheRunner(t)

		_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp", "--chart", "app.tgz", flag, "x")
		require.ErrorContains(t, err, flag+" needs --infra-chart")
		assert.Empty(t, s.calls, "refused before helm runs")
	}
}

// versionOf returns the --version of the helm install of one release, ""
// when it carries none.
func versionOf(t *testing.T, s *cliStubRunner, release string) string {
	t.Helper()

	for _, argv := range s.calls {
		if len(argv) > 3 && argv[0] == "helm" && argv[1] == "upgrade" && argv[3] == release {
			for i, a := range argv {
				if a == "--version" && i+1 < len(argv) {
					return argv[i+1]
				}
			}

			return ""
		}
	}

	t.Fatalf("no helm install of %s in %v", release, s.joined())

	return ""
}

func TestInstallVersionPinsAppAndDefaultsInfra(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp",
		"--chart", "oci://charts.example/app", "--infra-chart", "oci://charts.example/infra",
		"--db-chart", "oci://charts.example/db", "--db-version", "9.9.9", "--version", "1.2.3")
	require.NoError(t, err)

	assert.Equal(t, "1.2.3", versionOf(t, s, "myapp"))
	assert.Equal(t, "1.2.3", versionOf(t, s, "myapp-infra"), "--infra-version defaults to --version")
	assert.Equal(t, "9.9.9", versionOf(t, s, "myapp-db"), "--db-version is its own")
}

func TestInstallInfraVersionOverridesOnlyInfra(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp",
		"--chart", "oci://charts.example/app", "--infra-chart", "oci://charts.example/infra",
		"--version", "1.2.3", "--infra-version", "0.9.0")
	require.NoError(t, err)

	assert.Equal(t, "1.2.3", versionOf(t, s, "myapp"))
	assert.Equal(t, "0.9.0", versionOf(t, s, "myapp-infra"))
}

func TestInstallWithoutVersionsPassesNone(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp", "--chart", "app.tgz", "--infra-chart", "infra.tgz")
	require.NoError(t, err)

	for _, call := range s.joined() {
		assert.NotContains(t, call, "--version")
	}
}

func TestInstallSingleReleaseVersion(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp", "--chart", "oci://charts.example/app", "--version", "2.0.0")
	require.NoError(t, err)

	assert.Equal(t, "2.0.0", versionOf(t, s, "myapp"))
}

func TestInstallInfraVersionWithoutInfraChartIsRefused(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp", "--chart", "app.tgz", "--infra-version", "1.0.0")
	require.ErrorContains(t, err, "--infra-version needs --infra-chart")
	assert.Empty(t, s.calls)
}

func writeAppYAML(t *testing.T, app string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "gemaal.yaml")
	require.NoError(t, os.WriteFile(path, []byte("app: "+app+"\n"), 0o600))

	return path
}

func TestAppKeyOfGemaalYAMLIsTheDefaultApp(t *testing.T) {
	clearTenantEnv(t)
	// A static email: the identity chain must not reach for aws or kubectl.
	t.Setenv(identity.EnvEmail, "j.doe@example.com")
	stubTheRunner(t)
	t.Setenv("GEMAAL_APP", "")

	out, err := runCLI(t, "whoami", "--config", writeAppYAML(t, "fromconfig"), "-n", "emp-jdoe")
	require.NoError(t, err)
	assert.Contains(t, out, "release:   fromconfig")
}

func TestAppPrecedenceFlagThenEnvThenConfig(t *testing.T) {
	clearTenantEnv(t)
	// A static email: the identity chain must not reach for aws or kubectl.
	t.Setenv(identity.EnvEmail, "j.doe@example.com")
	stubTheRunner(t)

	cfg := writeAppYAML(t, "fromconfig")

	t.Setenv("GEMAAL_APP", "fromenv")

	out, err := runCLI(t, "whoami", "--config", cfg, "-n", "emp-jdoe")
	require.NoError(t, err)
	assert.Contains(t, out, "release:   fromenv", "GEMAAL_APP beats gemaal.yaml")

	out, err = runCLI(t, "whoami", "--config", cfg, "-n", "emp-jdoe", "--app", "fromflag")
	require.NoError(t, err)
	assert.Contains(t, out, "release:   fromflag", "--app beats GEMAAL_APP and gemaal.yaml")
}

func TestAppKeyServesInstall(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv("GEMAAL_APP", "")

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "--config", writeAppYAML(t, "fromconfig"), "-n", "emp-jdoe", "--chart", "app.tgz")
	require.NoError(t, err)
	require.Len(t, s.calls, 1)
	assert.Contains(t, s.joined()[0], "--install fromconfig app.tgz")
}

func TestBadAppKeyIsRefused(t *testing.T) {
	clearTenantEnv(t)
	stubTheRunner(t)

	_, err := runCLI(t, "whoami", "--config", writeAppYAML(t, "Bad_App"), "-n", "emp-jdoe")
	require.ErrorContains(t, err, "app:")
	require.ErrorContains(t, err, "Bad_App")
}

// timeoutsOf returns the --timeout of every helm call in the recording
// whose verb is one of verbs, in order.
func timeoutsOf(s *cliStubRunner, verbs ...string) []string {
	var out []string

	for _, argv := range s.calls {
		if len(argv) < 2 || argv[0] != "helm" || !slices.Contains(verbs, argv[1]) {
			continue
		}

		got := "(none)"

		for i, a := range argv {
			if a == "--timeout" && i+1 < len(argv) {
				got = argv[i+1]
			}
		}

		out = append(out, got)
	}

	return out
}

func TestInstallWithoutTimeoutKeepsTheDefault(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv("GEMAAL_TIMEOUT", "")

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp",
		"--chart", "app.tgz", "--infra-chart", "infra.tgz", "--db-chart", "db.tgz")
	require.NoError(t, err)

	assert.Equal(t, []string{"10m0s", "10m0s", "10m0s"}, timeoutsOf(s, "upgrade"))
}

func TestInstallTimeoutReachesEveryRelease(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp",
		"--chart", "app.tgz", "--infra-chart", "infra.tgz", "--db-chart", "db.tgz", "--timeout", "15m")
	require.NoError(t, err)

	assert.Equal(t, []string{"15m0s", "15m0s", "15m0s"}, timeoutsOf(s, "upgrade"), "db, infra and app")
}

func TestInstallTimeoutFromTheEnvironmentAndFlagWins(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv("GEMAAL_TIMEOUT", "20m")

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp", "--chart", "app.tgz")
	require.NoError(t, err)
	assert.Equal(t, []string{"20m0s"}, timeoutsOf(s, "upgrade"), "GEMAAL_TIMEOUT sets it")

	s = stubTheRunner(t)

	_, err = runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp", "--chart", "app.tgz", "--timeout", "3m")
	require.NoError(t, err)
	assert.Equal(t, []string{"3m0s"}, timeoutsOf(s, "upgrade"), "--timeout beats the environment")
}

func TestTimeoutZeroKeepsTheDefault(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp", "--chart", "app.tgz", "--timeout", "0")
	require.NoError(t, err)
	assert.Equal(t, []string{"10m0s"}, timeoutsOf(s, "upgrade"))
}

func TestNegativeTimeoutIsRefusedBeforeAnyHelmCall(t *testing.T) {
	clearTenantEnv(t)

	for _, args := range [][]string{
		{"install", "-n", "emp-jdoe", "-r", "myapp", "--chart", "app.tgz"},
		{"install", "-n", "emp-jdoe", "-r", "myapp", "--chart", "app.tgz", "--infra-chart", "infra.tgz"},
		{"uninstall", "-n", "emp-jdoe", "-r", "myapp"},
		{"decommission", "-n", "emp-jdoe", "-r", "myapp"},
	} {
		s := stubTheRunner(t)

		_, err := runCLI(t, append(args, "--timeout=-1m")...)
		require.ErrorContains(t, err, "--timeout", args[0])
		require.ErrorContains(t, err, "negative", args[0])
		assert.Empty(t, s.calls, "%s: refused before any helm or kubectl call", args[0])
	}
}

func TestUninstallTimeoutReachesEveryRelease(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "uninstall", "-n", "emp-jdoe", "-r", "myapp", "--timeout", "7m")
	require.NoError(t, err)
	assert.Equal(t, []string{"7m0s", "7m0s", "7m0s"}, timeoutsOf(s, "uninstall"))
}
