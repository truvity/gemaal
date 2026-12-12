package engine_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/truvity/gemaal/pkg/engine"
)

// One lane in a by-lane namespace: the application, its infra and its own
// database release, plus a SECOND database release of a slot named
// <slot>-<lane>-db. The slot database is a member of the lane, not a
// tenant of its own.
func laneFamily(age time.Duration) []engine.Release {
	return []engine.Release{
		laneRelease("us-emp-abcde", age),
		laneRelease("us-emp-abcde-infra", age),
		laneRelease("us-emp-abcde-db", age),
		laneRelease("atoom-emp-abcde-db", age),
	}
}

const laneFamilyTenant = "emp-abcde"

func uninstallOrder(p *engine.Plan) []string {
	var out []string

	for i := range p.Delete {
		if a := &p.Delete[i]; a.Item.Kind == engine.KindHelmRelease {
			out = append(out, a.Item.ID)
		}
	}

	return out
}

func TestLaneTenantIsOneTenantPerLane(t *testing.T) {
	e := laneEngine(t, laneConfig(t, ""), append(laneFamily(time.Hour),
		laneRelease("us-emp-other", time.Hour)), nil)

	p := plan(t, e)

	require.Len(t, p.Tenants, 2, "two lanes, two tenants")

	st := findTenant(t, p, laneFamilyTenant)
	assert.Equal(t, engine.Tenant{Namespace: laneNS, Release: laneFamilyTenant}, st.Tenant)
	assert.Equal(t, laneFamilyTenant, st.Lane)
	assert.Equal(t, 14*time.Hour, st.TTL)

	var names []string
	for _, r := range st.Releases {
		names = append(names, r.Name)
	}

	assert.Equal(t, []string{
		"us-emp-abcde", "us-emp-abcde-infra", "atoom-emp-abcde-db", "us-emp-abcde-db",
	}, names, "app, then infra, then every database, each ring in name order")

	assert.Equal(t, "emp-other", findTenant(t, p, "emp-other").Lane)
}

func TestLaneTenantExpiresWholeLaneInRingOrderSlotDBLast(t *testing.T) {
	e := laneEngine(t, laneConfig(t, ""), laneFamily(20*time.Hour), nil)

	p := plan(t, e)

	assert.Equal(t, []string{
		laneNS + "/us-emp-abcde",
		laneNS + "/us-emp-abcde-infra",
		laneNS + "/atoom-emp-abcde-db",
		laneNS + "/us-emp-abcde-db",
	}, uninstallOrder(p))

	// And Apply uninstalls in that order, the slot database after the app.
	_, err := e.Apply(context.Background(), p, true, "test")
	require.NoError(t, err)

	assert.Equal(t, []string{
		laneNS + "/us-emp-abcde",
		laneNS + "/us-emp-abcde-infra",
		laneNS + "/atoom-emp-abcde-db",
		laneNS + "/us-emp-abcde-db",
	}, e.Helm.(*fakeHelm).uninstalled)
}

// An application that will not uninstall keeps the infra and EVERY database
// of its lane, the slot database included.
func TestLaneTenantFailedAppKeepsTheRestOfTheLane(t *testing.T) {
	e := laneEngine(t, laneConfig(t, ""), laneFamily(20*time.Hour), nil)
	helm := e.Helm.(*fakeHelm)
	helm.uninstallErr[laneNS+"/us-emp-abcde"] = errors.New("stuck finalizer")

	_, err := e.Apply(context.Background(), plan(t, e), true, "test")
	require.Error(t, err)
	assert.Empty(t, helm.uninstalled, "nothing of the lane goes while its app is up")
}

func TestLaneTenantHoldOnAnyMemberHoldsTheLane(t *testing.T) {
	hold := map[string]string{"gemaal.io/keep-until": engine.FormatKeepUntil(now.Add(time.Hour))}
	stale := map[string]string{"gemaal.io/keep-until": engine.FormatKeepUntil(now.Add(-time.Hour))}

	tests := map[string][]engine.ReleaseSecret{
		"on the slot database only": {laneSecret("atoom-emp-abcde-db", hold, time.Time{})},
		"on the app only":           {laneSecret("us-emp-abcde", hold, time.Time{})},
		"live on the slot database, expired on the app": {
			laneSecret("us-emp-abcde", stale, time.Time{}),
			laneSecret("atoom-emp-abcde-db", hold, time.Time{}),
		},
	}

	for name, secrets := range tests {
		t.Run(name, func(t *testing.T) {
			p := plan(t, laneEngine(t, laneConfig(t, ""), laneFamily(20*time.Hour), secrets))

			assert.Empty(t, deletedReleases(p), "nothing is deleted while the lane is held")

			for id, reason := range keptReasons(p) {
				assert.Equal(t, engine.KeepUntilHolds, reason, id)
			}

			assert.Len(t, keptReasons(p), 4)
		})
	}
}

