package harness

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/truvity/gemaal/pkg/gemaalcfg"
	"github.com/truvity/gemaal/pkg/identity"
	lanepkg "github.com/truvity/gemaal/pkg/lane"
)

func TestValidateLane(t *testing.T) {
	// The grammar itself is tested in pkg/lane; this is the harness's
	// adapter, including the messages a caller sees.
	tests := []struct {
		lane    string
		wantErr string
	}{
		{"emp-jdoe", ""},
		{"emp-ab", ""},
		{"emp-abcdefghijkl", ""}, // the longest: 16
		{"ci-1234567890", ""},
		{"ci-1", ""},
		{"emp-dbx", ""},
		{"emp-db", ""}, // no hyphen in a slug: no collision with a -db companion
		{"", "empty lane"},
		{"jdoe", `must start with "emp-" or "ci-"`},
		{"emp-a", "bad shape"},        // slug of 1
		{"ci-12-a2", "bad shape"},     // no attempt suffix, ever
		{"ci-pr12", "bad shape"},      // the sweep grammar is digits
		{"emp-", "bad shape"},         // prefix alone
		{"emp-JDoe", "bad shape"},     // uppercase
		{"emp-jdoe-", "bad shape"},    // trailing dash
		{"emp-abcde-db", "bad shape"}, // a slug has no hyphen, so no companion suffix
		{"emp-abcde-infra", "bad shape"},
		{"emp-" + strings.Repeat("a", 60), "too long"},
		{"emp-" + strings.Repeat("a", 36), "too long"},
		{"emp-abcdefghijklm", "too long"}, // 17
	}

	for _, tt := range tests {
		t.Run(tt.lane, func(t *testing.T) {
			err := ValidateLane(tt.lane)
			if tt.wantErr == "" {
				require.NoError(t, err)

				return
			}

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestValidateLaneLongestLaneStillFitsARing(t *testing.T) {
	// 16 characters is the longest lane: its Cluster <lane>-pg is 19, and
	// the grants Job <lane>-pg-<component>-<lane>-grants is 2*16 + c + 12.
	lane := "emp-" + strings.Repeat("a", 12)
	require.Len(t, lane, 16)
	require.NoError(t, ValidateLane(lane))

	// The Wallet: component "wallet" gives a 50-character grants Job.
	r, err := ReleaseName("wallet", lane)
	require.NoError(t, err)
	assert.Equal(t, "wallet-"+lane, r)

	// A one-letter component leaves the most room: still fits.
	infra, err := InfraReleaseName("c", lane)
	require.NoError(t, err)
	assert.Equal(t, "c-"+lane+"-infra", infra)
}

func TestReleaseNames(t *testing.T) {
	app, err := ReleaseName("wallet", "emp-jdoe")
	require.NoError(t, err)
	assert.Equal(t, "wallet-emp-jdoe", app)

	infra, err := InfraReleaseName("wallet", "emp-jdoe")
	require.NoError(t, err)
	assert.Equal(t, "wallet-emp-jdoe-infra", infra)

	db, err := DBReleaseName("wallet", "ci-9876543210")
	require.NoError(t, err)
	assert.Equal(t, "wallet-ci-9876543210-db", db)

	// The db form is the engine's sweep grammar (pkg/engine/cnpg.go), read
	// from the same package.
	_, l, ok := lanepkg.SplitDBRelease(db)
	require.True(t, ok)
	assert.Equal(t, "ci-9876543210", l.Name)
	assert.Equal(t, DBRelease(app), mustDB(t, "wallet", "emp-jdoe"))
	assert.Equal(t, InfraRelease(app), infra)
}

func mustDB(t *testing.T, component, lane string) string {
	t.Helper()

	r, err := DBReleaseName(component, lane)
	require.NoError(t, err)

	return r
}

func TestReleaseNameRejects(t *testing.T) {
	_, err := ReleaseName("Wallet", "emp-jdoe")
	require.ErrorContains(t, err, "RFC1123")

	_, err = ReleaseName("", "emp-jdoe")
	require.ErrorContains(t, err, "empty component")

	_, err = ReleaseName("wallet", "jdoe")
	require.ErrorContains(t, err, "lane")

	_, err = ReleaseName("1wallet", "emp-jdoe")
	require.ErrorContains(t, err, "must start with a letter")

	// Every derived name is checked: the grants Job
	// "<lane>-pg-<component>-<lane>-grants" is 2*8 + c + 12 for emp-jdoe,
	// so c may be 63-28 = 35 before it overflows (the Helm infra release
	// "<c>-emp-jdoe-infra" = c + 15 would allow 38).
	longest := strings.Repeat("a", 35)
	_, err = ReleaseName(longest, "emp-jdoe")
	require.NoError(t, err)

	_, err = ReleaseName(longest+"a", "emp-jdoe")
	require.ErrorContains(t, err, "grants Job")
	require.ErrorContains(t, err, "emp-jdoe-pg-"+longest+"a-emp-jdoe-grants")
	require.ErrorContains(t, err, "64 characters")

	// ... and Helm's own bound still applies for a ring member.
	_, err = ReleaseName(strings.Repeat("a", 60), "emp-jdoe")
	require.Error(t, err)
}

func TestReleaseNameWalletGrantsJobAtTheLongestLane(t *testing.T) {
	const lane = "emp-abcdefghijkl"

	_, err := ReleaseName("wallet", lane)
	require.NoError(t, err)

	n, err := lanepkg.Spec{App: "wallet", Lane: lane}.Names()
	require.NoError(t, err)
	assert.Len(t, n.GrantsJob, 50)
}

func TestGemaalYAMLNamesAreChecked(t *testing.T) {
	clearTenantEnv(t)

	o := laneOpts()
	o.Config = &gemaalcfg.Config{Names: []lanepkg.Pattern{{Pattern: "{release}-statistics", Max: 20}}}

	_, err := Resolve(context.Background(), o)
	require.ErrorContains(t, err, "pattern {release}-statistics")
	require.ErrorContains(t, err, "over the 20-character limit")

	o.Config = &gemaalcfg.Config{Names: []lanepkg.Pattern{{Pattern: "{release}-stat"}}}

	_, err = Resolve(context.Background(), o)
	require.NoError(t, err)
}

func TestReleaseInLane(t *testing.T) {
	tests := []struct {
		release string
		lane    string
		want    bool
	}{
		{"wallet-emp-jdoe", "emp-jdoe", true},
		{"wallet-emp-jdoe-infra", "emp-jdoe", true},
		{"wallet-emp-jdoe-db", "emp-jdoe", true},
		{"my-wallet-ci-12", "ci-12", true}, // a hyphenated component
		{"wallet-emp-jdoe", "emp-jane", false},
		{"wallet-ci-12", "ci-2", false},   // hyphen delimits: 12 is not 2
		{"wallet-ci-212", "ci-12", false}, // ... and not a suffix of 212
		{"wallet-emp-jdoe-cache", "emp-jdoe", false},
		{"emp-jdoe", "emp-jdoe", false}, // no component: not a release of a component
		{"wallet", "emp-jdoe", false},   // a standing release, no lane
		{"wallet-emp-jdoe", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.release+"/"+tt.lane, func(t *testing.T) {
			assert.Equal(t, tt.want, ReleaseInLane(tt.release, tt.lane))
		})
	}
}

func TestTierForLaneAndTier(t *testing.T) {
	assert.Equal(t, TierEmployee, TierForLane("emp-jdoe"))
	assert.Equal(t, TierCI, TierForLane("ci-123"))
	assert.Equal(t, TierUnknown, TierForLane("jdoe"))
	assert.Equal(t, TierUnknown, TierForLane(""))

	// A -test namespace names no one: the lane decides.
	assert.Equal(t, TierEmployee, Tenant{Namespace: "acme-shop-customer-test", Lane: "emp-jdoe"}.Tier())
	assert.Equal(t, TierCI, Tenant{Namespace: "acme-shop-customer-test", Lane: "ci-123"}.Tier())
	assert.Equal(t, TierUnknown, Tenant{Namespace: "acme-shop-customer-test", Lane: ""}.Tier())

	// Every other namespace keeps TierForNamespace's answer, lane or not.
	assert.Equal(t, TierEmployee, Tenant{Namespace: "emp-jdoe", Lane: ""}.Tier())
	assert.Equal(t, TierCI, Tenant{Namespace: "ci-myorg-myapp", Lane: "emp-jdoe"}.Tier())
	assert.Equal(t, TierUnknown, Tenant{Namespace: "kube-system", Lane: "emp-jdoe"}.Tier())
}

func TestValidateTestNamespace(t *testing.T) {
	require.NoError(t, ValidateTestNamespace("acme-shop-customer-test"))
	require.ErrorContains(t, ValidateTestNamespace("acme-shop-customer"), `must end in "-test"`)
	require.ErrorContains(t, ValidateTestNamespace("-test"), "RFC1123")
	require.ErrorContains(t, ValidateTestNamespace("Acme-test"), "RFC1123")
	require.Error(t, ValidateTestNamespace(strings.Repeat("a", 60)+"-test"))
}

func TestResolveLaneLadder(t *testing.T) {
	chain, resolver := jdoe()

	tests := []struct {
		name    string
		env     map[string]string
		opts    Options
		want    string
		wantErr string
	}{
		{
			name: "options wins over everything",
			env:  map[string]string{EnvLane: "emp-env", EnvCIRunID: "42"},
			opts: Options{Lane: "emp-opts", Chain: identity.Chain{explodingDriver{}}},
			want: "emp-opts",
		},
		{
			name: "env wins over CI and identity",
			env:  map[string]string{EnvLane: "emp-env", EnvCIRunID: "42"},
			opts: Options{Chain: identity.Chain{explodingDriver{}}},
			want: "emp-env",
		},
		{
			name: "CI lane is the run id, with no attempt",
			env:  map[string]string{EnvCIRunID: "123456", EnvCIRunNumber: "7", EnvCIRunAttempt: "3"},
			opts: Options{Chain: identity.Chain{explodingDriver{}}},
			want: "ci-123456",
		},
		{
			name: "a re-run reuses the lane",
			env:  map[string]string{EnvCIRunID: "123456", EnvCIRunAttempt: "2"},
			opts: Options{Chain: identity.Chain{explodingDriver{}}},
			want: "ci-123456",
		},
		{
			name: "identity rung: emp-<slug>",
			opts: Options{Chain: chain, Resolver: resolver},
			want: "emp-jdoe",
		},
		{
			name: "identity map in config",
			opts: Options{Chain: chain, Config: &gemaalcfg.Config{Identity: gemaalcfg.Identity{
				Emails: map[string]string{"j.doe@example.com": "jdoe"},
			}}},
			want: "emp-jdoe",
		},
		{
			name:    "a bad override is refused",
			opts:    Options{Lane: "jdoe"},
			wantErr: "lane",
		},
		{
			name:    "a non-numeric CI run id is refused",
			env:     map[string]string{EnvCIRunID: "abc"},
			wantErr: "bad shape",
		},
		{
			name:    "an over-long slug is refused",
			opts:    Options{Chain: chain, Resolver: identity.MapResolver{"j.doe@example.com": strings.Repeat("a", 50)}},
			wantErr: "too long",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearTenantEnv(t)

			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			got, err := ResolveLane(context.Background(), tt.opts)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func ptr[T any](v T) *T { return &v }

func identityChain() identity.Chain {
	c, _ := jdoe()

	return c
}

func identityResolver() identity.Resolver {
	_, r := jdoe()

	return r
}

func laneOpts() Options {
	chain, resolver := jdoe()

	return Options{Lanes: ptr(true), App: "wallet", Chain: chain, Resolver: resolver}
}

func TestResolveLaneModeOffChangesNothing(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(EnvCIRunID, "99")
	t.Setenv(EnvCIRunNumber, "7")
	t.Setenv(EnvCIRunAttempt, "2")

	chain, resolver := jdoe()

	// A testNamespace and a lane in the environment are inert until the
	// switch is on: dms and eudi resolve exactly as before.
	got, err := Resolve(context.Background(), Options{
		App: "wallet", Chain: chain, Resolver: resolver,
		TestNamespace: "acme-shop-customer-test",
		Config:        &gemaalcfg.Config{TestNamespace: "acme-shop-customer-test"},
	})
	require.NoError(t, err)
	assert.Equal(t, Tenant{Namespace: "emp-jdoe", Release: "r7-a2"}, got)
	assert.Empty(t, got.Lane)
}

func TestResolveLaneMode(t *testing.T) {
	const testNS = "acme-shop-customer-test"

	t.Run("employee, with the test namespace", func(t *testing.T) {
		clearTenantEnv(t)

		o := laneOpts()
		o.TestNamespace = testNS

		got, err := Resolve(context.Background(), o)
		require.NoError(t, err)
		assert.Equal(t, Tenant{Namespace: testNS, Release: "wallet-emp-jdoe", Lane: "emp-jdoe"}, got)
		assert.Equal(t, TierEmployee, got.Tier())
	})

	t.Run("CI needs no identity at all", func(t *testing.T) {
		clearTenantEnv(t)
		t.Setenv(EnvCIRunID, "5550001")
		t.Setenv(EnvCIRunNumber, "12")
		t.Setenv(EnvCIRunAttempt, "2")

		got, err := Resolve(context.Background(), Options{
			Lanes: ptr(true), App: "wallet", Chain: identity.Chain{explodingDriver{}},
			Config: &gemaalcfg.Config{TestNamespace: testNS},
		})
		require.NoError(t, err)
		assert.Equal(t, Tenant{Namespace: testNS, Release: "wallet-ci-5550001", Lane: "ci-5550001"}, got)
		assert.Equal(t, TierCI, got.Tier())
	})

	t.Run("without a test namespace the personal namespace stays", func(t *testing.T) {
		clearTenantEnv(t)

		got, err := Resolve(context.Background(), laneOpts())
		require.NoError(t, err)
		assert.Equal(t, Tenant{Namespace: "emp-jdoe", Release: "wallet-emp-jdoe", Lane: "emp-jdoe"}, got)
	})

	t.Run("the switch comes from gemaal.yaml", func(t *testing.T) {
		clearTenantEnv(t)

		o := laneOpts()
		o.Lanes = nil
		o.Config = &gemaalcfg.Config{Lanes: true, TestNamespace: testNS}

		got, err := Resolve(context.Background(), o)
		require.NoError(t, err)
		assert.Equal(t, testNS, got.Namespace)
		assert.Equal(t, "wallet-emp-jdoe", got.Release)
	})

	t.Run("the switch comes from the environment, and env false beats the file", func(t *testing.T) {
		clearTenantEnv(t)
		t.Setenv(EnvLanes, "true")

		o := laneOpts()
		o.Lanes = nil

		got, err := Resolve(context.Background(), o)
		require.NoError(t, err)
		assert.Equal(t, "wallet-emp-jdoe", got.Release)

		t.Setenv(EnvLanes, "false")

		o.Config = &gemaalcfg.Config{Lanes: true}

		got, err = Resolve(context.Background(), o)
		require.NoError(t, err)
		assert.Equal(t, "wallet", got.Release, "GEMAAL_LANES=false is the per-run way back to today's names")
	})

	t.Run("a garbled switch warns and falls back to the committed config", func(t *testing.T) {
		clearTenantEnv(t)
		t.Setenv(EnvLanes, "yes please")

		// A repo that never opted in is not broken by it ...
		got, err := Resolve(context.Background(), Options{App: "wallet", Chain: identityChain(), Resolver: identityResolver()})
		require.NoError(t, err)
		assert.Equal(t, "wallet", got.Release)

		// ... and one that did keeps its committed answer.
		o := laneOpts()
		o.Lanes = nil
		o.Config = &gemaalcfg.Config{Lanes: true}

		got, err = Resolve(context.Background(), o)
		require.NoError(t, err)
		assert.Equal(t, "wallet-emp-jdoe", got.Release)
	})

	t.Run("an explicit switch beats the environment and the file", func(t *testing.T) {
		clearTenantEnv(t)
		t.Setenv(EnvLanes, "true")

		o := laneOpts()
		o.Lanes = ptr(false)
		o.Config = &gemaalcfg.Config{Lanes: true}

		got, err := Resolve(context.Background(), o)
		require.NoError(t, err)
		assert.Equal(t, "wallet", got.Release, "--lanes=false switches a committed lanes: true off")
	})

	t.Run("the test namespace comes from the environment", func(t *testing.T) {
		clearTenantEnv(t)
		t.Setenv(EnvTestNamespace, "env-shop-customer-test")

		got, err := Resolve(context.Background(), laneOpts())
		require.NoError(t, err)
		assert.Equal(t, "env-shop-customer-test", got.Namespace)
	})

	t.Run("an explicit release that is not the lane's is refused", func(t *testing.T) {
		clearTenantEnv(t)

		o := laneOpts()
		o.Release = "custom"

		_, err := Resolve(context.Background(), o)
		require.ErrorContains(t, err, `release "custom" (flag) is not a release of lane "emp-jdoe"`)

		clearTenantEnv(t)
		t.Setenv(EnvRelease, "wallet-emp-jane")

		_, err = Resolve(context.Background(), laneOpts())
		require.ErrorContains(t, err, "env GEMAAL_RELEASE")

		// One of the lane's own names is fine, in every ring form.
		for _, r := range []string{"wallet-emp-jdoe", "wallet-emp-jdoe-infra", "wallet-emp-jdoe-db"} {
			o = laneOpts()
			o.Release = r

			got, err := Resolve(context.Background(), o)
			require.NoError(t, err, r)
			assert.Equal(t, r, got.Release)
		}
	})

	t.Run("an explicit namespace that is not the test namespace is refused", func(t *testing.T) {
		clearTenantEnv(t)

		o := laneOpts()
		o.TestNamespace = testNS
		o.Namespace = "from-options"

		_, err := Resolve(context.Background(), o)
		require.ErrorContains(t, err, `namespace "from-options" (flag) is not the installation's test namespace`)

		clearTenantEnv(t)
		t.Setenv(EnvNamespace, "from-env")

		o = laneOpts()
		o.TestNamespace = testNS

		_, err = Resolve(context.Background(), o)
		require.ErrorContains(t, err, "env GEMAAL_NAMESPACE")

		// The test namespace itself is what a child process re-reads from
		// the exported env, and passes.
		clearTenantEnv(t)
		t.Setenv(EnvNamespace, testNS)
		t.Setenv(EnvRelease, "wallet-emp-jdoe")

		o = laneOpts()
		o.TestNamespace = testNS

		got, err := Resolve(context.Background(), o)
		require.NoError(t, err)
		assert.Equal(t, Tenant{Namespace: testNS, Release: "wallet-emp-jdoe", Lane: "emp-jdoe"}, got)
	})

	t.Run("without a test namespace an explicit namespace stands", func(t *testing.T) {
		clearTenantEnv(t)

		o := laneOpts()
		o.Namespace = "kind-fixed"

		got, err := Resolve(context.Background(), o)
		require.NoError(t, err)
		assert.Equal(t, "kind-fixed", got.Namespace)
	})

	t.Run("the override is loud but lets an off-lane value stand", func(t *testing.T) {
		clearTenantEnv(t)
		t.Setenv(EnvLanesOverride, "true")

		o := laneOpts()
		o.TestNamespace = testNS
		o.Namespace = "from-options"
		o.Release = "custom"

		got, err := Resolve(context.Background(), o)
		require.NoError(t, err)
		assert.Equal(t, Tenant{Namespace: "from-options", Release: "custom", Lane: "emp-jdoe"}, got)

		clearTenantEnv(t)

		o.AllowOverrides = true

		_, err = Resolve(context.Background(), o)
		require.NoError(t, err)
	})

	t.Run("an explicit lane wins", func(t *testing.T) {
		clearTenantEnv(t)
		t.Setenv(EnvLane, "emp-other")

		got, err := Resolve(context.Background(), laneOpts())
		require.NoError(t, err)
		assert.Equal(t, "wallet-emp-other", got.Release)
		assert.Equal(t, "emp-other", got.Lane)
	})

	t.Run("a test namespace that is not a -test one is refused", func(t *testing.T) {
		clearTenantEnv(t)

		o := laneOpts()
		o.TestNamespace = "acme-shop-customer"

		_, err := Resolve(context.Background(), o)
		require.ErrorContains(t, err, `must end in "-test"`)
	})

	t.Run("no app is an error naming the way out", func(t *testing.T) {
		clearTenantEnv(t)

		o := laneOpts()
		o.App = ""

		_, err := Resolve(context.Background(), o)
		require.ErrorContains(t, err, "Options.App")
	})

	t.Run("a component too long for its ring is refused", func(t *testing.T) {
		clearTenantEnv(t)

		o := laneOpts()
		o.App = strings.Repeat("a", 45)

		_, err := Resolve(context.Background(), o)
		require.ErrorContains(t, err, "53-character limit")
	})

	t.Run("the identity chain is walked once", func(t *testing.T) {
		clearTenantEnv(t)

		calls := 0
		o := laneOpts()
		o.Chain = identity.Chain{countingDriver{n: &calls}}

		_, err := Resolve(context.Background(), o)
		require.NoError(t, err)
		assert.Equal(t, 1, calls, "lane and personal namespace share one evidence walk")
	})
}

type countingDriver struct{ n *int }

func (countingDriver) Name() string { return "counting" }
func (d countingDriver) Email(context.Context) (string, error) {
	*d.n++

	return "j.doe@example.com", nil
}

func TestResolveReleaseLaneForms(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(EnvCIRunID, "77")

	// Known without identity: the context-free form resolves.
	got, err := ResolveRelease(Options{Lanes: ptr(true), App: "wallet"})
	require.NoError(t, err)
	assert.Equal(t, "wallet-ci-77", got)

	// Needs identity: the context-free form says so instead of guessing.
	clearTenantEnv(t)

	_, err = ResolveRelease(Options{Lanes: ptr(true), App: "wallet"})
	require.ErrorContains(t, err, "ResolveReleaseContext")

	chain, resolver := jdoe()
	got, err = ResolveReleaseContext(context.Background(), Options{Lanes: ptr(true), App: "wallet", Chain: chain, Resolver: resolver})
	require.NoError(t, err)
	assert.Equal(t, "wallet-emp-jdoe", got)

	// Off: the old ladder, untouched.
	got, err = ResolveReleaseContext(context.Background(), Options{App: "wallet"})
	require.NoError(t, err)
	assert.Equal(t, "wallet", got)
}

func TestResolveLaneNamespaceSharesTheWalk(t *testing.T) {
	clearTenantEnv(t)

	calls := 0
	o := laneOpts()
	o.Chain = identity.Chain{countingDriver{n: &calls}}

	ns, lane, err := ResolveLaneNamespace(context.Background(), o)
	require.NoError(t, err)
	assert.Equal(t, "emp-jdoe", ns)
	assert.Equal(t, "emp-jdoe", lane)
	assert.Equal(t, 1, calls)
}

func TestTenantEnvExportsTheLane(t *testing.T) {
	env := Tenant{Namespace: "n-test", Release: "wallet-emp-jdoe", Lane: "emp-jdoe"}.Env("ctx")
	assert.Contains(t, env, EnvLane+"=emp-jdoe")

	env = Tenant{Namespace: "ns", Release: "r"}.Env("")
	assert.NotContains(t, strings.Join(env, " "), EnvLane)
}

func TestResolveReportsWhereEachHalfCameFrom(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(EnvLane, "emp-jdoe")
	t.Setenv(EnvRelease, "wallet-emp-jdoe")

	o := laneOpts()
	o.Namespace = "from-options"

	_, src, err := ResolveWithSources(context.Background(), o)
	require.NoError(t, err)
	assert.Equal(t, Sources{Namespace: "flag", Release: "env GEMAAL_RELEASE", Lane: "env GEMAAL_LANE"}, src)

	clearTenantEnv(t)

	o = laneOpts()
	o.Config = &gemaalcfg.Config{TestNamespace: "acme-shop-customer-test"}

	_, src, err = ResolveWithSources(context.Background(), o)
	require.NoError(t, err)
	assert.Equal(t, "config testNamespace", src.Namespace)
	assert.Equal(t, "derived: <app>-<lane>", src.Release)
	assert.Equal(t, "derived: identity slug", src.Lane)

	t.Setenv(EnvCIRunID, "99")

	_, src, err = ResolveWithSources(context.Background(), o)
	require.NoError(t, err)
	assert.Contains(t, src.Lane, "derived: CI run id")
}

func TestTenantTierReadsTheLaneOnlyInLaneMode(t *testing.T) {
	assert.Equal(t, TierEmployee, Tenant{Namespace: "acme-shop-customer-test", Lane: "emp-jdoe"}.Tier())
	assert.Equal(t, TierUnknown, Tenant{Namespace: "acme-shop-customer-test"}.Tier(), "no lane, no lane mode: the name rule alone")
	assert.Equal(t, TierEmployee, Tenant{Namespace: "emp-jdoe"}.Tier())
}

func TestExecutionIDIsTheLaneInLaneMode(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(EnvCIRunNumber, "7")
	t.Setenv(EnvCIRunAttempt, "2")

	now := time.Unix(0, 0)

	assert.Equal(t, "emp-jdoe", Tenant{Release: "wallet-emp-jdoe", Lane: "emp-jdoe"}.ExecutionID(now))
	assert.Equal(t, "ci-123", Tenant{Release: "wallet-ci-123", Lane: "ci-123"}.ExecutionID(now), "never r<run>-a<n> in lane mode")
	assert.Equal(t, "r7-a2", Tenant{Release: "wallet"}.ExecutionID(now), "lane mode off: today's id")
}

func TestValidateLaneRejectsEmpAndCiSegments(t *testing.T) {
	// A hyphen-free slug cannot hold an "emp" or "ci" segment, so a release
	// name reads as exactly one lane.
	for _, lane := range []string{"emp-ci-5", "emp-jdoe-ci", "emp-emp-x", "emp-a-emp-b", "emp-jean-ciro"} {
		require.Error(t, ValidateLane(lane), lane)
	}

	for _, lane := range []string{"emp-jdoe", "emp-ci5", "emp-jeanciro", "ci-5"} {
		require.NoError(t, ValidateLane(lane), lane)
	}
}

func TestAnExportedReleaseOfAnotherAppIsIgnoredInLaneMode(t *testing.T) {
	t.Setenv(EnvLanes, "true")
	t.Setenv(EnvLane, "emp-jdoe")
	t.Setenv(EnvRelease, "wallet-emp-jdoe")

	release, src, err := ResolveReleaseSource(context.Background(), Options{App: "dms"})
	require.NoError(t, err)
	assert.Equal(t, "dms-emp-jdoe", release, "GEMAAL_RELEASE of another app does not carry over")
	assert.Contains(t, src, SourceDerived)

	// Its own release is honoured.
	t.Setenv(EnvRelease, "dms-emp-jdoe-infra")

	release, _, err = ResolveReleaseSource(context.Background(), Options{App: "dms"})
	require.NoError(t, err)
	assert.Equal(t, "dms-emp-jdoe-infra", release)

	// A flag-given release of another app is refused, not ignored.
	_, _, err = ResolveReleaseSource(context.Background(), Options{App: "dms", Release: "wallet-emp-jdoe"})
	require.ErrorContains(t, err, `not a release of app "dms"`)
}
