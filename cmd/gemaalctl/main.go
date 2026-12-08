// Command gemaalctl is the human/CI face of gemaal.
//
//   - whoami / install / uninstall: tenant resolution (identity evidence
//     chain → email → slug → personal namespace; see pkg/identity and
//     pkg/harness) and client-side helm installs stamped with the gemaal
//     ledger labels. gemaal itself never installs anything — these run
//     on the client, which is exactly the point.
//   - plan / checkout / extend: ConnectRPC clients of the gemaal service.
//   - pipeline (snapshot, push-preview, release-stable): the promoted
//     form of url-shortener's release scripts — see pkg/pipeline.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"github.com/urfave/cli/v3"
	"google.golang.org/protobuf/types/known/durationpb"

	gemaalv1 "github.com/truvity/gemaal/gen/gemaal/v1"
	"github.com/truvity/gemaal/gen/gemaal/v1/gemaalv1connect"
	"github.com/truvity/gemaal/pkg/pipeline"
)

// Version is injected at release time by goreleaser's ldflags.
var Version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if err := newCommand().Run(ctx, os.Args); err != nil {
		slog.Error("fatal", slog.Any("error", err))

		return 1
	}

	return 0
}

func newClient(server string) gemaalv1connect.GemaalServiceClient {
	return gemaalv1connect.NewGemaalServiceClient(http.DefaultClient, server)
}

func serverFlag() *cli.StringFlag {
	return &cli.StringFlag{
		Name:     "server",
		Usage:    "base URL of the gemaal service, e.g. http://localhost:8080",
		Sources:  cli.EnvVars("GEMAAL_SERVER"),
		Required: true,
	}
}

func pipelineConfigFlag() *cli.StringFlag {
	return &cli.StringFlag{
		Name:     "config",
		Usage:    "per-project pipeline configuration (YAML) — see pipeline.example.yaml",
		Sources:  cli.EnvVars("GEMAAL_PIPELINE_CONFIG"),
		Required: true,
	}
}

// pipelineAction loads the per-project config and hands a wired Pipeline
// to the flow.
func pipelineAction(flow func(context.Context, *pipeline.Pipeline) error) cli.ActionFunc {
	return func(ctx context.Context, cmd *cli.Command) error {
		cfg, err := pipeline.Load(cmd.String("config"))
		if err != nil {
			return err
		}

		p := pipeline.New(cfg, pipeline.ExecRunner{}, slog.Default(), os.Stderr)

		return flow(ctx, p)
	}
}

