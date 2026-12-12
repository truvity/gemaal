package harness

import (
	"context"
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
