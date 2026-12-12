package main

// The lane commands that sit on top of install and the service's read
// RPCs: up (install-or-reuse, or from empty with --fresh), status (what
// state a lane is in) and url (where it is served).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/urfave/cli/v3"

	gemaalv1 "github.com/truvity/gemaal/gen/gemaal/v1"
	"github.com/truvity/gemaal/pkg/gemaalcfg"
	"github.com/truvity/gemaal/pkg/harness"
	"github.com/truvity/gemaal/pkg/lane"
)

// now is the clock the status command measures a hold against, a package
// var so tests pin it.
var now = time.Now

// laneTarget is what every lane command starts from: the options, the
// config, and the namespace and lane that resolve from them. Lane mode
// must be on, as for sleep and wake.
func laneTarget(ctx context.Context, cmd *cli.Command) (harness.Options, *gemaalcfg.Config, string, string, error) {
	opts, cfg, err := tenantOptions(cmd)
	if err != nil {
		return opts, nil, "", "", err
	}

	if !opts.LanesEnabled() {
		return opts, nil, "", "", fmt.Errorf(
			"%s acts on a lane: switch lane mode on (lanes: true in gemaal.yaml, --lanes, or GEMAAL_LANES=true)", cmd.Name)
	}

	namespace, lane, err := harness.ResolveLaneNamespace(ctx, opts)
	if err != nil {
		return opts, nil, "", "", err
	}

	return opts, cfg, namespace, lane, nil
}

// upCommand is install for a lane that may already be there: it installs
// the ring, or upgrades the one that is, and a slept lane is woken first
// (install already does that). With --fresh the lane's tenant is removed
// first and installed from empty, the form for a CI run.
func upCommand() *cli.Command {
	inst := installCommand()

	return &cli.Command{
		Name: "up",
		Usage: "bring the lane up: install it, or reuse it (a slept lane is woken, a running one upgraded in place); " +
			"--fresh removes the lane's releases first and installs from empty (the form for a CI run)",
		Flags: append(inst.Flags, &cli.BoolFlag{
			Name: "fresh",
			Usage: "uninstall the lane's releases first (every application release, then every -infra, then every -db, " +
				"in the resolved namespace) and install from empty; it does not look at a suite's claim Lease " +
				"(decommission does), so use it for a lane nobody else runs against",
		}),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			// Before --fresh removes anything: a flag mistake must not cost the lane.
			if err := checkInstallFlags(cmd); err != nil {
				return err
			}

			opts, _, err := tenantOptions(cmd)
			if err != nil {
				return err
			}

			if !opts.LanesEnabled() {
				return errors.New("up acts on a lane: switch lane mode on (lanes: true in gemaal.yaml, --lanes, or GEMAAL_LANES=true); " +
					"outside lane mode use install")
			}

			if cmd.Bool("fresh") {
				tenant, err := harness.Resolve(ctx, opts)
				if err != nil {
					return err
				}

				if _, err := expandInstallSets(cmd, tenant); err != nil {
					return err
				}

				timeout, err := helmTimeout(cmd)
				if err != nil {
					return err
				}

				cluster := &harness.Cluster{Kubecontext: opts.Kubecontext, Kubeconfig: opts.Kubeconfig, Runner: newRunner(), HelmTimeout: timeout}

				if err := removeLane(ctx, cmd.Root().Writer, cluster, tenant, "removed"); err != nil {
					return err
				}

				say(cmd.Root().Writer, "installing from empty\n")
			}

			return inst.Action(ctx, cmd)
		},
	}
}

// removeLane removes the lane's releases (UninstallLane) and says what went
// and what was kept. verb is the past tense the output leads with.
func removeLane(ctx context.Context, w io.Writer, cluster *harness.Cluster, tenant harness.Tenant, verb string) error {
	report, err := cluster.UninstallLane(ctx, tenant.Namespace, tenant.Lane)

	for _, release := range report.Removed {
		say(w, "%s %s/%s\n", verb, tenant.Namespace, release)
	}

	for _, release := range report.NotAttributed {
		say(w, "%s/%s: not attributed, kept\n", tenant.Namespace, release)
	}

	if err != nil {
		return err
	}

	if len(report.Removed) == 0 {
		say(w, "nothing of lane %s in namespace %s\n", tenant.Lane, tenant.Namespace)
	}

	return nil
}

