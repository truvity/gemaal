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

// ringFixture is one expired tenant with all three ring members:
// "shop-ci-42" (the app), "shop-ci-42-infra" and "shop-ci-42-db".
func ringFixture() (*fakeKube, *fakeHelm) {
	const ns = "ci-example"

	kube := &fakeKube{
		namespaces: []engine.Namespace{{Name: ns, Tier: "ci"}},
		secrets: map[string][]engine.ReleaseSecret{
			ns: {
				helmSecret(ns, "shop-ci-42", 1, map[string]string{"gemaal.io/execution-id": "run-app"}),
				helmSecret(ns, "shop-ci-42-infra", 1, map[string]string{"gemaal.io/execution-id": "run-infra"}),
				helmSecret(ns, "shop-ci-42-db", 1, map[string]string{
					"gemaal.io/execution-id": "run-db",
					"gemaal.io/ttl":          "30h",
				}),
			},
		},
	}

	helm := &fakeHelm{
		releases: map[string][]engine.Release{
			ns: {
				{Namespace: ns, Name: "shop-ci-42-db", Updated: now.Add(-50 * time.Hour)},
				{Namespace: ns, Name: "shop-ci-42", Updated: now.Add(-49 * time.Hour)},
				{Namespace: ns, Name: "shop-ci-42-infra", Updated: now.Add(-48 * time.Hour)},
			},
		},
		uninstallErr: map[string]error{},
	}

	return kube, helm
}

func TestViewGroupsTheDatabaseReleaseIntoTheRing(t *testing.T) {
	kube, helm := ringFixture()

	view, err := newEngine(testConfig(t), kube, helm, nil, nil).View(context.Background())
	require.NoError(t, err)

	require.Len(t, view.Tenants, 1, "app, -infra and -db are ONE tenant, not two")

	tenant := view.Tenants[0]
	assert.Equal(t, engine.Tenant{Namespace: "ci-example", Release: "shop-ci-42"}, tenant.Tenant)

	names := make([]string, 0, len(tenant.Releases))
	for _, rel := range tenant.Releases {
		names = append(names, rel.Name)
	}

	assert.Equal(t, []string{"shop-ci-42", "shop-ci-42-infra", "shop-ci-42-db"}, names, "ring order: app, infra, db")

	// The ledger merges in ring order: the app's stamp wins, the db's
	// fills what nobody above it set.
	assert.Equal(t, "run-app", tenant.Ledger.ExecutionID)
	assert.Equal(t, 30*time.Hour, tenant.Ledger.TTL, "a label only the db release carries still counts")
}

func TestTTLIsMeasuredAcrossAllThreeMembers(t *testing.T) {
	kube, helm := ringFixture()

	// A fresh db upgrade is activity on the whole tenant.
	helm.releases["ci-example"][0].Updated = now.Add(-time.Hour)

	plan, err := newEngine(testConfig(t), kube, helm, nil, nil).Plan(context.Background(), engine.Narrow{})
	require.NoError(t, err)

	assert.Equal(t, now.Add(-time.Hour), plan.Tenants[0].LastActivity)
	assert.Empty(t, plan.Delete, "within ttl: none of the three members goes")
}

func TestPlanOrdersTheRingAppInfraDB(t *testing.T) {
	kube, helm := ringFixture()

	plan, err := newEngine(testConfig(t), kube, helm, nil, nil).Plan(context.Background(), engine.Narrow{})
	require.NoError(t, err)

	require.Len(t, plan.Delete, 3)

	got := map[string]int{}
	for _, a := range plan.Delete {
		got[a.Item.ID] = a.Order
	}

	assert.Equal(t, map[string]int{
		"ci-example/shop-ci-42":       0,
		"ci-example/shop-ci-42-infra": 1,
		"ci-example/shop-ci-42-db":    2,
	}, got)

	_, err = newEngine(testConfig(t), kube, helm, nil, nil).Apply(context.Background(), plan, true, "loop")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"ci-example/shop-ci-42",
		"ci-example/shop-ci-42-infra",
		"ci-example/shop-ci-42-db",
	}, helm.uninstalled)
}

func TestApplyStopsTheRingAfterAFailedMember(t *testing.T) {
	kube, helm := ringFixture()
	helm.uninstallErr["ci-example/shop-ci-42"] = errors.New("app refused to go")

	eng := newEngine(testConfig(t), kube, helm, nil, nil)

	plan, err := eng.Plan(context.Background(), engine.Narrow{})
	require.NoError(t, err)

	record, err := eng.Apply(context.Background(), plan, true, "loop")
	require.Error(t, err, "the app failure surfaces")

	assert.Empty(t, helm.uninstalled, "neither -infra nor -db goes while the app may still be connected")

	require.Len(t, record.Results, 3)

	for _, r := range record.Results {
		assert.False(t, r.Executed, r.Action.Item.ID)
		assert.NotEmpty(t, r.Err, r.Action.Item.ID)
	}
}

func TestApplyFailureOfInfraKeepsOnlyTheDB(t *testing.T) {
	kube, helm := ringFixture()
	helm.uninstallErr["ci-example/shop-ci-42-infra"] = errors.New("finalizer stuck")

	eng := newEngine(testConfig(t), kube, helm, nil, nil)

	plan, err := eng.Plan(context.Background(), engine.Narrow{})
	require.NoError(t, err)

	_, err = eng.Apply(context.Background(), plan, true, "loop")
	require.Error(t, err)

	assert.Equal(t, []string{"ci-example/shop-ci-42"}, helm.uninstalled,
		"the app went, the infra failed, so the db stays")
}

func TestDecommissionDrainsTheThreeMemberRing(t *testing.T) {
	kube, helm := ringFixture()

	record, err := newEngine(testConfig(t), kube, helm, nil, nil).
		Decommission(context.Background(), "ci-example", "shop-ci-42", true)
	require.NoError(t, err)
	require.Len(t, record.Results, 3)

	assert.Equal(t, []string{
		"ci-example/shop-ci-42",
		"ci-example/shop-ci-42-infra",
		"ci-example/shop-ci-42-db",
	}, helm.uninstalled)
}

func TestStampKeepUntilReachesTheDatabaseRelease(t *testing.T) {
	kube, helm := ringFixture()

	until := now.Add(4 * time.Hour)
	require.NoError(t, newEngine(testConfig(t), kube, helm, nil, nil).
		StampKeepUntil(context.Background(), engine.Tenant{Namespace: "ci-example", Release: "shop-ci-42"}, until))

	assert.Len(t, kube.labeled, 3, "every ring member carries the hold")
}
