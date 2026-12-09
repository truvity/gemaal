package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeKube is a Runner that behaves like the slice of kubectl sleep and
// wake use, over an in-memory namespace: get (deployments, statefulsets,
// CNPG clusters), annotate and patch --subresource=scale. It records
// every write with its field manager, so tests assert on the state the
// commands leave behind, not just on argv.
type fakeKube struct {
	objs    map[string]*fakeObj // "deployment/name", "cluster/name"
	secrets map[string]*fakeSecret
	noCNPG  bool
	cnpgErr error // the CNPG discovery fails with this (not "not found")
	listErr error // listing the CNPG Clusters fails with this
	writes  []string
	reads   []string
	failOn  string // a write containing this text fails

	neverReady bool // CNPG Clusters never report Ready
}

// fakeSecret is a helm release Secret: its name label is the release.
type fakeSecret struct {
	name    string
	release string
	version int
	labels  map[string]string

	annotations map[string]string
}

type fakeObj struct {
	kind        string // Deployment, StatefulSet, Cluster
	name        string
	release     string // helm release annotation ("" = none)
	instance    string // app.kubernetes.io/instance label
	replicas    *int32
	annotations map[string]string
}

func newFakeKube() *fakeKube {
	return &fakeKube{objs: map[string]*fakeObj{}, secrets: map[string]*fakeSecret{}}
}

// release adds a helm release Secret (one revision of it).
func (f *fakeKube) release(release string, version int) *fakeSecret {
	sec := &fakeSecret{
		name: fmt.Sprintf("sh.helm.release.v1.%s.v%d", release, version), release: release, version: version,
		labels: map[string]string{"owner": "helm", "name": release, "version": fmt.Sprint(version)},

		annotations: map[string]string{},
	}
	f.secrets[sec.name] = sec

	return sec
}

// secretList prints what `kubectl get secrets --show-labels --no-headers`
// prints (a server-side table: no payload ever reaches the client), only
// the Secrets whose release the selector's `name in (...)` names, if any.
func (f *fakeKube) secretList(selector string) string {
	var names []string
	for n := range f.secrets {
		names = append(names, n)
	}

	sort.Strings(names)

	var only map[string]bool

	if _, rest, ok := strings.Cut(selector, "name in ("); ok {
		list, _, _ := strings.Cut(rest, ")")
		only = map[string]bool{}

		for _, r := range strings.Split(list, ",") {
			only[r] = true
		}
	}

	var b strings.Builder

	for _, n := range names {
		sec := f.secrets[n]
		if only != nil && !only[sec.release] {
			continue
		}

		var kv []string
		for k, v := range sec.labels {
			kv = append(kv, k+"="+v)
		}

		sort.Strings(kv)
		fmt.Fprintf(&b, "%s helm.sh/release.v1 1 5m %s\n", sec.name, strings.Join(kv, ","))
	}

	return b.String()
}

// newest is the newest revision's Secret of a release.
func (f *fakeKube) newest(release string) *fakeSecret {
	var best *fakeSecret

	for _, sec := range f.secrets {
		if sec.release == release && (best == nil || sec.version > best.version) {
			best = sec
		}
	}

	return best
}

func (f *fakeKube) put(kind, name, release string, replicas int32) *fakeObj {
	o := &fakeObj{kind: kind, name: name, release: release, annotations: map[string]string{}}
	if kind != "Cluster" {
		o.replicas = &replicas
	}

	f.objs[strings.ToLower(kind)+"/"+name] = o

	return o
}

func (f *fakeKube) replicas(ref string) int32 { return *f.objs[ref].replicas }

func (o *fakeObj) json() map[string]any {
	meta := map[string]any{"name": o.name}

	ann := map[string]string{}
	for k, v := range o.annotations {
		ann[k] = v
	}

	if o.release != "" {
		ann["meta.helm.sh/release-name"] = o.release
	}

	if len(ann) > 0 {
		meta["annotations"] = ann
	}

	if o.instance != "" {
		meta["labels"] = map[string]string{"app.kubernetes.io/instance": o.instance}
	}

	item := map[string]any{"kind": o.kind, "metadata": meta}
	if o.replicas != nil {
		item["spec"] = map[string]any{"replicas": *o.replicas}
	}

	return item
}

func (f *fakeKube) list(kinds ...string) string {
	var refs []string

	for ref, o := range f.objs {
		for _, k := range kinds {
			if o.kind == k {
				refs = append(refs, ref)
			}
		}
	}

	sort.Strings(refs)

	items := []any{}
	for _, ref := range refs {
		items = append(items, f.objs[ref].json())
	}

	b, _ := json.Marshal(map[string]any{"kind": "List", "items": items})

	return string(b)
}

