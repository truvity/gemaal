package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	lanepkg "github.com/truvity/gemaal/pkg/lane"
)

// The CloudNativePG probe-stall mitigation.
//
// On EKS Auto Mode a pg instance pod that lands on a freshly booted node
// can come up 1/1 Running yet unreachable from the CNPG operator: the
// node's network-policy agent missed the pod's PolicyEndpoint (the stale
// attach of docs/operations/netpol-stale-new-node.md in the kernel repo,
// aws-network-policy-agent#676/#686). The operator logs "Cannot extract
// Pod status ... :8000/pg/status: i/o timeout", the Cluster sits in a
// phase that never ends, and every `helm --wait` behind it times out.
// Deleting the pod puts it on a fresh attach and fixes it.
//
// This is the CI-side mitigation, deliberately narrow:
//
//   - OPT IN (CNPGProbeStall.Recreate, or GEMAAL_CNPG_PROBE_STALL_RECREATE);
//     off, nothing here runs and nothing is read from the cluster;
//   - only in a CI or employee namespace — never a primary or preview
//     lane, never any other namespace. That is a ci-*/emp-* name by
//     TierForNamespace, or a per-install "-test" namespace when the
//     release being installed carries a CI/employee lane suffix
//     (stallScope.allowed); checked when the watch starts AND again at
//     the deletion;
//   - only THIS install's own Clusters: those a release of the install's
//     family (<release>, <release>-infra, <release>-db) rendered. A -test
//     namespace is shared by other lanes, whose Clusters are never acted
//     on (stallScope.owns);
//   - only while a helm install of this Cluster is waiting (Install), so
//     the harness never touches a database it is not waiting for;
//   - only after the stall has held for a CONTINUOUS CNPGProbeStall.After
//     (3m default, floor 1m): any poll without the signal restarts the
//     clock, and so does any gap — a failed or unparseable poll, a
//     Cluster missing from the list, a silence longer than two polls, and
//     the start of every Install; every kubectl call has a 20s timeout;
//   - the pod is the cluster's current primary (a valid pod name with the
//     "<cluster>-" prefix, carrying its cnpg.io/cluster label), deleted
//     with a uid precondition so a pod replaced since it was read is
//     refused by the API server, and AT MOST ONCE per Cluster per this
//     Cluster value's lifetime: the delete is claimed under a mutex
//     before it is attempted, and a failed attempt is never retried. A
//     second stall fails the wait (CNPGProbeStallError) and deletes
//     nothing.

// DefaultCNPGProbeStallAfter is how long the stall signal must hold,
// uninterrupted, before the pod is recreated.
const DefaultCNPGProbeStallAfter = 3 * time.Minute

// DefaultCNPGProbeStallPoll paces the Cluster-status polling.
const DefaultCNPGProbeStallPoll = 15 * time.Second

// MinCNPGProbeStallAfter floors After: a shorter window would act on a
// blip, not a stall.
const MinCNPGProbeStallAfter = time.Minute

// stallKubectlTimeout bounds every kubectl call the watcher makes, so one
// hung API call can never stall the watch (and, with it, the clock).
const stallKubectlTimeout = 20 * time.Second

// Environment keys of the opt-in, read when CNPGProbeStall.Recreate is
// unset — so a runner pool turns the mitigation on for every harness
// suite and `gemaalctl install` it runs without a code change.
const (
	// EnvCNPGProbeStallRecreate is "true" to turn the mitigation on.
	EnvCNPGProbeStallRecreate = "GEMAAL_CNPG_PROBE_STALL_RECREATE"

	// EnvCNPGProbeStallAfter is a Go duration ("3m") overriding After.
	EnvCNPGProbeStallAfter = "GEMAAL_CNPG_PROBE_STALL_AFTER"
)

