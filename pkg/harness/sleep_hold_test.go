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
	prevKey = "gemaal.io/sleep-hold-prev"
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
		assert.Equal(t, sec.labels[keepKey], sec.labels[markKey], rel+": the marker names the value sleep wrote")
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
		assert.Equal(t, sec.labels[keepKey], sec.labels[markKey], rel+": ours, so an install knows to end it")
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

	// Wake is the other way round: a database that cannot be discovered
	// refuses the wake BEFORE anything is changed.
	g := laneKube()
	g.cnpgErr = f.cnpgErr
	c := newSleepCluster(g)

	_, err = c.SleepLane(context.Background(), "ns-test", testLane)
	require.Error(t, err)

	before := len(g.writes)
	holdBefore := g.newest("wallet-emp-jdoe").labels[keepKey]

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.ErrorContains(t, err, "discover postgresql.cnpg.io")
	require.ErrorContains(t, err, "nothing was changed")
	assert.EqualValues(t, 0, g.replicas("deployment/wallet-api"), "no workload is scaled up")
	assert.Len(t, g.writes, before, "no write of any kind")
	assert.Equal(t, holdBefore, g.newest("wallet-emp-jdoe").labels[keepKey], "the hold is untouched")
}

func TestWakeRefusesWhenTheCNPGListFails(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	f.listErr = errors.New("kubectl get clusters.postgresql.cnpg.io: exit status 1: Error from server (Forbidden): forbidden")
	before := len(f.writes)

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.ErrorContains(t, err, "list CNPG clusters")
	assert.EqualValues(t, 0, f.replicas("deployment/wallet-api"))
	assert.Len(t, f.writes, before)
}

func TestWakeStillWorksWhenTheCNPGAPIIsAbsent(t *testing.T) {
	f := laneKube()
	f.noCNPG = true
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.EqualValues(t, 2, f.replicas("deployment/wallet-api"), "no CNPG, no databases, workloads wake")
	assert.Equal(t, stamp(14*time.Hour), f.newest("wallet-emp-jdoe").labels[keepKey])
}

func TestWakeGivesBackAPersonsHoldThatSleepExtended(t *testing.T) {
	f := laneKube()
	f.newest("wallet-emp-jdoe").labels[keepKey] = stamp(3 * 24 * time.Hour) // a person's checkout
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	sec := f.newest("wallet-emp-jdoe")
	require.Equal(t, stamp(7*24*time.Hour), sec.labels[keepKey], "sleep extended it")
	require.Equal(t, stamp(3*24*time.Hour), sec.labels[prevKey])

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	assert.Equal(t, stamp(3*24*time.Hour), sec.labels[keepKey], "the person's 3d, not now+14h")
	assert.NotContains(t, sec.labels, markKey)
	assert.NotContains(t, sec.labels, prevKey)

	// The other releases had no hold of a person's: the short wake hold.
	assert.Equal(t, stamp(14*time.Hour), f.newest("wallet-emp-jdoe-infra").labels[keepKey])

	// Idempotent.
	writes := len(f.writes)
	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.Len(t, f.writes, writes)
}

func TestWakeKeepsTheWakeHoldWhenThePersonsHoldIsShorter(t *testing.T) {
	f := laneKube()
	f.newest("wallet-emp-jdoe").labels[keepKey] = stamp(2 * time.Hour)
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.Equal(t, stamp(14*time.Hour), f.newest("wallet-emp-jdoe").labels[keepKey], "the later of the two")
}

