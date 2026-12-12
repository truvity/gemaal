package harness

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// valueArgs returns the --values and --set arguments of one helm argv, in
// the order helm sees them ("--values a.yaml", "--set k=v").
func valueArgs(argv []string) []string {
	var out []string

	for i, a := range argv {
		if (a == "--values" || a == "--set") && i+1 < len(argv) {
			out = append(out, a+" "+argv[i+1])
		}
	}

	return out
}

func pairWithValues(t *testing.T, p Pair) (infra, app []string) {
	t.Helper()

	s := &stubRunner{}
	c := &Cluster{Runner: s}

	p.InfraChart, p.AppChart = "infra.tgz", "app.tgz"

	require.NoError(t, c.InstallPair(context.Background(), Tenant{Namespace: "emp-jdoe", Release: "shop"}, p))
	require.Len(t, s.calls, 2)

	return valueArgs(s.calls[0]), valueArgs(s.calls[1])
}

func TestInstallPairSharedValuesReachBothReleases(t *testing.T) {
	infra, app := pairWithValues(t, Pair{ValuesFiles: []string{"cluster.yaml", "shared.yaml"}, Set: []string{"a=1"}})

	want := []string{"--values cluster.yaml", "--values shared.yaml", "--set a=1"}
	assert.Equal(t, want, infra)
	assert.Equal(t, want, app)
}

func TestInstallPairInfraValuesNeverReachTheApp(t *testing.T) {
	infra, app := pairWithValues(t, Pair{
		ValuesFiles: []string{"shared.yaml"}, InfraValuesFiles: []string{"infra.yaml"}, InfraSet: []string{"queue.size=3"},
	})

	assert.Contains(t, infra, "--values infra.yaml")
	assert.Contains(t, infra, "--set queue.size=3")
	assert.Equal(t, []string{"--values shared.yaml"}, app, "infra-only keys must not reach the application chart")
}

func TestInstallPairAppValuesNeverReachTheInfra(t *testing.T) {
	infra, app := pairWithValues(t, Pair{
		ValuesFiles: []string{"shared.yaml"}, AppValuesFiles: []string{"app.yaml"}, AppSet: []string{"wallet.url=x"},
	})

	assert.Contains(t, app, "--values app.yaml")
	assert.Contains(t, app, "--set wallet.url=x")
	assert.Equal(t, []string{"--values shared.yaml"}, infra, "app-only keys must not reach the infra chart")
}

func TestInstallPairValuesArgumentOrder(t *testing.T) {
	infra, app := pairWithValues(t, Pair{
		ValuesFiles:      []string{"cluster.yaml", "shared.yaml"},
		Set:              []string{"shared=1"},
		InfraValuesFiles: []string{"i1.yaml", "i2.yaml"},
		InfraSet:         []string{"infra=1"},
		AppValuesFiles:   []string{"a1.yaml"},
		AppSet:           []string{"app=1"},
	})

	assert.Equal(t, []string{
		"--values cluster.yaml", "--values shared.yaml", "--values i1.yaml", "--values i2.yaml",
		"--set shared=1", "--set infra=1",
	}, infra, "cluster values, shared --values, own --values, shared --set, own --set")
	assert.Equal(t, []string{
		"--values cluster.yaml", "--values shared.yaml", "--values a1.yaml",
		"--set shared=1", "--set app=1",
	}, app)
}

func TestInstallPairPerReleaseValuesDoNotAliasTheCallersSlices(t *testing.T) {
	shared := make([]string, 1, 8)
	shared[0] = "shared.yaml"

	infra, app := pairWithValues(t, Pair{
		ValuesFiles: shared, InfraValuesFiles: []string{"infra.yaml"}, AppValuesFiles: []string{"app.yaml"},
	})

	assert.Equal(t, []string{"--values shared.yaml", "--values infra.yaml"}, infra)
	assert.Equal(t, []string{"--values shared.yaml", "--values app.yaml"}, app)
}

// versionArg returns the value of --version in one helm argv, "" when absent.
func versionArg(argv []string) string {
	for i, a := range argv {
		if a == "--version" && i+1 < len(argv) {
			return argv[i+1]
		}
	}

	return ""
}

func installPairVersions(t *testing.T, p Pair) (infra, app string, infraHas, appHas bool) {
	t.Helper()

	s := &stubRunner{}
	c := &Cluster{Runner: s}

	p.InfraChart, p.AppChart = "oci://charts.example/infra", "oci://charts.example/app"

	require.NoError(t, c.InstallPair(context.Background(), Tenant{Namespace: "emp-jdoe", Release: "shop"}, p))
	require.Len(t, s.calls, 2)

	return versionArg(s.calls[0]), versionArg(s.calls[1]), slices.Contains(s.calls[0], "--version"), slices.Contains(s.calls[1], "--version")
}

func TestInstallPairVersionReachesBothReleases(t *testing.T) {
	infra, app, _, _ := installPairVersions(t, Pair{Version: "1.2.3"})

	assert.Equal(t, "1.2.3", infra, "the infra chart defaults to the shared version")
	assert.Equal(t, "1.2.3", app)
}

func TestInstallPairInfraVersionOverridesOnlyTheInfraRelease(t *testing.T) {
	infra, app, _, _ := installPairVersions(t, Pair{Version: "1.2.3", InfraVersion: "0.9.0"})

	assert.Equal(t, "0.9.0", infra)
	assert.Equal(t, "1.2.3", app)
}

func TestInstallPairWithoutVersionsPassesNone(t *testing.T) {
	_, _, infraHas, appHas := installPairVersions(t, Pair{})

	assert.False(t, infraHas, "no --version when none is set")
	assert.False(t, appHas)
}

func TestInstallPairInfraVersionAlone(t *testing.T) {
	infra, _, infraHas, appHas := installPairVersions(t, Pair{InfraVersion: "0.9.0"})

	assert.Equal(t, "0.9.0", infra)
	assert.True(t, infraHas)
	assert.False(t, appHas, "an infra-only version never pins the application chart")
}
