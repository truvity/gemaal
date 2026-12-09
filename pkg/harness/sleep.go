package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	lanepkg "github.com/truvity/gemaal/pkg/lane"
)

// Sleep and wake.
//
// An idle employee lane SLEEPS instead of being deleted: its workloads
// scale to zero and its database is hibernated, so nothing runs and
// nothing is lost, and WAKE brings it back as it was. CI lanes keep
// their delete — this is the library half; WHEN a lane sleeps is the
// service's sweep, not this file. Only employee lanes sleep.
//
// The contract, in one place so the service half and any reviewer read
// the same thing:
//
//   - Scope: the Deployments and StatefulSets that belong to the lane's
//     releases (<component>-<lane>, -infra, -db — ReleaseInLane), by the
//     meta.helm.sh/release-name annotation, else the
//     app.kubernetes.io/instance label (releaseOf). Another lane's
//     objects, and objects of no release, are never touched.
//   - HOLD: the engine knows nothing of the replicas or the hibernation. It
//     expires a tenant on its age (the newer of helm's last-updated time and
//     the <labelDomain>/last-activity annotation, which sleep and wake
//     stamp) and only a keep-until label on the newest release Secret (or a
//     claim Lease) holds it — a hold marked sleep-hold is capped at the
//     engine's hold.max past the stamp — so sleep FIRST stamps
//     <labelDomain>/keep-until = now + SleepHold (7 days by default) on
//     the newest Secret of every release of the lane — never shortening a
//     hold a person set, marked with <labelDomain>/sleep-hold=true when it
//     is ours. A lane with workloads to stop but no release Secret to carry
//     the hold is not slept at all. Without that hold a slept lane is deleted at the next TTL
//     tick, data included. Until the engine learns to sleep idle lanes
//     instead of deleting them (a platform follow-up), the hold is the ONLY reason a
//     slept lane's data survives. If the hold cannot be written, nothing
//     is slept.
//   - Sleep records each workload's current replicas in the annotation
//     <labelDomain>/replicas-before-sleep (gemaal.io by default), then
//     scales it to 0 through the scale subresource with field manager
//     "gemaal". The annotation is written FIRST: an interrupted sleep
//     leaves a workload recorded, never silently lost.
//   - A workload already at 0 is skipped (it is asleep, or was never
//     running): the first sleep's record is never overwritten by a 0.
//   - A CloudNativePG Cluster of the lane (a Cluster whose release is in
//     the lane, named <release>-pg for a release in the lane — the
//     "<component>-<lane>-infra-pg" pattern — or named <lane>-pg, the
//     name pkg/lane gives every product's Cluster) is hibernated with the
//     cnpg.io/hibernation=on annotation (CNPG 1.30: pods are deleted,
//     PVCs kept) AFTER every workload has scaled down — and not at all if
//     one failed to.
//   - Wake resumes the database FIRST: it REMOVES the hibernation
//     annotation (not "off") and waits for the Cluster to be Ready; only
//     then does it restore the recorded replicas (scale first, then drop
//     the record, so an interrupted wake is simply run again). If the
//     database did not come back, no workload is scaled up. A workload
//     that already runs again — a helm upgrade restored it — only loses
//     its stale record.
//   - Wake also replaces the sleep hold with a short WakeHold (14 hours by
//     default): the engine's clock is the release's last helm activity,
//     which a wake is not, so removing the hold outright would hand a
//     freshly woken lane to the next TTL tick. A person's hold that sleep
//     extended goes back to its saved value when that outlasts the WakeHold.
//     A database that cannot be discovered or listed (other than "CNPG is
//     not installed") refuses the wake before anything is changed. An install ends it
//     explicitly (holdEndLabels): Helm carries Secret labels forward.
//   - Both are idempotent: running either twice changes nothing the
//     second time.
//   - Workloads scaled by an autoscaler other than the scale subresource's
//     owner (a KEDA ScaledObject, an HPA) are not special-cased: the
//     autoscaler writes the same replicas field and will scale a slept
//     workload back up. Pause or remove the autoscaler's scaling for a
//     lane that sleeps (KEDA: the autoscaling.keda.sh/paused-replicas
//     annotation on the ScaledObject).
//
// helm upgrade of a sleeping lane: see lane_install.go (Cluster.Install
// wakes the lane first and, on Helm 4, forces conflicts).