func TestSleepRefusesWhenThereIsNoHoldToWrite(t *testing.T) {
	f := laneKube()
	f.secrets = map[string]*fakeSecret{} // the lane's release Secrets are gone

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.ErrorContains(t, err, "nothing was stopped")
	require.ErrorContains(t, err, "release Secret")

	assert.EqualValues(t, 2, f.replicas("deployment/wallet-api"))
	assert.Empty(t, f.writes, "nothing changed")

	// A lane with nothing running has nothing to protect.
	g := laneKube()
	g.secrets = map[string]*fakeSecret{}

	for _, o := range g.objs {
		if o.replicas != nil {
			*o.replicas = 0
		}
	}

	_, err = newSleepCluster(g).SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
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

	f.neverReady = true
	c.DBReadyTimeout = 30 * time.Millisecond
	c.pollInterval = 5 * time.Millisecond

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.ErrorContains(t, err, "workloads left asleep")
	require.ErrorContains(t, err, "to be Ready")

	assert.EqualValues(t, 0, f.replicas("deployment/wallet-api"))
	assert.Contains(t, f.objs["deployment/wallet-api"].annotations, "gemaal.io/replicas-before-sleep", "the record survives for a retry")

	// And a retry, with the database back, finishes the job.
	f.neverReady = false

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
		case w == pollMark+"wallet-emp-jdoe-infra-pg":
			wait = i
		case strings.Contains(w, "--subresource=scale") && scale < 0:
			scale = i
		}
	}

	require.GreaterOrEqual(t, wait, 0, "wake polls the database: %v", f.writes)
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

func installIntoLane(t *testing.T, secrets string, labelErr error) (calls []string, err error) {
	t.Helper()

	s := laneStub("v4.3.0")
	s.on("kubectl get secrets", secrets, nil)

	if labelErr != nil {
		s.on("kubectl label secret", "", labelErr)
	}

	err = (&Cluster{Runner: s}).Install(context.Background(), testNS,
		Install{Release: "wallet-emp-jdoe", Chart: "chart.tgz", Lane: testLane})

	return s.joined(), err
}

func labelCalls(calls []string) []string {
	var out []string

	for _, c := range calls {
		if strings.HasPrefix(c, "kubectl label secret") {
			out = append(out, c)
		}
	}

	return out
}

func TestInstallEndsAHoldOfOursAfterwards(t *testing.T) {
	for _, mark := range []string{"20261215T000000Z"} {
		calls, err := installIntoLane(t, secretTable("wallet-emp-jdoe", "gemaal.io/keep-until=20261215T000000Z", "gemaal.io/sleep-hold="+mark), nil)
		require.NoError(t, err)

		up := helmUpgradeIn(calls)
		assert.NotContains(t, up, "null", "never --labels keep-until=null: a first install would store the literal: "+mark)

		// A sleep's own hold is first replaced by the wake that precedes the
		// install; whatever came before, the LAST write is the removal.
		labels := labelCalls(calls)
		require.NotEmpty(t, labels, mark)

		last := labels[len(labels)-1]
		assert.Contains(t, last, "sh.helm.release.v1.wallet-emp-jdoe.v3")
		assert.Contains(t, last, "gemaal.io/keep-until- gemaal.io/sleep-hold-", mark)
		assert.Greater(t, strings.Index(strings.Join(calls, "\n"), last), strings.Index(strings.Join(calls, "\n"), "helm upgrade"), "after a successful install")
	}
}

func helmUpgradeIn(calls []string) string {
	for _, c := range calls {
		if strings.HasPrefix(c, "helm upgrade") {
			return c
		}
	}

	return ""
}

func TestInstallLeavesAPersonsHoldAlone(t *testing.T) {
	calls, err := installIntoLane(t, secretTable("wallet-emp-jdoe", "gemaal.io/keep-until=20261215T000000Z"), nil)
	require.NoError(t, err)
	assert.Empty(t, labelCalls(calls))
}

func TestInstallWithoutAReleaseSecretWarnsAndContinues(t *testing.T) {
	calls, err := installIntoLane(t, "", nil)
	require.NoError(t, err)
	assert.Empty(t, labelCalls(calls))
}

func TestInstallSurvivesAFailedHoldRemoval(t *testing.T) {
	table := secretTable("wallet-emp-jdoe", "gemaal.io/sleep-hold=20261215T000000Z", "gemaal.io/keep-until=20261215T000000Z")
	calls, err := installIntoLane(t, table, errors.New("forbidden"))
	require.NoError(t, err, "a failed label write only warns")
	assert.Len(t, labelCalls(calls), 1)
}

