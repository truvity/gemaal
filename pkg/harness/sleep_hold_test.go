package harness

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	keepKey = "gemaal.io/keep-until"
	markKey = "gemaal.io/sleep-hold"
)

func stamp(d time.Duration) string { return testNow.Add(d).UTC().Format(KeepUntilLayout) }

func TestSleepHoldsTheLaneTheWayTheEngineReadsIt(t *testing.T) {
	f := laneKube()

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	// The newest Secret of each of the lane's releases carries the label
	// the engine reads, in its layout, 7 days out ...
	for _, rel := range []string{"wallet-emp-jdoe", "wallet-emp-jdoe-infra", "wallet-emp-jdoe-db"} {
		sec := f.newest(rel)
		assert.Equal(t, stamp(7*24*time.Hour), sec.labels[keepKey], rel)
		assert.Equal(t, "true", sec.labels[markKey], rel)
	}

	// ... not the older revision, and not any other lane's or the standing release.
	assert.NotContains(t, f.secrets["sh.helm.release.v1.wallet-emp-jdoe.v1"].labels, keepKey)

	for _, rel := range []string{"wallet-emp-jane", "wallet-ci-5", "wallet"} {
		assert.NotContains(t, f.newest(rel).labels, keepKey, rel)
	}
}

func TestSleepHoldIsConfigurable(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)
	c.SleepHold = 36 * time.Hour

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.Equal(t, stamp(36*time.Hour), f.newest("wallet-emp-jdoe").labels[keepKey])
}

func TestSleepHoldComesBeforeAnythingStops(t *testing.T) {
	f := laneKube()

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	first := func(sub string) int {
		for i, w := range f.writes {
			if strings.Contains(w, sub) {
				return i
			}
		}

		return -1
	}

	hold, scale, hibernate := first("label secret"), first("--subresource=scale"), first("cnpg.io/hibernation=on")
	require.GreaterOrEqual(t, hold, 0)
	assert.Less(t, hold, scale, "the hold goes on before the first workload stops")
	assert.Less(t, scale, hibernate, "the database goes down after the workloads")
}

func TestSleepStopsNothingWhenTheHoldCannotBeWritten(t *testing.T) {
	f := laneKube()
	f.failOn = "label secret"

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.ErrorContains(t, err, "nothing was stopped")

	assert.EqualValues(t, 2, f.replicas("deployment/wallet-api"))
	assert.NotContains(t, f.objs["cluster/wallet-emp-jdoe-infra-pg"].annotations, "cnpg.io/hibernation")
}

func TestSleepNeverShortensAHumanHold(t *testing.T) {
	f := laneKube()
	f.newest("wallet-emp-jdoe").labels[keepKey] = stamp(30 * 24 * time.Hour) // a person's checkout

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	sec := f.newest("wallet-emp-jdoe")
	assert.Equal(t, stamp(30*24*time.Hour), sec.labels[keepKey])
	assert.NotContains(t, sec.labels, markKey, "not ours, so wake leaves it alone")

	// A SHORTER hold of a person's is extended to ours.
	g := laneKube()
	g.newest("wallet-emp-jdoe").labels[keepKey] = stamp(time.Hour)

	_, err = newSleepCluster(g).SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.Equal(t, stamp(7*24*time.Hour), g.newest("wallet-emp-jdoe").labels[keepKey])
}

func TestWakeReplacesTheSleepHoldWithAShortOne(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	for _, rel := range []string{"wallet-emp-jdoe", "wallet-emp-jdoe-infra", "wallet-emp-jdoe-db"} {
		sec := f.newest(rel)
		assert.Equal(t, stamp(14*time.Hour), sec.labels[keepKey], rel+": the engine's clock is helm activity, not wake")
		assert.Equal(t, "wake", sec.labels[markKey], rel+": ours, so an install knows to end it")
	}

	// Idempotent: nothing left of ours to replace.
	writes := len(f.writes)
	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.Len(t, f.writes, writes)
}

func TestWakeClearsTheHoldWhenAskedTo(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	c.WakeHold = -1

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	for _, rel := range []string{"wallet-emp-jdoe", "wallet-emp-jdoe-infra", "wallet-emp-jdoe-db"} {
		assert.NotContains(t, f.newest(rel).labels, keepKey, rel)
		assert.NotContains(t, f.newest(rel).labels, markKey, rel)
	}
}

