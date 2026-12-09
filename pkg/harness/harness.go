// Package harness resolves the STANDING tenant a test run belongs to,
// brackets the run with a suite's real phases (build, deploy, readiness,
// teardown — see Run and Suite), and gives tests the cluster-side
// helpers they need inside it: client-side helm installs stamped with
// the gemaal ledger labels, ring-pair ordering, rollout waits and
// Service ClusterIP resolution.
//
// Standing only, on purpose. The harness creates and deletes NOTHING
// itself — no namespace lifecycle, and the only teardown is the suite's
// own optional hooks over its own releases (interim, until the gemaal
// service's TTL housekeeping owns cleanup). An engineer's tenant is
// their personal namespace with the app's release; a CI run's tenant is
// a per-repo namespace with a per-run release. Cleanup belongs to the
// gemaal service (TTL from last activity, keep-until, sweeps); the
// ephemeral create-run-destroy mode of this harness's predecessor was
// deliberately not ported.
//
// Resolution is one path shared by tests, gemaalctl and anything else,
// so their answers cannot drift:
//
//	namespace: Options.Namespace → GEMAAL_NAMESPACE →
//	           identity chain → email → slug → personal-namespace template
//	release:   Options.Release → GEMAAL_RELEASE →
//	           CI (r{run}-a{attempt}) → Options.App
//
// Lane mode (opt-in: gemaal.yaml lanes, GEMAAL_LANES, Options.Lanes)
// moves both halves onto one shared namespace per installation and
// lane-derived release names — see lane.go:
//
//	lane:      Options.Lane → GEMAAL_LANE → CI (ci-{run id}) →
//	           identity chain → email → slug → emp-{slug}
//	namespace: Options.Namespace → GEMAAL_NAMESPACE →
//	           the test namespace (testNamespace, GEMAAL_TEST_NAMESPACE) →
//	           the ladder above
//	release:   Options.Release → GEMAAL_RELEASE →
//	           {App}-{lane}   (companions {App}-{lane}-infra, -db)
package harness

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/truvity/gemaal/pkg/gemaalcfg"
	"github.com/truvity/gemaal/pkg/identity"
)

// Options configure resolution. The zero value resolves entirely from
// the environment — env overrides, then the default identity chain —
// though most callers set at least App and Config.
type Options struct {
	// Kubecontext targets a kubeconfig context (empty = current).
	Kubecontext string

	// Kubeconfig overrides the ambient kubeconfig for spawned tools.
	Kubeconfig string

	// Namespace overrides namespace resolution entirely (the
	// GEMAAL_NAMESPACE path).
	Namespace string

	// Release overrides release resolution entirely (the GEMAAL_RELEASE
	// path).
	Release string

	// App is the application name — the release of a standing employee
	// install, and the last rung of the release ladder.
	App string

	// PersonalNamespace is the identity-derived namespace template.
	// Wins over Config's; gemaalcfg.DefaultPersonalNamespace when both
	// are empty.
	PersonalNamespace string

	// Lanes switches lane mode on (GEMAAL_LANES or gemaal.yaml's lanes
	// also do): the release becomes "<App>-<lane>" and, with a test
	// namespace configured, every lane shares it. Off by default, so a
	// repo that has not opted in resolves exactly as before.
	// Nil leaves it to GEMAAL_LANES, then gemaal.yaml; a non-nil value
	// wins over both, so a flag can switch a committed lanes: true off
	// for one run.
	Lanes *bool

	// AllowOverrides lets an explicit release or namespace that
	// disagrees with the lane (or with the configured test namespace)
	// stand, with a loud warning, instead of being refused (the
	// GEMAAL_LANES_OVERRIDE path). For deliberate off-lane runs, such as
	// a kind-tier suite pinned to a fixed namespace.
	AllowOverrides bool

	// Lane overrides lane resolution entirely (the GEMAAL_LANE path).
	Lane string

	// TestNamespace is the installation's shared "-test" namespace,
	// used for every lane when lane mode is on. Wins over
	// GEMAAL_TEST_NAMESPACE and Config's; explicit Namespace and
	// GEMAAL_NAMESPACE still win over it.
	TestNamespace string

	// Config supplies committed defaults (personal-namespace template,
	// identity map). Optional.
	Config *gemaalcfg.Config

	// Chain overrides the identity evidence chain
	// (identity.DefaultChain when empty). The seam for callers that
	// already resolved the email — identity.Chain{identity.Static(email)}
	// — and for tests.
	Chain identity.Chain

	// Resolver overrides email→slug resolution outright. When nil, the
	// ladder in SlugResolver applies: the identity map from Config, else
	// the service Resolve RPC when a server is configured, else the
	// interim kubectl-groups resolver.
	Resolver identity.Resolver

	// IdentityRunner executes kubectl for the interim groups resolver
	// when the resolver ladder falls through to it (identity.ExecRunner
	// when nil) — the injection seam CLI tests script kubectl through.
	// Callers that set Resolver or a Config identity map never reach it.
	IdentityRunner identity.Runner
}

