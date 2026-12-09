package engine_test

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/truvity/gemaal/pkg/config"
	"github.com/truvity/gemaal/pkg/engine"
)

const laneNS = "shared-shop-customer-test"

// laneConfig is the estate the by-lane tier is for: an employee tier of
// 14h, a CI tier of 2h, and a "test" tier that has no TTL of its own.
func laneConfig(t *testing.T, extra string) *config.Config {
	t.Helper()

	cfg, err := config.Parse([]byte(`
tiers:
  employee:
    ttl: 14h
  ci:
    ttl: 2h
  test:
    byLane: true
awsRegion: eu-example-1
tierLabel: example.com/tier
allowList:
  ssmRoots:
    - /test/
` + extra))
	require.NoError(t, err)

	return cfg
}

// laneSecret is a release Secret with an optional last-activity stamp and
// ledger labels.
func laneSecret(release string, labels map[string]string, stamp time.Time) engine.ReleaseSecret {
	s := helmSecret(laneNS, release, 1, labels)

	if !stamp.IsZero() {
		s.Annotations = map[string]string{"gemaal.io/last-activity": stamp.UTC().Format(time.RFC3339)}
	}

	return s
}

func laneRelease(name string, age time.Duration) engine.Release {
	return engine.Release{Namespace: laneNS, Name: name, Updated: now.Add(-age)}
}

// laneEngine wires one by-lane namespace.
func laneEngine(t *testing.T, cfg *config.Config, releases []engine.Release, secrets []engine.ReleaseSecret) *engine.Engine {
	t.Helper()

	kube := &fakeKube{
		namespaces: []engine.Namespace{{Name: laneNS, Tier: "test"}},
		secrets:    map[string][]engine.ReleaseSecret{laneNS: secrets},
	}
	helm := &fakeHelm{releases: map[string][]engine.Release{laneNS: releases}, uninstallErr: map[string]error{}}

	return newEngine(cfg, kube, helm, nil, nil)
}

func plan(t *testing.T, e *engine.Engine) *engine.Plan {
	t.Helper()

	p, err := e.Plan(context.Background(), engine.Narrow{})
	require.NoError(t, err)

	return p
}

func deletedReleases(p *engine.Plan) []string {
	var out []string

	for i := range p.Delete {
		if a := &p.Delete[i]; a.Item.Kind == engine.KindHelmRelease {
			out = append(out, a.Item.ID)
		}
	}

	sort.Strings(out)

	return out
}

func keptReasons(p *engine.Plan) map[string]engine.KeepReason {
	out := map[string]engine.KeepReason{}

	for i := range p.Keep {
		if k := &p.Keep[i]; k.Item.Kind == engine.KindHelmRelease {
			out[k.Item.ID] = k.Reason
		}
	}

	return out
}

// An emp lane and a ci lane in one test namespace, both 5h idle: the
// employee lane (14h) lives, the CI lane (2h) goes. Another pair is 15h
// and 1h idle.
func TestByLaneTierExpiresEachLaneByItsSuffix(t *testing.T) {
	e := laneEngine(t, laneConfig(t, ""), []engine.Release{
		laneRelease("shop-emp-jdoe", 5*time.Hour),
		laneRelease("shop-emp-jdoe-infra", 5*time.Hour),
		laneRelease("shop-emp-jdoe-db", 5*time.Hour),
		laneRelease("shop-ci-123", 5*time.Hour),
		laneRelease("shop-ci-123-infra", 5*time.Hour),
		laneRelease("shop-emp-jane", 15*time.Hour),
		laneRelease("shop-ci-124", time.Hour),
	}, nil)

	p := plan(t, e)

	assert.Equal(t, []string{
		laneNS + "/shop-ci-123",
		laneNS + "/shop-ci-123-infra",
		laneNS + "/shop-emp-jane",
	}, deletedReleases(p))

	kept := keptReasons(p)
	assert.Equal(t, engine.KeepWithinTTL, kept[laneNS+"/shop-emp-jdoe"], "5h < 14h")
	assert.Equal(t, engine.KeepWithinTTL, kept[laneNS+"/shop-emp-jdoe-db"], "the whole ring is judged as one tenant")
	assert.Equal(t, engine.KeepWithinTTL, kept[laneNS+"/shop-ci-124"], "1h < 2h")

	for i := range p.Tenants {
		st := &p.Tenants[i]

		switch st.Tenant.Release {
		case "shop-emp-jdoe", "shop-emp-jane":
			assert.Equal(t, 14*time.Hour, st.TTL)
			assert.Equal(t, "lane-tier", st.TTLSource)
			assert.Equal(t, "test", st.Tier, "the namespace's tier is still test")
		case "shop-ci-123", "shop-ci-124":
			assert.Equal(t, 2*time.Hour, st.TTL)
			assert.Equal(t, "lane-tier", st.TTLSource)
		}
	}

	assert.Equal(t, "emp-jdoe", findTenant(t, p, "shop-emp-jdoe").Lane)
	assert.Equal(t, "ci-123", findTenant(t, p, "shop-ci-123").Lane)
}