func TestLaneTenantUnparseableHoldOnAnyMemberHoldsTheLane(t *testing.T) {
	junk := map[string]string{"gemaal.io/keep-until": "tomorrow"}

	p := plan(t, laneEngine(t, laneConfig(t, ""), laneFamily(20*time.Hour),
		[]engine.ReleaseSecret{laneSecret("atoom-emp-abcde-db", junk, time.Time{})}))

	assert.Empty(t, deletedReleases(p))
	require.NotEmpty(t, p.Problems)
	assert.Equal(t, laneNS+"/"+laneFamilyTenant, p.Problems[0].Target)
	assert.Contains(t, p.Problems[0].Err, "atoom-emp-abcde-db")
}

func TestLaneTenantClaimOnAnyInstallHoldsTheLane(t *testing.T) {
	live := engine.Lease{Holder: "ci@host", RenewTime: now.Add(-time.Minute), DurationSeconds: 3600}
	gone := engine.Lease{Holder: "ci@host", RenewTime: now.Add(-3 * time.Hour), DurationSeconds: 60}

	tests := map[string]map[string]engine.Lease{
		"claim on the app install only": {laneNS + "/gemaal-claim-us-emp-abcde": live},
		"claim on the slot install only": {
			laneNS + "/gemaal-claim-atoom-emp-abcde": live,
			laneNS + "/gemaal-claim-us-emp-abcde":    gone,
		},
	}

	for name, leases := range tests {
		t.Run(name, func(t *testing.T) {
			kube := &fakeKube{
				namespaces: []engine.Namespace{{Name: laneNS, Tier: "test"}},
				leases:     leases,
			}
			helm := &fakeHelm{
				releases:     map[string][]engine.Release{laneNS: laneFamily(20 * time.Hour)},
				uninstallErr: map[string]error{},
			}

			p := plan(t, newEngine(laneConfig(t, ""), kube, helm, nil, nil))

			assert.Empty(t, deletedReleases(p), "a live claim on any install keeps the whole lane, slot database too")

			for id, reason := range keptReasons(p) {
				assert.Equal(t, engine.KeepClaimLive, reason, id)
			}
		})
	}
}

func TestLaneTenantExpiredClaimDoesNotHold(t *testing.T) {
	kube := &fakeKube{
		namespaces: []engine.Namespace{{Name: laneNS, Tier: "test"}},
		leases: map[string]engine.Lease{
			laneNS + "/gemaal-claim-us-emp-abcde": {Holder: "ci@host", RenewTime: now.Add(-3 * time.Hour), DurationSeconds: 60},
		},
	}
	helm := &fakeHelm{
		releases:     map[string][]engine.Release{laneNS: laneFamily(20 * time.Hour)},
		uninstallErr: map[string]error{},
	}

	assert.Len(t, deletedReleases(plan(t, newEngine(laneConfig(t, ""), kube, helm, nil, nil))), 4)
}

// The newest activity of any member is the lane's: a recently upgraded
// slot database keeps the whole lane within its TTL.
func TestLaneTenantActivityIsTheNewestOfAnyMember(t *testing.T) {
	releases := laneFamily(20 * time.Hour)
	releases[3] = laneRelease("atoom-emp-abcde-db", time.Hour)

	p := plan(t, laneEngine(t, laneConfig(t, ""), releases, nil))

	assert.Empty(t, deletedReleases(p))
	assert.Equal(t, now.Add(-time.Hour), findTenant(t, p, laneFamilyTenant).LastActivity)

	// and a last-activity stamp on the slot database counts the same way
	stamped := plan(t, laneEngine(t, laneConfig(t, ""), laneFamily(20*time.Hour),
		[]engine.ReleaseSecret{laneSecret("atoom-emp-abcde-db", nil, now.Add(-time.Hour))}))

	assert.Empty(t, deletedReleases(stamped))
}

