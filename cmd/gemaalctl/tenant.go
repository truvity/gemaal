package main

// The tenant-facing commands: whoami (identity evidence + resolved
// tenant), install and uninstall (client-side helm with the gemaal
// ledger labels stamped — gemaal itself never installs anything; these
// run on the CLIENT, which is exactly the point).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/truvity/gemaal/pkg/gemaalcfg"
	"github.com/truvity/gemaal/pkg/harness"
	"github.com/truvity/gemaal/pkg/identity"
)

// newRunner builds the executor for helm, kubectl and build hooks — a
// package var so CLI tests inject a scripted runner.
var newRunner = func() harness.Runner { return harness.ExecRunner{} }

// say writes CLI output, ignoring the writer's error the way fmt.Printf
// does — a broken output pipe is not a command failure.
func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

// tenantFlags are shared by whoami/install/uninstall. gemaal.yaml
// carries the committed defaults; flags (with their GEMAAL_* env
// sources) always win.
func tenantFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "kubecontext",
			Aliases: []string{"c"},
			Usage:   "kubeconfig context name (kubeconfig is the cluster registry)",
			Sources: cli.EnvVars(harness.EnvKubecontext),
		},
		&cli.StringFlag{
			Name:    "kubeconfig",
			Usage:   "override the ambient kubeconfig",
			Sources: cli.EnvVars("GEMAAL_KUBECONFIG"),
		},
		&cli.StringFlag{
			Name:    "namespace",
			Aliases: []string{"n"},
			Usage:   "target namespace (skips identity resolution; env GEMAAL_NAMESPACE, read by the resolver)",
		},
		&cli.StringFlag{
			Name:    "release",
			Aliases: []string{"r"},
			Usage:   "release name — the other half of the tenant identity (env GEMAAL_RELEASE, read by the resolver)",
		},
		&cli.StringFlag{
			Name:    "app",
			Usage:   "application name: the release of a standing employee install (default: env GEMAAL_APP, then app in gemaal.yaml)",
			Sources: cli.EnvVars("GEMAAL_APP"),
		},
		&cli.StringFlag{
			Name:    "personal-namespace",
			Usage:   "personal namespace template, e.g. emp-{slug}",
			Sources: cli.EnvVars("GEMAAL_PERSONAL_NAMESPACE"),
		},
		&cli.BoolFlag{
			Name: "lanes",
			Usage: "lane mode: release <app>-<lane>, and the shared test namespace when one is configured " +
				"(gemaal.yaml lanes, env GEMAAL_LANES; --lanes=false switches a committed lanes: true off for one run)",
		},
		&cli.StringFlag{
			Name:  "lane",
			Usage: "the lane (emp-<slug> or ci-<run id>); default: CI run id, else the identity's emp-<slug> (env GEMAAL_LANE)",
		},
		&cli.StringFlag{
			Name:  "test-namespace",
			Usage: "the installation's shared <vendor>-<project>-<customer>-test namespace (lane mode only; env GEMAAL_TEST_NAMESPACE)",
		},
		&cli.StringFlag{
			Name:    "config",
			Usage:   "gemaal.yaml path (optional file)",
			Value:   gemaalcfg.DefaultPath,
			Sources: cli.EnvVars("GEMAAL_CONFIG"),
		},
	}
}

// timeoutFlag bounds each helm --wait of the command (install, upgrade and
// uninstall alike): one value for every release of the ring.
func timeoutFlag() cli.Flag {
	return &cli.DurationFlag{
		Name: "timeout",
		Usage: "bound each helm --wait (every release: db, infra, app), a Go duration like 15m " +
			"(default: 10m; env GEMAAL_TIMEOUT)",
		Sources: cli.EnvVars("GEMAAL_TIMEOUT"),
	}
}

// helmTimeout reads --timeout: zero (unset) keeps harness.DefaultHelmTimeout,
// a negative value is refused.
func helmTimeout(cmd *cli.Command) (time.Duration, error) {
	d := cmd.Duration("timeout")
	if d < 0 {
		return 0, fmt.Errorf("--timeout %s: must not be negative", d)
	}

	return d, nil
}

