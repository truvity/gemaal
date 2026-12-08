package harness

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Lanes.
//
// A lane is one party's slice of a shared installation namespace: a
// person (emp-<slug>) or one CI run (ci-<run id>). Lanes are what let
// every employee and every CI run share ONE namespace per installation
// (<vendor>-<project>-<customer>-test) without sharing names: a lane's
// releases are <component>-<lane>, <component>-<lane>-infra and
// <component>-<lane>-db, so the lane is recoverable from any release
// name and a release name never collides with another lane's.
//
// Lane mode is opt-in (gemaal.yaml lanes: true, GEMAAL_LANES=true,
// Options.Lanes) — until an installation's -test namespace exists, the
// harness keeps resolving today's emp-<slug> / ci-* namespaces and the
// GEMAAL_RELEASE / r<run>-a<attempt> release names. ResolveLane itself
// has no switch: naming a lane never changes anything by itself.

const (
	// LanePrefixEmployee starts the lane of a person.
	LanePrefixEmployee = "emp-"

	// LanePrefixCI starts the lane of a CI run.
	LanePrefixCI = "ci-"

	// TestNamespaceSuffix ends an installation's shared test namespace.
	TestNamespaceSuffix = "-test"
)

// MaxCNPGClusterName is CloudNativePG's cap on a Cluster's name (its
// admission webhook, validateName in internal/webhook/v1/cluster_webhook.go
// on the 1.30 branch: "the maximum length of a cluster name is 50
// characters", plus a DNS-1035 label — so it starts with a letter).
const MaxCNPGClusterName = 50

// clusterNameSuffix is the longest suffix a lane's CNPG Cluster adds to
// its release: "<release>-infra-pg" (the infra release's own cluster).
const clusterNameSuffix = "-infra-pg"

// ciLane is the CI lane grammar: ci-<digits>, the run id only, no
// attempt, so a re-run of the same run reuses its lane. It is the CI
// form the engine's database sweep recognises.
var ciLane = regexp.MustCompile(`^ci-[0-9]+$`)

// ValidateLane asserts a lane name: emp-<slug> or ci-<digits>, an
// RFC1123 label no longer than a Kubernetes label (63), and short enough
// that a one-letter component still yields every derived name inside its
// bound: Helm's 53 characters for the release and its companions, and
// CloudNativePG's 50 for "<release>-infra-pg".
//
// An employee slug may not end in "-db" or "-infra": "<component>-emp-x-db"
// would then be at once the database release of lane emp-x and the
// application release of lane emp-x-db, and sleep, wake and the sweeps
// select releases by suffix.
//
// Sweeps: the engine's database sweep (pkg/engine/cnpg.go) attributes
// "<component>-ci-<digits>-db" and "<component>-emp-<5 lowercase
// letters>-db" only. Any other slug is a valid lane here — it installs,
// sleeps and wakes — but its orphans are not swept today; the engine
// side is a platform follow-up.
func ValidateLane(lane string) error {
	if err := validName(lane, "lane", MaxNamespaceLen); err != nil {
		return err
	}

	switch {
	case strings.HasPrefix(lane, LanePrefixCI):
		if !ciLane.MatchString(lane) {
			return fmt.Errorf("lane %q: a CI lane is ci-<digits> (the run id, no attempt)", lane)
		}
	case strings.HasPrefix(lane, LanePrefixEmployee):
		// emp-<slug>: validName already refused an empty slug ("emp-"
		// ends in a dash).
		if strings.HasSuffix(lane, "-db") || strings.HasSuffix(lane, "-infra") {
			return fmt.Errorf("lane %q: an employee slug may not end in -db or -infra (it would collide with a ring companion's name)", lane)
		}
	default:
		return fmt.Errorf("lane %q: must start with %q or %q", lane, LanePrefixEmployee, LanePrefixCI)
	}

	// A segment "emp" or "ci" inside the slug would let a lane be read as a
	// suffix of another ("wallet-emp-ci-5" is a release of lane ci-5 too).
	if slug, ok := strings.CutPrefix(lane, LanePrefixEmployee); ok {
		for _, seg := range strings.Split(slug, "-") {
			if seg == "emp" || seg == "ci" {
				return fmt.Errorf("lane %q: an employee slug may not contain an %q or %q segment (a release of it would read as a release of another lane)",
					lane, "emp", "ci")
			}
		}
	}

	// "<c>-<lane>-infra-pg" with a one-character component.
	if limit := MaxCNPGClusterName - len("c-"+clusterNameSuffix); len(lane) > limit {
		return fmt.Errorf("lane %q is %d characters: no room left for a component name inside CloudNativePG's %d-character Cluster name bound (max %d)",
			lane, len(lane), MaxCNPGClusterName, limit)
	}

	return nil
}

