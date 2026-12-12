# Reference

Read alongside [`cmd/gemaalctl/main.go`](../cmd/gemaalctl/main.go) and
[`cmd/gemaalctl/tenant.go`](../cmd/gemaalctl/tenant.go) — if this page
and those disagree, the source is right.

## `gemaalctl` commands

| Command | Does |
|---|---|
| `version` | build version |
| `whoami` | the identity evidence chain and the tenant it resolves to |
| `install` | client-side `helm upgrade --install` of the ring pair, ledger labels stamped (`--chart`, `--infra-chart`, `--ttl`, `--keep-until`). Values: `--values`/`-f` and `--set` reach BOTH the `<release>-infra` and the `<release>` release; `--infra-values`/`--infra-set` reach only `<release>-infra` (they need `--infra-chart`), `--app-values`/`--app-set` only `<release>` (with no `--infra-chart` they apply to the single release); `--db-values`/`--db-set` reach only `<release>-db`. `--version` pins the application chart (helm `--version`, required for an OCI reference) and `--infra-version` the infra chart's, defaulting to `--version`; `--db-version` is the database chart's own. In the VALUE of every `--set`, `--infra-set`, `--app-set` and `--db-set` entry (after the first `=`; never the key, never a values file) exactly three tokens expand: `{lane}` to the resolved lane (`emp-abcde`, `ci-42`; an error outside lane mode, naming the flag), `{release}` to the resolved application release (`<app>-<lane>`, the base `-infra` and `-db` hang off; `{release}-infra-pg` fits Kubernetes' 63 characters for any release the lane grammar admits) and `{namespace}` to the resolved namespace. Every other brace passes as helm reads it, so helm list literals such as `--set a={DER}` and `--set a={a,b}` work unchanged (`--set n={release}-pg,{a,b}` expands only `{release}`); `{cluster}` is not a placeholder and passes through literally. A token that is not one of the three, or is cut short (an unterminated `{lane`, `a{lane-b`), is not a placeholder and passes byte for byte, as does a value with none of them. Each release's helm arguments are, in order, the gemaal.yaml cluster values file, the shared `--values`, the release's own `--values`, then the shared `--set`, then the release's own `--set` (later wins, as in helm) |
| `up` | `install` for a lane, install-or-reuse: a slept lane is woken first, a running one upgraded in place; `--fresh` uninstalls the lane's releases first (every application release, then every `-infra`, then every `-db`, found in the resolved namespace by the lane grammar; a release the grammar does not attribute to the lane is kept and listed as "not attributed, kept"; no claim check, unlike `decommission`) and installs from empty, for a CI lane; takes every `install` flag, the per-release values flags included (a flag mistake is refused before `--fresh` removes anything); needs lane mode |
| `status` | the lane's state (`awake`, `asleep`, `held`, `absent`; kubectl get only), and from the service's ListTenants (`--server`, `GEMAAL_SERVER`, or `server` in gemaal.yaml) each tenant's age (sleep-aware), TTL and what is left, hold-until and a pending teardown; needs lane mode |
| `url` | `https://<lane>.<installs domain>`: the domain from `--installs-domain` / `GEMAAL_INSTALLS_DOMAIN` / `installsDomain`, else the roles the installation publishes in ConfigMap `gemaal-lanes` of the test namespace (`--role`, `--all`); no ConfigMap and no domain is an error, never a guessed host; needs lane mode |
| `open` | open the lane in a browser: a proxy on `127.0.0.1` (random port, or `--port`) forwards every request to `https://<lane host>` with the gate token as `Bearer <token>` in the gate's header (the `gate.header` of the installation's `gemaal-lanes` file, `Authorization` when it names none; an installation may publish a dedicated one such as `X-Gate-Authorization`). The token comes from `--token-command` (no shell; `{audience}` is the gate's audience; run again shortly before the JWT expires), `--token-stdin` (first line) or `GEMAAL_GATE_TOKEN`, and is kept in memory only: never a file, URL, query string, argument, log or error. The proxy refuses requests whose Host is not its own, replaces a dedicated gate header the page sends (when the gate header is `Authorization` a request carrying its own is refused with a 400 and a stderr line, because the gate token takes that header), checks the token's `iss` (`https://<gate.issuer>`) and `aud` (`gate.audience`) client-side without verifying it, and rewrites `Origin`, `Referer`, `Location` and cookie `Domain` between the lane host and the loopback address. A role the gate lets through without a token (`anonymous_roles`) is opened directly, with no proxy. Runs until interrupted; `--no-browser` prints the address only; `--role`, `--path`, `--installs-domain` as for `url`; needs lane mode |
| `uninstall` | uninstall the ring — `<release>` first, then `<release>-infra`, then `<release>-db`; in lane mode, the lane's releases in the resolved namespace: every application release, then every `-infra`, then every `-db` (a lane can hold more than one database release), stopping at the first failure and naming what was kept; releases the lane grammar does not attribute to the lane are never touched and are listed as "not attributed, kept" |
| `decommission` | uninstall the resolved tenant's ring pair **now**: the explicit end-of-life call |
| `sleep` | hold the resolved employee lane against the TTL sweep (`keep-until` on its newest release Secrets, `--hold`, 7 days by default and at most 7 days; stamps `<labelDomain>/last-activity` when it writes a hold), scale its workloads to 0 (replicas recorded in `<labelDomain>/replicas-before-sleep`) and hibernate its CNPG Clusters (`cnpg.io/hibernation=on`); nothing is deleted; idempotent; needs lane mode |
| `wake` | remove the hibernation annotation and poll the CNPG Clusters until Ready, restore the recorded replicas, replace the sleep hold with a grace (`--hold`, 14h by default, `0` clears; at most 7 days); idempotent; needs lane mode |
| `plan` | ConnectRPC: what the service would do (`--namespace`, `--release` narrow it) |
| `checkout` | ConnectRPC: claim a tenant for a period (`--namespace`, `--release`, `--for`) |
| `extend` | ConnectRPC: push the keep-until out (`--namespace`, `--release`, `--for`) |
| `pipeline snapshot` | dev-loop artifact build — preview registry, no gates, working tree as-is |
| `pipeline push-preview` | push packaged ring charts to the preview registry |
| `pipeline release-stable` | gated stable release — five gates, then build + push in one run |

`plan`, `checkout`, `extend` and `pipeline` all need `--server`
(`GEMAAL_SERVER`) or `--config` (`GEMAAL_PIPELINE_CONFIG`) respectively.
The tenant is *resolved* — from the identity evidence chain — never passed
in, so `up` takes no `--project` or `--suffix`. There is no `hold` verb:
to keep an awake lane longer use `extend`; `sleep --hold` and `wake --hold`
cover the idle switch.

`--timeout` (a Go duration, env `GEMAAL_TIMEOUT`) bounds each helm `--wait` of
`install`, `up`, `uninstall` and `decommission`: one value for every release
(db, infra, app) and for the removal of `up --fresh`. Unset or `0` keeps the
10m default; a negative value is refused before any helm call.

### Cluster values and strict schemas

`clusters.<kubecontext>.values` in gemaal.yaml is opaque: `install` and `up`
hand it to helm as the top-level key `gemaal`, so it reaches the infra and
app releases as `.Values.gemaal` (the database release does not get it: it
takes only the `--db-*` values). A chart whose values schema
sets `additionalProperties: false` at the top level refuses a key it does not
declare. For such a product either leave `values` empty, or allow a `gemaal`
key in the chart's schema.

## The `GEMAAL_TEST_*` contract

Strict booleans: a set-but-unparseable value **refuses the run** rather
than silently destroying what it was told to keep.

| Variable | Effect |
|---|---|
| `GEMAAL_TEST_SKIP_BUILD` | skip `Build`; use the artifacts already lying around |
| `GEMAAL_TEST_SKIP_DEPLOY` | skip `Build` and `Deploy`; reuse the standing releases as installed |
| `GEMAAL_TEST_SKIP_DESTROY` / `GEMAAL_TEST_KEEP` | skip `Teardown`; keep the releases after the run |

## Resolution ladders

Each rung explicit, first hit wins.

**Namespace**
`Options.Namespace` → `GEMAAL_NAMESPACE` → identity chain (`GEMAAL_EMAIL`
→ `kubectl auth whoami` → AWS SSO session) → email → slug → the
`personalNamespace` template (`emp-{slug}` by default)

**Release**
`Options.Release` → `GEMAAL_RELEASE` → CI (`r{run}-a{attempt}`) →
`Options.App`

**App** (`gemaalctl`)
`--app` → `GEMAAL_APP` → `app` in gemaal.yaml. The gemaal.yaml value follows
the grammar of an app name (a lowercase RFC 1123 label starting with a
letter) and is refused at load time when it does not.

**Lane mode** (opt-in: `lanes: true` in gemaal.yaml, `GEMAAL_LANES=true`,
`--lanes`, `Options.Lanes`; `--lanes=false` or `GEMAAL_LANES=false`
switches a committed `lanes: true` off for one run, and a malformed
`GEMAAL_LANES` is warned about and ignored). Everything above stays the
default; with the switch on:

- **Lane** — `Options.Lane` → `GEMAAL_LANE` → CI (`ci-{GITHUB_RUN_ID}`,
  no attempt: a re-run reuses its lane) → identity chain → slug →
  `emp-{slug}`. Validated by `pkg/lane`, the one source of the grammar
  (harness and engine both read it): `emp-<slug>`, the slug 2-12
  characters of `[a-z0-9]` starting with a letter and with no hyphen, or
  `ci-<run id>`, 1-12 digits; at most 16 characters. The error names the
  reason: bad shape or too long. A hyphen-free slug cannot end in `-db`
  or `-infra` or hold an `emp`/`ci` segment, so a release name reads as
  exactly one lane. The engine's sweeps attribute every lane of this
  grammar.
- **Explicit values** must agree with the lane: a release that is not one
  of the lane's forms, or a namespace other than the configured test
  namespace, is refused (`GEMAAL_LANES_OVERRIDE=true` /
  `Options.AllowOverrides` keeps one on purpose, with a warning).
  `gemaalctl whoami` prints each value's source (flag, env, config,
  derived).
