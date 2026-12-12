package main

// open: the lane in a browser, through a loopback proxy that adds the
// gate header. The token is read into memory, used for the header and
// nothing else: never written to a file, never in a URL, a query string,
// an argument, a log or an error.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/truvity/gemaal/pkg/gateproxy"
	"github.com/truvity/gemaal/pkg/harness"
)

// EnvGateToken is where `open` reads a gate token from when neither
// --token-command nor --token-stdin is given.
const EnvGateToken = "GEMAAL_GATE_TOKEN"

// browser opens a URL in the user's browser — a package var so tests do
// not start one.
var browser = func(ctx context.Context, target string) error {
	var argv []string

	switch runtime.GOOS {
	case "darwin":
		argv = []string{"open", target}
	case "windows":
		argv = []string{"rundll32", "url.dll,FileProtocolHandler", target}
	default:
		argv = []string{"xdg-open", target}
	}

	return exec.CommandContext(ctx, argv[0], argv[1:]...).Start()
}

// gateTransport carries the proxied requests; nil is http.DefaultTransport.
// A package var so tests point it at a local server.
var gateTransport http.RoundTripper

func openCommand() *cli.Command {
	return &cli.Command{
		Name: "open",
		Usage: "open the lane in a browser through a loopback proxy that adds the gate token header; " +
			"the token stays in memory (never a file, URL or log) and the command runs until interrupted",
		Flags: append(append(tenantFlags(), laneHostFlags()...),
			&cli.StringFlag{
				Name: "token-command",
				Usage: "a command that prints the gate token on stdout (run without a shell, split on spaces; " +
					"{audience} becomes the gate's audience); re-run before the token expires",
			},
			&cli.BoolFlag{
				Name:  "token-stdin",
				Usage: "read the gate token from the first line of stdin (else " + EnvGateToken + ")",
			},
			&cli.StringFlag{Name: "gate-header", Usage: "the header the gate reads (default: the installation's gate.header, else " + harness.DefaultGateHeader + ")"},
			&cli.StringFlag{Name: "gate-audience", Usage: "the gate's audience for {audience} (default: the installation's)"},
			&cli.IntFlag{Name: "port", Usage: "loopback port to listen on (default: a free one)"},
			&cli.StringFlag{Name: "path", Usage: "path to open on the lane host", Value: "/"},
			&cli.BoolFlag{Name: "no-browser", Usage: "print the loopback address and do not start a browser"},
		),
		Action: openAction,
	}
}

func openAction(ctx context.Context, cmd *cli.Command) error {
	opts, cfg, namespace, lane, err := laneTarget(ctx, cmd)
	if err != nil {
		return err
	}

	cluster := &harness.Cluster{Kubecontext: opts.Kubecontext, Kubeconfig: opts.Kubeconfig, Runner: newRunner()}

	hosts, err := laneHosts(ctx, cmd, cfg, cluster, namespace)
	if err != nil {
		return err
	}

	role := cmd.String("role")

	host, err := hosts.Host(role, lane)
	if err != nil {
		return err
	}

	path := cmd.String("path")
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("--path %q must start with /", path)
	}

	w := cmd.Root().Writer

	// A role the gate lets through without a token needs no proxy.
	if hosts.Anonymous(roleOrDefault(hosts, role)) && !cmd.IsSet("token-command") && !cmd.Bool("token-stdin") {
		target := "https://" + host + path
		say(w, "%s is open without a gate token\n", target)

		return startBrowser(ctx, cmd, target)
	}

	header := cmd.String("gate-header")
	if header == "" {
		header = hosts.GateHeader()
	}

	audience := cmd.String("gate-audience")
	if audience == "" {
		audience = hosts.Gate.Audience
	}

	token, err := gateToken(cmd, audience)
	if err != nil {
		return err
	}

	// iss and aud are compared as the gate file names them (decoded, not
	// verified): a token for another audience fails here, with its claims
	// named, not as a 401 per request.
	token = gateproxy.Checked(token, hosts.Gate.Issuer, audience)

	// The first token is fetched before anything listens or opens, so a
	// missing or refused token is the first thing the person sees.
	if _, err := token(ctx); err != nil {
		return err
	}

	ln, err := gateproxy.Listen(cmd.Int("port"))
	if err != nil {
		return err
	}

	proxy := &gateproxy.Proxy{
		Target: &url.URL{Scheme: "https", Host: host}, Header: header, Token: token, Transport: gateTransport, Stderr: os.Stderr,
	}
	local := "http://" + ln.Addr().String() + path

	say(w, "serving https://%s at %s (gate header %s; Ctrl-C stops it)\n", host, local, header)

	errc := make(chan error, 1)

	serveCtx, stop := context.WithCancel(ctx)
	defer stop()

	go func() { errc <- proxy.Serve(serveCtx, ln) }()

	if err := startBrowser(ctx, cmd, local); err != nil {
		stop()

		<-errc //nolint:errcheck // the proxy's own end; the browser's failure is the error

		return err
	}

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		stop()

		return <-errc
	}
}

func roleOrDefault(h *harness.LaneHosts, role string) string {
	if role != "" {
		return role
	}

	if _, ok := h.Hosts[harness.DefaultRole]; ok || len(h.Hosts) != 1 {
		return harness.DefaultRole
	}

	return h.Roles()[0]
}

func startBrowser(ctx context.Context, cmd *cli.Command, target string) error {
	if cmd.Bool("no-browser") {
		return nil
	}

	if err := browser(ctx, target); err != nil {
		return fmt.Errorf("start a browser (open %s yourself, or use --no-browser): %w", target, err)
	}

	return nil
}

// gateToken picks the token source: a command (re-run as the token nears
// its exp), one line of stdin, or GEMAAL_GATE_TOKEN. Exactly one is
// named; none is an error that says how.
func gateToken(cmd *cli.Command, audience string) (gateproxy.TokenFunc, error) {
	command, stdin, env := cmd.String("token-command"), cmd.Bool("token-stdin"), os.Getenv(EnvGateToken)

	switch {
	case command != "" && stdin:
		return nil, errors.New("--token-command and --token-stdin are two sources: name one")
	case command != "":
		argv := strings.Fields(command)
		if len(argv) == 0 {
			return nil, errors.New("--token-command is empty")
		}

		for i, a := range argv {
			if strings.Contains(a, "{audience}") {
				if audience == "" {
					return nil, errors.New("--token-command uses {audience}, and the gate names none: set --gate-audience")
				}

				argv[i] = strings.ReplaceAll(a, "{audience}", audience)
			}
		}

		runner := newRunner()

		return gateproxy.Cached(func(ctx context.Context) (string, error) {
			out, err := runner.Output(ctx, argv...)
			if err != nil {
				return "", fmt.Errorf("token command %q failed: %w", argv[0], err)
			}

			return cleanToken(out)
		}, now), nil
	case stdin:
		line, err := bufio.NewReader(cmd.Root().Reader).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("read the token from stdin: %w", err)
		}

		t, err := cleanToken(line)
		if err != nil {
			return nil, err
		}

		return gateproxy.Static(t), nil
	case env != "":
		t, err := cleanToken(env)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", EnvGateToken, err)
		}

		return gateproxy.Static(t), nil
	default:
		return nil, fmt.Errorf("no gate token: give --token-command, --token-stdin, or set %s", EnvGateToken)
	}
}

// cleanToken is gateproxy.CleanToken; its errors never hold the token.
func cleanToken(raw string) (string, error) {
	t, err := gateproxy.CleanToken(raw)
	if err != nil {
		return "", fmt.Errorf("the gate token is unusable: %w", err)
	}

	return t, nil
}