// Structured-log event names, one line each, so occurrences can be
// counted.
const (
	// EventCNPGProbeStallPodRecreated is logged when the pod is deleted.
	EventCNPGProbeStallPodRecreated = "cnpg_probe_stall_pod_recreated"

	// EventCNPGProbeStallDeleteFailed is logged when the one delete
	// attempt errored. It still counts as the one attempt: no retry.
	EventCNPGProbeStallDeleteFailed = "cnpg_probe_stall_delete_failed"

	// EventCNPGProbeStallFailed is logged when a second stall fails the
	// wait.
	EventCNPGProbeStallFailed = "cnpg_probe_stall_failed"

	// EventCNPGProbeStallRefused is logged when the mitigation is on but
	// the namespace is outside the CI/employee tiers.
	EventCNPGProbeStallRefused = "cnpg_probe_stall_refused"
)

// cnpgStallPhasePrefix is the start of the Cluster `.status.phase` the
// operator registers when every ready instance's status endpoint is
// unreachable (cloudnative-pg v1.30, internal/controller/
// cluster_controller.go): "Instance Status Extraction Error: HTTP
// communication issue", with a `.status.phaseReason` that names network
// restrictions. The prefix is matched, not the whole string, so a reworded
// suffix still reads as the same fault.
const cnpgStallPhasePrefix = "Instance Status Extraction Error"

// CNPGProbeStall configures the mitigation. The zero value is OFF.
type CNPGProbeStall struct {
	// Recreate turns the mitigation on. When false, GEMAAL_CNPG_PROBE_STALL_RECREATE
	// decides.
	Recreate bool

	// After is how long the stall must hold continuously;
	// DefaultCNPGProbeStallAfter when zero (GEMAAL_CNPG_PROBE_STALL_AFTER
	// when set).
	After time.Duration

	// PollInterval paces the status polling; DefaultCNPGProbeStallPoll
	// when zero. Tests set it small.
	PollInterval time.Duration

	// Logger receives the structured events; slog.Default() when nil.
	Logger *slog.Logger

	// floor replaces MinCNPGProbeStallAfter; tests only.
	floor time.Duration
}

// resolved applies the environment and the defaults. The After setting
// is read, and validated, only when the mitigation is on: a bad value of
// a feature that is off must not break installs that never asked for it.
func (s CNPGProbeStall) resolved() (CNPGProbeStall, error) {
	if !s.Recreate {
		if v := strings.TrimSpace(os.Getenv(EnvCNPGProbeStallRecreate)); v != "" {
			on, err := strconv.ParseBool(v)
			if err != nil {
				return s, fmt.Errorf("%s=%q: %w", EnvCNPGProbeStallRecreate, v, err)
			}

			s.Recreate = on
		}
	}

	if !s.Recreate {
		return s, nil
	}

	if s.After == 0 {
		if v := strings.TrimSpace(os.Getenv(EnvCNPGProbeStallAfter)); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil || d <= 0 {
				return s, fmt.Errorf("%s=%q: want a positive duration like 3m", EnvCNPGProbeStallAfter, v)
			}

			s.After = d
		}
	}

	if s.After <= 0 {
		s.After = DefaultCNPGProbeStallAfter
	}

	floor := s.floor
	if floor <= 0 {
		floor = MinCNPGProbeStallAfter
	}

	if s.After < floor {
		s.After = floor
	}

	if s.PollInterval <= 0 {
		s.PollInterval = DefaultCNPGProbeStallPoll
	}

	if s.Logger == nil {
		s.Logger = slog.Default()
	}

	return s, nil
}

// CNPGProbeStallError fails a wait whose CNPG Cluster stalled again after
// the one pod recreation. It names the stall and the node, and nothing
// was deleted for it.
type CNPGProbeStallError struct {
	Namespace string
	Cluster   string

	// Pod is the instance pod the stall was seen on, Node the node it
	// runs on (empty when the pod could not be read).
	Pod  string
	Node string

	// RecreatedPod and RecreatedNode describe the one deletion already
	// spent.
	RecreatedPod  string
	RecreatedNode string

	Phase   string
	Elapsed time.Duration
}

// Error implements error.
func (e *CNPGProbeStallError) Error() string {
	return fmt.Sprintf("cnpg probe stall: cluster %s/%s is again in phase %q for %s on pod %s (node %s) "+
		"after the one allowed delete of pod %s (node %s) was already spent; not deleting a second time "+
		"(Auto Mode network-policy-agent stale attach, see the kernel runbook docs/operations/netpol-stale-new-node.md)",
		e.Namespace, e.Cluster, e.Phase, e.Elapsed.Round(time.Second), e.Pod, orUnknown(e.Node),
		e.RecreatedPod, orUnknown(e.RecreatedNode))
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}

	return s
}