// pollMark prefixes the timeline entry of a Cluster poll in fakeKube.writes.
const pollMark = "poll "

// cluster is one CNPG Cluster as `kubectl get -o json` prints it: Ready
// unless the test says it never comes back (neverReady).
func (f *fakeKube) cluster(name string) (string, error) {
	o, ok := f.objs["cluster/"+name]
	if !ok {
		return "", fmt.Errorf("fakeKube: no cluster %s", name)
	}

	f.writes = append(f.writes, pollMark+name) // ordering only: a read between the writes

	item := o.json()
	status := "True"

	if f.neverReady {
		status = "False"
	}

	item["status"] = map[string]any{"conditions": []map[string]string{{"type": "Ready", "status": status}}}

	b, _ := json.Marshal(item)

	return string(b), nil
}

func (f *fakeKube) Output(_ context.Context, argv ...string) (string, error) {
	if argv[0] != "kubectl" {
		return "", fmt.Errorf("fakeKube: unexpected %v", argv)
	}

	f.reads = append(f.reads, strings.Join(argv, " "))

	switch {
	case argv[1] == "get" && argv[2] == "--raw":
		switch {
		case f.cnpgErr != nil:
			return "", f.cnpgErr
		case f.noCNPG:
			return "", errors.New("kubectl get --raw /apis/postgresql.cnpg.io/v1: exit status 1: " +
				"Error from server (NotFound): the server could not find the requested resource")
		}

		return "{}", nil
	case argv[1] == "get" && argv[2] == "secrets":
		return f.secretList(strings.Join(argv, " ")), nil
	case argv[1] == "get" && argv[2] == "deployments,statefulsets":
		return f.list("Deployment", "StatefulSet"), nil
	case argv[1] == "get" && argv[2] == "clusters.postgresql.cnpg.io" && argv[3] != "-n":
		return f.cluster(argv[3])
	case argv[1] == "get" && argv[2] == "clusters.postgresql.cnpg.io" && f.listErr != nil:
		return "", f.listErr
	case argv[1] == "get" && argv[2] == "clusters.postgresql.cnpg.io":
		return f.list("Cluster"), nil
	}

	return "", fmt.Errorf("fakeKube: unexpected read %v", argv)
}

func (f *fakeKube) Run(_ context.Context, argv ...string) error {
	joined := strings.Join(argv, " ")
	if f.failOn != "" && strings.Contains(joined, f.failOn) {
		return fmt.Errorf("fakeKube: injected failure on %s", joined)
	}

	if !strings.Contains(joined, "--field-manager=gemaal") {
		return fmt.Errorf("fakeKube: write without the gemaal field manager: %s", joined)
	}

	switch argv[1] {
	case "label":
		sec, ok := f.secrets[argv[3]]
		if !ok {
			return fmt.Errorf("fakeKube: no secret %s", argv[3])
		}

		for _, a := range argv[4:] {
			switch {
			case strings.HasPrefix(a, "-"):
			case strings.HasSuffix(a, "-"):
				delete(sec.labels, strings.TrimSuffix(a, "-"))
			case strings.Contains(a, "="):
				k, v, _ := strings.Cut(a, "=")
				sec.labels[k] = v
			}
		}
	case "annotate":
		if argv[2] == "secret" {
			sec, ok := f.secrets[argv[3]]
			if !ok {
				return fmt.Errorf("fakeKube: no secret %s", argv[3])
			}

			for _, a := range argv[4:] {
				if k, v, found := strings.Cut(a, "="); found && !strings.HasPrefix(a, "-") {
					sec.annotations[k] = v
				}
			}

			break
		}

		ref := argv[2]
		if i := strings.Index(ref, "/"); i >= 0 && strings.Contains(ref[:i], ".") {
			ref = "cluster" + ref[i:] // clusters.postgresql.cnpg.io/x
		}

		o, ok := f.objs[ref]
		if !ok {
			return fmt.Errorf("fakeKube: no %s", ref)
		}

		for _, a := range argv[3:] {
			switch {
			case strings.HasPrefix(a, "-"):
			case strings.HasSuffix(a, "-"):
				delete(o.annotations, strings.TrimSuffix(a, "-"))
			case strings.Contains(a, "="):
				k, v, _ := strings.Cut(a, "=")
				o.annotations[k] = v
			}
		}
	case "patch":
		ref := argv[2]

		o, ok := f.objs[ref]
		if !ok || o.replicas == nil {
			return fmt.Errorf("fakeKube: cannot scale %s", ref)
		}

		if !strings.Contains(joined, "--subresource=scale") {
			return fmt.Errorf("fakeKube: replicas must be written through the scale subresource: %s", joined)
		}

		var body struct {
			Spec struct {
				Replicas int32 `json:"replicas"`
			} `json:"spec"`
		}

		for i, a := range argv {
			if a == "-p" {
				if err := json.Unmarshal([]byte(argv[i+1]), &body); err != nil {
					return err
				}
			}
		}

		*o.replicas = body.Spec.Replicas
	default:
		return fmt.Errorf("fakeKube: unexpected write %v", argv)
	}

	f.writes = append(f.writes, joined)

	return nil
}

