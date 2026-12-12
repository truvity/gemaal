package harness

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// releaseTable is the `kubectl get secrets --show-labels` output for the
// given releases, one newest Secret each.
func releaseTable(releases ...string) string {
	var b strings.Builder
	for _, r := range releases {
		b.WriteString(secretTable(r))
	}

	return b.String()
}

// uninstalled returns the releases of the recorded `helm uninstall` calls,
// in call order.
func uninstalled(s *stubRunner) []string {
	var out []string

	for _, c := range s.joined() {
		if strings.HasPrefix(c, "helm uninstall ") {
			out = append(out, strings.Fields(c)[2])
		}
	}

	return out
}

func TestUninstallLaneRemovesApplicationsThenInfraThenEveryDatabaseLast(t *testing.T) {
	s := &stubRunner{}
	// Listed in an order that is not the removal order, with a second
	// database release (<slot>-<lane>-db) next to the component's own.
	s.on("kubectl get secrets", releaseTable(
		"atoom-emp-abcde-db", "shop-emp-abcde-db", "shop-emp-abcde-infra",
		"shop-emp-abcde", "wallet-emp-abcde-infra", "wallet-emp-abcde"), nil)

	rep, err := (&Cluster{Runner: s}).UninstallLane(context.Background(), "ns-test", "emp-abcde")
	require.NoError(t, err)

	want := []string{
		"shop-emp-abcde", "wallet-emp-abcde",
		"shop-emp-abcde-infra", "wallet-emp-abcde-infra",
		"atoom-emp-abcde-db", "shop-emp-abcde-db",
	}
	assert.Equal(t, want, uninstalled(s), "applications, then every -infra, then every -db last")
	assert.Equal(t, want, rep.Removed)
	assert.Empty(t, rep.NotAttributed)

	for _, c := range s.joined() {
		if strings.HasPrefix(c, "helm uninstall") {
			assert.Contains(t, c, "--namespace ns-test")
			assert.Contains(t, c, "--ignore-not-found")
		}
	}
}

func TestUninstallLaneStopsAtTheFirstFailureAndNamesWhatStays(t *testing.T) {
	s := &stubRunner{}
	s.on("kubectl get secrets", releaseTable(
		"shop-emp-abcde", "wallet-emp-abcde", "shop-emp-abcde-infra", "shop-emp-abcde-db", "atoom-emp-abcde-db"), nil)
	s.on("helm uninstall wallet-emp-abcde --namespace", "", errors.New("wallet refused"))

	rep, err := (&Cluster{Runner: s}).UninstallLane(context.Background(), "ns-test", "emp-abcde")
	require.ErrorContains(t, err, "wallet refused")
	require.ErrorContains(t, err, "uninstall wallet-emp-abcde")
	assert.ErrorContains(t, err, "later releases kept: shop-emp-abcde-infra, atoom-emp-abcde-db, shop-emp-abcde-db")

	assert.Equal(t, []string{"shop-emp-abcde", "wallet-emp-abcde"}, uninstalled(s),
		"nothing after the failed release is touched: its infra and databases may still be connected")
	assert.Equal(t, []string{"shop-emp-abcde"}, rep.Removed)
}

func TestUninstallLaneKeepsReleasesTheGrammarDoesNotAttribute(t *testing.T) {
	s := &stubRunner{}
	s.on("kubectl get secrets", releaseTable(
		"shop-emp-abcde",
		"emp-abcde",             // exactly the bare lane
		"us-emp-abcde-atoom-db", // the lane is not the last two segments of the base
		"emp-abcde-db",          // no component
		"keycloak-primary-db",   // unrelated, never mentioned
		"wallet",                // a standing release
	), nil)

	rep, err := (&Cluster{Runner: s}).UninstallLane(context.Background(), "ns-test", "emp-abcde")
	require.NoError(t, err)

	assert.Equal(t, []string{"shop-emp-abcde"}, uninstalled(s), "only the attributed release is removed")
	assert.Equal(t, []string{"emp-abcde", "emp-abcde-db", "us-emp-abcde-atoom-db"}, rep.NotAttributed,
		"the ones that carry the lane's name are reported, the unrelated ones are not")
}

func TestUninstallLaneLeavesAnotherLaneAlone(t *testing.T) {
	s := &stubRunner{}
	s.on("kubectl get secrets", releaseTable(
		"shop-emp-abcde", "shop-emp-abcde-db",
		"shop-emp-abcdef", "shop-emp-xyzab", "shop-emp-xyzab-infra", "shop-emp-xyzab-db",
		"shop-ci-12", "shop-ci-212-db"), nil)

	rep, err := (&Cluster{Runner: s}).UninstallLane(context.Background(), "ns-test", "emp-abcde")
	require.NoError(t, err)

	assert.Equal(t, []string{"shop-emp-abcde", "shop-emp-abcde-db"}, uninstalled(s))
	assert.Empty(t, rep.NotAttributed, "another lane's releases are not even mentioned")

	s2 := &stubRunner{}
	s2.on("kubectl get secrets", releaseTable("shop-ci-12", "shop-ci-212", "shop-ci-212-db"), nil)

	_, err = (&Cluster{Runner: s2}).UninstallLane(context.Background(), "ns-test", "ci-12")
	require.NoError(t, err)
	assert.Equal(t, []string{"shop-ci-12"}, uninstalled(s2), "ci-12 never claims a release of ci-212")
}

func TestUninstallLaneWithNoReleasesIsNotAnError(t *testing.T) {
	s := &stubRunner{}
	s.on("kubectl get secrets", releaseTable("shop-emp-xyzab", "wallet"), nil)

	rep, err := (&Cluster{Runner: s}).UninstallLane(context.Background(), "ns-test", "emp-abcde")
	require.NoError(t, err)
	assert.Empty(t, rep.Removed)
	assert.Empty(t, uninstalled(s))

	empty := &stubRunner{}

	_, err = (&Cluster{Runner: empty}).UninstallLane(context.Background(), "ns-test", "emp-abcde")
	require.NoError(t, err, "a namespace with no helm Secrets at all")
}

func TestUninstallLaneRefusesABadLaneAndReportsAListFailure(t *testing.T) {
	s := &stubRunner{}

	_, err := (&Cluster{Runner: s}).UninstallLane(context.Background(), "ns-test", "")
	require.Error(t, err)

	_, err = (&Cluster{Runner: s}).UninstallLane(context.Background(), "ns-test", "jdoe")
	require.Error(t, err)
	assert.Empty(t, s.calls, "nothing ran for a lane that is not one")

	s.on("kubectl get secrets", "", errors.New("forbidden"))

	_, err = (&Cluster{Runner: s}).UninstallLane(context.Background(), "ns-test", "emp-abcde")
	require.ErrorContains(t, err, "forbidden")
	assert.Empty(t, uninstalled(s), "no release is removed on a list that failed")
}

func TestUninstallLaneListsMetadataOnly(t *testing.T) {
	s := &stubRunner{}

	_, err := (&Cluster{Runner: s}).UninstallLane(context.Background(), "ns-test", "emp-abcde")
	require.NoError(t, err)
	require.NotEmpty(t, s.joined())
	assert.Contains(t, s.joined()[0], "get secrets -n ns-test -l owner=helm --show-labels")
	assert.NotContains(t, s.joined()[0], "-o json", "the release payload is not read")
}