// tenantOptions builds the resolution input shared by the tenant
// commands: flags (which already carry their GEMAAL_* env sources) over
// gemaal.yaml. No identity map in the config is fine — the resolver
// ladder (harness.Options.SlugResolver) falls through to the interim
// kubectl-groups resolver, run through the CLI's injectable runner.
func tenantOptions(cmd *cli.Command) (harness.Options, *gemaalcfg.Config, error) {
	cfg, err := gemaalcfg.Load(cmd.String("config"))
	if err != nil {
		return harness.Options{}, nil, err
	}

	// --lanes only overrides when given: absent, GEMAAL_LANES and then
	// gemaal.yaml decide, and --lanes=false can switch a committed
	// lanes: true off.
	var lanes *bool

	if cmd.IsSet("lanes") {
		v := cmd.Bool("lanes")
		lanes = &v
	}

	return harness.Options{
		Kubecontext:       cmd.String("kubecontext"),
		Kubeconfig:        cmd.String("kubeconfig"),
		Namespace:         cmd.String("namespace"),
		Release:           cmd.String("release"),
		App:               appName(cmd, cfg),
		PersonalNamespace: cmd.String("personal-namespace"),
		Lanes:             lanes,
		Lane:              cmd.String("lane"),
		TestNamespace:     cmd.String("test-namespace"),
		Config:            cfg,
		IdentityRunner:    newRunner(),
	}, cfg, nil
}

// appName is the application name: --app, else GEMAAL_APP (both are the
// flag's value), else the app key of gemaal.yaml.
func appName(cmd *cli.Command, cfg *gemaalcfg.Config) string {
	if app := cmd.String("app"); app != "" {
		return app
	}

	return cfg.App
}

func whoamiCommand() *cli.Command {
	return &cli.Command{
		Name:  "whoami",
		Usage: "the identity evidence chain + the resolved tenant",
		Flags: tenantFlags(),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			opts, _, err := tenantOptions(cmd)
			if err != nil {
				return err
			}

			w := cmd.Root().Writer

			// The evidence walk, driver by driver — whoami exists to show
			// the trail, not just the answer.
			res, resErr := identity.DefaultChain(opts.Kubecontext, opts.Kubeconfig).Resolve(ctx)

			for _, a := range res.Attempts {
				if a.Err != nil {
					say(w, "evidence:  %s: (%v)\n", a.Driver, a.Err)

					continue
				}

				say(w, "evidence:  %s: %s\n", a.Driver, a.Email)
			}

			if resErr != nil {
				say(w, "email:     (unresolved: %v)\n", resErr)
			} else {
				say(w, "email:     %s (%s)\n", res.Email, res.Driver)
				printSlug(ctx, w, opts, res.Email)

				// Reuse the evidence already gathered: one chain walk, and
				// the tenant printed below is exactly what install would use.
				opts.Chain = identity.Chain{identity.Static(res.Email)}
			}

			// The two halves print independently: a missing release must
			// not hide the namespace, which is what whoami is usually for.
			overridden := opts.Namespace != "" || os.Getenv(harness.EnvNamespace) != ""

			if resErr != nil && !overridden {
				say(w, "namespace: (unresolved: no identity evidence — see above)\n")
			} else if ns, src, nsErr := harness.ResolveNamespaceSource(ctx, opts); nsErr != nil {
				say(w, "namespace: (unresolved: %v)\n", nsErr)
			} else {
				say(w, "namespace: %s  (source: %s)\n", ns, src)

				lane := printLane(ctx, w, opts)
				say(w, "tier:      %s\n", harness.Tenant{Namespace: ns, Lane: lane}.Tier())
			}

			if release, src, relErr := harness.ResolveReleaseSource(ctx, opts); relErr != nil {
				say(w, "release:   (unresolved: %v)\n", relErr)
			} else {
				say(w, "release:   %s  (source: %s)\n", release, src)
			}

			return nil
		},
	}
}

// printLane shows the lane when lane mode is on, and returns it ("" when
// lane mode is off or the lane is unresolved — whoami reports, it does not
// fail).
func printLane(ctx context.Context, w io.Writer, opts harness.Options) string {
	if !opts.LanesEnabled() {
		return ""
	}

	lane, src, err := harness.ResolveLaneSource(ctx, opts)
	if err != nil {
		say(w, "lane:      (unresolved: %v)\n", err)

		return ""
	}

	say(w, "lane:      %s  (source: %s)\n", lane, src)

	return lane
}