- **Namespace** — `Options.Namespace` → `GEMAAL_NAMESPACE` → the
  installation's test namespace (`Options.TestNamespace` →
  `GEMAAL_TEST_NAMESPACE` → gemaal.yaml `testNamespace`, which must end
  in `-test`) → the personal-namespace ladder above. With no test
  namespace configured the personal namespace stays, so lane mode can be
  adopted before the `-test` namespace exists.
- **Release** — `Options.Release` → `GEMAAL_RELEASE` →
  `<App>-<lane>` (`harness.ReleaseName`); companions
  `<App>-<lane>-infra` and `<App>-<lane>-db`
  (`harness.InfraReleaseName`, `harness.DBReleaseName`).
- **Tier** — `Tenant.Tier()`: for a `-test` namespace
  from the lane (`emp-` → employee, `ci-` → ci), for every other
  namespace exactly `TierForNamespace`.

The resolved lane is exported as `GEMAAL_LANE` next to the other
variables, and `gemaalctl whoami` prints it. In lane mode every release's
`gemaal.io/execution-id` is exactly the lane (`ci-123`, `emp-jsmit`),
never `r<run>-a<attempt>` (`Tenant.ExecutionID`).

**Slug**
`Options.Resolver` → the `gemaal.yaml` identity map → the interim
kubectl-groups resolver (the `emp:{slug}` group in the caller's own
cluster token — no committed people data; the service's `Resolve` RPC
is the end state)