const testLane = "emp-jdoe"

// laneKube builds a namespace holding: lane emp-jdoe's ring (app 2
// replicas, a StatefulSet in -infra, its own CNPG cluster, a -db
// release with no workload), another lane's ring, a standing release,
// and an unannotated object.
func laneKube() *fakeKube {
	f := newFakeKube()

	f.put("Deployment", "wallet-api", "wallet-emp-jdoe", 2)
	f.put("Deployment", "wallet-worker", "wallet-emp-jdoe", 1)
	f.put("StatefulSet", "wallet-emp-jdoe-infra-queue", "wallet-emp-jdoe-infra", 3)
	f.put("Cluster", "wallet-emp-jdoe-infra-pg", "wallet-emp-jdoe-infra", 0)

	// Not this lane.
	f.put("Deployment", "wallet-api-jane", "wallet-emp-jane", 2)
	f.put("StatefulSet", "wallet-emp-jane-infra-queue", "wallet-emp-jane-infra", 3)
	f.put("Cluster", "wallet-emp-jane-infra-pg", "wallet-emp-jane-infra", 0)
	f.put("Deployment", "wallet-ci-5-api", "wallet-ci-5", 1)
	f.put("Deployment", "standing", "wallet", 1)
	f.put("Cluster", "platform-pg", "platform", 0) // the namespace's shared cluster
	f.put("Deployment", "unowned", "", 1)

	// helm release Secrets: two revisions of the app (the newest carries
	// the ledger), the infra and db releases, and the others'.
	f.release("wallet-emp-jdoe", 1)
	f.release("wallet-emp-jdoe", 2)
	f.release("wallet-emp-jdoe-infra", 1)
	f.release("wallet-emp-jdoe-db", 1)
	f.release("wallet-emp-jane", 1)
	f.release("wallet-ci-5", 1)
	f.release("wallet", 1)

	return f
}

var testNow = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

func newSleepCluster(f *fakeKube) *Cluster {
	return &Cluster{Runner: f, clock: func() time.Time { return testNow }}
}

func TestSleepScalesToZeroAndRecordsReplicas(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	report, err := c.SleepLane(context.Background(), "acme-shop-customer-test", testLane)
	require.NoError(t, err)

	assert.ElementsMatch(t,
		[]string{
			"deployment/wallet-api", "deployment/wallet-worker", "statefulset/wallet-emp-jdoe-infra-queue", "cluster/wallet-emp-jdoe-infra-pg",
			// the hold, on the newest Secret of each of the lane's releases
			"secret/sh.helm.release.v1.wallet-emp-jdoe.v2", "secret/sh.helm.release.v1.wallet-emp-jdoe-infra.v1",
			"secret/sh.helm.release.v1.wallet-emp-jdoe-db.v1",
		},
		report.Changed)
	assert.Empty(t, report.Unchanged)

	key := "gemaal.io/replicas-before-sleep"

	assert.EqualValues(t, 0, f.replicas("deployment/wallet-api"))
	assert.Equal(t, "2", f.objs["deployment/wallet-api"].annotations[key])
	assert.EqualValues(t, 0, f.replicas("deployment/wallet-worker"))
	assert.Equal(t, "1", f.objs["deployment/wallet-worker"].annotations[key])
	assert.EqualValues(t, 0, f.replicas("statefulset/wallet-emp-jdoe-infra-queue"))
	assert.Equal(t, "3", f.objs["statefulset/wallet-emp-jdoe-infra-queue"].annotations[key])

	// The database is hibernated, never deleted.
	assert.Equal(t, "on", f.objs["cluster/wallet-emp-jdoe-infra-pg"].annotations["cnpg.io/hibernation"])
	assert.Contains(t, f.objs, "cluster/wallet-emp-jdoe-infra-pg")
}