// printSlug shows the resolver's view of the caller, without failing
// whoami: an unmapped email is a finding, not a crash. The resolver is
// the exact one install uses (harness.Options.SlugResolver): the
// gemaal.yaml identity map when one is committed, else the interim
// kubectl-groups resolver reading the caller's own emp:{slug} token
// group — no identity config file required.
func printSlug(ctx context.Context, w io.Writer, opts harness.Options, email string) {
	resolver, err := opts.SlugResolver()
	if err != nil {
		say(w, "slug:      (identity map: %v)\n", err)

		return
	}

	if slug, slugErr := resolver.Resolve(ctx, email); slugErr != nil {
		say(w, "slug:      (unresolved: %v)\n", slugErr)
	} else {
		say(w, "slug:      %s\n", slug)
	}
}

func installCommand() *cli.Command {
	return &cli.Command{
		Name: "install",
		Usage: "helm upgrade --install into the resolved tenant, stamping the gemaal ledger labels " +
			"(with --db-chart and/or --infra-chart: the ring, db first, then infra, then the app)",
		Flags: append(tenantFlags(),
			&cli.StringFlag{
				Name:     "chart",
				Usage:    "application (ring3) chart: local path, packaged .tgz, or OCI ref",
				Required: true,
			},
			&cli.StringFlag{
				Name:  "infra-chart",
				Usage: "infrastructure (ring2) chart — installs <release>-infra BEFORE <release>",
			},
			&cli.StringFlag{
				Name: "db-chart",
				Usage: "platform database chart — installs <release>-db FIRST, with its own " +
					"--db-values/--db-set/--db-version (never the application's values)",
			},
			&cli.StringSliceFlag{
				Name:  "db-values",
				Usage: "passed to helm --values for the <release>-db release only",
			},
			&cli.StringSliceFlag{
				Name:  "db-set",
				Usage: "passed to helm --set for the <release>-db release only; placeholders as for --set",
			},
			&cli.StringFlag{
				Name:  "db-version",
				Usage: "chart version of --db-chart (required for an OCI reference)",
			},
			&cli.StringFlag{
				Name:  "version",
				Usage: "chart version of --chart (required for an OCI reference); also the default for --infra-version",
			},
			&cli.StringFlag{
				Name:  "infra-version",
				Usage: "chart version of --infra-chart (default: --version; needs --infra-chart)",
			},
			timeoutFlag(),
			&cli.StringFlag{
				Name:  "ttl",
				Usage: "ledger ttl label, a Go duration like 24h (unset: the namespace tier's default applies)",
			},
			&cli.StringFlag{
				Name:  "keep-until",
				Usage: "ledger keep-until label, RFC3339 (e.g. 2026-08-05T18:00:00Z)",
			},
			&cli.StringFlag{
				Name:  "execution-id",
				Usage: "ledger execution-id label (default: CI run coordinates, or a local timestamp)",
			},
			&cli.StringSliceFlag{
				Name:    "values",
				Aliases: []string{"f"},
				Usage:   "passed to helm --values for BOTH the infra and the app release, after the gemaal.yaml cluster values (later wins)",
			},
			&cli.StringSliceFlag{
				Name: "set",
				Usage: "passed through to helm --set for BOTH the infra and the app release; " +
					"{lane}, {release} and {namespace} in the value expand to the resolved tenant (any other brace is left as it is)",
			},
			&cli.StringSliceFlag{
				Name:  "infra-values",
				Usage: "passed to helm --values for the <release>-infra release only, after the shared --values (needs --infra-chart)",
			},
			&cli.StringSliceFlag{
				Name:  "infra-set",
				Usage: "passed to helm --set for the <release>-infra release only, after the shared --set (needs --infra-chart); placeholders as for --set",
			},
			&cli.StringSliceFlag{
				Name:  "app-values",
				Usage: "passed to helm --values for the <release> (application) release only, after the shared --values",
			},
			&cli.StringSliceFlag{
				Name:  "app-set",
				Usage: "passed to helm --set for the <release> (application) release only, after the shared --set; placeholders as for --set",
			},
			&cli.BoolFlag{
				Name:  "build",
				Usage: "run the gemaal.yaml build hook first, with the resolved GEMAAL_* env exported",
			},
			&cli.StringFlag{
				Name:    "project",
				Usage:   "project name for per-project gemaal.yaml hooks (default: --app)",
				Sources: cli.EnvVars("GEMAAL_PROJECT"),
			},
		),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if err := checkInstallFlags(cmd); err != nil {
				return err
			}

			opts, cfg, err := tenantOptions(cmd)
			if err != nil {
				return err
			}

			tenant, err := harness.Resolve(ctx, opts)
			if err != nil {
				return err
			}

			// Before the build hook and before helm: a bad placeholder costs nothing.
			sets, err := expandInstallSets(cmd, tenant)
			if err != nil {
				return err
			}

			runner := newRunner()

			if cmd.Bool("build") {
				if err := runBuildHook(ctx, cfg, cmd, tenant, opts.Kubecontext, runner); err != nil {
					return err
				}
			}

			labels, err := installLabels(cmd, tenant)
			if err != nil {
				return err
			}

			values := cmd.StringSlice("values")

			// The cluster's opaque values ride as .Values.gemaal — FIRST in
			// the flag order, so the caller's -f/--set still win under
			// helm's own precedence.
			if cv := cfg.ClusterValues(opts.Kubecontext); len(cv) > 0 {
				path, cvErr := harness.ClusterValuesFile(cv)
				if cvErr != nil {
					return cvErr
				}

				defer func() { _ = os.Remove(path) }()

				values = append([]string{path}, values...)
			}

			timeout, err := helmTimeout(cmd)
			if err != nil {
				return err
			}

			cluster := &harness.Cluster{Kubecontext: opts.Kubecontext, Kubeconfig: opts.Kubeconfig, Runner: runner, HelmTimeout: timeout}

			infra, db := cmd.String("infra-chart"), cmd.String("db-chart")

			if infra != "" || db != "" {
				err = cluster.InstallPair(ctx, tenant, harness.Pair{
					InfraChart:       infra,
					AppChart:         cmd.String("chart"),
					ValuesFiles:      values,
					Set:              sets.shared,
					InfraValuesFiles: cmd.StringSlice("infra-values"),
					InfraSet:         sets.infra,
					AppValuesFiles:   cmd.StringSlice("app-values"),
					AppSet:           sets.app,
					Version:          cmd.String("version"),
					InfraVersion:     cmd.String("infra-version"),
					DBChart:          db,
					DBValuesFiles:    cmd.StringSlice("db-values"),
					DBSet:            sets.db,
					DBVersion:        cmd.String("db-version"),
					Labels:           labels,
				})
			} else {
				// One release: --app-values/--app-set are its own, after the shared.
				err = cluster.Install(ctx, tenant.Namespace, harness.Install{
					Lane:        tenant.Lane,
					Release:     tenant.Release,
					Chart:       cmd.String("chart"),
					ValuesFiles: slices.Concat(values, cmd.StringSlice("app-values")),
					Set:         slices.Concat(sets.shared, sets.app),
					Version:     cmd.String("version"),
					Labels:      labels,
				})
			}

			if err != nil {
				return err
			}

			say(cmd.Root().Writer, "installed %s\n", tenant)

			return nil
		},
	}
}