// AnnotationReplicasBeforeSleep is the annotation key (under the label
// domain) that records a sleeping workload's replicas.
const AnnotationReplicasBeforeSleep = "replicas-before-sleep"

// FieldManager is the field manager every write sleep and wake make
// carries, so `kubectl get -o yaml --show-managed-fields` says who
// scaled a workload to zero.
const FieldManager = "gemaal"

// CNPGHibernationAnnotation is CloudNativePG's declarative hibernation
// switch on a Cluster (1.30: "on" deletes the pods and keeps the PVCs;
// removing it, or "off", rehydrates).
const CNPGHibernationAnnotation = "cnpg.io/hibernation"

// cnpgClusterResource is the fully qualified kubectl resource of a
// CloudNativePG Cluster: "cluster" alone is ambiguous on a cluster that
// carries other kinds of that name.
const cnpgClusterResource = "clusters.postgresql.cnpg.io"

// cnpgAPIGroup is the group whose presence says CloudNativePG is
// installed.
const cnpgAPIGroup = "postgresql.cnpg.io"

// LaneReport says what a sleep or wake did, per object ("deployment/x",
// "statefulset/y", "cluster/z", "secret/w" for a hold): Changed were
// written, Unchanged were already in the wanted state.
type LaneReport struct {
	Changed   []string
	Unchanged []string
}

func (r *LaneReport) changed(ref string)   { r.Changed = append(r.Changed, ref) }
func (r *LaneReport) unchanged(ref string) { r.Unchanged = append(r.Unchanged, ref) }

// ReplicasBeforeSleepKey is the full annotation key for this Cluster's
// label domain.
func (c *Cluster) ReplicasBeforeSleepKey() string {
	return c.labelDomain() + "/" + AnnotationReplicasBeforeSleep
}

// SleepLane puts an employee lane to sleep: the keep-until hold first,
// then the workloads to zero (replicas recorded in the annotation), then,
// if every workload went down, the lane's CNPG Clusters hibernated.
// Idempotent. It keeps going past one workload's failure — sleeping most
// of a lane beats sleeping none of it — and returns every failure joined.
func (c *Cluster) SleepLane(ctx context.Context, namespace, lane string) (LaneReport, error) {
	return c.laneOp(ctx, namespace, lane, true)
}

// WakeLane is the inverse: the CNPG Clusters resume first and are waited
// for (the database must be up before the applications that want it), then
// each workload gets its recorded replicas back. Idempotent; a lane that
// never slept is a no-op.
func (c *Cluster) WakeLane(ctx context.Context, namespace, lane string) (LaneReport, error) {
	return c.laneOp(ctx, namespace, lane, false)
}

func (c *Cluster) laneOp(ctx context.Context, namespace, lane string, sleep bool) (LaneReport, error) {
	var report LaneReport

	if err := ValidateLane(lane); err != nil {
		return report, err
	}

	if TierForLane(lane) != TierEmployee {
		return report, fmt.Errorf("lane %q does not sleep: only employee (emp-) lanes do; CI lanes are deleted", lane)
	}

	if err := validName(namespace, "namespace", MaxNamespaceLen); err != nil {
		return report, err
	}

	workloads, err := c.laneWorkloads(ctx, namespace, lane)
	if err != nil {
		return report, err
	}

	clusters, clusterErr := c.laneClusters(ctx, namespace, lane)

	// WAKE needs the databases: carrying on without them would scale
	// workloads up against a Cluster that is still hibernated. So a
	// database that cannot be discovered or listed (other than "CNPG is
	// not there") refuses the wake before anything is changed.
	if clusterErr != nil && !sleep && !isNotFound(clusterErr) {
		return report, fmt.Errorf("wake lane %s refused, nothing was changed: %w", lane, clusterErr)
	}

	var errs []error

	// SLEEP is not a reason to leave the workloads running: keep the
	// error, carry on without databases.

	if clusterErr != nil {
		errs = append(errs, clusterErr)
	}

	if sleep {
		return report, errors.Join(append(errs, c.sleep(ctx, namespace, lane, workloads, clusters, &report)...)...)
	}

	return report, errors.Join(append(errs, c.wake(ctx, namespace, lane, workloads, clusters, &report)...)...)
}

