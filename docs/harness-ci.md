# Running a harness suite in CI

What `pkg/harness` deliberately does NOT decide for you, learned the
expensive way by its first adopters' own CI suites — see their
Integration workflows for living reference. The library brackets
Build → Deploy → Setup → tests → Teardown; everything below is the
caller's side of the contract.

## One identity per phase

The Build phase and the test phase want DIFFERENT credentials, and
running them under one identity fails in ways that point everywhere but
here:

| phase | needs | identity |
|---|---|---|
| Build (`pipeline snapshot`) | ECR push, CodeArtifact read, go-build-cache **write** | the runner pool's ambient pod identity |
| suite (`go test`) | the project's test resources (S3/KMS/...) | the test profile (`devel-test`, through access-issuer) |

The test profile deliberately holds none of the pool's infrastructure
grants ("infrastructure is the pool's business" — gitops managed
policies). Symptoms of getting this wrong, as observed:

- go-build-cache writes fail in batches (`put_s3_error` in the
  GOCACHE_METRICS lines) for every `go` invocation under the test
  profile, while invocations before the profile export succeed — the
  cache silently never warms;
- an in-container `yarn install` dies on registry auth minutes into a
  build, forty log lines from the missing token.

So: **run the Build in its own workflow step** under the ambient
identity, with `GEMAAL_AWS_AMBIENT=1` (drops the config's committed
profiles) — then run the suite with `GEMAAL_TEST_SKIP_BUILD=1`,
reusing `dist/`. The suite step exports its test profile without
poisoning the build.

## The teardown guarantee is yours, not the library's

`Suite.Teardown` runs after `m.Run()` returns. A TestMain body that
calls `os.Exit` on failure — a shared internal `main`-wrapping helper
one adopter's suites use does exactly this — skips it **by
construction**. Locally that is the standing-tenant model
working as intended (a kept pair is upgraded in place by the next run).
In CI it is a leak: pair per red run, CNPG cluster included.

The pattern: a shell `trap` in the recipe that `helm uninstall
--ignore-not-found`s both releases on EXIT. Idempotent against the
harness's own teardown on the green path, and it still runs when the
suite exits early. A SIGKILLed job (cancellation) skips even the trap —
pair a stale-release sweep with it (age-gated, matching only your
per-run release names).

## Release-derived chart values are the caller's duty

`DeployPair` passes your `Set` values verbatim. Anything a chart
derives from the release name — CNPG cluster names, Services, secret
names — must be derived HERE from `tenant.Release`, because the chart's
defaults can only ever match one release name:

```go
"pg.clusterName=" + tenant.Release + "-pg",
```

A standing release named after the app masks the omission; the first
per-run CI release (`{app}-r{run}-a{attempt}`) finds it. A chart-side
guard that fails the render with the expected value in the message
(a `pg-guard.yaml`-shaped values assertion) turns that from a debugging
session into a one-line fix.

## The lease is a feature

Two suites claiming one tenant/release contend on the gemaal lease; the
loser prints who holds it and stops. Per-run release names in CI make
contention impossible; locally, a run within ~90s of an interrupted one
waits out the abandoned claim. Do not "fix" this with retries.

## A CNPG pod unreachable from the operator (opt-in)

On EKS Auto Mode a pg instance pod on a freshly booted node can be 1/1
Running yet unreachable from the CNPG operator (a stale network-policy
attach; the kernel runbook `docs/operations/netpol-stale-new-node.md`).
The operator then sets the Cluster's `.status.phase` to `Instance Status
Extraction Error: HTTP communication issue` and never leaves it, so
`helm --wait` runs out its budget. Deleting the pod fixes it.

`Cluster.Install` can do that once, for you. Turn it on in the runner
environment, not in code:

```
GEMAAL_CNPG_PROBE_STALL_RECREATE=true   # default off
GEMAAL_CNPG_PROBE_STALL_AFTER=3m        # how long the phase must hold, unbroken
```

(or `Cluster.CNPGProbeStall{Recreate, After}`). While helm waits, a stall
that holds for the whole window (floor 1m; a failed poll, a missing
Cluster or a long silence restarts it, as does every new `Install`)
deletes the primary pod the Cluster status names, with a uid precondition
(`kubectl delete --raw`, so a pod replaced in the meantime is refused),
once per `Cluster` value, and a failed delete attempt still counts as that
one, and logs
`cnpg_probe_stall_pod_recreated` with namespace, cluster, pod, node and
elapsed time. If the stall comes back, the install fails with a
`CNPGProbeStallError` naming the node; there is no second deletion.

It acts only in `ci-*` and `emp-*` namespaces (`TierForNamespace`), or in
a per-install `*-test` namespace when the release being installed ends in
a lane of the one lane grammar (`pkg/lane`: `-ci-<run id>` or
`-emp-<slug>`; the tier comes from the lane), and logs `cnpg_probe_stall_refused` anywhere else. A `-test`
namespace is shared by other lanes, so it acts only on the install's own
Clusters: those rendered by `<release>`, `<release>-infra` or
`<release>-db` (helm release annotation, else `app.kubernetes.io/instance`;
a Cluster such as `<release>-infra-pg` comes from the `-infra` release; a
Cluster with no release stamp counts only by its name, `<lane>-pg` or
`<release>-pg`, as the sleep code matches it) and not stamped with another lane's `gemaal.io/execution-id`. Another lane's
Cluster is never acted on, even stalled. The runner's identity needs
get/list on `clusters.postgresql.cnpg.io` and get/list/delete on pods in
those namespaces (the Role is namespace-wide: the install scoping above is
the harness's, not RBAC's); the chart's `rbac.cnpgProbeStall` renders exactly that.