// stallTestNamespaceSuffix marks a per-install namespace, shared by the
// releases of the lanes installed into it.
const stallTestNamespaceSuffix = "-test"

// stallScope is what one install may touch: its namespace and its own
// release family. It is the tier guard and the scoping rule in one.
type stallScope struct {
	Namespace string

	// Release is the release being installed: the base release, or its
	// -infra / -db companion.
	Release string
}

// base is the install's base release: Release without its ring suffix.
func (sc stallScope) base() string {
	if b, ok := strings.CutSuffix(sc.Release, lanepkg.InfraSuffix); ok {
		return b
	}

	if b, ok := strings.CutSuffix(sc.Release, lanepkg.DBSuffix); ok {
		return b
	}

	return sc.Release
}

// laneInfo is the lane the base release carries: "<component>-<lane>" in
// the one lane grammar (pkg/lane), so only emp-<slug> and ci-<run id>.
// ok is false for any other release, a lane the grammar refuses included.
func (sc stallScope) laneInfo() (lanepkg.Lane, bool) {
	_, l, ok := lanepkg.SplitRelease(sc.base())

	return l, ok
}

// lane is the lane of the base release ("ci-123", "emp-abc"), "" when
// the release carries none.
func (sc stallScope) lane() string {
	l, ok := sc.laneInfo()
	if !ok {
		return ""
	}

	return l.Name
}

// family is the ring: the base release and its two companions.
func (sc stallScope) family() []string {
	b := sc.base()

	return []string{b, InfraRelease(b), DBRelease(b)}
}

// tier is the tier the mitigation may act in, "" when it may not: the
// namespace-name tier (TierForNamespace) for ci-*/emp-* namespaces, or
// the lane's tier for a "-test" namespace whose release carries a lane
// of the lane grammar. Anything else — primary and preview lanes,
// kube-system, a -test namespace with a non-lane release — is refused.
func (sc stallScope) tier() string {
	switch t := TierForNamespace(sc.Namespace); t {
	case TierCI, TierEmployee:
		return t
	}

	if !strings.HasSuffix(sc.Namespace, stallTestNamespaceSuffix) {
		return ""
	}

	l, ok := sc.laneInfo()
	if !ok {
		return ""
	}

	return TierForLane(l.Name)
}

// allowed is the tier guard.
func (sc stallScope) allowed() bool { return sc.tier() != "" }

// owns reports whether the Cluster belongs to this install: a release
// of its family rendered it (the helm release annotation, else the
// app.kubernetes.io/instance label — releaseOf's rule; the family
// includes <release>-infra, which is where a Cluster such as
// <release>-infra-pg comes from, not only <release>-db); a Cluster that
// names no release is owned only by its name, as the sleep code matches
// it: the lane's own <lane>-pg (pkg/lane's name for every product) or
// <release>-pg of a release of the family. When it carries the gemaal
// execution-id label and the install has a lane, that label must name
// this lane. A Cluster of another release or lane in the same namespace
// is nobody's business here.
func (sc stallScope) owns(st cnpgClusterState) bool {
	lane := sc.lane()

	if lane != "" && st.ExecutionID != "" && st.ExecutionID != lane {
		return false
	}

	if st.Release != "" {
		return slices.Contains(sc.family(), st.Release)
	}

	if lane != "" && st.Name == lane+lanepkg.ClusterSuffix {
		return true
	}

	release, ok := strings.CutSuffix(st.Name, lanepkg.ClusterSuffix)

	return ok && slices.Contains(sc.family(), release)
}

// cnpgClusterState is the sliver of a CNPG Cluster's status the
// detector reads.
type cnpgClusterState struct {
	Name           string
	Release        string // the helm release that rendered it
	ExecutionID    string // its gemaal execution-id label, when it has one
	Phase          string
	PhaseReason    string
	CurrentPrimary string
	TargetPrimary  string
}