func (c *Cluster) sleep(
	ctx context.Context, namespace, lane string, workloads []workload, clusters []cnpgCluster, report *LaneReport,
) []error {
	// The hold goes on BEFORE anything stops: a slept lane the engine may
	// delete is worse than one left running.
	held := len(report.Changed)

	err := c.holdLane(ctx, namespace, lane, report)
	if errors.Is(err, errNoReleaseSecrets) && !hasRunning(workloads) {
		err = nil // nothing to stop, so nothing to hold it for
	}

	if err != nil {
		return []error{fmt.Errorf("hold lane %s before sleeping it (nothing was stopped): %w", lane, err)}
	}

	// A hold this call wrote gets its last-activity stamp, written after
	// the hold: the engine caps a sleep hold at hold.max from the stamp,
	// so the stamp must not be older than the hold. A repeated sleep that
	// changed no hold stamps nothing (it is no activity). A stamp that
	// cannot be written stops the sleep, like a hold that cannot.
	if len(report.Changed) > held {
		if err := c.stampActivity(ctx, namespace, lane); err != nil {
			return []error{fmt.Errorf("stamp the activity of lane %s before sleeping it (nothing was stopped): %w", lane, err)}
		}
	}

	var errs []error

	for i := range workloads {
		if err := c.sleepWorkload(ctx, namespace, workloads[i], report); err != nil {
			errs = append(errs, err)
		}
	}

	// A database goes down only when everything that connects to it has.
	if len(errs) > 0 {
		return append(errs, errors.New("databases left running: a workload did not scale down"))
	}

	for _, cl := range clusters {
		if err := c.hibernate(ctx, namespace, cl, report); err != nil {
			errs = append(errs, err)
		}
	}

	return errs
}

// hasRunning reports whether any workload would be scaled down by a sleep.
func hasRunning(workloads []workload) bool {
	for i := range workloads {
		if workloads[i].Replicas > 0 {
			return true
		}
	}

	return false
}