func TestSleepTouchesOnlyTheLane(t *testing.T) {
	f := laneKube()

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	for _, ref := range []string{
		"deployment/wallet-api-jane", "statefulset/wallet-emp-jane-infra-queue",
		"deployment/wallet-ci-5-api", "deployment/standing", "deployment/unowned",
	} {
		assert.Empty(t, f.objs[ref].annotations, ref)
		assert.NotZero(t, f.replicas(ref), ref)
	}

	for _, ref := range []string{"cluster/wallet-emp-jane-infra-pg", "cluster/platform-pg"} {
		assert.Empty(t, f.objs[ref].annotations, ref)
	}
}

func TestSleepSelectsByInstanceLabelWhenNoHelmAnnotation(t *testing.T) {
	f := newFakeKube()
	o := f.put("Deployment", "x", "", 2)
	o.instance = "wallet-emp-jdoe" // a GitOps-rendered release: label only
	f.release("wallet-emp-jdoe", 1)

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.EqualValues(t, 0, f.replicas("deployment/x"))

	// An annotation naming another lane beats a label naming this one.
	g := newFakeKube()
	o = g.put("Deployment", "y", "wallet-emp-jane", 2)
	o.instance = "wallet-emp-jdoe"

	_, err = newSleepCluster(g).SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.EqualValues(t, 2, g.replicas("deployment/y"))
}

func TestSleepIsIdempotent(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	writes := len(f.writes)

	report, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	assert.Empty(t, report.Changed)
	assert.Len(t, report.Unchanged, 7)
	assert.Len(t, f.writes, writes, "a second sleep writes nothing")

	// ... and in particular it does not overwrite the record with a 0.
	assert.Equal(t, "2", f.objs["deployment/wallet-api"].annotations["gemaal.io/replicas-before-sleep"])
}

func TestWakeRestoresAndClears(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	report, err := c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.Len(t, report.Changed, 7) // 3 workloads, 1 database, 3 holds

	assert.EqualValues(t, 2, f.replicas("deployment/wallet-api"))
	assert.EqualValues(t, 1, f.replicas("deployment/wallet-worker"))
	assert.EqualValues(t, 3, f.replicas("statefulset/wallet-emp-jdoe-infra-queue"))

	for ref, o := range f.objs {
		assert.NotContains(t, o.annotations, "gemaal.io/replicas-before-sleep", ref)
		assert.NotContains(t, o.annotations, "cnpg.io/hibernation", ref)
	}
}

func TestWakeIsIdempotentAndANoopOnAnAwakeLane(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	// Never slept: nothing to do.
	report, err := c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.Empty(t, report.Changed)
	assert.Empty(t, f.writes)

	_, err = c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	writes := len(f.writes)

	report, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.Empty(t, report.Changed)
	assert.Len(t, f.writes, writes, "a second wake writes nothing")
	assert.EqualValues(t, 2, f.replicas("deployment/wallet-api"))
}

func TestWakeAfterAnUpgradeRestoredTheReplicas(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	// helm upgrade re-asserted the chart's replicas (and, with a new
	// version, a different count) but leaves the annotation behind.
	*f.objs["deployment/wallet-api"].replicas = 5

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	assert.EqualValues(t, 5, f.replicas("deployment/wallet-api"), "wake never scales a running workload back to the old record")
	assert.NotContains(t, f.objs["deployment/wallet-api"].annotations, "gemaal.io/replicas-before-sleep")
}

func TestSleepAfterAnUpgradeRerecordsTheNewReplicas(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	*f.objs["deployment/wallet-api"].replicas = 4 // upgraded; stale record "2" remains

	_, err = c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	assert.EqualValues(t, 0, f.replicas("deployment/wallet-api"))
	assert.Equal(t, "4", f.objs["deployment/wallet-api"].annotations["gemaal.io/replicas-before-sleep"])
}

func TestSleepResumesAfterAnInterruptedSleep(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	// The scale of wallet-api fails after its record was written.
	f.failOn = "patch deployment/wallet-api "

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.ErrorContains(t, err, "scale ns-test/deployment/wallet-api")

	// The rest of the lane still slept; the failed one is recorded, not lost.
	assert.EqualValues(t, 0, f.replicas("deployment/wallet-worker"))
	assert.EqualValues(t, 2, f.replicas("deployment/wallet-api"))
	assert.Equal(t, "2", f.objs["deployment/wallet-api"].annotations["gemaal.io/replicas-before-sleep"])

	f.failOn = ""

	_, err = c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.EqualValues(t, 0, f.replicas("deployment/wallet-api"))
	assert.Equal(t, "2", f.objs["deployment/wallet-api"].annotations["gemaal.io/replicas-before-sleep"])
}