// stalled reports the signal: the operator registered the instance
// status extraction error phase.
func (s cnpgClusterState) stalled() bool {
	return strings.HasPrefix(s.Phase, cnpgStallPhasePrefix)
}

// primaryPod is the pod to recreate: the instance the status names as
// the current primary, else the target primary.
func (s cnpgClusterState) primaryPod() string {
	if s.CurrentPrimary != "" {
		return s.CurrentPrimary
	}

	return s.TargetPrimary
}

// stallVerdict is what the detector decides for one Cluster on one poll.
type stallVerdict int

const (
	stallNone     stallVerdict = iota // keep waiting
	stallRecreate                     // delete the pod, once
	stallFail                         // the one deletion is spent: fail the wait
)

// stallRecord is the one spent deletion attempt of a Cluster.
type stallRecord struct {
	Pod  string
	Node string
}

// stallDetector is the state machine: continuous-for-After → act, any gap
// → restart, second stall → fail, and the one delete is claimed
// atomically. Clock and I/O are the caller's.
type stallDetector struct {
	after time.Duration

	// maxGap is the longest silence between two polls of a Cluster that
	// still counts as continuous.
	maxGap time.Duration

	mu       sync.Mutex
	since    map[string]time.Time
	lastSeen map[string]time.Time
	spent    map[string]stallRecord
}

func newStallDetector(after, maxGap time.Duration) *stallDetector {
	return &stallDetector{
		after: after, maxGap: maxGap,
		since: map[string]time.Time{}, lastSeen: map[string]time.Time{}, spent: map[string]stallRecord{},
	}
}

// reset forgets every running clock — on any poll error, and at the start
// of each watch, so a stall seen before a gap, or in an earlier install,
// never counts toward this one. The spent deletions stay: "once" is for
// the life of the Cluster value.
func (d *stallDetector) reset() {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.since = map[string]time.Time{}
	d.lastSeen = map[string]time.Time{}
}

// observe feeds one poll of one Cluster and returns the verdict plus how
// long the stall has held.
func (d *stallDetector) observe(now time.Time, namespace string, st cnpgClusterState) (stallVerdict, time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()

	key := namespace + "/" + st.Name

	// A silence longer than two polls (plus slack) is a gap: the stall
	// was not watched through it, so it does not count.
	if seen, ok := d.lastSeen[key]; ok && now.Sub(seen) > d.maxGap {
		delete(d.since, key)
	}

	d.lastSeen[key] = now

	if !st.stalled() {
		delete(d.since, key)

		return stallNone, 0
	}

	first, ok := d.since[key]
	if !ok {
		d.since[key] = now

		return stallNone, 0
	}

	held := now.Sub(first)
	if held < d.after {
		return stallNone, held
	}

	if _, done := d.spent[key]; done {
		return stallFail, held
	}

	return stallRecreate, held
}

// claim takes the Cluster's one delete BEFORE it is attempted. It is
// atomic: of any number of concurrent callers, one gets true. A claimed
// attempt that then fails is still the one attempt — it is never
// retried. The clock restarts, so a stall that outlives the new pod must
// hold a full window again to count as a recurrence.
func (d *stallDetector) claim(namespace, cluster string, rec stallRecord) bool {
	d.mu.Lock()
	defer d.mu.Unlock()

	key := namespace + "/" + cluster
	if _, done := d.spent[key]; done {
		return false
	}

	d.spent[key] = rec
	delete(d.since, key)

	return true
}

func (d *stallDetector) record(namespace, cluster string) stallRecord {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.spent[namespace+"/"+cluster]
}

// stallDetectorFor returns this Cluster's detector, created on first
// use so the spent deletion survives across the installs of one run.
func (c *Cluster) stallDetectorFor(after, poll time.Duration) *stallDetector {
	c.stallMu.Lock()
	defer c.stallMu.Unlock()

	if c.stall == nil {
		c.stall = newStallDetector(after, 2*poll+stallKubectlTimeout)
	}

	return c.stall
}

func (c *Cluster) stallNow() time.Time {
	if c.stallClock != nil {
		return c.stallClock()
	}

	return time.Now()
}