// pushMainCommand is `push-main`: publish the snapshot's charts under the
// fixed <chart repository>-main names. It is wired twice — beside the other
// pipeline flows and at the top level, where a CI step spells it
// `gemaalctl push-main` — from one definition.
func pushMainCommand() *cli.Command {
	return &cli.Command{
		Name: "push-main",
		Usage: "publish the charts of a build of master to the fixed <chart repository>-main " +
			"preview repositories, at <next>-main.<commit time>.<sha7> — refuses anything but a push to master",
		Flags: []cli.Flag{
			pipelineConfigFlag(),
			&cli.BoolFlag{
				Name:  "force-ref",
				Usage: "skip the GITHUB_EVENT_NAME=push / GITHUB_REF=refs/heads/master check (local testing only)",
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			cfg, err := pipeline.Load(cmd.String("config"))
			if err != nil {
				return err
			}

			p := pipeline.New(cfg, pipeline.ExecRunner{}, slog.Default(), os.Stderr)

			return p.PushMain(ctx, pipeline.PushMainOptions{ForceRef: cmd.Bool("force-ref")})
		},
	}
}

func newCommand() *cli.Command {
	return &cli.Command{
		Name:    "gemaalctl",
		Usage:   "resolve the tenant, install with ledger labels, talk to the gemaal service — plus the artifact pipeline",
		Version: Version,
		Commands: []*cli.Command{
			{
				Name:  "version",
				Usage: "print the build stamp and exit",
				Action: func(context.Context, *cli.Command) error {
					fmt.Println(Version)

					return nil
				},
			},
			whoamiCommand(),
			installCommand(),
			uninstallCommand(),
			decommissionCommand(),
			pushMainCommand(),
			{
				Name:  "plan",
				Usage: "ask the service what housekeeping would do right now (no side effects)",
				Flags: []cli.Flag{
					serverFlag(),
					&cli.StringFlag{Name: "namespace", Usage: "narrow the plan to one namespace"},
					&cli.StringFlag{Name: "release", Usage: "narrow the plan to one release"},
				},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					client := newClient(cmd.String("server"))

					resp, err := client.Plan(ctx, connect.NewRequest(&gemaalv1.PlanRequest{
						Namespace: cmd.String("namespace"),
						Release:   cmd.String("release"),
					}))
					if err != nil {
						return err
					}

					actions := resp.Msg.GetActions()
					if len(actions) == 0 {
						fmt.Println("plan: nothing to do")

						return nil
					}

					for _, a := range actions {
						fmt.Printf("%s\t%s/%s\t%s\trule=%s\t%s\n",
							a.GetKind(), a.GetNamespace(), a.GetRelease(), a.GetTarget(), a.GetRule(), a.GetReason())
					}

					return nil
				},
			},
			{
				Name:  "checkout",
				Usage: "claim a tenant slot, stamping keep-until",
				Flags: []cli.Flag{
					serverFlag(),
					&cli.StringFlag{Name: "namespace", Usage: "tenant namespace", Required: true},
					&cli.StringFlag{Name: "release", Usage: "tenant release", Required: true},
					&cli.DurationFlag{Name: "for", Usage: "how long to hold the tenant", Value: 8 * time.Hour},
				},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					client := newClient(cmd.String("server"))

					resp, err := client.Checkout(ctx, connect.NewRequest(&gemaalv1.CheckoutRequest{
						Namespace: cmd.String("namespace"),
						Release:   cmd.String("release"),
						Duration:  durationpb.New(cmd.Duration("for")),
					}))
					if err != nil {
						return err
					}

					fmt.Printf("checked out %s/%s until %s\n",
						resp.Msg.GetTenant().GetNamespace(),
						resp.Msg.GetTenant().GetRelease(),
						resp.Msg.GetTenant().GetKeepUntil().AsTime().Format(time.RFC3339))

					return nil
				},
			},
			{
				Name:  "extend",
				Usage: "push a tenant's keep-until forward",
				Flags: []cli.Flag{
					serverFlag(),
					&cli.StringFlag{Name: "namespace", Usage: "tenant namespace", Required: true},
					&cli.StringFlag{Name: "release", Usage: "tenant release", Required: true},
					&cli.DurationFlag{Name: "for", Usage: "how far past now to move keep-until", Value: 8 * time.Hour},
				},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					client := newClient(cmd.String("server"))

					resp, err := client.Extend(ctx, connect.NewRequest(&gemaalv1.ExtendRequest{
						Namespace: cmd.String("namespace"),
						Release:   cmd.String("release"),
						Duration:  durationpb.New(cmd.Duration("for")),
					}))
					if err != nil {
						return err
					}

					fmt.Printf("extended %s/%s until %s\n",
						resp.Msg.GetTenant().GetNamespace(),
						resp.Msg.GetTenant().GetRelease(),
						resp.Msg.GetTenant().GetKeepUntil().AsTime().Format(time.RFC3339))

					return nil
				},
			},
			{
				Name:  "pipeline",
				Usage: "artifact pipeline: dev-loop snapshot, preview chart push, gated stable release",
				Commands: []*cli.Command{
					{
						Name: "snapshot",
						Usage: "DEV LOOP build — preview registry only, no knobs, no gates; " +
							"builds the working tree as-is (dirty/uncommitted included)",
						Flags: []cli.Flag{pipelineConfigFlag()},
						Action: pipelineAction(func(ctx context.Context, p *pipeline.Pipeline) error {
							return p.Snapshot(ctx)
						}),
					},
					{
						Name: "push-preview",
						Usage: "push the packaged ring charts to the PREVIEW registry — " +
							"refuses charts not stamped 'preview' and incoherent ring pairs",
						Flags: []cli.Flag{pipelineConfigFlag()},
						Action: pipelineAction(func(ctx context.Context, p *pipeline.Pipeline) error {
							return p.PushPreview(ctx)
						}),
					},
					{
						Name: "release-stable",
						Usage: "STABLE RELEASE — five gates before any build or credential use, " +
							"then build + push to the stable registry in one run",
						Flags: []cli.Flag{pipelineConfigFlag()},
						Action: pipelineAction(func(ctx context.Context, p *pipeline.Pipeline) error {
							return p.ReleaseStable(ctx)
						}),
					},
					pushMainCommand(),
				},
			},
		},
	}
}
