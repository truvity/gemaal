package harness

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// What an install into a lane needs beyond helm itself, wired into
// Cluster.Install and Cluster.InstallPair so that every caller — gemaalctl
// install, a Suite's Deploy hook, a test calling InstallPair — gets it
// without having to know:
//
//   - a sleeping employee lane is WOKEN first (a hibernated database
//     would stall the release's migrations; workloads would re-run the
//     old version at zero), see PrepareLane;
//   - on Helm 4, conflicts are FORCED (Helm 4 applies server-side, where
//     spec.replicas is owned by the "gemaal" field manager after a sleep
//     or wake, and a plain upgrade would fail on it) — but only for an
//     employee lane in a namespace gemaal owns the shape of, see
//     laneForceApplies;
//   - the ledger execution-id is the lane, exactly: the CNPG stall
//     repair, and anything else that scopes by execution, reads it.

// DefaultDBReadyTimeout bounds how long wake waits for a resumed
// CloudNativePG Cluster to be Ready: a cold start of a node and a volume
// attach is minutes, not seconds.
const DefaultDBReadyTimeout = 5 * time.Minute

func (c *Cluster) helmBinary() string {
	if c.HelmBinary != "" {
		return c.HelmBinary
	}

	return "helm"
}

func (c *Cluster) dbReadyTimeout() time.Duration {
	if c.DBReadyTimeout > 0 {
		return c.DBReadyTimeout
	}

	return DefaultDBReadyTimeout
}

// ExecutionID is the ledger execution id of this tenant's installs: the
// lane, exactly, in lane mode (so a re-run of one lane is one execution
// scope, and tooling can recover the lane from the label), else
// DefaultExecutionID.
func (t Tenant) ExecutionID(now time.Time) string {
	if t.Lane != "" {
		return t.Lane
	}

	return DefaultExecutionID(now)
}

// helmProbe caches the one `helm version` per Cluster.
type helmProbe struct {
	mu   sync.Mutex
	done bool
	ok   bool
}

// HelmSupportsForceConflicts reports whether the helm this Cluster runs
// is Helm 4 or newer, the versions that have --force-conflicts (and
// server-side apply to conflict in). An error means it could not tell.
func (c *Cluster) HelmSupportsForceConflicts(ctx context.Context) (bool, error) {
	out, err := c.runner().Output(ctx, c.helmBinary(), "version", "--template", "{{.Version}}")
	if err != nil {
		return false, fmt.Errorf("helm version: %w", err)
	}

	major, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(out), "v"), ".")

	n, err := strconv.Atoi(major)
	if err != nil {
		return false, fmt.Errorf("helm version: cannot read a major version from %q", strings.TrimSpace(out))
	}

	return n >= 4, nil
}

// helmForceSupported is HelmSupportsForceConflicts, asked once per
// Cluster. A failed probe is a loud warning, not a silent skip: without
// the flag a Helm 4 upgrade of a slept lane stops on a spec.replicas
// conflict, and the operator should know why.
func (c *Cluster) helmForceSupported(ctx context.Context) bool {
	c.helmProbe.mu.Lock()
	defer c.helmProbe.mu.Unlock()

	if !c.helmProbe.done {
		ok, err := c.HelmSupportsForceConflicts(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr,
				"harness: WARNING: cannot tell whether helm supports --force-conflicts (%v); not passing it — "+
					"on Helm 4 an upgrade of a slept lane may fail on a spec.replicas conflict\n", err)
		}

		c.helmProbe.done, c.helmProbe.ok = true, ok
	}

	return c.helmProbe.ok
}

// laneForceApplies reports whether an install into this lane and namespace
// may force helm's server-side conflicts: an employee lane only (a CI
// lane never sleeps, so there is nothing to take back) and only in a
// namespace that is the installation's "-test" namespace or the lane's
// own personal namespace (emp-<slug> before the -test namespace exists).
// Forcing steals fields from every other manager, so an overridden or
// foreign namespace never gets it.
func laneForceApplies(namespace, lane string) bool {
	if lane == "" || TierForLane(lane) != TierEmployee || ValidateLane(lane) != nil {
		return false
	}

	return ValidateTestNamespace(namespace) == nil || namespace == lane
}

// forceConflicts decides the install's --force-conflicts.
func (c *Cluster) forceConflicts(ctx context.Context, namespace, lane string) bool {
	if c.ForceConflicts {
		return true
	}

	return laneForceApplies(namespace, lane) && c.helmForceSupported(ctx)
}

// PrepareLane readies a lane for an install into it: an employee lane that
// is asleep is woken (database first, and waited for). Idempotent and a
// no-op for CI lanes, which never sleep, and for an empty lane.
func (c *Cluster) PrepareLane(ctx context.Context, namespace, lane string) error {
	if lane == "" || TierForLane(lane) != TierEmployee {
		return nil
	}

	report, err := c.WakeLane(ctx, namespace, lane)
	if len(report.Changed) > 0 {
		fmt.Fprintf(os.Stderr, "harness: woke lane %s: %s\n", lane, strings.Join(report.Changed, " "))
	}

	if err != nil {
		return fmt.Errorf("wake lane %s before the install: %w", lane, err)
	}

	return nil
}

// prepareLaneInstall applies the lane rules to one install: the ledger
// execution id is the lane (an install that names another is refused, not
// quietly rewritten), and the lane is woken unless the caller already did.
func (c *Cluster) prepareLaneInstall(ctx context.Context, namespace string, in Install) (Install, error) {
	if in.Lane == "" {
		return in, nil
	}

	if err := ValidateLane(in.Lane); err != nil {
		return in, err
	}

	switch id := in.Labels.ExecutionID; id {
	case "":
		in.Labels.ExecutionID = in.Lane
	case in.Lane:
	default:
		return in, fmt.Errorf("release %s: in lane mode the ledger execution-id is the lane %q, not %q (use Tenant.ExecutionID)",
			in.Release, in.Lane, id)
	}

	if !in.laneReady {
		if err := c.PrepareLane(ctx, namespace, in.Lane); err != nil {
			return in, err
		}
	}

	return in, nil
}

// prepareLanePair wakes the tenant's lane once for the whole ring and
// marks every member as belonging to it.
func (c *Cluster) prepareLanePair(ctx context.Context, tenant Tenant, installs []Install) error {
	if tenant.Lane == "" {
		return nil
	}

	if err := c.PrepareLane(ctx, tenant.Namespace, tenant.Lane); err != nil {
		return err
	}

	for i := range installs {
		installs[i].Lane = tenant.Lane
		installs[i].laneReady = true
	}

	return nil
}