func (c *Cluster) wake(
	ctx context.Context, namespace, lane string, workloads []workload, clusters []cnpgCluster, report *LaneReport,
) []error {
	var errs []error

	// A lane none of whose workloads is recorded is not (or no longer)
	// asleep: a Cluster there is only waited for when this very call
	// resumed it.
	asleep := false

	for i := range workloads {
		asleep = asleep || workloads[i].hasNote
	}

	// Whether the lane was asleep when this wake began decides whether the
	// hold is replaced: a wake of a lane that is not asleep writes none.
	wasAsleep := asleep

	for _, cl := range clusters {
		wasAsleep = wasAsleep || cl.Hibernation != ""
	}

	for _, cl := range clusters {
		if err := c.resume(ctx, namespace, cl, asleep, report); err != nil {
			errs = append(errs, err)
		}
	}

	// No workload comes up against a database that did not.
	if len(errs) > 0 {
		return append(errs, errors.New("workloads left asleep: a database did not resume"))
	}

	for i := range workloads {
		if err := c.wakeWorkload(ctx, namespace, workloads[i], report); err != nil {
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return errs
	}

	if wasAsleep {
		if err := c.releaseHold(ctx, namespace, lane, report); err != nil {
			errs = append(errs, fmt.Errorf("replace the sleep hold of lane %s: %w", lane, err))
		}

		// Waking a slept lane is activity that helm does not see: stamp it,
		// so the engine ages the lane from now and not from the last
		// upgrade. An install wakes the lane first (PrepareLane), so this
		// is also the install path's stamp; an install of a lane that is
		// awake runs helm, which is its own activity. A wake that finds
		// the lane awake changes nothing, and stamps nothing.
		if err := c.stampActivity(ctx, namespace, lane); err != nil {
			errs = append(errs, fmt.Errorf("stamp the activity of lane %s: %w", lane, err))
		}
	}

	return errs
}

// workload is the slice of a Deployment or StatefulSet that sleep and
// wake read.
type workload struct {
	Kind     string // "deployment" or "statefulset"
	Name     string
	Replicas int32 // spec.replicas, Kubernetes' default of 1 when unset
	Recorded string
	hasNote  bool
}

func (w workload) ref() string { return w.Kind + "/" + w.Name }

// laneWorkloads lists the lane's Deployments and StatefulSets, sorted
// for stable output.
func (c *Cluster) laneWorkloads(ctx context.Context, namespace, lane string) ([]workload, error) {
	out, err := c.runner().Output(ctx,
		c.kubectlArgs("get", "deployments,statefulsets", "-n", namespace, "-o", "json")...)
	if err != nil {
		return nil, fmt.Errorf("list workloads in %s: %w", namespace, err)
	}

	var list struct {
		Items []struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
				Labels      map[string]string `json:"labels"`
			} `json:"metadata"`
			Spec struct {
				Replicas *int32 `json:"replicas"`
			} `json:"spec"`
		} `json:"items"`
	}

	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("parse workload list: %w", err)
	}

	key := c.ReplicasBeforeSleepKey()

	var found []workload

	for i := range list.Items {
		it := &list.Items[i]

		if !ReleaseInLane(releaseOf(it.Metadata.Annotations, it.Metadata.Labels), lane) {
			continue
		}

		w := workload{Kind: strings.ToLower(it.Kind), Name: it.Metadata.Name, Replicas: 1}
		if it.Spec.Replicas != nil {
			w.Replicas = *it.Spec.Replicas
		}

		w.Recorded, w.hasNote = it.Metadata.Annotations[key]

		found = append(found, w)
	}

	sort.Slice(found, func(i, j int) bool { return found[i].ref() < found[j].ref() })

	return found, nil
}

func (c *Cluster) sleepWorkload(ctx context.Context, namespace string, w workload, report *LaneReport) error {
	if w.Replicas == 0 {
		report.unchanged(w.ref())

		return nil
	}

	// Record first, scale second: see the contract above.
	err := c.runner().Run(ctx, c.kubectlArgs("annotate", w.ref(), "-n", namespace,
		c.ReplicasBeforeSleepKey()+"="+strconv.Itoa(int(w.Replicas)),
		"--overwrite", "--field-manager="+FieldManager)...)
	if err != nil {
		return fmt.Errorf("record replicas of %s/%s: %w", namespace, w.ref(), err)
	}

	if err := c.scale(ctx, namespace, w, 0); err != nil {
		return err
	}

	report.changed(w.ref())

	return nil
}

func (c *Cluster) wakeWorkload(ctx context.Context, namespace string, w workload, report *LaneReport) error {
	if !w.hasNote {
		report.unchanged(w.ref())

		return nil
	}

	want, err := strconv.Atoi(strings.TrimSpace(w.Recorded))
	if err != nil || want < 0 {
		return fmt.Errorf("%s/%s: annotation %s=%q is not a replica count; fix or remove it by hand",
			namespace, w.ref(), c.ReplicasBeforeSleepKey(), w.Recorded)
	}

	// Still at zero: restore. Already running (a helm upgrade restored
	// it, or someone scaled it): the record is only stale, drop it.
	if w.Replicas == 0 && want > 0 {
		if err := c.scale(ctx, namespace, w, want); err != nil {
			return err
		}
	}

	err = c.runner().Run(ctx, c.kubectlArgs("annotate", w.ref(), "-n", namespace,
		c.ReplicasBeforeSleepKey()+"-", "--field-manager="+FieldManager)...)
	if err != nil {
		return fmt.Errorf("clear replicas record of %s/%s: %w", namespace, w.ref(), err)
	}

	report.changed(w.ref())

	return nil
}