func statusCommand() *cli.Command {
	return &cli.Command{
		Name: "status",
		Usage: "the lane's state: awake, asleep or held, its age and TTL left (sleep-aware, from the gemaal service) " +
			"and when its hold ends",
		Flags: append(tenantFlags(), &cli.StringFlag{
			Name:    "server",
			Usage:   "base URL of the gemaal service, for age, TTL and hold (default: server in gemaal.yaml); without one only the state is shown",
			Sources: cli.EnvVars("GEMAAL_SERVER"),
		}),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			opts, cfg, namespace, lane, err := laneTarget(ctx, cmd)
			if err != nil {
				return err
			}

			cluster := &harness.Cluster{Kubecontext: opts.Kubecontext, Kubeconfig: opts.Kubeconfig, Runner: newRunner()}

			state, err := cluster.LaneState(ctx, namespace, lane)
			if err != nil {
				return err
			}

			server := cmd.String("server")
			if server == "" {
				server = cfg.Server
			}

			var tenants []*gemaalv1.Tenant

			var problem string

			if server != "" {
				tenants, problem, err = laneTenants(ctx, server, namespace, lane)
				if err != nil {
					return err
				}
			}

			printStatus(cmd.Root().Writer, statusView{
				lane: lane, namespace: namespace, state: state, tenants: tenants,
				served: server != "", problem: problem, at: now(),
			})

			return nil
		},
	}
}

// laneTenants asks the service for the tenants of the lane: the namespace's
// tenants whose release is the lane's. The second result is a note when
// the service could not read the namespace.
func laneTenants(ctx context.Context, server, namespace, lane string) ([]*gemaalv1.Tenant, string, error) {
	resp, err := newClient(server).ListTenants(ctx, connect.NewRequest(&gemaalv1.ListTenantsRequest{Namespace: namespace}))
	if err != nil {
		return nil, "", fmt.Errorf("ask the gemaal service at %s for the tenants of %s: %w", server, namespace, err)
	}

	var found []*gemaalv1.Tenant

	for _, t := range resp.Msg.GetTenants() {
		if harness.ReleaseInLane(t.GetRelease(), lane) {
			found = append(found, t)
		}
	}

	var problem string

	for _, p := range resp.Msg.GetUnreadable() {
		if p.GetNamespace() == namespace {
			problem = "the service could not read the namespace: " + p.GetReason()
		}
	}

	return found, problem, nil
}

// statusView is what printStatus shows.
type statusView struct {
	lane, namespace string
	state           harness.LaneState
	tenants         []*gemaalv1.Tenant
	served          bool // a gemaal service was asked
	problem         string
	at              time.Time
}

// laneState names the state: asleep when sleep's mark is on the lane,
// held when a keep-until is ahead, absent when no workload, database or
// tenant of the lane exists,
// awake otherwise.
func (v statusView) laneState() string {
	switch {
	case v.state.Asleep:
		return "asleep"
	case v.held():
		return "held"
	case v.state.Workloads == 0 && v.state.Databases == 0 && len(v.tenants) == 0:
		return "absent"
	default:
		return "awake"
	}
}

func (v statusView) held() bool {
	for _, t := range v.tenants {
		if t.GetKeepUntil() != nil && t.GetKeepUntil().AsTime().After(v.at) {
			return true
		}
	}

	return false
}

func printStatus(w io.Writer, v statusView) {
	say(w, "lane:       %s\n", v.lane)
	say(w, "namespace:  %s\n", v.namespace)
	say(w, "tier:       %s\n", harness.TierForLane(v.lane))
	say(w, "state:      %s\n", v.laneState())
	say(w, "workloads:  %d, databases: %d\n", v.state.Workloads, v.state.Databases)

	if v.state.Warning != "" {
		say(w, "warning:    %s\n", v.state.Warning)
	}

	if v.problem != "" {
		say(w, "warning:    %s\n", v.problem)
	}

	if !v.served {
		say(w, "age, ttl, hold: not shown (no --server, GEMAAL_SERVER or server in gemaal.yaml)\n")

		return
	}

	if len(v.tenants) == 0 {
		say(w, "tenant:     none: the service sees no release of %s in %s\n", v.lane, v.namespace)

		return
	}

	for _, t := range v.tenants {
		say(w, "tenant:     %s\n", t.GetRelease())
		say(w, "  age:        %s (since %s)\n",
			round(t.GetAge().AsDuration()), t.GetLastActivity().AsTime().UTC().Format(time.RFC3339))

		printTTL(w, t, v.at)

		if ku := t.GetKeepUntil(); ku != nil {
			if until := ku.AsTime(); until.After(v.at) {
				say(w, "  hold until: %s (in %s)\n", until.UTC().Format(time.RFC3339), round(until.Sub(v.at)))
			} else {
				say(w, "  hold until: %s (ended)\n", until.UTC().Format(time.RFC3339))
			}
		} else {
			say(w, "  hold until: none\n")
		}

		if t.GetPendingAction() == gemaalv1.ActionKind_ACTION_KIND_TEARDOWN {
			say(w, "  pending:    teardown (expired)\n")
		}
	}
}