func findTenant(t *testing.T, p *engine.Plan, release string) engine.TenantState {
	t.Helper()

	for i := range p.Tenants {
		if p.Tenants[i].Tenant.Release == release {
			return p.Tenants[i]
		}
	}

	require.Failf(t, "tenant not in plan", "%s", release)

	return engine.TenantState{}
}

// A tenant of a by-lane namespace whose name carries no lane is nobody's:
// reported, never deleted, whatever its age or its own ttl label.
func TestByLaneUnattributedTenantIsNeverDeleted(t *testing.T) {
	e := laneEngine(t, laneConfig(t, ""),
		[]engine.Release{
			laneRelease("us-l-jdoe", 900*time.Hour),           // a pre-lane name
			laneRelease("shop-emp-j-doe", 900*time.Hour),      // a hyphen in the slug
			laneRelease("shop-ci-abc", 900*time.Hour),         // not digits
			laneRelease("shop", 900*time.Hour),                // no lane at all
			laneRelease("shop-emp-jdoe-extra", 900*time.Hour), // a ring member the grammar does not know
			laneRelease("shop-emp-jane", 900*time.Hour),       // control: an attributed lane is deleted
		},
		[]engine.ReleaseSecret{
			laneSecret("us-l-jdoe", map[string]string{"gemaal.io/ttl": "1h"}, time.Time{}),
		})

	p := plan(t, e)

	assert.Equal(t, []string{laneNS + "/shop-emp-jane"}, deletedReleases(p))

	kept := keptReasons(p)
	for _, rel := range []string{"us-l-jdoe", "shop-emp-j-doe", "shop-ci-abc", "shop", "shop-emp-jdoe-extra"} {
		assert.Equal(t, engine.KeepUnattributed, kept[laneNS+"/"+rel], rel)
	}

	st := findTenant(t, p, "us-l-jdoe")
	assert.True(t, st.Unattributed)
	assert.Zero(t, st.TTL)
	assert.Equal(t, "none", st.TTLSource, "not even its own ttl label gives it a TTL")
	assert.False(t, st.Expired(now.Add(10000*time.Hour)))
}

// Apply re-authorizes: a plan that somehow proposes deleting an
// unattributed tenant is refused whole, nothing is uninstalled.
func TestByLaneApplyRefusesAnUnattributedDeletion(t *testing.T) {
	e := laneEngine(t, laneConfig(t, ""), []engine.Release{
		laneRelease("us-l-jdoe", 900*time.Hour),
		laneRelease("shop-emp-jane", 900*time.Hour),
	}, nil)

	p := plan(t, e)
	require.Equal(t, []string{laneNS + "/shop-emp-jane"}, deletedReleases(p))

	tenant := engine.Tenant{Namespace: laneNS, Release: "us-l-jdoe"}
	p.Delete = append(p.Delete, engine.Action{
		Item: engine.Item{Kind: engine.KindHelmRelease, Tenant: tenant, ID: laneNS + "/us-l-jdoe"},
		Rule: engine.RuleTTLExpired,
	})

	helm := e.Helm.(*fakeHelm)

	_, err := e.Apply(context.Background(), p, true, "test")
	require.ErrorIs(t, err, engine.ErrOutOfReach)
	assert.Empty(t, helm.uninstalled, "one unauthorized action fails the whole plan before any deletion")
}