// Where a resolved value came from, as ResolveWithSources and whoami
// report it. Env sources carry the variable name ("env GEMAAL_RELEASE").
const (
	// SourceOption is an explicit option: a CLI flag, or an Options field.
	SourceOption = "flag"

	// SourceEnv prefixes an environment variable's source.
	SourceEnv = "env"

	// SourceConfig prefixes a gemaal.yaml key's source.
	SourceConfig = "config"

	// SourceDerived prefixes a value the ladders computed.
	SourceDerived = "derived"
)

// Sources says where each half of a resolved tenant came from.
type Sources struct {
	Namespace, Release, Lane string
}

// Resolve derives the tenant and touches nothing: no cluster call unless
// the identity rung is reached, no env written (see Tenant.Export). Both
// halves are bounds- and shape-asserted before anything uses them.
func Resolve(ctx context.Context, o Options) (Tenant, error) {
	t, _, err := ResolveWithSources(ctx, o)

	return t, err
}

// ResolveWithSources is Resolve that also reports where each half came
// from (a flag or option, an env var, gemaal.yaml, or derived).
func ResolveWithSources(ctx context.Context, o Options) (Tenant, Sources, error) {
	memo := &slugMemo{}
	lanes := o.LanesEnabled()

	var (
		lane string
		src  Sources
		err  error
	)

	if lanes {
		if lane, src.Lane, err = resolveLane(ctx, o, memo); err != nil {
			return Tenant{}, Sources{}, err
		}

		// The release ladder reads the lane from the options, so the
		// resolved lane is the one it uses.
		o.Lane = lane
	}

	namespace, nsSource, err := resolveValidNamespace(ctx, o, memo)
	if err != nil {
		return Tenant{}, Sources{}, err
	}

	release, relSource, err := resolveValidRelease(o, lane, lanes)
	if err != nil {
		return Tenant{}, Sources{}, err
	}

	src.Namespace, src.Release = nsSource, relSource

	return Tenant{Namespace: namespace, Release: release, Lane: lane}, src, nil
}

// ResolveLaneNamespace resolves the namespace and the lane together —
// what sleep and wake need and a release name they do not — walking the
// identity chain once.
func ResolveLaneNamespace(ctx context.Context, o Options) (namespace, lane string, err error) {
	memo := &slugMemo{}

	if lane, _, err = resolveLane(ctx, o, memo); err != nil {
		return "", "", err
	}

	if namespace, _, err = resolveValidNamespace(ctx, o, memo); err != nil {
		return "", "", err
	}

	return namespace, lane, nil
}

// ResolveRelease resolves the release half of the tenant, for callers
// that need the halves independently (whoami prints each on its own — a
// missing release must not hide the namespace). Resolve calls the same
// ladder. In lane mode the release derives from the lane; this form
// has no context to walk the identity chain with, so it succeeds only
// when the lane is already known (Options.Lane, GEMAAL_LANE, CI) — use
// ResolveReleaseContext otherwise.
func ResolveRelease(o Options) (string, error) {
	lanes := o.LanesEnabled()

	var lane string

	if lanes {
		l, _, ok := laneWithoutIdentity(o)
		if !ok && o.Release == "" && os.Getenv(EnvRelease) == "" {
			return "", errors.New("lane mode: the lane needs the identity chain; use ResolveReleaseContext (or Resolve), or set Options.Lane / " + EnvLane)
		}

		if ok {
			if err := ValidateLane(l); err != nil {
				return "", err
			}

			lane = l
			o.Lane = l
		}
	}

	release, _, err := resolveValidRelease(o, lane, lanes)

	return release, err
}

// ResolveReleaseContext is ResolveRelease for callers that can afford
// the identity chain: in lane mode it resolves the lane first, through
// the same ladder as ResolveLane. Outside lane mode it is ResolveRelease.
func ResolveReleaseContext(ctx context.Context, o Options) (string, error) {
	release, _, err := ResolveReleaseSource(ctx, o)

	return release, err
}