// scale sets replicas through the scale subresource — the narrow write
// the "deployments/scale" RBAC verb covers, and one that cannot touch
// the pod template — owned by the gemaal field manager.
func (c *Cluster) scale(ctx context.Context, namespace string, w workload, replicas int) error {
	err := c.runner().Run(ctx, c.kubectlArgs("patch", w.ref(), "-n", namespace,
		"--subresource=scale", "--type=merge",
		"-p", fmt.Sprintf(`{"spec":{"replicas":%d}}`, replicas),
		"--field-manager="+FieldManager)...)
	if err != nil {
		return fmt.Errorf("scale %s/%s to %d: %w", namespace, w.ref(), replicas, err)
	}

	return nil
}

// cnpgCluster is the slice of a CloudNativePG Cluster sleep reads.
type cnpgCluster struct {
	Name        string
	Hibernation string
}

func (cl cnpgCluster) ref() string { return "cluster/" + cl.Name }

// isNotFound reports whether a kubectl error says the thing is not there
// (ExecRunner folds kubectl's stderr into the error).
func isNotFound(err error) bool {
	msg := err.Error()

	return strings.Contains(msg, "NotFound") || strings.Contains(msg, "the server could not find the requested resource")
}

// laneClusters lists the lane's CloudNativePG Clusters: those whose
// helm release is in the lane, and those named "<release>-pg" for a
// release in the lane (the "<component>-<lane>-infra-pg" pattern), and
// the lane's own Cluster "<lane>-pg" (pkg/lane's name for every product).
//
// CloudNativePG is probed with a raw GET of its own API group, which
// unlike `kubectl api-resources` is not failed by an unrelated broken
// aggregated API. Not found means CNPG is not installed: no databases, no
// error. Any other failure is returned for the caller to join with the
// rest, not to stop on.
func (c *Cluster) laneClusters(ctx context.Context, namespace, lane string) ([]cnpgCluster, error) {
	_, err := c.runner().Output(ctx, c.kubectlArgs("get", "--raw", "/apis/"+cnpgAPIGroup+"/v1")...)
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}

		return nil, fmt.Errorf("discover %s (databases of the lane left as they are): %w", cnpgAPIGroup, err)
	}

	out, err := c.runner().Output(ctx,
		c.kubectlArgs("get", cnpgClusterResource, "-n", namespace, "-o", "json")...)
	if err != nil {
		return nil, fmt.Errorf("list CNPG clusters in %s (databases of the lane left as they are): %w", namespace, err)
	}

	var list struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
				Labels      map[string]string `json:"labels"`
			} `json:"metadata"`
		} `json:"items"`
	}

	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("parse CNPG cluster list: %w", err)
	}

	var found []cnpgCluster

	for i := range list.Items {
		m := &list.Items[i].Metadata

		owner := releaseOf(m.Annotations, m.Labels)
		if !ReleaseInLane(owner, lane) && !ReleaseInLane(strings.TrimSuffix(m.Name, "-pg"), lane) &&
			m.Name != lane+lanepkg.ClusterSuffix {
			continue
		}

		found = append(found, cnpgCluster{Name: m.Name, Hibernation: m.Annotations[CNPGHibernationAnnotation]})
	}

	sort.Slice(found, func(i, j int) bool { return found[i].Name < found[j].Name })

	return found, nil
}