// runWatchingProbeStall runs fn (a helm --wait install) and, while it
// runs and the mitigation is on, watches the namespace's CNPG Clusters.
// A second stall cancels fn's context and fails with CNPGProbeStallError.
func (c *Cluster) runWatchingProbeStall(ctx context.Context, scope stallScope, fn func(context.Context) error) error {
	cfg, err := c.CNPGProbeStall.resolved()
	if err != nil {
		return err
	}

	if !cfg.Recreate {
		return fn(ctx)
	}

	if !scope.allowed() {
		cfg.Logger.WarnContext(ctx, EventCNPGProbeStallRefused,
			"event", EventCNPGProbeStallRefused,
			"namespace", scope.Namespace,
			"release", scope.Release,
			"tier", TierForNamespace(scope.Namespace),
			"reason", "the cnpg probe-stall mitigation acts only in CI and employee installs",
		)

		return fn(ctx)
	}

	det := c.stallDetectorFor(cfg.After, cfg.PollInterval)
	det.reset() // nothing seen by an earlier install counts toward this one

	wctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	done := make(chan struct{})

	go func() {
		defer close(done)

		if werr := c.watchProbeStall(wctx, cfg, det, scope); werr != nil {
			cancel(werr)
		}
	}()

	runErr := fn(wctx)
	cause := context.Cause(wctx)

	cancel(nil)
	<-done

	var stallErr *CNPGProbeStallError
	if runErr != nil && errors.As(cause, &stallErr) {
		return errors.Join(stallErr, runErr)
	}

	return runErr
}

// watchProbeStall polls until ctx ends. It returns only a
// *CNPGProbeStallError (the one error that fails the wait); problems of
// its own — kubectl failing, a pod it may not delete — are logged and
// the poll goes on, since a watcher must never break the install it
// guards.
func (c *Cluster) watchProbeStall(ctx context.Context, cfg CNPGProbeStall, det *stallDetector, scope stallScope) error {
	namespace := scope.Namespace

	ticker := time.NewTicker(cfg.PollInterval)
	defer ticker.Stop()

	var lastProblem string

	problem := func(msg string, args ...any) {
		if msg == lastProblem {
			return
		}

		lastProblem = msg

		cfg.Logger.WarnContext(ctx, "cnpg_probe_stall_watch_problem", append([]any{"namespace", namespace, "problem", msg}, args...)...)
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}

		states, err := c.listCNPGClusters(ctx, namespace)
		if err != nil {
			det.reset() // a poll we could not read breaks "continuous"

			if ctx.Err() == nil {
				problem(err.Error())
			}

			continue
		}

		for i := range states {
			if !scope.owns(states[i]) {
				continue // another release's Cluster: never observed, never acted on
			}

			if err := c.actOnStall(ctx, cfg, det, scope, states[i], problem); err != nil {
				return err
			}
		}
	}
}