// ResolveReleaseSource is ResolveReleaseContext that also reports where
// the release came from.
func ResolveReleaseSource(ctx context.Context, o Options) (release, source string, err error) {
	lanes := o.LanesEnabled()

	var lane string

	if lanes {
		if lane, _, err = resolveLane(ctx, o, &slugMemo{}); err != nil {
			return "", "", err
		}

		o.Lane = lane
	}

	return resolveValidRelease(o, lane, lanes)
}

// ResolveLaneSource is ResolveLane that also reports where the lane
// came from.
func ResolveLaneSource(ctx context.Context, o Options) (lane, source string, err error) {
	return resolveLane(ctx, o, &slugMemo{})
}

func resolveValidRelease(o Options, lane string, lanes bool) (release, source string, err error) {
	release, source, err = resolveRelease(o, lane, lanes)
	if err != nil {
		return "", "", err
	}

	if err := validName(release, "release", MaxReleaseLen); err != nil {
		return "", "", err
	}

	return release, source, nil
}

// ResolveNamespace resolves the namespace half of the tenant, for
// callers that need only that (whoami's independent halves, a bare
// `kubectl -n`). Resolve is the full path and calls the same ladder.
func ResolveNamespace(ctx context.Context, o Options) (string, error) {
	ns, _, err := resolveValidNamespace(ctx, o, &slugMemo{})

	return ns, err
}

// ResolveNamespaceSource is ResolveNamespace that also reports where the
// namespace came from.
func ResolveNamespaceSource(ctx context.Context, o Options) (namespace, source string, err error) {
	return resolveValidNamespace(ctx, o, &slugMemo{})
}

func resolveValidNamespace(ctx context.Context, o Options, memo *slugMemo) (namespace, source string, err error) {
	namespace, source, err = resolveNamespace(ctx, o, memo)
	if err != nil {
		return "", "", err
	}

	if err := validName(namespace, "namespace", MaxNamespaceLen); err != nil {
		return "", "", err
	}

	return namespace, source, nil
}

func resolveNamespace(ctx context.Context, o Options, memo *slugMemo) (namespace, source string, err error) {
	lanes := o.LanesEnabled()

	if o.Namespace != "" {
		return o.Namespace, SourceOption, o.guardNamespace(o.Namespace, SourceOption, lanes)
	}

	if ns := os.Getenv(EnvNamespace); ns != "" {
		src := SourceEnv + " " + EnvNamespace

		return ns, src, o.guardNamespace(ns, src, lanes)
	}

	// Lane mode with a configured test namespace: every lane shares it.
	// Without one the personal ladder below stays in force, so lane mode
	// can be adopted before the namespace exists.
	if ns, src := o.testNamespace(); lanes && ns != "" {
		if err := ValidateTestNamespace(ns); err != nil {
			return "", "", err
		}

		return ns, src, nil
	}

	// The identity rung: evidence → email → slug → template.
	slug, err := o.slug(ctx, memo)
	if err != nil {
		return "", "", err
	}

	ns, err := RenderNamespace(o.personalNamespace(), slug)

	return ns, SourceDerived + ": identity slug through the personal-namespace template", err
}

// slug walks the identity rung: evidence → email → slug. The result is
// remembered in memo, so one resolution walks the chain once.
func (o Options) slug(ctx context.Context, memo *slugMemo) (string, error) {
	if memo != nil && memo.done {
		return memo.slug, nil
	}

	chain := o.Chain
	if len(chain) == 0 {
		chain = identity.DefaultChain(o.Kubecontext, o.Kubeconfig)
	}

	res, err := chain.Resolve(ctx)
	if err != nil {
		return "", err
	}

	resolver, err := o.SlugResolver()
	if err != nil {
		return "", err
	}

	slug, err := resolver.Resolve(ctx, res.Email)
	if err != nil {
		return "", fmt.Errorf("map %s (evidence: %s) to a slug: %w", res.Email, res.Driver, err)
	}

	if memo != nil {
		memo.slug, memo.done = slug, true
	}

	return slug, nil
}