// A lane whose tier the configuration has no TTL for is reported and kept.
func TestByLaneLaneTierNotConfiguredIsReportedAndKept(t *testing.T) {
	cfg, err := config.Parse([]byte(`
tiers:
  ci:
    ttl: 2h
  test:
    byLane: true
awsRegion: eu-example-1
tierLabel: example.com/tier
`))
	require.NoError(t, err)

	e := laneEngine(t, cfg, []engine.Release{
		laneRelease("shop-emp-jdoe", 900*time.Hour), // employee has no tier here
		laneRelease("shop-ci-1", 900*time.Hour),
	}, nil)

	p := plan(t, e)

	assert.Equal(t, []string{laneNS + "/shop-ci-1"}, deletedReleases(p))
	assert.Equal(t, engine.KeepLaneTierUnconfigured, keptReasons(p)[laneNS+"/shop-emp-jdoe"])

	require.Len(t, p.Problems, 1)
	assert.Equal(t, laneNS+"/shop-emp-jdoe", p.Problems[0].Target)
	assert.Contains(t, p.Problems[0].Err, `tier "employee"`)

	// And Apply will not take it even if the plan is edited.
	p.Delete = append(p.Delete, engine.Action{
		Item: engine.Item{Kind: engine.KindHelmRelease, Tenant: engine.Tenant{Namespace: laneNS, Release: "shop-emp-jdoe"}, ID: laneNS + "/shop-emp-jdoe"},
		Rule: engine.RuleTTLExpired,
	})

	_, err = e.Apply(context.Background(), p, true, "test")
	require.ErrorIs(t, err, engine.ErrOutOfReach)
}

// A lane tier that is itself by-lane has no TTL to lend.
func TestByLaneLaneTierThatIsByLaneIsAProblem(t *testing.T) {
	cfg, err := config.Parse([]byte(`
tiers:
  employee:
    byLane: true
  test:
    byLane: true
awsRegion: eu-example-1
tierLabel: example.com/tier
`))
	require.NoError(t, err)

	p := plan(t, laneEngine(t, cfg, []engine.Release{laneRelease("shop-emp-jdoe", 900*time.Hour)}, nil))

	assert.Empty(t, deletedReleases(p))
	assert.Equal(t, engine.KeepLaneTierUnconfigured, keptReasons(p)[laneNS+"/shop-emp-jdoe"])
}

// The existing tiers behave as before: no lane reading, same TTLs, same
// reasons.
func TestByLaneLeavesOrdinaryTiersAlone(t *testing.T) {
	kube := &fakeKube{
		namespaces: []engine.Namespace{{Name: "emp-jdoe", Tier: "employee"}, {Name: "ci-x", Tier: "ci"}},
		secrets:    map[string][]engine.ReleaseSecret{},
	}
	helm := &fakeHelm{releases: map[string][]engine.Release{
		// not lane-shaped names: an ordinary tier does not care
		"emp-jdoe": {{Namespace: "emp-jdoe", Name: "myapp", Updated: now.Add(-15 * time.Hour)}},
		"ci-x":     {{Namespace: "ci-x", Name: "r1-a1", Updated: now.Add(-3 * time.Hour)}},
	}, uninstallErr: map[string]error{}}

	p := plan(t, newEngine(laneConfig(t, ""), kube, helm, nil, nil))

	assert.Equal(t, []string{"ci-x/r1-a1", "emp-jdoe/myapp"}, deletedReleases(p))

	for _, st := range p.Tenants {
		assert.Equal(t, "tier-default", st.TTLSource)
		assert.False(t, st.Unattributed)
		assert.Empty(t, st.Lane)
	}
}

// A wake touches no helm release: its last-activity stamp is the lane's
// age when it is newer.
func TestLastActivityStampExtendsTheAge(t *testing.T) {
	e := laneEngine(t, laneConfig(t, ""),
		[]engine.Release{
			laneRelease("shop-emp-woken", 20*time.Hour), // helm 20h ago, woken 1h ago
			laneRelease("shop-emp-stale", 20*time.Hour), // helm 20h ago, a stamp older than helm
			laneRelease("shop-emp-plain", 20*time.Hour), // helm 20h ago, no stamp
		},
		[]engine.ReleaseSecret{
			laneSecret("shop-emp-woken", nil, now.Add(-time.Hour)),
			laneSecret("shop-emp-stale", nil, now.Add(-30*time.Hour)),
		})

	p := plan(t, e)

	assert.Equal(t, []string{laneNS + "/shop-emp-plain", laneNS + "/shop-emp-stale"}, deletedReleases(p))
	assert.Equal(t, engine.KeepWithinTTL, keptReasons(p)[laneNS+"/shop-emp-woken"])

	woken := findTenant(t, p, "shop-emp-woken")
	assert.Equal(t, now.Add(-time.Hour), woken.LastActivity, "age = now - max(helm updated, last-activity)")
	assert.Equal(t, now.Add(-time.Hour), woken.ActivityStamp)
	assert.Equal(t, now.Add(-20*time.Hour), findTenant(t, p, "shop-emp-stale").LastActivity)
}

