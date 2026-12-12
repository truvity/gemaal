package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/truvity/gemaal/pkg/config"
	"github.com/truvity/gemaal/pkg/engine"
	"github.com/truvity/gemaal/pkg/harness"
	"github.com/truvity/gemaal/pkg/identity"
	"github.com/truvity/gemaal/pkg/service"
)

// laneNow is the instant status measures from.
var laneNow = time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

func pinTheClock(t *testing.T) {
	t.Helper()

	prev := now
	now = func() time.Time { return laneNow }

	t.Cleanup(func() { now = prev })
}

// tenantsKeeper is a Housekeeper over a fixed view.
type tenantsKeeper struct {
	emptyKeeper
	view *engine.View
}

func (k tenantsKeeper) View(context.Context) (*engine.View, error) { return k.view, nil }

func startServerWith(t *testing.T, keeper service.Housekeeper) string {
	t.Helper()

	cfg, err := config.Parse([]byte("awsRegion: eu-example-1\ntierLabel: example.com/tier"))
	require.NoError(t, err)

	svc := service.New(service.Deps{Config: cfg, Logger: slog.New(slog.DiscardHandler), Keeper: keeper})

	mux := http.NewServeMux()
	path, handler := svc.Handler()
	mux.Handle(path, handler)

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	return server.URL
}

// laneTenant is the service's state of one tenant of a lane.
func laneTenant(release string, age, ttl time.Duration, keepUntil time.Time) engine.TenantState {
	return engine.TenantState{
		Tenant:       engine.Tenant{Namespace: "acme-shop-customer-test", Release: release},
		Tier:         "test",
		LastActivity: laneNow.Add(-age),
		TTL:          ttl,
		Ledger:       engine.Ledger{KeepUntil: keepUntil},
	}
}

func TestUpIsInstallForALaneAndWakesASleptOne(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("helm version", "v4.3.0")
	s.on("kubectl get deployments,statefulsets -n acme-shop-customer-test -o json", sleepingLaneJSON)
	quietCluster(s)

	out, err := runCLI(t, "up", "--config", writeLanesYAML(t, ""), "--app", "myapp", "--chart", "app.tgz")
	require.NoError(t, err)

	calls := s.joined()
	wake, helm := indexWith(calls, "--subresource=scale"), indexWith(calls, "helm upgrade --install")

	require.GreaterOrEqual(t, wake, 0)
	require.GreaterOrEqual(t, helm, 0)
	assert.Less(t, wake, helm, "a slept lane is woken before helm upgrades it")
	assert.Contains(t, calls[helm], "helm upgrade --install myapp-emp-jdoe app.tgz --namespace acme-shop-customer-test")
	assert.Equal(t, -1, indexWith(calls, "helm uninstall"), "without --fresh nothing is removed")
	assert.Contains(t, out, "installed")
}

func TestUpFreshRemovesTheTenantThenInstallsFromEmpty(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "ci@example.com")
	t.Setenv(harness.EnvCIRunID, "424242")

	s := stubTheRunner(t)
	s.on("helm version", "v4.3.0")
	// The lane holds a second database release next to the ring's own, and
	// the namespace holds another lane's and a bare-lane release.
	s.on("kubectl get secrets", releaseSecretTable(
		"myapp-ci-424242-db", "myapp-ci-424242", "atoom-ci-424242-db", "myapp-ci-424242-infra",
		"myapp-ci-99", "ci-424242"))

	out, err := runCLI(t, "up", "--fresh", "--config", writeLanesYAML(t, ""), "--app", "myapp",
		"--chart", "app.tgz", "--infra-chart", "infra.tgz", "--db-chart", "db.tgz")
	require.NoError(t, err)

	calls := s.joined()

	var removed, installed []string

	lastUninstall, firstInstall := -1, -1

	for i, c := range calls {
		switch {
		case strings.HasPrefix(c, "helm uninstall"):
			removed = append(removed, strings.Fields(c)[2])
			lastUninstall = i
		case strings.HasPrefix(c, "helm upgrade --install"):
			installed = append(installed, strings.Fields(c)[3])

			if firstInstall < 0 {
				firstInstall = i
			}
		}
	}

	assert.Equal(t, []string{"myapp-ci-424242", "myapp-ci-424242-infra", "atoom-ci-424242-db", "myapp-ci-424242-db"}, removed,
		"the whole lane goes, databases last; another lane's release stays")
	assert.Equal(t, []string{"myapp-ci-424242-db", "myapp-ci-424242-infra", "myapp-ci-424242"}, installed)
	assert.Less(t, lastUninstall, firstInstall, "the removal is finished before the install starts")
	assert.Contains(t, calls[lastUninstall], "--namespace acme-shop-customer-test")
	assert.Contains(t, out, "removed acme-shop-customer-test/myapp-ci-424242\n")
	assert.Contains(t, out, "removed acme-shop-customer-test/atoom-ci-424242-db\n")
	assert.Contains(t, out, "acme-shop-customer-test/ci-424242: not attributed, kept")
	assert.NotContains(t, out, "myapp-ci-99")
	assert.Contains(t, out, "installing from empty")
}

