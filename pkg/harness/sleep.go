package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Sleep and wake.
//
// An idle employee lane SLEEPS instead of being deleted: its workloads
// scale to zero and its database is hibernated, so nothing runs and
// nothing is lost, and WAKE brings it back as it was. CI lanes keep
// their delete — this is the library half; WHEN a lane sleeps is the
// service's sweep, not this file.
//
// The contract, in one place so the service half and any reviewer read
// the same thing:
//
//   - Scope: the Deployments and StatefulSets that belong to the lane's
//     releases (<component>-<lane>, -infra, -db — ReleaseInLane), by the
//     meta.helm.sh/release-name annotation, else the
//     app.kubernetes.io/instance label (releaseOf). Another lane's
//     objects, and objects of no release, are never touched.
//   - Sleep records each workload's current replicas in the annotation
//     <labelDomain>/replicas-before-sleep (gemaal.io by default), then
//     scales it to 0 through the scale subresource with field manager
//     "gemaal". The annotation is written FIRST: an interrupted sleep
//     leaves a workload recorded, never silently lost.
//   - A workload already at 0 is skipped (it is asleep, or was never
//     running): the first sleep's record is never overwritten by a 0.
//   - Wake restores the recorded replicas through the same scale
//     subresource and then removes the annotation (scale first: an
//     interrupted wake is retried by the next one). A workload that
//     already runs again — a helm upgrade restored it — only loses the
//     stale annotation.
//   - A CloudNativePG Cluster of the lane (a Cluster whose release is in
//     the lane, or named <release>-pg for a release in the lane — the
//     "<component>-<lane>-infra-pg" pattern) is hibernated with the
//     cnpg.io/hibernation=on annotation (CNPG 1.30: pods are deleted,
//     PVCs kept) and resumed by removing it. Nothing is deleted.
//   - Both are idempotent: running either twice changes nothing the
//     second time.
//
// helm upgrade of a sleeping lane: see Cluster.ForceConflicts and
// gemaalctl install, which wakes the lane before it upgrades.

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
// "statefulset/y", "cluster/z"): Changed were written, Unchanged were
// already in the wanted state.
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

// SleepLane puts a lane to sleep: workloads to zero (replicas recorded
// in the annotation), the lane's CNPG Clusters hibernated. Idempotent.
// It keeps going past one object's failure — sleeping most of a lane
// beats sleeping none of it — and returns every failure joined.
func (c *Cluster) SleepLane(ctx context.Context, namespace, lane string) (LaneReport, error) {
	return c.laneOp(ctx, namespace, lane, true)
}

// WakeLane is the inverse: the CNPG Clusters resume first (the database
// must be coming up before the applications that want it), then each
// workload gets its recorded replicas back. Idempotent; a lane that
// never slept is a no-op.
func (c *Cluster) WakeLane(ctx context.Context, namespace, lane string) (LaneReport, error) {
	return c.laneOp(ctx, namespace, lane, false)
}

func (c *Cluster) laneOp(ctx context.Context, namespace, lane string, sleep bool) (LaneReport, error) {
	var report LaneReport

	if err := ValidateLane(lane); err != nil {
		return report, err
	}

	if err := validName(namespace, "namespace", MaxNamespaceLen); err != nil {
		return report, err
	}

	workloads, err := c.laneWorkloads(ctx, namespace, lane)
	if err != nil {
		return report, err
	}

	clusters, err := c.laneClusters(ctx, namespace, lane)
	if err != nil {
		return report, err
	}

	var errs []error

	if sleep {
		for i := range workloads {
			errs = append(errs, c.sleepWorkload(ctx, namespace, workloads[i], &report))
		}

		for _, cl := range clusters {
			errs = append(errs, c.hibernate(ctx, namespace, cl, &report))
		}
	} else {
		for _, cl := range clusters {
			errs = append(errs, c.resume(ctx, namespace, cl, &report))
		}

		for i := range workloads {
			errs = append(errs, c.wakeWorkload(ctx, namespace, workloads[i], &report))
		}
	}

	return report, errors.Join(errs...)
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

// laneClusters lists the lane's CloudNativePG Clusters: those whose
// helm release is in the lane, and those named "<release>-pg" for a
// release in the lane (the "<component>-<lane>-infra-pg" pattern).
// Nothing is returned, and nothing asked of the API server beyond
// discovery, when CloudNativePG is not installed.
func (c *Cluster) laneClusters(ctx context.Context, namespace, lane string) ([]cnpgCluster, error) {
	groups, err := c.runner().Output(ctx,
		c.kubectlArgs("api-resources", "--api-group="+cnpgAPIGroup, "--no-headers", "-o", "name")...)
	if err != nil {
		return nil, fmt.Errorf("discover %s: %w", cnpgAPIGroup, err)
	}

	if !strings.Contains(groups, cnpgClusterResource) {
		return nil, nil
	}

	out, err := c.runner().Output(ctx,
		c.kubectlArgs("get", cnpgClusterResource, "-n", namespace, "-o", "json")...)
	if err != nil {
		return nil, fmt.Errorf("list CNPG clusters in %s: %w", namespace, err)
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
		if !ReleaseInLane(owner, lane) && !ReleaseInLane(strings.TrimSuffix(m.Name, "-pg"), lane) {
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

func (c *Cluster) resume(ctx context.Context, namespace string, cl cnpgCluster, report *LaneReport) error {
	if cl.Hibernation == "" {
		report.unchanged(cl.ref())

		return nil
	}

	err := c.runner().Run(ctx, c.kubectlArgs("annotate", cnpgClusterResource+"/"+cl.Name, "-n", namespace,
		CNPGHibernationAnnotation+"-", "--field-manager="+FieldManager)...)
	if err != nil {
		return fmt.Errorf("resume %s/%s: %w", namespace, cl.ref(), err)
	}

	report.changed(cl.ref())

	return nil
}