// The stamp on any ring member counts, and it applies to every tier.
func TestLastActivityStampOnAnyRingMemberAndInAnyTier(t *testing.T) {
	kube := &fakeKube{
		namespaces: []engine.Namespace{{Name: "emp-jdoe", Tier: "employee"}},
		secrets: map[string][]engine.ReleaseSecret{"emp-jdoe": {
			helmSecret("emp-jdoe", "myapp", 1, nil),
			func() engine.ReleaseSecret {
				s := helmSecret("emp-jdoe", "myapp-db", 1, nil)
				s.Annotations = map[string]string{"gemaal.io/last-activity": now.Add(-time.Hour).Format(time.RFC3339)}

				return s
			}(),
		}},
	}
	helm := &fakeHelm{releases: map[string][]engine.Release{"emp-jdoe": {
		{Namespace: "emp-jdoe", Name: "myapp", Updated: now.Add(-20 * time.Hour)},
		{Namespace: "emp-jdoe", Name: "myapp-db", Updated: now.Add(-20 * time.Hour)},
	}}, uninstallErr: map[string]error{}}

	p := plan(t, newEngine(laneConfig(t, ""), kube, helm, nil, nil))

	assert.Empty(t, deletedReleases(p))
}

// A stamp that does not parse, or lies in the future, holds the tenant
// and says so: never "assume it is old".
func TestLastActivityStampGarbageHoldsTheTenant(t *testing.T) {
	bad := laneSecret("shop-emp-junk", nil, time.Time{})
	bad.Annotations = map[string]string{"gemaal.io/last-activity": "yesterday"}

	future := laneSecret("shop-emp-soon", nil, now.Add(24*time.Hour))

	e := laneEngine(t, laneConfig(t, ""),
		[]engine.Release{laneRelease("shop-emp-junk", 900*time.Hour), laneRelease("shop-emp-soon", 900*time.Hour)},
		[]engine.ReleaseSecret{bad, future})

	p := plan(t, e)

	assert.Empty(t, deletedReleases(p))
	assert.Equal(t, engine.KeepLedgerUnparseable, keptReasons(p)[laneNS+"/shop-emp-junk"])
	assert.Equal(t, engine.KeepLedgerUnparseable, keptReasons(p)[laneNS+"/shop-emp-soon"])

	var targets []string

	for _, pr := range p.Problems {
		if pr.Target != "/test/" { // the unwired ssm client of the fixture
			targets = append(targets, pr.Target)
		}
	}

	assert.Equal(t, []string{laneNS + "/shop-emp-junk", laneNS + "/shop-emp-soon"}, targets)
}

func sleepHold(until time.Time) map[string]string {
	v := engine.FormatKeepUntil(until)

	return map[string]string{"gemaal.io/keep-until": v, "gemaal.io/sleep-hold": v}
}

// A slept lane is held by its keep-until, never by age alone; once the
// hold has run out the age rule applies and the lane goes.
func TestSleepHoldHoldsASleptLaneUntilItsKeepUntil(t *testing.T) {
	sleptAt := now.Add(-2 * 24 * time.Hour) // slept two days ago: hold of 7d runs to now+5d

	e := laneEngine(t, laneConfig(t, ""),
		[]engine.Release{
			laneRelease("shop-emp-slept", 100*time.Hour), // idle far beyond 14h
			laneRelease("shop-emp-over", 300*time.Hour),
		},
		[]engine.ReleaseSecret{
			laneSecret("shop-emp-slept", sleepHold(sleptAt.Add(7*24*time.Hour)), sleptAt),
			// the hold ran out an hour ago
			laneSecret("shop-emp-over", sleepHold(now.Add(-time.Hour)), now.Add(-7*24*time.Hour-time.Hour)),
		})

	p := plan(t, e)

	assert.Equal(t, []string{laneNS + "/shop-emp-over"}, deletedReleases(p), "expires at its keep-until")
	assert.Equal(t, engine.KeepSleepHold, keptReasons(p)[laneNS+"/shop-emp-slept"])
	assert.True(t, findTenant(t, p, "shop-emp-slept").SleepHeld)
}

