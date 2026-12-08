package harness

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testNS = "acme-shop-customer-test"

// laneStub scripts the reads of a lane that has nothing to wake, and a
// helm of the given version.
func laneStub(helmVersion string) *stubRunner {
	s := &stubRunner{}
	s.on("helm version", helmVersion, nil)
	s.on("kubectl get deployments,statefulsets", `{"items":[]}`, nil)
	s.on("kubectl get secrets", "", nil)
	s.on("kubectl get --raw", "{}", nil)
	s.on("kubectl get clusters.postgresql.cnpg.io", `{"items":[]}`, nil)

	return s
}

func helmUpgrades(s *stubRunner) []string {
	var out []string

	for _, c := range s.joined() {
		if strings.HasPrefix(c, "helm upgrade") {
			out = append(out, c)
		}
	}

	return out
}

func index(calls []string, sub string) int {
	for i, c := range calls {
		if strings.Contains(c, sub) {
			return i
		}
	}

	return -1
}

func TestInstallIntoAnEmployeeLaneWakesFirstAndForcesConflictsOnHelm4(t *testing.T) {
	s := laneStub("v4.3.0")
	c := &Cluster{Runner: s}

	require.NoError(t, c.Install(context.Background(), testNS,
		Install{Release: "wallet-emp-jdoe", Chart: "chart.tgz", Lane: "emp-jdoe"}))

	calls := s.joined()
	require.Len(t, helmUpgrades(s), 1)
	assert.Contains(t, helmUpgrades(s)[0], "--server-side=true --force-conflicts")
	assert.Less(t, index(calls, "kubectl get deployments,statefulsets"), index(calls, "helm upgrade"), "the lane is looked at before helm runs")
}

func TestInstallWithoutALaneIsUntouched(t *testing.T) {
	s := &stubRunner{}
	c := &Cluster{Runner: s}

	require.NoError(t, c.Install(context.Background(), "emp-jdoe", Install{Release: "myapp", Chart: "chart.tgz"}))

	assert.Equal(t, 1, len(s.calls), "no probe, no wake: exactly the helm call")
	assert.NotContains(t, s.joined()[0], "--force-conflicts")
}

func TestForceConflictsOnlyWhereItIsSafe(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		lane      string
		helm      string
		want      bool
	}{
		{"employee lane, test namespace, helm 4", testNS, "emp-jdoe", "v4.3.0", true},
		{"employee lane in its own personal namespace", "emp-jdoe", "emp-jdoe", "v4.3.0", true},
		{"employee lane, helm 3: the flag does not exist", testNS, "emp-jdoe", "v3.22.2", false},
		{"CI lane: it never sleeps", testNS, "ci-123", "v4.3.0", false},
		{"employee lane in a namespace that is neither", "kube-system", "emp-jdoe", "v4.3.0", false},
		{"employee lane in somebody else's personal namespace", "emp-jane", "emp-jdoe", "v4.3.0", false},
		{"no lane", testNS, "", "v4.3.0", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := laneStub(tt.helm)
			c := &Cluster{Runner: s}

			release := "wallet"
			if tt.lane != "" {
				release += "-" + tt.lane
			}

			require.NoError(t, c.Install(context.Background(), tt.namespace,
				Install{Release: release, Chart: "chart.tgz", Lane: tt.lane}))

			require.Len(t, helmUpgrades(s), 1)
			assert.Equal(t, tt.want, strings.Contains(helmUpgrades(s)[0], "--force-conflicts"))

			if !tt.want {
				// A forcing-free install does not even ask helm its version
				// unless the lane could have used the answer.
				if tt.lane == "" || tt.lane == "ci-123" || tt.namespace == "kube-system" || tt.namespace == "emp-jane" {
					assert.Equal(t, -1, index(s.joined(), "helm version"))
				}
			}
		})
	}
}

