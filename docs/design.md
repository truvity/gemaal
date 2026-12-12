# gemaal — the tenancy model

**Status:** initial design, extracted from the private operations
playbook it grew up in and made generic. Everything here is
deployment-agnostic: cluster names, bucket names, tier numbers and
allow-list values are *configuration*, not design.

## The problem

A team shares one test cluster. Installations happen constantly — an
engineer's standing install, a CI job's throwaway one — and each claims
names inside shared resources: a prefix in a shared bucket, a subtree in
a shared parameter store, a database in a shared cluster, tagged objects
in a sandbox organization. Installing is cheap and frequent by design;
what keeps the cluster habitable is not a gate in front of installs but
a pump behind them.

gemaal is that pump. It watches, ages, and drains what nobody is using
anymore.

## Watcher, not deployer

gemaal **never installs anything**. Clients run `helm upgrade --install`
(or `pulumi up`) themselves, stamping the ledger labels as they do. The
service's only verbs are *uninstall* and *sweep*.

This is the load-bearing decision:

- **A down gemaal delays cleanup; it never blocks anyone's loop.**
  Installation has no dependency on the service being up, current, or
  correct.
- The service needs no install-time credentials, no chart knowledge, no
  opinion about what a deployment contains.
- Failure is one-sided: the worst a broken gemaal can do is *not clean
  up*, or — bounded by the safety rails below — remove something inside
  the test estate that would have been reinstalled anyway.

## Tenant identity

**A tenant is one installation. Its identity is the tuple the tenancy
driver watches; every other name derives from it, nothing is
independently configurable, so nothing can disagree.**

| Driver family | Tenant identity |
|---|---|
| helm | `(namespace, release)` |
| pulumi | `(stack)` |

Typical shape (helm family): an engineer's standing install lives in a
personal namespace with the application's name as the release
(`emp-jdoe` / `myapp`); a CI install lives in a per-repo namespace with
a per-run release (`ci-myorg-myapp` / `r123-a1`).

(Lane mode, below, moves both onto one shared namespace per
installation and lane-derived release names.)

