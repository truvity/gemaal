package harness

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const laneHostsDoc = `hosts:
  app: '{lane}.shop.example.com'
  ssi: '{lane}.ssi.shop.example.com'
gate:
  issuer: access.example.com
  audience: devel:shop
  header: Authorization
  anonymous_roles:
    - ssi
future_field: ignored
`

func TestParseLaneHosts(t *testing.T) {
	h, err := ParseLaneHosts([]byte(laneHostsDoc))
	require.NoError(t, err)

	assert.Equal(t, []string{"app", "ssi"}, h.Roles())
	assert.Equal(t, "Authorization", h.GateHeader())
	assert.Equal(t, "devel:shop", h.Gate.Audience)
	assert.True(t, h.Anonymous("ssi"))
	assert.False(t, h.Anonymous("app"))

	host, err := h.Host("", "emp-jdoe")
	require.NoError(t, err)
	assert.Equal(t, "emp-jdoe.shop.example.com", host, "no role means app")

	host, err = h.Host("ssi", "ci-42")
	require.NoError(t, err)
	assert.Equal(t, "ci-42.ssi.shop.example.com", host)

	_, err = h.Host("nope", "emp-jdoe")
	require.ErrorContains(t, err, "app, ssi")

	_, err = h.Host("app", "jdoe")
	require.Error(t, err, "the lane is validated")

	// The gate header defaults when the installation names none.
	h, err = ParseLaneHosts([]byte("hosts:\n  app: '{lane}.shop.example.com'\n"))
	require.NoError(t, err)
	assert.Equal(t, "Authorization", DefaultGateHeader)
	assert.Equal(t, "Authorization", h.GateHeader(), "not X-Gate-Authorization: that is only what one installation publishes")
}

func TestParseLaneHostsRefuses(t *testing.T) {
	tests := []struct{ name, doc, want string }{
		{"empty", "", "names no host"},
		{"no hosts", "gate: {header: X}", "names no host"},
		{"no placeholder", "hosts:\n  app: shop.example.com", "must be {lane}.<domain>"},
		{"placeholder not first", "hosts:\n  app: 'x.{lane}.example.com'", "must be {lane}.<domain>"},
		{"placeholder twice", "hosts:\n  app: '{lane}.{lane}.example.com'", "must be {lane}.<domain>"},
		{"wildcard domain", "hosts:\n  app: '{lane}.*.example.com'", "not a plain lowercase DNS name"},
		{"not yaml", "hosts: [", "parse lanes.yaml"},
	}

	for _, tc := range tests {
		_, err := ParseLaneHosts([]byte(tc.doc))
		require.ErrorContains(t, err, tc.want, tc.name)
	}
}

func TestLaneHost(t *testing.T) {
	host, err := LaneHost("emp-jdoe", "shop.example.com")
	require.NoError(t, err)
	assert.Equal(t, "emp-jdoe.shop.example.com", host)

	_, err = LaneHost("emp-jdoe", "https://shop.example.com")
	require.Error(t, err)

	_, err = LaneHost("jdoe", "shop.example.com")
	require.Error(t, err)
}

func TestClusterLaneHostsReadsOneConfigMapReadOnly(t *testing.T) {
	s := &stubRunner{}
	s.on("kubectl --context devel get configmap gemaal-lanes -n acme-shop-customer-test", laneHostsDoc, nil)

	c := &Cluster{Runner: s, Kubecontext: "devel"}

	h, err := c.LaneHosts(context.Background(), "acme-shop-customer-test")
	require.NoError(t, err)
	assert.Equal(t, []string{"app", "ssi"}, h.Roles())

	assert.Equal(t, []string{
		`kubectl --context devel get configmap gemaal-lanes -n acme-shop-customer-test -o jsonpath={.data.lanes\.yaml}`,
	}, s.joined())
}

func TestClusterLaneHostsNamesTheMissingConfigMap(t *testing.T) {
	s := &stubRunner{}
	s.on("kubectl get configmap", "", errors.New(`Error from server (NotFound): configmaps "gemaal-lanes" not found`))

	_, err := (&Cluster{Runner: s}).LaneHosts(context.Background(), "acme-shop-customer-test")
	require.ErrorContains(t, err, "no ConfigMap gemaal-lanes in namespace acme-shop-customer-test")

	s = &stubRunner{}
	s.on("kubectl get configmap", "", errors.New("forbidden"))

	_, err = (&Cluster{Runner: s}).LaneHosts(context.Background(), "acme-shop-customer-test")
	require.ErrorContains(t, err, "read ConfigMap gemaal-lanes")
	assert.NotContains(t, err.Error(), "no ConfigMap", "a refusal is not a missing ConfigMap")

	_, err = (&Cluster{Runner: s}).LaneHosts(context.Background(), "Bad_NS")
	require.Error(t, err)
}

func TestLaneStateReadsOnly(t *testing.T) {
	const (
		awake = `{"items":[{"kind":"Deployment","metadata":{"name":"api","annotations":` +
			`{"meta.helm.sh/release-name":"myapp-emp-jdoe"}},"spec":{"replicas":2}}]}`
		slept = `{"items":[{"kind":"Deployment","metadata":{"name":"api","annotations":` +
			`{"meta.helm.sh/release-name":"myapp-emp-jdoe","gemaal.io/replicas-before-sleep":"2"}},"spec":{"replicas":0}}]}`
		hib   = `{"items":[{"metadata":{"name":"emp-jdoe-pg","annotations":{"cnpg.io/hibernation":"on"}}}]}`
		other = `{"items":[{"metadata":{"name":"emp-jane-pg","annotations":{"cnpg.io/hibernation":"on"}}}]}`
	)

	tests := []struct {
		name      string
		workloads string
		clusters  string
		cnpgErr   error
		want      LaneState
	}{
		{"awake", awake, `{"items":[]}`, nil, LaneState{Workloads: 1}},
		{"workload slept", slept, `{"items":[]}`, nil, LaneState{Workloads: 1, Asleep: true}},
		{"database hibernated", `{"items":[]}`, hib, nil, LaneState{Databases: 1, Asleep: true}},
		{"another lane's database is not the lane's", awake, other, nil, LaneState{Workloads: 1}},
		{"nothing", `{"items":[]}`, `{"items":[]}`, nil, LaneState{}},
		{"no CNPG installed", awake, "", errors.New("the server could not find the requested resource"), LaneState{Workloads: 1}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &stubRunner{}
			s.on("kubectl get deployments,statefulsets", tc.workloads, nil)
			s.on("kubectl get clusters.postgresql.cnpg.io", tc.clusters, nil)
			s.on("kubectl get --raw", "", tc.cnpgErr)

			got, err := (&Cluster{Runner: s}).LaneState(context.Background(), "acme-shop-customer-test", "emp-jdoe")
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)

			for _, c := range s.joined() {
				assert.Contains(t, c, "kubectl get ", "a read-only call")
			}
		})
	}
}

func TestLaneStateWarnsWhenTheDatabasesCannotBeRead(t *testing.T) {
	s := &stubRunner{}
	s.on("kubectl get deployments,statefulsets", `{"items":[]}`, nil)
	s.on("kubectl get --raw", "", errors.New("connection refused"))

	got, err := (&Cluster{Runner: s}).LaneState(context.Background(), "acme-shop-customer-test", "emp-jdoe")
	require.NoError(t, err)
	assert.Contains(t, got.Warning, "connection refused")

	_, err = (&Cluster{Runner: s}).LaneState(context.Background(), "acme-shop-customer-test", "jdoe")
	require.Error(t, err)
}