// SlugResolver returns the email→slug resolver the namespace ladder
// uses, in override order: Options.Resolver, else the gemaal.yaml
// identity map from Config, else the gemaal service's Resolve RPC when
// a server is configured (GEMAAL_SERVER, else gemaal.yaml's server —
// the resolution authority, serving the deployer-rendered personnel
// map), else the interim kubectl-groups resolver
// (identity.KubectlGroupsResolver — the emp:{slug} group in the
// caller's own cluster token; the sanctioned stand-in retiring in
// stages behind the RPC rung). Exported so gemaalctl whoami prints the
// slug through the exact resolver install uses — one path, no drift.
func (o Options) SlugResolver() (identity.Resolver, error) {
	if o.Resolver != nil {
		return o.Resolver, nil
	}

	if o.Config != nil {
		m, err := o.Config.EmailSlugs()
		if err != nil {
			return nil, err
		}

		if m != nil {
			return identity.MapResolver(m), nil
		}
	}

	if server := o.serverAddress(); server != "" {
		return identity.ResolveClient{Server: server}, nil
	}

	return identity.KubectlGroupsResolver{
		Kubecontext: o.Kubecontext,
		Kubeconfig:  o.Kubeconfig,
		Runner:      o.IdentityRunner,
	}, nil
}

// serverAddress is the gemaal service base URL the RPC rung calls:
// the GEMAAL_SERVER override, else gemaal.yaml's server, else none.
func (o Options) serverAddress() string {
	if s := os.Getenv(EnvServer); s != "" {
		return s
	}

	if o.Config != nil {
		return o.Config.Server
	}

	return ""
}

func (o Options) personalNamespace() string {
	if o.PersonalNamespace != "" {
		return o.PersonalNamespace
	}

	if o.Config != nil && o.Config.PersonalNamespace != "" {
		return o.Config.PersonalNamespace
	}

	return gemaalcfg.DefaultPersonalNamespace
}

func resolveRelease(o Options, lane string, lanes bool) (release, source string, err error) {
	if o.Release != "" {
		if err := o.guardRelease(o.Release, SourceOption, lane, lanes); err != nil {
			return o.Release, SourceOption, err
		}

		return o.Release, SourceOption, o.guardAppRelease(o.Release, SourceOption, lane, lanes)
	}

	if r := os.Getenv(EnvRelease); r != "" {
		src := SourceEnv + " " + EnvRelease

		// An exported GEMAAL_RELEASE names ONE app's release; it must not
		// carry over to `gemaalctl install --app <other>`. Ignored, loudly,
		// when it is not this app's: the derived <app>-<lane> is right.
		if err := o.guardRelease(r, src, lane, lanes); err != nil {
			return r, src, err
		}

		if err := o.guardAppRelease(r, src, lane, lanes); err != nil {
			fmt.Fprintf(os.Stderr, "harness: WARNING: %v; ignoring %s and deriving <app>-<lane>\n", err, EnvRelease)
		} else {
			return r, src, nil
		}
	}

	// Lane mode: <App>-<lane>. The ring companions derive from it
	// (InfraRelease, DBRelease) and ReleaseName asserts all three fit.
	if lanes {
		if o.App == "" {
			return "", "", errors.New("no release: lane mode names the release <app>-<lane>, so set Options.App (or Options.Release / " + EnvRelease + ")")
		}

		r, err := o.laneReleaseName(o.App, lane)

		return r, SourceDerived + ": <app>-<lane>", err
	}

	if r, ok := ciRelease(); ok {
		return r, SourceDerived + ": CI run number and attempt", nil
	}

	if o.App != "" {
		return o.App, SourceDerived + ": the application name", nil
	}

	return "", "", fmt.Errorf(
		"no release: set Options.Release, %s, or Options.App (the standing install's app name); "+
			"CI derives r{run}-a{attempt} from %s/%s",
		EnvRelease, EnvCIRunNumber, EnvCIRunAttempt)
}

// ciRelease renders r{run_number}-a{attempt} when the CI environment is
// present. GITHUB_RUN_NUMBER is per-repo-unique by GitHub's semantics
// and the CI namespace already carries the repo, so the pair is unique.
func ciRelease() (string, bool) {
	run := strings.TrimSpace(os.Getenv(EnvCIRunNumber))
	if run == "" {
		return "", false
	}

	attempt := strings.TrimSpace(os.Getenv(EnvCIRunAttempt))
	if attempt == "" {
		attempt = "1"
	}

	return "r" + run + "-a" + attempt, true
}

// RenderNamespace renders the personal-namespace template with a slug.
// The only substitution is {slug} — kept deliberately dumb.
func RenderNamespace(template, slug string) (string, error) {
	if !strings.Contains(template, "{slug}") {
		return "", fmt.Errorf("personal-namespace template %q must contain {slug}", template)
	}

	return strings.ReplaceAll(template, "{slug}", slug), nil
}