func TestACIInstallNeverWakes(t *testing.T) {
	s := laneStub("v4.3.0")

	require.NoError(t, (&Cluster{Runner: s}).Install(context.Background(), testNS,
		Install{Release: "wallet-ci-123", Chart: "chart.tgz", Lane: "ci-123"}))

	assert.Equal(t, -1, index(s.joined(), "kubectl get deployments"))
}

func TestHelmVersionProbeIsAskedOncePerCluster(t *testing.T) {
	s := laneStub("v4.3.0")
	c := &Cluster{Runner: s}

	for i := 0; i < 3; i++ {
		require.NoError(t, c.Install(context.Background(), testNS,
			Install{Release: "wallet-emp-jdoe", Chart: "chart.tgz", Lane: "emp-jdoe"}))
	}

	n := 0

	for _, c := range s.joined() {
		if strings.HasPrefix(c, "helm version") {
			n++
		}
	}

	assert.Equal(t, 1, n)
}

// captureStderr runs fn and returns what it wrote to os.Stderr.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()

	r, w, err := os.Pipe()
	require.NoError(t, err)

	prev := os.Stderr
	os.Stderr = w

	fn()

	os.Stderr = prev

	require.NoError(t, w.Close())

	b, err := io.ReadAll(r)
	require.NoError(t, err)

	return string(b)
}

func TestAFailedHelmVersionProbeWarnsInsteadOfSkippingSilently(t *testing.T) {
	for name, probe := range map[string]struct {
		out string
		err error
	}{
		"command fails":  {"", io.ErrUnexpectedEOF},
		"unreadable out": {"not a version", nil},
	} {
		t.Run(name, func(t *testing.T) {
			s := laneStub("")
			s.on("helm version", probe.out, probe.err)

			var err error

			stderr := captureStderr(t, func() {
				err = (&Cluster{Runner: s}).Install(context.Background(), testNS,
					Install{Release: "wallet-emp-jdoe", Chart: "chart.tgz", Lane: "emp-jdoe"})
			})

			require.NoError(t, err, "the install is still what was asked for")
			assert.Contains(t, stderr, "WARNING: cannot tell whether helm supports --force-conflicts")
			assert.NotContains(t, helmUpgrades(s)[0], "--force-conflicts")
		})
	}
}

func TestHelmSupportsForceConflicts(t *testing.T) {
	for out, want := range map[string]bool{
		"v4.3.0": true, "v4.0.0-rc.1": true, "v3.22.2": false, "v3.13.0+gabc": false, "v10.0.0": true,
	} {
		s := &stubRunner{}
		s.on("helm version", out, nil)

		got, err := (&Cluster{Runner: s}).HelmSupportsForceConflicts(context.Background())
		require.NoError(t, err, out)
		assert.Equal(t, want, got, out)
	}

	for _, out := range []string{"", "garbage"} {
		s := &stubRunner{}
		s.on("helm version", out, nil)

		_, err := (&Cluster{Runner: s}).HelmSupportsForceConflicts(context.Background())
		require.Error(t, err, out)
	}

	s := &stubRunner{}
	s.on("helm version", "v4.3.0", nil)
	_, _ = (&Cluster{Runner: s}).HelmSupportsForceConflicts(context.Background())
	assert.Equal(t, []string{"helm version --template {{.Version}}"}, s.joined())
}

func TestExplicitForceConflictsAndHelmBinary(t *testing.T) {
	s := &stubRunner{}
	c := &Cluster{Runner: s, ForceConflicts: true, HelmBinary: "/opt/helm4/helm"}

	require.NoError(t, c.Install(context.Background(), "anywhere", Install{Release: "r", Chart: "c.tgz"}))
	assert.True(t, strings.HasPrefix(s.joined()[0], "/opt/helm4/helm upgrade --install r c.tgz"))
	assert.Contains(t, s.joined()[0], "--force-conflicts")
}