// actOnStall applies one poll of one Cluster.
func (c *Cluster) actOnStall(ctx context.Context, cfg CNPGProbeStall, det *stallDetector, scope stallScope,
	st cnpgClusterState, problem func(string, ...any)) error {
	namespace := scope.Namespace

	// Defense in depth: the scope is the one decision, so it is asked
	// again at the only place that acts.
	if !scope.allowed() || !scope.owns(st) {
		return nil
	}

	verdict, held := det.observe(c.stallNow(), namespace, st)

	switch verdict {
	case stallNone:
		return nil

	case stallFail:
		spent := det.record(namespace, st.Name)
		pod := st.primaryPod()
		node, _ := c.podNode(ctx, namespace, st.Name, pod)

		cfg.Logger.ErrorContext(ctx, EventCNPGProbeStallFailed,
			"event", EventCNPGProbeStallFailed,
			"namespace", namespace,
			"cluster", st.Name,
			"pod", pod,
			"node", node,
			"recreated_pod", spent.Pod,
			"recreated_node", spent.Node,
			"elapsed", held.Round(time.Second).String(),
		)

		return &CNPGProbeStallError{
			Namespace: namespace, Cluster: st.Name, Pod: pod, Node: node,
			RecreatedPod: spent.Pod, RecreatedNode: spent.Node, Phase: st.Phase, Elapsed: held,
		}

	case stallRecreate:
		pod := st.primaryPod()

		target, err := c.verifiedInstancePod(ctx, namespace, st.Name, pod)
		if err != nil {
			problem(err.Error())

			return nil
		}

		// The one delete is claimed before it is attempted: concurrent
		// watchers of one Cluster value cannot both delete, and an
		// attempt that errors after the server accepted it is not
		// retried against the replacement pod.
		if !det.claim(namespace, st.Name, stallRecord{Pod: pod, Node: target.Node}) {
			return nil
		}

		if err := c.deletePodByUID(ctx, namespace, pod, target.UID); err != nil {
			cfg.Logger.WarnContext(ctx, EventCNPGProbeStallDeleteFailed,
				"event", EventCNPGProbeStallDeleteFailed,
				"namespace", namespace,
				"cluster", st.Name,
				"pod", pod,
				"node", target.Node,
				"error", err.Error(),
			)

			return nil
		}

		cfg.Logger.WarnContext(ctx, EventCNPGProbeStallPodRecreated,
			"event", EventCNPGProbeStallPodRecreated,
			"namespace", namespace,
			"cluster", st.Name,
			"pod", pod,
			"node", target.Node,
			"phase", st.Phase,
			"elapsed", held.Round(time.Second).String(),
		)
	}

	return nil
}

// listCNPGClusters reads the namespace's CNPG Clusters, by their full
// resource name: a bare "cluster" is ambiguous on a cluster that carries
// other CRDs of that name.
func (c *Cluster) listCNPGClusters(ctx context.Context, namespace string) ([]cnpgClusterState, error) {
	execLabel := c.labelDomain() + "/execution-id"

	ctx, cancel := context.WithTimeout(ctx, stallKubectlTimeout)
	defer cancel()

	out, err := c.runner().Output(ctx,
		c.kubectlArgs("get", "clusters.postgresql.cnpg.io", "-n", namespace, "-o", "json")...)
	if err != nil {
		return nil, fmt.Errorf("list cnpg clusters in %s: %w", namespace, err)
	}

	var list struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
				Labels      map[string]string `json:"labels"`
			} `json:"metadata"`
			Status struct {
				Phase          string `json:"phase"`
				PhaseReason    string `json:"phaseReason"`
				CurrentPrimary string `json:"currentPrimary"`
				TargetPrimary  string `json:"targetPrimary"`
			} `json:"status"`
		} `json:"items"`
	}

	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("parse cnpg cluster list in %s: %w", namespace, err)
	}

	states := make([]cnpgClusterState, 0, len(list.Items))

	for i := range list.Items {
		it := &list.Items[i]
		states = append(states, cnpgClusterState{
			Name: it.Metadata.Name, Release: releaseOf(it.Metadata.Annotations, it.Metadata.Labels),
			ExecutionID: it.Metadata.Labels[execLabel], Phase: it.Status.Phase, PhaseReason: it.Status.PhaseReason,
			CurrentPrimary: it.Status.CurrentPrimary, TargetPrimary: it.Status.TargetPrimary,
		})
	}

	sort.Slice(states, func(i, j int) bool { return states[i].Name < states[j].Name })

	return states, nil
}

// stallPodName is a DNS-1123 subdomain, what a pod name must be.
var stallPodName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

// stallNamespaceName is a DNS-1123 label.
var stallNamespaceName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// validStallPod refuses anything that is not a pod of this Cluster by
// name: empty, not DNS-1123, too long, or without the "<cluster>-"
// prefix CNPG gives its instances.
func validStallPod(namespace, cluster, pod string) error {
	switch {
	case pod == "":
		return fmt.Errorf("cluster %s names no primary pod; nothing to recreate", cluster)
	case len(pod) > 253 || !stallPodName.MatchString(pod):
		return fmt.Errorf("cluster %s names a primary %q that is not a pod name: not touching it", cluster, pod)
	case !strings.HasPrefix(pod, cluster+"-"):
		return fmt.Errorf("pod %s/%s is not an instance of cluster %s (name prefix): not touching it", namespace, pod, cluster)
	case len(namespace) > 63 || !stallNamespaceName.MatchString(namespace):
		return fmt.Errorf("namespace %q is not a namespace name: not touching it", namespace)
	}

	return nil
}

