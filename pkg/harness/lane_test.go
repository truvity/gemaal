package harness

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/truvity/gemaal/pkg/gemaalcfg"
	"github.com/truvity/gemaal/pkg/identity"
)

func TestValidateLane(t *testing.T) {
	tests := []struct {
		lane    string
		wantErr string
	}{
		{"emp-jdoe", ""},
		{"emp-a", ""},
		{"ci-1234567890", ""},
		{"ci-1", ""},
		{"", "empty lane"},
		{"jdoe", `must start with "emp-" or "ci-"`},
		{"ci-12-a2", "ci-<digits>"}, // no attempt suffix, ever
		{"ci-pr12", "ci-<digits>"},  // the sweep grammar is digits
		{"emp-", "RFC1123"},         // prefix alone
		{"emp-JDoe", "RFC1123"},     // uppercase
		{"emp-jdoe-", "RFC1123"},    // trailing dash
		{"emp-" + strings.Repeat("a", 60), "over the 63-character bound"},
		{"emp-" + strings.Repeat("a", 45), "no room left for a component"}, // 49: fits a label, not a release ring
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
	// 45 characters is the longest lane: a one-letter component's
	// "-infra" companion is then exactly Helm's 53.
	lane := "emp-" + strings.Repeat("a", 41)
	require.Len(t, lane, 45)
	require.NoError(t, ValidateLane(lane))

	infra, err := InfraReleaseName("c", lane)
	require.NoError(t, err)
	assert.Len(t, infra, MaxReleaseLen)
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

	// The db form is the engine's sweep grammar (pkg/engine/cnpg.go).
	assert.Regexp(t, `^[a-z]([a-z0-9-]*[a-z0-9])?-(ci-[0-9]+|emp-[a-z]{5})-db$`, db)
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

	// The ring must fit: a component that fits as "<c>-<lane>" but whose
	// "-infra" companion is over 53 is refused up front, not by helm
	// half way through the ring.
	component := strings.Repeat("a", 53-len("-emp-jdoe")-len("-infra")+1)
	_, err = ReleaseName(component, "emp-jdoe")
	require.ErrorContains(t, err, "53-character bound")

	_, err = ReleaseName(component[:len(component)-1], "emp-jdoe")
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
	assert.Equal(t, TierEmployee, Tier("acme-shop-customer-test", "emp-jdoe"))
	assert.Equal(t, TierCI, Tier("acme-shop-customer-test", "ci-123"))
	assert.Equal(t, TierUnknown, Tier("acme-shop-customer-test", ""))

	// Every other namespace keeps TierForNamespace's answer, lane or not.
	assert.Equal(t, TierEmployee, Tier("emp-jdoe", ""))
	assert.Equal(t, TierCI, Tier("ci-myorg-myapp", "emp-jdoe"))
	assert.Equal(t, TierUnknown, Tier("kube-system", "emp-jdoe"))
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
			wantErr: "ci-<digits>",
		},
		{
			name:    "an over-long slug is refused",
			opts:    Options{Chain: chain, Resolver: identity.MapResolver{"j.doe@example.com": strings.Repeat("a", 50)}},
			wantErr: "no room left",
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

func laneOpts() Options {
	chain, resolver := jdoe()

	return Options{Lanes: true, App: "wallet", Chain: chain, Resolver: resolver}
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
		assert.Equal(t, TierEmployee, Tier(got.Namespace, got.Lane))
	})

	t.Run("CI needs no identity at all", func(t *testing.T) {
		clearTenantEnv(t)
		t.Setenv(EnvCIRunID, "5550001")
		t.Setenv(EnvCIRunNumber, "12")
		t.Setenv(EnvCIRunAttempt, "2")

		got, err := Resolve(context.Background(), Options{
			Lanes: true, App: "wallet", Chain: identity.Chain{explodingDriver{}},
			Config: &gemaalcfg.Config{TestNamespace: testNS},
		})
		require.NoError(t, err)
		assert.Equal(t, Tenant{Namespace: testNS, Release: "wallet-ci-5550001", Lane: "ci-5550001"}, got)
		assert.Equal(t, TierCI, Tier(got.Namespace, got.Lane))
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
		o.Lanes = false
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
		o.Lanes = false

		got, err := Resolve(context.Background(), o)
		require.NoError(t, err)
		assert.Equal(t, "wallet-emp-jdoe", got.Release)

		t.Setenv(EnvLanes, "false")

		o.Config = &gemaalcfg.Config{Lanes: true}

		got, err = Resolve(context.Background(), o)
		require.NoError(t, err)
		assert.Equal(t, "wallet", got.Release, "GEMAAL_LANES=false is the per-run way back to today's names")
	})

	t.Run("a garbled switch is refused, not read as off", func(t *testing.T) {
		clearTenantEnv(t)
		t.Setenv(EnvLanes, "yes please")

		o := laneOpts()
		o.Lanes = false

		_, err := Resolve(context.Background(), o)
		require.ErrorContains(t, err, EnvLanes)
	})

	t.Run("the test namespace comes from the environment", func(t *testing.T) {
		clearTenantEnv(t)
		t.Setenv(EnvTestNamespace, "env-shop-customer-test")

		got, err := Resolve(context.Background(), laneOpts())
		require.NoError(t, err)
		assert.Equal(t, "env-shop-customer-test", got.Namespace)
	})

	t.Run("explicit namespace and release still win", func(t *testing.T) {
		clearTenantEnv(t)

		o := laneOpts()
		o.TestNamespace = testNS
		o.Namespace = "from-options"
		o.Release = "custom"

		got, err := Resolve(context.Background(), o)
		require.NoError(t, err)
		assert.Equal(t, Tenant{Namespace: "from-options", Release: "custom", Lane: "emp-jdoe"}, got)

		clearTenantEnv(t)
		t.Setenv(EnvNamespace, "from-env")
		t.Setenv(EnvRelease, "from-env-release")

		o = laneOpts()
		o.TestNamespace = testNS

		got, err = Resolve(context.Background(), o)
		require.NoError(t, err)
		assert.Equal(t, Tenant{Namespace: "from-env", Release: "from-env-release", Lane: "emp-jdoe"}, got)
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
		require.ErrorContains(t, err, "53-character bound")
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
	got, err := ResolveRelease(Options{Lanes: true, App: "wallet"})
	require.NoError(t, err)
	assert.Equal(t, "wallet-ci-77", got)

	// Needs identity: the context-free form says so instead of guessing.
	clearTenantEnv(t)

	_, err = ResolveRelease(Options{Lanes: true, App: "wallet"})
	require.ErrorContains(t, err, "ResolveReleaseContext")

	chain, resolver := jdoe()
	got, err = ResolveReleaseContext(context.Background(), Options{Lanes: true, App: "wallet", Chain: chain, Resolver: resolver})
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
