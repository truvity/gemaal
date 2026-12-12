package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/truvity/gemaal/pkg/harness"
	"github.com/truvity/gemaal/pkg/identity"
	"github.com/truvity/gemaal/pkg/lane"
)

func TestSetPlaceholdersExpandInEveryFlagOutsideLaneMode(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp",
		"--chart", "app.tgz", "--infra-chart", "infra.tgz", "--db-chart", "db.tgz",
		"--set", "shared.host={release}-pg.{namespace}",
		"--infra-set", "infra.name={release}-queue",
		"--app-set", "app.ns={namespace}",
		"--db-set", "db.owner={release}",
	)
	require.NoError(t, err)

	assert.Equal(t, []string{"--set db.owner=myapp"}, releaseValueArgs(t, s, "myapp-db"), "--db-set expands")
	assert.Equal(t, []string{"--set shared.host=myapp-pg.emp-jdoe", "--set infra.name=myapp-queue"},
		releaseValueArgs(t, s, "myapp-infra"), "--set and --infra-set expand")
	assert.Equal(t, []string{"--set shared.host=myapp-pg.emp-jdoe", "--set app.ns=emp-jdoe"},
		releaseValueArgs(t, s, "myapp"), "--set and --app-set expand")
}

func TestSetPlaceholdersExpandTheLaneInLaneMode(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	s := stubTheRunner(t)
	s.on("helm version", "v4.3.0")
	s.on("kubectl get deployments,statefulsets -n acme-shop-customer-test -o json", runningLaneJSON)
	quietCluster(s)

	_, err := runCLI(t, "up", "--config", writeLanesYAML(t, ""), "--app", "myapp",
		"--chart", "app.tgz", "--infra-chart", "infra.tgz",
		"--set", "lane={lane}", "--app-set", "host={release}-infra-pg.{namespace}")
	require.NoError(t, err)

	assert.Equal(t, []string{"--set lane=emp-jdoe", "--set host=myapp-emp-jdoe-infra-pg.acme-shop-customer-test"},
		releaseValueArgs(t, s, "myapp-emp-jdoe"))
}

func TestSetPlaceholderKeyIsNeverExpanded(t *testing.T) {
	got, err := expandSetEntry("set", "a.{lane}.b={release}", harness.Tenant{Namespace: "ns", Release: "rel", Lane: "emp-jdoe"})
	require.NoError(t, err)
	assert.Equal(t, "a.{lane}.b=rel", got, "only the value is expanded")

	got, err = expandSetEntry("set", "{bogus}=x", harness.Tenant{})
	require.NoError(t, err, "a brace in the key is not a placeholder")
	assert.Equal(t, "{bogus}=x", got)
}

func TestSetPlaceholderLaneOutsideLaneModeIsRefusedNamingTheFlag(t *testing.T) {
	clearTenantEnv(t)

	s := stubTheRunner(t)

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp", "--chart", "app.tgz", "--infra-chart", "infra.tgz",
		"--infra-set", "k={lane}")
	require.ErrorContains(t, err, "--infra-set")
	require.ErrorContains(t, err, "{lane} needs lane mode")
	assert.Empty(t, s.calls)
}

func TestSetWithoutPlaceholdersIsPassedByteForByte(t *testing.T) {
	tenant := harness.Tenant{Namespace: "ns", Release: "rel", Lane: "emp-jdoe"}

	for _, entry := range []string{
		"a=b", "a=", "a", "a=b=c", "k=}x}", "k=x y\\,z", "k=https://h/p?q=1&r=2", "k=h\u00e9llo",
	} {
		got, err := expandSetEntry("set", entry, tenant)
		require.NoError(t, err, entry)
		assert.Equal(t, entry, got, entry)
	}

	// A value with a second "=" keeps everything after the first.
	got, err := expandSetEntry("set", "a={release}=c", tenant)
	require.NoError(t, err)
	assert.Equal(t, "a=rel=c", got)
}