func TestInstallPairWakesOnceAndStampsTheLaneOnEveryMember(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(EnvCIRunNumber, "7")
	t.Setenv(EnvCIRunAttempt, "2")

	s := laneStub("v4.3.0")
	c := &Cluster{Runner: s}
	tenant := Tenant{Namespace: testNS, Release: "wallet-emp-jsmit", Lane: "emp-jsmit"}

	require.NoError(t, c.InstallPair(context.Background(), tenant,
		Pair{DBChart: "db.tgz", InfraChart: "infra.tgz", AppChart: "app.tgz"}))

	ups := helmUpgrades(s)
	require.Len(t, ups, 3)

	for _, up := range ups {
		assert.Contains(t, up, "gemaal.io/execution-id=emp-jsmit", "exactly the lane, never r7-a2: %s", up)
		assert.NotContains(t, up, "r7-a2")
		assert.Contains(t, up, "--force-conflicts")
	}

	wakes := 0

	for _, call := range s.joined() {
		if strings.HasPrefix(call, "kubectl get deployments,statefulsets") {
			wakes++
		}
	}

	assert.Equal(t, 1, wakes, "one wake for the whole ring")
}

func TestExecutionIDInLaneModeIsExactlyTheLane(t *testing.T) {
	for _, lane := range []string{"ci-123", "emp-jsmit"} {
		s := laneStub("v3.22.2")

		require.NoError(t, (&Cluster{Runner: s}).Install(context.Background(), testNS,
			Install{Release: "wallet-" + lane, Chart: "c.tgz", Lane: lane}))

		assert.Contains(t, helmUpgrades(s)[0], "--labels gemaal.io/execution-id="+lane)
	}

	// A run id that is not the lane is refused, not rewritten.
	s := laneStub("v4.3.0")

	err := (&Cluster{Runner: s}).Install(context.Background(), testNS, Install{
		Release: "wallet-ci-123", Chart: "c.tgz", Lane: "ci-123", Labels: Labels{ExecutionID: "r7-a2"},
	})
	require.ErrorContains(t, err, "execution-id is the lane")
	assert.Empty(t, helmUpgrades(s))

	// Outside lane mode the stamp is the caller's, as before.
	s = &stubRunner{}
	require.NoError(t, (&Cluster{Runner: s}).Install(context.Background(), "emp-jdoe",
		Install{Release: "myapp", Chart: "c.tgz", Labels: Labels{ExecutionID: "r7-a2"}}))
	assert.Contains(t, s.joined()[0], "--labels gemaal.io/execution-id=r7-a2")
}

func TestAWakeThatFailsFailsTheInstall(t *testing.T) {
	s := laneStub("v4.3.0")
	s.on("kubectl get deployments,statefulsets", "", io.ErrUnexpectedEOF)

	err := (&Cluster{Runner: s}).Install(context.Background(), testNS,
		Install{Release: "wallet-emp-jdoe", Chart: "chart.tgz", Lane: "emp-jdoe"})

	require.ErrorContains(t, err, "wake lane emp-jdoe before the install")
	assert.Empty(t, helmUpgrades(s), "no upgrade against a lane that could not be looked at")
}

func TestSuiteWakesASleepingLaneEvenWhenItDeploysNothing(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(EnvSkipDeploy, "1")

	sleeping := `{"items":[{"kind":"Deployment","metadata":{"name":"api","annotations":{` +
		`"meta.helm.sh/release-name":"wallet-emp-jdoe","gemaal.io/replicas-before-sleep":"2"}},"spec":{"replicas":0}}]}`

	s := laneStub("v4.3.0")
	s.on("kubectl get deployments,statefulsets", sleeping, nil)

	m := &fakeMain{}
	code := Run(m, Suite{
		Cluster: &Cluster{Runner: s},
		Options: Options{Lanes: ptr(true), Lane: "emp-jdoe", Namespace: testNS, TestNamespace: testNS, App: "wallet"},
	})

	assert.Equal(t, 0, code)
	assert.True(t, m.ran)
	assert.Contains(t, strings.Join(s.joined(), "\n"), `patch deployment/api -n `+testNS+` --subresource=scale --type=merge -p {"spec":{"replicas":2}}`)
	assert.Equal(t, "emp-jdoe", os.Getenv(EnvLane))
}