// checkInstallFlags refuses a negative --timeout and flag combinations that cannot mean anything,
// before any helm call or lane removal: --infra-values and --infra-set
// address the <release>-infra release, which only exists with --infra-chart.
func checkInstallFlags(cmd *cli.Command) error {
	if _, err := helmTimeout(cmd); err != nil {
		return err
	}

	if cmd.String("infra-chart") != "" {
		return nil
	}

	for _, name := range []string{"infra-values", "infra-set"} {
		if len(cmd.StringSlice(name)) > 0 {
			return fmt.Errorf("--%s needs --infra-chart: there is no <release>-infra release to pass it to", name)
		}
	}

	if cmd.String("infra-version") != "" {
		return errors.New("--infra-version needs --infra-chart: there is no <release>-infra release to pin")
	}

	return nil
}

// installLabels assembles the ledger stamp from the flags, deriving the
// execution id when the caller does not name one: the lane in lane mode,
// where it is the lane exactly, else the CI run coordinates or a
// timestamp.
func installLabels(cmd *cli.Command, tenant harness.Tenant) (harness.Labels, error) {
	labels := harness.Labels{
		TTL:         cmd.String("ttl"),
		ExecutionID: cmd.String("execution-id"),
	}

	if labels.ExecutionID == "" {
		labels.ExecutionID = tenant.ExecutionID(time.Now())
	}

	if ku := cmd.String("keep-until"); ku != "" {
		ts, err := time.Parse(time.RFC3339, ku)
		if err != nil {
			return harness.Labels{}, fmt.Errorf("--keep-until: %w", err)
		}

		labels.KeepUntil = ts
	}

	return labels, nil
}

