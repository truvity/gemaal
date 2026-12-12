package harness

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	lanepkg "github.com/truvity/gemaal/pkg/lane"
)

// DefaultLabelDomain prefixes the ledger labels; a deployment may brand
// its own (docs/design.md, "The ledger").
const DefaultLabelDomain = "gemaal.io"

// KeepUntilLayout is the label-safe timestamp encoding for keep-until.
// Kubernetes label values forbid ':', so RFC3339 cannot ride a label;
// basic ISO 8601 in UTC is alphanumeric, sortable and still readable in
// `kubectl get secret --show-labels`.
const KeepUntilLayout = "20060102T150405Z"

// DefaultHelmTimeout bounds each helm --wait: enough for a
// finalizer-heavy ring chart ON A COLD CLUSTER, short enough that a
// wedged install still surfaces as an error instead of a hung test job.
//
// 10m, not 5m: measured on devel (2026-08-26, off-hours), a ring-pair
// deploy after karpenter consolidation pays node scale-up + image pulls
// + EBS PVC provisioning — the CNPG volume alone took >5m — and four
// consecutive CI runs died in `helm --wait` before the database existed
// while every component crash-looped awaiting it. Warm-cluster deploys
// finish in ~2m; the budget must cover the cold path.
const DefaultHelmTimeout = 10 * time.Minute

