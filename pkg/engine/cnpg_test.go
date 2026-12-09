package engine_test

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/truvity/gemaal/pkg/config"
	"github.com/truvity/gemaal/pkg/engine"
)

// fakeCNPG serves CloudNativePG objects from memory and records the
// reclaim patches and deletions in call order.
type fakeCNPG struct {
	objects map[string][]engine.CNPGObject // by namespace
	listErr map[string]error

	calls     []string // "patch <kind> <ns>/<name>" | "delete <kind> <ns>/<name>"
	deleteErr map[string]error
}

func (f *fakeCNPG) ListCNPG(_ context.Context, namespace string) ([]engine.CNPGObject, error) {
	if err := f.listErr[namespace]; err != nil {
		return nil, err
	}

	return f.objects[namespace], nil
}

func (f *fakeCNPG) SetReclaimDelete(_ context.Context, kind engine.Kind, namespace, name string) error {
	f.calls = append(f.calls, "patch "+string(kind)+" "+namespace+"/"+name)

	return nil
}

func (f *fakeCNPG) DeleteCNPG(_ context.Context, kind engine.Kind, namespace, name string) error {
	id := namespace + "/" + name
	if err := f.deleteErr[id]; err != nil {
		return err
	}

	f.calls = append(f.calls, "delete "+string(kind)+" "+id)

	return nil
}

func cnpgConfig(t *testing.T, on bool) *config.Config {
	t.Helper()

	cfg := testConfig(t)
	cfg.AllowList.CNPG = on

	return cfg
}

func db(ns, name, release, reclaim string, age time.Duration) engine.CNPGObject {
	return engine.CNPGObject{
		Kind: engine.KindCNPGDatabase, Namespace: ns, Name: name, Release: release,
		ReclaimPolicy: reclaim, Created: now.Add(-age),
	}
}

func role(ns, name, release, reclaim string, age time.Duration) engine.CNPGObject {
	o := db(ns, name, release, reclaim, age)
	o.Kind = engine.KindCNPGDatabaseRole

	return o
}

// cnpgFixture: one tier-selected namespace with no helm release left,
// holding objects of every shape the sweep must tell apart.
func cnpgFixture() (*fakeKube, *fakeHelm, *fakeCNPG) {
	const ns = "ci-example"

	kube := &fakeKube{namespaces: []engine.Namespace{{Name: ns, Tier: "ci"}}}
	helm := &fakeHelm{
		releases: map[string][]engine.Release{
			// A live ephemeral tenant: its objects stay.
			ns: {{Namespace: ns, Name: "live-ci-7-db", Updated: now.Add(-time.Hour)}},
		},
		uninstallErr: map[string]error{},
	}

	old := 72 * time.Hour

	cnpg := &fakeCNPG{objects: map[string][]engine.CNPGObject{ns: {
		// The orphans of a gone ephemeral tenant: swept, db first.
		db(ns, "primary-pg-shop-ci-42", "shop-ci-42-db", "", old),
		role(ns, "primary-pg-role-shop-ci-42-owner", "shop-ci-42-db", "retain", old),
		role(ns, "primary-pg-role-shop-ci-42-app", "shop-ci-42-db", "delete", old),
		// An employee lane, hyphenated component: swept.
		db(ns, "test-pg-url-short-emp-abcde", "url-short-emp-abcde-db", "delete", old),
		// Any slug of the lane grammar (2-12 of [a-z0-9]) is swept, not
		// only five letters: pkg/lane is the one source of truth.
		db(ns, "test-pg-shop-emp-ab12", "shop-emp-ab12-db", "delete", old),
		db(ns, "test-pg-shop-emp-abcdefghijkl", "shop-emp-abcdefghijkl-db", "delete", old),
		// A live tenant's object: kept, release-live.
		db(ns, "test-pg-live-ci-7", "live-ci-7-db", "delete", old),
		// Orphan within grace: kept.
		db(ns, "test-pg-new-ci-9", "new-ci-9-db", "delete", time.Hour),
		// Primary and preview lanes: NEVER, whatever their age.
		db(ns, "primary-pg-keycloak-primary", "keycloak-primary-db", "retain", 900*time.Hour),
		db(ns, "preview-pg-wallet-alpha", "wallet-alpha-db", "delete", 900*time.Hour),
		// No helm annotation (installed by a GitOps controller): never.
		db(ns, "primary-pg-orders-primary", "", "retain", 900*time.Hour),
		// Near misses of the grammar: never.
		db(ns, "x1", "shop-ci-abc-db", "delete", old),
		db(ns, "x2", "shop-emp-a-db", "delete", old),             // slug of 1
		db(ns, "x3", "shop-emp-abcdefghijklm-db", "delete", old), // slug of 13
		db(ns, "x6", "shop-emp-j-doe-db", "delete", old),         // hyphen in the slug
		db(ns, "x7", "shop-ci-1234567890123-db", "delete", old),  // 13-digit run id
		db(ns, "x4", "shop-ci-42", "delete", old),
		db(ns, "x5", "ci-42-db", "delete", old),
	}}}

	return kube, helm, cnpg
}