func TestInstallReadsOnlyItsOwnReleaseSecretByName(t *testing.T) {
	calls, err := installIntoLane(t, secretTable("wallet-emp-jdoe", "gemaal.io/keep-until=20261215T000000Z", "gemaal.io/sleep-hold=20261215T000000Z"), nil)
	require.NoError(t, err)

	var got string

	for _, c := range calls {
		if strings.Contains(c, "get secrets") {
			got = c
		}
	}

	assert.Contains(t, got, "-l owner=helm,name in (wallet-emp-jdoe)")
	assert.Contains(t, got, "--show-labels")
	assert.NotContains(t, got, "-o json")
}

// A marker whose keep-until was overwritten since (a person's checkout, the
// engine's StampKeepUntil) is stale: the value is theirs, only our marker goes.
func TestInstallDropsAStaleMarkerAndKeepsTheKeepUntil(t *testing.T) {
	calls, err := installIntoLane(t, secretTable("wallet-emp-jdoe", "gemaal.io/keep-until=20270101T000000Z", "gemaal.io/sleep-hold=20261215T000000Z"), nil)
	require.NoError(t, err)

	labels := labelCalls(calls) // the wake before the install and the install itself
	require.NotEmpty(t, labels)

	for _, l := range labels {
		assert.Contains(t, l, "gemaal.io/sleep-hold-")
		assert.NotContains(t, l, "gemaal.io/keep-until", "not ours any more")
	}
}

func TestWakeLeavesAnOverwrittenKeepUntilAlone(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	person := stamp(30 * 24 * time.Hour)
	f.newest("wallet-emp-jdoe").labels[keepKey] = person // checkout after the sleep

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	sec := f.newest("wallet-emp-jdoe")
	assert.Equal(t, person, sec.labels[keepKey], "the person's hold is untouched")
	assert.NotContains(t, sec.labels, markKey, "only the stale marker went")

	// The ones sleep wrote and nobody touched are replaced as usual.
	assert.Equal(t, stamp(14*time.Hour), f.newest("wallet-emp-jdoe-db").labels[markKey])
}

func TestAGraceIsNotExtendedByASecondWake(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	writes := len(f.writes)

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.Len(t, f.writes, writes)
}

func holdLabelsOf(f *fakeKube, rel string) (keep, mark string) {
	sec := f.newest(rel)

	return sec.labels[keepKey], sec.labels[markKey]
}

func TestSleepAndWakeNeverShortenAPersonsHold(t *testing.T) {
	longer, shorter, equal := stamp(30*24*time.Hour), stamp(time.Hour), stamp(7*24*time.Hour)

	f := laneKube()
	f.newest("wallet-emp-jdoe").labels[keepKey] = longer
	f.newest("wallet-emp-jdoe-infra").labels[keepKey] = shorter
	f.newest("wallet-emp-jdoe-db").labels[keepKey] = "not-a-time"

	c := newSleepCluster(f)
	c.SleepHold = 7 * 24 * time.Hour

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	keep, mark := holdLabelsOf(f, "wallet-emp-jdoe")
	assert.Equal(t, longer, keep, "a longer foreign hold is left alone")
	assert.Empty(t, mark)

	keep, mark = holdLabelsOf(f, "wallet-emp-jdoe-infra")
	assert.Equal(t, equal, keep, "an earlier foreign hold is extended")
	assert.Equal(t, equal, mark, "and becomes ours")

	keep, mark = holdLabelsOf(f, "wallet-emp-jdoe-db")
	assert.Equal(t, "not-a-time", keep, "an unparsable value is left alone")
	assert.Empty(t, mark)

	// Wake: the grace (14h) is shorter than the person's 30d hold, equal-or-
	// longer than nothing of ours; their hold stays, ours becomes the grace.
	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	keep, _ = holdLabelsOf(f, "wallet-emp-jdoe")
	assert.Equal(t, longer, keep)

	keep, mark = holdLabelsOf(f, "wallet-emp-jdoe-infra")
	assert.Equal(t, stamp(14*time.Hour), keep)
	assert.Equal(t, keep, mark)

	keep, _ = holdLabelsOf(f, "wallet-emp-jdoe-db")
	assert.Equal(t, "not-a-time", keep)
}