// runBuildHook executes the repo-owned opaque build argv — the project's
// own hook when gemaal.yaml defines one, else the global hook — with the
// resolved GEMAAL_* env exported.
func runBuildHook(
	ctx context.Context,
	cfg *gemaalcfg.Config,
	cmd *cli.Command,
	tenant harness.Tenant,
	kubecontext string,
	runner harness.Runner,
) error {
	project := cmd.String("project")
	if project == "" {
		project = appName(cmd, cfg)
	}

	hook := cfg.BuildHook(project)
	if len(hook) == 0 {
		return fmt.Errorf("--build: no hooks.build in gemaal.yaml (global or projects.%s.hooks.build)", project)
	}

	// In-process export: the hook (and anything it spawns) inherits the
	// resolved tenant — the bidirectional GEMAAL_* contract.
	if err := tenant.Export(kubecontext); err != nil {
		return err
	}

	return runner.Run(ctx, hook...)
}

// decommissionCommand is the claim-aware sibling of uninstall: the same
// client-side helm teardown under the caller's own kubeconfig — k8s RBAC
// is the authorization — refusing while a suite's claim Lease is live.
// The service's Decommission RPC stays as the panel's button; this
// command needs no bearer and works wherever kubectl does.
func decommissionCommand() *cli.Command {
	return &cli.Command{
		Name: "decommission",
		Usage: "uninstall the resolved tenant's ring NOW — the explicit end-of-life call; " +
			"refuses while a suite's claim Lease is live, overrides the tenant's own keep-until",
		Flags: append(tenantFlags(),
			timeoutFlag(),
			&cli.BoolFlag{Name: "dry-run", Usage: "report the claim state and what would be uninstalled, touching nothing"},
		),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			opts, _, err := tenantOptions(cmd)
			if err != nil {
				return err
			}

			tenant, err := harness.Resolve(ctx, opts)
			if err != nil {
				return err
			}

			timeout, err := helmTimeout(cmd)
			if err != nil {
				return err
			}

			cluster := &harness.Cluster{Kubecontext: opts.Kubecontext, Kubeconfig: opts.Kubeconfig, Runner: newRunner(), HelmTimeout: timeout}

			if holder, live := cluster.ClaimedBy(ctx, tenant); live {
				return fmt.Errorf(
					"tenant %s is claimed by %q — a suite is running against it; decommission after it finishes (an abandoned claim frees itself within its lease duration)",
					tenant, holder)
			}

			if cmd.Bool("dry-run") {
				say(cmd.Root().Writer, "would uninstall %s, then %s-infra, then %s-db (where present); no live claim holds it\n",
					tenant, tenant.Release, tenant.Release)

				return nil
			}

			if err := cluster.UninstallPair(ctx, tenant); err != nil {
				return err
			}

			say(cmd.Root().Writer, "decommissioned %s (and its -infra and -db members, where present)\n", tenant)

			return nil
		},
	}
}

func uninstallCommand() *cli.Command {
	return &cli.Command{
		Name: "uninstall",
		Usage: "uninstall the resolved tenant's ring — <release> first, then <release>-infra, then <release>-db; " +
			"in lane mode, the lane's releases in the resolved namespace — every application release, then every -infra, then every -db; " +
			"releases that are not there are skipped, and a failure stops the later members",
		Flags: append(tenantFlags(), timeoutFlag()),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			opts, _, err := tenantOptions(cmd)
			if err != nil {
				return err
			}

			tenant, err := harness.Resolve(ctx, opts)
			if err != nil {
				return err
			}

			timeout, err := helmTimeout(cmd)
			if err != nil {
				return err
			}

			cluster := &harness.Cluster{Kubecontext: opts.Kubecontext, Kubeconfig: opts.Kubeconfig, Runner: newRunner(), HelmTimeout: timeout}

			if opts.LanesEnabled() {
				return removeLane(ctx, cmd.Root().Writer, cluster, tenant, "uninstalled")
			}

			if err := cluster.UninstallPair(ctx, tenant); err != nil {
				return err
			}

			say(cmd.Root().Writer, "uninstalled %s (and its -infra and -db members, where present)\n", tenant)

			return nil
		},
	}
}