func newCNPGEngine(t *testing.T, on bool, kube *fakeKube, helm *fakeHelm, cnpg *fakeCNPG) *engine.Engine {
	t.Helper()

	e := newEngine(cnpgConfig(t, on), kube, helm, nil, nil)
	e.CNPG = cnpg

	return e
}

func TestCNPGSweepTakesOnlyEphemeralOrphansPastGrace(t *testing.T) {
	kube, helm, cnpg := cnpgFixture()

	plan, err := newCNPGEngine(t, true, kube, helm, cnpg).Plan(context.Background(), engine.Narrow{})
	require.NoError(t, err)

	var deleted []string

	for _, a := range plan.Delete {
		if a.Item.Kind == engine.KindCNPGDatabase || a.Item.Kind == engine.KindCNPGDatabaseRole {
			deleted = append(deleted, a.Item.ID)
		}
	}

	sort.Strings(deleted)
	assert.Equal(t, []string{
		"cnpg://ci-example/databaseroles.postgresql.cnpg.io/primary-pg-role-shop-ci-42-app",
		"cnpg://ci-example/databaseroles.postgresql.cnpg.io/primary-pg-role-shop-ci-42-owner",
		"cnpg://ci-example/databases.postgresql.cnpg.io/primary-pg-shop-ci-42",
		"cnpg://ci-example/databases.postgresql.cnpg.io/test-pg-shop-emp-ab12",
		"cnpg://ci-example/databases.postgresql.cnpg.io/test-pg-shop-emp-abcdefghijkl",
		"cnpg://ci-example/databases.postgresql.cnpg.io/test-pg-url-short-emp-abcde",
	}, deleted)

	kept := map[string]engine.KeepReason{}
	for _, k := range plan.Keep {
		kept[k.Item.ID] = k.Reason
	}

	pre := "cnpg://ci-example/databases.postgresql.cnpg.io/"
	assert.Equal(t, engine.KeepReleaseLive, kept[pre+"test-pg-live-ci-7"])
	assert.Equal(t, engine.KeepWithinGrace, kept[pre+"test-pg-new-ci-9"])

	for _, never := range []string{
		"primary-pg-keycloak-primary", "preview-pg-wallet-alpha", "primary-pg-orders-primary",
		"x1", "x2", "x3", "x4", "x5", "x6", "x7",
	} {
		assert.Equal(t, engine.KeepNotEphemeral, kept[pre+never], never)
	}
}

func TestCNPGSweepPatchesReclaimThenDeletesDatabaseBeforeRoles(t *testing.T) {
	kube, helm, cnpg := cnpgFixture()
	eng := newCNPGEngine(t, true, kube, helm, cnpg)

	plan, err := eng.Plan(context.Background(), engine.Narrow{Release: "shop-ci-42"})
	require.NoError(t, err)

	_, err = eng.Apply(context.Background(), plan, true, "loop")
	require.NoError(t, err)

	assert.Equal(t, []string{
		// The Database had no policy (the operator's retain): patched first.
		"patch cnpg-database ci-example/primary-pg-shop-ci-42",
		"delete cnpg-database ci-example/primary-pg-shop-ci-42",
		// Roles after the database; "delete" is not patched again.
		"delete cnpg-database-role ci-example/primary-pg-role-shop-ci-42-app",
		"patch cnpg-database-role ci-example/primary-pg-role-shop-ci-42-owner",
		"delete cnpg-database-role ci-example/primary-pg-role-shop-ci-42-owner",
	}, cnpg.calls)
}