func TestUpNeedsLaneModeAndAFailedRemovalStopsTheInstall(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)

	_, err := runCLI(t, "up", "--config", writeGemaalYAML(t), "--app", "myapp", "--chart", "app.tgz")
	require.ErrorContains(t, err, "up acts on a lane")
	assert.Empty(t, s.calls, "nothing ran")

	s.on("kubectl get secrets", releaseSecretTable("myapp-emp-jdoe"))
	s.failOn("helm uninstall", errors.New("boom"))

	_, err = runCLI(t, "up", "--fresh", "--config", writeLanesYAML(t, ""), "--app", "myapp", "--chart", "app.tgz")
	require.ErrorContains(t, err, "boom")
	assert.Equal(t, -1, indexWith(s.joined(), "helm upgrade"), "no install on top of a half-removed tenant")
}

func TestInstallIsUnchangedByUp(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "--fresh", "--config", writeGemaalYAML(t), "--app", "myapp", "--chart", "app.tgz")
	require.Error(t, err, "--fresh belongs to up")

	_, err = runCLI(t, "install", "--config", writeGemaalYAML(t), "--app", "myapp", "--chart", "app.tgz")
	require.NoError(t, err)
	assert.Contains(t, strings.Join(s.joined(), "\n"), "helm upgrade --install myapp app.tgz --namespace emp-jdoe")
}

