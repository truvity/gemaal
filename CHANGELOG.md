# Changelog

One heading per release; full detail lives in the [release
notes](https://github.com/truvity/gemaal/releases) and the git history.

## v0.31.1

- Dependency updates.

## v0.31.0

**Added:**

- **Per-release values for `gemaalctl install` and `up`:** `--infra-values` and
  `--infra-set` reach only the `<release>-infra` release, `--app-values` and
  `--app-set` only the application release. `--values`/`-f` and `--set` stay
  shared (both releases) and `--db-values`/`--db-set` stay database-only, so
  existing invocations are unchanged. Each release gets the gemaal.yaml cluster
  values, the shared `--values`, its own `--values`, the shared `--set`, then
  its own `--set`. `--infra-values`/`--infra-set` without `--infra-chart` are
  refused, naming the flag. For charts whose infra schema refuses the app's
  keys, or where one key means different things in the two charts.
- **`--version` and `--infra-version` for `gemaalctl install` and `up`:**
  `--version` sets the application chart's version (helm `--version`, needed
  for an OCI chart reference) and `--infra-version` the infra chart's,
  defaulting to `--version` since one product usually versions both together.
  `--db-version` is unchanged. With neither set, helm gets no `--version`.
- **`app:` key in gemaal.yaml:** the default for `--app` when neither the flag
  nor `GEMAAL_APP` is set (precedence: `--app`, `GEMAAL_APP`, then gemaal.yaml).
  It is checked with the same name grammar as `--app` when the file loads.
- **`{lane}`, `{release}` and `{namespace}` in `--set` values** of
  `gemaalctl install` and `up` (`--set`, `--infra-set`, `--app-set`,
  `--db-set`): exactly these three tokens expand, in the value only (after the
  first `=`), to the resolved lane, application release (`<app>-<lane>`) and
  namespace. Every other brace passes as helm reads it, so helm list literals
  such as `--set a={DER}` and `--set a={a,b}` work unchanged, and `{cluster}`
  is not a placeholder. `{lane}` outside lane mode is an error naming the
  flag. Values files are not touched.
- **`--timeout` for `gemaalctl install`, `up`, `uninstall` and `decommission`**
  (a Go duration, env `GEMAAL_TIMEOUT`): bounds each helm `--wait`, one value
  for every release of the ring and for the removal of `up --fresh`. Unset or
  `0` keeps the 10m default, so the helm arguments are unchanged; a negative
  value is refused before any helm call.

## v0.30.0

**Added:**

- **`gemaalctl up`, `status` and `url`** for lanes. `up` is `install` for a lane
  that may already be there (a slept lane is woken, a running one upgraded);
  `up --fresh` uninstalls the lane's releases first and installs from empty,
  the form for a CI run. `status` prints the lane's state (awake, asleep
  or held) and, from the service's ListTenants, its age, TTL left and hold-until.
  `url` prints `https://<lane>.<installs domain>`, the domain from
  `--installs-domain`, `installsDomain` in gemaal.yaml, or the `gemaal-lanes`
  ConfigMap the installation publishes in its test namespace. All three need
  lane mode; `install` is unchanged.