func TestALaneNeverWalksTheAllocationLanes(t *testing.T) {
	t.Setenv(EnvNamespace, "")
	t.Setenv(EnvRelease, "")
	t.Setenv(EnvKubecontext, "")
	t.Setenv(EnvCIRunNumber, "")
	t.Setenv(EnvCIRunAttempt, "")

	s := &stubRunner{}
	s.on("kubectl get lease gemaal-claim-wallet-emp-jdoe ", leaseJSON("other@host#7", 5_000_000_000, 90), nil)

	suite := Suite{Options: Options{App: "wallet", Lanes: ptr(true)}}
	tenant := Tenant{Namespace: testNS, Release: "wallet-emp-jdoe", Lane: "emp-jdoe"}

	_, got, err := suite.claimWithAllocation(context.Background(), &Cluster{Runner: s}, tenant)

	var held ErrTenantHeld
	require.ErrorAs(t, err, &held, "a '-2' release would be no release of the lane: fail naming the holder instead")
	assert.Equal(t, "wallet-emp-jdoe", got.Release)
}

// laneDist is a gitRoot whose dist/dms/charts holds both packaged charts.
func laneDist(t *testing.T) string {
	t.Helper()

	gitRoot := t.TempDir()
	dir := filepath.Join(gitRoot, "dist", "dms", "charts")
	require.NoError(t, os.MkdirAll(dir, 0o750))

	for _, n := range []string{"dms-0.0.1-abc.tgz", "dms-infra-0.0.1-abc.tgz"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, n), nil, 0o600))
	}

	return gitRoot
}

// The deploy helpers are what harness.Suite calls: in lane mode each must
// stamp the lane as the execution id (never local-<time>, which lane mode
// refuses), wake the lane first, and force conflicts on Helm 4.
func TestDeployHelpersInLaneMode(t *testing.T) {
	tenant := Tenant{Namespace: testNS, Release: "dms-emp-jdoe", Lane: "emp-jdoe"}

	for name, deploy := range map[string]func(*Cluster, string) error{
		"DeployPair": func(c *Cluster, root string) error {
			return DeployPair(context.Background(), c, tenant, root, "dms", nil, nil)
		},
		"DeployInfra": func(c *Cluster, root string) error {
			return DeployInfra(context.Background(), c, tenant, root, "dms", nil, nil)
		},
		"DeployApp": func(c *Cluster, root string) error {
			return DeployApp(context.Background(), c, tenant, root, "dms", nil, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := laneStub("v4.3.0")
			require.NoError(t, deploy(&Cluster{Runner: s}, laneDist(t)))

			ups := helmUpgrades(s)
			require.NotEmpty(t, ups)

			for _, up := range ups {
				assert.Contains(t, up, "gemaal.io/execution-id=emp-jdoe", up)
				assert.NotContains(t, up, "local-", up)
				assert.Contains(t, up, "--server-side=true --force-conflicts", up)
			}

			calls := s.joined()
			assert.Less(t, index(calls, "kubectl get deployments,statefulsets"), index(calls, "helm upgrade"), "the lane is woken before helm runs")
		})
	}
}

func TestDeployHelpersOffLaneKeepTheLocalExecutionID(t *testing.T) {
	s := laneStub("v4.3.0")
	tenant := Tenant{Namespace: "ci-kind-suite", Release: "myapp"}

	require.NoError(t, DeployApp(context.Background(), &Cluster{Runner: s}, tenant, laneDist(t), "dms", nil, nil))

	ups := helmUpgrades(s)
	require.Len(t, ups, 1)
	assert.Contains(t, ups[0], "gemaal.io/execution-id=")
	assert.NotContains(t, ups[0], "execution-id=emp-", "no lane in play")
	assert.NotContains(t, ups[0], "--force-conflicts")
}