// stallPod is what the watcher needs of the pod it may delete.
type stallPod struct {
	UID  string
	Node string
}

// verifiedInstancePod reads the pod the status names and returns its UID
// and node, refusing unless the name is this Cluster's, the pod carries
// cnpg.io/cluster=<cluster> and is not already going away: the status is
// the operator's word, the label is the pod's.
func (c *Cluster) verifiedInstancePod(ctx context.Context, namespace, cluster, pod string) (stallPod, error) {
	if err := validStallPod(namespace, cluster, pod); err != nil {
		return stallPod{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, stallKubectlTimeout)
	defer cancel()

	out, err := c.runner().Output(ctx, c.kubectlArgs("get", "pod", "-n", namespace, "-o", "json", "--", pod)...)
	if err != nil {
		return stallPod{}, fmt.Errorf("read pod %s/%s: %w", namespace, pod, err)
	}

	var p struct {
		Metadata struct {
			UID               string            `json:"uid"`
			Labels            map[string]string `json:"labels"`
			DeletionTimestamp string            `json:"deletionTimestamp"`
		} `json:"metadata"`
		Spec struct {
			NodeName string `json:"nodeName"`
		} `json:"spec"`
	}

	if err := json.Unmarshal([]byte(out), &p); err != nil {
		return stallPod{}, fmt.Errorf("parse pod %s/%s: %w", namespace, pod, err)
	}

	if got := p.Metadata.Labels["cnpg.io/cluster"]; got != cluster {
		return stallPod{}, fmt.Errorf("pod %s/%s has cnpg.io/cluster=%q, not %q: not deleting it", namespace, pod, got, cluster)
	}

	if p.Metadata.DeletionTimestamp != "" {
		return stallPod{}, fmt.Errorf("pod %s/%s is already being deleted", namespace, pod)
	}

	if p.Metadata.UID == "" {
		return stallPod{}, fmt.Errorf("pod %s/%s has no uid: not deleting it", namespace, pod)
	}

	return stallPod{UID: p.Metadata.UID, Node: p.Spec.NodeName}, nil
}

// deletePodByUID deletes the pod only if it is still the pod that was
// verified: `kubectl delete --raw` sends a DeleteOptions body with a
// uid precondition, so a pod replaced between the read and the delete is
// refused by the API server (409), not deleted. --raw also does not wait
// for the pod to go.
func (c *Cluster) deletePodByUID(ctx context.Context, namespace, pod, uid string) error {
	body, err := json.Marshal(map[string]any{
		"apiVersion":    "v1",
		"kind":          "DeleteOptions",
		"preconditions": map[string]string{"uid": uid},
	})
	if err != nil {
		return err
	}

	f, err := os.CreateTemp("", "gemaal-delete-options-*.json")
	if err != nil {
		return err
	}

	defer func() { _ = os.Remove(f.Name()) }()

	if _, err := f.Write(body); err != nil {
		_ = f.Close()

		return err
	}

	if err := f.Close(); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, stallKubectlTimeout)
	defer cancel()

	_, err = c.runner().Output(ctx, c.kubectlArgs("delete", "--raw",
		"/api/v1/namespaces/"+namespace+"/pods/"+pod, "-f", f.Name())...)
	if err != nil {
		return fmt.Errorf("delete pod %s/%s (uid %s): %w", namespace, pod, uid, err)
	}

	return nil
}

// podNode reads a pod's node; best effort, for the failure message.
func (c *Cluster) podNode(ctx context.Context, namespace, cluster, pod string) (string, error) {
	if err := validStallPod(namespace, cluster, pod); err != nil {
		return "", err
	}

	ctx, cancel := context.WithTimeout(ctx, stallKubectlTimeout)
	defer cancel()

	out, err := c.runner().Output(ctx,
		c.kubectlArgs("get", "pod", "-n", namespace, "-o", "jsonpath={.spec.nodeName}", "--", pod)...)
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(out), nil
}
