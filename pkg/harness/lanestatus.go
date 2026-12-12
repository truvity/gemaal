package harness

import "context"

// LaneState is what the cluster says about a lane right now: whether its
// workloads and databases are stopped. Age, TTL and holds live on the
// gemaal service's view (the ListTenants RPC), not here.
type LaneState struct {
	// Workloads is the number of the lane's Deployments and StatefulSets.
	Workloads int

	// Databases is the number of the lane's CloudNativePG Clusters.
	Databases int

	// Asleep is true when sleep's mark is on a workload (the recorded
	// replicas) or a database is hibernated.
	Asleep bool

	// Warning is set when the databases could not be read: the state is
	// then the workloads' alone.
	Warning string
}

// LaneState reads the lane's sleep state: read-only, kubectl get only. A
// workload carrying the replicas-before-sleep record, or a hibernated
// CloudNativePG Cluster, means asleep. CloudNativePG not being installed
// is not a problem; any other failure to read the databases is reported
// as a Warning and the workloads decide.
func (c *Cluster) LaneState(ctx context.Context, namespace, lane string) (LaneState, error) {
	var state LaneState

	if err := ValidateLane(lane); err != nil {
		return state, err
	}

	if err := validName(namespace, "namespace", MaxNamespaceLen); err != nil {
		return state, err
	}

	workloads, err := c.laneWorkloads(ctx, namespace, lane)
	if err != nil {
		return state, err
	}

	state.Workloads = len(workloads)

	for i := range workloads {
		state.Asleep = state.Asleep || workloads[i].hasNote
	}

	clusters, err := c.laneClusters(ctx, namespace, lane)
	if err != nil && !isNotFound(err) {
		state.Warning = err.Error()
	}

	state.Databases = len(clusters)

	for _, cl := range clusters {
		state.Asleep = state.Asleep || cl.Hibernation == "on"
	}

	return state, nil
}