// A sleep hold counts for at most hold.max (7 days) past the lane's
// last-activity stamp.
func TestSleepHoldIsCappedAtHoldMax(t *testing.T) {
	e := laneEngine(t, laneConfig(t, ""),
		[]engine.Release{
			laneRelease("shop-emp-long", 300*time.Hour),
			laneRelease("shop-emp-ok", 300*time.Hour),
			laneRelease("shop-emp-person", 300*time.Hour),
			laneRelease("shop-emp-stale", 300*time.Hour),
		},
		[]engine.ReleaseSecret{
			// stamped 8 days ago, hold written for 30 days: capped to
			// stamp+7d = 1 day ago, so it has run out
			laneSecret("shop-emp-long", sleepHold(now.Add(22*24*time.Hour)), now.Add(-8*24*time.Hour)),
			// stamped 1 day ago, 7d hold: 6 days left, within the cap
			laneSecret("shop-emp-ok", sleepHold(now.Add(6*24*time.Hour)), now.Add(-24*time.Hour)),
			// a person's hold, no marker: not ours, never capped
			laneSecret("shop-emp-person", map[string]string{
				"gemaal.io/keep-until": engine.FormatKeepUntil(now.Add(22 * 24 * time.Hour)),
			}, now.Add(-8*24*time.Hour)),
			// a marker that no longer equals keep-until (a person's
			// checkout overwrote it): not ours either
			laneSecret("shop-emp-stale", map[string]string{
				"gemaal.io/keep-until": engine.FormatKeepUntil(now.Add(22 * 24 * time.Hour)),
				"gemaal.io/sleep-hold": engine.FormatKeepUntil(now.Add(6 * 24 * time.Hour)),
			}, now.Add(-8*24*time.Hour)),
		})

	p := plan(t, e)

	assert.Equal(t, []string{laneNS + "/shop-emp-long"}, deletedReleases(p))

	kept := keptReasons(p)
	assert.Equal(t, engine.KeepSleepHold, kept[laneNS+"/shop-emp-ok"])
	assert.Equal(t, engine.KeepUntilHolds, kept[laneNS+"/shop-emp-person"])
	assert.Equal(t, engine.KeepUntilHolds, kept[laneNS+"/shop-emp-stale"])
}

// A hold with no stamp (a client that does not stamp) is capped from helm's
// last-updated time in a by-lane namespace, and the plan says so.
func TestSleepHoldWithoutAStampIsCappedFromHelmUpdated(t *testing.T) {
	e := laneEngine(t, laneConfig(t, ""),
		[]engine.Release{
			laneRelease("shop-emp-within", 2*24*time.Hour), // helm 2d ago: cap = 5d ahead
			laneRelease("shop-emp-over", 10*24*time.Hour),  // helm 10d ago: cap = 3d ago
		},
		[]engine.ReleaseSecret{
			laneSecret("shop-emp-within", sleepHold(now.Add(4*24*time.Hour)), time.Time{}),
			// written by a sleep three days after the last upgrade: runs
			// a week ahead, further than the cap allows
			laneSecret("shop-emp-over", sleepHold(now.Add(7*24*time.Hour)), time.Time{}),
		})

	p := plan(t, e)

	assert.Equal(t, []string{laneNS + "/shop-emp-over"}, deletedReleases(p))
	assert.Equal(t, engine.KeepSleepHold, keptReasons(p)[laneNS+"/shop-emp-within"])

	for _, rel := range []string{"shop-emp-within", "shop-emp-over"} {
		assert.Equal(t, engine.LegacyHoldNote, findTenant(t, p, rel).SleepHoldNote, rel)
	}

	// With a stamp, the anchor is the newer of the stamp and helm.
	stamped := laneEngine(t, laneConfig(t, ""),
		[]engine.Release{laneRelease("shop-emp-new", 10*24*time.Hour)},
		[]engine.ReleaseSecret{laneSecret("shop-emp-new", sleepHold(now.Add(6*24*time.Hour)), now.Add(-24*time.Hour))})

	sp := plan(t, stamped)
	assert.Empty(t, deletedReleases(sp))
	assert.Empty(t, findTenant(t, sp, "shop-emp-new").SleepHoldNote)
}