func TestStatus(t *testing.T) {
	held := laneNow.Add(48 * time.Hour)

	tests := []struct {
		name      string
		workloads string
		databases string
		tenants   []engine.TenantState
		noServer  bool
		want      []string
		wantNot   []string
	}{
		{
			name:      "awake lane: age and TTL left",
			workloads: runningLaneJSON,
			tenants:   []engine.TenantState{laneTenant("myapp-emp-jdoe", 3*time.Hour, 14*time.Hour, time.Time{})},
			want: []string{
				"lane:       emp-jdoe", "namespace:  acme-shop-customer-test", "tier:       employee", "state:      awake",
				"workloads:  1, databases: 0",
				"tenant:     myapp-emp-jdoe", "age:        3h0m0s (since 2026-12-12T09:00:00Z)",
				"ttl:        14h0m0s, 11h0m0s left (until 2026-12-12T23:00:00Z)", "hold until: none",
			},
			wantNot: []string{"pending"},
		},
		{
			name:      "slept lane with a hold",
			workloads: sleepingLaneJSON,
			tenants:   []engine.TenantState{laneTenant("myapp-emp-jdoe", time.Hour, 14*time.Hour, held)},
			want: []string{
				"state:      asleep", "hold until: 2026-12-14T12:00:00Z (in 48h0m0s)", "ttl:        14h0m0s, 13h0m0s left",
			},
		},
		{
			name:      "hibernated database alone is asleep",
			workloads: `{"items":[]}`,
			databases: `{"items":[{"metadata":{"name":"emp-jdoe-pg","annotations":{"cnpg.io/hibernation":"on"}}}]}`,
			tenants:   []engine.TenantState{laneTenant("myapp-emp-jdoe", time.Hour, 14*time.Hour, time.Time{})},
			want:      []string{"state:      asleep", "workloads:  0, databases: 1"},
		},
		{
			name:      "awake with a hold ahead is held",
			workloads: runningLaneJSON,
			tenants:   []engine.TenantState{laneTenant("myapp-emp-jdoe", time.Hour, 14*time.Hour, held)},
			want:      []string{"state:      held", "hold until: 2026-12-14T12:00:00Z (in 48h0m0s)"},
		},
		{
			name:      "an ended hold does not hold",
			workloads: runningLaneJSON,
			tenants:   []engine.TenantState{laneTenant("myapp-emp-jdoe", time.Hour, 14*time.Hour, laneNow.Add(-time.Hour))},
			want:      []string{"state:      awake", "hold until: 2026-12-12T11:00:00Z (ended)"},
		},
		{
			name:      "an expired tenant says so",
			workloads: runningLaneJSON,
			tenants:   []engine.TenantState{laneTenant("myapp-emp-jdoe", 15*time.Hour, 14*time.Hour, time.Time{})},
			want:      []string{"ttl:        14h0m0s, spent 1h0m0s ago", "pending:    teardown (expired)"},
		},
		{
			name:      "a tenant with no TTL is never expired",
			workloads: runningLaneJSON,
			tenants:   []engine.TenantState{laneTenant("myapp-emp-jdoe", time.Hour, 0, time.Time{})},
			want:      []string{"ttl:        none (this tenant is never expired)"},
		},
		{
			name:      "another lane's tenant is not the lane's",
			workloads: `{"items":[]}`,
			tenants:   []engine.TenantState{laneTenant("myapp-emp-jane", time.Hour, 14*time.Hour, time.Time{})},
			want:      []string{"state:      absent", "tenant:     none: the service sees no release of emp-jdoe"},
			wantNot:   []string{"myapp-emp-jane"},
		},
		{
			name:      "two components, two tenant blocks",
			workloads: runningLaneJSON,
			tenants: []engine.TenantState{
				laneTenant("api-emp-jdoe", time.Hour, 14*time.Hour, time.Time{}),
				laneTenant("web-emp-jdoe", 2*time.Hour, 14*time.Hour, time.Time{}),
			},
			want: []string{"tenant:     api-emp-jdoe", "tenant:     web-emp-jdoe"},
		},
		{
			name:      "without a service only the state is shown",
			workloads: sleepingLaneJSON,
			noServer:  true,
			want:      []string{"state:      asleep", "age, ttl, hold: not shown"},
			wantNot:   []string{"hold until"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearTenantEnv(t)
			t.Setenv(identity.EnvEmail, "j.doe@example.com")
			pinTheClock(t)

			s := stubTheRunner(t)
			s.on("kubectl get deployments,statefulsets -n acme-shop-customer-test -o json", tc.workloads)
			s.on("kubectl get clusters.postgresql.cnpg.io", cmpDatabases(tc.databases))

			args := []string{"status", "--config", writeLanesYAML(t, "")}

			if !tc.noServer {
				url := startServerWith(t, tenantsKeeper{view: &engine.View{At: laneNow, Tenants: tc.tenants}})
				args = append(args, "--server", url)
			}

			out, err := runCLI(t, args...)
			require.NoError(t, err)

			for _, w := range tc.want {
				assert.Contains(t, out, w)
			}

			for _, w := range tc.wantNot {
				assert.NotContains(t, out, w)
			}

			// Read-only: status never writes.
			for _, c := range s.joined() {
				assert.True(t, strings.HasPrefix(c, "kubectl get "), "status ran %q", c)
			}
		})
	}
}

func cmpDatabases(s string) string {
	if s == "" {
		return `{"items":[]}`
	}

	return s
}