// printTTL shows the TTL and what is left of it: the service's age counts
// from the later of the last helm activity and the lane's wake or sleep
// stamp, so a slept lane's clock does not run against the time it slept.
func printTTL(w io.Writer, t *gemaalv1.Tenant, at time.Time) {
	ttl := t.GetTtl().AsDuration()
	if ttl <= 0 {
		say(w, "  ttl:        none (this tenant is never expired)\n")

		return
	}

	left := ttl - t.GetAge().AsDuration()

	if left > 0 {
		say(w, "  ttl:        %s, %s left (until %s)\n", round(ttl), round(left), at.Add(left).UTC().Format(time.RFC3339))
	} else {
		say(w, "  ttl:        %s, spent %s ago\n", round(ttl), round(-left))
	}
}

// round shows a duration to the minute.
func round(d time.Duration) time.Duration { return d.Round(time.Minute) }

func urlCommand() *cli.Command {
	return &cli.Command{
		Name: "url",
		Usage: "print the lane's URL, https://<lane>.<installs domain>; the domain is --installs-domain, " +
			"installsDomain in gemaal.yaml, or else the hosts the installation publishes in its test namespace",
		Flags: append(append(tenantFlags(), laneHostFlags()...), &cli.BoolFlag{
			Name:  "all",
			Usage: "print every role's URL, one \"<role>\\t<url>\" per line",
		}),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			opts, cfg, namespace, lane, err := laneTarget(ctx, cmd)
			if err != nil {
				return err
			}

			cluster := &harness.Cluster{Kubecontext: opts.Kubecontext, Kubeconfig: opts.Kubeconfig, Runner: newRunner()}

			hosts, err := laneHosts(ctx, cmd, cfg, cluster, namespace)
			if err != nil {
				return err
			}

			w := cmd.Root().Writer

			if cmd.Bool("all") {
				for _, role := range hosts.Roles() {
					host, err := hosts.Host(role, lane)
					if err != nil {
						return err
					}

					say(w, "%s\thttps://%s\n", role, host)
				}

				return nil
			}

			host, err := hosts.Host(cmd.String("role"), lane)
			if err != nil {
				return err
			}

			say(w, "https://%s\n", host)

			return nil
		},
	}
}

// laneHostFlags are the flags that say where a lane is served.
func laneHostFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "installs-domain",
			Usage:   "the domain lanes are served under: <lane>.<domain> (default: installsDomain in gemaal.yaml, else the installation's published hosts)",
			Sources: cli.EnvVars("GEMAAL_INSTALLS_DOMAIN"),
		},
		&cli.StringFlag{
			Name:  "role",
			Usage: "which of the installation's hosts (default: app, or the only one)",
		},
	}
}

// laneHosts says where lanes are served. An explicit domain (flag, env or
// gemaal.yaml) is one host for the "app" role and reads nothing from the
// cluster; otherwise the installation's own published hosts are read.
func laneHosts(
	ctx context.Context, cmd *cli.Command, cfg *gemaalcfg.Config, cluster *harness.Cluster, namespace string,
) (*harness.LaneHosts, error) {
	domain := strings.TrimSpace(cmd.String("installs-domain"))
	if domain == "" {
		domain = cfg.InstallsDomain
	}

	if domain == "" {
		return cluster.LaneHosts(ctx, namespace)
	}

	if err := lane.ValidateInstallsDomain(domain); err != nil {
		return nil, fmt.Errorf("installs domain: %w", err)
	}

	return &harness.LaneHosts{Hosts: map[string]string{harness.DefaultRole: harness.LanePlaceholder + "." + domain}}, nil
}