The resolved triple is exported as `GEMAAL_NAMESPACE`, `GEMAAL_RELEASE`
and `GEMAAL_KUBECONTEXT`. Installs go through `harness.Cluster`: helm
≥ 3.13 `--labels` stamping (`gemaal.io/{ttl,keep-until,execution-id}`
by default, following `config.labelDomain`), ring-pair ordering
(`<rel>-infra` installs first, uninstalls last), rollout waits and
Service ClusterIP resolution. `harness.TierForNamespace` derives the
client-side tier from the namespace-name convention (`emp-` →
employee, `ci-` → ci) for charts that want it as a value.
`gemaal.example.yaml` documents the committed per-repo configuration.

## The kind tier

Public repositories run the same suite against a disposable
[kind](https://kind.sigs.k8s.io/) cluster on a CI runner or a laptop,
where the shared cluster's service CIDR either is not routed or (Docker
Desktop on macOS) cannot be routed to at all. The suite code is
identical on both tiers; only the harness decides how to reach things,
via `harness.DetectTier` — a DIFFERENT axis from `TierForNamespace`'s
namespace-name convention, answering "which kind of cluster is this run
talking to" rather than classifying a name:

- **Detection**: `GEMAAL_TIER=kind` (explicit — what CI sets), or,
  failing that, a `Cluster.Kubecontext` named `kind-*` (kind's own
  convention). `Cluster.Tier` overrides both when a caller sets it
  directly.
