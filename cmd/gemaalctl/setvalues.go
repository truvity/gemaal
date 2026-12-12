package main

// Placeholders in --set values: {lane}, {release} and {namespace} expand to
// the resolved tenant, so one invocation (or one CI recipe) names the
// lane's own database host or bucket without computing it in shell.

import (
	"errors"
	"fmt"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/truvity/gemaal/pkg/harness"
)

// setFlags are the flags whose entries are expanded: every flag that is
// passed to helm as --set. Values files are never touched.
var setFlags = []string{"set", "infra-set", "app-set", "db-set"}

// setPlaceholders lists the placeholders, for error messages.
const setPlaceholders = "{lane}, {release}, {namespace}; write {{ for a literal {"

// installSets are the expanded --set entries of one install, per release.
type installSets struct {
	shared, infra, app, db []string
}

// expandInstallSets expands the placeholders in the value part of every
// --set, --infra-set, --app-set and --db-set entry from the resolved tenant.
// An entry without a placeholder is returned byte for byte.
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

// expandSetEntry expands the placeholders in the value of one key=value
// entry (after the first "="; the key is never touched). "{{" is a literal
// "{". An unknown or unterminated token is an error that names it, and
// {lane} outside lane mode is an error that names the flag.
func expandSetEntry(flag, entry string, tenant harness.Tenant) (string, error) {
	key, value, ok := strings.Cut(entry, "=")
	if !ok || !strings.Contains(value, "{") {
		return entry, nil
	}

	var out strings.Builder

	for rest := value; rest != ""; {
		i := strings.IndexByte(rest, '{')
		if i < 0 {
			out.WriteString(rest)

			break
		}

		out.WriteString(rest[:i])
		rest = rest[i:]

		if strings.HasPrefix(rest, "{{") {
			out.WriteByte('{')

			rest = rest[2:]

			continue
		}

		end := strings.IndexByte(rest, '}')
		if end < 0 {
			return "", fmt.Errorf("--%s %s: unterminated placeholder %q (want %s)", flag, key, rest, setPlaceholders)
		}

		token := rest[:end+1]

		repl, err := placeholderValue(token, tenant)
		if err != nil {
			return "", fmt.Errorf("--%s %s: %w", flag, key, err)
		}

		out.WriteString(repl)

		rest = rest[end+1:]
	}

	return key + "=" + out.String(), nil
}

func placeholderValue(token string, tenant harness.Tenant) (string, error) {
	switch token {
	case "{lane}":
		if tenant.Lane == "" {
			return "", errors.New("{lane} needs lane mode (lanes: true in gemaal.yaml, --lanes, or GEMAAL_LANES=true): there is no lane to name")
		}

		return tenant.Lane, nil
	case "{release}":
		return tenant.Release, nil
	case "{namespace}":
		return tenant.Namespace, nil
	default:
		return "", fmt.Errorf("unknown placeholder %s (want %s)", token, setPlaceholders)
	}
}