// Outside a by-lane namespace an unstamped hold is NOT capped: those
// namespaces carry sleep holds today, and the fallback would expire one
// earlier than it does now.
func TestUnstampedSleepHoldIsNotCappedOutsideByLaneNamespaces(t *testing.T) {
	kube := &fakeKube{
		namespaces: []engine.Namespace{{Name: "emp-jdoe", Tier: "employee"}},
		secrets: map[string][]engine.ReleaseSecret{"emp-jdoe": {
			// helm 10d ago, hold written 3d ago for 7d: 4d left, but 14d
			// past helm updated
			helmSecret("emp-jdoe", "myapp", 1, sleepHold(now.Add(4*24*time.Hour))),
		}},
	}
	helm := &fakeHelm{releases: map[string][]engine.Release{"emp-jdoe": {
		{Namespace: "emp-jdoe", Name: "myapp", Updated: now.Add(-10 * 24 * time.Hour)},
	}}, uninstallErr: map[string]error{}}

	p := plan(t, newEngine(laneConfig(t, ""), kube, helm, nil, nil))

	assert.Empty(t, deletedReleases(p), "held until its keep-until, as before")
	assert.Equal(t, engine.KeepSleepHold, keptReasons(p)["emp-jdoe/myapp"])
	assert.Empty(t, findTenant(t, p, "myapp").SleepHoldNote)
}

// The cap is the configured hold.max, 7 days by default.
func TestSleepHoldCapFollowsHoldMax(t *testing.T) {
	e := laneEngine(t, laneConfig(t, "hold:\n  default: 8h\n  max: 48h\n"),
		[]engine.Release{laneRelease("shop-emp-slept", 300*time.Hour)},
		[]engine.ReleaseSecret{
			laneSecret("shop-emp-slept", sleepHold(now.Add(6*24*time.Hour)), now.Add(-3*24*time.Hour)),
		})

	assert.Equal(t, []string{laneNS + "/shop-emp-slept"}, deletedReleases(plan(t, e)), "stamp+48h is 24h ago")
}

// Everything that held a tenant before still does, with and without a lane.
func TestByLaneKeepsLeaseAndKeepUntilBehaviour(t *testing.T) {
	kube := &fakeKube{
		namespaces: []engine.Namespace{{Name: laneNS, Tier: "test"}},
		secrets: map[string][]engine.ReleaseSecret{laneNS: {
			laneSecret("shop-emp-held", map[string]string{"gemaal.io/keep-until": engine.FormatKeepUntil(now.Add(time.Hour))}, time.Time{}),
			laneSecret("shop-ci-7", map[string]string{"gemaal.io/ttl": "100h"}, time.Time{}),
		}},
		leases: map[string]engine.Lease{
			laneNS + "/gemaal-claim-shop-emp-claimed": {Holder: "ci@host", RenewTime: now.Add(-time.Minute), DurationSeconds: 3600},
		},
	}
	helm := &fakeHelm{releases: map[string][]engine.Release{laneNS: {
		laneRelease("shop-emp-held", 900*time.Hour),
		laneRelease("shop-emp-claimed", 900*time.Hour),
		laneRelease("shop-ci-7", 50*time.Hour), // its own ttl label of 100h wins over the 2h tier
	}}, uninstallErr: map[string]error{}}

	p := plan(t, newEngine(laneConfig(t, ""), kube, helm, nil, nil))

	assert.Empty(t, deletedReleases(p))

	kept := keptReasons(p)
	assert.Equal(t, engine.KeepUntilHolds, kept[laneNS+"/shop-emp-held"])
	assert.Equal(t, engine.KeepClaimLive, kept[laneNS+"/shop-emp-claimed"])
	assert.Equal(t, engine.KeepWithinTTL, kept[laneNS+"/shop-ci-7"])
	assert.Equal(t, "label", findTenant(t, p, "shop-ci-7").TTLSource)
}