func TestWakeRefusesAGarbledRecordButWakesTheRest(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	f.objs["deployment/wallet-api"].annotations["gemaal.io/replicas-before-sleep"] = "lots"

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.ErrorContains(t, err, "not a replica count")

	assert.EqualValues(t, 0, f.replicas("deployment/wallet-api"), "the garbled one is left alone for a person")
	assert.EqualValues(t, 1, f.replicas("deployment/wallet-worker"))
}

func TestSleepWithoutCNPGInstalledSkipsDatabases(t *testing.T) {
	f := laneKube()
	f.noCNPG = true

	report, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.Len(t, report.Changed, 6)
	assert.NotContains(t, f.objs["cluster/wallet-emp-jdoe-infra-pg"].annotations, "cnpg.io/hibernation")
}

func TestSleepFindsTheInfraPgByNameWhenNotHelmOwned(t *testing.T) {
	f := newFakeKube()
	f.put("Cluster", "wallet-emp-jdoe-infra-pg", "", 0) // created by a controller, no release metadata
	f.put("Cluster", "wallet-emp-jane-infra-pg", "", 0)

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.Equal(t, "on", f.objs["cluster/wallet-emp-jdoe-infra-pg"].annotations["cnpg.io/hibernation"])
	assert.Empty(t, f.objs["cluster/wallet-emp-jane-infra-pg"].annotations)
}

func TestSleepFindsTheLanePgByName(t *testing.T) {
	// pkg/lane names every product's Cluster "<lane>-pg".
	f := newFakeKube()
	f.put("Cluster", "emp-jdoe-pg", "", 0)
	f.put("Cluster", "emp-jane-pg", "", 0)

	_, err := newSleepCluster(f).SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.Equal(t, "on", f.objs["cluster/emp-jdoe-pg"].annotations["cnpg.io/hibernation"])
	assert.Empty(t, f.objs["cluster/emp-jane-pg"].annotations)
}

func TestSleepWritesAreAllUnderTheGemaalFieldManager(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	require.NotEmpty(t, f.writes)

	for _, w := range f.writes {
		if !strings.HasPrefix(w, pollMark) { // a read: no field to own
			assert.Contains(t, w, "--field-manager=gemaal")
		}
	}

	// Scaling goes through the scale subresource, never a spec patch.
	for _, w := range f.writes {
		if strings.Contains(w, " patch ") {
			assert.Contains(t, w, "--subresource=scale")
			assert.Contains(t, w, `{"spec":{"replicas":`)
		}
	}
}

func TestWakeResumesTheDatabaseBeforeTheWorkloads(t *testing.T) {
	f := laneKube()
	c := newSleepCluster(f)

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	f.writes = nil

	_, err = c.WakeLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)

	require.NotEmpty(t, f.writes)
	assert.Contains(t, f.writes[0], "clusters.postgresql.cnpg.io/wallet-emp-jdoe-infra-pg", "the database resumes first")
}

func TestSleepAndWakeRefuseABadLaneOrNamespace(t *testing.T) {
	c := newSleepCluster(newFakeKube())

	_, err := c.SleepLane(context.Background(), "ns-test", "jdoe")
	require.ErrorContains(t, err, "lane")

	_, err = c.WakeLane(context.Background(), "", testLane)
	require.ErrorContains(t, err, "namespace")
}

func TestSleepKeyFollowsTheLabelDomain(t *testing.T) {
	f := newFakeKube()
	f.put("Deployment", "api", "wallet-emp-jdoe", 2)
	f.release("wallet-emp-jdoe", 1)

	c := &Cluster{Runner: f, LabelDomain: "example.com"}

	_, err := c.SleepLane(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	assert.Equal(t, "2", f.objs["deployment/api"].annotations["example.com/replicas-before-sleep"])
	assert.Equal(t, "example.com/replicas-before-sleep", c.ReplicasBeforeSleepKey())
}

func TestUnsetReplicasDefaultToOne(t *testing.T) {
	f := newFakeKube()
	o := f.put("Deployment", "api", "wallet-emp-jdoe", 0)
	o.replicas = nil // spec.replicas omitted: Kubernetes runs 1

	ws, err := newSleepCluster(f).laneWorkloads(context.Background(), "ns-test", testLane)
	require.NoError(t, err)
	require.Len(t, ws, 1)
	assert.EqualValues(t, 1, ws[0].Replicas)
}