func TestWakeExtendsAnEarlierForeignHoldToTheGrace(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	f.newest("wallet-emp-jdoe").labels[keepKey] = stamp(time.Hour) // overwritten since: foreign, shorter than the grace

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	keep, mark := holdLabelsOf(f, "wallet-emp-jdoe")
	assert.Equal(t, stamp(14*time.Hour), keep)
	assert.Equal(t, keep, mark)
}

func TestSleepSavesTheForeignHoldItExtends(t *testing.T) {
	f := laneKube()
	t1 := stamp(time.Hour)
	f.newest("wallet-emp-jdoe").labels[keepKey] = t1

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	sec := f.newest("wallet-emp-jdoe")
	assert.Equal(t, stamp(7*24*time.Hour), sec.labels[keepKey], "extended: the sleep is protected")
	assert.Equal(t, t1, sec.labels[prevKey], "and the person's hold is saved")
	assert.NotContains(t, f.newest("wallet-emp-jdoe-db").labels, prevKey, "no foreign hold, nothing saved")
}

func TestEndingTheHoldGivesBackAForeignHold(t *testing.T) {
	c := &Cluster{clock: func() time.Time { return time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) }}
	mine := "20261215T000000Z"

	cases := map[string]struct {
		labels     map[string]string
		wantSet    map[string]string
		wantRemove []string
	}{
		"a foreign hold still in the future is restored": {
			labels:     map[string]string{keepKey: mine, markKey: mine, prevKey: "20261209T000000Z"},
			wantSet:    map[string]string{keepKey: "20261209T000000Z"},
			wantRemove: []string{markKey, prevKey},
		},
		"a foreign hold in the past is removed with ours": {
			labels:     map[string]string{keepKey: mine, markKey: mine, prevKey: "20261201T000000Z"},
			wantRemove: []string{keepKey, markKey, prevKey},
		},
		"no foreign hold: removed": {
			labels:     map[string]string{keepKey: mine, markKey: mine},
			wantRemove: []string{keepKey, markKey, prevKey},
		},
		"a marker mismatch leaves keep-until alone": {
			labels:     map[string]string{keepKey: "20270101T000000Z", markKey: mine, prevKey: "20261209T000000Z"},
			wantRemove: []string{markKey, prevKey},
		},
		"no marker: nothing": {
			labels: map[string]string{keepKey: mine},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			set, remove, _ := c.endHoldLabels(tc.labels)
			assert.Equal(t, tc.wantSet, set)
			assert.Equal(t, tc.wantRemove, remove)
		})
	}
}

func TestInstallRestoresAForeignHoldStillAhead(t *testing.T) {
	future := time.Now().Add(48 * time.Hour).UTC().Format(KeepUntilLayout)
	mine := "20991231T000000Z"

	calls, err := installIntoLane(t, secretTable("wallet-emp-jdoe",
		"gemaal.io/keep-until="+mine, "gemaal.io/sleep-hold="+mine, "gemaal.io/sleep-hold-prev="+future), nil)
	require.NoError(t, err)

	labels := labelCalls(calls)
	require.NotEmpty(t, labels)
	assert.Contains(t, labels[len(labels)-1], "gemaal.io/keep-until="+future)
	assert.Contains(t, labels[len(labels)-1], "gemaal.io/sleep-hold- gemaal.io/sleep-hold-prev-")
}

func TestWakeThatClearsTheHoldRestoresAForeignOne(t *testing.T) {
	f := laneKube()
	t1 := stamp(3 * time.Hour)
	f.newest("wallet-emp-jdoe").labels[keepKey] = t1

	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	c.WakeHold = -1

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	sec := f.newest("wallet-emp-jdoe")
	assert.Equal(t, t1, sec.labels[keepKey])
	assert.NotContains(t, sec.labels, markKey)
	assert.NotContains(t, sec.labels, prevKey)
	assert.NotContains(t, f.newest("wallet-emp-jdoe-db").labels, keepKey, "ours alone: removed")
}