- **`gemaalctl open`** opens a lane in a browser behind its gate. A loopback proxy
  (`127.0.0.1`) adds the gate token header to each request it forwards to the lane
  host; the token comes from `--token-command`, `--token-stdin` or
  `GEMAAL_GATE_TOKEN` (its issuer and audience are checked against the installation's gate file) and stays in memory: never written to a file, a URL, a
  query string or a log. New package `pkg/gateproxy`.

**Changed:**

- **One tenant per lane in a by-lane tier.** In a tier with `byLane: true` the
  tenant is the lane, not each release: every release the lane grammar
  attributes to the lane (applications, `-infra`, and every `-db`, including a
  second database release `<slot>-<lane>-db`) shares one age, TTL, hold and
  claim, so no member expires while the lane is in use. A release named exactly
  the bare lane is left unattributed and never deleted. Tiers without `byLane`
  are unchanged.
- **`uninstall` and `up --fresh` act on the whole lane** in lane mode: every
  application release, then every `-infra`, then every `-db` last, stopping at
  the first failure and naming what was kept. Releases the grammar does not
  attribute to the lane are never touched. Outside lane mode `uninstall` keeps
  the ring behaviour.

**Known gap:**

- `gemaalctl extend` and `checkout` still send no credentials, and the
  service refuses both for an unauthenticated caller. Until they do, hold an
  awake lane with `wake --hold` and an idle one with `sleep --hold`.

## v0.29.0

**Added:**

- **CNPG probe-stall mitigation in the harness** (opt-in, off by default). On EKS Auto Mode a
  pg instance pod on a freshly booted node can be 1/1 Running yet
  unreachable from the CNPG operator (stale network-policy attach on a new
  node), which stalls every
  `helm --wait` behind it. With `GEMAAL_CNPG_PROBE_STALL_RECREATE=true` (or
  `Cluster.CNPGProbeStall.Recreate`), `Cluster.Install` watches the
  namespace's CNPG Clusters while helm waits: when `.status.phase` is
  `Instance Status Extraction Error: ...` continuously for 3m
  (`GEMAAL_CNPG_PROBE_STALL_AFTER` / `CNPGProbeStall.After`, floor 1m; a
  failed poll or any gap restarts the window), it deletes the primary pod
  the status names, once (claimed before the attempt, with a uid
  precondition, never retried), and logs
  `cnpg_probe_stall_pod_recreated` (namespace, cluster, pod, node, elapsed).
  A second stall fails the install with a `CNPGProbeStallError` naming the
  node and deletes nothing. It acts only in `ci-*` and `emp-*` namespaces
  (`TierForNamespace`), or in a per-install `*-test` namespace when the
  release being installed ends in a lane of the one lane grammar
  (`pkg/lane`: `-ci-<run id>` or `-emp-<slug>`), never elsewhere; and only
  on that install's own Clusters (rendered by `<release>`,
  `<release>-infra` or `<release>-db`, or named `<lane>-pg` or
  `<release>-pg` when no release is stamped, and carrying no other lane's
  `execution-id`), never another lane's in a shared `-test` namespace.
- `ExecRunner` now stops a cancelled command with SIGTERM (its process
  group when stdin is not a terminal) and waits 30s before killing it, so a
  cancelled `helm --wait` can release its lock.
- Chart: optional `rbac.cnpgProbeStall` (off by default): a ClusterRole with
  get/list on `clusters.postgresql.cnpg.io` and get/list/delete on pods,
  bound by one RoleBinding per listed `ci-*`/`emp-*`/`*-test` namespace to the CI
  runner's identity. Nothing is added to the watch or sweep roles.
- **Engine: lane tiers and sleep-aware age.** `tiers.<t>.byLane: true` (off
  by default; refused together with `ttl`) gives each tenant of a shared
  installation namespace the TTL of its lane's tier; a tenant with no lane
  is reported as unattributed and never deleted. Age is now
  `now - max(helm last-updated, last-activity)`: wake and sleep stamp the
  `gemaal.io/last-activity` annotation. A sleep hold is capped at
  `hold.max` past that stamp (past helm updated when it has none, in a
  by-lane namespace only). Mixed gemaalctl versions may shorten a hold.

## v0.28.0

- **Feature: lanes (opt-in, off by default).** One namespace per
  installation, `<vendor>-<project>-<customer>-test`, shared by every
  **lane**: `emp-<slug>` for a person, `ci-<GITHUB_RUN_ID>` for CI (no
  attempt suffix, so a re-run reuses its lane). Releases are derived from
  the lane: `<app>-<lane>`, `<app>-<lane>-infra`, `<app>-<lane>-db`, and
  every release of the lane is stamped `gemaal.io/execution-id=<lane>`.
  Switches: `lanes: true` and `testNamespace:` in gemaal.yaml (the
  namespace must end in `-test`), `GEMAAL_LANES`, `GEMAAL_LANE`,
  `GEMAAL_TEST_NAMESPACE`, and `--lanes`, `--lane`, `--test-namespace` on
  every tenant command of `gemaalctl`; `lanes` alone keeps today's
  namespaces with lane-derived release names. A repository that sets
  nothing resolves exactly as before. In lane mode an explicit release or
  namespace that is not the lane's is refused (`GEMAAL_LANES_OVERRIDE=true`
  keeps one on purpose, with a warning), a lane is at most 39 characters
  and an employee slug may not end in `-db` or `-infra`, and a held claim
  never allocates `<release>-2`. `gemaalctl whoami` prints where each
  value came from. The deployed engine is unchanged: its sweeps still
  attribute only `emp-` plus five lowercase letters and `ci-<digits>`, so
  other lane names work but are not swept yet.