func (c *Cluster) hibernate(ctx context.Context, namespace string, cl cnpgCluster, report *LaneReport) error {
	if cl.Hibernation == "on" {
		report.unchanged(cl.ref())

		return nil
	}

	err := c.runner().Run(ctx, c.kubectlArgs("annotate", cnpgClusterResource+"/"+cl.Name, "-n", namespace,
		CNPGHibernationAnnotation+"=on", "--overwrite", "--field-manager="+FieldManager)...)
	if err != nil {
		return fmt.Errorf("hibernate %s/%s: %w", namespace, cl.ref(), err)
	}

	report.changed(cl.ref())

	return nil
}

func (c *Cluster) resume(ctx context.Context, namespace string, cl cnpgCluster, asleep bool, report *LaneReport) error {
	// An annotation of any value is removed — removed, never set to
	// "off". A Cluster that carries none, in a lane still recorded as
	// asleep, may be coming up from an interrupted wake: waited for too.
	if cl.Hibernation == "" && !asleep {
		report.unchanged(cl.ref())

		return nil
	}

	if cl.Hibernation != "" {
		err := c.runner().Run(ctx, c.kubectlArgs("annotate", cnpgClusterResource+"/"+cl.Name, "-n", namespace,
			CNPGHibernationAnnotation+"-", "--field-manager="+FieldManager)...)
		if err != nil {
			return fmt.Errorf("resume %s/%s: %w", namespace, cl.ref(), err)
		}

		report.changed(cl.ref())
	} else {
		report.unchanged(cl.ref())
	}

	if err := c.waitClusterReady(ctx, namespace, cl); err != nil {
		return fmt.Errorf("wait for %s/%s to be Ready after resuming it: %w", namespace, cl.ref(), err)
	}

	return nil
}

// DefaultDBPollInterval is how often wake looks at a resuming Cluster.
const DefaultDBPollInterval = 3 * time.Second

// waitClusterReady polls the Cluster with `kubectl get` until it is Ready
// and no longer hibernated, or DBReadyTimeout passes. Polling instead of
// `kubectl wait` keeps the role at get/list/patch: wait needs watch.
func (c *Cluster) waitClusterReady(ctx context.Context, namespace string, cl cnpgCluster) error {
	interval := c.pollInterval
	if interval <= 0 {
		interval = DefaultDBPollInterval
	}

	timeout := c.dbReadyTimeout()
	deadline := time.Now().Add(timeout)

	for {
		ready, why := c.clusterReady(ctx, namespace, cl)
		if ready {
			return nil
		}

		if !time.Now().Add(interval).Before(deadline) {
			return fmt.Errorf("not Ready after %s: %s", timeout, why)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// clusterReady reads one Cluster: Ready is True, the hibernation
// annotation is gone, and CNPG no longer reports it hibernated (a stale
// Ready from before the hibernation must not pass). A failed read is
// "not ready" with its reason, retried until the deadline.
func (c *Cluster) clusterReady(ctx context.Context, namespace string, cl cnpgCluster) (bool, string) {
	out, err := c.runner().Output(ctx, c.kubectlArgs("get", cnpgClusterResource, cl.Name, "-n", namespace, "-o", "json")...)
	if err != nil {
		return false, err.Error()
	}

	var obj struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Status struct {
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	}

	if err := json.Unmarshal([]byte(out), &obj); err != nil {
		return false, "unreadable Cluster: " + err.Error()
	}

	if v, ok := obj.Metadata.Annotations[CNPGHibernationAnnotation]; ok {
		return false, "still annotated " + CNPGHibernationAnnotation + "=" + v
	}

	ready := false

	for _, cond := range obj.Status.Conditions {
		switch {
		case cond.Type == "Ready" && cond.Status == "True":
			ready = true
		case cond.Type == CNPGHibernationAnnotation && cond.Status == "True":
			return false, "CNPG still reports the Cluster hibernated"
		}
	}

	if !ready {
		return false, "condition Ready is not True"
	}

	return true, ""
}
