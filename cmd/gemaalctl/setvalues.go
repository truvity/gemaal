package main

// Placeholders in --set values: the exact tokens {lane}, {release} and
// {namespace} expand to the resolved tenant, so one invocation (or one CI
// recipe) names the lane's own database host or bucket without computing it
// in shell. Every other brace is left as it is, for helm to read.

import (
	"fmt"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/truvity/gemaal/pkg/harness"
)

// setFlags are the flags whose entries are expanded: every flag that is
// passed to helm as --set. Values files are never touched.
var setFlags = []string{"set", "infra-set", "app-set", "db-set"}

// installSets are the expanded --set entries of one install, per release.
type installSets struct {
	shared, infra, app, db []string
}

// expandInstallSets expands the three placeholder tokens in the value part of
// every --set, --infra-set, --app-set and --db-set entry from the resolved
// tenant. An entry without one of them is returned byte for byte.
func expandInstallSets(cmd *cli.Command, tenant harness.Tenant) (installSets, error) {
	expanded := make(map[string][]string, len(setFlags))

	for _, flag := range setFlags {
		for _, entry := range cmd.StringSlice(flag) {
			out, err := expandSetEntry(flag, entry, tenant)
			if err != nil {
				return installSets{}, err
			}

			expanded[flag] = append(expanded[flag], out)
		}
	}

	return installSets{
		shared: expanded["set"], infra: expanded["infra-set"], app: expanded["app-set"], db: expanded["db-set"],
	}, nil
}

// expandSetEntry expands the three exact tokens {lane}, {release} and
// {namespace} in the value of one key=value entry (after the first "="; the
// key is never touched). Every other brace passes as helm reads it: helm
// list literals such as {a,b} or {DER}, and anything else with a brace, are
// not placeholders. {lane} outside lane mode is an error that names the flag.
func expandSetEntry(flag, entry string, tenant harness.Tenant) (string, error) {
	key, value, ok := strings.Cut(entry, "=")
	if !ok || !strings.Contains(value, "{") {
		return entry, nil
	}

	if tenant.Lane == "" && strings.Contains(value, laneToken) {
		return "", fmt.Errorf("--%s %s: %s needs lane mode (lanes: true in gemaal.yaml, --lanes, or GEMAAL_LANES=true): there is no lane to name",
			flag, key, laneToken)
	}

	// One pass: an expansion is never scanned again.
	repl := strings.NewReplacer(laneToken, tenant.Lane, "{release}", tenant.Release, "{namespace}", tenant.Namespace)

	return key + "=" + repl.Replace(value), nil
}

const laneToken = "{lane}"
