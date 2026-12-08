package harness

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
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

// ciLane is the CI lane grammar, matching the engine's database sweep
// (ci-<digits>): the run id only, no attempt, so a re-run of the same
// run reuses its lane.
var ciLane = regexp.MustCompile(`^ci-[0-9]+$`)

// ValidateLane asserts a lane name: the emp-<slug> or ci-<digits> shape
// the engine's sweeps and the tier rule recognise, an RFC1123 label no
// longer than a Kubernetes label (63), and short enough that a
// one-letter component still yields release names inside Helm's 53
// characters, companions included.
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
	default:
		return fmt.Errorf("lane %q: must start with %q or %q", lane, LanePrefixEmployee, LanePrefixCI)
	}

	// "<c>-<lane>-infra" with a one-character component.
	if limit := MaxReleaseLen - len("c--infra"); len(lane) > limit {
		return fmt.Errorf("lane %q is %d characters: no room left for a component name inside Helm's %d-character release bound (max %d)",
			lane, len(lane), MaxReleaseLen, limit)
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

	release := component + "-" + lane

	// The longest companion bounds the whole ring.
	for _, r := range []string{release, InfraRelease(release), DBRelease(release)} {
		if err := validName(r, "release", MaxReleaseLen); err != nil {
			return "", err
		}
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

// Tier derives the client-side tier of a tenant: for an installation's
// "-test" namespace — which names no one — from the lane; for every
// other namespace exactly TierForNamespace, so existing emp-* and ci-*
// namespaces keep their results. A "-test" namespace with no usable
// lane is unknown.
func Tier(namespace, lane string) string {
	if strings.HasSuffix(namespace, TestNamespaceSuffix) {
		return TierForLane(lane)
	}

	return TierForNamespace(namespace)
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

// LanesEnabled reports whether lane mode is on: Options.Lanes,
// GEMAAL_LANES, or gemaal.yaml's lanes. A set-but-unparseable
// GEMAAL_LANES is refused — the same strictness as the GEMAAL_TEST_*
// booleans — rather than read as "off".
func (o Options) LanesEnabled() (bool, error) {
	if o.Lanes {
		return true, nil
	}

	if v := strings.TrimSpace(os.Getenv(EnvLanes)); v != "" {
		on, err := strconv.ParseBool(v)
		if err != nil {
			return false, fmt.Errorf("%s=%q: not a boolean", EnvLanes, v)
		}

		return on, nil
	}

	return o.Config != nil && o.Config.Lanes, nil
}

// testNamespace is the installation's shared test namespace, from
// Options.TestNamespace, GEMAAL_TEST_NAMESPACE or gemaal.yaml; empty
// when none is configured.
func (o Options) testNamespace() string {
	if o.TestNamespace != "" {
		return o.TestNamespace
	}

	if ns := os.Getenv(EnvTestNamespace); ns != "" {
		return ns
	}

	if o.Config != nil {
		return o.Config.TestNamespace
	}

	return ""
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
	return resolveLane(ctx, o, &slugMemo{})
}

func resolveLane(ctx context.Context, o Options, memo *slugMemo) (string, error) {
	lane, err := laneSource(ctx, o, memo)
	if err != nil {
		return "", err
	}

	if err := ValidateLane(lane); err != nil {
		return "", err
	}

	return lane, nil
}

func laneSource(ctx context.Context, o Options, memo *slugMemo) (string, error) {
	if lane, ok := laneWithoutIdentity(o); ok {
		return lane, nil
	}

	slug, err := o.slug(ctx, memo)
	if err != nil {
		return "", err
	}

	return LanePrefixEmployee + slug, nil
}

// laneWithoutIdentity is the part of the lane ladder that needs no
// identity: the explicit override and the CI run id.
func laneWithoutIdentity(o Options) (string, bool) {
	if o.Lane != "" {
		return o.Lane, true
	}

	if l := os.Getenv(EnvLane); l != "" {
		return l, true
	}

	if id := strings.TrimSpace(os.Getenv(EnvCIRunID)); id != "" {
		return LanePrefixCI + id, true
	}

	return "", false
}