func TestSetHelmListLiteralsPassByteForByte(t *testing.T) {
	for _, tenant := range []harness.Tenant{
		{Namespace: "ns", Release: "rel", Lane: "emp-jdoe"},
		{Namespace: "ns", Release: "rel"},
	} {
		for _, entry := range []string{
			"clientCertificate.additionalOutputFormats={DER}",
			"a={a,b}",
			"a={DER,PEM}",
			"a={}",
		} {
			got, err := expandSetEntry("set", entry, tenant)
			require.NoError(t, err, entry)
			assert.Equal(t, entry, got, "a helm list literal is not a placeholder")
		}
	}
}

func TestSetOtherBracesPassByteForByte(t *testing.T) {
	tenant := harness.Tenant{Namespace: "ns", Release: "rel", Lane: "emp-jdoe"}

	for _, entry := range []string{
		"k={cluster}", "k={x}", "k={Lane}", "k={ lane }", "k={lane", "k=a{lane-b", "k=lane}", "k={", "k={{", "k=}{", "k={{x}}",
	} {
		got, err := expandSetEntry("set", entry, tenant)
		require.NoError(t, err, entry)
		assert.Equal(t, entry, got, "only {lane}, {release} and {namespace} expand; {cluster} is not a placeholder")
	}
}

func TestSetPlaceholderMixedWithAListExpandsOnlyThePlaceholder(t *testing.T) {
	tenant := harness.Tenant{Namespace: "ns", Release: "rel", Lane: "emp-abcde"}

	got, err := expandSetEntry("set", "n={release}-pg,{a,b}", tenant)
	require.NoError(t, err)
	assert.Equal(t, "n=rel-pg,{a,b}", got)

	got, err = expandSetEntry("set", "a={lane}-x", tenant)
	require.NoError(t, err)
	assert.Equal(t, "a=emp-abcde-x", got, "{lane} expands in lane mode")

	got, err = expandSetEntry("set", "a={lane}-{namespace}-{lane}", tenant)
	require.NoError(t, err)
	assert.Equal(t, "a=emp-abcde-ns-emp-abcde", got, "every occurrence expands")
}

func TestUpFreshRefusesABadSetFlagBeforeRemovingAnything(t *testing.T) {
	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")

	// {lane} outside lane mode (here -n/-r name a standing install).
	s := stubTheRunner(t)
	s.on("helm version", "v4.3.0")
	s.on("kubectl get secrets", releaseSecretTable("myapp-emp-jdoe"))

	_, err := runCLI(t, "install", "-n", "emp-jdoe", "-r", "myapp", "--chart", "app.tgz", "--set", "k={lane}")
	require.ErrorContains(t, err, "--set k: {lane} needs lane mode")
	assert.Empty(t, s.calls, "install refuses before helm runs")

	// up --fresh in lane mode: a flag mistake that is checked before the removal.
	s = stubTheRunner(t)
	s.on("helm version", "v4.3.0")
	s.on("kubectl get secrets", releaseSecretTable("myapp-emp-jdoe"))

	_, err = runCLI(t, "up", "--fresh", "--config", writeLanesYAML(t, ""), "--app", "myapp",
		"--chart", "app.tgz", "--infra-set", "k=v")
	require.ErrorContains(t, err, "--infra-set needs --infra-chart")
	assert.Equal(t, -1, indexWith(s.joined(), "helm uninstall"), "the lane is not removed for a bad flag")
}

// {release}-infra-pg must fit Kubernetes' 63 characters for the longest
// release the grammar admits: the placeholder is meant to be extended with
// the infra chart's own suffixes.
func TestLongestValidReleaseLeavesRoomForInfraPg(t *testing.T) {
	const maxLane = "emp-abcdefghijkl" // lane.MaxLen characters

	require.Len(t, maxLane, lane.MaxLen)

	assert.LessOrEqual(t, lane.MaxRelease+len("-infra-pg"), 63, "even a release at the cap leaves room")

	longest := ""

	for n := 1; n <= 80; n++ {
		release, err := harness.ReleaseName("a"+strings.Repeat("b", n-1), maxLane)
		if err != nil {
			break
		}

		longest = release
	}

	require.NotEmpty(t, longest)
	t.Logf("longest valid release %q is %d characters", longest, len(longest))
	assert.LessOrEqual(t, len(longest), lane.MaxRelease)
	assert.LessOrEqual(t, len(longest+"-infra-pg"), 63, "{release}-infra-pg must fit a Kubernetes name")
}