// <release>-atoom-db is not <slot>-<lane>-db: its base does not end in a
// lane. It is unattributed in a by-lane namespace, never deleted, and an
// edited plan cannot delete it either.
func TestLaneTenantExtraDBWithTheLaneInTheMiddleStaysUnattributed(t *testing.T) {
	e := laneEngine(t, laneConfig(t, ""), append(laneFamily(900*time.Hour),
		laneRelease("us-emp-abcde-atoom-db", 900*time.Hour)), nil)

	p := plan(t, e)

	assert.Equal(t, []string{
		laneNS + "/atoom-emp-abcde-db",
		laneNS + "/us-emp-abcde",
		laneNS + "/us-emp-abcde-db",
		laneNS + "/us-emp-abcde-infra",
	}, deletedReleases(p), "the lane goes, the stray database does not")

	assert.Equal(t, engine.KeepUnattributed, keptReasons(p)[laneNS+"/us-emp-abcde-atoom-db"])

	stray := findTenant(t, p, "us-emp-abcde-atoom")
	assert.True(t, stray.Unattributed)
	assert.Empty(t, stray.Lane)

	for _, tenant := range []engine.Tenant{
		{Namespace: laneNS, Release: "us-emp-abcde-atoom"},
		{Namespace: laneNS, Release: laneFamilyTenant}, // a lane, but not the stray's
	} {
		forged := plan(t, e)
		forged.Delete = []engine.Action{{
			Item: engine.Item{Kind: engine.KindHelmRelease, Tenant: tenant, ID: laneNS + "/us-emp-abcde-atoom-db"},
			Rule: engine.RuleTTLExpired,
		}}

		_, err := e.Apply(context.Background(), forged, true, "test")
		require.ErrorIs(t, err, engine.ErrOutOfReach, tenant.String())
	}

	assert.Empty(t, e.Helm.(*fakeHelm).uninstalled)
}

// Outside a by-lane namespace nothing changes: the same family is one
// tenant per install, each with its own age.
func TestLaneTenantOrdinaryTierStillGroupsByInstall(t *testing.T) {
	const ns = "emp-jdoe"

	kube := &fakeKube{namespaces: []engine.Namespace{{Name: ns, Tier: "employee"}}}
	helm := &fakeHelm{releases: map[string][]engine.Release{ns: {
		{Namespace: ns, Name: "us-emp-abcde", Updated: now.Add(-20 * time.Hour)},
		{Namespace: ns, Name: "us-emp-abcde-db", Updated: now.Add(-20 * time.Hour)},
		{Namespace: ns, Name: "atoom-emp-abcde-db", Updated: now.Add(-time.Hour)},
	}}, uninstallErr: map[string]error{}}

	p := plan(t, newEngine(testConfig(t), kube, helm, nil, nil))

	require.Len(t, p.Tenants, 2)
	assert.Equal(t, "atoom-emp-abcde", p.Tenants[0].Tenant.Release)
	assert.Equal(t, "us-emp-abcde", p.Tenants[1].Tenant.Release)

	for _, st := range p.Tenants {
		assert.Empty(t, st.Lane)
	}

	assert.Equal(t, []string{ns + "/us-emp-abcde", ns + "/us-emp-abcde-db"}, deletedReleases(p),
		"the second database has its own age outside a by-lane tier")
}

