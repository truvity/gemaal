# Development commands for gemaal

# Disable go.work (a parent workspace interferes with standalone module builds)
export GOWORK := "off"

# Format all Go files
fmt:
    golangci-lint fmt ./...

# Build (compile check)
build: fmt
    go build ./...

# Run unit tests
test:
    go test ./... -coverprofile=coverage.out
    # The Pulumi packages under deploy/pulumi are each their own Go module.
    for m in deploy/pulumi/*/; do (cd "$m" && test -z "$(gofmt -l .)" && go vet ./... && go test -count=1 ./...); done

# Run the real-kind integration tests (the harness tests that talk to an
# actual cluster, named *AgainstRealKind*). They SKIP when
# GEMAAL_TEST_KIND_KUBECONFIG is unset, which would let a CI job go green
# having proven nothing — so this recipe refuses to run without it, and
# fails if any matched test still reported SKIP. Needs a kind cluster,
# kubectl and helm on PATH; CI supplies them (.github/workflows/kind.yaml),
# never create the cluster from here.
test-kind:
    #!/usr/bin/env bash
    set -euo pipefail
    if [ -z "${GEMAAL_TEST_KIND_KUBECONFIG:-}" ]; then
        echo "ERROR: GEMAAL_TEST_KIND_KUBECONFIG is unset; the kind tests would skip, proving nothing" >&2
        exit 1
    fi
    out="$(mktemp)"
    trap 'rm -f "$out"' EXIT
    go test ./pkg/harness/... -run 'AgainstRealKind' -count=1 -v 2>&1 | tee "$out"
    if grep -q -e '--- SKIP' "$out"; then
        echo "ERROR: a real-kind test was skipped" >&2
        exit 1
    fi
    if ! grep -q -e '--- PASS' "$out"; then
        echo "ERROR: no real-kind test ran" >&2
        exit 1
    fi

# Run linters. `config verify` first: `run` accepts unknown top-level keys
# silently, so a settings block in the wrong place is otherwise invisible.
lint:
    golangci-lint config verify
    golangci-lint run ./...

# Run Go vulnerability check
vuln:
    govulncheck ./...

# Scan tracked files for committed particulars (account ids, ARNs, ECR
# hosts, internal hostnames, secret paths, tokens) — see the script.
leak-canary:
    ./hack/leak-canary.sh

# Regenerate gen/ from proto/ (buf + protoc-gen-go + protoc-gen-connect-go,
# all from devbox). Generated code is COMMITTED so the module is
# `go get`-able without buf installed.
generate:
    buf lint
    buf generate

# Run go mod tidy
tidy:
    go mod tidy

# Clean build artifacts
clean:
    rm -rf dist/ coverage.out

# Run all checks (build + test + lint)
# Render the chart with the shipped values plus a fully-featured set, and
# prove each matches its golden under tests/golden/gemaal/ (component
# contract C3 — a reviewer sees what a change did to the output, not just
# that it still rendered). Also proves every fixture under
# tests/invalid/gemaal/ is refused by the schema, not just one inline --set.
chart-lint:
    #!/usr/bin/env bash
    set -euo pipefail
    helm lint charts/gemaal --set config.tierLabel=example.com/tier
    diff -u tests/golden/gemaal/default.yaml <(helm template gemaal charts/gemaal \
        --set config.tierLabel=example.com/tier)
    diff -u tests/golden/gemaal/full.yaml <(helm template gemaal charts/gemaal \
        --set config.tierLabel=example.com/tier \
        --set confirm=true \
        --set rbac.sweep.enabled=true \
        --set exposure.enabled=true \
        --set exposure.hostname=gemaal.example.com)
    diff -u tests/golden/gemaal/probe-stall.yaml <(helm template gemaal charts/gemaal \
        --values tests/values/gemaal/probe-stall.yaml)
    # config.tierLabel has no default: the chart as shipped must not render.
    if helm template gemaal charts/gemaal >/dev/null 2>&1; then
        echo "ERROR: gemaal rendered without config.tierLabel" >&2
        exit 1
    fi
    for fixture in tests/invalid/gemaal/*; do
        if helm template gemaal charts/gemaal --values <(printf "config:\n  tierLabel: example.com/tier\n") --values "$fixture" >/dev/null 2>&1; then
            echo "ERROR: gemaal accepted $fixture — values.schema.json not enforced" >&2
            exit 1
        fi
    done

# Regenerate the golden renders under tests/golden/gemaal/ — review the diff.
golden:
    helm template gemaal charts/gemaal \
        --set config.tierLabel=example.com/tier >tests/golden/gemaal/default.yaml
    helm template gemaal charts/gemaal \
        --set config.tierLabel=example.com/tier \
        --set confirm=true \
        --set rbac.sweep.enabled=true \
        --set exposure.enabled=true \
        --set exposure.hostname=gemaal.example.com >tests/golden/gemaal/full.yaml
    helm template gemaal charts/gemaal \
        --values tests/values/gemaal/probe-stall.yaml >tests/golden/gemaal/probe-stall.yaml

check: build test lint chart-lint leak-canary

# Build a snapshot release locally (no push, no tag)
snapshot:
    goreleaser release --snapshot --clean

# Run the service locally against the example configuration
run:
    go run ./cmd/server --config config.example.yaml