Derived names, for a tenant `<ns>/<rel>`: an object-store prefix
`<ns>/<rel>/` in the shared test bucket, a parameter-store subtree
`<test-root>/<ns>/<rel>/...`, a database `t_<ns>_<rel>` (sanitized),
execution-tagged objects in the sandbox organization. The derivation
*asserts* platform name limits (Helm's 53-character release cap) rather
than discovering them in production.

**Execution id ≠ tenant id.** A tenant is an install — stable for an
engineer, per-run for CI. An *execution* is one test run inside it.
Everything a test creates carries the execution id, and assertions
filter by it — which is what makes re-running tests in a standing
install the normal case rather than an edge case.

### Lanes: one namespace per installation

*Opt-in; everything above is still the default.* Per-tenant namespaces
(`emp-<slug>`, `ci-<org>-<repo>`) cost a namespace — and its quota,
network policy, secret copies — per person and per repository. In lane
mode every person and every CI run of one installation shares ONE
namespace, `<vendor>-<project>-<customer>-test`, and is told apart by
its **lane**:

| Lane | Whose | Derived from |
|---|---|---|
| `emp-<slug>` | a person | the `emp:{slug}` group in the kube token, as today |
| `ci-<GITHUB_RUN_ID>` | one CI run | the run id — **no attempt suffix**, so a re-run reuses the lane |

A lane's releases are named from the lane, so the lane is recoverable
from any release name and two lanes never collide:
`<component>-<lane>`, `<component>-<lane>-infra`, `<component>-<lane>-db`.
The tenant the service watches is still a `(namespace, release)` pair;
what changes is that many tenants share a namespace and a *lane* groups
them.

**Name limits.** `pkg/lane` is the one source of the grammar and of every
derived name; the harness, the engine's sweeps and the name budget all read
it. A lane is `emp-<slug>` (the slug 2-12 characters of `[a-z0-9]`,
starting with a letter, **no hyphen**) or `ci-<run id>` (1-12 digits, no
attempt), and at most **16** characters. The hyphen-free slug means a lane
is always the last two hyphen-separated segments of a release, no slug can
end in `-db` or `-infra`, and none can hold an `emp` or `ci` segment
(`wallet-emp-ci-5` would also read as a release of lane `ci-5`).

Every name derived from a lane is checked before helm runs, each against
its own limit; an overflow names the derived name and its length:

| name | form | limit |
|---|---|---|
| release, infra, db | `<app>-<lane>`, `-infra`, `-db` | 53 (Helm) |
| Cluster | `<lane>-pg`, the same for every product | 50 (CloudNativePG) |
| grants Job | `<cluster>-<component>-<lane>-grants` | 63 (a Pod label value) |
| Issuer, CA Secret | `<cluster>-client`, `<cluster>-ca` | 63 |
| product names | `names: [{pattern, max}]` in gemaal.yaml | `max`, 63 by default |

The component (the db slot's token, the app by default) must start with a
letter. The grants Job is the tightest bound: it is `2 x lane + component +
12`, so the Wallet (`wallet`, a 16-character lane) gets 50.

**Sweeps.** The engine's database sweep (`pkg/engine/cnpg.go`) attributes
`<component>-<lane>-db` for every lane `pkg/lane` accepts. Its TTL sweep
expires a lane by the tier its suffix names: see
[Tiers in a shared namespace](#tiers-in-a-shared-namespace-bylane).

The switch is `lanes: true` in `gemaal.yaml` (or `GEMAAL_LANES`,
`--lanes`; `--lanes=false` switches a committed `lanes: true` off for one
run, and a malformed `GEMAAL_LANES` is warned about and ignored, falling
back to the committed config); the installation's namespace is
`testNamespace` (it must end in `-test`). The two are separable on
purpose: until the `-test` namespace exists a repo can set `lanes: true`
alone and keep installing into today's `emp-<slug>` / `ci-*` namespaces
with lane-derived release names; a repo that sets neither resolves
exactly as before. The client tier follows the lane (`harness.Tier`,
`Tenant.Tier`): a `-test` namespace names no one, so `emp-` → employee and
`ci-` → ci come from the lane — but only when lane mode is on — while
every other namespace keeps the namespace-name rule.

**Explicit values do not silently win.** In lane mode an explicit release
(`Options.Release`, `GEMAAL_RELEASE`) must be one of the lane's release
forms — of the named app's forms when `Options.App` is set: an exported
`GEMAAL_RELEASE` of another app is ignored with a warning, a flag-given one
refused — and an explicit namespace (`Options.Namespace`, `GEMAAL_NAMESPACE`)
must be the configured test namespace; anything else is refused, because
`Tenant.Export` would carry it on into every child process and the lane's
sweeps and tier rule would no longer find it. (Without a configured test
namespace there is nothing to compare an explicit namespace with, so it
stands.) `GEMAAL_LANES_OVERRIDE=true` (or `Options.AllowOverrides`) keeps
an off-lane value on purpose, with a warning — for a kind-tier suite on a
fixed namespace, say. `gemaalctl whoami` prints where each value came
from: a flag, an env var, the config, or derived. A lane run also never
allocates a `<release>-2` when its claim is held: that name would be no
release of the lane, so contention fails naming the holder.

**Execution id.** In lane mode every release of the lane is stamped
`gemaal.io/execution-id=<lane>` — exactly the lane (`ci-123`,
`emp-jsmit`), never `r<run>-a<attempt>`. `Cluster.Install` fills it in and
refuses another value; `Tenant.ExecutionID` is the helper for callers that
build their own `Labels`. Tooling that scopes by execution (the CNPG
stall repair of the harness, for one) reads the lane from it.

#### Sleep instead of delete (employee lanes)

An idle employee lane **sleeps**: nothing is deleted, so the database and
everything in it survive; only what costs compute stops. CI lanes keep
their delete — a CI run's result is its test report, not its state — and
refuse to sleep.

> **A slept lane's data survives only because of the keep-until hold
> below.** The engine does not read the replicas annotation or the CNPG
> hibernation: it expires a tenant on its age and holds it on a keep-until.
> It does read the hold's marker (see *Sleep-aware age* below). Until the
> engine sleeps idle employee lanes instead of deleting them (a platform
> follow-up, owned by the platform), a lane slept past the tier TTL — an
> employee TTL of 14 hours and an overnight sleep, say — would be deleted
> by the next sweep tick, database included, were it not held.

- **The hold.** `gemaalctl sleep` first stamps `gemaal.io/keep-until`
  (the label domain is configurable) on the **newest helm release Secret
  of every release of the lane**, in the layout the engine parses
  (`20060102T150405Z`), at `now + --hold` (default **7 days**). That is
  exactly the object, key and format the engine's ledger reads and its
  own Checkout/Extend write (`pkg/engine/view.go`: `mergeLedger`,
  `StampKeepUntil`). Both sleep and wake write where `keep-until` is absent or ours; a
  foreign hold that is longer or equal, or does not parse, is left alone,
  and an earlier or expired one is extended and becomes ours, so neither
  ever shortens a person's hold. The foreign hold an extension replaces is
  saved in `gemaal.io/sleep-hold-prev`; ending the hold (a lane install, or
  a wake with `--hold 0`) puts it back when it is still in the future,
  removes keep-until otherwise, and always removes the marker and the saved
  value.
  It is marked with `gemaal.io/sleep-hold=<the keep-until value sleep
  wrote>`, so a hold is sleep's own only while `keep-until` still equals
  what the marker names: a value overwritten since (a person's checkout,
  the engine's own `StampKeepUntil`) leaves a stale marker that is dropped
  on sight, and the value is never touched. If the hold cannot be written,
  nothing is stopped.
- `gemaalctl sleep` selects the lane's Deployments and StatefulSets (by
  `meta.helm.sh/release-name`, else the `app.kubernetes.io/instance`
  label, matched against the lane's three release forms — another
  lane's objects are never in reach), records each one's replicas in the
  annotation `<labelDomain>/replicas-before-sleep` (`gemaal.io/…` by
  default) and scales it to 0 through the **scale subresource** under
  field manager **`gemaal`**. A workload already at 0 is skipped, so a
  repeated sleep never overwrites the record with a 0.
- A CloudNativePG Cluster of the lane — helm release in the lane, or
  named `<release>-pg` for a release in the lane, the
  `<component>-<lane>-infra-pg` pattern — is **hibernated** with the
  CNPG 1.30 annotation `cnpg.io/hibernation=on`: the pods go, the PVCs
  stay. It goes down only after every workload has scaled down, and not
  at all if one failed to. CNPG is found with a raw GET of its API group
  (`kubectl get --raw /apis/postgresql.cnpg.io/v1`), which an unrelated
  broken aggregated API does not fail; a discovery or list failure is
  reported and the workloads are still handled.
- `gemaalctl wake` is the inverse, database first: it **removes** the
  `cnpg.io/hibernation` annotation (not "off") and **waits for the
  Cluster to be Ready** (polled with `kubectl get` every 3 seconds, not
  `kubectl wait`, which needs `watch`; `Cluster.DBReadyTimeout`, 5 minutes
  by default; a stale Ready from before the hibernation does not count)
  before it restores each
  recorded replica count (scale, then drop the record, so an interrupted
  wake is simply run again). If the database does not come back, no
  workload is scaled up. A workload that already runs is left alone and
  only loses its stale record. Wake also replaces sleep's hold with a
  grace (`--hold`, 14 hours by default, `0` clears it; marked like sleep's
  hold): the engine's clock is the last *helm* activity, which a
  wake is not, so removing the hold outright would hand a freshly woken
  lane to the next TTL tick. A hold a person set is left alone, a wake of a
  lane that is not asleep writes no hold, and a second wake does not
  extend a grace (the lane is no longer asleep). A lane install ends a hold of ours: Helm 4 merges the
  previous revision's Secret labels into the next one, so after a
  successful install the `keep-until` and `sleep-hold` labels are removed
  from the release's newest Secret while the marker still names the
  `keep-until` (a stale marker alone is dropped). Never `--labels
  keep-until=null`: Helm deletes `null` only on the upgrade path, and a
  first `upgrade --install` would store the literal, an unparsable value
  the engine holds forever; removing labels afterwards writes no such
  value whatever the release history (`helm uninstall --keep-history`
  included). A missing Secret or a failed removal is a warning, never a
  failure. Both holds are capped at 7 days, the engine's own hold
  maximum. Release Secrets are read as metadata only (a server-side
  table, never the release payload).

  **Why a label and not a claim Lease.** A Lease named
  `gemaal-claim-<release>` with a 7-day `leaseDurationSeconds` would hold a
  tenant without a renewal loop, but the engine reads a live claim as "a
  suite is running": `Decommission` refuses a claimed tenant
  (`ErrTenantClaimed`), while a keep-until deliberately does not hold an
  explicit decommission, and the harness's own `ClaimTenant` would refuse
  to run against a slept lane. The hold is a keep-until, as the engine
  defines it. The cost is the Secret verbs below. The
  engine reads the label per release with app over infra over db, and
  treats a value that does not parse as a hold. Both verbs are idempotent, act only on
  employee lanes, and need lane mode.
- **`helm upgrade` of a sleeping lane restores the replicas**, for every
  caller: the wake and the force live in `Cluster.Install` /
  `InstallPair` (set `Install.Lane`, which `InstallPair` takes from
  `Tenant.Lane`), so `gemaalctl install` and a Suite's `Deploy` hook get
  them alike, and `Suite.run` wakes a slept lane even when it deploys
  nothing (`GEMAAL_TEST_SKIP_DEPLOY`). An install into an employee lane
  wakes it first — a hibernated database would stall the release's own
  migrations — and, on Helm 4, passes `--server-side=true --force-conflicts`: Helm 4 applies
  server-side, where `spec.replicas` is owned by the `gemaal` manager
  after a sleep and a plain upgrade would fail on a conflict. The flag is
  only passed for an employee lane in the installation's `-test`
  namespace (or the lane's own personal namespace), never for a CI lane
  or an overridden namespace, because forcing takes fields from every
  other manager. A `helm version` probe that fails is a warning, not a
  silent skip. `--server-side=true` goes with it: under Helm 4's default
  (`auto`) a release Helm 3 applied client-side would reject
  `--force-conflicts` outright, so a lane upgrade moves such a release to
  server-side apply. Helm 3 applies client-side with a three-way merge that
  re-asserts chart-set fields on its own. The kind job
  (`just test-kind`) proves both, and a release installed by Helm 3 and
  upgraded by Helm 4.
- **Autoscalers.** A workload scaled by a KEDA `ScaledObject` (or an HPA)
  writes the same `replicas` field the scale subresource does: the
  autoscaler will scale a slept workload back up, and sleeping does not
  pause it. Pause the autoscaler for a lane that sleeps (KEDA: the
  `autoscaling.keda.sh/paused-replicas` annotation on the ScaledObject).
  A chart whose replicas are owned by an HPA is likewise decided by the
  HPA's own floor.

Who calls `sleep`, and when, is deliberately **not** in the client
library: the automatic idle sweep belongs to the service's engine, which
decides idleness from the ledger; this layer only provides the verbs.

**RBAC** for the roles that run `gemaalctl sleep` / `wake` (and install
into a lane, which wakes it): `get` and `list` on `apps` deployments and
statefulsets; `get` and `patch` on deployments, statefulsets,
`deployments/scale` and `statefulsets/scale`; `list`, `get` and `patch` on
`postgresql.cnpg.io` clusters; `get`, `list` and `patch` on the helm
release secrets of the namespace (the hold; the client reads only their
metadata, but RBAC cannot narrow `list` or a wildcard `patch`, so the
grant is as wide as the shared namespace's Secrets); and
`system:discovery` for the raw group probe. No `create`, `delete`,
`update` or `watch`.

### Tiers

Namespaces in scope carry a **tier label** (label key is deployer
configuration). The name prefix (`emp-`, `ci-`) is a human convention;
**the label is the machine selector** — RBAC, allow-lists and tier
defaults key on it, never on string prefixes. A namespace without the
tier label does not exist as far as gemaal is concerned.

Tiers differ **only in configuration** (TTL defaults, grace periods).
There is no structural difference between an "employee" tier and a "CI"
tier — see *Uniform TTL* below.

### Tiers in a shared namespace (`byLane`)

A shared installation namespace (`<vendor>-<project>-<customer>-test`, see
*Lanes* above) holds many people's and many CI runs' tenants at once, so
the namespace cannot name one TTL. Its tier is configured `byLane: true`
instead of `ttl:`:

```yaml
tiers:
  employee: {ttl: 14h}
  ci:       {ttl: 2h}
  test:     {byLane: true}   # the tier label value of the shared namespace
```

- **The tenant is the lane.** In a `byLane` namespace every release whose
  name reads `<component>-<lane>`, `<component>-<lane>-infra` or
  `<component>-<lane>-db` (`lane.FromRelease` in `pkg/lane`) belongs to the
  one tenant of that lane, named by the lane (`emp-<slug>`, `ci-<run id>`).
  That includes a second database release, so a lane with an application
  `us-emp-abcde` and an extra database `atoom-emp-abcde-db` is one tenant,
  not two. Age is the newest activity of any member; a hold (keep-until, the
  latest across members) or a live claim Lease on **any** member's install
  name holds the whole lane; and expiry uninstalls every application, then
  every `-infra`, then every `-db` last. A failed member stops the later
  rings. An extra database release must therefore be named
  `<slot>-<lane>-db` to be part of its lane: a name such as
  `<release>-atoom-db` does not end in a lane, so it is unattributed (below)
  and never deleted. `Hold` and `Decommission` still accept an install name
  (`<component>-<lane>`) as well as the lane; a hold takes the whole lane, a
  decommission by install name takes that install's own releases.
  A release named exactly a bare lane (`emp-abcde`, `ci-123`) has no
  component in front, so it is outside the grammar too, yet its name equals
  that lane's tenant key. The two are kept apart: the bare release is its
  own unattributed tenant (plan keep reason `unattributed`, never deleted,
  not authorized by `Apply`), and the lane's releases are judged and deleted
  as usual. Nothing fails closed here; the bare release simply stays, and it
  is visible in the plan as `unattributed`. Authorization never takes a
  release on the strength of the tenant key alone: it requires the release
  to read as a member of that very lane, so an ambiguous key cannot reach
  the wrong lane or the bare release. Rename or remove the bare release to
  clear the report.
- **A tenant's TTL is its lane's tier's.** `emp-<slug>` gets the
  `employee` tier's TTL, `ci-<run id>` the `ci` tier's. A `gemaal.io/ttl`
  label on the tenant still wins, as in every tier.
- **No lane, no TTL.** A tenant whose release carries no lane (a pre-lane
  name, a hyphen in the slug, a stray release) is **unattributed**: the
  plan keeps it with reason `unattributed`, it has no TTL, and it is
  **never deleted** — not by age, not by its own ttl label, and `Apply`
  refuses a plan that proposes it. Orphaned S3 and SSM prefixes in such a
  namespace are held the same way unless their tenant name is a lane's.
- **A lane's tier must be configured.** If the lane names a tier the
  configuration has no TTL for (or one that is itself `byLane`), the
  tenant is kept with reason `lane-tier-unconfigured` and a plan problem
  names it. Nothing is guessed.
- **`byLane` and `ttl` together on one tier are a configuration error**,
  and a tier with neither is too. The default is off: without `byLane` a
  `-test` namespace is, as before, not swept at all (no tier configured
  for it).
- The CloudNativePG orphan sweep covers a `byLane` namespace like any
  other tier-selected one and attributes `<component>-<lane>-db` for every
  valid lane; the objects of any database release of a lane are live while
  any release of that lane exists. The engine does not sweep CloudNativePG Clusters (`<lane>-pg`)
  themselves; they go with the release that installed them.

Ordering for a deployment: the engine must carry `tiers.<t>.byLane` before
the first installation namespace of that tier is opted in, or its lanes are
never swept.

### Sleep-aware age

The engine's age is `now - max(helm last-updated, last-activity)`:

- `gemaalctl wake` of a lane that was asleep (and so the install path,
  which wakes first) and `gemaalctl sleep` when it writes a hold stamp
  `<labelDomain>/last-activity` (RFC 3339, UTC) as an **annotation** on
  the newest release Secret of every release of the lane — the object the
  keep-until hold already lives on. A wake touches no helm release, so
  without the stamp a woken lane would age from its last upgrade. A repeated
  sleep that changes no hold, and a wake of a lane that is awake, stamp
  nothing: they are not activity. A stamp that cannot be written stops a
  sleep before anything is stopped, as a hold that cannot be written does.
- The newest stamp across the ring counts; an unreadable one, or one more
  than five minutes in the future, **holds** the tenant and is reported (a
  broken stamp never reads as "old"). The stamp applies in every tier.
- **A slept lane expires at its keep-until.** While the `keep-until` holds,
  age does not expire the lane (plan reason `sleep-hold` when the hold is
  the harness's own); when it runs out the lane is judged by age again,
  with the stamp, so it goes then and not before.
- **The cap.** The harness marks its holds with `<labelDomain>/sleep-hold`
  equal to the keep-until it wrote. The engine reads that marker off the
  Secret that supplies the keep-until: while the marker still equals the
  keep-until the hold is the harness's, and it counts for at most
  `hold.max` (7 days by default, the same bound sleep applies to itself)
  past the last-activity stamp, which sleep writes just after the hold. A
  value a person set (checkout, extend), or a marker a later overwrite left
  stale, is not capped. A hold with no stamp (an older client's) in a
  `byLane` namespace is capped from helm's last-updated time instead, so
  for every sleep hold there the cap is `max(helm updated, last-activity)
  + hold.max`; the plan notes it as "legacy hold, capped from helm
  updated". In any other tier a hold with no stamp has nothing to anchor a
  cap to and stands as written: those namespaces already carry sleep
  holds, and capping them from helm updated would expire one earlier than
  today. Mixed `gemaalctl` versions (an older client sleeping after a
  newer one's wake) are accepted: the cap then runs from the earlier
  stamp and may shorten the hold.
- Keep-until, a live claim Lease and every other hold are unchanged.

## The ledger: labels, no store

gemaal keeps **no database**. The ledger is labels on the watched
resources themselves — Helm release Secrets (helm ≥ 3.13 `--labels`),
pulumi stack tags:

| Label | Meaning |
|---|---|
| `gemaal.io/ttl` | this tenant's time-to-live; absent → tier default |
| `gemaal.io/keep-until` | absolute timestamp; overrides TTL until it passes |
| `gemaal.io/execution-id` | the test run that last touched this tenant |

The label domain defaults to `gemaal.io` and is configurable
(`labelDomain`) — a deployment may brand its own.

Because state lives on the resources, the loop is **level-triggered**:
every tick re-derives the world from what exists. Nothing survives a
restart because nothing needs to — there is no state but the cluster
(and, for the pulumi family, the stack backend).

For a ring, the ledger is read off each release's NEWEST release
Secret and merged per label in ring order: the app release's stamp wins
over the infra release's, and the infra release's over the database
release's — one deterministic rule. A ledger label that
refuses to parse HOLDS the tenant (never "assume it is old") and is
surfaced as a plan problem until somebody fixes the stamp.

### Checkout, Extend and the keep-until write

Checkout stamps `keep-until = now + duration`; Extend moves it forward
and never backwards (`max(current, now + duration)`); both are bounded
by server-side policy (`hold.default` / `hold.max`). The write itself
is a **label patch on the newest release Secret of every ring member**
(`kubectl label --overwrite`) — chosen over a helm-upgrade round-trip
as the mechanically simplest write: the watcher has neither charts nor
values, and any ring member surviving alone still carries the hold. A
later client-side `helm upgrade --labels` re-stamps the ledger and may
drop the hold — acceptable, because the upgrade itself is activity and
resets the TTL clock.

## Uniform TTL

**One mechanism: TTL from last activity, plus keep-until.** There is no
"standing installs are never swept" special case; tiers differ only in
numbers (an employee tier might default to end-of-day, a CI tier to
24 hours — values live in deployer configuration).

Rationale: re-installation is cheap and safe *by construction* (the
re-run semantics above), and idle standing installs are the dominant
cost of a shared test cluster — a fleet of untouched per-install
databases overnight dwarfs everything CI leaves behind. The human
override is explicit and bounded: `Checkout`/`Extend` stamp
`keep-until`, and the tenant lives exactly that much longer.

## The garbage contract

> A **tenant** expires when its TTL (from last activity) has passed and
> no `keep-until` holds it. An **artifact** is garbage iff its tenant no
> longer exists and the artifact is older than a grace period.

Consequences, in order of importance:

- a tenant someone is actively using is never touched — activity resets
  the clock, and Extend can always buy time;
- an expired tenant dies automatically: teardown removes the release,
  its artifacts become orphans, the sweep collects them after grace;
- execution-tagged objects in the sandbox organization are garbage
  purely by age — executions are short-lived by definition;
- "clean before every run" is explicitly **not** the contract: tests
  tolerate pre-existing data (execution-id filtering), cleanup runs
  behind, and a failed cleanup never blocks testing.

### Teardown ordering: rings

Installations commonly come as a ring of up to three releases: the
application (`<rel>`), its infrastructure dependencies (`<rel>-infra` —
queues, buckets-as-claims) and its database release (`<rel>-db` — a
database and its roles in a cluster the namespace shares, installed
from the platform's database chart). The suffix is the only source of
membership and order: a release name cannot be dropped by a later
`helm upgrade`, a label can. Teardown is **ring aware**: `<rel>` is
uninstalled first, then `<rel>-infra`, then `<rel>-db`, so an
application never outlives the infrastructure it is connected to
mid-drain and nothing still connects when the database goes. A member
that fails to uninstall **stops** the members after it: an application
that did not go may still be connected, so its infrastructure and its
database stay until a later tick, or a person, gets it out.

### The CloudNativePG orphan sweep

`helm uninstall` of a `<rel>-db` release removes its Database and
DatabaseRole objects with it. What an interrupted or failed teardown
leaves behind is collected by an orphan sweep (`allowList.cnpg`, off by
default), with rails of its own:

- only in tier-selected namespaces, like every sweep;
- only objects whose `meta.helm.sh/release-name` annotation names an
  **ephemeral** database release: `<component>-ci-<digits>-db` or
  `<component>-emp-<5 letters>-db`. An object without the annotation,
  or one a primary or preview lane owns, is reported and never touched,
  whatever its age — and authorization re-checks the same grammar;
- only once the owning tenant has no release left and the object is
  older than the grace period; an object already being deleted is the
  operator's to finish;
- the Database goes before its roles (PostgreSQL refuses to drop a role
  that owns a database), a failed Database keeps its roles, and an
  object whose reclaim policy is not `delete` is patched to `delete`
  first, so PostgreSQL drops the database or role too instead of
  leaving it in the shared cluster.

## Driver families

### Tenancy drivers

A tenancy driver knows how to enumerate and dismantle one kind of
installation. The contract is three verbs, spoken over internal
ConnectRPC:

```
ListTenants()            → the tenants this driver sees, with ledger state
Describe(tenant)         → detail for one tenant
Teardown(tenant)         → dismantle it (ring aware where applicable)
```

- **helm** — in-core: watches release Secrets in tier-labeled
  namespaces, uninstalls by running the `helm` binary (the service links
  neither client-go nor the Helm SDK, so it sees exactly what an
  operator running the same command sees).
- **pulumi** — a separate workload with its own (sandbox-scoped)
  credentials: `pulumi destroy` via the automation API replays backend
  state, so no program source is needed. Isolated because its
  credential shape and blast radius differ from the in-cluster helm
  driver's.

The family is open: any system where an installation has an enumerable
identity and a destructor can become a driver.

### Identity drivers

Identity answers "which tenant is *mine*?" and splits deliberately in
two:

- **Client-side evidence drivers** extract an **email** from the
  environment, nothing more: `kubectl` (the authenticated username from
  `kubectl auth whoami`), `aws` (the SSO role session name), `env` (an
  explicit variable — always wins; what CI sets). The drivers chain
  with clear precedence: env, then kubectl, then aws; the first email
  wins, a driver with nothing to say is skipped with a recorded reason,
  and a *broken* driver (or a malformed explicit override) stops the
  chain instead of handing the answer to the next one.
- **The service is the resolution authority**: `Resolve(email) → slug,
  namespace`. Its mapping is rendered from the same personnel source
  that feeds cluster RBAC, so there is exactly one place where "who is
  this" is decided — clients present evidence, they never carry the
  mapping.

Until a deployment runs the service, the resolver interface is the seam
two stand-ins plug into, in override order:

1. **A committed email→slug map** (the `gemaal.yaml` identity section) —
   the same rendered mapping, checked in, for repos that accept carrying
   a copy of it.
2. **The kubectl-groups resolver — the sanctioned INTERIM for repos that
   commit no people data.** Stateless: it asks the cluster itself
   (`kubectl auth whoami -o json`) and reads the slug out of the
   caller's own prefixed token group (`emp:{slug}`; the prefix is
   configurable). The group claim is rendered from the same personnel
   source the service will read, so the answer is the authority's — just
   fetched through the caller's own token instead of an RPC. CI never
   reaches it: `GEMAAL_NAMESPACE` wins the namespace ladder outright.

The service's Resolve RPC stays the end state; when it ships, the RPC
client replaces these rungs behind the same interface — a staged
retirement, callers untouched.

## The client side

The library and CLI are the half of the contract that *creates* what
the service watches. Three rules keep the two halves honest:

**One resolution path.** Tests, `gemaalctl whoami` and
`gemaalctl install` resolve the tenant through the same ladders, so
their answers cannot drift:

```
namespace: explicit option → GEMAAL_NAMESPACE →
           identity chain → email → slug → personal-namespace template
release:   explicit option → GEMAAL_RELEASE →
           CI (r{run}-a{attempt}) → the application name
```

In lane mode (opt-in, see *Lanes* above) the same ladders gain a lane
rung — `GEMAAL_LANE` → CI (`ci-{run id}`) → identity (`emp-{slug}`) —
and become:

```
lane:      explicit option → GEMAAL_LANE → ci-{GITHUB_RUN_ID} →
           identity chain → email → slug → emp-{slug}
namespace: explicit option → GEMAAL_NAMESPACE →
           testNamespace (every lane) → the personal ladder above
release:   explicit option → GEMAAL_RELEASE → {app}-{lane}
```

Both halves are bounds-asserted at resolution time (63 characters and
RFC1123 shape for the namespace, Helm's 53 for the release — including
the derived `<release>-infra` companion). The resolved pair is
re-exported as `GEMAAL_NAMESPACE` / `GEMAAL_RELEASE` /
`GEMAAL_KUBECONTEXT` — the variables are bidirectional: read as
overrides, always written back with the resolved values.

**Standing tenants only.** The harness itself creates and deletes
NOTHING — no namespace lifecycle. A test run resolves its standing
tenant, runs inside it, and leaves; re-runs are the normal case
(execution-id filtering, tolerant assertions), and draining what nobody
uses anymore is the service's job, not the test's. The predecessor's
ephemeral create-run-destroy mode was deliberately not carried over.
(A suite MAY declare its own teardown hooks over its own releases — the
sanctioned interim until a deployment runs the service's TTL
housekeeping, at which point leaving the pair standing becomes the
default and the hooks retire.)

**A suite is phases around `m.Run()`.** Real integration suites do not
just resolve and run: they build artifacts, install them, wait for
rollouts and resolve service URLs first — and tear their releases down
after. The library owns that bracket (`harness.Run` over a `Suite`:
`Build` → `Deploy` → `Setup` → tests → `Teardown`) together with the
operator's `GEMAAL_TEST_*` skip contract: `SKIP_BUILD` reuses the
artifacts lying around, `SKIP_DEPLOY` reuses the standing releases as
installed (and implies `SKIP_BUILD`), `SKIP_DESTROY`/`KEEP` keep the
releases afterwards. `Setup` is never skipped — a reused install still
has to be ready. The flags parse strictly: a set-but-unparseable value
refuses the run rather than, say, misreading "keep" and destroying what
it was told to preserve. Teardown registers before anything installs
(partial installs are torn down too), runs under its own context (a
canceled run still cleans up), and its failures are reported without
overriding the test verdict — what a failed teardown leaves behind is a
standing tenant, which is exactly what the pump exists to drain.

**Installs stamp the ledger.** The install helpers run
`helm upgrade --install` client-side (helm ≥ 3.13, for `--labels` on
the release Secret), stamping `ttl` / `keep-until` / `execution-id`
under the configured label domain, installing rings in order
(`<release>-db` first, then `<release>-infra`, then `<release>`) and
uninstalling in reverse, stopping at the first failure. The database
release takes its own values, never the application's. Per-cluster
values from the committed `gemaal.yaml` ride along as `.Values.gemaal`,
opaque to the tooling — organization semantics live in the charts.

Charts reading `.Values.gemaal` is a **consumer-side migration**, not
something the tooling can force: a chart whose values contract predates
gemaal keeps it, and the suite maps the cluster values onto that
contract by hand (an early adopter does exactly this today — accepted
for now). The client-side tier helper
(`TierForNamespace`: `emp-` → employee, `ci-` → ci, else unknown; in a
shared `-test` namespace `harness.Tier` reads the lane instead)
exists for the same reason — it is the one rule such mapping code kept
re-implementing. It is a client convenience only: on the service side
the tier LABEL stays the machine selector, never the name prefix.

## Safety rails

The janitor half of gemaal deletes things for a living, so its reach is
bounded structurally, not by care:

1. **Allow-listed roots, not patterns.** The configuration names the
   only places sweeps may touch: tier-labeled namespaces, specific
   buckets, specific parameter-store roots. Nothing outside the list is
   reachable by any code path — there is no regex whose false positive
   could wander into production.
2. **`/secrets/**` is refused**, structurally and unconditionally. The
   secrets tree has a different writer and a different lifecycle; it is
   not gemaal's to manage, ever.
3. **Non-test-shaped configuration refuses to load.** Parameter-store
   roots must live under the test root (`/test/` by convention). A
   configuration that points the sweeper at something that does not
   look like a test estate is a deployment error, and the service says
   so instead of starting.
4. **Dry-run is the default.** A fresh deployment plans and reports;
   executing deletions is a deliberate configuration flip. (The
   expected rollout is shadow mode first: run Plan alongside whatever
   cleanup exists today, compare, then enable.)
5. **Structured deletion records.** Every destructive action emits a
   record — what, why (which rule, which numbers), when, by which
   execution of the loop — so the history of the pump is auditable
   after the fact.

## API surface

`proto/gemaal/v1` — one ConnectRPC service, six RPCs:

| RPC | Face | What it does |
|---|---|---|
| `Plan` | janitor | compute, without side effects, what housekeeping would do now (each action carries the rule that fired and a human-readable reason) |
| `ListTenants` | console | enumerate watched tenants with ledger state and pending actions |
| `Checkout` | tenant lifetime | claim a tenant slot for the caller, stamping `keep-until` |
| `Extend` | tenant lifetime | push a tenant's `keep-until` forward |
| `Sweep` | janitor | execute the current plan (subject to the server's dry-run setting) |
| `Resolve` | identity | map an email to its slug and namespace |

Mutating RPCs are authenticated by the deployment, in two lanes with a
clear precedence: a TokenReview against the cluster's own API
authenticates workload tokens (the API server, not gemaal, says what a
token means); anything the cluster does not recognize is read as the
gateway-forwarded OIDC JWT (the gateway ran the login and validated the
signature against the issuer's JWKS before the request arrived). A
FAILING TokenReview fails closed rather than downgrading to the weaker
parse.

Authorization is small and structural: Checkout/Extend require the
caller to OWN the target namespace — an `emp:{slug}` group (prefix
configurable) or a resolved email that renders to it through the
personal-namespace template — or an admin group; Sweep is admin-only;
no admin groups configured means nobody sweeps. Reads (Plan,
ListTenants, Resolve) carry no app-side authentication — the gateway
and the network policy bound who reaches them at all.

Every sweep — loop tick or RPC — leaves a structured record (per-action
rule, reason, outcome), logged durably and kept in a bounded in-memory
history for the console. The server's dry-run setting wins over the
request: a shadow-mode server reports and deletes nothing, whatever a
caller asks.

The API is small on purpose: install is not here, because installing is
not gemaal's job.