func TestLaneTenantFindAndHoldAcceptTheLaneOrAnInstall(t *testing.T) {
	kube := &fakeKube{
		namespaces: []engine.Namespace{{Name: laneNS, Tier: "test"}},
		secrets: map[string][]engine.ReleaseSecret{laneNS: {
			helmSecret(laneNS, "us-emp-abcde", 1, nil),
			helmSecret(laneNS, "us-emp-abcde-infra", 1, nil),
			helmSecret(laneNS, "us-emp-abcde-db", 1, nil),
			helmSecret(laneNS, "atoom-emp-abcde-db", 1, nil),
			helmSecret(laneNS, "us-emp-other", 1, nil),
		}},
	}
	helm := &fakeHelm{releases: map[string][]engine.Release{laneNS: append(laneFamily(time.Hour),
		laneRelease("us-emp-other", time.Hour))}, uninstallErr: map[string]error{}}
	e := newEngine(laneConfig(t, ""), kube, helm, nil, nil)

	view, err := e.View(context.Background())
	require.NoError(t, err)

	for _, name := range []string{laneFamilyTenant, "us-emp-abcde", "atoom-emp-abcde"} {
		st, ok := view.Find(laneNS, name)
		require.True(t, ok, name)
		assert.Equal(t, laneFamilyTenant, st.Tenant.Release, name)
	}

	_, ok := view.Find(laneNS, "us-emp-abcde-atoom")
	assert.False(t, ok)

	st, _ := view.Find(laneNS, "us-emp-abcde")
	until := now.Add(time.Hour)
	require.NoError(t, e.StampKeepUntil(context.Background(), st.Tenant, until))

	require.Len(t, kube.labeled, 4, "every release Secret of the lane is stamped, the slot database too; the other lane is not")
	assert.Contains(t, kube.labeled[0]+kube.labeled[1]+kube.labeled[2]+kube.labeled[3], "sh.helm.release.v1.atoom-emp-abcde-db.v1")
}

func TestLaneTenantDecommission(t *testing.T) {
	newE := func() *engine.Engine {
		kube := &fakeKube{namespaces: []engine.Namespace{{Name: laneNS, Tier: "test"}}}
		helm := &fakeHelm{releases: map[string][]engine.Release{laneNS: laneFamily(time.Hour)}, uninstallErr: map[string]error{}}

		return newEngine(laneConfig(t, ""), kube, helm, nil, nil)
	}

	t.Run("by lane takes the whole lane in ring order", func(t *testing.T) {
		e := newE()

		_, err := e.Decommission(context.Background(), laneNS, laneFamilyTenant, true)
		require.NoError(t, err)

		assert.Equal(t, []string{
			laneNS + "/us-emp-abcde", laneNS + "/us-emp-abcde-infra",
			laneNS + "/atoom-emp-abcde-db", laneNS + "/us-emp-abcde-db",
		}, e.Helm.(*fakeHelm).uninstalled)
	})

	t.Run("by install takes that install's own ring, as before", func(t *testing.T) {
		e := newE()

		_, err := e.Decommission(context.Background(), laneNS, "us-emp-abcde", true)
		require.NoError(t, err)

		assert.Equal(t, []string{
			laneNS + "/us-emp-abcde", laneNS + "/us-emp-abcde-infra", laneNS + "/us-emp-abcde-db",
		}, e.Helm.(*fakeHelm).uninstalled)
	})

	t.Run("a stray release is not a tenant", func(t *testing.T) {
		e := newE()

		_, err := e.Decommission(context.Background(), laneNS, "us-emp-abcde-atoom", true)
		require.ErrorIs(t, err, engine.ErrNoSuchTenant)
	})

	t.Run("a live claim on any install refuses", func(t *testing.T) {
		e := newE()
		e.Kube.(*fakeKube).leases = map[string]engine.Lease{
			laneNS + "/gemaal-claim-atoom-emp-abcde": {Holder: "ci@host", RenewTime: now.Add(-time.Minute), DurationSeconds: 3600},
		}

		_, err := e.Decommission(context.Background(), laneNS, "us-emp-abcde", true)
		require.ErrorAs(t, err, new(engine.ErrTenantClaimed))
	})
}

// A narrowed plan names the lane or any of its installs and plans the
// whole lane either way.
func TestLaneTenantNarrow(t *testing.T) {
	e := laneEngine(t, laneConfig(t, ""), append(laneFamily(20*time.Hour),
		laneRelease("us-emp-other", 20*time.Hour)), nil)

	for _, release := range []string{laneFamilyTenant, "us-emp-abcde", "atoom-emp-abcde"} {
		p, err := e.Plan(context.Background(), engine.Narrow{Namespace: laneNS, Release: release})
		require.NoError(t, err)
		assert.Len(t, deletedReleases(p), 4, release)
	}
}

