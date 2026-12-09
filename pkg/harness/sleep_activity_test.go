package harness

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const activityKey = "gemaal.io/last-activity"

var laneReleases = []string{"wallet-emp-jdoe", "wallet-emp-jdoe-infra", "wallet-emp-jdoe-db"}

func activityOf(f *fakeKube, release string) string {
	return f.newest(release).annotations[activityKey]
}

func annotatedSecrets(f *fakeKube) int {
	n := 0

	for _, w := range f.writes {
		if strings.Contains(w, "annotate secret") {
			n++
		}
	}

	return n
}

func TestSleepStampsTheActivityAfterTheHoldAndBeforeAnythingStops(t *testing.T) {
	f := laneKube()

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	for _, rel := range laneReleases {
		assert.Equal(t, testNow.Format(time.RFC3339), activityOf(f, rel), rel)
	}

	first := func(sub string) int {
		for i, w := range f.writes {
			if strings.Contains(w, sub) {
				return i
			}
		}

		return -1
	}

	hold, stampAt, scale := first("label secret"), first("annotate secret"), first("--subresource=scale")
	require.GreaterOrEqual(t, hold, 0)
	assert.Less(t, hold, stampAt, "the stamp is written after the hold, so it is never older than the hold")
	assert.Less(t, stampAt, scale, "and before anything stops")
}

func TestSleepStopsNothingWhenTheStampCannotBeWritten(t *testing.T) {
	f := laneKube()
	f.failOn = "annotate secret"

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.ErrorContains(t, err, "nothing was stopped")

	assert.EqualValues(t, 2, f.replicas("deployment/wallet-api"))
}

func TestRepeatedSleepThatChangesNoHoldStampsNothing(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	stamped := annotatedSecrets(f)
	require.Equal(t, len(laneReleases), stamped)

	// A repeated sleep is no activity: the hold has plenty left and
	// the age clock must not restart.
	_, err = c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	assert.Equal(t, stamped, annotatedSecrets(f))
}

func TestSleepKeepingAPersonsLongerHoldStampsNothing(t *testing.T) {
	f := laneKube()

	for _, rel := range laneReleases {
		f.newest(rel).labels[keepKey] = stamp(30 * 24 * time.Hour)
	}

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	assert.Zero(t, annotatedSecrets(f), "a hold that is not ours is not capped, so there is nothing to anchor")
}

func TestWakeOfASleptLaneStampsTheActivity(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	later := testNow.Add(3 * 24 * time.Hour)
	c.clock = func() time.Time { return later }

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	for _, rel := range laneReleases {
		assert.Equal(t, later.Format(time.RFC3339), activityOf(f, rel), rel+": a wake is activity helm does not see")
	}
}

func TestWakeOfAnAwakeLaneStampsNothing(t *testing.T) {
	f := laneKube()

	_, err := newSleepCluster(f).WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	assert.Zero(t, annotatedSecrets(f))
}

func TestPrepareLaneStampsASleptLaneBeforeAnInstall(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	later := testNow.Add(2 * time.Hour)
	c.clock = func() time.Time { return later }

	require.NoError(t, c.PrepareLane(context.Background(), "ns-test", testLane))

	assert.Equal(t, later.Format(time.RFC3339), activityOf(f, "wallet-emp-jdoe"))
}

func TestWakeFailsWhenTheStampCannotBeWritten(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	f.failOn = "annotate secret"

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.ErrorContains(t, err, "stamp the activity")
}

func TestTheActivityKeyFollowsTheLabelDomain(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)
	c.LabelDomain = "brand.example"

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	assert.Equal(t, testNow.Format(time.RFC3339), f.newest("wallet-emp-jdoe").annotations["brand.example/last-activity"])
}