func TestWakeLeavesAHumanHoldAlone(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	f.newest("wallet-emp-jdoe").labels[keepKey] = stamp(30 * 24 * time.Hour)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	assert.Equal(t, stamp(30*24*time.Hour), f.newest("wallet-emp-jdoe").labels[keepKey])
}

func TestSleepAgainWithTheHoldStillLongWritesNoLabel(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	labels := 0

	for _, w := range f.writes {
		if strings.Contains(w, "label secret") {
			labels++
		}
	}

	_, err = c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	again := 0

	for _, w := range f.writes {
		if strings.Contains(w, "label secret") {
			again++
		}
	}

	assert.Equal(t, labels, again)
}

func TestSleepContinuesWithWorkloadsWhenCNPGDiscoveryFails(t *testing.T) {
	f := laneKube()
	f.cnpgErr = errors.New("kubectl get --raw: exit status 1: Error from server (Forbidden): forbidden")

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.ErrorContains(t, err, "discover postgresql.cnpg.io")

	// The error is reported, the lane is not left half-awake because of it.
	assert.EqualValues(t, 0, f.replicas("deployment/wallet-api"))
	assert.EqualValues(t, 0, f.replicas("statefulset/wallet-emp-jdoe-infra-queue"))
	assert.NotContains(t, f.objs["cluster/wallet-emp-jdoe-infra-pg"].annotations, "cnpg.io/hibernation")

	g := laneKube()
	g.cnpgErr = f.cnpgErr
	c := newSleepCluster(g)

	_, err = c.SleepLane(context.Background(), "ns-test", testLane)
	require.Error(t, err)

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.ErrorContains(t, err, "discover postgresql.cnpg.io")
	assert.EqualValues(t, 2, g.replicas("deployment/wallet-api"), "wake still wakes the workloads")
}

func TestCNPGIsProbedWithARawGetNotApiResources(t *testing.T) {
	f := laneKube()

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	joined := strings.Join(f.reads, "\n")
	assert.Contains(t, joined, "kubectl get --raw /apis/postgresql.cnpg.io/v1")
	assert.NotContains(t, joined, "api-resources", "one broken aggregated API must not fail the probe")
}

func TestSleepDoesNotHibernateTheDatabaseWhenAWorkloadFailed(t *testing.T) {
	f := laneKube()
	f.failOn = "patch deployment/wallet-api "

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.ErrorContains(t, err, "databases left running")

	assert.EqualValues(t, 0, f.replicas("deployment/wallet-worker"), "the other workloads still went down")
	assert.NotContains(t, f.objs["cluster/wallet-emp-jdoe-infra-pg"].annotations, "cnpg.io/hibernation")
}

func TestWakeDoesNotScaleWorkloadsWhenTheDatabaseDidNotResume(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	f.failOn = "kubectl wait"

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.ErrorContains(t, err, "workloads left asleep")
	require.ErrorContains(t, err, "to be Ready")

	assert.EqualValues(t, 0, f.replicas("deployment/wallet-api"))
	assert.Contains(t, f.objs["deployment/wallet-api"].annotations, "gemaal.io/replicas-before-sleep", "the record survives for a retry")

	// And a retry, with the database back, finishes the job.
	f.failOn = ""

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.EqualValues(t, 2, f.replicas("deployment/wallet-api"))
}

func TestWakeRemovesTheHibernationAnnotationAndWaitsForReady(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)
	c.DBReadyTimeout = 90 * time.Second

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	f.writes = nil

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	assert.NotContains(t, f.objs["cluster/wallet-emp-jdoe-infra-pg"].annotations, "cnpg.io/hibernation", "removed, not set to off")

	joined := strings.Join(f.writes, "\n")
	assert.NotContains(t, joined, "hibernation=off")
	assert.Contains(t, joined, "cnpg.io/hibernation- ")

	annotate, wait, scale := -1, -1, -1

	for i, w := range f.writes {
		switch {
		case strings.Contains(w, "cnpg.io/hibernation-") && annotate < 0:
			annotate = i
		case strings.HasPrefix(w, "kubectl wait --for=condition=Ready clusters.postgresql.cnpg.io/wallet-emp-jdoe-infra-pg -n ns-test --timeout=1m30s"):
			wait = i
		case strings.Contains(w, "--subresource=scale") && scale < 0:
			scale = i
		}
	}

	require.GreaterOrEqual(t, wait, 0, "wake waits for the database: %v", f.writes)
	assert.Less(t, annotate, wait)
	assert.Less(t, wait, scale, "workloads scale up only after the database is Ready")
}