func TestCNPGSweepKeepsRolesWhenTheDatabaseFails(t *testing.T) {
	kube, helm, cnpg := cnpgFixture()
	cnpg.deleteErr = map[string]error{"ci-example/primary-pg-shop-ci-42": errors.New("refused")}

	eng := newCNPGEngine(t, true, kube, helm, cnpg)

	plan, err := eng.Plan(context.Background(), engine.Narrow{Release: "shop-ci-42"})
	require.NoError(t, err)

	_, err = eng.Apply(context.Background(), plan, true, "loop")
	require.Error(t, err)

	for _, c := range cnpg.calls {
		assert.NotContains(t, c, "cnpg-database-role", "no role goes while its database is still there")
	}
}

func TestCNPGSweepOffByDefault(t *testing.T) {
	kube, helm, cnpg := cnpgFixture()

	plan, err := newCNPGEngine(t, false, kube, helm, cnpg).Plan(context.Background(), engine.Narrow{})
	require.NoError(t, err)

	for _, a := range plan.Delete {
		assert.NotEqual(t, engine.KindCNPGDatabase, a.Item.Kind)
		assert.NotEqual(t, engine.KindCNPGDatabaseRole, a.Item.Kind)
	}
}

func TestCNPGDeletionRefusedUnlessAllowListed(t *testing.T) {
	kube, helm, cnpg := cnpgFixture()

	plan, err := newCNPGEngine(t, true, kube, helm, cnpg).Plan(context.Background(), engine.Narrow{Release: "shop-ci-42"})
	require.NoError(t, err)
	require.NotEmpty(t, plan.Delete)

	// The same plan, applied by an engine whose config does not allow
	// the cnpg sweep: refused before anything is touched.
	_, err = newCNPGEngine(t, false, kube, helm, cnpg).Apply(context.Background(), plan, true, "rpc")
	require.ErrorIs(t, err, engine.ErrOutOfReach)
	assert.Empty(t, cnpg.calls)
}

func TestCNPGDeletionRefusesANonEphemeralTenant(t *testing.T) {
	eng := newCNPGEngine(t, true, &fakeKube{}, &fakeHelm{}, &fakeCNPG{})

	plan := &engine.Plan{
		Namespaces: []string{"ci-example"},
		Delete: []engine.Action{{
			Item: engine.Item{
				Kind:   engine.KindCNPGDatabase,
				Tenant: engine.Tenant{Namespace: "ci-example", Release: "keycloak-primary"},
				ID:     "cnpg://ci-example/databases.postgresql.cnpg.io/primary-pg-keycloak-primary",
			},
			Rule: engine.RuleOrphanGrace,
		}},
	}

	_, err := eng.Apply(context.Background(), plan, true, "rpc")
	require.ErrorIs(t, err, engine.ErrOutOfReach, "a tampered plan naming a primary lane is refused")
}

func TestCNPGSweepSkipsDeletingObjectsAndReportsListFailures(t *testing.T) {
	kube, helm, cnpg := cnpgFixture()

	deleting := db("ci-example", "test-pg-gone-ci-5", "gone-ci-5-db", "delete", 90*time.Hour)
	deleting.Deleting = true
	cnpg.objects["ci-example"] = []engine.CNPGObject{deleting}

	kube.namespaces = append(kube.namespaces, engine.Namespace{Name: "emp-broken", Tier: "employee"})
	cnpg.listErr = map[string]error{"emp-broken": errors.New("the server doesn't have a resource type")}

	plan, err := newCNPGEngine(t, true, kube, helm, cnpg).Plan(context.Background(), engine.Narrow{})
	require.NoError(t, err)

	assert.Empty(t, plan.Delete)
	require.Len(t, plan.Keep, 2)

	reasons := []engine.KeepReason{plan.Keep[0].Reason, plan.Keep[1].Reason}
	assert.Contains(t, reasons, engine.KeepDeleting)

	var targets []string
	for _, p := range plan.Problems {
		targets = append(targets, p.Target)
	}

	assert.Contains(t, targets, "cnpg://emp-broken")
}

func TestCNPGSweepWithoutClientIsAProblem(t *testing.T) {
	kube, helm, _ := cnpgFixture()

	plan, err := newEngine(cnpgConfig(t, true), kube, helm, nil, nil).Plan(context.Background(), engine.Narrow{})
	require.NoError(t, err)

	require.NotEmpty(t, plan.Problems)
	assert.Equal(t, "cnpg", plan.Problems[len(plan.Problems)-1].Target)
}