- **Feature: `gemaalctl sleep` and `gemaalctl wake`** for an employee lane
  (lane mode required; a CI lane refuses). Sleep stamps a keep-until hold
  on the newest release Secret of every release of the lane (`--hold`,
  7 days by default, at most 7 days, never shortening a longer hold, and
  `--hold 0` is an error), then scales the lane's Deployments and
  StatefulSets to zero (the replicas are recorded in
  `gemaal.io/replicas-before-sleep`) and hibernates its CloudNativePG
  Clusters once every workload is down. Nothing is deleted. Sleep refuses,
  changing nothing, when the lane has workloads but no release Secret to
  carry the hold. Wake removes the hibernation, waits for the database to be
  Ready (5 minutes by default) before it restores any replicas, and replaces
  sleep's hold with a grace (`--hold`, 14 hours by default, `0` clears); it
  keeps a person's longer hold that sleep had extended, and refuses before
  it touches anything when CNPG discovery or listing fails for any reason
  but the API being absent. A lane install (and `harness.Suite`) wakes a
  slept lane first and ends the sleep hold afterwards. The role that runs
  them needs `get`, `list` and `patch` on the release Secrets of the
  namespace and on CNPG Clusters, and `patch` on deployments, statefulsets
  and their `scale` subresources; see docs/reference.md.
- `harness`: `Tenant.ExecutionID` and `Tenant.Lane` reach the deploy
  helpers (`DeployPair`, `DeployInfra`, `DeployApp`), and Helm 4 installs of
  an employee lane in a `-test` namespace pass `--server-side=true
  --force-conflicts`. New public API: `harness.ResolveLane`, `ReleaseName`,
  `Cluster.SleepLane` / `WakeLane`, among others (docs/design.md).
- CI: a `Kind` workflow runs the real-cluster harness tests on a hosted kind
  cluster against Helm 3 and Helm 4 (`just test-kind`).
- `github.com/truvity/sluis` bumped to v1.90.0. The Auto Release workflow
  moves to ci-workflows v7.3.1 and every patch now goes through a release PR
  (`changelog-heading: always`).

## v0.27.0