func TestStatusTakesTheServerFromGemaalYAMLAndNeedsLaneMode(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")
	pinTheClock(t)

	s := stubTheRunner(t)
	s.on("kubectl get deployments,statefulsets", runningLaneJSON)
	quietCluster(s)

	url := startServerWith(t, tenantsKeeper{view: &engine.View{
		At: laneNow, Tenants: []engine.TenantState{laneTenant("myapp-emp-jdoe", time.Hour, 14*time.Hour, time.Time{})},
	}})

	out, err := runCLI(t, "status", "--config", writeLanesYAML(t, "server: "+url+"\n"))
	require.NoError(t, err)
	assert.Contains(t, out, "tenant:     myapp-emp-jdoe")

	_, err = runCLI(t, "status", "--config", writeGemaalYAML(t))
	require.ErrorContains(t, err, "status acts on a lane")
}

func TestStatusReportsAnUnreadableNamespace(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")
	pinTheClock(t)

	s := stubTheRunner(t)
	s.on("kubectl get deployments,statefulsets", runningLaneJSON)
	quietCluster(s)

	url := startServerWith(t, tenantsKeeper{view: &engine.View{
		At:         laneNow,
		Unreadable: []engine.NamespaceProblem{{Namespace: "acme-shop-customer-test", Reason: "helm list timed out"}},
	}})

	out, err := runCLI(t, "status", "--config", writeLanesYAML(t, ""), "--server", url)
	require.NoError(t, err)
	assert.Contains(t, out, "warning:    the service could not read the namespace: helm list timed out")
}

const publishedLanes = `hosts:
  app: '{lane}.shop.example.com'
  admin: '{lane}.admin.shop.example.com'
gate:
  issuer: access.example.com
  audience: devel:shop
  header: X-Gate-Authorization
  anonymous_roles: []
`

func TestURL(t *testing.T) {
	configMap := "kubectl get configmap gemaal-lanes -n acme-shop-customer-test -o jsonpath={.data.lanes\\.yaml}"

	tests := []struct {
		name    string
		args    []string
		env     string
		extra   string // appended to gemaal.yaml
		script  func(*cliStubRunner)
		want    string
		wantErr string
		noRead  bool // the cluster is not asked
	}{
		{
			name:   "explicit domain flag",
			args:   []string{"--installs-domain", "shop.example.com"},
			want:   "https://emp-jdoe.shop.example.com\n",
			noRead: true,
		},
		{
			name:   "domain from the environment",
			env:    "apps.example.org",
			want:   "https://emp-jdoe.apps.example.org\n",
			noRead: true,
		},
		{
			name:   "domain from gemaal.yaml, the flag wins over it",
			extra:  "installsDomain: yaml.example.com\n",
			args:   []string{"--installs-domain", "flag.example.com"},
			want:   "https://emp-jdoe.flag.example.com\n",
			noRead: true,
		},
		{
			name:   "domain from gemaal.yaml",
			extra:  "installsDomain: yaml.example.com\n",
			want:   "https://emp-jdoe.yaml.example.com\n",
			noRead: true,
		},
		{
			name:   "the published hosts, app by default",
			script: func(s *cliStubRunner) { s.on(configMap, publishedLanes) },
			want:   "https://emp-jdoe.shop.example.com\n",
		},
		{
			name:   "a named role",
			args:   []string{"--role", "admin"},
			script: func(s *cliStubRunner) { s.on(configMap, publishedLanes) },
			want:   "https://emp-jdoe.admin.shop.example.com\n",
		},
		{
			name:   "every role",
			args:   []string{"--all"},
			script: func(s *cliStubRunner) { s.on(configMap, publishedLanes) },
			want:   "admin\thttps://emp-jdoe.admin.shop.example.com\napp\thttps://emp-jdoe.shop.example.com\n",
		},
		{
			name:   "the only role when there is no app",
			script: func(s *cliStubRunner) { s.on(configMap, "hosts:\n  web: '{lane}.web.example.com'\n") },
			want:   "https://emp-jdoe.web.example.com\n",
		},
		{
			name: "several roles and no app: name one",
			script: func(s *cliStubRunner) {
				s.on(configMap, "hosts:\n  a: '{lane}.a.example.com'\n  b: '{lane}.b.example.com'\n")
			},
			wantErr: `no host for role "": the installation publishes a, b`,
		},
		{
			name:    "an unknown role",
			args:    []string{"--role", "nope"},
			script:  func(s *cliStubRunner) { s.on(configMap, publishedLanes) },
			wantErr: `no host for role "nope"`,
		},
		{
			name: "no ConfigMap is a named error, never a guessed host",
			script: func(s *cliStubRunner) {
				s.failOn("kubectl get configmap", errors.New(`Error from server (NotFound): configmaps "gemaal-lanes" not found`))
			},
			wantErr: "no ConfigMap gemaal-lanes in namespace acme-shop-customer-test",
		},
		{
			name:    "an empty ConfigMap",
			script:  func(s *cliStubRunner) { s.on(configMap, "") },
			wantErr: "has no lanes.yaml",
		},
		{
			name:    "a host that is not the lane's label under a domain",
			script:  func(s *cliStubRunner) { s.on(configMap, "hosts:\n  app: 'shop.example.com'\n") },
			wantErr: "must be {lane}.<domain>",
		},
		{
			name:    "a bad domain",
			args:    []string{"--installs-domain", "https://shop.example.com"},
			wantErr: "not a plain lowercase DNS name",
			noRead:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearTenantEnv(t)
			t.Setenv(identity.EnvEmail, "j.doe@example.com")
			t.Setenv("GEMAAL_INSTALLS_DOMAIN", tc.env)

			s := stubTheRunner(t)
			if tc.script != nil {
				tc.script(s)
			}

			out, err := runCLI(t, append([]string{"url", "--config", writeLanesYAML(t, tc.extra)}, tc.args...)...)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.want, out)
			}

			if tc.noRead {
				assert.Empty(t, s.calls, "an explicit domain reads nothing from the cluster")
			}
		})
	}
}

