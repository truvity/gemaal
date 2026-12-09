package harness

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	lanepkg "github.com/truvity/gemaal/pkg/lane"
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
//
// The grammar and every derived name live in pkg/lane, the one source of
// truth the engine's sweeps read too; this file adapts it to the harness.

const (
	// LanePrefixEmployee starts the lane of a person.
	LanePrefixEmployee = lanepkg.PrefixEmployee

	// LanePrefixCI starts the lane of a CI run.
	LanePrefixCI = lanepkg.PrefixCI

	// TestNamespaceSuffix ends an installation's shared test namespace.
	TestNamespaceSuffix = "-test"
)

// MaxCNPGClusterName is CloudNativePG's cap on a Cluster's name (its
// admission webhook, validateName in internal/webhook/v1/cluster_webhook.go
// on the 1.30 branch: "the maximum length of a cluster name is 50
// characters", plus a DNS-1035 label — so it starts with a letter).
const MaxCNPGClusterName = lanepkg.MaxCluster

// ValidateLane asserts a lane name against the one lane grammar
// (pkg/lane): emp-<slug>, the slug 2-12 characters of [a-z0-9] starting
// with a letter and with no hyphen, or ci-<run id>, 1-12 digits; at most
// 16 characters either way. The error is a *lane.Error naming the
// reason: bad shape or too long.
//
// The hyphen-free slug is what keeps a lane's releases apart: no slug can
// end in "-db" or "-infra", or hold an "emp" or "ci" segment, so a
// release name reads as exactly one lane, and the engine's sweeps and
// sleep/wake, which select releases by suffix, never confuse two.
func ValidateLane(lane string) error {
	return lanepkg.Validate(lane)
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

	// Every derived name is checked against its limit: the release and its
	// -infra and -db companions (Helm's 53), the lane's CNPG Cluster
	// (<lane>-pg, CloudNativePG's 50) and the names that hang off it, the
	// grants Job first (63).
	n, err := lanepkg.Spec{App: component, Lane: lane}.Names()
	if err != nil {
		return "", err
	}

	return n.Release, nil
}

// laneReleaseName is ReleaseName plus the product's own derived names
// (gemaal.yaml names): each is checked against its limit before helm
// runs, and an overflow names the derived name and its length.
func (o Options) laneReleaseName(app, lane string) (string, error) {
	r, err := ReleaseName(app, lane)
	if err != nil {
		return "", err
	}

	if o.Config == nil || len(o.Config.Names) == 0 {
		return r, nil
	}

	if _, err := (lanepkg.Spec{App: app, Lane: lane, Patterns: o.Config.Names}).Names(); err != nil {
		return "", err
	}

	return r, nil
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
	return lanepkg.TierForLane(lane)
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