// The CNPG sweep: the objects of any ephemeral database release of a lane
// are live while ANY release of that lane exists, and orphaned only when
// the lane is gone. Outside a by-lane namespace the rule is unchanged.
func TestLaneTenantCNPGObjectsLiveWhileAnyLaneReleaseExists(t *testing.T) {
	cfg := laneConfig(t, "")
	cfg.AllowList.CNPG = true

	old := 72 * time.Hour

	kube := &fakeKube{namespaces: []engine.Namespace{{Name: laneNS, Tier: "test"}}}
	helm := &fakeHelm{releases: map[string][]engine.Release{laneNS: {
		// only the app is left of this lane: both database releases are
		// gone, their objects are not
		laneRelease("us-emp-abcde", time.Hour),
	}}, uninstallErr: map[string]error{}}
	cnpg := &fakeCNPG{objects: map[string][]engine.CNPGObject{laneNS: {
		db(laneNS, "slot-db", "atoom-emp-abcde-db", "delete", old),
		db(laneNS, "own-db", "us-emp-abcde-db", "delete", old),
		role(laneNS, "slot-role", "atoom-emp-abcde-db", "delete", old),
		// a lane with no release at all
		db(laneNS, "gone-db", "atoom-emp-gone-db", "delete", old),
	}}}

	e := newEngine(cfg, kube, helm, nil, nil)
	e.CNPG = cnpg

	p := plan(t, e)

	pre := "cnpg://" + laneNS + "/databases.postgresql.cnpg.io/"
	kept := map[string]engine.KeepReason{}

	for _, k := range p.Keep {
		kept[k.Item.ID] = k.Reason
	}

	assert.Equal(t, engine.KeepReleaseLive, kept[pre+"slot-db"])
	assert.Equal(t, engine.KeepReleaseLive, kept[pre+"own-db"])
	assert.Equal(t, engine.KeepReleaseLive, kept["cnpg://"+laneNS+"/databaseroles.postgresql.cnpg.io/slot-role"])

	var deleted []string

	for _, a := range p.Delete {
		deleted = append(deleted, a.Item.ID)
	}

	assert.Equal(t, []string{pre + "gone-db"}, deleted)

	_, err := e.Apply(context.Background(), p, true, "test")
	require.NoError(t, err)
}

// An artifact prefix of any install of a lane is live while any release of
// the lane exists.
func TestLaneTenantArtifactsLiveWhileAnyLaneReleaseExists(t *testing.T) {
	cfg := laneConfig(t, "")
	cfg.AllowList.S3Buckets = []string{"example-test"}

	old := now.Add(-100 * time.Hour)
	s3 := &fakeS3{objects: map[string][]engine.Object{"example-test": {
		{Key: laneNS + "/atoom-emp-abcde/blob", LastModified: old},
		{Key: laneNS + "/us-emp-abcde/blob", LastModified: old},
		{Key: laneNS + "/atoom-emp-gone/blob", LastModified: old},
	}}}

	kube := &fakeKube{namespaces: []engine.Namespace{{Name: laneNS, Tier: "test"}}}
	helm := &fakeHelm{
		releases:     map[string][]engine.Release{laneNS: {laneRelease("us-emp-abcde", time.Hour)}},
		uninstallErr: map[string]error{},
	}

	p := plan(t, newEngine(cfg, kube, helm, nil, s3))

	var deleted []string

	for _, a := range p.Delete {
		deleted = append(deleted, a.Item.ID)
	}

	assert.Equal(t, []string{"s3://example-test/" + laneNS + "/atoom-emp-gone/"}, deleted)
}

// A release named exactly a bare lane shares that lane's tenant key but is
// not its member: it stays unattributed and is never uninstalled, while the
// lane itself is judged and deleted as usual.
func TestLaneTenantBareLaneNamedReleaseIsNotTheLane(t *testing.T) {
	e := laneEngine(t, laneConfig(t, ""), append(laneFamily(900*time.Hour),
		laneRelease("emp-abcde", 900*time.Hour)), nil)

	p := plan(t, e)

	assert.Equal(t, engine.KeepUnattributed, keptReasons(p)[laneNS+"/emp-abcde"])
	assert.Len(t, deletedReleases(p), 4)

	_, err := e.Apply(context.Background(), p, true, "test")
	require.NoError(t, err)
	assert.NotContains(t, e.Helm.(*fakeHelm).uninstalled, laneNS+"/emp-abcde")
	assert.Len(t, e.Helm.(*fakeHelm).uninstalled, 4)
}