// The CNPG orphan sweep reaches a by-lane namespace and attributes the
// databases of every valid lane there, whatever the app and slug.
func TestByLaneNamespaceIsInTheCNPGSweep(t *testing.T) {
	cfg := laneConfig(t, "")
	cfg.AllowList.CNPG = true

	old := 72 * time.Hour

	kube := &fakeKube{namespaces: []engine.Namespace{{Name: laneNS, Tier: "test"}}}
	helm := &fakeHelm{
		releases: map[string][]engine.Release{laneNS: {
			// a live lane: its database objects stay
			laneRelease("shop-emp-live", time.Hour), laneRelease("shop-emp-live-db", time.Hour),
		}},
		uninstallErr: map[string]error{},
	}
	cnpg := &fakeCNPG{objects: map[string][]engine.CNPGObject{laneNS: {
		// the per-lane cluster "<lane>-pg" is the cluster; the objects
		// are attributed by their release, in the one lane grammar
		db(laneNS, "emp-gone-pg-shop", "shop-emp-gone-db", "delete", old),
		role(laneNS, "emp-gone-pg-role", "shop-emp-gone-db", "delete", old),
		db(laneNS, "ci-77-pg-shop", "shop-ci-77-db", "delete", old),
		db(laneNS, "emp-live-pg-shop", "shop-emp-live-db", "delete", old),
		// legacy, no lane: never
		db(laneNS, "legacy-pg", "us-l-jdoe-db", "delete", 900*time.Hour),
	}}}

	e := newEngine(cfg, kube, helm, nil, nil)
	e.CNPG = cnpg

	p := plan(t, e)

	var deleted []string

	for _, a := range p.Delete {
		if a.Item.Kind == engine.KindCNPGDatabase || a.Item.Kind == engine.KindCNPGDatabaseRole {
			deleted = append(deleted, a.Item.ID)
		}
	}

	sort.Strings(deleted)
	assert.Equal(t, []string{
		"cnpg://" + laneNS + "/databaseroles.postgresql.cnpg.io/emp-gone-pg-role",
		"cnpg://" + laneNS + "/databases.postgresql.cnpg.io/ci-77-pg-shop",
		"cnpg://" + laneNS + "/databases.postgresql.cnpg.io/emp-gone-pg-shop",
	}, deleted)

	kept := map[string]engine.KeepReason{}
	for _, k := range p.Keep {
		kept[k.Item.ID] = k.Reason
	}

	pre := "cnpg://" + laneNS + "/databases.postgresql.cnpg.io/"
	assert.Equal(t, engine.KeepReleaseLive, kept[pre+"emp-live-pg-shop"])
	assert.Equal(t, engine.KeepNotEphemeral, kept[pre+"legacy-pg"])

	// and Apply takes the attributed ones
	_, err := e.Apply(context.Background(), p, true, "test")
	require.NoError(t, err)
}

// An orphaned artifact prefix in a by-lane namespace is collected only
// when its tenant name is a lane's.
func TestByLaneOrphanArtifactsNeedALane(t *testing.T) {
	cfg := laneConfig(t, "")
	cfg.AllowList.S3Buckets = []string{"example-test"}

	old := now.Add(-100 * time.Hour)
	s3 := &fakeS3{objects: map[string][]engine.Object{"example-test": {
		{Key: laneNS + "/shop-emp-gone/blob", LastModified: old},
		{Key: laneNS + "/shop-ci-9/blob", LastModified: old},
		{Key: laneNS + "/legacy-thing/blob", LastModified: old},
		{Key: laneNS + "/shop-emp-live/blob", LastModified: old},
	}}}

	kube := &fakeKube{namespaces: []engine.Namespace{{Name: laneNS, Tier: "test"}}}
	helm := &fakeHelm{
		releases:     map[string][]engine.Release{laneNS: {laneRelease("shop-emp-live", time.Hour)}},
		uninstallErr: map[string]error{},
	}

	p := plan(t, newEngine(cfg, kube, helm, nil, s3))

	var deleted []string

	for _, a := range p.Delete {
		if a.Item.Kind == engine.KindS3Prefix {
			deleted = append(deleted, a.Item.ID)
		}
	}

	sort.Strings(deleted)
	assert.Equal(t, []string{
		"s3://example-test/" + laneNS + "/shop-ci-9/",
		"s3://example-test/" + laneNS + "/shop-emp-gone/",
	}, deleted)

	kept := map[string]engine.KeepReason{}
	for _, k := range p.Keep {
		kept[k.Item.ID] = k.Reason
	}

	assert.Equal(t, engine.KeepUnattributed, kept["s3://example-test/"+laneNS+"/legacy-thing/"])
}
