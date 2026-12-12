# AGENTS.md

Instructions for AI coding agents working with gemaal — in this repo or in a
repo that consumes it. Human-readable too; nothing here is agent-only.

## What this repo ships

| Binary | Is |
| --- | --- |
| `gemaal` | the service — ephemeral installation orchestration |
| `gemaalctl` | the human/CI face |

`gemaal` is the **repository and the service**. `gemaalctl` is the command you
type. Prose that says "gemaal installs it" means the system; a code block that
says `gemaal install` is wrong.

## The gemaalctl command surface, exhaustively

```
gemaalctl version
gemaalctl whoami                     # identity evidence chain + resolved tenant
gemaalctl install       [--chart …] [--infra-chart …] [--db-chart …] [--ttl …] [--keep-until …]
gemaalctl up      [--fresh] [install flags]  # lane: install or reuse (wakes a slept lane); --fresh removes the tenant first
gemaalctl status  [--server …]        # lane: awake/asleep/held, age, TTL left, hold-until
gemaalctl url     [--installs-domain …] [--role …] [--all]  # lane: https://<lane>.<installs domain>
gemaalctl open    [--token-command … | --token-stdin]  # lane: browser via a loopback proxy adding the gate header; token in memory only
gemaalctl uninstall                  # ring: <release>, then <release>-infra, then <release>-db
gemaalctl decommission               # explicit end-of-life, NOW
gemaalctl sleep   [--hold …]         # lane: keep-until hold, zero replicas, CNPG hibernation; nothing deleted
gemaalctl wake    [--hold …]         # the inverse of sleep
gemaalctl plan          --namespace … --release …
gemaalctl checkout      --namespace … --release … --for …
gemaalctl extend        --namespace … --release … --for …
gemaalctl pipeline snapshot
gemaalctl pipeline push-preview
gemaalctl pipeline release-stable
```

That is the whole of it. In particular:

- **`gemaalctl up` is lane-only, and takes no `--project` or `--suffix`.** It
  is `install` for a lane (needs lane mode): a slept lane is woken, a running
  one upgraded in place, and `--fresh` removes the resolved tenant's ring
  first and installs from empty (CI's form, `up --fresh`). If you are
  migrating a reference from the retired `barctl test --project=X --suffix=Y
  up`, the tenant is *resolved*, from the identity evidence chain, not passed
  in. That is the whole design.
- `install` is a client-side `helm upgrade --install`. The service never
  installs anything; that separation is the point.
- `status` and `url` read only. `status` asks the cluster (kubectl get) whether
  the lane is asleep, and the gemaal service (`--server`, `GEMAAL_SERVER` or
  `server` in gemaal.yaml; ListTenants) for age, TTL and the hold; without a
  server only the state is shown. `url` takes the domain from
  `--installs-domain` / `GEMAAL_INSTALLS_DOMAIN` / `installsDomain` in
  gemaal.yaml, else from the ConfigMap `gemaal-lanes` the installation
  publishes in its test namespace; it never guesses a host.
- `open` never writes, prints or passes the gate token anywhere: it is read
  from `--token-command` (run without a shell, re-run near expiry),
  `--token-stdin` or `GEMAAL_GATE_TOKEN`, held in memory, and added as a
  header by a proxy on `127.0.0.1` that the browser is pointed at. It runs
  until interrupted. Never put a token in a flag value, a URL or a file.
- To keep an awake lane longer, use `extend` (`--namespace`, `--release`,
  `--for`); there is no separate `hold` verb.
- `sleep` and `wake` take the same tenant flags as `install` (plus
  `--hold`), never `--release`: they act on the resolved employee **lane**
  in the resolved namespace, and need lane mode. Lane mode is opt-in
  (`lanes: true` in gemaal.yaml, or `--lanes` / `GEMAAL_LANES`; the flags
  `--lane`, `--lanes`, `--test-namespace` belong to every tenant command); see
  [docs/design.md](docs/design.md#lanes-one-namespace-per-installation).

Source of truth: [`cmd/gemaalctl/main.go`](cmd/gemaalctl/main.go) and
[`cmd/gemaalctl/tenant.go`](cmd/gemaalctl/tenant.go). If this file and those
disagree, they are right and this one is a bug — fix it here.

## If you are about to write a gemaalctl command into documentation

Read those two files first. Not the README, not a grep of how often a string
appears in other repos' prose, and not another document that might itself be
guessing.

This warning is not hypothetical. On 2026-08-16 an agent updating a consumer
repo's docs was told "test installs are gemaal's now" and turned that
repo-level fact into `gemaalctl up --project=${project} --suffix=${suffix}`,
carrying the flags over from the retired tool and inventing the verb (it did
not exist then; a lane-only `up` does now, and still has no `--project` or
`--suffix`). It then "verified" by grepping documentation, which measures how
often a mistake has been repeated rather than whether it is true.

**A plausible command that fails is worse than an admission that you do not
know the command.** If you cannot verify an invocation, write that it is
unverified and move on.

## Using gemaalctl from another repo

Pin it in `go.mod` with a `tool` directive, add a `bin/gemaalctl` wrapper that
`exec`s `go run`, and put `bin/` on PATH via devbox:

```go
tool (
	github.com/truvity/gemaal/cmd/gemaalctl
)
```

```bash
#!/usr/bin/env bash
set -euo pipefail
exec go run github.com/truvity/gemaal/cmd/gemaalctl "$@"
```

The wrapper carries no version, so it cannot disagree with the pin. Do not add
gemaalctl to `devbox.json` packages: nixpkgs would then own the version
alongside `go.mod`, and two owners is how a tool ends up one version on a
laptop and another in CI with nothing reporting the difference.

## Working in this repo

```bash
devbox shell
just check      # must pass before a PR
```