func TestOnlyEmployeeLanesSleep(t *testing.T) {
	c := newSleepCluster(laneKube())

	_, err := c.SleepLane(context.Background(), "ns-test", "ci-5")
	require.ErrorContains(t, err, "only employee")

	_, err = c.WakeLane(context.Background(), "ns-test", "ci-5")
	require.ErrorContains(t, err, "only employee")
}

func TestHoldsAreCappedAtTheEnginesHoldMax(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)
	c.SleepHold = 90 * 24 * time.Hour

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	assert.Equal(t, stamp(MaxHold), f.newest("wallet-emp-jdoe").labels[keepKey])
}

func TestReleaseSecretsAreReadAsMetadataOnly(t *testing.T) {
	f := laneKube()

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	var seen bool

	for _, r := range f.reads {
		if strings.Contains(r, "get secrets") {
			seen = true

			assert.Contains(t, r, "--show-labels", "a server-side table, never the objects")
			assert.NotContains(t, r, "-o json", "the release payload is not read")
		}
	}

	assert.True(t, seen)
}

// secretTable is one line of `kubectl get secrets --show-labels`.
func secretTable(release string, extra ...string) string {
	labels := append([]string{"name=" + release, "owner=helm", "version=3"}, extra...)

	return "sh.helm.release.v1." + release + ".v3 helm.sh/release.v1 1 5m " + strings.Join(labels, ",") + "\n"
}

func installIntoLane(t *testing.T, secrets string) string {
	t.Helper()

	s := laneStub("v4.3.0")
	s.on("kubectl get secrets", secrets, nil)

	require.NoError(t, (&Cluster{Runner: s}).Install(context.Background(), testNS,
		Install{Release: "wallet-emp-jdoe", Chart: "chart.tgz", Lane: testLane}))

	up := helmUpgrades(s)
	require.Len(t, up, 1)

	return up[0]
}

func TestInstallEndsAHoldOfOurs(t *testing.T) {
	for _, mark := range []string{"true", "wake"} {
		up := installIntoLane(t, secretTable("wallet-emp-jdoe", "gemaal.io/keep-until=20261215T000000Z", "gemaal.io/sleep-hold="+mark))
		assert.Contains(t, up, "gemaal.io/keep-until=null", "Helm 4 carries the label forward unless it is nulled: "+mark)
		assert.Contains(t, up, "gemaal.io/sleep-hold=null", mark)
	}
}

func TestInstallLeavesAPersonsHoldAlone(t *testing.T) {
	up := installIntoLane(t, secretTable("wallet-emp-jdoe", "gemaal.io/keep-until=20261215T000000Z"))
	assert.NotContains(t, up, "keep-until=null")
}

func TestInstallWithoutAReleaseSecretWarnsAndContinues(t *testing.T) {
	up := installIntoLane(t, "")
	assert.NotContains(t, up, "=null")
}

func TestInstallReadsOnlyItsOwnReleaseSecretByName(t *testing.T) {
	s := laneStub("v4.3.0")
	s.on("kubectl get secrets", "", nil)

	require.NoError(t, (&Cluster{Runner: s}).Install(context.Background(), testNS,
		Install{Release: "wallet-emp-jdoe", Chart: "chart.tgz", Lane: testLane}))

	var got string

	for _, c := range s.joined() {
		if strings.Contains(c, "get secrets") {
			got = c
		}
	}

	assert.Contains(t, got, "-l owner=helm,name in (wallet-emp-jdoe)")
	assert.Contains(t, got, "--show-labels")
	assert.NotContains(t, got, "-o json")
}