// ReleaseName renders the application release of a component in a lane:
// "<component>-<lane>". Both halves are validated, and so are the
// derived "-infra" and "-db" companions: failing here, with the names in
// hand, beats failing inside helm half way through a ring.
func ReleaseName(component, lane string) (string, error) {
	if err := ValidateLane(lane); err != nil {
		return "", err
	}

	if err := validName(component, "component", MaxReleaseLen); err != nil {
		return "", err
	}

	// CNPG's Cluster name is a DNS-1035 label, and so starts with a letter.
	if component[0] < 'a' || component[0] > 'z' {
		return "", fmt.Errorf("component %q must start with a letter", component)
	}

	release := component + "-" + lane

	// The longest companion bounds the whole ring.
	for _, r := range []string{release, InfraRelease(release), DBRelease(release)} {
		if err := validName(r, "release", MaxReleaseLen); err != nil {
			return "", err
		}
	}

	// The lane's own CloudNativePG Clusters: "<release>-infra-pg" and
	// "<release>-pg" (CNPG caps a Cluster name at 50, tighter than Helm's
	// 53 for the release).
	if name := release + clusterNameSuffix; len(name) > MaxCNPGClusterName {
		return "", fmt.Errorf("derived CNPG Cluster name %q is %d characters, over CloudNativePG's %d-character bound: shorten the component",
			name, len(name), MaxCNPGClusterName)
	}

	return release, nil
}

// InfraReleaseName renders "<component>-<lane>-infra", the ring2
// companion of ReleaseName.
func InfraReleaseName(component, lane string) (string, error) {
	r, err := ReleaseName(component, lane)
	if err != nil {
		return "", err
	}

	return InfraRelease(r), nil
}

// DBReleaseName renders "<component>-<lane>-db", the database companion
// of ReleaseName — the form the engine's CNPG sweep grammar attributes.
func DBReleaseName(component, lane string) (string, error) {
	r, err := ReleaseName(component, lane)
	if err != nil {
		return "", err
	}

	return DBRelease(r), nil
}

// ReleaseInLane reports whether a release name belongs to the lane: it
// is "<component>-<lane>" or one of its "-infra" / "-db" companions,
// with a non-empty component. The hyphen is the delimiter, so lane
// ci-12 never claims a release of lane ci-212.
func ReleaseInLane(release, lane string) bool {
	if lane == "" {
		return false
	}

	for _, suffix := range []string{"", "-infra", "-db"} {
		if component, ok := strings.CutSuffix(release, "-"+lane+suffix); ok && component != "" {
			return true
		}
	}

	return false
}

// TierForLane derives the tier from a lane: emp- → employee, ci- → ci,
// anything else → unknown. The lane form of TierForNamespace, for the
// shared test namespace whose own name says nothing about who is in it.
func TierForLane(lane string) string {
	switch {
	case strings.HasPrefix(lane, LanePrefixEmployee):
		return TierEmployee
	case strings.HasPrefix(lane, LanePrefixCI):
		return TierCI
	default:
		return TierUnknown
	}
}