func TestURLInCIAndNeedsLaneMode(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv("GEMAAL_INSTALLS_DOMAIN", "")
	t.Setenv(identity.EnvEmail, "ci@example.com")
	t.Setenv(harness.EnvCIRunID, "424242")

	stubTheRunner(t)

	out, err := runCLI(t, "url", "--config", writeLanesYAML(t, ""), "--installs-domain", "shop.example.com")
	require.NoError(t, err)
	assert.Equal(t, "https://ci-424242.shop.example.com\n", out)

	_, err = runCLI(t, "url", "--config", writeGemaalYAML(t), "--installs-domain", "shop.example.com")
	require.ErrorContains(t, err, "url acts on a lane")
}

func TestURLWithAnExplicitLaneNeedsNoIdentity(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv("GEMAAL_INSTALLS_DOMAIN", "")

	stubTheRunner(t)

	none := filepath.Join(t.TempDir(), "none.yaml")

	out, err := runCLI(t, "url", "--lanes", "--lane", "emp-jdoe", "-n", "other-test", "--config", none,
		"--installs-domain", "shop.example.com")
	require.NoError(t, err)
	assert.Equal(t, "https://emp-jdoe.shop.example.com\n", out)

	_, err = runCLI(t, "url", "--lanes", "--lane", "jdoe", "-n", "other-test", "--config", none,
		"--installs-domain", "shop.example.com")
	require.ErrorContains(t, err, "lane")
}

func TestGemaalYAMLRejectsABadInstallsDomain(t *testing.T) {
	clearTenantEnv(t)
	stubTheRunner(t)

	path := filepath.Join(t.TempDir(), "gemaal.yaml")
	require.NoError(t, os.WriteFile(path, []byte("installsDomain: '*.shop.example.com'\n"), 0o600))

	_, err := runCLI(t, "url", "--lanes", "--lane", "emp-jdoe", "-n", "x-test", "--config", path)
	require.ErrorContains(t, err, "installsDomain")
}

func TestHelpListsTheLaneCommands(t *testing.T) {
	out, err := runCLI(t, "--help")
	require.NoError(t, err)

	for _, name := range []string{"up", "status", "url"} {
		assert.Contains(t, out, name)
	}
}