// sleepCommand and wakeCommand are the lane's idle switch: sleep holds the
// lane against the TTL sweep (keep-until), scales its workloads to zero
// (replicas recorded) and hibernates its CloudNativePG Clusters; wake
// resumes the database, waits for it, and restores exactly that. Both are
// idempotent, act only on employee lanes in lane mode, and touch only the
// resolved lane's releases in the resolved namespace.
func sleepCommand() *cli.Command {
	return laneCommand("sleep",
		"put the lane to sleep: hold it against the TTL sweep (keep-until), scale its workloads to 0 "+
			"(replicas recorded in the replicas-before-sleep annotation) and hibernate its CloudNativePG Clusters; "+
			"nothing is deleted",
		"slept", harness.DefaultSleepHold, "how long to hold the slept lane against the TTL sweep (keep-until now+hold); must be > 0",
		func(c *harness.Cluster, hold time.Duration) { c.SleepHold = hold },
		(*harness.Cluster).SleepLane)
}

func wakeCommand() *cli.Command {
	return laneCommand("wake",
		"wake the lane: resume its CloudNativePG Clusters and wait for them, restore its workloads' recorded replicas, "+
			"and replace the sleep hold with a short one",
		"woke", harness.DefaultWakeHold, "how long the woken lane stays held (keep-until now+hold); 0 clears the hold",
		func(c *harness.Cluster, hold time.Duration) {
			if hold == 0 {
				hold = -1 // Cluster.WakeHold: negative clears
			}

			c.WakeHold = hold
		},
		(*harness.Cluster).WakeLane)
}

func laneCommand(
	name, usage, verb string,
	defaultHold time.Duration, holdUsage string,
	setHold func(*harness.Cluster, time.Duration),
	op func(*harness.Cluster, context.Context, string, string) (harness.LaneReport, error),
) *cli.Command {
	return &cli.Command{
		Name:  name,
		Usage: usage,
		Flags: append(tenantFlags(), &cli.DurationFlag{Name: "hold", Usage: holdUsage, Value: defaultHold}),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			opts, _, err := tenantOptions(cmd)
			if err != nil {
				return err
			}

			if !opts.LanesEnabled() {
				return fmt.Errorf("%s acts on a lane: switch lane mode on (lanes: true in gemaal.yaml, --lanes, or GEMAAL_LANES=true)", name)
			}

			namespace, lane, err := harness.ResolveLaneNamespace(ctx, opts)
			if err != nil {
				return err
			}

			cluster := &harness.Cluster{Kubecontext: opts.Kubecontext, Kubeconfig: opts.Kubeconfig, Runner: newRunner()}

			hold := cmd.Duration("hold")
			if hold < 0 {
				return fmt.Errorf("--hold %s: must not be negative", hold)
			}

			if hold > harness.MaxHold {
				return fmt.Errorf("--hold %s: longer than the %s a lane hold may last (the engine's own checkout cap)", hold, harness.MaxHold)
			}

			if name == "sleep" && hold == 0 {
				return errors.New("--hold must be > 0 for sleep")
			}

			setHold(cluster, hold)

			report, err := op(cluster, ctx, namespace, lane)

			w := cmd.Root().Writer

			for _, ref := range report.Changed {
				say(w, "%s %s\n", verb, ref)
			}

			for _, ref := range report.Unchanged {
				say(w, "unchanged %s\n", ref)
			}

			if err != nil {
				return err
			}

			if len(report.Changed)+len(report.Unchanged) == 0 {
				say(w, "%s: nothing of lane %s in namespace %s\n", name, lane, namespace)
			} else {
				say(w, "%s lane %s in %s: %d changed, %d unchanged\n",
					name, lane, namespace, len(report.Changed), len(report.Unchanged))
			}

			return nil
		},
	}
}