// Tier is the tenant's tier: the lane decides only when lane mode is on
// (Tenant.Lane is set only then), so a repo that never opted in keeps
// the namespace-name rule even if a -test namespace is named and a
// GEMAAL_LANE is exported.
func (t Tenant) Tier() string {
	if strings.HasSuffix(t.Namespace, TestNamespaceSuffix) {
		return TierForLane(t.Lane)
	}

	return TierForNamespace(t.Namespace)
}

// ValidateTestNamespace asserts an installation's shared test namespace:
// a namespace label that ends in "-test". The suffix is a safety rail,
// not decoration: lanes are ephemeral and swept, so a mis-set key must
// not be able to point them at a namespace that is not a test one.
func ValidateTestNamespace(namespace string) error {
	if err := validName(namespace, "test namespace", MaxNamespaceLen); err != nil {
		return err
	}

	if !strings.HasSuffix(namespace, TestNamespaceSuffix) {
		return fmt.Errorf("test namespace %q must end in %q", namespace, TestNamespaceSuffix)
	}

	return nil
}

// LanesEnabled reports whether lane mode is on: Options.Lanes when set,
// else GEMAAL_LANES, else gemaal.yaml's lanes. A malformed GEMAAL_LANES
// must not break a repo that never opted in: it is warned about once and
// ignored, falling back to the committed config (off when the config has
// no lanes key).
func (o Options) LanesEnabled() bool {
	if o.Lanes != nil {
		return *o.Lanes
	}

	if v := strings.TrimSpace(os.Getenv(EnvLanes)); v != "" {
		if on, err := strconv.ParseBool(v); err == nil {
			return on
		}

		warnOnce(EnvLanes+"="+v, fmt.Sprintf("harness: warning: %s=%q is not a boolean; ignoring it (using gemaal.yaml's lanes)", EnvLanes, v))
	}

	return o.Config != nil && o.Config.Lanes
}

// overridesAllowed reports whether explicit values may disagree with the
// lane: Options.AllowOverrides or GEMAAL_LANES_OVERRIDE.
func (o Options) overridesAllowed() bool {
	if o.AllowOverrides {
		return true
	}

	on, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv(EnvLanesOverride)))

	return on
}

var (
	warnedMu sync.Mutex
	warned   = map[string]bool{}
)

// warnOnce prints msg to stderr the first time a key is seen.
func warnOnce(key, msg string) {
	warnedMu.Lock()
	defer warnedMu.Unlock()

	if warned[key] {
		return
	}

	warned[key] = true

	fmt.Fprintln(os.Stderr, msg)
}

// guardNamespace refuses, in lane mode, an explicit namespace that is not
// the configured test namespace: the explicit rung silently winning is how
// a lane ends up somewhere its sweeps and tier rule do not expect, and
// Tenant.Export would then carry the wrong value on into every child
// process. Without a configured test namespace there is nothing to
// disagree with (the personal ladder cannot be recomputed here), so the
// explicit value stands. GEMAAL_LANES_OVERRIDE lets it stand on purpose.
func (o Options) guardNamespace(namespace, source string, lanes bool) error {
	if !lanes {
		return nil
	}

	testNS, _ := o.testNamespace()
	if testNS == "" || namespace == testNS {
		return nil
	}

	if o.overridesAllowed() {
		fmt.Fprintf(os.Stderr, "harness: WARNING: lane mode: namespace %q (%s) is not the test namespace %q; kept because %s is set\n",
			namespace, source, testNS, EnvLanesOverride)

		return nil
	}

	return fmt.Errorf("lane mode: namespace %q (%s) is not the installation's test namespace %q; "+
		"unset it, or set %s=true to run off-lane on purpose", namespace, source, testNS, EnvLanesOverride)
}