func TestUpPassesPerReleaseValuesToTheirRelease(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("helm version", "v4.3.0")
	s.on("kubectl get deployments,statefulsets -n acme-shop-customer-test -o json", runningLaneJSON)
	quietCluster(s)

	_, err := runCLI(t, "up", "--config", writeLanesYAML(t, ""), "--app", "myapp",
		"--chart", "app.tgz", "--infra-chart", "infra.tgz",
		"-f", "shared.yaml", "--infra-set", "infra=1", "--app-set", "app=1", "--app-values", "app.yaml")
	require.NoError(t, err)

	assert.Equal(t, []string{"--values shared.yaml", "--set infra=1"}, releaseValueArgs(t, s, "myapp-emp-jdoe-infra"))
	assert.Equal(t, []string{"--values shared.yaml", "--values app.yaml", "--set app=1"}, releaseValueArgs(t, s, "myapp-emp-jdoe"))
}

func TestUpFreshRefusesInfraValuesWithoutInfraChartBeforeRemovingAnything(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("helm version", "v4.3.0")
	s.on("kubectl get secrets", releaseSecretTable("myapp-emp-jdoe"))

	_, err := runCLI(t, "up", "--fresh", "--config", writeLanesYAML(t, ""), "--app", "myapp",
		"--chart", "app.tgz", "--infra-set", "x=1")
	require.ErrorContains(t, err, "--infra-set needs --infra-chart")
	assert.Empty(t, s.calls, "the lane is not removed for a flag mistake")
}

func TestUpPassesVersionsToTheirReleases(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("helm version", "v4.3.0")
	s.on("kubectl get deployments,statefulsets -n acme-shop-customer-test -o json", runningLaneJSON)
	quietCluster(s)

	_, err := runCLI(t, "up", "--config", writeLanesYAML(t, ""), "--app", "myapp",
		"--chart", "oci://charts.example/app", "--infra-chart", "oci://charts.example/infra",
		"--version", "1.2.3", "--infra-version", "0.9.0")
	require.NoError(t, err)

	assert.Equal(t, "1.2.3", versionOf(t, s, "myapp-emp-jdoe"))
	assert.Equal(t, "0.9.0", versionOf(t, s, "myapp-emp-jdoe-infra"))
}

func TestUpTimeoutReachesDbInfraAndApp(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("helm version", "v4.3.0")
	s.on("kubectl get deployments,statefulsets -n acme-shop-customer-test -o json", runningLaneJSON)
	quietCluster(s)

	_, err := runCLI(t, "up", "--config", writeLanesYAML(t, ""), "--app", "myapp",
		"--chart", "app.tgz", "--infra-chart", "infra.tgz", "--db-chart", "db.tgz", "--timeout", "15m")
	require.NoError(t, err)

	assert.Equal(t, []string{"15m0s", "15m0s", "15m0s"}, timeoutsOf(s, "upgrade"), "db, infra, app")
}

func TestUpFreshTimeoutReachesTheRemovalAndTheInstall(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("helm version", "v4.3.0")
	s.on("kubectl get deployments,statefulsets -n acme-shop-customer-test -o json", runningLaneJSON)
	s.on("kubectl get clusters.postgresql.cnpg.io", `{"items":[]}`)
	s.on("kubectl get secrets", releaseSecretTable("myapp-emp-jdoe", "myapp-emp-jdoe-infra"))

	_, err := runCLI(t, "up", "--fresh", "--config", writeLanesYAML(t, ""), "--app", "myapp",
		"--chart", "app.tgz", "--infra-chart", "infra.tgz", "--timeout", "15m")
	require.NoError(t, err)

	assert.Equal(t, []string{"15m0s", "15m0s"}, timeoutsOf(s, "uninstall"))
	assert.Equal(t, []string{"15m0s", "15m0s"}, timeoutsOf(s, "upgrade"))
}

func TestUpNegativeTimeoutIsRefusedBeforeFreshRemovesAnything(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("kubectl get secrets", releaseSecretTable("myapp-emp-jdoe"))

	_, err := runCLI(t, "up", "--fresh", "--config", writeLanesYAML(t, ""), "--app", "myapp",
		"--chart", "app.tgz", "--timeout=-5s")
	require.ErrorContains(t, err, "--timeout -5s: must not be negative")
	assert.Empty(t, s.calls)
}