- **Namespace**: fixed or configurable, same as every other tier — set
  `Options.Namespace` or `GEMAAL_NAMESPACE`, which already skip identity
  resolution entirely.
- **`ServiceURL`** opens a `kubectl port-forward` straight to the Pod
  behind the Service and returns `http://127.0.0.1:<local port>` instead
  of dialing the ClusterIP directly. The forward is tracked on the
  `*Cluster` and stopped by `(*Cluster).CloseForwards` — call it from
  your own `t.Cleanup`, or let `harness.Run` close it automatically
  after `m.Run()`.
- **`harness.DeployApp`** installs ring 3 alone — no ring2 pair — for
  the kind tier's lane, where the project's own infrastructure chart is
  never installed; a fixture substitutes for it.
- **Leases** (tenant claims) are unchanged: `coordination.k8s.io`
  objects reached the same way as every other kubectl call, no
  dependency on service-CIDR routing.

## Engine tiers, annotations and plan reasons

Tier configuration (`tiers.<value>`, the value of the namespace tier
label), one of:

| key | meaning |
|---|---|
| `ttl: <duration>` | the tier's default time-to-live from last activity |
| `byLane: true` | a shared installation namespace: each tenant takes the TTL of the tier its lane names (`emp-` → `employee`, `ci-` → `ci`); no TTL of its own; with `ttl` it is refused; default off |

Release Secret metadata the engine reads (label domain `gemaal.io` by default):

| key | kind | meaning |
|---|---|---|
| `<domain>/ttl` | label | this tenant's TTL; wins over its tier's |
| `<domain>/keep-until` | label | hold until an absolute time (`20060102T150405Z`) |
| `<domain>/sleep-hold` | label | equals the keep-until when the hold is a sleep's or wake's own; capped at `hold.max` past the stamp (or, with no stamp and only in a `byLane` namespace, past helm's last-updated time) |
| `<domain>/last-activity` | annotation | RFC 3339 UTC; age is `now - max(helm last-updated, last-activity)` |

Plan keep reasons added for tenants in a `byLane` namespace: `unattributed`
(no lane in the name: never deleted), `lane-tier-unconfigured` (the lane's
tier has no TTL: never deleted, plan problem), and `sleep-hold` (the
keep-until in force is the harness's own). See
[design.md](design.md#tiers-in-a-shared-namespace-bylane).

## `pkg/config` fields

See [config.example.yaml](../config.example.yaml) for the full document
with comments, and [safety.md](safety.md) for what each validation
refuses. `awsRegion`, the tier TTLs, `allowList.s3Buckets`/`ssmRoots`,
and `identity.emails` carry no default — every other field does; see
[adoption.md](adoption.md#defaults-that-are-gemaals-own-product-surface)
for which of those defaults are gemaal's own API surface rather than an
estate fact.