// guardRelease refuses, in lane mode, an explicit release that is not one
// of the lane's release forms: sleep, wake and the sweeps find a lane's
// releases by name.
// guardAppRelease refuses, in lane mode with an application named, an
// explicit release that belongs to another component: "wallet-emp-jdoe" is
// a release of the lane, but not of app "dms" in it.
func (o Options) guardAppRelease(release, source, lane string, lanes bool) error {
	if !lanes || lane == "" || o.App == "" || o.overridesAllowed() {
		return nil
	}

	own, err := ReleaseName(o.App, lane)
	if err != nil {
		return err
	}

	if release == own || release == InfraRelease(own) || release == DBRelease(own) {
		return nil
	}

	return fmt.Errorf("lane mode: release %q (%s) is not a release of app %q in lane %q (want %s[-infra|-db])", release, source, o.App, lane, own)
}

func (o Options) guardRelease(release, source, lane string, lanes bool) error {
	if !lanes || lane == "" || ReleaseInLane(release, lane) {
		return nil
	}

	if o.overridesAllowed() {
		fmt.Fprintf(os.Stderr, "harness: WARNING: lane mode: release %q (%s) is not a release of lane %q; kept because %s is set\n",
			release, source, lane, EnvLanesOverride)

		return nil
	}

	return fmt.Errorf("lane mode: release %q (%s) is not a release of lane %q (<component>-%s[-infra|-db]); "+
		"unset it, or set %s=true to run off-lane on purpose", release, source, lane, lane, EnvLanesOverride)
}

// testNamespace is the installation's shared test namespace, from
// Options.TestNamespace, GEMAAL_TEST_NAMESPACE or gemaal.yaml, with its
// source; empty when none is configured.
func (o Options) testNamespace() (namespace, source string) {
	if o.TestNamespace != "" {
		return o.TestNamespace, SourceOption + " test namespace"
	}

	if ns := os.Getenv(EnvTestNamespace); ns != "" {
		return ns, SourceEnv + " " + EnvTestNamespace
	}

	if o.Config != nil && o.Config.TestNamespace != "" {
		return o.Config.TestNamespace, SourceConfig + " testNamespace"
	}

	return "", ""
}

// slugMemo remembers the identity-derived slug within one resolution,
// so a lane and a personal namespace (or two lane callers) cost one
// walk of the evidence chain, not two.
type slugMemo struct {
	slug string
	done bool
}

// ResolveLane resolves the lane of this run:
//
//	Options.Lane → GEMAAL_LANE → CI (ci-<GITHUB_RUN_ID>) →
//	identity chain → email → slug → emp-<slug>
//
// There is deliberately NO attempt in the CI lane: a re-run of the same
// run reuses the lane its first attempt installed. The result is
// validated (ValidateLane).
func ResolveLane(ctx context.Context, o Options) (string, error) {
	lane, _, err := resolveLane(ctx, o, &slugMemo{})

	return lane, err
}

func resolveLane(ctx context.Context, o Options, memo *slugMemo) (lane, source string, err error) {
	lane, source, ok := laneWithoutIdentity(o)
	if !ok {
		slug, err := o.slug(ctx, memo)
		if err != nil {
			return "", "", err
		}

		lane, source = LanePrefixEmployee+slug, SourceDerived+": identity slug"
	}

	if err := ValidateLane(lane); err != nil {
		return "", "", err
	}

	return lane, source, nil
}

// laneWithoutIdentity is the part of the lane ladder that needs no
// identity: the explicit override and the CI run id.
func laneWithoutIdentity(o Options) (lane, source string, ok bool) {
	if o.Lane != "" {
		return o.Lane, SourceOption, true
	}

	if l := os.Getenv(EnvLane); l != "" {
		return l, SourceEnv + " " + EnvLane, true
	}

	if id := strings.TrimSpace(os.Getenv(EnvCIRunID)); id != "" {
		return LanePrefixCI + id, SourceDerived + ": CI run id (" + EnvCIRunID + ")", true
	}

	return "", "", false
}