// labelValue is the Kubernetes label-value shape the execution id must
// have to ride the release Secret.
var labelValue = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`)

// Labels is the gemaal ledger stamp for one install — what the service
// reads back from the release Secret. Zero-valued fields are omitted
// (an absent ttl means the tier default applies).
type Labels struct {
	// TTL is this tenant's time-to-live from last activity, as a Go
	// duration string ("24h").
	TTL string

	// KeepUntil holds the tenant until an absolute time, whatever the
	// TTL says.
	KeepUntil time.Time

	// ExecutionID tags the test run performing this install — what
	// execution-scoped assertions filter by.
	ExecutionID string
}

// pairs renders the ledger as helm --labels key=value entries, in ledger
// order (ttl, keep-until, execution-id), validating as it goes.
func (l Labels) pairs(domain string) ([]string, error) {
	var pairs []string

	if l.TTL != "" {
		if _, err := time.ParseDuration(l.TTL); err != nil {
			return nil, fmt.Errorf("ttl label: %w", err)
		}

		pairs = append(pairs, domain+"/ttl="+l.TTL)
	}

	if !l.KeepUntil.IsZero() {
		pairs = append(pairs, domain+"/keep-until="+l.KeepUntil.UTC().Format(KeepUntilLayout))
	}

	if l.ExecutionID != "" {
		if len(l.ExecutionID) > 63 || !labelValue.MatchString(l.ExecutionID) {
			return nil, fmt.Errorf("execution id %q is not a valid label value", l.ExecutionID)
		}

		pairs = append(pairs, domain+"/execution-id="+l.ExecutionID)
	}

	return pairs, nil
}

// DefaultExecutionID derives an execution id for this run: the CI run
// coordinates when present (matching the CI release name), otherwise a
// timestamp — distinct across re-runs in the same standing tenant, which
// is exactly what execution-scoped assertions need.
func DefaultExecutionID(now time.Time) string {
	if r, ok := ciRelease(); ok {
		return r
	}

	return "local-" + now.UTC().Format(KeepUntilLayout)
}

// Cluster is the harness's toolbox for one cluster: client-side helm
// installs stamped with the ledger labels (helm >= 3.13 --labels, on the
// release Secret), ring-pair ordering, and the kubectl-side helpers
// tests need. It installs into a namespace; it never creates one.
type Cluster struct {
	// Kubecontext targets a kubeconfig context (empty = current).
	Kubecontext string

	// Kubeconfig overrides the ambient kubeconfig for helm and kubectl.
	Kubeconfig string

	// Runner executes helm and kubectl; ExecRunner when nil.
	Runner Runner

	// HelmTimeout bounds each helm --wait; DefaultHelmTimeout when zero.
	HelmTimeout time.Duration

	// RolloutTimeout bounds each Deployment rollout wait;
	// DefaultRolloutTimeout when zero.
	RolloutTimeout time.Duration

	// RolloutPollInterval paces WaitForDeploymentsAtVersion's polling of
	// each Deployment's own JSON; DefaultRolloutPollInterval when zero.
	// Tests set this small to poll a scripted sequence without the wall
	// clock in the way.
	RolloutPollInterval time.Duration

	// LabelDomain prefixes the ledger labels; DefaultLabelDomain when
	// empty.
	LabelDomain string

	// Tier names the environment/context tier this Cluster runs
	// against. Empty auto-detects from Kubecontext via DetectTier, so
	// every existing caller — which never heard of tiers and never set
	// this field — keeps today's direct-ClusterIP ServiceURL behavior
	// on every context that is not kind's own "kind-*" convention.
	Tier string

	// ForwardReadyTimeout bounds how long ServiceURL waits for a kind
	// tier port-forward's "Forwarding from" line; DefaultForwardReadyTimeout
	// when zero.
	ForwardReadyTimeout time.Duration

	// ForceConflicts adds helm's --server-side=true --force-conflicts to
	// EVERY install (Helm 4 only). Normally unset: an install of an employee lane
	// (Install.Lane) forces conflicts by itself, see lane_install.go.
	ForceConflicts bool

	// HelmBinary is the helm executable; "helm" on PATH when empty.
	HelmBinary string

	// DBReadyTimeout bounds how long wake waits for a resumed CNPG
	// Cluster to be Ready; DefaultDBReadyTimeout when zero.
	DBReadyTimeout time.Duration

	// pollInterval is how often wake polls a resuming Cluster;
	// DefaultDBPollInterval when zero (tests shorten it).
	pollInterval time.Duration

	// SleepHold is how long SleepLane holds a lane against the TTL sweep
	// (keep-until); DefaultSleepHold when zero. WakeHold is the hold WakeLane
	// leaves in its place: DefaultWakeHold when zero, none when negative.
	SleepHold time.Duration
	WakeHold  time.Duration

	helmProbe helmProbe
	clock     func() time.Time

	// forwardStart starts a kind tier port-forward's subprocess;
	// execForwardStart (a real kubectl) when nil. Tests script this
	// seam the way stubRunner scripts kubectl — Run and Output on the
	// Runner interface both block to completion, which a port-forward
	// never reaches on its own, so it needs a seam of its own.
	forwardStart forwardStarter

	forwardsMu sync.Mutex
	forwards   []*PortForward

	// CNPGProbeStall is the opt-in mitigation for a CNPG Cluster whose
	// instance pod is unreachable from the operator (probestall.go). The
	// zero value is OFF; the environment can turn it on.
	CNPGProbeStall CNPGProbeStall

	// stall holds the detector — and with it the one spent pod deletion —
	// for the life of this Cluster value; stallClock replaces time.Now in
	// tests.
	stallMu    sync.Mutex
	stall      *stallDetector
	stallClock func() time.Time
}

// tier resolves this Cluster's effective tier: Tier when set, else
// DetectTier(Kubecontext).
func (c *Cluster) tier() string {
	if c.Tier != "" {
		return c.Tier
	}

	return DetectTier(c.Kubecontext)
}

func (c *Cluster) runner() Runner {
	if c.Runner != nil {
		return c.Runner
	}

	return ExecRunner{}
}

func (c *Cluster) helmTimeout() time.Duration {
	if c.HelmTimeout > 0 {
		return c.HelmTimeout
	}

	return DefaultHelmTimeout
}

func (c *Cluster) labelDomain() string {
	if c.LabelDomain != "" {
		return c.LabelDomain
	}

	return DefaultLabelDomain
}

// helmArgs builds a helm invocation with the cluster's global flags.
func (c *Cluster) helmArgs(args ...string) []string {
	argv := append([]string{c.helmBinary()}, args...)

	if c.Kubecontext != "" {
		argv = append(argv, "--kube-context", c.Kubecontext)
	}

	if c.Kubeconfig != "" {
		argv = append(argv, "--kubeconfig", c.Kubeconfig)
	}

	return argv
}

// kubectlArgs builds a kubectl invocation with the cluster's global
// flags.
func (c *Cluster) kubectlArgs(args ...string) []string {
	argv := []string{"kubectl"}

	if c.Kubecontext != "" {
		argv = append(argv, "--context", c.Kubecontext)
	}

	if c.Kubeconfig != "" {
		argv = append(argv, "--kubeconfig", c.Kubeconfig)
	}

	return append(argv, args...)
}

// Install describes one helm release to install.
type Install struct {
	// Release names the release — usually the tenant's Release, or its
	// InfraRelease companion.
	Release string

	// Chart is a local path, a packaged .tgz, or an OCI ref.
	Chart string

	// ValuesFiles pass through as helm --values, in order (later files
	// win under helm's own precedence).
	ValuesFiles []string

	// Set passes through as helm --set.
	Set []string

	// Version passes through as helm --version -- see Pair.Version.
	Version string

	// Labels is the ledger stamp for this release.
	Labels Labels

	// Lane is the lane (lane mode) this release belongs to: Tenant.Lane.
	// When set, Install wakes a sleeping employee lane first, forces
	// helm's conflicts on Helm 4 for one, and stamps the ledger
	// execution-id with the lane (lane_install.go).
	Lane string

	// laneReady marks a lane the caller (InstallPair) already prepared.
	laneReady bool
}

// Install runs `helm upgrade --install --wait` with the ledger labels
// stamped on the release Secret. The release name is bounds-asserted
// first — failing here beats failing inside helm. With the opt-in
// CNPGProbeStall mitigation on, a CNPG Cluster stalling during the wait
// is repaired once or fails the install (probestall.go).
func (c *Cluster) Install(ctx context.Context, namespace string, in Install) error {
	if err := validName(in.Release, "release", MaxReleaseLen); err != nil {
		return err
	}

	in, err := c.prepareLaneInstall(ctx, namespace, in)
	if err != nil {
		return err
	}

	labels, err := in.Labels.pairs(c.labelDomain())
	if err != nil {
		return err
	}

	argv := c.helmArgs("upgrade", "--install", in.Release, in.Chart, "--namespace", namespace)
	argv = append(argv, "--wait", "--timeout", c.helmTimeout().String())

	if in.Version != "" {
		argv = append(argv, "--version", in.Version)
	}

	if c.forceConflicts(ctx, namespace, in.Lane) {
		// --server-side=true is not optional: under the default "auto" Helm 4
		// follows the previous release's method, and for a release Helm 3
		// applied client-side it rejects --force-conflicts outright.
		argv = append(argv, "--server-side=true", "--force-conflicts")
	}

	if len(labels) > 0 {
		argv = append(argv, "--labels", strings.Join(labels, ","))
	}

	for _, f := range in.ValuesFiles {
		argv = append(argv, "--values", f)
	}

	for _, s := range in.Set {
		argv = append(argv, "--set", s)
	}

	if err := c.runWatchingProbeStall(ctx, stallScope{Namespace: namespace, Release: in.Release}, func(ctx context.Context) error {
		return c.runner().Run(ctx, argv...)
	}); err != nil {
		return err
	}

	// An employee lane's hold of ours ends with the install: it refreshes the
	// release's age, and Helm carries Secret labels into the next revision.
	if in.Lane != "" && TierForLane(in.Lane) == TierEmployee && in.Labels.KeepUntil.IsZero() {
		c.endHold(ctx, namespace, in.Release)
	}

	return nil
}

// Uninstall removes one release, waiting for its resources to go. A
// release that is not there is not an error (--ignore-not-found), so
// uninstalling a partial install is safe.
func (c *Cluster) Uninstall(ctx context.Context, namespace, release string) error {
	argv := c.helmArgs("uninstall", release, "--namespace", namespace)
	argv = append(argv, "--ignore-not-found", "--wait", "--timeout", c.helmTimeout().String())

	return c.runner().Run(ctx, argv...)
}

// InfraRelease returns the ring2 companion release name for an app
// release: "<release>-infra" — the derivation is fixed so the ring can
// never disagree about its own names.
func InfraRelease(release string) string { return release + "-infra" }

// DBRelease returns the platform database release name for an app
// release: "<release>-db" — the database and its roles in the cluster
// the namespace shares, installed from the platform's database chart.
func DBRelease(release string) string { return release + "-db" }

// Pair describes a ring install: the optional database release, the
// infrastructure chart (ring2) and the application chart (ring3), all
// stamped with the same ledger labels. Release names derive from the
// tenant — app = tenant.Release, infra = InfraRelease of it, db =
// DBRelease of it — and are not configurable separately.
type Pair struct {
	// InfraChart is the ring2 chart (queues, claims, buckets). Empty
	// installs no infra release.
	InfraChart string

	// AppChart is the ring3 chart (the application).
	AppChart string

	// ValuesFiles pass through to the infra and app releases as helm
	// --values.
	ValuesFiles []string

	// Set passes through to the infra and app releases as helm --set.
	Set []string

	// InfraValuesFiles and InfraSet reach ONLY the infra release, after the
	// shared ValuesFiles and Set (helm's later-wins order: shared --values,
	// the release's own --values, shared --set, the release's own --set).
	// For charts whose infra schema refuses the app's keys, or where one key
	// means different things in the two charts.
	InfraValuesFiles []string
	InfraSet         []string

	// AppValuesFiles and AppSet reach ONLY the app release, in the same
	// position after the shared ones.
	AppValuesFiles []string
	AppSet         []string

	// Version pins the chart version for the infra and app releases --
	// REQUIRED when the charts are OCI references (helm's "latest" across
	// prerelease tags is not a resolution to trust), meaningless for
	// local tarballs, whose name carries the version.
	Version string

	// InfraVersion pins the infra chart's version when it differs from
	// Version. Empty: the infra release takes Version, since one product
	// usually versions both charts together.
	InfraVersion string

	// DBChart is the platform database chart. Empty installs no
	// database release. It takes its OWN values (DBValuesFiles, DBSet,
	// DBVersion), never the application's: the database chart's values
	// are a different document.
	DBChart       string
	DBValuesFiles []string
	DBSet         []string
	DBVersion     string

	// Labels is the ledger stamp, applied to every release.
	Labels Labels
}

// InstallPair installs the database release, then ring2, then ring3 —
// the infrastructure and the application's pre-install hooks
// (migrations) need the database standing.
func (c *Cluster) InstallPair(ctx context.Context, tenant Tenant, p Pair) error {
	var installs []Install

	if p.DBChart != "" {
		installs = append(installs, Install{
			Release: DBRelease(tenant.Release), Chart: p.DBChart,
			ValuesFiles: p.DBValuesFiles, Set: p.DBSet, Version: p.DBVersion, Labels: p.Labels,
		})
	}

	if p.InfraChart != "" {
		installs = append(installs, Install{
			Release: InfraRelease(tenant.Release), Chart: p.InfraChart,
			ValuesFiles: slices.Concat(p.ValuesFiles, p.InfraValuesFiles),
			Set:         slices.Concat(p.Set, p.InfraSet),
			Version:     cmp.Or(p.InfraVersion, p.Version), Labels: p.Labels,
		})
	}

	installs = append(installs, Install{
		Release: tenant.Release, Chart: p.AppChart,
		ValuesFiles: slices.Concat(p.ValuesFiles, p.AppValuesFiles),
		Set:         slices.Concat(p.Set, p.AppSet),
		Version:     p.Version, Labels: p.Labels,
	})

	// Lane mode: wake once for the whole ring, and stamp every member.
	if err := c.prepareLanePair(ctx, tenant, installs); err != nil {
		return err
	}

	for i := range installs {
		if err := c.Install(ctx, tenant.Namespace, installs[i]); err != nil {
			return err
		}
	}

	return nil
}

// UninstallPair uninstalls in reverse ring order: the application, then
// its infrastructure, then the database release. It STOPS at the first
// failure: an application that did not uninstall may still be
// connected, so its infrastructure and its database stay until the
// application is gone. Absent members are not an error
// (--ignore-not-found).
func (c *Cluster) UninstallPair(ctx context.Context, tenant Tenant) error {
	for _, release := range []string{tenant.Release, InfraRelease(tenant.Release), DBRelease(tenant.Release)} {
		if err := c.Uninstall(ctx, tenant.Namespace, release); err != nil {
			return fmt.Errorf("uninstall %s (later ring members kept): %w", release, err)
		}
	}

	return nil
}

// LaneUninstall is what UninstallLane did: the releases it removed, in
// order, and the releases that mention the lane but that the lane grammar
// does not attribute to it, which it left alone.
type LaneUninstall struct {
	Removed       []string
	NotAttributed []string
}

// UninstallLane removes every helm release of the lane in the namespace:
// the application releases first, then every -infra release, then every
// -db release last (a lane can hold more than one database release, for
// example <slot>-<lane>-db next to <component>-<lane>-db). It STOPS at the
// first failure, and the error names the releases that were kept, for the
// same reason as UninstallPair: an application that did not uninstall may
// still be connected, so its infrastructure and databases stay.
//
// The releases are found by listing the namespace's helm release Secrets
// by label (metadata only, never a Secret's data) and attributing each by
// lane.FromRelease. A release the grammar does not attribute to the lane
// is never touched: another lane's releases are not mentioned, but a
// release that carries the lane's name without being attributed to it (the
// bare lane name, or a name like us-<lane>-atoom-db) is reported in
// NotAttributed. A lane with no releases is not an error.
func (c *Cluster) UninstallLane(ctx context.Context, namespace, laneName string) (LaneUninstall, error) {
	var report LaneUninstall

	if err := lanepkg.Validate(laneName); err != nil {
		return report, err
	}

	secrets, err := c.releaseSecrets(ctx, namespace, "owner=helm", func(string) bool { return true })
	if err != nil {
		return report, err
	}

	var apps, infras, dbs []string

	for _, s := range secrets {
		l, ok := lanepkg.FromRelease(s.release)

		switch {
		case ok && l.Name == laneName:
			switch {
			case strings.HasSuffix(s.release, lanepkg.InfraSuffix):
				infras = append(infras, s.release)
			case strings.HasSuffix(s.release, lanepkg.DBSuffix):
				dbs = append(dbs, s.release)
			default:
				apps = append(apps, s.release)
			}
		case !ok && mentionsLane(s.release, laneName):
			report.NotAttributed = append(report.NotAttributed, s.release)
		}
	}

	order := append(append(apps, infras...), dbs...)

	for i, release := range order {
		if err := c.Uninstall(ctx, namespace, release); err != nil {
			kept := ""
			if rest := order[i+1:]; len(rest) > 0 {
				kept = " (later releases kept: " + strings.Join(rest, ", ") + ")"
			}

			return report, fmt.Errorf("uninstall %s%s: %w", release, kept, err)
		}

		report.Removed = append(report.Removed, release)
	}

	return report, nil
}

// mentionsLane reports whether the lane's name appears in a release name
// as whole hyphen-separated segments.
func mentionsLane(release, laneName string) bool {
	return strings.Contains("-"+release+"-", "-"+laneName+"-")
}

// ClusterValuesFile writes the opaque per-cluster values from
// gemaal.yaml to a temp file under the top-level `gemaal:` key — charts
// read them as .Values.gemaal. Hand it to helm as the FIRST --values so
// later files and --set still win under helm's own precedence. The
// caller removes the file.
func ClusterValuesFile(values map[string]any) (string, error) {
	data, err := yaml.Marshal(map[string]any{"gemaal": values})
	if err != nil {
		return "", fmt.Errorf("marshal gemaal values: %w", err)
	}

	tmp, err := os.CreateTemp("", "gemaal-values-*.yaml")
	if err != nil {
		return "", err
	}

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()

		return "", err
	}

	return tmp.Name(), tmp.Close()
}