- **Feature: the database release joins the ring.** `<release>-db` (a
  database and its roles from the platform's database chart) is a member
  of the same tenant as `<release>` and `<release>-infra`: one TTL across
  all three, one ledger merged in ring order, one keep-until. Teardown
  goes app, then `-infra`, then `-db`, and **stops at the first failed
  member** — the service, `Decommission`, and `gemaalctl uninstall` /
  `decommission` alike (before, the infra uninstall ran even after the
  app's failed). `gemaalctl install --db-chart` (with `--db-values`,
  `--db-set`, `--db-version`) installs `<release>-db` first, with its own
  values.
- **Feature: the CloudNativePG orphan sweep** (`allowList.cnpg`, off by
  default). Database and DatabaseRole objects in tier-selected namespaces
  whose helm release annotation names an ephemeral database release
  (`<component>-ci-<digits>-db`, `<component>-emp-<5 letters>-db`) that no
  longer exists are deleted once past the grace, the Database before its
  roles, with the reclaim policy patched to `delete` first. Anything else
  is reported, never touched. The chart's watch role can now get and list
  `databases` and `databaseroles` (postgresql.cnpg.io); deleting stays
  the sweep role's.

## v0.26.7

- Dependency updates.

## v0.26.6

- Dependency updates.

## v0.26.5

- Dependency updates.

## v0.26.4

- Dependency updates.

## v0.26.3

- Dependency updates.

## v0.26.2

- `deploy/pulumi/testtier` (new Go module, `github.com/truvity/gemaal/deploy/pulumi/testtier`): the AWS side of a test tier as Pulumi. The namespace-confined tenant identities for the shared test bucket and the shared SDK test key (`DeployTenantS3`, `DeployTenantKMS`), the SDK test key and its grants (`DeploySDKTestKey`, `SDKTestStatements`, `DeploySDKAssumeTarget`), and the sweep identity gemaal runs with (`DeploySweepIdentity`). Account, region, bucket, tenant namespace patterns and the immutable policy descriptions are inputs; `Estate.Options` is the hook an existing estate uses to keep its aliases and URNs. Additive, nothing existing changes; versioned by its own `deploy/pulumi/testtier/vX.Y.Z` tags.

## v0.26.1

- Dependency updates.

## v0.26.0

- **Behaviour change:** `snapshot` builds (`dockers_v2` images and `kos`) no longer attest an SBOM by default; only release-stable does. An entry that sets `sbom` explicitly (other than `none`) still gets one in a snapshot. `sbom: none` disables it everywhere.
- `pkg/pipeline`: the SBOM scanner image of the stable `dockers_v2` builds is configurable. `GEMAAL_SBOM_GENERATOR` (or `sbomGenerator` in the pipeline config; the env wins) makes each build pass `--attest type=sbom,generator=<image>` instead of `--sbom=true`, so the scanner (`docker/buildkit-syft-scanner`) can come from a pull-through cache instead of Docker Hub. Unset keeps `--sbom=true`.

## v0.25.2

- Dependency updates.

## v0.25.1

- **Breaking:** `config.tierLabel` is required and no longer defaults to an
  organisation-specific label. The chart schema refuses an empty or malformed
  key, `pkg/config` drops `DefaultTierLabel`, and the service refuses to start
  without one. Set it explicitly before upgrading; see
  [docs/adoption.md](docs/adoption.md#upgrading-to-a-release-with-a-required-tier-label).

## v0.25.0

- **Breaking for callers of `pkg/config`:** the AWS region is required and no longer defaults to `eu-central-1`.
- Leak hygiene: real account IDs and private repository names removed from examples and comments; `hack/leak-canary.sh` runs in `just check`.
- README rewritten in the component contract's heading order with `Consumers` and `Neighbours`; stale claims about image and chart publishing and the console's proxy removed; `docs/` gains adoption, doctrine, reference and safety pages; CHANGELOG per tag.
- `github.com/truvity/access-roster` bumped to v1.39.1.

## v0.24.3
- `(*Cluster).WaitForDeploymentsAtVersion`: `WaitForDeployments`
  (`kubectl rollout status`) proves a Deployment finished rolling out, but
  not WHICH generation — called before a controller has pushed the new
  spec at all, it sees the OLD generation already fully rolled out and
  returns immediately. A test-chart Job a GitOps controller applies while
  the app release's own rollout is still catching up hits exactly this: the
  e2e suite's readiness wait passed against the PREVIOUS version's pods.
  The new call polls each Deployment's own JSON — the same fields
  `kubectl rollout status` reads — until its pod template carries a given
  `versionLabel=want` AND that generation is fully, availably rolled out;
  a stuck rollout's error names the Deployment and the one condition still
  unmet.

## v0.24.2
- Dependency bumps only: `truvity/ci-workflows` to v3.12.2 (via v3.7.1,
  v3.9.0) and non-major Go modules.

## v0.24.1
- `(*Cluster).ReleaseDeployments` (and `WaitForDeployments`, which is
  built on it) now also recognizes a Deployment by its
  `app.kubernetes.io/instance` label, falling back to it whenever the
  `meta.helm.sh/release-name` annotation is absent. A release a GitOps
  controller renders with `helm template` and applies directly — never
  running `helm install/upgrade` — carries the standard chart label but
  none of helm's own release annotations, so the harness previously
  found no Deployments to wait on. The annotation still wins when both
  are present.

## v0.24.0
- The harness gains a kind tier, for public repos that run the same e2e
  suites against a disposable [kind](https://kind.sigs.k8s.io/) cluster
  instead of the shared one: `harness.DetectTier` (`GEMAAL_TIER=kind`,
  or a `kind-*` kube context) is a different axis from
  `TierForNamespace`'s namespace-name convention, and it is what
  `(*Cluster).ServiceURL` now checks — on kind, where no service-CIDR
  route exists, it opens a `kubectl port-forward` straight to the
  Service's Pod and returns a local URL instead of dialing the
  ClusterIP directly, with the same call site as every other tier.
  `harness.DeployApp` installs ring3 alone, mirroring `DeployInfra`'s
  ring2-alone counterpart, for kind's fixture-replaces-ring2 lane.

## v0.23.1
- The ko image name follows KO'S precedence, which is
  `preserve_import_paths`, then `base_import_paths`, then `bare` — not
  the order the fields appear in. Every config in this estate sets
  `bare: true` AND `base_import_paths: true` on the same entry, and ko
  resolves that to `base_import_paths`. 0.23.0 read `bare` first and
  named the image after the repository's PARENT, which a registry
  answers with 403 Forbidden when the release role may push to one
  child path and not to the parent. Exactly one naming flag is passed
  now, so the name computed here is not a guess about which one ko
  would pick.

## v0.23.0
- goreleaser-pro leaves the pipeline. The dev loop ran `goreleaser
  release --nightly`, which is Pro-only and bought two things: a build
  from a dirty tree, now `--skip=validate` on the OSS build, and a ko
  publish. `--snapshot` implies `--skip=publish`, so goreleaser builds
  the ko images and pushes nothing — `publishKoImages` is the push, in
  the same shape `publishImages` already gives the `dockers_v2` images,
  and `commands.ko` is the new tool (default `ko`). A consumer must
  therefore carry `ko` in its toolchain, and may drop goreleaser-pro and
  its licence.

## v0.22.8
- The web console moves off the (retired) access-proxy pattern onto
  Envoy Gateway's own OIDC filter: sign-out now targets the gateway's
  `/oauth2/logout` (the client row's proxy prefix plus `/logout`)
  instead of oauth2-proxy's `/oauth2/sign_out`, and sign-in works by
  loading the console itself — the gateway's OIDC filter gates every
  request, so there is no `/oauth2/start`-shaped endpoint to call;
  loading `/` is what triggers the redirect to the issuer when there is
  no session.
- Dependency bumps: `github.com/truvity/access-roster` to v1.17.0 (via
  v1.16.0, v1.16.3) and devbox packages.

## v0.22.7
- Dependency bump only: `github.com/truvity/access-roster` to v1.15.0.

## v0.22.6
- Pins every reusable-workflow call at `truvity/ci-workflows` v3.0.1;
  v3.0.0 removed three reusable workflows this repository does not call,
  so the bump is a pin change only. Plus non-major dependency bumps,
  including `access-roster` to v1.10.0.

## v0.22.5
- Dependency renovation and toolchain parity move to the organisation's
  shared `ci-caller` repository, which now runs them for every enrolled
  repository from one place; this repository's own renovate config and
  `devbox.json` are unchanged, only where the jobs run. Plus a
  dependency bump: `access-roster` to v1.8.0.

## v0.22.4
- `authz.userinfoURL` is removed from the config schema. v0.22.3
  accepted and ignored it for one release so deployed values kept
  starting while they moved to `authz.issuerURL`/`audience`; once every
  deployment had moved, the strict config went back to refusing it like
  any unknown key.

## v0.22.3
- People's tokens are now verified against access-issuer's signing keys
  and audience, using access-roster's own identity package, instead of
  being read off the gateway-forwarded JWT unchecked. TokenReview still
  answers first for workload callers; a token neither authority vouches
  for is refused, with no unverified fallback. `authz.issuerURL` and
  `authz.audience` configure the issuer — without an issuer only
  TokenReview callers authenticate, and an issuer without an audience
  refuses to start. The Zitadel-era userinfo enrichment goes; the
  console renders access-roster's own `UserBadge` component.

## v0.22.2
- Two fixes to the pipeline's digest-pinning, back to back: reading the
  post-push manifest digest as JSON instead of a `--format` template
  (the bare template stopped working the moment a build carried SBOM or
  provenance attestations, since the tag then resolves to an OCI image
  INDEX rather than a single manifest); then, as a more robust
  follow-up, hashing the raw manifest bytes `imagetools inspect --raw`
  returns instead of trusting any of buildx's own digest reporting —
  one path for a single manifest and an attestation-carrying index
  alike, verifiable against the registry.

## v0.22.1
- The harness can install ring 2 (the infra chart) alone, for a suite
  that needs a real database and none of the daemons — `InfraChartTgz`
  and `DeployInfra` sit beside `ChartTgzs`/`DeployPair` rather than a
  flag on them, since a missing app chart is an error for the pair but
  the normal state for the infra-only lane.
- The pipeline's provenance gate now records CI's own provenance
  (repository, run, attempt, runner, ref) when it detects it is running
  on GitHub Actions, instead of printing the laptop break-glass warning
  unconditionally on every stable release.

## v0.22.0
- `dockers_v2` images are pushed by digest and tagged once: one `docker
  buildx build --push` per platform, exported by digest (never a tag
  write), then one `imagetools create` per image writes the manifest
  list under the tags as the only, last, tag write. This is what lets
  the pipeline run against immutable registries with multi-node
  (multi-architecture) builders, where the old one-buildx-build-per-image
  shape wrote the same tag twice and the second write was refused.
- Build-context symlinks are copied as symlinks rather than followed —
  following them broke the first multi-node build whose context held a
  node_modules symlink a plain file copy cannot open, and following
  would have duplicated megabytes of a workspace's own linked packages
  besides.

## Earlier releases

v0.0.1 through v0.21.0 (41 releases) covered: the G1 scaffold (proto
surface, service and CLI skeletons, the tenancy design doc); G2
(identity evidence drivers, the `gemaal.yaml` config, the standing-tenant
harness, `gemaalctl whoami`/`install`/`uninstall`); the harness's
`Suite`-phased `Run(m)` and `GEMAAL_TEST_*` skip contract; G3 (the
housekeeping engine, the six RPCs, TokenReview auth, the web console, the
`charts/gemaal` chart, shadow mode by default); the SSM and S3 sweeps
going live behind their allow-list and test-shape tripwires; the
artifact pipeline's snapshot/push-preview/release-stable flows, ported
from an internal consumer repo's release scripts; and G4's first image
and chart publishing. This section is a summary, not a per-tag record —
see the [release
notes](https://github.com/truvity/gemaal/releases?q=&expanded=true) for
any tag in this range.
